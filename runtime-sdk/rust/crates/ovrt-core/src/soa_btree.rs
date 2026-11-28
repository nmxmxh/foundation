//! Structure-of-Arrays (SoA) B-Tree for high-performance compute lanes.
//! Nodes store packed 8-byte inline prefixes in contiguous arrays.
//! Linear scanning over packed prefixes minimizes branch mispredictions and cache misses.

use std::fmt::Debug;
use std::io::{self, Read, Write};
use std::path::Path;

pub const SOA_NODE_CAPACITY: usize = 16;
pub const BTREE_SNAPSHOT_MAGIC: u32 = 0x4254_5331; // "BTS1"
pub const BTREE_SNAPSHOT_VERSION: u32 = 1;

/// SnapshotCodec handles binary serialization for snapshot persistence.
pub trait SnapshotCodec: Sized {
    fn write_snapshot<W: Write>(&self, writer: &mut W) -> io::Result<()>;
    fn read_snapshot<R: Read>(reader: &mut R) -> io::Result<Self>;
}

impl SnapshotCodec for u64 {
    #[inline]
    fn write_snapshot<W: Write>(&self, writer: &mut W) -> io::Result<()> {
        writer.write_all(&self.to_le_bytes())
    }
    #[inline]
    fn read_snapshot<R: Read>(reader: &mut R) -> io::Result<Self> {
        let mut buf = [0u8; 8];
        reader.read_exact(&mut buf)?;
        Ok(u64::from_le_bytes(buf))
    }
}

impl SnapshotCodec for i64 {
    #[inline]
    fn write_snapshot<W: Write>(&self, writer: &mut W) -> io::Result<()> {
        writer.write_all(&self.to_le_bytes())
    }
    #[inline]
    fn read_snapshot<R: Read>(reader: &mut R) -> io::Result<Self> {
        let mut buf = [0u8; 8];
        reader.read_exact(&mut buf)?;
        Ok(i64::from_le_bytes(buf))
    }
}

impl SnapshotCodec for u32 {
    #[inline]
    fn write_snapshot<W: Write>(&self, writer: &mut W) -> io::Result<()> {
        writer.write_all(&self.to_le_bytes())
    }
    #[inline]
    fn read_snapshot<R: Read>(reader: &mut R) -> io::Result<Self> {
        let mut buf = [0u8; 4];
        reader.read_exact(&mut buf)?;
        Ok(u32::from_le_bytes(buf))
    }
}

impl SnapshotCodec for String {
    fn write_snapshot<W: Write>(&self, writer: &mut W) -> io::Result<()> {
        let bytes = self.as_bytes();
        writer.write_all(&(bytes.len() as u32).to_le_bytes())?;
        writer.write_all(bytes)
    }
    fn read_snapshot<R: Read>(reader: &mut R) -> io::Result<Self> {
        let mut len_buf = [0u8; 4];
        reader.read_exact(&mut len_buf)?;
        let len = u32::from_le_bytes(len_buf) as usize;
        let mut str_buf = vec![0u8; len];
        reader.read_exact(&mut str_buf)?;
        String::from_utf8(str_buf).map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))
    }
}

impl<const N: usize> SnapshotCodec for [u8; N] {
    #[inline]
    fn write_snapshot<W: Write>(&self, writer: &mut W) -> io::Result<()> {
        writer.write_all(self)
    }
    #[inline]
    fn read_snapshot<R: Read>(reader: &mut R) -> io::Result<Self> {
        let mut buf = [0u8; N];
        reader.read_exact(&mut buf)?;
        Ok(buf)
    }
}

/// InlineKey extracts an 8-byte big-endian prefix for fast comparisons.
pub trait InlineKey: Ord + Clone + Debug {
    const PREFIX_IS_EXACT: bool = false;
    fn inline_prefix(&self) -> u64;
}

impl InlineKey for String {
    #[inline]
    fn inline_prefix(&self) -> u64 {
        let bytes = self.as_bytes();
        let mut buffer = [0u8; 8];
        let len = bytes.len().min(8);
        buffer[..len].copy_from_slice(&bytes[..len]);
        u64::from_be_bytes(buffer)
    }
}

impl InlineKey for &str {
    #[inline]
    fn inline_prefix(&self) -> u64 {
        let bytes = self.as_bytes();
        let mut buffer = [0u8; 8];
        let len = bytes.len().min(8);
        buffer[..len].copy_from_slice(&bytes[..len]);
        u64::from_be_bytes(buffer)
    }
}

impl InlineKey for u64 {
    const PREFIX_IS_EXACT: bool = true;

    #[inline]
    fn inline_prefix(&self) -> u64 {
        *self
    }
}

impl InlineKey for i64 {
    const PREFIX_IS_EXACT: bool = true;

    #[inline]
    fn inline_prefix(&self) -> u64 {
        // Toggle sign bit for correct two's complement ordering in unsigned space
        (*self as u64) ^ 0x8000_0000_0000_0000
    }
}

#[derive(Clone, Debug)]
pub struct LeafNode<K, V> {
    pub prefixes: [u64; SOA_NODE_CAPACITY],
    pub keys: Vec<K>,
    pub values: Vec<V>,
}

impl<K: InlineKey, V> Default for LeafNode<K, V> {
    fn default() -> Self {
        Self::new()
    }
}

type LeafSplit<K, V> = (Option<V>, Option<(u64, K, LeafNode<K, V>)>);
type NodeSplit<K, V> = (Option<V>, Option<(u64, K, Node<K, V>)>);

impl<K: InlineKey, V> LeafNode<K, V> {
    pub fn new() -> Self {
        Self {
            prefixes: [0; SOA_NODE_CAPACITY],
            keys: Vec::with_capacity(SOA_NODE_CAPACITY),
            values: Vec::with_capacity(SOA_NODE_CAPACITY),
        }
    }

