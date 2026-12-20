# CPU and Memory Mechanical Sympathy Practices

Status: baseline
Date: 2026-12-13
Owner: Runtime Performance

## Purpose

This document adapts Ulrich Drepper's *What Every Programmer Should Know About Memory* (v1.0, 2007) to the 2026 Foundation stack.
Foundation runs Go 1.26, Rust 1.95, TypeScript, WebAssembly, and WebGPU across x86-64 and ARM64 hosts.
Mechanical sympathy aligns data structures, concurrency primitives, and memory allocation with real CPU caches, virtual memory, and interconnects.

Related docs:

- [performance_practices.md](performance_practices.md)
- [performance_lab.md](performance_lab.md)
- [coding_practices.md](coding_practices.md)
- [system_profiling_practices.md](system_profiling_practices.md)
- [foundation_benchmarks.md](foundation_benchmarks.md)
- [optimization_points.md](optimization_points.md)
- [memory_management_survey_research.md](memory_management_survey_research.md)
- [rust_runtime_practices.md](rust_runtime_practices.md)
- [security_practices.md](security_practices.md)

## Pass 1: Hardware Physics and the 2007 to 2026 Delta

Modern servers still obey the memory hierarchy laws described in 2007.
DRAM access latency in nanoseconds has barely decreased while core counts grew by one to two orders of magnitude.
Per-core memory bandwidth now tightens faster than clock frequency.

| Hardware Layer | 2007 Baseline (Drepper) | 2026 Foundation Reality | Practical Consequence |
| :--- | :--- | :--- | :--- |
| Cache line size | 64 bytes on x86-64 | 64 bytes on x86-64, 128 bytes on Apple Silicon and many ARM64 cores | Use `golang.org/x/sys/cpu.CacheLinePad` in Go and `#[repr(align(128))]` in Rust. |
| Memory topology | Front-side bus and discrete Northbridge | Integrated memory controllers, mesh rings, Infinity Fabric, and Unified Memory | Chiplets and Sub-NUMA Clustering create NUMA penalties even inside one socket. |
| DRAM row buffers | DDR2/DDR3 with 64 ms refresh intervals | DDR5, LPDDR5X, and HBM3E with multi-bank refresh | Sequential streaming hits open rows. Random strided access drops bandwidth by roughly 70%. |
| Virtual memory walks | 4-level page tables on 48-bit addresses | 4-level and 5-level page tables plus nested EPT or NPT tables in cloud VMs | TLB misses inside cloud VMs multiply page-walk cost. Huge pages pay larger gains. |
| Coherency protocol | MESI snooping over shared bus | Directory-based MESI or MOESI over multi-hop chiplet meshes | Cross-socket and cross-CCD false sharing causes 4x to 11x slowdowns under load. |
| Speculative and memory attacks | ASLR and ECC soft errors | Cache-timing side channels, SMT leakage, Rowhammer, and silent data corruption | Keep ASLR active, enforce constant-time Tier 1 crypto, and verify Tier 1 checksums. |

### Cache Geometry and the Three Miss Classes

CPU caches fail for three structural reasons:

- Compulsory misses: The core touches a cache line for the first time.
- Capacity misses: The active working set exceeds the cache size.
- Conflict misses: Multiple hot addresses map to the same cache set and evict each other.

Conflict misses occur when access strides match a multiple of `L1d_size / associativity`.
On a 32 KiB 8-way L1 data cache, a 4,096-byte stride forces all elements into one cache set.
Just nine active elements then thrash the L1 data cache.

> [!CAUTION]
> Do not allocate power-of-two arrays or structs whose hot stride matches 4,096 bytes.
> Set-associative conflict misses degrade throughput by more than 3x inside L1 capacity.

### MESI Coherency and Request For Ownership

A cache line can exist in `Shared` (`S`) state across many cores simultaneously.
A line in `Modified` (`M`) state exists in at most one core cache.
When a core writes to a shared line, the core issues a Request For Ownership (RFO).
All sibling cores invalidate their copies before the write completes.

False sharing happens when two cores write independent variables on the same cache line.
Even a single-socket shared-L2 development machine can hide mild false sharing.
Multi-socket or multi-CCD production hosts amplify the same defect by 4x to 11x.

## Pass 2: Optimizations, Methodologies, and Controlled Hacks

Apply these rules only when a benchmark or profile proves the path is hot.
Every optimization must preserve tenant isolation, correlation IDs, bounded work, and fallback semantics.

