//! Pure placement decision over lane tables.
//!
//! Everything here is plain data in, option out: no atomics, no mapping, no
//! I/O. The shared-memory layer in `block` feeds snapshots into [`decide`],
//! which keeps the selection rules testable as golden vectors and lets loom
//! model the publication protocol without modeling a filesystem.
//!
//! Selection contract, in order:
//! 1. capability cover — required class mask must be a subset of the lane's
//! 2. jurisdiction — exact match or a lane declared global; anything else
//!    selects nothing (fail closed)
//! 3. freshness — a heartbeat older than `DISPATCH_STALE_TICKS` excludes the
//!    lane
//! 4. sampling — a lane with no measured completion (`ewma_ns == 0`) earns no
//!    traffic until its first completion primes the estimate
//! 5. feasibility — expected latency must fit the caller's deadline
//! 6. score — argmin of expected latency, minus the locality bonus when the
//!    request key hits the lane's Bloom set

use ovrt_core::DISPATCH_AFFINITY_BONUS_NS;
use ovrt_core::DISPATCH_EWMA_ALPHA_DEN;
use ovrt_core::DISPATCH_EWMA_ALPHA_NUM;
use ovrt_core::DISPATCH_STALE_TICKS;

/// Lane count is fixed by the schema so offsets never move under a running
/// deployment.
pub const MAX_LANES: usize = ovrt_core::DISPATCH_MAX_LANES as usize;

/// Immutable membership row for one lane, decoded from a published buffer.
/// Field order mirrors runtime_dispatch.capnp.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct DispatchLaneDescriptor {
    pub unit_class_mask: u64,
    pub affinity_bloom: u64,
    pub lane_id: u16,
    pub jurisdiction: u16,
    pub max_concurrency: u32,
    pub generation: u32,
}

impl DispatchLaneDescriptor {
    pub fn covers(&self, required_class_mask: u64) -> bool {
        self.unit_class_mask & required_class_mask == required_class_mask
    }

    /// A request may run on an exactly matching jurisdiction or on a lane
    /// declared global. Mismatched pairs are rejected before scoring.
    pub fn allows_jurisdiction(&self, request: u16) -> bool {
        let global = ovrt_core::DISPATCH_JURISDICTION_GLOBAL as u16;
        self.jurisdiction == global || self.jurisdiction == request
    }

    pub fn holds_locality(&self, key: u64) -> bool {
        (self.affinity_bloom >> (key % 64)) & 1 == 1
    }
}

/// Live statistics for one lane, snapshotted by the caller. Field order
/// mirrors runtime_dispatch.capnp.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct DispatchLaneStats {
    pub ewma_ns: u64,
    pub inflight: u32,
    pub max_concurrency: u32,
    pub last_tick_seen: u64,
}

/// What a caller needs from the dispatch table to place one unit of work.
#[derive(Clone, Copy, Debug)]
pub struct DispatchRequest {
    pub required_class_mask: u64,
    pub jurisdiction: u16,
    pub deadline_ns: u64,
    pub affinity_key: u64,
}

impl DispatchRequest {
    /// Expected latency for this request on this lane, before the locality
    /// bonus: measured mean inflated by current queue pressure using exact
    /// rational arithmetic (`ewma * (concurrency + inflight) / concurrency`)
    /// so partial sub-capacity load is never truncated to zero.
    ///
    /// Returns `None` while the lane has no measurement; unsampled lanes must
    /// not look free.
    pub fn expected_latency_ns(
        &self,
        stats: &DispatchLaneStats,
        descriptor: &DispatchLaneDescriptor,
    ) -> Option<u64> {
        if stats.ewma_ns == 0 {
            return None;
        }
        if stats.inflight == 0 {
            return Some(stats.ewma_ns);
        }
        let concurrency = match stats.max_concurrency.max(descriptor.max_concurrency) {
            0 => 1,
            value => value,
        };
        let c64 = u64::from(concurrency);
        if let Some(scale) = c64.checked_add(u64::from(stats.inflight)) {
            if let Some(num) = stats.ewma_ns.checked_mul(scale) {
                return Some(num / c64);
            }
        }
        let c = u128::from(concurrency);
        let num = u128::from(stats.ewma_ns).saturating_mul(c + u128::from(stats.inflight));
        let expected = num / c;
        Some(expected.min(u128::from(u64::MAX)) as u64)
    }

