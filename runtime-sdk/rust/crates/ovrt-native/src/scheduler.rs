//! Hierarchical 64-bit bitmask task scheduler for `ovrt-native`.
//!
//! Inspired by Joblet's concurrent bitmask tree, this module replaces contended
//! shared queues with up to 64 cache-line-isolated worker subtrees indexed by
//! 64-bit atomic bitmasks across four strict user-space priorities.
//!
//! Key invariants:
//! - **Safe Rust only**: works under `#![forbid(unsafe_code)]`. Slot storage
//!   uses per-slot mutexes that remain uncontended because the atomic free and
//!   work bitmasks grant exclusive slot ownership.
//! - **Work mask invariant**: a set bit may lie, but a cleared bit may not.
//!   Publishing runs bottom-up (slot -> subtree mask -> root mask). Clearing an
//!   empty subtree's root bit always re-checks the subtree mask and executes an
//!   unconditional `fetch_or` repair if work arrived concurrently.
//! - **Zero-syscall steady-state wakeup**: producers check `idle_mask` before
//!   touching any park condvar. When all workers are active, `push` performs
//!   zero wake syscalls.
//! - **Bounded starvation defense**: `boost_starved` promotes waiting tasks in
//!   place without touching slot payloads or free masks, and never promotes
//!   into `TaskPriority::Realtime` (priority 0).

use std::fmt;
use std::sync::PoisonError;

#[cfg(feature = "loom")]
mod sync {
    pub(crate) use loom::sync::atomic::{fence, AtomicBool, AtomicU64, AtomicUsize, Ordering};
    pub(crate) use loom::sync::{Condvar, Mutex};
}

#[cfg(not(feature = "loom"))]
mod sync {
    pub(crate) use std::sync::atomic::{fence, AtomicBool, AtomicU64, AtomicUsize, Ordering};
    pub(crate) use std::sync::{Condvar, Mutex};

    #[inline]
    pub(crate) fn spin_hint() {
        std::hint::spin_loop();
    }
}

use sync::{fence, AtomicBool, AtomicU64, AtomicUsize, Condvar, Mutex, Ordering};

/// Maximum number of worker subtrees supported by one 64-bit root bitmask.
pub const MAX_SUBTREES: usize = 64;

/// Maximum number of task slots per worker subtree (one 64-bit leaf bitmask).
pub const MAX_SLOTS_PER_SUBTREE: usize = 64;

/// Number of strict user-space priority bands (`Realtime`, `High`, `Normal`, `Low`).
pub const NUM_PRIORITIES: usize = 4;

/// Strict user-space scheduling priority for native runtime tasks.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
#[repr(u8)]
pub enum TaskPriority {
    /// Protected top band for frame-critical or deadline-sensitive work.
    /// Starvation boosts never promote lower work into this band.
    Realtime = 0,
    /// Elevated band for interactive and boosted work.
    High = 1,
    /// Default band for ordinary compute dispatch.
    #[default]
    Normal = 2,
    /// Background band for batch or best-effort work.
    Low = 3,
}

impl TaskPriority {
    /// Returns the zero-based priority index (`0` is highest).
    #[inline]
    pub const fn index(self) -> usize {
        self as usize
    }

    /// Returns the priority band from an index, saturating to `Low`.
    #[inline]
    pub const fn from_index(index: usize) -> Self {
        match index {
            0 => Self::Realtime,
            1 => Self::High,
            2 => Self::Normal,
            _ => Self::Low,
        }
    }
}

/// Configuration for [`BitmaskScheduler`].
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct SchedulerConfig {
    /// Number of worker subtrees (`1..=64`).
    pub num_subtrees: usize,
    /// Fixed slot count inside each subtree (`1..=64`).
    pub slots_per_subtree: usize,
    /// Optional periodic starved-removal cadence. When non-zero and `Realtime`
    /// is empty, every `N`th removal checks a rotating lower priority band.
    pub starved_removal_period: u32,
}

impl SchedulerConfig {
    /// Creates a bounded configuration with defaults (`starved_removal_period = 0`).
    pub const fn new(num_subtrees: usize, slots_per_subtree: usize) -> Self {
        Self { num_subtrees, slots_per_subtree, starved_removal_period: 0 }
    }

    /// Sets the periodic starved-removal cadence.
    pub const fn with_starved_removal_period(mut self, period: u32) -> Self {
        self.starved_removal_period = period;
        self
    }
}

/// Failure returned when [`BitmaskScheduler::push`] cannot accept a task.
pub enum PushError<T> {
    /// All bounded slots across every subtree are occupied.
    Full(T),
    /// The scheduler has been shut down.
    Shutdown(T),
}