    #[inline]
    pub fn search(&self, key: &K, prefix: u64) -> Result<usize, usize> {
        let len = self.keys.len();
        if K::PREFIX_IS_EXACT {
            let mut idx = 0;
            for &p in &self.prefixes[..len] {
                idx += usize::from(p < prefix);
            }
            return if idx < len && self.prefixes[idx] == prefix { Ok(idx) } else { Err(idx) };
        }
        let mut idx = 0;
        while idx < len {
            let p = self.prefixes[idx];
            if p > prefix {
                return Err(idx);
            }
            if p == prefix {
                match self.keys[idx].cmp(key) {
                    std::cmp::Ordering::Equal => return Ok(idx),
                    std::cmp::Ordering::Greater => return Err(idx),
                    std::cmp::Ordering::Less => {}
                }
            }
            idx += 1;
        }
        Err(len)
    }

    pub fn insert(&mut self, key: K, value: V) -> LeafSplit<K, V> {
        let prefix = key.inline_prefix();
        match self.search(&key, prefix) {
            Ok(idx) => {
                let old = std::mem::replace(&mut self.values[idx], value);
                (Some(old), None)
            }
            Err(idx) => {
                let len = self.keys.len();
                if len < SOA_NODE_CAPACITY {
                    // Shift prefixes
                    for i in (idx..len).rev() {
                        self.prefixes[i + 1] = self.prefixes[i];
                    }
                    self.prefixes[idx] = prefix;
                    self.keys.insert(idx, key);
                    self.values.insert(idx, value);
                    (None, None)
                } else {
                    // Split leaf
                    let mut right = LeafNode::new();
                    let mid = SOA_NODE_CAPACITY / 2;

                    // Elements from mid..len go to right
                    let right_len = len - mid;
                    right.prefixes[..right_len].copy_from_slice(&self.prefixes[mid..len]);
                    right.keys.extend(self.keys.drain(mid..));
                    right.values.extend(self.values.drain(mid..));

                    // Insert the new key into left or right
                    if idx <= mid {
                        let left_len = self.keys.len();
                        for i in (idx..left_len).rev() {
                            self.prefixes[i + 1] = self.prefixes[i];
                        }
                        self.prefixes[idx] = prefix;
                        self.keys.insert(idx, key);
                        self.values.insert(idx, value);
                    } else {
                        let r_idx = idx - mid;
                        let r_len = right.keys.len();
                        for i in (r_idx..r_len).rev() {
                            right.prefixes[i + 1] = right.prefixes[i];
                        }
                        right.prefixes[r_idx] = prefix;
                        right.keys.insert(r_idx, key);
                        right.values.insert(r_idx, value);
                    }

                    let split_prefix = right.prefixes[0];
                    let split_key = right.keys[0].clone();
                    (None, Some((split_prefix, split_key, right)))
                }
            }
        }
    }
}

#[derive(Clone, Debug)]
pub struct InternalNode<K, V> {
    pub prefixes: [u64; SOA_NODE_CAPACITY],
    pub keys: Vec<K>,
    pub children: Vec<Node<K, V>>,
}

impl<K: InlineKey, V> Default for InternalNode<K, V> {
    fn default() -> Self {
        Self::new()
    }
}

impl<K: InlineKey, V> InternalNode<K, V> {
    pub fn new() -> Self {
        Self {
            prefixes: [0; SOA_NODE_CAPACITY],
            keys: Vec::with_capacity(SOA_NODE_CAPACITY),
            children: Vec::with_capacity(SOA_NODE_CAPACITY + 1),
        }
    }

    #[inline]
    pub fn search_child(&self, key: &K, prefix: u64) -> usize {
        let count = self.keys.len();
        if K::PREFIX_IS_EXACT {
            let mut idx = 0;
            for &p in &self.prefixes[..count] {
                idx += usize::from(p <= prefix);
            }
            return idx;
        }
        let mut idx = 0;
        while idx < count {
            let p = self.prefixes[idx];
            if prefix < p {
                return idx;
            }
            if prefix == p && key < &self.keys[idx] {
                return idx;
            }
            idx += 1;
        }
        idx
    }

    pub fn insert_child(
        &mut self,
        insert_idx: usize,
        split_prefix: u64,
        split_key: K,
        right_child: Node<K, V>,
    ) -> Option<(u64, K, InternalNode<K, V>)> {
        let count = self.keys.len();
        for i in (insert_idx..count).rev() {
            self.prefixes[i + 1] = self.prefixes[i];
        }
        self.prefixes[insert_idx] = split_prefix;
        self.keys.insert(insert_idx, split_key);
        self.children.insert(insert_idx + 1, right_child);

        if self.keys.len() >= SOA_NODE_CAPACITY {
            let mid = self.keys.len() / 2;
            let promoted_prefix = self.prefixes[mid];
            let promoted_key = self.keys.remove(mid);

            let mut right = InternalNode::new();
            let right_keys: Vec<K> = self.keys.drain(mid..).collect();
            let right_count = right_keys.len();
            for i in 0..right_count {
                right.prefixes[i] = self.prefixes[mid + 1 + i];
            }
            right.keys = right_keys;
            right.children = self.children.drain((mid + 1)..).collect();

            Some((promoted_prefix, promoted_key, right))
        } else {
            None
        }
    }
}

#[derive(Clone, Debug)]
pub enum Node<K, V> {
    Internal(InternalNode<K, V>),
    Leaf(LeafNode<K, V>),
}

impl<K: InlineKey, V> Node<K, V> {
    pub fn get(&self, key: &K, prefix: u64) -> Option<&V> {
        let mut curr = self;
        loop {
            match curr {
                Node::Leaf(leaf) => match leaf.search(key, prefix) {
                    Ok(idx) => return Some(&leaf.values[idx]),
                    Err(_) => return None,
                },
                Node::Internal(internal) => {
                    let child_idx = internal.search_child(key, prefix);
                    curr = &internal.children[child_idx];
                }
            }
        }
    }

    pub fn get_mut(&mut self, key: &K, prefix: u64) -> Option<&mut V> {
        let mut curr = self;
        loop {
            match curr {
                Node::Leaf(leaf) => match leaf.search(key, prefix) {
                    Ok(idx) => return Some(&mut leaf.values[idx]),
                    Err(_) => return None,
                },
                Node::Internal(internal) => {
                    let child_idx = internal.search_child(key, prefix);
                    curr = &mut internal.children[child_idx];
                }
            }
        }
    }
}