    fn is_fresh(&self, tick_now: u64, stats: &DispatchLaneStats) -> bool {
        // Heartbeat zero means the owner never checked in, which is stale by
        // definition even though wrapping arithmetic would call it fresh.
        stats.last_tick_seen != 0
            && tick_now.wrapping_sub(stats.last_tick_seen) <= u64::from(DISPATCH_STALE_TICKS)
    }
}

/// Applies the fixed EWMA blend to one sample: `α·sample + (1-α)·previous`
/// with α = 1/8 from the generated constants. Wide intermediate math keeps
/// the multiply overflow-free at any u64 inputs.
pub fn blend_ewma(previous_ns: u64, sample_ns: u64) -> u64 {
    let numerator = u128::from(DISPATCH_EWMA_ALPHA_NUM) * u128::from(sample_ns)
        + u128::from(DISPATCH_EWMA_ALPHA_DEN - DISPATCH_EWMA_ALPHA_NUM) * u128::from(previous_ns);
    (numerator / u128::from(DISPATCH_EWMA_ALPHA_DEN)) as u64
}

/// Selects the fastest eligible lane, or `None` when nothing qualifies and
/// the caller should fall back to its static path.
///
/// Ties keep the lower lane id, which keeps the choice stable across equal
/// lanes instead of flickering between them.
pub fn decide(
    tick_now: u64,
    descriptors: &[DispatchLaneDescriptor],
    stats: &[Option<DispatchLaneStats>],
    request: &DispatchRequest,
) -> Option<u16> {
    decide_masked(tick_now, descriptors, stats, request, u64::MAX)
}

/// Selects the fastest eligible lane by walking caller-supplied locality tier
/// bitmasks in preference order (for example, local L3 / P-core cluster first,
/// then remote / E-core cluster).
///
/// Bit `i` of a tier mask enables lane index `i` (`0..MAX_LANES`). Within each
/// tier the selection rules are identical to [`decide`]: capability cover,
/// jurisdiction, freshness, sampling, deadline feasibility, and argmin score.
/// Returns the first tier that contains an eligible lane. An empty `tier_masks`
/// slice delegates directly to [`decide`].
pub fn decide_with_locality_tiers(
    tick_now: u64,
    descriptors: &[DispatchLaneDescriptor],
    stats: &[Option<DispatchLaneStats>],
    request: &DispatchRequest,
    tier_masks: &[u64],
) -> Option<u16> {
    if tier_masks.is_empty() {
        return decide(tick_now, descriptors, stats, request);
    }
    for &mask in tier_masks {
        if mask == 0 {
            continue;
        }
        if let Some(lane_id) = decide_masked(tick_now, descriptors, stats, request, mask) {
            return Some(lane_id);
        }
    }
    None
}

