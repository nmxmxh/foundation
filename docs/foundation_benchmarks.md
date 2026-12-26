# Foundation Benchmarks

Status: active reference
Date: 2026-10-16
Owner: Platform Architecture

This document holds the current benchmark results for the main Foundation
lanes. It states what each lane costs today and what the number proves.

The full history is in `info/benchmarks_archive.md`. That archive holds every
superseded run, every rejected approach, and the reasoning behind each result.
Read the archive when you need to know why a lane has its present shape.

## Purpose

Foundation performance work is not one transport bet. The architecture uses a
ladder of lanes, from cheapest to most general:

1. same-process direct typed dispatch
2. fixed binary frame codecs and borrowed frame views
3. generated protobuf for typed network payloads
4. gRPC for cross-host or polyglot process boundaries
5. JSON envelopes as compatibility adapters only
6. native `ffi` or `shm` for trusted same-host hot units
7. browser worker with WASM and `SharedArrayBuffer`

The benchmarks keep that ladder honest. The fastest lane must not pay network
or JSON costs. The compatibility lane must stay visibly more expensive than the
binary lanes.

Benchmarks do not replace architecture invariants. Hard bounds and correctness
properties are behavior, and they need tests. See `tla_architecture_practices.md`.

## How to run

From the repository root:

```bash
make test-bench-history
make test-bench
make test-bench-runtime-layers
FOUNDATION_NATIVE_SKIP_BASELINE=1 tooling/scripts/native_benchmark.sh .
make test-service-backed
make test-load-research
make test-service-backed-load
```

Set `PROFILE=1` to write CPU and heap profiles.
History captures use a dated directory beside the log. Direct runs default to
`/tmp/ovasabi-foundation-profiles`. Set `PROFILE_DIR` to override either location.

## What the numbers mean

| Metric | Meaning | Better |
| :--- | :--- | :--- |
| `ns/op` | Average nanoseconds per operation. | Lower |
| `B/op` | Heap bytes allocated per operation. | Lower |
| `allocs/op` | Heap allocation count per operation. | Lower |
| `hz` | Operations per second, from Vitest. | Higher |
| `p50`, `p95`, `p99` | Latency distribution in nanoseconds. | Lower |
| `rme` | Relative margin of error. Large values mean a noisy result. | Lower |

Allocation count usually matters more than byte count for tail latency.
Allocation count drives allocator and garbage-collector pressure.

### Statistical rules

These rules come from `mathematical_practices.md` (control `MATH-01`). Results
that break them are not comparable.

1. All percentiles use the nearest-rank method, rank `⌈p/100 · n⌉`. Do not mix
   nearest-rank and interpolated percentiles in one table.
2. Sample floors: p95 needs `n ≥ 100`. p99 needs `n ≥ 1000`. p999 needs
   `n ≥ 10000`. Below the floor, the tail value is the maximum in disguise.
3. Report variance with any gating tail metric. Compare distributions, not
   single tail points.
4. Validate float reductions against a scalar reference with a tolerance that
   scales with `n`. Never use bit-equality, because float addition is not
   associative.

## Results by lane

### River background worker and Postgres COPY ingestion: 2026-10-30

This pass changed the worker lane (`worker.Engine` with River on PostgreSQL 18).
Inline payloads up to 64 KiB skip the sidecar query.
Batches without uniqueness use `client.InsertManyFastTx` (Postgres `COPY FROM`).
`worker.Job` uses a single-pass JSON encoder and decoder without reflection.

Machine: Apple M1 Pro, `darwin/arm64`, Go 1.26.6, PostgreSQL 18 (tmpfs container).
Source: `server-kit/go/servicebacked/river_bench_test.go` (build tag `servicebacked`).

| Benchmark | Before | After | Memory and allocations (before → after) |
| :--- | ---: | ---: | :--- |
| `ServiceBackedRiver_EnqueueMany64` | 93.30 ms (sequential) | 2.30 ms (`COPY FROM`) | 1.11 MB → 210 KB; 10,968 → 1,548 allocs |
| `ServiceBackedRiver_EnqueueInlineRawPayload` | 2.88 ms (sidecar) | 1.03 ms | 16.8 KB → 12.5 KB; 187 → 171 allocs |
| `ServiceBackedRiver_EnqueueSingle` | 1.53 ms | 1.02 ms | 12.2 KB → 12.1 KB; 171 → 170 allocs |
| `Job_ArgsSerialization` | 1,867 ns | 839 ns | 864 B → 672 B; 6 → 5 allocs |
| `Job_ArgsDeserialization` | 4,275 ns | 2,669 ns | 1,920 B → 1,968 B; 15 → 11 allocs |
| `ServiceBackedRiver_WorkerDrainThroughput` | 28,781 allocs | 14,186 allocs | 5.78 MB → 3.15 MB |

Corrections made on 2026-11-01 (branch `harden/perf-review-2026-10-31`):

1. The River bridge marked an idempotency key before the handler ran. A failed attempt's retry then completed as a dedup hit. Keys are now marked after success only.
2. `IdempotencyKey` did not carry `river:"unique"`, so River hashed all arguments, including `created_at`. Cross-replica deduplication did not work. The tag is now present.
3. Raw payloads were inlined when they only started and ended with braces. Inlining now requires `json.Valid`.
4. Inside a transaction, a failed `COPY` batch is returned. The old fallback retried in an aborted transaction.
5. The enqueue numbers above predate these fixes. The fixes do not change the measured paths; re-run the service-backed lane to confirm.

### Full-lifecycle pool isolation, hybrid group commit, and adaptive concurrency: 2026-11-30

This pass pairs dedicated River pools (`database.NewRiverPool`), pool-scaled hybrid group commit (`database.HybridThresholdForPool`, `eventlog.AppendBatch`, `worker.Engine.EnqueueManyTx`), and CP-16 adaptive concurrency (`bootstrap.AdaptiveConcurrencyController` with a 125 ms default target).

Machine: Apple M1 Pro, `darwin/arm64`, Go 1.26.6, PostgreSQL 18 (Docker tmpfs container), Redis 8 (Docker container).
Source: `server-kit/go/servicebacked/lifecycle_stress_test.go` (build tag `servicebacked`).

#### 1. 16-connection concurrency ramp (2 s budget, 16 River workers)

| Mode | C = 100 ops/s (p95) | C = 250 ops/s (p95) | C = 500 ops/s (p95) | C = 1,000 ops/s (p95) | Errors |
| :--- | ---: | ---: | ---: | ---: | :--- |
| `baseline_shared` | 3,068.7 (35.90 ms) | 2,989.2 (83.13 ms) | 2,911.2 (186.71 ms) | 3,094.4 (332.93 ms) | 0.0% |
| `isolated_direct` | 3,180.8 (34.22 ms) | 2,360.9 (133.12 ms) | 2,805.0 (194.84 ms) | 1,625.6 (256.42 ms) | 58.1% at C = 1,000 (`acquire_timeout`) |
| `isolated_hybrid_gc` | 7,401.1 (27.24 ms) | 9,828.5 (30.04 ms) | 8,409.4 (80.47 ms) | 22,176.2 (48.75 ms) | 0.0% |
| `isolated_hybrid_gc_adaptive` | 7,394.5 (23.12 ms) | 6,836.9 (72.16 ms) | 14,441.5 (49.54 ms) | 13,397.7 (100.04 ms) | 4.8% at C = 750, 19.4% at C = 1,000 (`concurrency_limit`) |

#### 2. 8-connection constrained pool under 75 ms and 125 ms SLO budgets

| Budget | Mode | C = 100 ops/s (p95, err) | C = 200 ops/s (p95, err) | C = 400 ops/s (p95, err) |
| :--- | :--- | ---: | ---: | ---: |
| 75 ms | `baseline_shared` | 2,283.1 (46.20 ms, 0.0%) | 1,315.1 (72.11 ms, 50.5%) | 715.5 (72.61 ms, 86.5%) |
| 75 ms | `isolated_direct` | 2,472.7 (41.06 ms, 0.0%) | 1,115.5 (69.43 ms, 58.0%) | 767.8 (73.07 ms, 85.5%) |
| 75 ms | `isolated_hybrid_gc` | 6,855.2 (16.59 ms, 0.0%) | 8,243.8 (26.73 ms, 0.0%) | 13,254.0 (32.75 ms, 0.0%) |
| 75 ms | `isolated_hybrid_gc_bounded` (64 cap) | 2,240.9 (73.27 ms, 17.5%) | 6,228.3 (23.47 ms, 28.0%) | 6,651.1 (27.66 ms, 56.0%) |
| 75 ms | `isolated_hybrid_gc_adaptive` | 6,339.6 (28.30 ms, 0.0%) | 7,141.5 (35.43 ms, 0.0%) | 9,898.8 (45.99 ms, 6.9% shed) |
| 125 ms | `baseline_shared` | 2,336.1 (44.52 ms, 0.0%) | 1,073.3 (117.17 ms, 37.0%) | 1,223.6 (115.62 ms, 61.6%) |
| 125 ms | `isolated_direct` | 2,329.7 (44.66 ms, 0.0%) | 2,348.8 (89.32 ms, 0.0%) | 1,112.1 (119.57 ms, 65.1%) |
| 125 ms | `isolated_hybrid_gc` | 6,171.8 (18.77 ms, 0.0%) | 8,773.5 (23.67 ms, 0.0%) | 13,395.3 (31.56 ms, 0.0%) |
| 125 ms | `isolated_hybrid_gc_bounded` (64 cap) | 5,279.3 (24.48 ms, 0.0%) | 7,917.4 (26.39 ms, 5.0%) | 5,484.6 (29.68 ms, 64.8%) |
| 125 ms | `isolated_hybrid_gc_adaptive` | 5,371.6 (30.46 ms, 0.0%) | 9,226.1 (40.12 ms, 0.0%) | 13,233.9 (59.65 ms, 0.0%) |

#### 3. Adaptive limiter microbenchmark

- `BenchmarkAdaptiveLimiter_AllowRelease-8`: `20.38` to `21.50 ns/op`, `0 B/op`, `0 allocs/op` (3 runs, Apple M1 Pro).

Limits of this evidence (adversarial review, 2026-11-30):