/// SoABTreeMap is an ordered map with Structure-of-Arrays node layout.
/// Prefix arrays are packed into contiguous cache lines for maximum memory bandwidth.
#[derive(Clone, Debug)]
pub struct SoABTreeMap<K, V> {
    root: Node<K, V>,
    len: usize,
}

impl<K: InlineKey, V> Default for SoABTreeMap<K, V> {
    fn default() -> Self {
        Self::new()
    }
}

impl<K: InlineKey, V> SoABTreeMap<K, V> {
    pub fn new() -> Self {
        Self { root: Node::Leaf(LeafNode::new()), len: 0 }
    }

    #[inline]
    pub fn len(&self) -> usize {
        self.len
    }

    #[inline]
    pub fn is_empty(&self) -> bool {
        self.len == 0
    }

    #[inline]
    pub fn get(&self, key: &K) -> Option<&V> {
        let prefix = key.inline_prefix();
        self.root.get(key, prefix)
    }

    #[inline]
    pub fn get_mut(&mut self, key: &K) -> Option<&mut V> {
        let prefix = key.inline_prefix();
        self.root.get_mut(key, prefix)
    }

    #[inline]
    pub fn contains_key(&self, key: &K) -> bool {
        self.get(key).is_some()
    }

    pub fn insert(&mut self, key: K, value: V) -> Option<V> {
        let prefix = key.inline_prefix();
        let (replaced, split) = insert_recursive(&mut self.root, key, value, prefix);
        if replaced.is_none() {
            self.len += 1;
        }

        if let Some((split_prefix, split_key, right_child)) = split {
            let mut new_root = InternalNode::new();
            let old_root = std::mem::replace(&mut self.root, Node::Leaf(LeafNode::new()));
            new_root.prefixes[0] = split_prefix;
            new_root.keys.push(split_key);
            new_root.children.push(old_root);
            new_root.children.push(right_child);
            self.root = Node::Internal(new_root);
        }

        replaced
    }
}

fn insert_recursive<K: InlineKey, V>(
    node: &mut Node<K, V>,
    key: K,
    value: V,
    prefix: u64,
) -> NodeSplit<K, V> {
    match node {
        Node::Leaf(leaf) => {
            let (replaced, split) = leaf.insert(key, value);
            (replaced, split.map(|(p, k, r)| (p, k, Node::Leaf(r))))
        }
        Node::Internal(internal) => {
            let child_idx = internal.search_child(&key, prefix);
            let (replaced, split) =
                insert_recursive(&mut internal.children[child_idx], key, value, prefix);

            if let Some((split_prefix, split_key, right_child)) = split {
                let parent_split =
                    internal.insert_child(child_idx, split_prefix, split_key, right_child);
                (replaced, parent_split.map(|(p, k, r)| (p, k, Node::Internal(r))))
            } else {
                (replaced, None)
            }
        }
    }
}

pub const NULL_NODE: u32 = u32::MAX;

/// ArenaLeafNode stores up to 16 key-value pairs inline without heap allocation.
#[derive(Clone, Debug)]
pub struct ArenaLeafNode<K, V> {
    pub prefixes: [u64; SOA_NODE_CAPACITY],
    pub keys: [Option<K>; SOA_NODE_CAPACITY],
    pub values: [Option<V>; SOA_NODE_CAPACITY],
    pub len: usize,
}

impl<K, V> Default for ArenaLeafNode<K, V> {
    fn default() -> Self {
        Self::new()
    }
}

impl<K, V> ArenaLeafNode<K, V> {
    pub fn new() -> Self {
        Self {
            prefixes: [0; SOA_NODE_CAPACITY],
            keys: Default::default(),
            values: Default::default(),
            len: 0,
        }
    }

    #[inline]
    pub fn search(&self, key: &K, prefix: u64) -> Result<usize, usize>
    where
        K: InlineKey,
    {
        let len = self.len;
        if K::PREFIX_IS_EXACT {
            let mut idx = 0;
            for &p in &self.prefixes[..len] {
                idx += usize::from(p < prefix);
            }
            return if idx < len && self.prefixes[idx] == prefix { Ok(idx) } else { Err(idx) };
        }
        let mut idx = 0;
        while idx < len {
            let p = self.prefixes[idx];
            if p > prefix {
                return Err(idx);
            }
            if p == prefix {
                if let Some(ref k) = self.keys[idx] {
                    match k.cmp(key) {
                        std::cmp::Ordering::Equal => return Ok(idx),
                        std::cmp::Ordering::Greater => return Err(idx),
                        std::cmp::Ordering::Less => {}
                    }
                }
            }
            idx += 1;
        }
        Err(len)
    }
}

/// ArenaInternalNode stores up to 16 separator keys and 17 node indices.
#[derive(Clone, Debug)]
pub struct ArenaInternalNode<K> {
    pub prefixes: [u64; SOA_NODE_CAPACITY],
    pub keys: [Option<K>; SOA_NODE_CAPACITY],
    pub children: [u32; SOA_NODE_CAPACITY + 1],
    pub len: usize,
}

impl<K> Default for ArenaInternalNode<K> {
    fn default() -> Self {
        Self::new()
    }
}

impl<K> ArenaInternalNode<K> {
    pub fn new() -> Self {
        Self {
            prefixes: [0; SOA_NODE_CAPACITY],
            keys: Default::default(),
            children: [NULL_NODE; SOA_NODE_CAPACITY + 1],
            len: 0,
        }
    }

    #[inline]
    pub fn search_child(&self, key: &K, prefix: u64) -> usize
    where
        K: InlineKey,
    {
        let len = self.len;
        if K::PREFIX_IS_EXACT {
            let mut idx = 0;
            for &p in &self.prefixes[..len] {
                idx += usize::from(p <= prefix);
            }
            return idx;
        }
        let mut idx = 0;
        while idx < len {
            let p = self.prefixes[idx];
            if prefix < p {
                return idx;
            }
            if prefix == p {
                if let Some(ref k) = self.keys[idx] {
                    if key < k {
                        return idx;
                    }
                }
            }
            idx += 1;
        }
        idx
    }
}

const INTERNAL_NODE_FLAG: u32 = 1 << 31;

#[inline]
const fn encode_leaf_id(index: usize) -> u32 {
    index as u32
}

#[inline]
const fn encode_internal_id(index: usize) -> u32 {
    (index as u32) | INTERNAL_NODE_FLAG
}