impl<T> fmt::Debug for PushError<T> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Full(_) => f.write_str("PushError::Full"),
            Self::Shutdown(_) => f.write_str("PushError::Shutdown"),
        }
    }
}

/// Caller-owned sweep state for [`BitmaskScheduler::boost_starved`].
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct BoostCursor {
    next_subtree: [usize; NUM_PRIORITIES],
}

impl BoostCursor {
    /// Creates a cursor starting at subtree 0 for all boostable bands.
    pub const fn new() -> Self {
        Self { next_subtree: [0; NUM_PRIORITIES] }
    }
}

/// Cache-line-isolated 64-bit atomic word (128-byte aligned for Apple Silicon and x86-64).
#[repr(align(128))]
struct AlignedAtomicU64(AtomicU64);

impl AlignedAtomicU64 {
    fn new(value: u64) -> Self {
        Self(AtomicU64::new(value))
    }
}

/// Cache-line-isolated park signal for one worker thread.
#[repr(align(128))]
struct ParkSignal {
    mu: Mutex<bool>,
    cv: Condvar,
}

impl ParkSignal {
    fn new() -> Self {
        Self { mu: Mutex::new(false), cv: Condvar::new() }
    }

    fn wake(&self) {
        if let Ok(mut notified) = self.mu.lock() {
            *notified = true;
            self.cv.notify_one();
        }
    }
}

/// Cache-line-isolated per-worker subtree holding up to 64 task slots.
/// `work` masks and `free` mask sit on separate 128-byte cache lines so
/// producer free-slot claims do not false-share with consumer work claims.
#[repr(align(128))]
struct Subtree<T> {
    work: [AtomicU64; NUM_PRIORITIES],
    free: AlignedAtomicU64,
    slots: Vec<Mutex<Option<T>>>,
}

impl<T> Subtree<T> {
    fn new(slots_per_subtree: usize) -> Self {
        let mut slots = Vec::with_capacity(slots_per_subtree);
        for _ in 0..slots_per_subtree {
            slots.push(Mutex::new(None));
        }
        Self {
            work: [AtomicU64::new(0), AtomicU64::new(0), AtomicU64::new(0), AtomicU64::new(0)],
            free: AlignedAtomicU64::new(valid_mask(slots_per_subtree)),
            slots,
        }
    }
}

/// Bounded, safe-Rust, 4-priority hierarchical 64-bit bitmask task scheduler.
pub struct BitmaskScheduler<T> {
    num_subtrees: usize,
    slots_per_subtree: usize,
    valid_subtree_mask: u64,
    starved_removal_period: u32,
    root_work: [AlignedAtomicU64; NUM_PRIORITIES],
    root_free: AlignedAtomicU64,
    idle_mask: AlignedAtomicU64,
    next_push_subtree: AtomicUsize,
    shutdown: AtomicBool,
    subtrees: Vec<Subtree<T>>,
    park_signals: Vec<ParkSignal>,
}

impl<T> BitmaskScheduler<T> {
    /// Builds a scheduler with `num_subtrees` (`1..=64`) and `slots_per_subtree` (`1..=64`).
    pub fn new(num_subtrees: usize, slots_per_subtree: usize) -> Self {
        Self::with_config(SchedulerConfig::new(num_subtrees, slots_per_subtree))
    }

    /// Builds a scheduler from an explicit [`SchedulerConfig`].
    pub fn with_config(config: SchedulerConfig) -> Self {
        let num_subtrees = config.num_subtrees.clamp(1, MAX_SUBTREES);
        let slots_per_subtree = config.slots_per_subtree.clamp(1, MAX_SLOTS_PER_SUBTREE);
        let valid_subtree_mask = valid_mask(num_subtrees);

        let mut subtrees = Vec::with_capacity(num_subtrees);
        let mut park_signals = Vec::with_capacity(num_subtrees);
        for _ in 0..num_subtrees {
            subtrees.push(Subtree::new(slots_per_subtree));
            park_signals.push(ParkSignal::new());
        }

        Self {
            num_subtrees,
            slots_per_subtree,
            valid_subtree_mask,
            starved_removal_period: config.starved_removal_period,
            root_work: [
                AlignedAtomicU64::new(0),
                AlignedAtomicU64::new(0),
                AlignedAtomicU64::new(0),
                AlignedAtomicU64::new(0),
            ],
            root_free: AlignedAtomicU64::new(valid_subtree_mask),
            idle_mask: AlignedAtomicU64::new(0),
            next_push_subtree: AtomicUsize::new(0),
            shutdown: AtomicBool::new(false),
            subtrees,
            park_signals,
        }
    }

    /// Returns the number of worker subtrees.
    #[inline]
    pub fn num_subtrees(&self) -> usize {
        self.num_subtrees
    }