### 1. Four-Tier Variable Cadence Isolation

Classify fields inside hot shared structs into four access tiers:

1. Immutable and init-once configuration: Place at struct offset 0 so all cores keep the line in MESI `S` state.
2. Read-mostly pointers and limits: Place in a separate cache line updated only on rare transitions.
3. Co-mutated read-write fields: Group fields updated under the same lock on one cache line.
4. Contended per-shard or per-worker counters: Pad each element to a full cache line.

In Go, separate tiers with `_ cpu.CacheLinePad` from `golang.org/x/sys/cpu`.
Do not hardcode `[64]byte` padding, because ARM64 and Apple Silicon use 128-byte cache lines.
In Rust, annotate contended shard structs with `#[repr(align(128))]`.
Do not pad per-record map entries or high-cardinality row values, because padding multiplies memory footprint.

### 2. Lock-Free Read Publication Over RWMutex Reader Counters

A Go `sync.RWMutex` increments and decrements a shared atomic reader count on every `RLock` and `RUnlock`.
Under parallel read traffic across many cores, `RLock` bounces that single cache line in MESI `M` state.
When mutations are rare and bounded, publish an immutable snapshot through `atomic.Pointer[T]` (Go) or `ArcSwap` (Rust).
Readers perform a single load on a shared MESI `S` line with zero cache-line invalidations.

Guard every copy-on-write snapshot structure with an explicit size bound (for example, `defaultMaxProjections` in `server-kit/go/hermes`).
Keep writer-side complexity visible in tests so rare registrations cannot silently grow unbounded.

### 3. Native Atomic Arithmetic Over CAS Loops and Safe Reclamation

Prefer direct atomic instructions (`atomic.Int64.Add`, `fetch_add`) over compare-and-swap (CAS) retry loops for counters and gauges.
A CAS loop loads in `S` state, upgrades to `M` via RFO, and retries when another core wins.
Under multi-core contention, native atomic addition runs up to 3.4x faster than a CAS loop.
When a CAS loop is required (for example, bounded slot acquisition or EWMA updates), exit early when the computed next value equals the current value.
Skipping a no-op CAS avoids a pointless RFO bus transaction.

> [!WARNING]
> Do not dereference reclaimed lock-free nodes in raw pointer code without safe reclamation.
> Even double-width CAS with a generation tag crashes on use-after-free reads.

Use Go garbage collection, epoch-gated reclamation (`runtime-sdk/rust/crates/ovrt-core/src/epoch.rs`), or fixed generation-and-refcount slot tables (`NativeGpuSlot`).
Avoid hardware transactional memory (for example, Intel TSX), because modern CPUs disable or mitigate TSX for speculative side channels.

#### Hierarchical Bitmask Invariants and Unconditional Parent RMW

Hierarchical 64-bit bitmasks (`ovrt_native::BitmaskScheduler`) index up to 64 subtrees per priority level with O(1) bit scans.
Follow four rules when you maintain a lock-free bitmask hierarchy:

1. **A set bit may lie; a cleared bit may not**: Publish bits bottom-up (slot, then leaf mask, then root mask). Never leave a parent bit clear while child work exists.
2. **Repair parent bits unconditionally**: After clearing an empty parent bit (`fetch_and` with `AcqRel`), re-check the child mask (`Acquire`). If work exists, restore the parent bit with an unconditional `fetch_or` (`Release`). Never guard a parent repair with a separate load of the parent, because ARM64 and RC11 store buffers can strand work.
3. **Use explicit `SeqCst` fences for cross-variable Dekker barriers**: When waking parked workers via an `idle_mask`, place `fence(Ordering::SeqCst)` between the publish store and the `idle_mask` load, and on the worker between setting `idle_mask` and re-checking root work. Verify every protocol under `make test-rust-loom`.
4. **Keep the uncontended fast path L1d-hot**: Probe `trailing_zeros()` first so local loops reuse one hot slot. Apply an odd rotated stride only after an atomic RMW collision.

### 4. Critical-Word Offset 0, Hot/Cold Splitting, and GC Bitmap Layout

CPUs fetch a cache line using critical-word-first delivery and early restart.
Place the critical lookup pointer, state tag, or hot key at offset 0 of a hot struct.
Access sequential struct fields in declaration order so the hardware burst overlaps computation.