#[inline]
const fn is_internal_id(id: u32) -> bool {
    (id & INTERNAL_NODE_FLAG) != 0
}

#[inline]
const fn decode_node_index(id: u32) -> usize {
    (id & !INTERNAL_NODE_FLAG) as usize
}

/// ArenaSoABTreeMap allocates tree nodes from contiguous typed arenas.
/// Indexing uses 32-bit tagged integer handles instead of heap pointers.
/// Resetting the tree completes in O(1) time without deallocations.
#[derive(Clone, Debug)]
pub struct ArenaSoABTreeMap<K, V> {
    leaves: Vec<ArenaLeafNode<K, V>>,
    internals: Vec<ArenaInternalNode<K>>,
    root: u32,
    len: usize,
}

impl<K: InlineKey, V> Default for ArenaSoABTreeMap<K, V> {
    fn default() -> Self {
        Self::new()
    }
}

impl<K: InlineKey, V> ArenaSoABTreeMap<K, V> {
    pub fn new() -> Self {
        Self::with_capacity(4)
    }

    pub fn with_capacity(node_capacity: usize) -> Self {
        let mut leaves = Vec::with_capacity(node_capacity.max(1));
        leaves.push(ArenaLeafNode::new());
        Self { leaves, internals: Vec::new(), root: encode_leaf_id(0), len: 0 }
    }

    #[inline]
    pub fn len(&self) -> usize {
        self.len
    }

    #[inline]
    pub fn is_empty(&self) -> bool {
        self.len == 0
    }

    #[inline]
    pub fn node_count(&self) -> usize {
        self.leaves.len() + self.internals.len()
    }

    /// Clears the tree in O(1) time while keeping allocated node memory.
    pub fn clear(&mut self) {
        self.leaves.clear();
        self.internals.clear();
        self.leaves.push(ArenaLeafNode::new());
        self.root = encode_leaf_id(0);
        self.len = 0;
    }

    #[inline]
    pub fn get(&self, key: &K) -> Option<&V> {
        let prefix = key.inline_prefix();
        let mut curr = self.root;
        while is_internal_id(curr) {
            let internal = &self.internals[decode_node_index(curr)];
            let child_idx = internal.search_child(key, prefix);
            curr = internal.children[child_idx];
        }
        let leaf = &self.leaves[decode_node_index(curr)];
        match leaf.search(key, prefix) {
            Ok(idx) => leaf.values[idx].as_ref(),
            Err(_) => None,
        }
    }

    #[inline]
    pub fn contains_key(&self, key: &K) -> bool {
        self.get(key).is_some()
    }

    pub fn insert(&mut self, key: K, value: V) -> Option<V> {
        let prefix = key.inline_prefix();
        let (replaced, split) = self.insert_into_node(self.root, key, value, prefix);
        if replaced.is_none() {
            self.len += 1;
        }

        if let Some((split_prefix, split_key, right_child)) = split {
            let mut new_root = ArenaInternalNode::new();
            new_root.prefixes[0] = split_prefix;
            new_root.keys[0] = Some(split_key);
            new_root.children[0] = self.root;
            new_root.children[1] = right_child;
            new_root.len = 1;
            let root_id = encode_internal_id(self.internals.len());
            self.internals.push(new_root);
            self.root = root_id;
        }

        replaced
    }