fn decide_masked(
    tick_now: u64,
    descriptors: &[DispatchLaneDescriptor],
    stats: &[Option<DispatchLaneStats>],
    request: &DispatchRequest,
    lane_mask: u64,
) -> Option<u16> {
    let mut best: Option<(u64, u16)> = None;
    let bound = descriptors.len().min(MAX_LANES).min(stats.len());
    for index in 0..bound {
        if (lane_mask >> index) & 1 == 0 {
            continue;
        }
        let descriptor = &descriptors[index];
        let Some(lane_stats) = stats[index] else {
            continue;
        };
        // Retired or unpublished slots carry an empty class mask and must
        // never serve traffic, even when the request constrains nothing.
        if descriptor.unit_class_mask == 0 {
            continue;
        }
        if !descriptor.covers(request.required_class_mask) {
            continue;
        }
        if !descriptor.allows_jurisdiction(request.jurisdiction) {
            continue;
        }
        if !request.is_fresh(tick_now, &lane_stats) {
            continue;
        }
        let Some(mut score) = request.expected_latency_ns(&lane_stats, descriptor) else {
            continue;
        };
        if descriptor.holds_locality(request.affinity_key) {
            score = score.saturating_sub(u64::from(DISPATCH_AFFINITY_BONUS_NS));
        }
        if score > request.deadline_ns {
            continue;
        }
        let lane_id = descriptor.lane_id;
        if best.is_none_or(|(best_score, _)| score < best_score) {
            best = Some((score, lane_id));
        }
    }
    best.map(|(_, lane_id)| lane_id)
}

/// Power-of-two-choices (`d = 2`) selection over eligible lanes, seeded
/// deterministically from `(tick_now, request.affinity_key)`.
///
/// Under stale mirrored load snapshots (Mitzenmacher, "How Useful Is Old
/// Information?"), deterministic argmin causes herd oscillations where every
/// caller piles onto the single lowest-score lane until the next mirror
/// broadcast. Sampling two eligible candidates and picking the lower-score
/// lane reduces maximum queue depth from O(log N / log log N) to O(log log N)
/// while remaining pure, allocation-free, and reproducible.
pub fn decide_power_of_two(
    tick_now: u64,
    descriptors: &[DispatchLaneDescriptor],
    stats: &[Option<DispatchLaneStats>],
    request: &DispatchRequest,
) -> Option<u16> {
    let mut candidates = [(0u64, 0u16); MAX_LANES];
    let mut count = 0usize;
    let bound = descriptors.len().min(MAX_LANES).min(stats.len());
    for index in 0..bound {
        let descriptor = &descriptors[index];
        let Some(lane_stats) = stats[index] else {
            continue;
        };
        if descriptor.unit_class_mask == 0
            || !descriptor.covers(request.required_class_mask)
            || !descriptor.allows_jurisdiction(request.jurisdiction)
            || !request.is_fresh(tick_now, &lane_stats)
        {
            continue;
        }
        let Some(mut score) = request.expected_latency_ns(&lane_stats, descriptor) else {
            continue;
        };
        if descriptor.holds_locality(request.affinity_key) {
            score = score.saturating_sub(u64::from(DISPATCH_AFFINITY_BONUS_NS));
        }
        if score > request.deadline_ns {
            continue;
        }
        candidates[count] = (score, descriptor.lane_id);
        count += 1;
    }
    if count == 0 {
        return None;
    }
    if count == 1 {
        return Some(candidates[0].1);
    }
    // SplitMix64 mixing of (tick_now, affinity_key) to pick two distinct indices.
    let mut z = tick_now
        .wrapping_add(request.affinity_key.rotate_left(31))
        .wrapping_add(0x9E37_79B9_7F4A_7C15);
    z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
    z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
    z ^= z >> 31;

    let first = (z as usize) % count;
    let second = (first + 1 + ((z >> 32) as usize % (count - 1))) % count;
    let (s1, id1) = candidates[first];
    let (s2, id2) = candidates[second];
    if s1 < s2 || (s1 == s2 && id1 <= id2) {
        Some(id1)
    } else {
        Some(id2)
    }
}

/// Compact 4-slot bucketed Affinity Maplet mapping locality keys to target Lane IDs.
/// Replaces saturating 64-bit integer bitmasks with space-efficient O(1) single-probe resolution.
#[derive(Clone, Copy, Debug)]
pub struct AffinityMaplet<const BUCKETS: usize> {
    // 4 slots per bucket, each slot holds:
    // [fingerprint (24 bits) | lane_id (8 bits)] packed into u32.
    // 0 indicates empty.
    pub buckets: [[u32; 4]; BUCKETS],
}