    /// Returns the fixed total slot capacity across all subtrees.
    #[inline]
    pub fn capacity(&self) -> usize {
        self.num_subtrees * self.slots_per_subtree
    }

    /// Submits a task at `priority`, spreading producers across subtrees.
    pub fn push(&self, value: T, priority: TaskPriority) -> Result<(), PushError<T>> {
        let preferred = self.next_push_subtree.fetch_add(1, Ordering::Relaxed) % self.num_subtrees;
        self.push_to_subtree(preferred, value, priority)
    }

    /// Submits a task preferring `preferred_subtree` for cache locality, borrowing
    /// a free slot from another subtree when the preferred subtree is full.
    pub fn push_to_subtree(
        &self,
        preferred_subtree: usize,
        value: T,
        priority: TaskPriority,
    ) -> Result<(), PushError<T>> {
        if self.shutdown.load(Ordering::Acquire) {
            return Err(PushError::Shutdown(value));
        }
        let preferred = preferred_subtree % self.num_subtrees;
        let Some((subtree_idx, slot_idx)) = self.reserve_free_slot(preferred) else {
            return Err(PushError::Full(value));
        };

        let subtree = &self.subtrees[subtree_idx];
        // A slot holds a plain `Option`, so its value stays valid after a poison.
        *subtree.slots[slot_idx].lock().unwrap_or_else(PoisonError::into_inner) = Some(value);

        let p = priority.index();
        let sbit = 1_u64 << slot_idx;
        let wbit = 1_u64 << subtree_idx;

        // Bottom-up publish: slot store happens-before leaf bit publish, which
        // happens-before root bit publish. Only empty -> non-empty transitions
        // (`prev == 0`) publish the root bit and run the SeqCst Dekker check
        // against `idle_mask`; when `prev != 0`, either the root bit is already
        // set or a concurrent clearer will observe our bit and repair+wake.
        let prev = subtree.work[p].fetch_or(sbit, Ordering::Release);
        if prev == 0 {
            self.root_work[p].0.fetch_or(wbit, Ordering::Release);
            fence(Ordering::SeqCst);
            if self.idle_mask.0.load(Ordering::Acquire) != 0 {
                self.wake_nearest_idle(subtree_idx);
            }
        }
        Ok(())
    }

    /// Attempts a non-blocking removal in strict priority order, checking `worker_id`'s
    /// own subtree first and then each locality `steal_masks` tier in order.
    pub fn try_pop(&self, worker_id: usize, steal_masks: &[u64]) -> Option<T> {
        self.try_pop_with_cursor(worker_id, steal_masks, None)
    }

    /// Attempts a non-blocking removal, optionally applying `starved_removal_period`
    /// when `pop_counter` is provided and `TaskPriority::Realtime` is empty.
    pub fn try_pop_with_cursor(
        &self,
        worker_id: usize,
        steal_masks: &[u64],
        pop_counter: Option<&mut u32>,
    ) -> Option<T> {
        let worker = worker_id % self.num_subtrees;

        if self.starved_removal_period > 0 {
            if let Some(counter) = pop_counter {
                *counter = counter.wrapping_add(1);
                if *counter % self.starved_removal_period == 0
                    && self.root_work[TaskPriority::Realtime.index()].0.load(Ordering::Acquire) == 0
                {
                    let slot =
                        ((*counter / self.starved_removal_period) as usize) % (NUM_PRIORITIES - 1);
                    let prio = 1 + slot;
                    if let Some(task) = self.try_pop_priority(worker, prio, steal_masks) {
                        return Some(task);
                    }
                }
            }
        }

        for prio in 0..NUM_PRIORITIES {
            if let Some(task) = self.try_pop_priority(worker, prio, steal_masks) {
                return Some(task);
            }
        }
        None
    }

    /// Removes the highest-priority available task or parks `worker_id` until work
    /// arrives or [`BitmaskScheduler::shutdown`] is called.
    pub fn pop_blocking(&self, worker_id: usize, steal_masks: &[u64]) -> Option<T> {
        let mut counter = 0_u32;
        self.pop_blocking_with_cursor(worker_id, steal_masks, &mut counter)
    }