    fn insert_into_node(
        &mut self,
        node_id: u32,
        key: K,
        value: V,
        prefix: u64,
    ) -> (Option<V>, Option<(u64, K, u32)>) {
        if !is_internal_id(node_id) {
            let leaf_idx = decode_node_index(node_id);
            let leaf = &mut self.leaves[leaf_idx];
            match leaf.search(&key, prefix) {
                Ok(idx) => return (leaf.values[idx].replace(value), None),
                Err(idx) => {
                    if leaf.len < SOA_NODE_CAPACITY {
                        let len = leaf.len;
                        if idx < len {
                            leaf.prefixes.copy_within(idx..len, idx + 1);
                            leaf.keys[idx..=len].rotate_right(1);
                            leaf.values[idx..=len].rotate_right(1);
                        }
                        leaf.prefixes[idx] = prefix;
                        leaf.keys[idx] = Some(key);
                        leaf.values[idx] = Some(value);
                        leaf.len = len + 1;
                        return (None, None);
                    }
                    let mid = SOA_NODE_CAPACITY / 2;
                    let mut right = ArenaLeafNode::new();
                    let r_len = SOA_NODE_CAPACITY - mid;
                    right.prefixes[..r_len].copy_from_slice(&leaf.prefixes[mid..SOA_NODE_CAPACITY]);
                    for (r_i, i) in (mid..SOA_NODE_CAPACITY).enumerate() {
                        right.keys[r_i] = leaf.keys[i].take();
                        right.values[r_i] = leaf.values[i].take();
                    }
                    right.len = r_len;
                    leaf.len = mid;

                    if idx < mid {
                        leaf.prefixes.copy_within(idx..mid, idx + 1);
                        leaf.keys[idx..=mid].rotate_right(1);
                        leaf.values[idx..=mid].rotate_right(1);
                        leaf.prefixes[idx] = prefix;
                        leaf.keys[idx] = Some(key);
                        leaf.values[idx] = Some(value);
                        leaf.len = mid + 1;
                    } else {
                        let r_idx = idx - mid;
                        if r_idx < r_len {
                            right.prefixes.copy_within(r_idx..r_len, r_idx + 1);
                            right.keys[r_idx..=r_len].rotate_right(1);
                            right.values[r_idx..=r_len].rotate_right(1);
                        }
                        right.prefixes[r_idx] = prefix;
                        right.keys[r_idx] = Some(key);
                        right.values[r_idx] = Some(value);
                        right.len = r_len + 1;
                    }

                    let split_prefix = right.prefixes[0];
                    // A split right leaf always holds at least one key. A silent return here
                    // would drop the moved half of the leaf, so fail loudly instead.
                    let Some(split_key) = right.keys[0].clone() else {
                        unreachable!("soa_btree: split right leaf has no first key");
                    };
                    let right_id = encode_leaf_id(self.leaves.len());
                    self.leaves.push(right);
                    return (None, Some((split_prefix, split_key, right_id)));
                }
            }
        }

        let internal_idx = decode_node_index(node_id);
        let (child_idx, child_id) = {
            let internal = &self.internals[internal_idx];
            let child_idx = internal.search_child(&key, prefix);
            (child_idx, internal.children[child_idx])
        };
        let (replaced, split) = self.insert_into_node(child_id, key, value, prefix);

        if let Some((split_prefix, split_key, right_child)) = split {
            let internal = &mut self.internals[internal_idx];
            if internal.len < SOA_NODE_CAPACITY {
                let len = internal.len;
                if child_idx < len {
                    internal.prefixes.copy_within(child_idx..len, child_idx + 1);
                    internal.keys[child_idx..=len].rotate_right(1);
                    internal.children.copy_within((child_idx + 1)..=len, child_idx + 2);
                }
                internal.prefixes[child_idx] = split_prefix;
                internal.keys[child_idx] = Some(split_key);
                internal.children[child_idx + 1] = right_child;
                internal.len = len + 1;
                (replaced, None)
            } else {
                let mut all_prefixes = [0u64; SOA_NODE_CAPACITY + 1];
                let mut all_keys: [Option<K>; SOA_NODE_CAPACITY + 1] = Default::default();
                let mut all_children = [NULL_NODE; SOA_NODE_CAPACITY + 2];

                all_prefixes[..child_idx].copy_from_slice(&internal.prefixes[..child_idx]);
                for (dst, src) in all_keys.iter_mut().zip(internal.keys.iter_mut()).take(child_idx)
                {
                    *dst = src.take();
                }
                all_children[..=child_idx].copy_from_slice(&internal.children[..=child_idx]);

                all_prefixes[child_idx] = split_prefix;
                all_keys[child_idx] = Some(split_key);
                all_children[child_idx + 1] = right_child;

                let tail = SOA_NODE_CAPACITY - child_idx;
                all_prefixes[child_idx + 1..=SOA_NODE_CAPACITY]
                    .copy_from_slice(&internal.prefixes[child_idx..SOA_NODE_CAPACITY]);
                for (dst, src) in
                    all_keys[1..].iter_mut().zip(internal.keys.iter_mut()).skip(child_idx)
                {
                    *dst = src.take();
                }
                all_children[child_idx + 2..child_idx + 2 + tail]
                    .copy_from_slice(&internal.children[child_idx + 1..=SOA_NODE_CAPACITY]);

                let mid = SOA_NODE_CAPACITY / 2;
                let promoted_prefix = all_prefixes[mid];
                let Some(promoted_key) = all_keys[mid].take() else {
                    unreachable!("soa_btree: full internal node has no middle key");
                };

                internal.prefixes[..mid].copy_from_slice(&all_prefixes[..mid]);
                for (dst, src) in internal.keys.iter_mut().zip(all_keys.iter_mut()).take(mid) {
                    *dst = src.take();
                }
                internal.children[..=mid].copy_from_slice(&all_children[..=mid]);
                internal.len = mid;

                let mut right = ArenaInternalNode::new();
                let r_idx = SOA_NODE_CAPACITY - mid;
                right.prefixes[..r_idx].copy_from_slice(&all_prefixes[mid + 1..=SOA_NODE_CAPACITY]);
                for (dst, i) in ((mid + 1)..=SOA_NODE_CAPACITY).enumerate() {
                    right.keys[dst] = all_keys[i].take();
                }
                right.children[..=r_idx]
                    .copy_from_slice(&all_children[mid + 1..=SOA_NODE_CAPACITY + 1]);
                right.len = r_idx;

                let right_id = encode_internal_id(self.internals.len());
                self.internals.push(right);
                (replaced, Some((promoted_prefix, promoted_key, right_id)))
            }
        } else {
            (replaced, None)
        }
    }
}

/// Upper bound on the node reservation made from an untrusted snapshot header.
const MAX_SNAPSHOT_PREALLOC_NODES: usize = 1 << 16;

/// Checks a loaded arena before use. The root and every child id must be in
/// range, the tree must be acyclic (every node reached at most once), and
/// the leaves must hold exactly `item_count` entries. A corrupt snapshot
/// otherwise panics on an index or loops forever in traversal.
fn validate_snapshot_topology<K, V>(
    leaves: &[ArenaLeafNode<K, V>],
    internals: &[ArenaInternalNode<K>],
    root: u32,
    item_count: usize,
) -> Result<(), String> {
    let total_nodes = leaves.len() + internals.len();
    let check_id = |id: u32, label: &str| -> Result<usize, String> {
        let idx = decode_node_index(id);
        if is_internal_id(id) {
            if idx >= internals.len() {
                return Err(format!("snapshot {label} {id} out of range ({total_nodes} nodes)"));
            }
            Ok(leaves.len() + idx)
        } else {
            if idx >= leaves.len() {
                return Err(format!("snapshot {label} {id} out of range ({total_nodes} nodes)"));
            }
            Ok(idx)
        }
    };

    let _ = check_id(root, "root")?;
    let mut visited = vec![false; total_nodes];
    let mut stack = vec![root];
    let mut leaf_items = 0usize;
    while let Some(id) = stack.pop() {
        let flat_idx = check_id(id, "child")?;
        if visited[flat_idx] {
            return Err(format!("snapshot node {id} is reachable twice (cycle or shared child)"));
        }
        visited[flat_idx] = true;
        if is_internal_id(id) {
            let internal = &internals[decode_node_index(id)];
            stack.extend_from_slice(&internal.children[..=internal.len]);
        } else {
            leaf_items += leaves[decode_node_index(id)].len;
        }
    }
    if leaf_items != item_count {
        return Err(format!("snapshot item count {item_count} != {leaf_items} reachable entries"));
    }
    Ok(())
}