Split cold fields out of hot scan structs into separate arrays or sidecar tables.
Structure-of-arrays layouts (`hermes.ColumnarTable`, `ovrt_core::SoABTreeMap`) load only queried columns into L1 and L2 caches.
In Go structs stored in large slices or maps, group pointer-containing fields before scalar fields.
Grouping pointers first lets the Go garbage collector stop scanning the struct bitmap early.
Verify alignment and separation in unit tests with `reflect.TypeFor[T]().Size()` and `FieldByName(...).Offset`.

### 5. Cache Blocking, Tiling, and Memory Bandwidth Saturation

For matrix, vector, or columnar reductions, tile loops to fit L1d and the per-core fair share of the last-level cache (`LLC_size / shared_cpu_count`).
Loop interchange and cache-line-sized tiling eliminate non-unit strides with zero extra memory.
Remember the memory bandwidth wall: once working sets exceed LLC capacity, extra threads saturate memory channels without raising throughput.
Match worker pool sizes to performance-core counts and measured scaling knees (see [foundation_benchmarks.md](foundation_benchmarks.md)).

### 6. Non-Temporal Streaming and Write-Combining Hazards

Non-temporal stores (`movntdq` followed by `sfence`) and non-temporal loads bypass CPU caches for streaming buffers larger than LLC.
Use non-temporal instructions only inside isolated, benchmark-proven assembly or SIMD kernels.

> [!CAUTION]
> Do not use non-temporal writes for strided or partial-line updates.
> Broken write-combining buffers run roughly 25% slower than ordinary cached writes.

Always issue an explicit store fence after non-temporal writes before publishing completion to another thread or device.

### 7. Instruction Cache Compactness, Cold Outlining, and PGO

Keep hot inner loops small so they stay inside L1i and the micro-op cache.
Avoid forcing inline expansion on large helpers called from many hot sites.
Move error formatting, logging, and rare fallback paths out of the linear hot path.
In Rust, mark rare failure paths with `#[cold]` and `#[inline(never)]`.
In Go, extract complex cold branches into separate helper functions.

Use Profile-Guided Optimization (`make profile-pgo`, `-pgo=default.pgo`) only with representative production profiles.
Wrong profiles misplace hot code blocks and regress shared library performance.

### 8. Hardware Prefetch Boundaries and Software Prefetch Verification

Hardware stride prefetchers trigger after two or more regular misses within a single virtual page.
Hardware prefetchers stop at every 4 KiB page boundary to avoid speculative page faults.
Using 2 MiB huge pages removes 511 out of 512 prefetch boundaries on large contiguous scans.

Do not add manual software prefetch intrinsics without hardware counter evidence.
Verify both useful-prefetch and late-prefetch ratios before keeping any manual prefetch instruction.

### 9. Virtual Memory, Inward Page Alignment for THP, and Pre-Faulting

Use 2 MiB transparent huge pages (`MADV_HUGEPAGE`) on Linux for contiguous mappings and arena slabs of 2 MiB or larger.
Linux `madvise` requires page-aligned start addresses and rejects unaligned buffers with `EINVAL`.
Before calling `unix.Madvise` on a Go slice, trim the slice inward to whole OS page boundaries (`server-kit/go/scratch/arena.go` `pageAlignedSubslice`).
In Rust, advise `libc::MADV_HUGEPAGE` on `MAP_SHARED` mappings of at least 2 MiB (`runtime-sdk/rust/crates/ovrt-core/src/mapping.rs`).

Warm large shared mappings at startup by writing one byte per page (`runtime-sdk/go/runtimehost/warmup.go`) so minor page faults never hit the first user request.
On multi-socket Linux servers, pin worker pools and memory bindings (`MPOL_BIND` or `MPOL_INTERLEAVE`) only after NUMA profiling confirms remote-hop overhead.

### 10. Allocator Locality, Fixed Rings, Composite Keys, and Aligned Arenas

General-purpose heap allocators add metadata headers and alignment padding around small objects.
Small scattered heap allocations waste up to 50% of effective cache and prefetch bandwidth.
Replace per-call allocations on hot paths with three Foundation primitives:

- Fixed circular ring buffers: Overwrite in place at a head index instead of reslicing (`s = s[1:]`) and appending (`server-kit/go/wsmetrics/wsmetrics.go`).
- Composite struct map keys: Key bounded telemetry maps by value structs (`httpRequestKey`, `opStateKey`, `tripleKey`) and format display strings only on `Snapshot()` (`server-kit/go/observability/collector.go`).
- Aligned linear scratch arenas: Use `scratch.Arena.AllocAligned`, `scratch.AllocSliceAligned`, and `ovrt_core::ScratchArena::alloc_bytes_aligned` when SIMD lanes or cache-line isolation require 16-byte to 4,096-byte alignment.