    /// Blocking removal carrying per-worker starved-removal counter state.
    pub fn pop_blocking_with_cursor(
        &self,
        worker_id: usize,
        steal_masks: &[u64],
        pop_counter: &mut u32,
    ) -> Option<T> {
        let worker = worker_id % self.num_subtrees;
        let wbit = 1_u64 << worker;

        loop {
            if let Some(task) = self.try_pop_with_cursor(worker, steal_masks, Some(pop_counter)) {
                return Some(task);
            }
            if self.shutdown.load(Ordering::Acquire) {
                return self.try_pop_with_cursor(worker, steal_masks, Some(pop_counter));
            }

            // Brief bounded spin before parking so hot handoffs stay in user space
            // without triggering Condvar syscalls during active producer bursts.
            #[cfg(not(feature = "loom"))]
            {
                for _ in 0..256 {
                    sync::spin_hint();
                    if self.has_any_work_relaxed() {
                        if let Some(task) =
                            self.try_pop_with_cursor(worker, steal_masks, Some(pop_counter))
                        {
                            return Some(task);
                        }
                    }
                }
            }

            // Cold park protocol: hold the worker's park mutex across idle-bit
            // publication and root-work re-check so a producer's wake cannot
            // race ahead of `cv.wait`.
            let signal = &self.park_signals[worker];
            let Ok(mut notified) = signal.mu.lock() else {
                return None;
            };

            self.idle_mask.0.fetch_or(wbit, Ordering::Release);
            fence(Ordering::SeqCst);

            // Re-check all root masks and shutdown after the SeqCst fence before sleeping.
            if self.shutdown.load(Ordering::Acquire) || self.has_any_work_acquire() {
                self.idle_mask.0.fetch_and(!wbit, Ordering::Release);
                *notified = false;
                drop(notified);
                continue;
            }

            while !*notified && !self.shutdown.load(Ordering::Acquire) {
                match signal.cv.wait(notified) {
                    Ok(guard) => notified = guard,
                    Err(_) => {
                        self.idle_mask.0.fetch_and(!wbit, Ordering::Release);
                        return None;
                    }
                }
            }
            *notified = false;
            self.idle_mask.0.fetch_and(!wbit, Ordering::Release);
        }
    }

    /// Cooperative priority check (`contains_below`): returns `true` when any
    /// priority strictly higher than `priority` currently has queued work.
    #[inline]
    pub fn contains_higher_priority(&self, priority: TaskPriority) -> bool {
        let p = priority.index();
        for higher in 0..p {
            if self.root_work[higher].0.load(Ordering::Relaxed) != 0 {
                return true;
            }
        }
        false
    }

    /// Off-hot-path starvation defense: promotes up to `budget` queued tasks one
    /// priority level (`Normal -> High`, `Low -> Normal`) in place without
    /// touching slot payloads or free masks.
    ///
    /// Never promotes into `TaskPriority::Realtime` (priority 0), and only boosts
    /// a priority band while a strictly higher priority band holds work.
    pub fn boost_starved(&self, cursor: &mut BoostCursor, budget: usize) -> usize {
        if budget == 0 {
            return 0;
        }
        let mut remaining = budget;
        let mut boosted = 0_usize;

        // Walk from highest boostable source band down: Normal (2) -> High (1),
        // then Low (3) -> Normal (2). Priority 1 is never raised into Realtime (0).
        for src in [TaskPriority::Normal.index(), TaskPriority::Low.index()] {
            if remaining == 0 {
                break;
            }
            if !self.contains_higher_priority(TaskPriority::from_index(src)) {
                continue;
            }
            let dst = src - 1;
            let root = self.root_work[src].0.load(Ordering::Acquire);
            if root == 0 {
                continue;
            }

            let start = cursor.next_subtree[src] % self.num_subtrees;
            let mut visited_last = start;
            for offset in 0..self.num_subtrees {
                if remaining == 0 {
                    break;
                }
                let w = (start + offset) % self.num_subtrees;
                visited_last = (w + 1) % self.num_subtrees;
                if (root >> w) & 1 == 0 {
                    continue;
                }
                let moved = self.boost_subtree_bits(w, src, dst, remaining);
                boosted += moved;
                remaining -= moved;
            }
            cursor.next_subtree[src] = visited_last;
        }

        if boosted > 0 {
            fence(Ordering::SeqCst);
            if self.idle_mask.0.load(Ordering::Acquire) != 0 {
                self.wake_nearest_idle(0);
            }
        }
        boosted
    }

    /// Marks the scheduler shut down and wakes all parked worker threads.
    pub fn shutdown(&self) {
        self.shutdown.store(true, Ordering::SeqCst);
        let _ = self.idle_mask.0.swap(0, Ordering::SeqCst);
        for signal in &self.park_signals {
            signal.wake();
        }
    }