impl<K: InlineKey + SnapshotCodec, V: SnapshotCodec> ArenaSoABTreeMap<K, V> {
    /// Saves the B-tree to a writer as a binary snapshot.
    pub fn save_snapshot<W: Write>(&self, writer: &mut W) -> io::Result<()> {
        let leaf_count = self.leaves.len();
        let total_nodes = leaf_count + self.internals.len();
        let export_id = |id: u32| -> u32 {
            let idx = decode_node_index(id);
            if is_internal_id(id) {
                (leaf_count + idx) as u32
            } else {
                idx as u32
            }
        };

        writer.write_all(&BTREE_SNAPSHOT_MAGIC.to_le_bytes())?;
        writer.write_all(&BTREE_SNAPSHOT_VERSION.to_le_bytes())?;
        writer.write_all(&export_id(self.root).to_le_bytes())?;
        writer.write_all(&(self.len as u64).to_le_bytes())?;
        writer.write_all(&(total_nodes as u32).to_le_bytes())?;
        writer.write_all(&[0u8; 8])?;

        for leaf in &self.leaves {
            writer.write_all(&[0u8])?;
            writer.write_all(&[leaf.len as u8])?;
            for p in &leaf.prefixes {
                writer.write_all(&p.to_le_bytes())?;
            }
            // The header already recorded leaf.len. Skipping an entry would
            // desynchronise the reader, so a hole is an error, not a skip.
            for (k, v) in leaf.keys.iter().zip(leaf.values.iter()).take(leaf.len) {
                let (Some(k), Some(v)) = (k.as_ref(), v.as_ref()) else {
                    return Err(io::Error::new(
                        io::ErrorKind::InvalidData,
                        "soa_btree snapshot: leaf entry missing inside len",
                    ));
                };
                k.write_snapshot(writer)?;
                v.write_snapshot(writer)?;
            }
        }
        for internal in &self.internals {
            writer.write_all(&[1u8])?;
            writer.write_all(&[internal.len as u8])?;
            for p in &internal.prefixes {
                writer.write_all(&p.to_le_bytes())?;
            }
            for (pos, &c) in internal.children.iter().enumerate() {
                let exported =
                    if pos <= internal.len && c != NULL_NODE { export_id(c) } else { NULL_NODE };
                writer.write_all(&exported.to_le_bytes())?;
            }
            for k in internal.keys.iter().take(internal.len) {
                let Some(k) = k.as_ref() else {
                    return Err(io::Error::new(
                        io::ErrorKind::InvalidData,
                        "soa_btree snapshot: internal key missing inside len",
                    ));
                };
                k.write_snapshot(writer)?;
            }
        }
        Ok(())
    }

    /// Loads a B-tree snapshot without tree balancing or key comparisons.
    pub fn load_snapshot<R: Read>(reader: &mut R) -> Result<Self, String> {
        let mut magic_buf = [0u8; 4];
        reader.read_exact(&mut magic_buf).map_err(|e| format!("read snapshot magic: {e}"))?;
        let magic = u32::from_le_bytes(magic_buf);
        if magic != BTREE_SNAPSHOT_MAGIC {
            return Err(format!(
                "snapshot magic mismatch: {magic:#x} != {BTREE_SNAPSHOT_MAGIC:#x}"
            ));
        }

        let mut ver_buf = [0u8; 4];
        reader.read_exact(&mut ver_buf).map_err(|e| format!("read snapshot version: {e}"))?;
        let version = u32::from_le_bytes(ver_buf);
        if version != BTREE_SNAPSHOT_VERSION {
            return Err(format!(
                "snapshot version mismatch: {version} != {BTREE_SNAPSHOT_VERSION}"
            ));
        }

        let mut root_buf = [0u8; 4];
        reader.read_exact(&mut root_buf).map_err(|e| format!("read snapshot root: {e}"))?;
        let raw_root = u32::from_le_bytes(root_buf);

        let mut len_buf = [0u8; 8];
        reader.read_exact(&mut len_buf).map_err(|e| format!("read snapshot length: {e}"))?;
        let item_count = u64::from_le_bytes(len_buf) as usize;

        let mut count_buf = [0u8; 4];
        reader.read_exact(&mut count_buf).map_err(|e| format!("read snapshot node count: {e}"))?;
        let node_count = u32::from_le_bytes(count_buf) as usize;

        let mut reserved = [0u8; 8];
        reader
            .read_exact(&mut reserved)
            .map_err(|e| format!("read snapshot reserved header: {e}"))?;

        if node_count == 0 {
            return Err("snapshot has no nodes".to_string());
        }
        // node_count is untrusted input. Bound the up-front reservation; the Vec grows as nodes really arrive.
        let prealloc = node_count.min(MAX_SNAPSHOT_PREALLOC_NODES);
        let mut id_map = Vec::with_capacity(prealloc);
        let mut leaves = Vec::with_capacity(prealloc);
        let mut internals = Vec::new();
        for idx in 0..node_count {
            let mut kind_buf = [0u8; 1];
            reader.read_exact(&mut kind_buf).map_err(|e| format!("read node {idx} kind: {e}"))?;
            match kind_buf[0] {
                0 => {
                    let mut len_byte = [0u8; 1];
                    reader
                        .read_exact(&mut len_byte)
                        .map_err(|e| format!("read leaf {idx} length: {e}"))?;
                    let leaf_len = len_byte[0] as usize;
                    if leaf_len > SOA_NODE_CAPACITY {
                        return Err(format!(
                            "invalid leaf length: {leaf_len} > {SOA_NODE_CAPACITY}"
                        ));
                    }

                    let mut prefixes = [0u64; SOA_NODE_CAPACITY];
                    let mut p_bytes = [0u8; SOA_NODE_CAPACITY * 8];
                    reader
                        .read_exact(&mut p_bytes)
                        .map_err(|e| format!("read leaf prefix: {e}"))?;
                    for (p, chunk) in prefixes.iter_mut().zip(p_bytes.chunks_exact(8)) {
                        *p = u64::from_le_bytes([
                            chunk[0], chunk[1], chunk[2], chunk[3], chunk[4], chunk[5], chunk[6],
                            chunk[7],
                        ]);
                    }

                    let mut keys: [Option<K>; SOA_NODE_CAPACITY] = Default::default();
                    let mut values: [Option<V>; SOA_NODE_CAPACITY] = Default::default();
                    for (i, (key_slot, val_slot)) in
                        keys.iter_mut().zip(values.iter_mut()).enumerate().take(leaf_len)
                    {
                        let key = K::read_snapshot(reader)
                            .map_err(|e| format!("read leaf key {i}: {e}"))?;
                        let val = V::read_snapshot(reader)
                            .map_err(|e| format!("read leaf value {i}: {e}"))?;
                        *key_slot = Some(key);
                        *val_slot = Some(val);
                    }

                    id_map.push(encode_leaf_id(leaves.len()));
                    leaves.push(ArenaLeafNode { prefixes, keys, values, len: leaf_len });
                }
                1 => {
                    let mut len_byte = [0u8; 1];
                    reader
                        .read_exact(&mut len_byte)
                        .map_err(|e| format!("read internal {idx} length: {e}"))?;
                    let internal_len = len_byte[0] as usize;
                    if internal_len > SOA_NODE_CAPACITY {
                        return Err(format!(
                            "invalid internal length: {internal_len} > {SOA_NODE_CAPACITY}"
                        ));
                    }

                    let mut prefixes = [0u64; SOA_NODE_CAPACITY];
                    let mut p_bytes = [0u8; SOA_NODE_CAPACITY * 8];
                    reader
                        .read_exact(&mut p_bytes)
                        .map_err(|e| format!("read internal prefix: {e}"))?;
                    for (p, chunk) in prefixes.iter_mut().zip(p_bytes.chunks_exact(8)) {
                        *p = u64::from_le_bytes([
                            chunk[0], chunk[1], chunk[2], chunk[3], chunk[4], chunk[5], chunk[6],
                            chunk[7],
                        ]);
                    }

                    let mut children = [NULL_NODE; SOA_NODE_CAPACITY + 1];
                    let mut c_bytes = [0u8; (SOA_NODE_CAPACITY + 1) * 4];
                    reader
                        .read_exact(&mut c_bytes)
                        .map_err(|e| format!("read internal child: {e}"))?;
                    for (c, chunk) in children.iter_mut().zip(c_bytes.chunks_exact(4)) {
                        *c = u32::from_le_bytes([chunk[0], chunk[1], chunk[2], chunk[3]]);
                    }

                    let mut keys: [Option<K>; SOA_NODE_CAPACITY] = Default::default();
                    for (i, key_slot) in keys.iter_mut().enumerate().take(internal_len) {
                        let key = K::read_snapshot(reader)
                            .map_err(|e| format!("read internal key {i}: {e}"))?;
                        *key_slot = Some(key);
                    }

                    id_map.push(encode_internal_id(internals.len()));
                    internals.push(ArenaInternalNode {
                        prefixes,
                        keys,
                        children,
                        len: internal_len,
                    });
                }
                other => return Err(format!("unknown node kind {other} at node index {idx}")),
            }
        }

        let root = *id_map
            .get(raw_root as usize)
            .ok_or_else(|| format!("snapshot root {raw_root} out of range ({node_count} nodes)"))?;
        for internal in &mut internals {
            for pos in 0..=internal.len {
                let raw_child = internal.children[pos];
                let mapped = *id_map.get(raw_child as usize).ok_or_else(|| {
                    format!("snapshot child {raw_child} out of range ({node_count} nodes)")
                })?;
                internal.children[pos] = mapped;
            }
        }

        validate_snapshot_topology(&leaves, &internals, root, item_count)?;
        Ok(Self { leaves, internals, root, len: item_count })
    }