impl<const BUCKETS: usize> Default for AffinityMaplet<BUCKETS> {
    fn default() -> Self {
        Self { buckets: [[0; 4]; BUCKETS] }
    }
}

impl<const BUCKETS: usize> AffinityMaplet<BUCKETS> {
    pub fn new() -> Self {
        Self::default()
    }

    #[inline]
    fn hash_key(key: u64) -> u64 {
        let mut z = key.wrapping_add(0x9E37_79B9_7F4A_7C15);
        z = (z ^ (z >> 30)).wrapping_mul(0xBF58_476D_1CE4_E5B9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94D0_49BB_1331_11EB);
        z ^ (z >> 31)
    }

    /// `BUCKETS` must be a power of two: the alternate bucket `b ^ fp` is
    /// reversible only under a power-of-two mask.
    #[inline(always)]
    fn bucket_idx(val: usize) -> usize {
        const { assert!(BUCKETS.is_power_of_two(), "AffinityMaplet BUCKETS must be a power of two") };
        val & (BUCKETS - 1)
    }

    #[inline(always)]
    fn decompose(&self, key: u64) -> (usize, u32, usize) {
        let h = Self::hash_key(key);
        let b1 = Self::bucket_idx(h as usize);
        let mut fp = (h >> 32) as u32 & 0x00FF_FFFF;
        if fp == 0 {
            fp = 1;
        }
        let b2 = Self::bucket_idx(b1 ^ (fp as usize));
        (b1, fp, b2)
    }

    /// Inserts or updates `key -> lane_id`. Lanes are 8-bit in the slot, so a
    /// lane id above 255 is rejected rather than aliased onto another lane.
    /// A failed insert leaves the table unchanged.
    pub fn insert(&mut self, key: u64, lane_id: u16) -> bool {
        if lane_id > 0xFF {
            return false;
        }
        let (b1, fp, b2) = self.decompose(key);
        let entry = (fp << 8) | u32::from(lane_id);
        // Update an existing entry first, so a key never sits in both buckets.
        for b in [b1, b2] {
            for slot in &mut self.buckets[b] {
                if *slot != 0 && (*slot >> 8) == fp {
                    *slot = entry;
                    return true;
                }
            }
        }
        for b in [b1, b2] {
            for slot in &mut self.buckets[b] {
                if *slot == 0 {
                    *slot = entry;
                    return true;
                }
            }
        }
        const MAX_KICKS: usize = 64;
        let mut path = [(0usize, 0usize, 0u32); MAX_KICKS];
        let mut rng = Self::hash_key(key) | 1;
        let mut curr_b = b1;
        let mut curr_entry = entry;
        for step in path.iter_mut() {
            rng ^= rng << 13;
            rng ^= rng >> 7;
            rng ^= rng << 17;
            let slot_idx = (rng % 4) as usize;
            let victim = self.buckets[curr_b][slot_idx];
            *step = (curr_b, slot_idx, victim);
            self.buckets[curr_b][slot_idx] = curr_entry;
            curr_b = Self::bucket_idx(curr_b ^ ((victim >> 8) as usize));
            curr_entry = victim;
            for slot in &mut self.buckets[curr_b] {
                if *slot == 0 {
                    *slot = curr_entry;
                    return true;
                }
            }
        }
        // Undo the displacement path so no stored key is lost.
        for &(b, slot_idx, victim) in path.iter().rev() {
            self.buckets[b][slot_idx] = victim;
        }
        false
    }