    fn boost_subtree_bits(
        &self,
        subtree_idx: usize,
        src: usize,
        dst: usize,
        limit: usize,
    ) -> usize {
        let subtree = &self.subtrees[subtree_idx];
        let mut moved = 0_usize;

        while moved < limit {
            let Some((slot_idx, became_empty)) = reserve_bit(&subtree.work[src]) else {
                self.clear_empty_work_root(src, subtree_idx);
                break;
            };
            let sbit = 1_u64 << slot_idx;
            let wbit = 1_u64 << subtree_idx;
            // Acquire in `reserve_bit` links the original push's slot write to
            // this Release publish in `dst`, preserving safe publication without
            // touching the slot mutex.
            let prev = subtree.work[dst].fetch_or(sbit, Ordering::Release);
            if prev == 0 {
                self.root_work[dst].0.fetch_or(wbit, Ordering::Release);
            }
            if became_empty {
                self.clear_empty_work_root(src, subtree_idx);
            }
            moved += 1;
        }

        if subtree.work[src].load(Ordering::Acquire) == 0 {
            self.clear_empty_work_root(src, subtree_idx);
        }
        moved
    }

    fn try_pop_priority(&self, worker: usize, prio: usize, steal_masks: &[u64]) -> Option<T> {
        let root = self.root_work[prio].0.load(Ordering::Acquire);
        if root == 0 {
            return None;
        }

        // 1. Local subtree fast path (maximizes L1/L2 locality).
        if (root >> worker) & 1 != 0 {
            if let Some(task) = self.try_claim_from_subtree(worker, prio) {
                return Some(task);
            }
        }

        // 2. Caller-provided locality steal masks in preference order.
        let own_bit = 1_u64 << worker;
        let mut tried = own_bit;
        for &mask in steal_masks {
            let candidates = root & mask & !tried;
            if candidates != 0 {
                if let Some(task) = self.scan_candidates(worker, prio, candidates) {
                    return Some(task);
                }
                tried |= candidates;
            }
        }

        // 3. Fallback across any remaining subtrees outside the provided masks.
        let remaining = root & self.valid_subtree_mask & !tried;
        if remaining != 0 {
            if let Some(task) = self.scan_candidates(worker, prio, remaining) {
                return Some(task);
            }
        }
        None
    }

    fn scan_candidates(&self, start: usize, prio: usize, mut candidates: u64) -> Option<T> {
        while candidates != 0 {
            let idx = next_bit_from(candidates, start);
            candidates &= !(1_u64 << idx);
            if let Some(task) = self.try_claim_from_subtree(idx, prio) {
                return Some(task);
            }
        }
        None
    }

    fn try_claim_from_subtree(&self, subtree_idx: usize, prio: usize) -> Option<T> {
        let subtree = &self.subtrees[subtree_idx];
        let Some((slot_idx, became_empty)) = reserve_bit(&subtree.work[prio]) else {
            self.clear_empty_work_root(prio, subtree_idx);
            return None;
        };
        if became_empty {
            self.clear_empty_work_root(prio, subtree_idx);
        }

        let task = subtree.slots[slot_idx].lock().unwrap_or_else(PoisonError::into_inner).take();
        self.release_free_slot(subtree_idx, slot_idx);
        task
    }

    /// Clears `root_work[prio]` bit for `subtree_idx` and unconditionally repairs
    /// it if concurrent work arrived (preventing the store-buffer race).
    fn clear_empty_work_root(&self, prio: usize, subtree_idx: usize) {
        let wbit = 1_u64 << subtree_idx;
        self.root_work[prio].0.fetch_and(!wbit, Ordering::AcqRel);
        if self.subtrees[subtree_idx].work[prio].load(Ordering::Acquire) != 0 {
            // Unconditional RMW repair: never guard on a separate root load.
            self.root_work[prio].0.fetch_or(wbit, Ordering::Release);
            fence(Ordering::SeqCst);
            if self.idle_mask.0.load(Ordering::Acquire) != 0 {
                self.wake_nearest_idle(subtree_idx);
            }
        }
    }

    fn reserve_free_slot(&self, preferred: usize) -> Option<(usize, usize)> {
        // Fast path: probe the preferred subtree directly without touching root_free.
        if let Some((slot_idx, became_empty)) = reserve_bit(&self.subtrees[preferred].free.0) {
            if became_empty {
                self.clear_empty_free_root(preferred);
            }
            return Some((preferred, slot_idx));
        }

        // Slow path: borrow a free slot from any non-empty subtree via root_free.
        for _ in 0..2 {
            let mut candidates = self.root_free.0.load(Ordering::Acquire) & self.valid_subtree_mask;
            while candidates != 0 {
                let idx = next_bit_from(candidates, preferred);
                candidates &= !(1_u64 << idx);
                if let Some((slot_idx, became_empty)) = reserve_bit(&self.subtrees[idx].free.0) {
                    if became_empty {
                        self.clear_empty_free_root(idx);
                    }
                    return Some((idx, slot_idx));
                }
                self.clear_empty_free_root(idx);
            }
        }
        None
    }