    /// Saves the snapshot to a file path.
    /// The write goes to a temporary file, is synced, then renamed over `path`.
    /// A crash mid-write leaves the previous snapshot intact.
    pub fn save_to_file<P: AsRef<Path>>(&self, path: P) -> io::Result<()> {
        let path = path.as_ref();
        let mut tmp_name = path.as_os_str().to_owned();
        tmp_name.push(".tmp");
        let tmp_path = std::path::PathBuf::from(tmp_name);
        let result = (|| {
            let file = std::fs::File::create(&tmp_path)?;
            let mut writer = io::BufWriter::new(file);
            self.save_snapshot(&mut writer)?;
            let file = writer.into_inner().map_err(|e| e.into_error())?;
            file.sync_all()?;
            std::fs::rename(&tmp_path, path)
        })();
        if result.is_err() {
            let _ = std::fs::remove_file(&tmp_path);
        }
        result
    }

    /// Loads the snapshot from a file path.
    pub fn load_from_file<P: AsRef<Path>>(path: P) -> Result<Self, String> {
        let file = std::fs::File::open(path).map_err(|e| format!("open snapshot file: {e}"))?;
        let mut reader = io::BufReader::new(file);
        Self::load_snapshot(&mut reader)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_soa_btree_basic_insert_get() {
        let mut tree = SoABTreeMap::new();
        assert!(tree.is_empty());

        tree.insert("alpha".to_string(), 10u64);
        tree.insert("beta".to_string(), 20u64);
        tree.insert("gamma".to_string(), 30u64);

        assert_eq!(tree.len(), 3);
        assert_eq!(tree.get(&"alpha".to_string()), Some(&10));
        assert_eq!(tree.get(&"beta".to_string()), Some(&20));
        assert_eq!(tree.get(&"gamma".to_string()), Some(&30));
        assert_eq!(tree.get(&"delta".to_string()), None);
    }

    #[test]
    fn test_soa_btree_scale_splits() {
        let mut tree = SoABTreeMap::new();
        let total = 2_000;

        for i in 0..total {
            let key = format!("key_{:06}", i);
            tree.insert(key, i as u64);
        }

        assert_eq!(tree.len(), total);

        for i in 0..total {
            let key = format!("key_{:06}", i);
            assert_eq!(tree.get(&key), Some(&(i as u64)));
        }

        for i in total..total + 500 {
            let key = format!("key_{:06}", i);
            assert_eq!(tree.get(&key), None);
        }
    }

    #[test]
    fn test_soa_btree_numeric_keys() {
        let mut tree = SoABTreeMap::new();
        for i in 0..1_000 {
            tree.insert(i as u64, (i * 2) as u64);
        }

        for i in 0..1_000 {
            assert_eq!(tree.get(&(i as u64)), Some(&((i * 2) as u64)));
        }
    }

    #[test]
    fn test_arena_soa_btree_basic() {
        let mut tree = ArenaSoABTreeMap::new();
        assert!(tree.is_empty());
        assert_eq!(tree.len(), 0);

        tree.insert("one".to_string(), 1u64);
        tree.insert("two".to_string(), 2u64);
        tree.insert("three".to_string(), 3u64);

        assert_eq!(tree.len(), 3);
        assert_eq!(tree.get(&"one".to_string()), Some(&1));
        assert_eq!(tree.get(&"two".to_string()), Some(&2));
        assert_eq!(tree.get(&"three".to_string()), Some(&3));
        assert_eq!(tree.get(&"four".to_string()), None);

        // Replacement test
        let old = tree.insert("two".to_string(), 22u64);
        assert_eq!(old, Some(2));
        assert_eq!(tree.len(), 3);
        assert_eq!(tree.get(&"two".to_string()), Some(&22));
    }

    #[test]
    fn test_arena_soa_btree_scale_splits() {
        let mut tree = ArenaSoABTreeMap::with_capacity(256);
        let total = 2_000;

        for i in 0..total {
            let key = format!("k_{:06}", i);
            tree.insert(key, i as u64);
        }

        assert_eq!(tree.len(), total);

        for i in 0..total {
            let key = format!("k_{:06}", i);
            assert_eq!(tree.get(&key), Some(&(i as u64)));
        }

        for i in total..total + 200 {
            let key = format!("k_{:06}", i);
            assert_eq!(tree.get(&key), None);
        }
    }

    #[test]
    fn test_arena_soa_btree_numeric_and_reset() {
        let mut tree = ArenaSoABTreeMap::with_capacity(128);
        for i in 0..1_000 {
            tree.insert(i as u64, (i * 3) as u64);
        }
        assert_eq!(tree.len(), 1_000);
        let nodes_used = tree.node_count();
        assert!(nodes_used > 10);

        for i in 0..1_000 {
            assert_eq!(tree.get(&(i as u64)), Some(&((i * 3) as u64)));
        }

        // Test O(1) reset
        tree.clear();
        assert_eq!(tree.len(), 0);
        assert!(tree.is_empty());
        assert_eq!(tree.get(&500u64), None);

        // Reinsert after reset
        for i in 0..100 {
            tree.insert(i as u64, (i * 5) as u64);
        }
        assert_eq!(tree.len(), 100);
        for i in 0..100 {
            assert_eq!(tree.get(&(i as u64)), Some(&((i * 5) as u64)));
        }
    }

    /// A corrupt snapshot must be rejected, never panic, loop, or reserve huge memory.
    #[test]
    fn test_arena_soa_btree_snapshot_rejects_corrupt_headers() {
        let mut tree = ArenaSoABTreeMap::with_capacity(64);
        for i in 0..300u64 {
            tree.insert(i, i);
        }
        let mut good = Vec::new();
        tree.save_snapshot(&mut good).expect("save snapshot");

        let load = |bytes: Vec<u8>| -> Result<ArenaSoABTreeMap<u64, u64>, String> {
            ArenaSoABTreeMap::load_snapshot(&mut std::io::Cursor::new(bytes))
        };
        assert!(load(good.clone()).is_ok());

        let mut bad_root = good.clone();
        bad_root[8..12].copy_from_slice(&9999u32.to_le_bytes());
        assert!(load(bad_root).is_err(), "out-of-range root must be rejected");

        let mut bad_len = good.clone();
        bad_len[12..20].copy_from_slice(&301u64.to_le_bytes());
        assert!(load(bad_len).is_err(), "item count mismatch must be rejected");

        let mut huge_count = good.clone();
        huge_count[20..24].copy_from_slice(&u32::MAX.to_le_bytes());
        assert!(load(huge_count).is_err(), "truncated node stream must be rejected");

        let mut zero_count = good;
        zero_count[20..24].copy_from_slice(&0u32.to_le_bytes());
        assert!(load(zero_count).is_err(), "empty node table must be rejected");
    }

    #[test]
    fn test_arena_soa_btree_save_to_file_is_atomic_rename() {
        let mut tree = ArenaSoABTreeMap::with_capacity(16);
        for i in 0..50u64 {
            tree.insert(i, i * 2);
        }
        let dir = std::env::temp_dir().join(format!("ovrt_soa_{}", std::process::id()));
        std::fs::create_dir_all(&dir).expect("temp dir");
        let path = dir.join("tree.snap");
        tree.save_to_file(&path).expect("save");
        assert!(!dir.join("tree.snap.tmp").exists(), "temp file must be renamed away");
        let restored: ArenaSoABTreeMap<u64, u64> =
            ArenaSoABTreeMap::load_from_file(&path).expect("load");
        assert_eq!(restored.len(), 50);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn test_arena_soa_btree_snapshot_roundtrip_numeric() {
        let mut tree = ArenaSoABTreeMap::with_capacity(64);
        for i in 0..500 {
            tree.insert(i as u64, (i * 7) as u64);
        }

        let mut buffer = Vec::new();
        tree.save_snapshot(&mut buffer).expect("save snapshot");
        assert!(!buffer.is_empty());

        let mut cursor = std::io::Cursor::new(buffer);
        let restored: ArenaSoABTreeMap<u64, u64> =
            ArenaSoABTreeMap::load_snapshot(&mut cursor).expect("load snapshot");

        assert_eq!(restored.len(), 500);
        for i in 0..500 {
            assert_eq!(restored.get(&(i as u64)), Some(&((i * 7) as u64)));
        }
        assert_eq!(restored.get(&9999u64), None);
    }

    #[test]
    fn test_arena_soa_btree_snapshot_roundtrip_string() {
        let mut tree = ArenaSoABTreeMap::with_capacity(32);
        for i in 0..200 {
            tree.insert(format!("token_{:04}", i), i as u64);
        }

        let mut buffer = Vec::new();
        tree.save_snapshot(&mut buffer).expect("save snapshot");

        let mut cursor = std::io::Cursor::new(buffer);
        let restored: ArenaSoABTreeMap<String, u64> =
            ArenaSoABTreeMap::load_snapshot(&mut cursor).expect("load snapshot");

        assert_eq!(restored.len(), 200);
        for i in 0..200 {
            assert_eq!(restored.get(&format!("token_{:04}", i)), Some(&(i as u64)));
        }
        assert_eq!(restored.get(&"missing".to_string()), None);
    }
}