## Pass 3: Security and Mechanical Sympathy Controls

Performance optimizations must strengthen or preserve security boundaries.
Never trade isolation or cryptographic safety for microbenchmark gains.

1. **Preserve ASLR**: Keep Address Space Layout Randomization enabled in production binaries and containers. Do not disable ASLR to save page-directory cache entries.
2. **Enforce W^X and ban self-modifying code**: Never generate or patch executable instructions in writable data pages. Self-modifying code breaks W^X memory protection and stalls the L1i pipeline.
3. **Protect Tier 1 secrets from cache-timing and SMT side channels**: Use constant-time primitives (`crypto/subtle`) for token, HMAC, and signature checks (`server-kit/go/auth`, `server-kit/go/security`). Never index lookup tables or branch on secret bytes. Avoid co-locating untrusted compute workloads on the same physical SMT core as key-signing services.
4. **Preserve tenant-safe buffer clearing**: Eliminate only proven redundant memsets on unexposed scratch space. Always zero or overwrite buffers that carried tenant secrets or cross-tenant payloads before pool reuse.
5. **Prevent microarchitectural denial of service**: Bound every rate-limiter shard, map cardinality, retry count, and CAS loop (`CP-02`). Unbounded hash maps and unpadded shared locks let hostile traffic trigger page-fault storms or cross-core RFO saturation.
6. **Protect Tier 1 durability against memory and storage corruption**: Rely on ECC memory in production hosts and maintain explicit application checksums (`HCS2`, transfer digests, money integer bounds) for critical state.

> [!WARNING]
> Do not skip tenant-safe zeroing or constant-time comparisons to shave nanoseconds.
> Side-channel leaks and cross-tenant data exposure violate Tier 1 security invariants.

## Pass 4: Hardware-Counter Ratio Playbook and Cross-Reference Matrix

Raw event counts mislead without a normalizing denominator.
Evaluate Linux `perf stat` and platform counter captures using ratios derived from Drepper Appendix B.3:

| Diagnostic Ratio | Formula | Healthy Direction | Action When Elevated |
| :--- | :--- | :--- | :--- |
| Cycles Per Instruction (CPI) | `cycles / instructions` | Lower (below 1.0 on simple loops) | Inspect stall breakdown: backend memory, branch misses, or frontend L1i. |
| L1d Miss Rate | `L1-dcache-load-misses / L1-dcache-loads` | Lower (below 2% on sequential loops) | Check stride, struct packing, hot/cold splitting, or conflict-miss powers of two. |
| LLC Miss Rate | `LLC-load-misses / LLC-loads` | Lower | Reduce working-set size, apply cache blocking, or switch to columnar SoA layout. |
| DTLB Miss Rate | `dTLB-load-misses / dTLB-loads` | Lower (below 0.5%) | Enable 2 MiB THP with inward page alignment, reuse arenas, and compact allocations. |
| ITLB / L1i Miss Rate | `L1-icache-load-misses / instructions` | Lower | Outline cold error paths, trim excessive inlining, and evaluate representative PGO. |
| Branch Misprediction Rate | `branch-misses / branches` | Lower (below 1% in inner loops) | Hoist invariant checks, sort or partition by tag, or evaluate branchless SWAR kernels. |
| Page Fault Rate | `(minor-faults + major-faults) / requests` | Near zero in steady state | Pre-fault shared mappings at startup and eliminate per-request large buffer churn. |
| Heap Allocation Churn | `B/op` and `allocs/op` (`-benchmem`) | Zero on audited hot paths | Apply the four-tier allocation ladder, fixed rings, and composite struct map keys. |

NOTE: Sampling profilers exhibit instruction-pointer skid on out-of-order CPUs.
Use PEBS (`:pp` or `:ppp`) on Linux Intel hosts, IBS on AMD hosts, or `go test -bench -benchmem` plus `reflect` layout guards for deterministic verification.
macOS captures are never evidence for Linux counter claims (see [system_profiling_practices.md](system_profiling_practices.md)).

### Foundation Keyword-to-Lane Matrix