    fn release_free_slot(&self, subtree_idx: usize, slot_idx: usize) {
        let sbit = 1_u64 << slot_idx;
        let wbit = 1_u64 << subtree_idx;
        let prev = self.subtrees[subtree_idx].free.0.fetch_or(sbit, Ordering::Release);
        if prev == 0 {
            self.root_free.0.fetch_or(wbit, Ordering::Release);
        }
    }

    /// Clears `root_free` bit for `subtree_idx` and unconditionally repairs it
    /// if a slot was concurrently returned.
    fn clear_empty_free_root(&self, subtree_idx: usize) {
        let wbit = 1_u64 << subtree_idx;
        self.root_free.0.fetch_and(!wbit, Ordering::AcqRel);
        if self.subtrees[subtree_idx].free.0.load(Ordering::Acquire) != 0 {
            self.root_free.0.fetch_or(wbit, Ordering::Release);
        }
    }

    fn wake_nearest_idle(&self, preferred: usize) {
        let mut mask = self.idle_mask.0.load(Ordering::Acquire) & self.valid_subtree_mask;
        while mask != 0 {
            let target = next_bit_from(mask, preferred);
            let tbit = 1_u64 << target;
            mask &= !tbit;
            let prev = self.idle_mask.0.fetch_and(!tbit, Ordering::AcqRel);
            if prev & tbit != 0 {
                self.park_signals[target].wake();
                return;
            }
        }
    }

    #[cfg(not(feature = "loom"))]
    #[inline]
    fn has_any_work_relaxed(&self) -> bool {
        (self.root_work[0].0.load(Ordering::Relaxed)
            | self.root_work[1].0.load(Ordering::Relaxed)
            | self.root_work[2].0.load(Ordering::Relaxed)
            | self.root_work[3].0.load(Ordering::Relaxed))
            != 0
    }

    #[inline]
    fn has_any_work_acquire(&self) -> bool {
        (self.root_work[0].0.load(Ordering::Acquire)
            | self.root_work[1].0.load(Ordering::Acquire)
            | self.root_work[2].0.load(Ordering::Acquire)
            | self.root_work[3].0.load(Ordering::Acquire))
            != 0
    }
}

/// Atomically reserves a single set bit from `mask` with `Acquire` ordering.
///
/// The first attempt probes `trailing_zeros()` to keep the lowest slot L1d-hot
/// under uncontended local steady-state use. Only on an RMW collision does the
/// retry step by an odd stride (`+13 mod 64`) to spread oversubscribed callers
/// across distinct slots.
#[inline]
fn reserve_bit(mask: &AtomicU64) -> Option<(usize, bool)> {
    let mut current = mask.load(Ordering::Acquire);
    let mut start = 0_usize;
    while current != 0 {
        let bit_idx = if start == 0 {
            current.trailing_zeros() as usize
        } else {
            next_bit_from(current, start)
        };
        let bit = 1_u64 << bit_idx;
        let prev = mask.fetch_and(!bit, Ordering::Acquire);
        if prev & bit != 0 {
            return Some((bit_idx, (prev & !bit) == 0));
        }
        current = prev;
        start = (bit_idx + 13) & 63;
    }
    None
}

/// Returns the first set bit index in `mask` starting at `start` (wrapping modulo 64).
#[inline]
fn next_bit_from(mask: u64, start: usize) -> usize {
    debug_assert_ne!(mask, 0);
    let shift = (start & 63) as u32;
    let rotated = mask.rotate_right(shift);
    ((rotated.trailing_zeros() + shift) & 63) as usize
}

/// Returns a bitmask with the lowest `count` bits (`1..=64`) set.
#[inline]
const fn valid_mask(count: usize) -> u64 {
    if count >= 64 {
        u64::MAX
    } else if count == 0 {
        0
    } else {
        (1_u64 << count) - 1
    }
}

#[cfg(test)]
#[cfg(not(feature = "loom"))]
mod tests {
    use std::sync::atomic::{AtomicUsize, Ordering as StdOrdering};
    use std::sync::Arc;
    use std::thread;

    use super::*;

    #[test]
    fn cache_line_alignment_is_128_bytes() {
        assert_eq!(std::mem::align_of::<AlignedAtomicU64>(), 128);
        assert_eq!(std::mem::align_of::<Subtree<u64>>(), 128);
        assert_eq!(std::mem::align_of::<ParkSignal>(), 128);
    }