1. **The modes do not have equal connections.** Each `isolated_*` mode opens a second pool. At 16 connections it holds 32, and the baseline holds 16.
2. **Each cell is one run.** From 250 callers, a cell is 2 operations for each caller. The 22,176 ops/s cell is 2,000 operations, or about 90 ms. Treat a difference below 2x as noise.
3. **Pool isolation alone does not improve throughput here.** `isolated_direct` is below `baseline_shared` at 250, 500, and 1,000 callers. The template isolates River because the domain pool has a request statement timeout. Speed is not the reason.
4. **The group commit gain is for the full harness.** The harness also batches `eventlog.AppendBatch` and `EnqueueManyTx`. The template groups only `UpsertRecord`.
5. **The adaptive rows predate four limiter fixes.** The old limiter lost a slot for each handler panic. It fell to its floor at 0.2% timeouts. It counted the rate limiter wait as latency, and fast errors hid slow calls. Re-run the lane before you use these rows.

Observations:

- Scaling the hybrid threshold by pool size (`min(max(MaxConns/2, 1), 16)`) keeps unbatched calls from saturating small pools. The old floor of 4 was equal to or above the size of a pool of 4 or less.
- At 400 concurrent callers on 8 connections, group commit keeps 0.0% errors where the shared baseline fails 61.6% to 86.5%.
- The default `AcquireTimeout` stays at 250 ms. The 125 ms value is the adaptive latency target, and no run compared the two timeouts.

### Metadata tag normalization and stack duplicate index: 2026-11-30

Machine: Apple M1 Pro, `darwin/arm64`, Go 1.26.11. Compared with a worktree of commit `577fca4`.

| Benchmark | Before | After |
| :--- | ---: | ---: |
| `NormalizeStringSet/Small6` | 2,425 to 2,479 ns, 20 allocs | 493 to 495 ns, 2 allocs |
| `NormalizeStringSet/Medium24` | 14,602 to 14,678 ns, 145 allocs | 2,472 to 2,482 ns, 1 alloc |
| `BuildBatchDeleteInput_Medium32` | 2,117 to 2,596 ns | 1,836 to 2,073 ns |

Two regular expressions for each tag were the cost, not the duplicate check. A canonical tag now skips both. `FuzzNormalizeTagPart` compares the fast path with the old pipeline.

`scratch.StackIndex` replaces `scratch.StackStringSet`. It holds 136 bytes instead of 2,200 bytes. At 5 rows it takes 37 ns, and the old set took 81 ns.

### Full-lifecycle concurrency, parallelism tuning, and chaos ramp to failure: 2026-10-30

This pass measures concurrency, throughput, latency percentiles, variance (RSD), and error distributions through the complete Nervous System lifecycle.
The execution path exercises client ingress, auth guards, atomic transactions, event logging, worker execution, projection tailing, and real-time client delivery:
`Ingress -> Auth / Security -> Postgres 18 Tx (State + Event Log + River Job) -> Immediate Response -> River Worker (Scratch Arena + TxMetadataStore) -> Redis 8 Stream -> Hermes Columnar Projection -> Redis 8 PubSub -> WebSocket Delivery`.

Machine: Apple M1 Pro, `darwin/arm64`, Go 1.26.6, PostgreSQL 18 (isolated container), Redis 8 (isolated container).

#### 1. Concurrency and parallelism ramp (pool capacity: 16 connections, 16 river workers)

| Concurrency (C) | Total Ops | Success | Failures | Throughput (ops/s) | p50 (ms) | p95 (ms) | p99 (ms) | Max (ms) | Mean (ms) | RSD (%) | Failure Mode |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| 1 | 20 | 20 | 0 | 310.5 | 2.54 | 7.06 | 7.06 | 7.99 | 3.19 | 56.2% | None (100% OK) |
| 10 | 40 | 40 | 0 | 1,143.4 | 6.04 | 21.19 | 24.00 | 26.54 | 8.44 | 66.0% | None (100% OK) |
| 50 | 200 | 200 | 0 | 2,024.5 | 21.66 | 35.32 | 36.42 | 39.16 | 22.74 | 29.7% | None (100% OK) |
| 100 | 400 | 400 | 0 | 2,145.3 | 41.73 | 64.47 | 66.30 | 68.21 | 41.95 | 35.2% | None (100% OK) |
| 250 | 500 | 500 | 0 | 2,853.9 | 80.21 | 88.84 | 89.75 | 90.72 | 67.61 | 36.4% | None (100% OK) |
| 500 | 1,000 | 1,000 | 0 | 2,355.4 | 184.45 | 222.65 | 233.17 | 235.06 | 153.47 | 44.7% | None (100% OK) |
| 750 | 1,500 | 1,500 | 0 | 2,821.4 | 255.86 | 263.73 | 265.97 | 267.56 | 201.41 | 39.4% | None (100% OK) |
| 1,000 | 2,000 | 2,000 | 0 | 2,870.3 | 332.89 | 356.12 | 357.60 | 358.70 | 259.50 | 42.1% | None (100% OK) |

Observations:

- At C = 1,000 goroutines on 16 database connections, throughput was 2,870 ops/s with zero errors (n = 2,000).
- Throughput flattens above C = 250. The 16-connection pool is the limit, not the request path.
- RSD stays between 29.7% and 66.0%. Single runs are noisy; compare rows only after repeats.

#### 2. Ramp to failure under strict service level objective (75 ms budget, 8 pool connections)

| Concurrency (C) | Total Ops | Success | Failures | Error Rate (%) | Throughput (ops/s) | p50 (ms) | p95 (ms) | Max (ms) | Failure Mode |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| 10 | 40 | 40 | 0 | 0.0% | 1,296.2 | 6.10 | 14.38 | 14.91 | None (100% OK) |
| 50 | 100 | 100 | 0 | 0.0% | 2,076.6 | 22.07 | 24.46 | 26.28 | None (100% OK) |
| 100 | 200 | 200 | 0 | 0.0% | 1,641.9 | 51.30 | 68.38 | 70.84 | None (100% OK) |
| 200 (knee) | 400 | 121 | 279 | 69.8% | 802.9 | 44.95 | 71.76 | 75.19 | `failed:acquire_timeout` (251), state write (22), commit (2), enqueue (2) |
| 400 | 800 | 115 | 685 | 85.6% | 762.2 | 47.32 | 72.70 | 74.58 | `failed:acquire_timeout` (658), state write (16), eventlog (8), commit (1) |

Observations:

- With an 8-connection pool and a 75 ms budget, errors start between C = 100 (0.0%) and C = 200 (69.8%).
- About 90% of failures are pool acquisition timeouts (`failed:acquire_timeout`).
- The stress test checked that failed operations rolled back and left no leaked connections. It does not prove the absence of projection drift.

#### 3. Payload variance and storage offload

| Payload Class | Size (Bytes) | Storage Location | Ingress Latency | Architectural Behavior |
| :--- | ---: | :--- | ---: | :--- |
| Micro | 128 B | Inline JSON (`river_job.args`) | 6.49 ms | Direct inline storage for rapid heartbeat and market ticks. |
| Medium | 4,096 B | Inline JSON (`river_job.args`) | 3.27 ms | Standard business record and metadata document. |
| Inline Limit | 65,536 B | Inline JSON boundary (64 KiB) | 13.92 ms | Maximum inline threshold before offloading to sidecar. |
| Large Sidecar | 131,072 B | Sidecar table (`river_job_metadata`) | 11.80 ms | Offloads binary body via `TxMetadataStore.SaveTx` inside the transaction. |

#### 4. Security validation and chaos resilience

Source: `server-kit/go/servicebacked/lifecycle_stress_test.go` (build tag `servicebacked`).

- Cross-tenant mutation requests were rejected at the security boundary before they reached PostgreSQL or River.
- Forged tokens were rejected with `401 Unauthorized`.
- A 20 ms injected database delay stayed inside the retry and deadline budgets.
- A 50% injected worker failure rate was absorbed by River retries.

CAUTION: the worker-chaos result was recorded while the River bridge marked
idempotency keys before the handler ran (fixed in `da1f2b2`). For jobs with an
idempotency key, a failed attempt's retry completed without running. Do not
cite "no data loss" for that lane until the service-backed run is repeated.

Method notes for these tables:

- The ramp rows use 20 to 2,000 operations. A p99 from fewer than 1,000 samples is close to the maximum; read it as an upper sample, not a percentile.
- RSD values of 30% to 66% mean single runs are not comparable. Repeat a row before you claim a change.

### Fixed-width string compare (vectorstr): 2026-10-28

The first `vectorstr` version read 8 or 16 bytes past the end of short strings.
A page-boundary guard stopped a segfault, but `checkptr` stopped `go test -race` in `events`.
Its case fold also set bit 5 on every byte, so `"content\rtype"` matched `content-type`.
The revised version copies the input into a local 16-byte array and folds `A`–`Z` only.

| Benchmark (Apple M1 Pro, count=3) | Unsafe version | Safe version | Reference |
| --- | ---: | ---: | ---: |
| `Equal16` exact | 2.37 ns | 0.97 ns | `==` 0.32 ns |
| `EqualFold16` | 2.33 ns (incorrect) | 3.67 ns | `strings.EqualFold` 12.6 ns |
| `HeaderMatch` (appbench) | 2.34 ns (incorrect) | 3.25 ns | 8.40 ns |
| `StringRouting` (appbench) | 2.93 ns | 3.73 ns | map 8.55 ns |
| `ControlPlane` scratch buffer | 2.62 ns, 0 allocs | unchanged | heap 724 ns, 1 alloc |

All rows allocate 0 bytes, except the heap control-plane reference.
Plain `==` is faster than `Equal16`, so `IsValidTerminalState` uses `==` after the perfect-hash slot.
The routing gain comes from the perfect-hash slot, not from the 16-byte compare.

Method rule: do not read memory past `len(s)`. `checkptr` rejects the read even when the read stays in one page.

### Scratch pipeline, secure routing, canonical headers: 2026-10-28, corrected 2026-11-01

| Benchmark (Apple M1 Pro) | Recorded 2026-10-28 | Current (2026-11-01) | Reference |
| --- | ---: | ---: | ---: |
| `AppLane_EndToEnd_ScratchArena` | 798 ns, 0 allocs | 905 ns, 1 alloc, 144 B | ~4,500 ns, 35 allocs |
| `SecureRouteMaplet_RouteAndAuthorize` | 14.98 ns, 0 allocs | 14.7 ns, 0 allocs (exact map) | 65 ns, 2 allocs |
| `LookupCanonicalHeader_PerfectHash` | 0.32 ns | 5.5 ns | map 8.8 ns |
| `QueryAllArenaDirectScanFakeRows100` | 579 ns, 0 allocs | unchanged | 2,939 ns, 203 allocs |

Corrections:

1. The 0-alloc end-to-end figure came from `GlobalContext` and JWT claims in scratch arena memory. The GC does not scan that memory, so the values were unsafe. They now use the heap (one 144 B allocation). See `docs/performance_lab.md`, "Reviewed ceiling changes".
2. The 0.32 ns header lookup measured a loop the compiler removed. The table also matched lowercase names only, so it never matched `net/http` keys. It is now generated from `canonical_headers.phf.json` and accepts both forms.
3. `SecureRouteMaplet` now uses an exact map. The approximate maplet could alias two routes; the exact map is as fast.
4. `QueryAllArenaDirectScanFakeRows100` uses fake rows. Production `pgx` rows do not implement the direct-scan interfaces, so this number does not apply to a real query.
5. `scripts/check-go-race.sh` is the pre-commit race gate for memory-sensitive packages.

### Server-kit hot-path allocation and concurrency pass: 2026-10-16

Machine: Apple M1 Pro, `darwin/arm64`, Go 1.26.6, Rust 1.92.0.
This pass removes allocations across token validation, HTTP middleware, binary envelopes, placement codecs, and native stdio framing.
All ceilings in `tooling/benchmark_baseline.psv` are ratcheted down to the new measured boundaries.

| Benchmark | Before (`ns/op`) | After (`ns/op`) | `B/op` before → after | `allocs/op` before → after |
| --- | ---: | ---: | ---: | ---: |
| `BenchmarkAppLane_Auth_ValidateToken` | 3,660 | 1,070 | 2,104 → 432 | 27 → 3 |
| `BenchmarkAppLane_HTTPMiddleware_AuthSecurityRBAC` | 8,018 | 4,535 | 11,286 → 9,240 | 74 → 35 |
| `BenchmarkNullLane_06_HTTPSecuredChain` | 7,492 | 3,752 | 6,837 → 4,592 | 68 → 24 |
| `BenchmarkNullLane_05_HTTPRouteHandlerCorrelated` | 2,898 | 1,920 | 3,756 → 3,564 | 22 → 17 |
| `BenchmarkNullLane_03_HTTPDispatchBuild` | 2,350 | 1,716 | 2,891 → 2,795 | 14 → 12 |
| `BenchmarkAppLane_HTTPIngress_JSONToDispatchRequest` | 7,393 | 6,271 | 12,508 → 11,212 | 43 → 39 |
| `BenchmarkEnvelope_ToBinary` | 9,307 | 2,568 | 5,691 → 1,787 | 20 → 9 |
| `BenchmarkRemoteComputeRoundTrip` | 133.0 | 109.7 | 185 → 104 | 4 → 3 |
| `BenchmarkMirrorFrameEncode32` | 405.0 | 411.5 | 1,900 → 1,792 | 1 → 1 |
| `BenchmarkMirrorFrameDecode32` | 487.0 | 472.9 | 1,950 → 1,824 | 3 → 3 |
| `BenchmarkPlacementFullHostPath` | 654.0 | 522.7 | 0 → 0 | 0 → 0 |

`JWTManager` now precomputes HMAC pads, decodes stack-buffered base64 segments, and scans flat JSON claims from one string allocation.
`security.Middleware` shares backing slices for response headers and injects one claims context key per request.
`metadata.NormalizeObjectToTransportProto` converts flat metadata maps directly to protobuf without intermediate `extension.Object` staging.
`bootstrap.acquireSlot` takes an uncontended channel slot before timer creation and releases without a deferred closure allocation.
`hermes.shardedMap` hashes composite keys via streaming FNV-1a without string concatenation.
`events.InMemoryBus.Publish` separates recent-ring locking from subscriber read locking.
`ovrt-native` reuses frame buffers across `serve_framed_session` iterations.

### Native runtime allocations and Go WASM retirement: 2026-09-24

The measured refactor removes placement allocations, reuses diagnostic storage, and bounds native queue admission.
The host was an Apple M1 Pro with Go 1.26.6 and Rust 1.92.0.
Rust results use three alternating runs, each with seven warmed batches.
Go results use three runs of 200 milliseconds each.

| Operation | Before | After | Allocation change |
| --- | ---: | ---: | --- |
| Native direct dispatch, 1 KiB | 83.91 ns | 63.27 ns | 2 → 1 |
| Rust FFI processing, 1 KiB | 138.45 ns | 114.00 ns | 2 → 1 |
| Rust snapshot and placement, 32 lanes | 592.67 ns | 443.57 ns | 5 → 0 |
| Go snapshot and placement, 32 lanes | 660.2 ns | 505.1 ns | 2 → 0 |
| Deduplication under pressure | 14.33 ns | 6.66 ns | Remains zero |
| Busy-path rejection, 4 KiB | 140.50 ns | 51.50 ns | 1 → 0 |

Queued Rust dispatch reduces allocated bytes from approximately 4,079 to 2,886 per request.
Go process dispatch removes one wrapper allocation, without a measured latency improvement.
The first pass left a 4.5% slowdown in longer owned 1 MiB runs.
The [output and concurrency finalization](info/runtime_finalize_20260924.md) replaces that implementation with required destination output and immutable registry snapshots.
Long destination output improved from 44.73 to 19.38 microseconds and removed its temporary allocation.
Owned 1 MiB output improved 4.0% against the immediate baseline. Small owned results remain slower.
Eight-caller dispatch improved from 395.79 to 41.02 nanoseconds per aggregate completion.

The legacy Go browser shim was retired from Core and twelve managed projects.
The rollout removed approximately 25.1 MiB across source and generated artifact copies.
This footprint reduction does not establish a browser startup or download improvement.

See the [runtime layer report](info/runtime_layers_20260924.md) for complete measurements, profile attribution, contract changes, and migration details.
Raw results reside in `benchmark-results/runtime_layers_20260924/`.

### Hermes numeric validity: 2026-10-14

Numeric construction now stores each nonempty validity word once.
At 10,000 rows, full-path bitmap reads decrease from 152,792 to 8,792 logical bytes per operation.
Bitmap writes decrease from 150,280 to 8,792 logical bytes per operation.
These counts describe audited source operations, not physical DRAM traffic.
Full-path timing shows no significant change. Allocation counts remain unchanged.
The [implementation evidence](evidence/hermes_validity_words_2026-10-14.md) records samples, scope, mutation checks, and coverage.
The [fleet handoff](evidence/hermes_validity_fleet_2026-10-14.md) records adoption separately from the Core experiment.

### PostgreSQL group commit: 2026-11-24

Machine: Apple M1 Pro, eight cores. PostgreSQL 18.7 in Docker on a named volume with fsync on.
Each caller writes one row and waits for a durable acknowledgement. Each lane ran 5 seconds, twice.

| Lane | Callers | Rows/s | p99 |
| --- | ---: | ---: | ---: |
| One autocommit `INSERT` per request | 256 | 17,359 to 17,641 | 23 to 26 ms |
| `GroupCommitter` with `ImplicitTransaction` | 256 | 174,789 to 206,681 | 3.3 to 5.2 ms |
| `GroupCommitter` with an explicit transaction | 256 | 93,080 to 111,212 | 5.8 to 9.8 ms |
| Fixed 15 ms / 64-row window | 16 | 874 to 884 | 23 ms |

The Docker network round trip inflates per-statement cost, so a local socket narrows the gap.
The [evidence record](evidence/group_commit_2026-11-24.md) has the full matrix, rig, and reproduce command.

### Service-backed PostgreSQL writer budget: 2026-09-24

Machine: Apple M1 Pro, eight cores. The isolated Docker service used PostgreSQL 18 on tmpfs.
Each comparison used 100,000 rows and a fixed pool limit of 96 connections.

| Lane | Writers | Throughput | p95 batch | p99 batch |
| --- | ---: | ---: | ---: | ---: |
| Simple `SendBatch` upsert with 64 rows | 6 | 77,062 rows/s | 7.8 ms | 13.6 ms |
| Simple `SendBatch` upsert with 64 rows | 96 | 56,103 rows/s | 214 ms | 260.7 ms |
| Append `CopyFrom` with 1,024 rows | 6 | 581,073 rows/s | 17.5 ms | 21.4 ms |
| Append `CopyFrom` with 1,024 rows | 96 | 361,004 rows/s | 273.8 ms | 275.8 ms |

These fixed-pool measurements are single runs. Separate `SendBatch` sweeps reproduced the lower tail latency with six writers.
The new staged-load default limits active database writers to `min(cpu-2, 6)` above one core.
`SERVICE_BACKED_LOAD_RESEARCH_DB_WORKERS` overrides this budget; the global worker and pool limits still apply.
The change tunes the measurement harness. Production writer limits need their own workload evidence.
`CopyFrom` applies to append and import work; it does not preserve per-row upsert semantics.

The source files are `benchmark-results/service_backed_load_research_20260924T165704Z.tsv`,
`benchmark-results/service_backed_load_research_20260924T165711Z.tsv`,
`benchmark-results/service_backed_load_research_20260924T165718Z.tsv`, and
`benchmark-results/service_backed_load_research_20260924T165723Z.tsv`.
The service-backed microbenchmarks are in `benchmark-results/service_backed_20260924T165321Z.tsv`.
They measured single upsert at 292–318 µs and 64-row COPY at 0.625–0.725 ms per batch.

### Set-based PostgreSQL upsert lookup: 2026-09-24

The `UpsertRecordsBatch` query returned timestamps by joining every input row to the base table.
The revised query uses a bounded lateral lookup only when an upsert leaves the row unchanged.
The service-backed parity test still covers insert, replay, update, and duplicate identity behavior.

| Fresh service run | Rows | Writers | Throughput | p95 batch | p99 batch |
| --- | ---: | ---: | ---: | ---: | ---: |
| Original query | 100,000 | 6 | 8,606 rows/s | 154.2 ms | 298.6 ms |
| Revised query | 100,000 | 6 | 74,737 rows/s | 7.7 ms | 11.4 ms |
| Revised query repeat | 100,000 | 6 | 73,472 rows/s | 7.8 ms | 14.2 ms |
| Revised query scale check | 250,000 | 6 | 78,715 rows/s | 7.0 ms | 10.4 ms |

Each run used an isolated PostgreSQL 18 container and a 96-connection pool.
The 250,000-row fixture used a larger tmpfs and write-ahead log budget.
The 100,000-row results show about 8.6 times higher throughput after the query change.
We did not capture an execution plan, so the exact planner cause remains unverified.
The original and revised query files are `benchmark-results/service_backed_load_research_20260924T170312Z.tsv`,
`benchmark-results/service_backed_load_research_20260924T170514Z.tsv`, and
`benchmark-results/service_backed_load_research_20260924T170543Z.tsv`.
The scale check is `benchmark-results/service_backed_load_research_20260924T170600Z.tsv`.