| Foundation Keyword / Package | Mechanical Sympathy Mechanism | Primary File | Guardrail |
| :--- | :--- | :--- | :--- |
| `security.RateLimiter` | Cache-line padded `[16]rateShard` plus read-only config isolation | `server-kit/go/security/rate_limiter.go` | `TestRateLimiterCacheLineIsolation` |
| `security.TrafficLimiter` | Cache-line padded `classStats` per traffic budget | `server-kit/go/security/traffic_limiter.go` | `TestTrafficLimiterCacheLineIsolation` |
| `bootstrap.AdaptiveConcurrencyController` | Seven-band cadence padding plus early-exit no-op EWMA CAS | `server-kit/go/bootstrap/adaptive_limiter.go` | `TestAdaptiveConcurrencyControllerCacheLineIsolation` |
| `hermes.Store` and `partition` | COW `projectionsSnap`, atomic `obsCount`, and reader/writer cache-line split | `server-kit/go/hermes/store.go` | `TestStoreAndPartitionCacheLineIsolation` |
| `wsmetrics.Collector` | Fixed circular latency ring plus O(N log N) `slices.Sort` | `server-kit/go/wsmetrics/wsmetrics.go` | `TestRecordLatencyZeroAllocSteadyState` |
| `observability.Collector` | Composite struct keys (`httpRequestKey`, `opStateKey`, `tripleKey`) | `server-kit/go/observability/collector.go` | `TestRecordHotPathsDoNotAllocate` |
| `scratch.Arena` | `AllocAligned`, `AllocSliceAligned`, and inward page-aligned `AdviseHugePage` | `server-kit/go/scratch/arena.go` | `TestArena_AllocAligned`, `TestPageAlignedSubslice` (100% coverage) |
| `ovrt_core::SharedMapping` | Linux `MADV_HUGEPAGE` on 2 MiB+ `MAP_SHARED` mappings | `runtime-sdk/rust/crates/ovrt-core/src/mapping.rs` | `cargo clippy` unsafe-doc gate and mapping tests |
| `ovrt_core::ScratchArena` | Real-pointer `alloc_bytes_aligned` (power of two up to 4,096 bytes) | `runtime-sdk/rust/crates/ovrt-core/src/scratch.rs` | `test_scratch_arena_alloc_bytes_aligned` |
| `hermes.ColumnarTable` | Structure-of-arrays contiguous vectors, SWAR, and opt-in Go SIMD | `server-kit/go/hermes/columnar_table.go` | `make bench-simd` and `BenchmarkHermesColumnarBitmapFilterSum` |
| `runtimehost` warmup | Pre-fault shared memory pages at pool startup | `runtime-sdk/go/runtimehost/warmup.go` | `transport_evidence_test.go` |
| `runtimehost.ProcessPool` | Cache-line padded 64-bit `busyMask` with O(1) idle bit scan | `runtime-sdk/go/runtimehost/process_pool.go` | `TestProcessPoolCacheLineIsolation` and `TestProcessPoolBusyMaskSelectsIdleWorkerAndClearsAfterUnlock` |
| `ovrt_native::BitmaskScheduler` | 128-byte aligned subtrees, 4-priority bitmasks, idle-mask wake, and in-place boost | `runtime-sdk/rust/crates/ovrt-native/src/scheduler.rs` | `make test-rust-loom` and `scheduler_bench` |
| `ovrt_dispatch::decide_with_locality_tiers` | Pure zero-allocation locality tier masks (Rust and Go parity) | `runtime-sdk/rust/crates/ovrt-dispatch/src/decide.rs` | `locality_tiers_prefer_local_cluster_before_remote_spill` and `TestDecideWithLocalityTiersPrefersLocalClusterAndSpillsOnPressure` |
| `browser-host` `SabBitmaskQueue` | 128-byte strided `SharedArrayBuffer` 4-priority bitmask queue and `idleMask` | `runtime-sdk/ts/browser-host/src/sabBitmaskQueue.ts` | `sabBitmaskQueue.test.ts` (4-thread `Atomics.wait`) and `browserScheduler.bench.ts` |
| `browser-host` `RuntimeWorkerPool` | Zero-allocation 32-bit `readyMask` and `idleMask` worker selection | `runtime-sdk/ts/browser-host/src/runtimeWorkerPool.ts` | `runtimeWorkerPool.test.ts` and `browserScheduler.bench.ts` |
| `browser-host` `frameClock` & `GpuComputeScheduler` | 4-band priority bitmasks, frame/duty budgets, and starvation aging | `runtime-sdk/ts/browser-host/src/gpuComputeScheduler.ts` | `frameClock.test.ts` and `gpuComputeScheduler.test.ts` |

### Measured 2026-12-13 Verification Summary