    #[test]
    fn poisoned_slot_still_accepts_and_returns_a_task() {
        let sched = Arc::new(BitmaskScheduler::new(1, 1));
        let holder = Arc::clone(&sched);
        let result = thread::spawn(move || {
            let _guard = holder.subtrees[0].slots[0].lock().expect("slot lock");
            panic!("poison the slot");
        })
        .join();
        assert!(result.is_err());
        assert!(sched.subtrees[0].slots[0].is_poisoned());

        // Two rounds prove that the slot also returns to the free mask.
        for task in [7_u64, 8] {
            sched.push(task, TaskPriority::Normal).expect("push to poisoned slot");
            assert_eq!(sched.try_pop(0, &[]), Some(task));
        }
        assert_eq!(sched.try_pop(0, &[]), None);
    }

    #[test]
    fn strict_priority_ordering_pops_realtime_before_low() {
        let sched = BitmaskScheduler::new(4, 8);
        sched.push_to_subtree(0, "low", TaskPriority::Low).expect("push low");
        sched.push_to_subtree(1, "normal", TaskPriority::Normal).expect("push normal");
        sched.push_to_subtree(2, "high", TaskPriority::High).expect("push high");
        sched.push_to_subtree(3, "realtime", TaskPriority::Realtime).expect("push rt");

        assert!(sched.contains_higher_priority(TaskPriority::Low));
        assert!(sched.contains_higher_priority(TaskPriority::High));
        assert!(!sched.contains_higher_priority(TaskPriority::Realtime));

        assert_eq!(sched.try_pop(0, &[]), Some("realtime"));
        assert_eq!(sched.try_pop(0, &[]), Some("high"));
        assert_eq!(sched.try_pop(0, &[]), Some("normal"));
        assert_eq!(sched.try_pop(0, &[]), Some("low"));
        assert_eq!(sched.try_pop(0, &[]), None);
    }

    #[test]
    fn locality_steal_masks_prefer_local_cluster_before_remote() {
        let sched = BitmaskScheduler::new(8, 4);
        // Place work on remote subtree 6 and local cluster subtree 2 (both Normal).
        sched.push_to_subtree(6, "remote", TaskPriority::Normal).expect("push remote");
        sched.push_to_subtree(2, "local-cluster", TaskPriority::Normal).expect("push cluster");

        // Worker 0's local cluster is subtrees 0..4 (`0x0F`), remote is `0xF0`.
        let steal_order = [0x0F_u64, 0xF0_u64];
        assert_eq!(sched.try_pop(0, &steal_order), Some("local-cluster"));
        assert_eq!(sched.try_pop(0, &steal_order), Some("remote"));
    }

    #[test]
    fn boost_starved_promotes_in_place_and_protects_realtime() {
        let sched = BitmaskScheduler::new(2, 4);
        sched.push_to_subtree(0, "rt", TaskPriority::Realtime).expect("push rt");
        sched.push_to_subtree(1, "low", TaskPriority::Low).expect("push low");

        let mut cursor = BoostCursor::new();
        // First sweep promotes Low -> Normal.
        assert_eq!(sched.boost_starved(&mut cursor, 4), 1);
        // Second sweep promotes Normal -> High.
        assert_eq!(sched.boost_starved(&mut cursor, 4), 1);
        // Third sweep must NOT promote High into Realtime.
        assert_eq!(sched.boost_starved(&mut cursor, 4), 0);

        assert_eq!(sched.try_pop(0, &[]), Some("rt"));
        assert_eq!(sched.try_pop(0, &[]), Some("low"));
    }

    #[test]
    fn starved_removal_period_serves_lower_band_when_realtime_is_empty() {
        let sched = BitmaskScheduler::with_config(
            SchedulerConfig::new(2, 8).with_starved_removal_period(2),
        );
        sched.push_to_subtree(0, "high-1", TaskPriority::High).expect("h1");
        sched.push_to_subtree(0, "high-2", TaskPriority::High).expect("h2");
        sched.push_to_subtree(1, "low-1", TaskPriority::Low).expect("l1");

        let mut counter = 0_u32;
        assert_eq!(sched.try_pop_with_cursor(0, &[], Some(&mut counter)), Some("high-1"));
        // Counter reaches 2 -> probes lower priority band while Realtime is empty.
        let second = sched.try_pop_with_cursor(0, &[], Some(&mut counter));
        assert!(second.is_some());
        let third = sched.try_pop_with_cursor(0, &[], Some(&mut counter));
        assert!(third.is_some());
        let mut seen = vec![second.unwrap(), third.unwrap()];
        seen.sort();
        assert_eq!(seen, vec!["high-2", "low-1"]);
    }