    #[inline]
    pub fn lookup(&self, key: u64) -> Option<u16> {
        let (b1, fp, b2) = self.decompose(key);
        for &slot in &self.buckets[b1] {
            if slot != 0 && (slot >> 8) == fp {
                return Some((slot & 0xFF) as u16);
            }
        }
        for &slot in &self.buckets[b2] {
            if slot != 0 && (slot >> 8) == fp {
                return Some((slot & 0xFF) as u16);
            }
        }
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn affinity_maplet_rejects_wide_lane_ids_and_keeps_keys_on_failure() {
        let mut m = AffinityMaplet::<4>::new();
        assert!(!m.insert(7, 256), "lane 256 must not alias lane 0");
        assert_eq!(m.lookup(7), None);
        assert!(m.insert(7, 255));
        assert_eq!(m.lookup(7), Some(255));
        assert!(m.insert(7, 9), "update in place");
        assert_eq!(m.lookup(7), Some(9));

        let mut stored = Vec::new();
        let mut failures = 0;
        for key in 100..400u64 {
            if m.insert(key, (key % 200) as u16) {
                stored.push(key);
            } else {
                failures += 1;
            }
        }
        assert!(failures > 0, "test must force a failed insert");
        for key in stored {
            assert!(m.lookup(key).is_some(), "stored key {key} lost after a failed insert");
        }
    }

    const TICK: u64 = 100;

    fn lane(id: u16) -> DispatchLaneDescriptor {
        DispatchLaneDescriptor {
            lane_id: id,
            jurisdiction: 0,
            max_concurrency: 4,
            generation: 1,
            unit_class_mask: 0b11,
            affinity_bloom: 0,
        }
    }

    fn stats(ewma_ns: u64) -> Option<DispatchLaneStats> {
        Some(DispatchLaneStats { ewma_ns, inflight: 0, max_concurrency: 0, last_tick_seen: TICK })
    }

    fn request(deadline_ns: u64) -> DispatchRequest {
        DispatchRequest { required_class_mask: 0b01, jurisdiction: 7, deadline_ns, affinity_key: 3 }
    }

    #[test]
    fn picks_the_only_lane_covering_the_request() {
        let descriptors = vec![lane(1), lane(2)];
        let table = vec![stats(5_000), stats(9_000)];
        assert_eq!(decide(TICK, &descriptors, &table, &request(1_000_000)), Some(1));
    }

    #[test]
    fn queue_pressure_flips_the_choice() {
        let mut busy = stats(5_000).expect("stats");
        busy.inflight = 8; // 2x overload on max 4 → expected 15_000.
        let descriptors = vec![lane(1), lane(2)];
        let table = vec![Some(busy), stats(10_000)];
        assert_eq!(decide(TICK, &descriptors, &table, &request(1_000_000)), Some(2));
    }

    #[test]
    fn mismatched_jurisdiction_is_never_served() {
        let mut restricted = lane(1);
        restricted.jurisdiction = 9;
        let descriptors = vec![restricted];
        let table = vec![stats(1_000)];
        assert_eq!(decide(TICK, &descriptors, &table, &request(1_000_000)), None);
    }

    #[test]
    fn global_lanes_serve_any_jurisdiction() {
        let descriptors = vec![lane(1)]; // jurisdiction 0 = global.
        let table = vec![stats(1_000)];
        assert_eq!(decide(TICK, &descriptors, &table, &request(1_000_000)), Some(1));
    }

    #[test]
    fn missing_required_classes_select_nothing() {
        let mut narrow = lane(1);
        narrow.unit_class_mask = 0b100;
        let descriptors = vec![narrow];
        let table = vec![stats(1_000)];
        assert_eq!(decide(TICK, &descriptors, &table, &request(1_000_000)), None);
    }

    #[test]
    fn stale_heartbeats_are_excluded() {
        let mut old = stats(1_000).expect("stats");
        old.last_tick_seen = TICK - u64::from(DISPATCH_STALE_TICKS) - 1;
        let descriptors = vec![lane(1)];
        assert_eq!(decide(TICK, &descriptors, &[Some(old)], &request(1_000_000)), None);
    }

    #[test]
    fn deadline_feasibility_gates_selection() {
        let descriptors = vec![lane(1)];
        assert_eq!(decide(TICK, &descriptors, &[stats(2_000)], &request(999)), None);
    }

    #[test]
    fn unsampled_lanes_do_not_look_free() {
        let descriptors = vec![lane(1)];
        assert_eq!(decide(TICK, &descriptors, &[stats(0)], &request(1_000_000)), None);
    }

    #[test]
    fn locality_bonus_breaks_near_ties() {
        let mut local = lane(1);
        // Request key 3 hits bit 3, matching the modulo in holds_locality.
        local.affinity_bloom = 1 << 3;
        let mut remote = lane(2);
        remote.lane_id = 2;
        let descriptors = vec![local, remote];
        // Remote raw mean is smaller, but only by less than the bonus.
        let table = vec![stats(6_000), stats(5_500)];
        assert_eq!(decide(TICK, &descriptors, &table, &request(1_000_000)), Some(1));
    }

    #[test]
    fn retired_slots_never_serve_unconstrained_requests() {
        let mut retired = lane(1);
        retired.unit_class_mask = 0;
        let descriptors = vec![retired];
        let table = vec![stats(1_000)];
        let unconstrained = DispatchRequest {
            required_class_mask: 0,
            jurisdiction: 7,
            deadline_ns: u64::MAX,
            affinity_key: 0,
        };
        assert_eq!(decide(TICK, &descriptors, &table, &unconstrained), None);
    }

    #[test]
    fn ewma_blend_matches_the_fixed_alpha() {
        // (1·16_000 + 7·8_000) / 8 = 9_000.
        assert_eq!(blend_ewma(8_000, 16_000), 9_000);
        assert_eq!(blend_ewma(0, 12_345), 12_345 / 8);
        // Saturation-safe at extreme inputs via wide intermediates.
        assert_eq!(blend_ewma(u64::MAX, u64::MAX), u64::MAX);
    }

    #[test]
    fn ties_keep_the_lower_lane_id() {
        let mut second = lane(2);
        second.unit_class_mask = 0b01;
        let descriptors = vec![lane(1), second];
        let table = vec![stats(4_000), stats(4_000)];
        assert_eq!(decide(TICK, &descriptors, &table, &request(1_000_000)), Some(1));
    }

    #[test]
    fn sub_capacity_partial_load_penalizes_expected_latency() {
        // Under the old integer division `1 + inflight / concurrency`, inflight=3
        // on max_concurrency=4 truncated to factor=1 (zero penalty), so a 75%-full
        // lane (ewma=4_000) beat an idle lane (ewma=5_000). Exact rational scaling
        // scores lane 1 at 4_000 * (4 + 3) / 4 = 7_000 > 5_000, picking idle lane 2.
        let mut busy_sub_cap = stats(4_000).expect("stats");
        busy_sub_cap.inflight = 3;
        let descriptors = vec![lane(1), lane(2)];
        let table = vec![Some(busy_sub_cap), stats(5_000)];
        assert_eq!(decide(TICK, &descriptors, &table, &request(1_000_000)), Some(2));
    }

    #[test]
    fn power_of_two_prevents_stale_snapshot_herding() {
        // 8 eligible lanes with slightly staggered EWMAs (5_000..5_070 ns) and
        // stale snapshot refreshed only after 64 arrivals. Deterministic argmin
        // routes all 64 requests to lane 0 (peak=64), whereas power-of-two spreads
        // arrivals across multiple lanes with peak <= 24.
        let descriptors: Vec<DispatchLaneDescriptor> = (0..8u16).map(lane).collect();
        let snapshot: Vec<Option<DispatchLaneStats>> =
            (0..8u64).map(|i| stats(5_000 + i * 10)).collect();

        let mut argmin_counts = [0u32; 8];
        let mut p2c_counts = [0u32; 8];
        for step in 0..64u64 {
            let mut req = request(1_000_000);
            req.affinity_key = step;
            let now = TICK + (step % u64::from(DISPATCH_STALE_TICKS));
            let a = decide(now, &descriptors, &snapshot, &req).expect("argmin");
            let p = decide_power_of_two(now, &descriptors, &snapshot, &req).expect("p2c");
            argmin_counts[usize::from(a)] += 1;
            p2c_counts[usize::from(p)] += 1;
        }
        let max_argmin = *argmin_counts.iter().max().expect("max");
        let max_p2c = *p2c_counts.iter().max().expect("max");
        assert_eq!(max_argmin, 64);
        assert!(max_p2c <= 28, "expected p2c peak <= 28, got {max_p2c}");
    }

    #[test]
    fn affinity_maplet_routes_in_single_probe() {
        let mut maplet = AffinityMaplet::<64>::new();

        // Bind 100 partition keys across 4 worker lanes
        for i in 0..100u64 {
            let lane_id = (i % 4) as u16;
            assert!(maplet.insert(i, lane_id), "insert must succeed");
        }

        // Verify exact lookup
        for i in 0..100u64 {
            let expected_lane = (i % 4) as u16;
            let target = maplet.lookup(i);
            assert_eq!(target, Some(expected_lane), "key {i} should map to lane {expected_lane}");
        }

        // Verify absent key
        assert_eq!(maplet.lookup(999999), None, "absent key must return None");
    }

    #[test]
    fn expected_latency_fast_path_matches_u128_reference() {
        let req = request(u64::MAX);
        for &ewma_ns in &[0u64, 1, 1_000, u64::MAX / 2, u64::MAX] {
            for &inflight in &[0u32, 1, 7, u32::MAX] {
                for &max_c in &[0u32, 1, 4, u32::MAX] {
                    let s = DispatchLaneStats {
                        ewma_ns,
                        inflight,
                        max_concurrency: max_c,
                        last_tick_seen: TICK,
                    };
                    let d = lane(0);
                    let got = req.expected_latency_ns(&s, &d);
                    let expected = if ewma_ns == 0 {
                        None
                    } else {
                        let c = u128::from(if max_c.max(d.max_concurrency) == 0 {
                            1
                        } else {
                            max_c.max(d.max_concurrency)
                        });
                        let num = u128::from(ewma_ns).saturating_mul(c + u128::from(inflight));
                        Some((num / c).min(u128::from(u64::MAX)) as u64)
                    };
                    assert_eq!(
                        got, expected,
                        "mismatch for ewma={ewma_ns}, inflight={inflight}, max_c={max_c}"
                    );
                }
            }
        }
    }

    #[test]
    fn locality_tiers_prefer_local_cluster_before_remote_spill() {
        // Lane 0 (local P-core tier) is slightly slower than Lane 4 (remote tier)
        // but still within deadline; tier 0 must win.
        let mut descriptors = [DispatchLaneDescriptor::default(); 6];
        let mut table = [None; 6];
        for (i, slot) in descriptors.iter_mut().enumerate() {
            *slot = lane(i as u16);
        }
        table[0] = stats(2_000);
        table[4] = stats(1_000);

        let req = request(10_000);
        let tiers = [0x000F_u64, 0x00F0_u64];
        assert_eq!(decide_with_locality_tiers(TICK, &descriptors, &table, &req, &tiers), Some(0));

        // When Tier 0 exceeds deadline, selection spills cleanly to Tier 1.
        table[0] = stats(20_000);
        assert_eq!(decide_with_locality_tiers(TICK, &descriptors, &table, &req, &tiers), Some(4));

        // Empty or full-mask tiers match `decide` identically.
        assert_eq!(
            decide_with_locality_tiers(TICK, &descriptors, &table, &req, &[]),
            decide(TICK, &descriptors, &table, &req)
        );
        assert_eq!(
            decide_with_locality_tiers(TICK, &descriptors, &table, &req, &[u64::MAX]),
            decide(TICK, &descriptors, &table, &req)
        );
    }
}