All Go measurements ran warm (`-count=3 -benchmem`) on Apple M1 Pro (`darwin/arm64`, 8 cores, 128-byte cache lines, Go 1.26).
Full benchmark commands and ranges live in [foundation_benchmarks.md](foundation_benchmarks.md).

| Benchmark | Before (3-run range) | After (3-run range) | Allocation Change | Speedup |
| :--- | :--- | :--- | :--- | :--- |
| `security/RateLimiterAllow_DisjointShardsParallel` | `56.63–60.16 ns/op` | `11.90–14.46 ns/op` | `0 -> 0 B/op` | `~4.8x` |
| `security/TrafficLimiter_ParallelMixedClasses` | `31.05–32.64 ns/op` | `24.74–26.98 ns/op` | `10 -> 9–11 B/op` | `~1.24x` |
| `bootstrap/AdaptiveLimiter_AllowReleaseParallel` | `358.4–375.0 ns/op` | `258.6–262.8 ns/op` | `0 -> 0 B/op` | `~1.4x` |
| `hermes/ConcurrentReadWrite` | `145.7–160.1 ns/op` | `77.14–82.07 ns/op` | `79–82 -> 69–72 B/op` | `~1.9x` |
| `hermes/ConcurrentReadWrite_PrebuiltKeys` | `133.5–140.9 ns/op` | `54.06–57.47 ns/op` | `62–64 -> 45–49 B/op` | `~2.4x` |
| `wsmetrics/RecordLatency_SteadyState` | `21.99–24.95 ns/op` | `19.77–20.77 ns/op` | `22 -> 0 B/op` | `~1.15x`, zero churn |
| `wsmetrics/Snapshot_FullLatencyRing` | `371,763–375,131 ns/op` | `12,131–12,861 ns/op` | `8192 -> 8192 B/op` | `~30x` |
| `observability/Collector_HotPaths/HTTPRequest` | `53.90–58.80 ns/op` | `28.13–28.50 ns/op` | `24 B (1 alloc) -> 0 B (0)` | `~2.0x` |
| `observability/Collector_HotPaths/Dispatch` | `57.32–59.34 ns/op` | `41.70–41.96 ns/op` | `48 B (1 alloc) -> 0 B (0)` | `~1.4x` |
| `observability/Collector_HotPaths/Worker` | `51.64–53.67 ns/op` | `29.54–31.10 ns/op` | `24 B (1 alloc) -> 0 B (0)` | `~1.7x` |
| `observability/Collector_HotPaths/Concurrency` | `50.63–54.21 ns/op` | `29.24–30.21 ns/op` | `32 B (1 alloc) -> 0 B (0)` | `~1.8x` |
| `observability/Collector_HotPaths/ConcurrencyGauge` | `39.82–41.35 ns/op` | `29.72–30.47 ns/op` | `16 B (1 alloc) -> 0 B (0)` | `~1.35x` |
| `observability/Collector_HotPaths/ConcurrencyDuration` | `59.91–62.56 ns/op` | `49.67–49.90 ns/op` | `24 B (1 alloc) -> 0 B (0)` | `~1.24x` |
| `scratch/ScratchArena_AllocAligned64B` | New baseline | `3.969–4.051 ns/op` | `0 B/op, 0 allocs/op` | Aligned fast path |

### Candidate Control Proposal (CP-50, Supervised Promotion)

`tooling/practice_controls.psv` and `tooling/scripts/coding_practices_check.sh` are protected by `tooling/enforcement_manifest.tsv`.
Until a human architect runs the supervised update gate (`HUMAN_SUPERVISED_CHECK_UPDATE=1`), active rules reside under `CP-07` and `CP-46` in [coding_practices.md](coding_practices.md).

Proposed row for `tooling/practice_controls.psv`:

```text
CP-50|docs/memory_cpu_sympathy_practices.md|performance|high|partial|script:tooling/scripts/coding_practices_check.sh;review|cache-line-layout-and-thp-guard|yes
```

Proposed static checks for `tooling/scripts/coding_practices_check.sh`:

1. Flag hardcoded `[64]byte` or `[128]byte` padding fields named `pad` or `_` in Go structs where `cpu.CacheLinePad` belongs.
2. Flag raw `unix.Madvise(..., unix.MADV_HUGEPAGE)` calls outside audited page-alignment helpers.
3. Require `reflect`-based layout isolation tests (`CP-38`) on any new sharded mutex or atomic counter array in `server-kit/go`.