    #[test]
    fn bounded_capacity_rejects_overflow_and_reclaims_slots() {
        let sched = BitmaskScheduler::new(2, 2);
        assert_eq!(sched.capacity(), 4);
        for i in 0..4 {
            sched.push(i, TaskPriority::Normal).expect("push within bound");
        }
        assert!(matches!(sched.push(99, TaskPriority::Realtime), Err(PushError::Full(99))));
        assert!(sched.try_pop(0, &[]).is_some());
        sched.push(99, TaskPriority::Realtime).expect("push after reclaim");
        assert_eq!(sched.try_pop(0, &[]), Some(99));
    }

    #[test]
    fn multithreaded_park_wake_and_shutdown_completes_every_task() {
        let sched = Arc::new(BitmaskScheduler::new(4, 16));
        let done = Arc::new(AtomicUsize::new(0));
        let total = 2_000_usize;

        let mut handles = Vec::new();
        for worker_id in 0..4 {
            let s = Arc::clone(&sched);
            let d = Arc::clone(&done);
            handles.push(thread::spawn(move || {
                while let Some(v) = s.pop_blocking(worker_id, &[]) {
                    d.fetch_add(v, StdOrdering::Relaxed);
                }
            }));
        }

        for i in 0..total {
            let prio = TaskPriority::from_index(i % NUM_PRIORITIES);
            loop {
                match sched.push(1_usize, prio) {
                    Ok(()) => break,
                    Err(PushError::Full(_)) => thread::yield_now(),
                    Err(PushError::Shutdown(_)) => panic!("unexpected shutdown"),
                }
            }
        }

        while done.load(StdOrdering::Relaxed) < total {
            thread::yield_now();
        }
        sched.shutdown();
        for handle in handles {
            handle.join().expect("worker join");
        }
        assert_eq!(done.load(StdOrdering::Relaxed), total);
    }
}

#[cfg(test)]
#[cfg(feature = "loom")]
mod loom_verification {
    use loom::sync::Arc;
    use loom::thread;

    use super::*;

    #[test]
    fn work_mask_publish_and_clear_never_strands_task() {
        loom::model(|| {
            let sched = Arc::new(BitmaskScheduler::new(2, 2));
            sched.push_to_subtree(0, 1_u32, TaskPriority::Normal).expect("seed");

            let s1 = Arc::clone(&sched);
            let producer = thread::spawn(move || {
                s1.push_to_subtree(0, 2_u32, TaskPriority::Normal).expect("push 2");
            });

            let s2 = Arc::clone(&sched);
            let consumer = thread::spawn(move || {
                let mut sum = 0_u32;
                if let Some(v) = s2.try_pop(0, &[]) {
                    sum += v;
                }
                if let Some(v) = s2.try_pop(0, &[]) {
                    sum += v;
                }
                sum
            });

            producer.join().expect("producer");
            let mut total = consumer.join().expect("consumer");
            while let Some(v) = sched.try_pop(1, &[]) {
                total += v;
            }
            assert_eq!(total, 3, "a pushed task was stranded by root-mask clearing");
        });
    }

    #[test]
    fn idle_mask_park_and_wake_never_misses_signal() {
        loom::model(|| {
            let sched = Arc::new(BitmaskScheduler::new(2, 2));

            let s_worker = Arc::clone(&sched);
            let worker = thread::spawn(move || s_worker.pop_blocking(0, &[]));

            let s_prod = Arc::clone(&sched);
            let producer = thread::spawn(move || {
                s_prod.push_to_subtree(0, 42_u32, TaskPriority::Realtime).expect("push");
            });

            producer.join().expect("producer");
            let received = worker.join().expect("worker");
            assert_eq!(received, Some(42));
            sched.shutdown();
        });
    }

    #[test]
    fn boost_in_place_preserves_task_visibility() {
        loom::model(|| {
            let sched = Arc::new(BitmaskScheduler::new(2, 2));
            sched.push_to_subtree(0, 10_u32, TaskPriority::Realtime).expect("rt");
            sched.push_to_subtree(0, 20_u32, TaskPriority::Low).expect("low");

            let s_boost = Arc::clone(&sched);
            let booster = thread::spawn(move || {
                let mut cursor = BoostCursor::new();
                s_boost.boost_starved(&mut cursor, 2)
            });

            let s_pop = Arc::clone(&sched);
            let consumer = thread::spawn(move || {
                let mut sum = 0_u32;
                if let Some(v) = s_pop.try_pop(0, &[]) {
                    sum += v;
                }
                if let Some(v) = s_pop.try_pop(0, &[]) {
                    sum += v;
                }
                sum
            });

            let _ = booster.join().expect("booster");
            let mut total = consumer.join().expect("consumer");
            while let Some(v) = sched.try_pop(1, &[]) {
                total += v;
            }
            assert_eq!(total, 30, "in-place priority boost dropped or duplicated a task");
        });
    }
}