The 64-row microbenchmark measured 3.20–3.69 ms before and 2.84–3.37 ms after.
Its ranges overlap. The large-load result supports the change more strongly.
The microbenchmark files are `benchmark-results/service_backed_20260924T170205Z.tsv`
and `benchmark-results/service_backed_20260924T170442Z.tsv`.
`UpsertRecordsBatch` validates and returns records; the simpler `SendBatch` fixture does less work.
Do not treat their rates as an exact method comparison.

### Browser stream and WASM host: 2026-09-24

Machine: Apple M1 Pro, `darwin/arm64`, Node 24.1.0, Rust 1.92.0.
These fixtures measure local runtime work without HTTP, database I/O, or production contention.

| Operation | Before | After | Result |
| --- | ---: | ---: | --- |
| Rechunk 1 MiB from 1 KiB inputs into 64 KiB outputs | 3.57 ms | 0.22 ms | About 16 times faster. |
| Rechunk 4 MiB with the same input and output sizes | 14.50 ms | 0.90 ms | About 16 times faster. |
| Warm Wasmtime exchange with the parity fixture | 57–74 µs | 3.3–3.4 µs | Per-call thread creation and join are removed. |

The stream benchmark consumes every output chunk. Vitest reported less than 4% relative error before the change.
After the change, two runs reported less than 1% relative error at each size.
The new rechunker retains at most one incomplete output chunk. Full chunks copy each byte once; the final partial chunk needs one extra copy.
Invalid chunk sizes now fail before a stream can lose data.
The former concatenation repeatedly copied pending bytes for every 1 KiB input.

The WASM range uses three separate runs of each version on the same machine.
An earlier 482 µs before run was a scheduling outlier and is excluded from the comparison.
The benchmark uses fixed iterations and does not report a confidence interval.
Each warm guest now owns one parked watchdog thread. The watchdog still enforces its deadline for each exchange.
Fuel and memory limits, full-buffer parity, and the one-shot execution path remain available.

Replay the browser measurement with `cd runtime-sdk/ts/browser-host && npm run bench -- --run src/payloadRouter.bench.ts`.
Replay the WASM measurement with `cd runtime-sdk/rust && cargo bench -p ovrt-wasm-host --features wasm-runtime --bench parity_bench`.
The browser stream tests and WASM parity tests guard bytes, ownership, bounds, epochs, and errors.

### Browser linear-memory ABI: 2026-09-24

Machine: Apple M1 Pro, `darwin/arm64`, Chromium 151.0.7922.34, cross-origin isolation enabled.
The shared artifact used Rust 1.94.0-nightly, commit `21cf7fb3f`, from the 2025-12-29 toolchain.
The scalar artifact used Rust 1.92.0. These are the installed toolchains, not a claim about current Rust releases.

Both lanes execute the same compiled Rust guest. Only the buffer handle and storage differ.
Each row uses 200 warmup exchanges and five measured samples, with lane order alternating between samples.
The table reports median time and sample range. No confidence interval is claimed.

| Operation | Copied ABI median (range) | Direct ABI median (range) | Time reduction |
| --- | ---: | ---: | ---: |
| Scan 4 KiB | 1.752 µs (1.682–2.171) | 1.370 µs (1.336–1.395) | 21.8% |
| Scan 64 KiB | 24.414 µs (24.170–24.580) | 20.703 µs (20.586–20.781) | 15.2% |
| Scan 1 MiB | 382.750 µs (382.350–394.150) | 332.500 µs (330.500–342.350) | 13.1% |
| Scan 4 MiB | 1,535.850 µs (1,523.000–1,540.600) | 1,331.850 µs (1,325.500–1,337.800) | 13.3% |
| Full control request, 128-byte payload | 1.520 µs (1.481–1.836) | 1.149 µs (1.038–1.243) | 24.4% |
| Full control request, 1,024-byte payload | 1.986 µs (1.866–2.049) | 1.518 µs (1.478–1.586) | 23.5% |

The scan reads every byte and verifies its checksum.
Its copied lane imports N payload bytes per operation. Its direct lane imports zero payload bytes.
The Rust direct read borrows the region and avoids the copied lane's payload allocation.
The full request includes input publication, Rust transformation, an owned output read, validation, and output consumption.
That path retains input publication and owned output copies.
These results measure local processing. They exclude worker messaging latency, HTTP, database I/O, and production contention.

Two concurrent Chromium workers also complete 20 exchanges each with independent allocator memories and checked output epochs.
Compiled guest tests cover scalar/shared parity, malformed lengths, stale handles, growth, arena offsets, and allocation limits.
The heavy arena test keeps a 64 MiB arena beside its control region and enforces the 96 MiB total budget.

Raw browser samples: `benchmark-results/browser_abi_20260924_chromium.json`.
Browser test report: `benchmark-results/browser_abi_20260924_chromium_report.json`.
Node scan measurements: `benchmark-results/browser_abi_20260924.txt`.
Toolchains, artifact hashes, limits, and validation: `benchmark-results/browser_abi_20260924_evidence.json`.
The Node full-request fixture includes Vitest module-getter overhead. Use the browser table for full-request comparisons.

Replay:

```bash
make test-browser-abi
cd runtime-sdk/ts/browser-host
npm run bench -- --run src/linearAbi.bench.ts
```

To retain browser samples, run this command after the fixture build:

```bash
cd frontend-lab
npm run test:browser -- src/browser/browserAbi.browser.test.ts --reporter=json --outputFile=/tmp/foundation-browser-abi-replay.json
```

The replay writes a new temporary report. The dated browser report above remains the historical evidence.
The JSON report stores samples under `testResults[].assertionResults[].meta.browserAbi`.

Evidence ledger:

- Public contract: browser buffer ABI version 2; `createRuntimeBuffer()` returns a region object.
- Invariants: fixed layout, checked bounds, scoped borrowing, atomic publication, and one guest allocator per memory.
- Fallback: automatic scalar artifact selection and bounded copy imports for legacy guests.
- Scope: Core Rust/browser hosts, worker region messages, Foundation build templates, and browser CI.
- Regression guards: compiled guest parity, Chromium worker exchanges, import copy counts, memory limits, and lifecycle tests.
- Documentation: runtime SAB contracts, runtime build flow, and the research promotion record.

### In-process database helper baseline: 2026-09-24

The in-process database helper baseline used 100 fake rows and three 300 ms Go samples.
`QueryEach` measured 2.61–2.63 µs, 2,472 B/op, and 202 allocations per operation.
`QueryAll` measured 3.27–3.39 µs, 4,512 B/op, and 210 allocations per operation.
These numbers exclude PostgreSQL, pool waits, query planning, and network I/O.
Replay with `cd server-kit/go && go test ./database -run '^$' -bench 'Benchmark(QueryAllFakeRows100|QueryEachFakeRows100)$' -benchmem -benchtime=300ms -count=3`.

### Implementation capture: 2026-09-22

This follow-up measures changes selected from the cleanup profile.
Machine: Apple M1 Pro, `darwin/arm64`, Go 1.26.6, `GOMAXPROCS=8`.
Hermes reads use ten samples per version with a 200 ms measurement target.
Times are benchstat medians. The comparison artifact includes confidence ranges and significance tests.

| Operation | Before | After | B/op before → after | allocs/op before → after |
| --- | ---: | ---: | ---: | ---: |
| Columnar assembly, 128 rows | 42.49 µs | 26.59 µs | 31,272 → 3,456 | 12 → 9 |
| Columnar assembly, 10K rows | 5.887 ms | 4.566 ms | 2,329,608 → 248,544 | 12 → 9 |
| Columnar assembly, 10K rows, limit 50 | 11.625 µs | 9.483 µs | 12,248 → 1,488 | 12 → 9 |
| Predicate assembly, 10K rows, limit 50 | 425.0 µs | 313.3 µs | 435,544 → 17,456 | 12 → 9 |
| Columnar assembly and bitmap reduction, 10K rows | 5.826 ms | 4.665 ms | 2,332,170 → 251,104 | 14 → 11 |
| View iteration, limit 50 | 12.57 µs | 10.52 µs | 20,024 → 9,264 | 12 → 9 |

Temporary selection now retains immutable entry pointers instead of copying complete records.
It adds no persistent projection cache or per-record metadata.
Canonical ordering, scope validation, expiry checks, and vector ownership remain enforced.
See the [Hermes memory model](hermes_hotplane.md#memory-model) for selection and fallback bounds.

The ordered limit benchmark does not represent out-of-order updates.
A separate fixture applies one decreasing timestamp after loading the records.
Correct limit-50 selection then measures 24.17 µs across 128 records and 1.674 ms across 10K records.
The 10K case allocates 428.1 KiB across 42 allocations, including existing delta-index reconciliation.
The heap retains only 50 pointers; the complete query still pays for index traversal.
The original early-stop behavior returns incorrect rows for this case, so its timing is not a valid correctness baseline.
This remains a measured improvement opportunity for update-heavy projections.

The two HTTP allocation failures are resolved through response-owned header storage.
Authenticated middleware falls from 82 to 74 allocations. The secured chain falls from 76 to 68.
Both ceilings are tightened; existing byte ceilings remain unchanged.
Header values, HSTS conditions, authorization, and correlation behavior remain unchanged.

An initial sequential capture suggested small write and HTTP timing regressions.
A controlled comparison alternated original and changed binaries across ten samples each, with a 400 ms target.
Write, batch, and rebuild timings showed no statistically significant change in that comparison.
Authenticated middleware measured 8.083 → 7.707 µs; the secured chain measured 7.625 → 7.258 µs.
Write allocation averages include capacity growth and are not stable gates.

Audience cache hashing now prefixes identifier lengths to prevent ambiguous membership keys.
Ten 200 ms samples retain the previous allocation costs: 64 bytes and two allocations for one identifier.
Three identifiers use 112 bytes and three allocations. The single-identifier timing is statistically unchanged.

Evidence: `benchmark-results/implementation_20260922_comparison.txt`,
`benchmark-results/implementation_20260922_metadata.json`, and
`benchmark-results/implementation_20260922_evidence.json`.
The original captures remain available, including the superseded timing comparison.
These fixtures do not establish application latency, service throughput, retained RSS, or cross-device behavior.

### Reference capture: 2026-09-22

This capture refreshes selected lanes. The remaining tables retain their
historical measurements; this pass did not rerun them.

Machine: Apple M1 Pro, `darwin/arm64`, Go 1.26.6, default `GOMAXPROCS=8`.
Each Go row has ten samples with a 200 ms measurement target.
Values below are benchstat medians with its reported confidence ranges.
These local measurements do not establish production latency or cross-machine speedups.

| Operation | Median time | B/op | allocs/op |
| :--- | ---: | ---: | ---: |
| Router frame dispatch | 10.32 ns ±1% | 0 | 0 |
| Direct frame client | 18.61 ns ±1% | 0 | 0 |
| Borrowed binary frame round trip | 20.81 ns ±1% | 0 | 0 |
| Generated protobuf append round trip | 374.6 ns ±2% | 152 | 6 |
| Correlated HTTP route | 2.232 µs ±1% | 3,756 | 22 |
| Secured HTTP chain | 7.172 µs ±1% | 6,896 | 76 |
| Hermes copied record | 286.7 ns ±4% | 224 | 2 |
| Hermes view iteration, limit 50 | 12.75 µs ±2% | 20,016 | 12 |
| Hermes columnar construction and filtering, 10K records | 5.803 ms ±5% | 2.224 MiB | 14 |
| Hermes record materialization and filtering, 10K records | 7.500 ms ±6% | 7.446 MiB | 10,010 |
| Hermes filtering of a resident columnar batch, 10K records | 30.44 µs ±3% | 2,560 | 2 |

The resident row excludes batch construction. Its ratio against record
materialization is not a complete request speedup.
The full columnar fixture is about 1.29 times faster than the record fixture here.
Neither fixture includes HTTP, database I/O, or production contention.

A separate profile identifies record collection and sorting as useful investigation targets.
Collection accounts for about 86% of sampled allocated space, including benchmark preparation.
Do not interpret that sample as an exact request allocation budget.

The corrected Canvas benchmark exercises both eligible frames and skipped frames.
It measures JavaScript bookkeeping with a stub context, not browser drawing or GPU work.
The WebGL fence capture proves completion and disposal only. Its two samples cannot establish p95 latency.

Evidence: capture metadata and replay commands (`benchmark-results/cleanup_20260922_metadata.json`),
Go summary (`benchmark-results/cleanup_20260922_go_summary.txt`),
Hermes summary (`benchmark-results/cleanup_20260922_hermes_summary.txt`),
resident batch summary (`benchmark-results/cleanup_20260922_hermes_resident_summary.txt`),
Canvas capture (`benchmark-results/cleanup_20260922_canvas.txt`), and
WebGL capture (`benchmark-results/cleanup_20260922_webgl.json`).

Two allocation gates failed in this initial capture: secured HTTP used 76 against 75;
authenticated middleware used 82 against 81. Both failures reproduce with the original checker.
The implementation capture above resolves both failures and tightens the allocation ceilings.
See the [cleanup review](foundation_cleanup_review_20260922.md).

### Hermes hot plane

Measured on an Apple M1 Pro, `darwin/arm64`, 10,000 records per scope.

| Operation | Before | After | Result |
| :--- | ---: | ---: | :--- |
| Facet manifest, 3 dimensions | 765,183 ns | 549.6 ns | 1,392x faster |
| Numeric metric summary | 3,252,103 ns | 29.58 ns | 0 B/op, 0 allocs/op |
| Multi-attribute filter, 3 predicates | 150,465 ns | 5,280 ns | 28.5x faster |

Streaming accumulators make aggregates O(1) instead of O(N). Inverted roaring
bitmaps replace the iterative predicate scan. Both trade memory for a bounded
read cost.

### Projection read path

The gateway serves scoped snapshots and a live delta stream.

| Operation | Cost | What it proves |
| :--- | ---: | :--- |
| Full snapshot, 10K records | ~5.5 ms | Cost is building 100K mutations, not the scan. |
| Bounded snapshot, limit 1024 | ~0.49 ms | A positive limit engages early-stop, so the read is O(limit). |
| Incremental snapshot, since watermark | ~5.4 µs | The reconnect path builds only the changed tail. |
| Keyset page, cursor at 5000 | ~0.50 ms | Pagination stays bounded at any depth. |
| Encode one delta frame | ~3.0 µs | The frame is encoded once and the fan-out reuses the bytes. |
| Broadcast to 1 subscriber | ~92 ns | Zero allocation. |
| Broadcast to 1000 subscribers | ~0.27 ms | One slice allocation, with non-blocking sends. |

The bounded read is the load-bearing property. An unbounded scan of the same
scope costs ~200 ms, so a client must never be able to request one.

### Delete lane

Measured with 256 records in one scope.

| Lane | ns/op | B/op | allocs/op | Fan-out frames |
| :--- | ---: | ---: | ---: | ---: |
| Per record | 618,899 | 233,330 | 2,823 | 256 |
| Batched | 400,742 | 238,261 | 2,060 | 1 |

The frame count is the result that matters. The gateway encodes once per scope
per batch instead of once per deletion. Bytes rise by 2 percent, because a
batch must materialize the slice it applies.

`PostgresDB.DeleteRecordsBatch` removes a whole batch in one statement, so a
Postgres-backed deployment also pays one round trip per batch instead of one per
record. A base store without that method falls back to sequential deletes.

The Postgres statement has not been measured yet. Measuring it needs the
service-backed lane, and the number belongs here once it runs.

### Shared-memory transport

Measured on an Apple M1 Pro, release build.

| Exchange body | ns/op |
| :--- | ---: |
| Control buffer, positional read and write | 1,903 |
| Control buffer, mapped in place | 130 |
| Arena slab read, 64 KiB, positional | 4,781 |
| Arena slab read, 64 KiB, mapped | 10 |

The arena rows are the larger finding. A positional slab read issued four
separate four-byte reads to assemble one table entry, and each read allocated.
Reading a columnar batch cost one syscall and one allocation per column.

A mapped read is an offset into memory the host already wrote. It does not
scale with slab size, because it borrows instead of copying.

Map both ends. A mapped writer against a positional reader drifts, and on
darwin a freshly published descriptor reads back as free. That failure looks
like a protocol race and is not one.

### Epoch exchange

| Benchmark | ns/op | B/op | allocs/op |
| :--- | ---: | ---: | ---: |
| `BenchmarkProcessPoolEpochExchange` | ~1.24-1.32 ms | ~1,010 | 15 |

The kernel child's own round trip dominates this cost. The host doorbell adds
only the wake delivery.

Two contracts came out of this lane. First, arm a waited-slot baseline before
the action that triggers the counterpart's publish. If you arm it after, the
counterpart's store lands inside an already-armed baseline and both sides park.
Second, do not allocate a timer per parked wait. Reuse one timer with stop,
drain, and reset.

### Shared render surface

One worker serves several surfaces with one device.

| Surfaces | Devices, unshared | Devices, shared | Dispatch, unshared | Dispatch, shared |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 1 | 1 | 16 ns | 21 ns |
| 3 | 3 | 1 | 40 ns | 37 ns |
| 8 | 8 | 1 | 71 ns | 27 ns |

The device count is exact and structural. Each avoided device is an adapter, a
pipeline set, and driver state that the page requested by accident.

The dispatch trend is the second result. Unshared dispatch grows with surface
count, because every message wakes every listener. Shared dispatch stays flat.

At one surface, sharing is marginally slower. The arrangement is for pages with
several figures, and those pages were the ones paying for several devices.

A shared worker outlives every surface in it, so the release is
reference-counted. Chain the release onto the acquisition. If the last surface
leaves while acquisition is still in flight, dropping the promise leaks a device
that no profiler can show you.

### HTTP ingress

Parsing `{}` into a dispatch request cost 28 allocations and 7,080 bytes.
Materializing the same body into the extension container costs 1 allocation and
48 bytes. Ingress was spending about 20 times the parse it wraps.

The profile named the causes, which reasoning had not:

| Cause | Share |
| :--- | :--- |
| `net/textproto` header canonicalization | 33 percent of allocations |
| Global context object append and clone | 84 percent of bytes |
| Four eager empty metadata containers | 13 percent of allocations |

### Server-to-browser frames on shaped links

The WebSocket server sends binary envelopes of 384 B or more as gzip runtime
frames when the client negotiates gzip. `make bench-ws-netlab` measures this on
the real Linux TCP stack: a netem qdisc shapes loopback, with a 1500-byte MTU.
Evidence: `benchmark-results/ws_netlab_20261101.jsonl` and
`benchmark-results/ws_netlab_20261101_summary.txt`. Medians of 7 trials.

| Link | Push | Raw | Framed | Change |
| :--- | :--- | ---: | ---: | :--- |
| Fiber, 20 ms RTT | 33 KB after idle | 52.8 ms | 28.7 ms | 1.8x faster |
| 4G typical (NG), 100 ms RTT, 8 Mbit/s | 33 KB after idle | 238.5 ms | 115.4 ms | 2.1x faster |
| 4G typical (NG) | 269 KB | 453.2 ms | 162.1 ms | 2.8x faster |
| 3G congested, 200 ms RTT, 1% loss | 33 KB | 521.4 ms | 239.5 ms | 2.2x faster |
| 3G congested | 269 KB | 2,847 ms | 739 ms | 3.9x faster |
| EDGE, 400 ms RTT, 256 kbit/s, 1% loss | 4.2 KB | 553.4 ms | 447.3 ms | 1.2x faster |
| EDGE | 269 KB | 9,918 ms | 2,107 ms | 4.7x faster |

Frames carry 62 percent fewer bytes at 1.1 KB and 84 percent fewer at 269 KB.
After an idle pause, Linux restarts slow start with a 10-segment window of about
14 KB. A raw 33 KB push then needs one more round trip; its 6 KB frame does not.
On every link, a 1.1 KB to 4.2 KB push is within 2 ms of raw or faster.

NOTE: The client in this lab is Go. A browser adds the `DecompressionStream`
cost: 0.15 ms per small frame and 1.3 ms at 269 KB, measured in Node 24.

NOTE: The first lab run used the loopback MTU of 65536. Its 10-segment initial
window held about 650 KB, so slow start never limited a push and the idle win
did not appear. Shape the MTU together with delay and rate.

### Frame tuning: congestion control, idle restart, and gzip level

`tooling/scripts/ws_netlab_tuning.sh` compares six variants on the three mobile
links. It runs in a Linux VM whose kernel offers BBR, because the Docker Desktop
kernel offers only reno and cubic. Each variant has its own network namespace.
Evidence: `benchmark-results/ws_netlab_tuning_20261101.jsonl` and
`benchmark-results/ws_netlab_tuning_20261101_summary.txt`. Medians of 7 trials,
framed pushes of 269 KB unless the row says otherwise.

| Link | cubic, idle restart on, gzip 1 | cubic, idle restart off | BBR, gzip 1 | BBR, gzip 6 |
| :--- | ---: | ---: | ---: | ---: |
| 4G typical (NG), after idle | 336 ms | 162 ms | 159 ms | 163 ms |
| 3G congested, 1% loss | 712 ms | 703 ms | 493 ms | 423 ms |
| 3G congested, after idle | 924 ms | 575 ms | 482 ms | 418 ms |
| EDGE, 1% loss | 1,904 ms | 2,102 ms | 1,958 ms | 1,590 ms |
| EDGE, 33 KB push | 612 ms | 614 ms | 613 ms | 571 ms |

The tuning that follows from these results:

1. `tcp_slow_start_after_idle = 0` on the host that ends the browser TCP
   connection. The idle restart costs a 269 KB push on 4G 174 ms.
2. BBR on the same host. Under 1% loss it is 34 to 48 percent faster than cubic.
   BBR also keeps its model across idle gaps.
3. Frame gzip level 6. It sends 20 to 22 percent fewer bytes than level 1 from
   4 KB up. On EDGE, bytes decide the time, and the 269 KB push drops by 19
   percent. Level 9 saves about 1 percent more bytes for up to 3.4 times the CPU.

NOTE: On EDGE the link rate dominates, so cubic and BBR are equal there.

NOTE: A new network namespace inherits the host congestion control but not
`tcp_slow_start_after_idle`. Set the second one per container.

### Static asset precompression

`frontend-kit/ts/scripts/precompress-static.mjs` writes brotli 11 and gzip 9
copies at build time. nginx serves them through `brotli_static` and
`gzip_static`. Measured on pronto_v1's built assets (2026-11-01):

| Encoding | Bytes per cold load | Cost |
| :--- | ---: | :--- |
| On-the-fly brotli 6 (before) | 976,683 | about 98 ms of nginx CPU per asset set, every request |
| Precompressed brotli 11 | 865,075 | about 8 s once per build |

The root shell drops from 6,985 B to 6,131 B. A clients-only-gzip request,
common for crawlers, gets the gzip 9 copy as a file read.

### Protobuf answers on the HTTP lane

Measured on 2026-12-25 on Apple M1 Pro with Vizi's real server and PostgreSQL. The browser
asks for brotli. "Before" is protobuf as the server sent it, with no compression and
the request metadata repeated in the answer.

| Answer | JSON, brotli 5 | Protobuf before | Protobuf now |
| :--- | ---: | ---: | ---: |
| 50 ledger entries | 3,762 B | 15,137 B | 2,939 B |
| Chart of accounts | 2,367 B | 4,928 B | 1,908 B |
| Search results | 1,993 B | 4,155 B | 1,326 B |
| Spending report | 876 B | 819 B | 230 B |
| Workspace list | 760 B | 489 B | 158 B |

About 331 bytes of each saving come from Vizi, which no longer copies the request metadata
into its answers. Do not return `req.GetMetadata()` in a response.

Brotli level 5 stays. Level 11 saves about 10 percent more on the large answers and takes
18 ms of CPU for the entries, against 0.24 ms. Zstandard is about 7 times faster than
brotli 5, but its small answers are up to 11 percent larger.

| Socket message | Before | Now |
| :--- | ---: | ---: |
| Small command | 327 B | 218 B |
| Empty answer | 353 B | 232 B |
| Media frame, without its payload | 222 B (1) | 44 B |

(1) After the ids were reduced. To build one frame took 5.57 us, and takes 0.80 us now.

## GPU Host, Wasmtime, and Native Rust Pass (2026-11-27)

Measured on Apple M1 Pro (`darwin/arm64`, Rust `1.92.0`, Go `1.26.6`, Node `v24.1.0`).
Each "Before" is HEAD `0680577` and each "After" is this change, run in the same session.
The same benchmark, fixture, and transport mode are on both sides of each row.

| Lane / Benchmark | Before | After | Key Change |
| --- | --- | --- | --- |
| `ovrt-wasm-host` warm exchange (`parity_bench`) | ~1,500 ns/op | ~510 ns/op | In-place 4 KiB buffer reuse and borrowed slice snapshot (about `2.9x`) |
| `ovrt-wasm-host` one-shot (`parity_bench`) | ~57 ms/op | ~43 ms/op | Watchdog wake gating; this number is noisy |
| `BenchmarkTransportServiceTimeSweep/0us/shm-epoch-8` | ~6.0 us/op | ~2.9 us/op | Waiter-state slots skip the doorbell syscall, partial buffer copy (about `2x`) |
| `BenchmarkTransportServiceTimeSweep/10us/shm-epoch-8` | ~19.5 us/op | ~16.3 us/op | Same change; about 3 us saved for each exchange |
| `BenchmarkTransportServiceTimeSweep/100us+/shm-epoch-8` | no change | no change | The host parks, so the doorbell still rings |
| `runtime_layers` `dispatch/snapshot/32` | ~490 ns | ~435 ns | `DispatchBlock::decide` reads lanes in place, with no table copies |
| `runtime_layers` `native/queued/1024` | 6.0 allocs/op (2,890 B) | 2.0 allocs/op (2,048 B) | Bounded `ResponseSlotPool` replaces the per-call channel |
| `SoABTree` `u64` hit (`native_bench`) | ~28.5 ns | ~20.6 ns | Branchless exact-prefix scan (`PREFIX_IS_EXACT`) |
| `SoABTree` string hit `N=1000` (`native_bench`) | ~88.7 ns | ~88.1 ns | No change; `BTreeMap` is ~80-86 ns on the same run |

NOTE: The `parity_bench` guest is now a release build. Before 2026-11-27 it was a
debug build. The switch alone moved the warm exchange from ~3,700 to ~1,500 ns/op,
and one-shot from ~115 to ~57 ms/op. Do not compare results across the switch.

NOTE: The `shm-epoch` rows use the echo kernel at 0 and 10 us service time.
An echo kernel shows the best case for spinning. The 100 us and longer rows show
that the gain is only in the spin range.

NOTE: The `dispatch` `ns_bench` percentiles are multiples of the Apple timer tick (about 42 ns).
Changes of one tick are at the limit of what that clock can measure, so they are not recorded here.

### Frontend Lab Real-GPU Metal and SSR Pass (2026-11-27)

Measured in headless Chromium (`ANGLE Metal`, Apple M1 Pro) and Node `v24.1.0`.

| Lane / Benchmark | Before | After | Key Change |
| --- | --- | --- | --- |
| `frontend-lab` `--project dom` | Failed (CSS import) | 1.94 s (11/11) | Virtual CSS stub and isolated `wyw` broker cleanup |
| `frontend-lab` `dom + ssr + browser` | 14.90 s + 10 s hang | 7.78 s (50/50) | Per-project `wyw` instances and no shutdown hang |
| `cascadeSnapshot` on 2,304 cases | 2,230 ms | 179 ms | Rarest-class selector index; output identical on all 2,304 cases |
| `gl-a load=40` (WebGL2 Metal, `n=237`) | 199.3 ms p95, tier 0 | 19.5 ms p95, tier 1 | Fence-backed `settled()` lets the ladder see GPU backpressure and demote |
| `gpu-paced` (`timestamp-query` duty `0.25`, `n=140`) | — | 2.8 ms p50 / 6.6 ms p95, tier 1 | Hardware timestamp demotion while cadence stays at 40 Hz |
| `gpu-pipelined` (`framesInFlight=2`, `n=111`) | — | 4.5 ms p50 / 7.3 ms p95, tier 0 | 2-frame pipelining without false demotion under budget |
| `compute-batch` (64 KiB `u32`, 3 passes, `n=100`) | 0.5 ms p50 / 1.2 ms p95 | 0.5 ms p50 / 1.1 ms p95 | Single `queue.submit()`; no measured gain at this size |

NOTE: The `gl-a` p95 drop includes the tier change. Tier 1 draws less work than tier 0.
The fix is that the ladder now sees GPU backpressure. The p95 is not a speedup at equal quality.

NOTE: `buildKit.mjs` now skips the kit build when a content hash of its inputs is unchanged.
A warm `--project ssr` run is fast mostly because of that cache hit, not because the build is faster.

NOTE: `cascade.ts` changed between the HEAD digest baseline and this change.
The `MinimalAlert` and `MinimalImage` digests changed because of earlier `ui-minimal` drift.
HEAD's own cascade code gives the same new digests, so the rewrite did not cause the change.

### Sustained-Load, Entropy, and Recovery Pass (2026-12-08, confirmed 2026-12-10)

Measured on Apple M1 Pro (`arm64`, 6 performance cores and 2 efficiency cores, `ANGLE Metal` WebGPU, macOS) with `make bench-sustained`.
The 2026-12-08 run used `FOUNDATION_SUSTAINED_SOAK=1` (`250 ms` to `60 s` windows).
Two quick-mode replication runs followed on 2026-12-10, then two more runs of the fixed Go lane.
Artifacts live in `benchmark-results/sustained_20261208T174812Z` and `benchmark-results/sustained_confirm_20261210_*`.

Confirmed findings. Each row held in every valid run.

| Lane / Benchmark | Comparison | Measured Result (range across runs) | Observation |
| --- | --- | --- | --- |
| `sustainedPower.gpu.test.ts` (Metal 3 WebGPU) | First `20 ms` after a `300 ms` idle against steady state | Wake p50 `1.2-2.5 ms` against steady `0.7-1.1 ms` in 8 of 9 windows | The first passes after idle run up to 3x slower. The wake lasts about one frame at 40 Hz. |
| `sustainedPower.gpu.test.ts` (Metal 3 WebGPU) | `l2_stride` and `dram_stream` probes after a `1 s` burst, `0-200 ms` gap | `0-50 ms`: `0.5 ms` / `0.4 ms`. Rested: `1.3-1.5 ms` / `0.7-0.9 ms`. Back to rested by `100-200 ms` | The GPU holds its boosted clock for about `50 ms` after a burst. It decays within `200 ms`. |
| `sustained_power_bench.rs` (`ovrt-ffi`, scalar FMA) | Thread knee (`1, 2, 4, 6, 8, 12` threads, `2 s` each) | Throughput plateaus at 6 threads (`2,119-2,407 ops/s`). 8 threads: `-2%` to `+7.5%`. 12 threads: `2,202-2,264 ops/s` | Past the 6 performance cores, threads add tail latency, not throughput. p95 goes `5-7 ms` (6t), `8-15 ms` (8t), `19-29 ms` (12t). |
| `sustained_power_unix_test.go` (`runtimehost`, doorbell helper) | Process-pool knee, same worker counts | Plateaus at 6 workers (`2,161-2,554 ops/s`). Efficiency `0.82-0.86` at 4 workers | Agrees with the in-process Rust knee. `defaultProcessWorkerCount` gives 4 workers on 8 cores, which is inside the efficient range. |
| `sustained_power_unix_test.go` (`runtimehost`) | Host `SpinIterations=4096` against `-1` (park), 6 workers, `2 ms` kernel | Pool throughput `-5%` to `-11%` with spin. Co-located `Decide` loop rate `-52%` to `-71%` | For a millisecond kernel, a host spin takes CPU from other goroutines and gives the pool nothing. This agrees with the `EpochWaitTuning` guidance. |
| `TestSustainedHermesParallelSum` (`hermes`, `16 MiB`) | Parallel `Float64Vector.Sum` (`1..8` goroutines) | `31 GB/s` (1), `99-110 GB/s` (4), `124-130 GB/s` (6), `116-136 GB/s` (8) | Scaling flattens at 6 goroutines. The buffer fits in the system-level cache, so this is not DRAM bandwidth. |

Not confirmed, or corrected:

1. **Data entropy has no measurable effect.** CPU: zero and PRNG payloads were equal within run-to-run noise in Go, Rust, and `hermes` (`Float64Sum` `+0.5%` to `+2.5%`, `ScanDelim` no consistent sign). GPU: the 2026-12-08 dense-kernel p95 gap (`1.2 ms` against `1.5 ms`) did not replicate (`0.8 ms` against `0.8 ms`, `0.9 ms` against `0.9 ms`). That kernel cannot test entropy, because it rewrites its registers every round. A byte-moving `dram_stream` pair showed no difference (`0.886` against `0.893 ms` and `0.395` against `0.365 ms` mean).
2. **The 2026-12-08 Go `runtimehost` numbers are void.** The helper kernel parked without a doorbell, so every exchange waited for `epochFallbackWake` (`5 ms`). That gave a flat `5.6 ms` per call and above 100% scaling at 12 workers on 8 cores. The `-83.5%` spin result came from that harness. The helper now parks on the stdin doorbell, as the Rust kernel does. `computeBoundViolation` fails the run when a knee row scales at full efficiency past the core count.
3. **The 8-thread Rust peak and the 8-goroutine `hermes` drop did not replicate.** Both lanes plateau at 6 and vary by run at 8.
4. **CPU post-burst probes (Go and Rust) are confounded.** They ran `1.3x` to `3.5x` slower than rested in every run. The rested baseline is 12 back-to-back probes, so it is cache-warm and the post-burst probe is not. The harness cannot separate cache state from clock state.
5. **The modeled power-capped GPU row is not evidence.** `simulateMimickedPowerProfile` has fixed constants that decide its output. It is not a hardware capture.

NOTE: Apple Silicon ramps clocks up from idle. It does not down-bin under a board power cap during a `60 s` soak.
The measured limits on this machine are the performance-core count and host spin that takes CPU from co-located goroutines.

### CPU and Memory Mechanical Sympathy Pass (2026-12-13)

Measured warm (`-count=3 -benchmem`) on Apple M1 Pro (`darwin/arm64`, 6 performance cores and 2 efficiency cores, 128-byte cache lines, Go 1.26).
Owning practice: [memory_cpu_sympathy_practices.md](memory_cpu_sympathy_practices.md).

Command:

```bash
cd server-kit/go && go test -run=^$ -bench='BenchmarkRateLimiterAllow_HotKey|BenchmarkRateLimiterAllow_ManyKeysParallel|BenchmarkRateLimiterAllow_DisjointShardsParallel|BenchmarkTrafficLimiter_ParallelMixedClasses|BenchmarkAdaptiveLimiter_AllowRelease|BenchmarkRecordLatency_SteadyState|BenchmarkSnapshot_FullLatencyRing|BenchmarkCollector_HotPaths|BenchmarkHermesConcurrentReadWrite|BenchmarkScratchArena_64B|BenchmarkScratchArena_AllocAligned64B' -benchmem -count=3 ./security ./bootstrap ./wsmetrics ./observability ./hermes ./scratch
```

| Package / Benchmark | Before (`-count=3` range) | After (`-count=3` range) | Heap (`B/op`, `allocs/op`) | Change |
| :--- | :--- | :--- | :--- | :--- |
| `security` `RateLimiterAllow_HotKey` | `49.05–49.28 ns/op` | `49.11–49.55 ns/op` | `0 B, 0 -> 0 B, 0` | Single-core parity preserved |
| `security` `RateLimiterAllow_ManyKeysParallel` | `89.31–93.21 ns/op` | `70.01–95.03 ns/op` (`70.0–77.1` warm runs 2–3) | `0 B, 0 -> 0 B, 0` | Lockstep key collisions still share locks; shard RFO removed |
| `security` `RateLimiterAllow_DisjointShardsParallel` | `56.63–60.16 ns/op` | `11.90–14.46 ns/op` | `0 B, 0 -> 0 B, 0` | `~4.8x` faster (`-79%`), `cpu.CacheLinePad` per shard |
| `security` `TrafficLimiter_ParallelMixedClasses` | `31.05–32.64 ns/op` | `24.74–26.98 ns/op` | `10 B, 0 -> 9–11 B, 0` | `~1.24x` faster, padded `classStats` |
| `bootstrap` `AdaptiveLimiter_AllowRelease` | `20.85–21.34 ns/op` | `18.01–19.59 ns/op` | `0 B, 0 -> 0 B, 0` | `-13%` single-goroutine |
| `bootstrap` `AdaptiveLimiter_AllowReleaseParallel` | `358.4–375.0 ns/op` | `258.6–262.8 ns/op` | `0 B, 0 -> 0 B, 0` | `~1.4x` faster (`-29%`), cadence padding + no-op EWMA CAS skip |
| `bootstrap` `AdaptiveLimiter_AllowReleaseParallelVaryingLatency` | — | `195.0–209.3 ns/op` | `0 B, 0` | New varying-latency contention baseline |
| `hermes` `HermesConcurrentReadWrite` | `145.7–160.1 ns/op` | `77.14–82.07 ns/op` | `79–82 B, 3 -> 69–72 B, 3` | `~1.9x` faster (`-48%`), COW `projectionsSnap` + `partition` split |
| `hermes` `HermesConcurrentReadWrite_PrebuiltKeys` | `133.5–140.9 ns/op` | `54.06–57.47 ns/op` | `62–64 B, 1 -> 45–49 B, 1` | `~2.4x` faster (`-59%`) |
| `wsmetrics` `RecordLatency_SteadyState` | `21.99–24.95 ns/op` | `19.77–20.77 ns/op` | `22 B, 0 -> 0 B, 0` | Eliminated periodic slice growth churn via fixed ring |
| `wsmetrics` `Snapshot_FullLatencyRing` | `371,763–375,131 ns/op` | `12,131–12,861 ns/op` | `8192 B, 1 -> 8192 B, 1` | `~30x` faster (`-96.7%`), `slices.Sort` replaces O(N^2) sort |
| `observability` `Collector_HotPaths/HTTPRequest` | `53.90–58.80 ns/op` | `28.13–28.50 ns/op` | `24 B, 1 -> 0 B, 0` | `~2.0x` faster, composite `httpRequestKey` |
| `observability` `Collector_HotPaths/Dispatch` | `57.32–59.34 ns/op` | `41.70–41.96 ns/op` | `48 B, 1 -> 0 B, 0` | `~1.4x` faster, composite `opStateKey` |
| `observability` `Collector_HotPaths/Worker` | `51.64–53.67 ns/op` | `29.54–31.10 ns/op` | `24 B, 1 -> 0 B, 0` | `~1.7x` faster, composite `tripleKey` |
| `observability` `Collector_HotPaths/Concurrency` | `50.63–54.21 ns/op` | `29.24–30.21 ns/op` | `32 B, 1 -> 0 B, 0` | `~1.8x` faster, composite `tripleKey` |
| `observability` `Collector_HotPaths/ConcurrencyGauge` | `39.82–41.35 ns/op` | `29.72–30.47 ns/op` | `16 B, 1 -> 0 B, 0` | `~1.35x` faster, composite `opStateKey` |
| `observability` `Collector_HotPaths/ConcurrencyDuration` | `59.91–62.56 ns/op` | `49.67–49.90 ns/op` | `24 B, 1 -> 0 B, 0` | `~1.24x` faster, composite `tripleKey` |
| `scratch` `ScratchArena_64B` | `2.967–3.272 ns/op` | `2.969–2.986 ns/op` | `0 B, 0 -> 0 B, 0` | Unchanged |
| `scratch` `ScratchArena_AllocAligned64B` | — | `3.969–4.051 ns/op` | `0 B, 0` | New 64-byte aligned arena baseline |

NOTE: `AdaptiveConcurrencyController.tryAcquire` intentionally kept its CAS loop instead of switching to add-then-rollback.
Add-then-rollback can transiently raise `inflight` above `limit`, breaking `wakeNext` liveness and `Stats().Inflight <= Stats().Limit`.

### Bitmask Scheduler, Busy-Mask Pool Selection, and Locality-Tier Pass (2026-12-20)

Measured warm on Apple M1 Pro (`darwin/arm64`, 6 performance cores and 2 efficiency cores, 128-byte cache lines, Go 1.26.12, Rust release build).
Owning practices: [memory_cpu_sympathy_practices.md](memory_cpu_sympathy_practices.md) and [game_runtime_practices.md](game_runtime_practices.md).

#### 1. Rust `ovrt-native` `BitmaskScheduler` vs legacy `Arc<Mutex<mpsc::Receiver>>`

Command:

```bash
cargo build --release --manifest-path runtime-sdk/rust/Cargo.toml -p ovrt-native --bin scheduler_bench
runtime-sdk/rust/target/release/scheduler_bench
```

| Workload (`250 ms/cell`, 2 runs) | Legacy shared mutex queue | `BitmaskScheduler` (4 priorities) | Notes |
| :--- | ---: | ---: | :--- |
| Steady state, 1 thread | `63.25–74.25 M ops/s` | `26.08–26.33 M ops/s` | Safe-Rust per-slot `Mutex` cost (`#![forbid(unsafe_code)]`) |
| Steady state, 2 threads | `31.58–39.40 M ops/s` | `40.54–52.51 M ops/s` | `1.0x–1.6x`; `<2%` spread across priorities |
| Steady state, 4 threads | `14.60–16.74 M ops/s` | `78.31–96.10 M ops/s` | `4.7x–6.5x` (`norm_cv 0.006–0.075`) |
| Steady state, 6 threads (P-core knee) | `12.67–13.89 M ops/s` | `98.53–131.41 M ops/s` | `7.6x–10.4x` (`norm_cv 0.035–0.049`) |
| Steady state, 8 threads | `11.35–11.58 M ops/s` | `104.76–145.31 M ops/s` | `9.2x–11.5x` (`norm_cv 0.072–0.083`) |
| Oversubscription, 8 threads on 1 subtree | `12.13–12.56 M ops/s` | `4.61–4.64 M ops/s` | Single-subtree safe-Rust slot mutex + 4 RMWs vs 1 channel lock |
| 1P-NC handoff, 1–6 consumers (200k items) | `5.87–14.46 M ops/s` | `2.02–6.31 M ops/s` | Bounded by safe-Rust slot mutex on empty `u64` payloads |
| Urgent `Realtime` wait (`workers=6`, `n=1000`) | No priorities | `p50 1.67–1.71 µs`, `p99 2.92–3.21 µs` | `low_starvation_completed = 64/64 (100.0%)` via `boost_starved` |
| End-to-end `NativeRuntimeHost::dispatch_with_priority` (64 B echo) | — | `310k–339k ops/s` (1c), `220k–249k ops/s` (6–8c) | Pre-park bounded spin (256 iters) improved 1c throughput `+72%` vs 16-iter spin |

#### 2. Go `runtimehost.ProcessPool` `busyMask` selection and `DecideWithLocalityTiers`

Command:

```bash
cd runtime-sdk/go && go test -run=^$ -bench='BenchmarkProcessPoolSelectContended|BenchmarkProcessPoolExecute|BenchmarkDispatchDecide' -benchmem -count=3 ./runtimehost
```

| Benchmark (`-count=3` range) | Linear `TryLock` / Baseline | `busyMask` / New | Heap (`B/op`, `allocs/op`) | Change |
| :--- | :--- | :--- | :--- | :--- |
| `ProcessPoolSelectContended16` | `20.07–20.13 ns/op` | `22.05–22.12 ns/op` | `0 B, 0 -> 0 B, 0` | Parity at 16 workers (`O(1)` floor) |
| `ProcessPoolSelectContended64` | `76.57–79.39 ns/op` | `22.01–22.59 ns/op` | `0 B, 0 -> 0 B, 0` | `~3.5x` faster; flat `22 ns` from 16 to 64 workers |
| `ProcessPoolSelectContended64_Parallel` | `42.97–43.54 ns/op` | `0.80–0.84 ns/op` | `0 B, 0 -> 0 B, 0` | `~52x` faster; reads shared MESI `S` mask instead of 63 speculative `TryLock` RFOs |
| `ProcessPoolExecuteOwned1KB` | `1,799–1,842 ns/op` | `1,792–1,863 ns/op` | `1257 B, 5 -> 1257 B, 5` | No regression |
| `ProcessPoolExecuteInto1KB` | `1,679–1,713 ns/op` | `1,674–1,689 ns/op` | `232 B, 4 -> 232 B, 4` | No regression |
| `DispatchDecideLocalityTiers` (32 lanes, 3 tiers) | New baseline | `28.18–28.30 ns/op` | `0 B, 0` | Allocation-free tiered placement |

#### 3. Browser game-runtime & WebGPU upgrades (`@ovasabi/runtime-browser`)

Command:

```bash
cd runtime-sdk/ts/browser-host && npm run typecheck && npm test && npm run bench -- --run src/browserScheduler.bench.ts
```

| Benchmark (Apple M1 Pro, Vitest 5) | Baseline / FIFO | New (4 priorities / bitmask) | Mean / p99 | Change |
| :--- | ---: | ---: | :--- | :--- |
| `SabBitmaskQueue` vs `RuntimeSharedArena` FIFO (`realtime`) | `1.05 M ops/s` (`±5.27%`) | `7.16 M ops/s` (`±0.09%`) | `140 ns` / `200 ns` | `~6.8x` faster, zero-alloc `tryPopInto` |
| `SabBitmaskQueue` (`low`) | `1.05 M ops/s` (`±5.27%`) | `7.07 M ops/s` (`±0.10%`) | `141 ns` / `200 ns` | `~6.7x` faster (`1.01x` spread vs `realtime`) |
| `SabBitmaskQueue` (`normal`) | `1.05 M ops/s` (`±5.27%`) | `6.00 M ops/s` (`±0.12%`) | `167 ns` / `300 ns` | `~5.7x` faster |
| `RuntimeWorkerPool` 32-worker select (legacy `Array.from().filter()` vs `idleMask`) | `4.39 M ops/s` (`±0.24%`) | `35.50 M ops/s` (`±0.42%`) | `28 ns` / `<100 ns` | `~8.1x` faster, zero array allocations |
| `GpuComputeScheduler` enqueue (4 bands) + `drainFrame(4)` | New baseline | `1.23 M batches/s` (`±0.38%`) | `~813 ns/batch` / `1.3 µs` | `~203 ns/pass` with pacer duty gating |
| `GpuComputeScheduler` sync `admit("realtime")` / unkeyed `"low"` | New baseline | `35.59 M` / `33.57 M ops/s` (`±0.10–0.21%`) | `28–30 ns` / `<100 ns` | Zero-alloc single-encoder frame gate |
| `GpuComputeScheduler` sync `admit("low", "far-shadow-slice", 8)` | New baseline | `24.29 M ops/s` (`±0.12%`) | `41 ns` / `100 ns` | Independent per-pass starvation aging |

Limits of this evidence:

1. `ovrt-native` forbids `unsafe` code (`#![forbid(unsafe_code)]`), so `BitmaskScheduler` stores payloads in per-slot `Mutex<Option<T>>` cells instead of raw `UnsafeCell` pointers. That costs ~25 ns per round-trip on single-thread and single-subtree microbenchmarks, while still scaling `9.2x–11.5x` faster on multi-worker workloads.
2. `ProcessPoolSelectContended64_Parallel` measures the worst-case saturation probe where 63 workers are busy and 1 worker is contended across 8 goroutines; real process exchanges remain bounded by kernel round-trip latency (`~2.9 µs` on `shm-epoch`).
3. `browserScheduler.bench.ts` runs in Node V8 on Apple M1 Pro without a browser GPU driver; real WebGPU frame timings remain governed by `GpuFramePacer` hardware timestamps.

Evidence ledger:

- Public contracts: additive Rust APIs (`ovrt_native::scheduler::{BitmaskScheduler, TaskPriority, BoostCursor, SchedulerConfig, PushError}`, `NativeRuntimeHost::{with_slots_per_subtree, dispatch_with_priority, contains_higher_priority, boost_starved}`, `ovrt_dispatch::decide_with_locality_tiers`), additive Go API (`runtimehost.DecideWithLocalityTiers`), and additive TypeScript APIs (`frameClock` `FramePriority` / `frameBudgetMs` / `frameClockHasHigherPriority` / `frameClockMetrics`, `GpuComputeScheduler`, `SabBitmaskQueue`). Existing signatures and Cap'n Proto layouts are unchanged.
- Invariants preserved: `#![forbid(unsafe_code)]`, bounded queue capacities (`CP-02`), default `NativeRuntimeHost::new` saturation bound (`workers * 1`), fail-closed jurisdiction/deadline filtering, 128-byte cache-line isolation, and backward-compatible `onFrame(cb, cadenceMs)` and `RuntimeWorkerPool` load balancing.
- Evidence: 40 `ovrt-native` tests, 32 `ovrt-dispatch` tests, `cargo clippy --all-targets -- -D warnings`, `make test-rust-loom` (all 10 models including 3 new bitmask/idle-mask/boost proofs), `go test -race ./runtimehost`, 38 `@ovasabi/runtime-browser` test files (345 tests including 4-thread `worker_threads` `SharedArrayBuffer` `Atomics.wait`/`notify`), `tsc --noEmit`, `reuse_catalog.mjs check`, and warm Apple M1 Pro before/after benchmarks.
- Fallbacks preserved: `ProcessPool` pools above 64 workers fall back to the linear scan; `RuntimeWorkerPool` above 32 workers or when all workers are busy falls back to allocation-free least-in-flight scan; empty `tier_masks` / `tierMasks` delegate directly to `decide` / `Decide`; `onFrame` defaults to `normal` priority and unbounded frame budget (`0`); `NativeRuntimeHost::dispatch` defaults to `TaskPriority::Normal`.
- Scope touched: `runtime-sdk/rust/crates/ovrt-native`, `runtime-sdk/rust/crates/ovrt-dispatch`, `runtime-sdk/go/runtimehost`, `runtime-sdk/ts/browser-host`, `tooling/reuse_catalog.tsv`, and three performance docs.
- Regression guards: Loom interleaving proofs, `TestProcessPoolCacheLineIsolation`, priority ordering and locality-tier unit tests, `frameClock.test.ts`, `gpuComputeScheduler.test.ts`, `sabBitmaskQueue.test.ts`, `scheduler_bench`, `BenchmarkProcessPoolSelectContended*`, and `browserScheduler.bench.ts`.
- Documentation updated: `memory_cpu_sympathy_practices.md`, `system_profiling_practices.md`, and `foundation_benchmarks.md`.

## Guardrails

1. Same-process hot dispatch must stay allocation-free.
2. Binary frame paths must allocate less than JSON compatibility paths.
3. Borrowed views must not retain data beyond the source frame lifetime.
4. Any new high-volume ingestion path must benchmark batch primitives against
   per-record writes.
5. Any benchmark improvement that changes behavior must land with correctness
   tests. Cover malformed input, cancellation, oversized frames, and diagnostics.
6. Any optimized lane must prove refinement against the lane it replaces. Prove
   the same metadata, the same payload semantics, the same terminal event, and
   the same error class.
7. Hard bounds are behavioral contracts, not benchmark targets. Queue depth,
   acquire timeout, write deadline, retry cap, and frame size need direct tests.
8. Key and shard routing functions must stay allocation-free, because they sit
   on every routed operation. A change to the routing hash needs a parity oracle
   proving that no key changes shard. A routing-hash change is a silent data
   remap, not a performance change.

## Method rules learned from these runs

1. Measure allocation as a slope across two duration windows for parked, wait,
   or daemon loops. Fixed per-call costs are identical between windows and
   cancel out. An absolute ceiling breaks whenever the runtime shifts a fixed
   cost.
2. Profile before you attribute a cost. Three lanes in this document had a cause
   that reasoning had named wrongly.
3. Never benchmark a transport against a trivial unit. The unit's own cost hides
   the transport's.
4. Report enough cardinalities to expose the growth curve. One data point cannot
   separate a constant cost from a linear one.
5. Shape the MTU when you emulate a network on loopback. The 65536-byte loopback
   MTU hides TCP slow start, which is the largest cost on a high-latency link.
