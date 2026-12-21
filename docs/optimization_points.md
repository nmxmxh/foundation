# Optimization Points

Date: 2026-05-22

This document tracks the deliberate performance and architecture carryovers folded into the scaffold after reviewing product histories and the current performance synthesis. For cross-cutting Go, networking, PostgreSQL, Rust, benchmarking, and documentation-tracking practices, see `docs/performance_practices.md`. For TLA+/`Specifying Systems` state-machine, invariant, liveness, real-time bound, composition, and refinement practices, see `docs/tla_architecture_practices.md`. For Go concurrency bug taxonomy and practices extracted from `go-study.pdf`, see `docs/go_concurrency_bug_practices.md`. For deep-dives into classic optimization techniques, see `docs/info/coding_magic.md`.

## Adopted immediately

1. Compact route metadata and generated route manifests reduce drift between backend and frontend.
2. Environment-shaped queue budgets avoid hardcoded throughput assumptions.
3. Shared event metadata keeps correlation, idempotency, and locale context visible early.
4. Runtime buffer offsets and epoch indices are generated once in the shared `runtime-sdk` instead of hand-coded in each app.
5. Rust/WASM reads an app-owned Cap'n Proto input message and writes an app-owned Cap'n Proto output message into the runtime buffer.
6. The browser decodes the output region with generated `capnp-es` readers rather than manual field extraction.
7. The frontend is organized around feature boundaries, lazy routes, and app-owned `Minimal*` primitives instead of page-local styling drift.
8. Request replay keys are now scoped by metadata context so cached read responses cannot bleed across session, user, or organization switches.
9. In-flight request coalescing now defaults to replay-safe read commands; mutating flows require explicit opt-in dedupe instead of being collapsed accidentally.
10. Loading state is tracked with reference-counted scoped keys instead of a single fragile boolean so concurrent actions do not hide each other.
11. Redis listener dispatch uses blocking fan-in workers instead of sleep-based polling loops.
12. Handler registration now uses an execution controller with bounded concurrency, acquire timeouts, and token-bucket rate limiting with burst support.
13. Public routes should keep the heavy application shell lazy-loaded and only warm the assets needed for the next likely route family.
14. Runtime bootstrap state that must survive HMR or code splitting should live on a process-level singleton (`window`/`globalThis` or equivalent module singleton), not component-local state.
15. Stale chunk/module failures should trigger one-shot cache and service-worker refresh plus reload, instead of leaving the app in a white-screen state.
16. Hot-path parsing should precompile regexes, centralize normalization, and use bounded caches when the same values recur heavily.
17. Performance work must start with a behavior boundary and a baseline measurement: profile, benchmark, load test, query plan, or production telemetry.
18. Go hot paths should follow the stack-first allocation ladder: use caller-stack values, `scratch.StackIndex` for small duplicate checks, and iterative `*Into` helpers (`database.QueryAllInto`) first; use `scratch.Arena` (or lazy `scratch.ArenaProvider`) for dynamic pointer-free frame buffers and recursive encoders; use caller-owned buffers for bounded FFI; and reserve `sync.Pool` for heavy stateful objects.
19. Concurrency defaults must be bounded and observable: worker pools, buffered channels, queue depth, acquire timeouts, context cancellation, and rejection metrics are part of the contract.
20. Network tuning follows the runtime ladder: direct/frame dispatch for same-process hot paths, `ffi`/`shm`/`stdio` for native runtime boundaries, generated protobuf or `grpcsvc.Frame` for cross-host service calls, and JSON only as a compatibility adapter.
21. PostgreSQL tuning starts with `EXPLAIN (ANALYZE, BUFFERS)` and `pg_stat_statements`; indexes must match actual predicates, and high-volume writes should use `COPY`, `pgx.CopyFrom`, or driver-native batching.
22. Long-lived connection paths must document deadlines, write queue bounds, topic authorization, lifecycle cleanup, backpressure, and overload shedding.
23. Significant performance decisions must update the relevant doc in the same change set: coding, database, benchmark, runtime, WebSocket, or this optimization tracker.
24. High-risk concurrency and transport optimizations must name visible state, hidden state, invariants, liveness/fairness, real-time bounds, and refinement/parity tests before becoming defaults.
25. Scale proof must include load-shaped local regression tests before service-backed load tests: tenant predicates, fanout, reconnect/churn, stampede coalescing, queue saturation, config convergence, and p95/p99 latency.
26. Hot fanout paths should prefer exact topics plus pre-indexed target sets. Wildcards remain useful for observability and broad subscriptions, but product hot paths should not scan broad pattern state per event.
27. Bounded observability buffers should use fixed rings instead of append-and-slice retention. Sustained event pressure must not allocate just to keep the latest `N` records.
28. WebSocket broadcast pressure should copy from a contiguous local connection index; map scans are acceptable for maintenance paths, not for high-frequency fanout.
29. In-memory test stores should model real query shape: tenant/scope indexes first, then scalar filter indexes, with defensive copies preserved at public API boundaries.
30. The scaffolded Postgres schema must include the same state-store table, uniqueness constraints, and scoped indexes that `server-kit/go/database.PostgresDB` expects. A generated app should not boot with `STATE_STORE_DRIVER=postgres` against a schema that only exists in the adapter.
31. At 1M local scale, avoid confusing target lookup with delivery. Resolving a user/device target should stay indexed; broadcast routing should use adaptive borrowed batches, while delivery remains bounded by per-connection write queues and slow-client policy.
32. Colon-delimited event names are not arbitrary strings in hot paths. Exact subscriptions should use direct maps, prefix wildcards such as `tenant:org_0042:*` should use prefix buckets, and complex wildcard scans should stay off product fanout lanes.
33. Store indexes must match both predicate and result order. For bounded list reads, the right shape is scoped/filter candidate selection plus order-aware early stop at `LIMIT`, not "scan broad state, sort everything, then trim".
34. Binary frame control fields have different cardinality. `EventType` and `SchemaVersion` are bounded vocabularies and can be interned in owned compatibility decode; `CorrelationID` and payload bytes are per-message data and must remain owned or borrowed according to lifetime.
35. The local Redis memory driver must behave like a real coordination substrate for tests: copied values, TTL expiry, token-checked locks, pattern pub/sub, approximate-cardinality API shape, and monotonic stream group read/ack semantics. Placeholder success paths hide contract drift.
36. Correlation tracing should start as a bounded local substrate: record compact per-correlation lifecycle events in a ring-like collector, then build debug endpoints/UI on top. Do not make trace introspection an unbounded event store.
37. Proto definitions are now a compiler input for nervous-system checks. Mutating request/response pairs should generate lifecycle contract vectors and call `VerifyCommandLifecycle`, so event naming, terminal refinement, idempotency, tenant scope, and worker metadata stay generated behavior.
38. Runtime pressure needs first-class local signals before service-backed load tests: event publish/receive trace, worker enqueue/process trace, Redis op latency/error counts, database op latency, pgx pool pressure, acquire-timeout errors, and queue depth. Service-backed benchmark configs and processes stay foundation-only; scaffolded projects inherit only minimal runtime budgets and debug endpoints.
39. Goroutine creation is a performance and liveness budget, not just syntax. Hot fanout, registry dispatch, Redis listeners, runtime workers, and batch ingestion must prefer bounded owners over unbounded per-item launches.
40. Message passing is not automatically safer than shared memory. Channel ownership, close authority, buffer capacity, select shutdown priority, and send/receive cancellation are part of the hot-path contract.
41. Timer/ticker usage belongs in the same lifecycle discipline as goroutines and channels. Avoid zero-duration placeholder timers, stop owned timers/tickers, and test timeout/cancel paths under load-shaped shutdown.
42. Go runtime deadlock and race detectors are evidence, not proof. Performance-sensitive concurrency work needs explicit leak/blocking tests, race runs where shared memory exists, and targeted select/channel/WaitGroup negative tests.
43. Mixed lock/channel/wait paths are high-risk optimization zones. Do not hold mutexes across blocking message operations, waits, or callbacks; when a fast path needs both shared state and messages, model the ownership boundary first.
44. Columnar storage is now an explicit analytical lane, not a replacement for Postgres command truth. Use it for append-heavy facts, telemetry, reports, exports, and vector/batch compute where column pruning, late materialization, compression, and SIMD-friendly contiguous buffers are measurable wins.
45. Runtime arena payloads should evolve toward Arrow-compatible columnar batch descriptors for scan-heavy work: schema metadata, row count, validity bitmap, offsets buffer, and typed value buffers. Row contracts stay protobuf/Cap'n Proto; columnar batches are internal runtime/read-model payloads.
46. Virtual-memory behavior is part of hot native/runtime evidence. Cold/warm page-cache runs, minor/major page faults, RSS/PSS, mmap footprint, TLB/cache behavior, and NUMA placement belong in benchmarks when shared-memory, mmap, or large columnar payloads dominate.
47. FFI is a versioned calling-convention contract. ABI tests must cover version mismatch, null pointers, invalid lengths, UTF-8 diagnostics, error-buffer truncation, status codes, and parity against a non-FFI lane before product runtime units rely on it.
48. Query-engine thinking is now the default database review model: projection pushdown, predicate pushdown, limit pushdown, partition pruning, late materialization, and batch/stream execution must be visible in repository SQL and EXPLAIN evidence.
49. SSD performance work must reason about total write amplification, not just query latency. Review heap rewrites, index count, WAL bytes, full-page images, checkpoint cadence, autovacuum churn, HOT update ratio, TOAST-heavy row updates, and retention deletes before tuning hardware.
50. Postgres remains the row-store truth. Storage-engine ideas such as out-of-place page placement, hot/cold deathtime grouping, FDP/ZNS placement, and GC-unit alignment are useful mental models, but Foundation applies them through schema shape, append partitions, sidecar tables, retention drops, and measured WAL/vacuum/index pressure.
51. CPU microarchitecture is now a review layer for hot paths. Runtime arenas,
    database scans, websocket fanout, worker queues, and native kernels should
    count cache lines, preserve contiguous scan layouts, avoid pointer chasing,
    and isolate contended atomics before reaching for wider parallel lanes.
52. Search remains Postgres-owned by default. Weighted `tsvector`, `pg_trgm`,
    JSONB/expression indexes, tenant predicates, deterministic cursors, and
    projection-lag evidence come before any external search projection.
53. GPU is a throughput batch lane, not a control-plane shortcut. Promote work
    only after the bottleneck, transfer/readback cost, data layout,
    synchronization scope, fallback lane, and parity tests are explicit.
54. GPU tuning is empirical. Workgroup size, work per invocation, kernel
    fusion/fission, shared memory, register pressure, coalescing, occupancy,
    atomics, and auto-tuning parameters belong in benchmark notes when changed.
55. Branch predictability and memory-level parallelism are measured properties,
    not assumptions. Branchless rewrites, manual prefetch, SIMD, and higher
    fanout require profiles or benchmarks that include cache misses, branch
    misses, allocations, and p95/p99 behavior.
56. LSM/SSTable lessons translate into Foundation as append-only partitions,
    replayable outbox/audit/fact lanes, read-model refresh, VACUUM/analyze
    hygiene, and bounded worker pressure. They do not change Postgres being the
    durable row-store authority.
57. Database overload must surface as controlled pressure signals: pool acquire
    timeout, lock timeout, statement timeout, idle-transaction timeout, WAL
    growth, checkpoint pressure, autovacuum lag, and replica replay lag.
58. Native GPU acceleration has its own compatibility lane. Device capability,
    driver/runtime version, feature support, stream/queue ordering, graph
    support, memory-pool behavior, and fallback path must be declared before a
    kernel becomes a Foundation runtime option.
59. GPU correctness includes asynchronous failure and numeric drift. Launch
    status, synchronization status, device assertions, sanitizer gaps, ULP
    tolerance, NaN/Inf handling, reduction order, and host/device accuracy
    belong in tests for every non-trivial GPU lane.
60. Memory-Level Parallelism (MLP) & Interleaved Loop Accumulation:
    Scalar reduction fallbacks (`sumFloat64sScalar`), validity mask null counts,
    and bitmap selection bitwise operations use 4-way interleaved accumulators
    and word-at-a-time loop processing. Breaking CPU pipeline latency chains
    improves scalar reduction throughput by up to 4.13x (a 75.8% reduction in
    latency/cycle count) without SIMD build dependencies (source: Lemire 2026).
    Propagated 2026-08-04: the word kernels are consolidated in
    `server-kit/go/hermes/columnar_mlp.go` (`popcountWords`/`andWords`/`orWords`/
    `andNotWords`/`notWords`); all six call sites route through them and
    `SelectionBitmap.maskValidity` was moved onto the branch-free bulk+tail form.
    Applicability is bounded to tight loops over large homogeneous arrays — i.e.
    the columnar/bitmap engine; a survey found no other hot reduction loops in
    server-kit (`money.Sum`, `worker` counters are cold, small-N, order-sensitive
    and were deliberately left alone). Measured gains and reproduction command:
    see docs/foundation_benchmarks.md (2026-08-04 entry).
61. GPU launch and transfer optimizations are edge-case heavy. Default-stream
    serialization, graph capture invalidation, prohibited operations, lazy
    loading, JIT/cache warmth, managed-memory migration, page oversubscription,
    peer access, and memory-pool reuse must appear in benchmark notes when
    those features are used.
62. Interactive runtime performance borrows from AAA game engines: optimize
    frame time, hitch count, first-use latency, pass boundaries, resource
    lifetime, and target-device captures before chasing average FPS or mean
    request latency.
63. Render-graph thinking applies outside rendering. Multi-stage media, canvas,
    GPU, native, streaming, and dashboard work should declare passes, resources,
    barriers, transient lifetimes, fallback lanes, and validation checks before
    low-level optimization.
64. Culling, LOD, instancing, batching, and streaming are data-reduction tools.
    Foundation should filter by visibility, tenant, permission, subscription,
    viewport, quality tier, and interest mask before decoding, ranking,
    uploading, dispatching, or rendering.
65. First-use hitches are production defects. Shader variants, PSOs, WebGPU
    pipelines, WASM modules, FFI backends, prepared SQL, route handlers, and
    hot caches need prewarm or explicit cold-path budgets when they touch the
    first viewport or first interaction.
66. Stable performance markers are now a Foundation review primitive. Marker
    names must be hierarchical and low-cardinality; correlation IDs, tenant IDs,
    hashes, and timestamps belong in fields so traces and captures can be
    compared across runs.
67. Hermes rebuild performance depends on using the right ingestion lane.
    Trusted snapshot refreshes use `BulkLoad`, incremental pure-upsert
    projector batches use `ApplyRecords`, and durable mixed mutation streams use
    `ApplyBatch`. Byte-bound estimation must stay approximate and allocation
    light; do not format every record field just to maintain a guardrail.
68. Typed payload contracts and JSON compatibility performance are separate
    optimization lanes. The 2026-06-02 typed refactor improved indexed/query/list
    and frame adapter paths by removing dynamic maps and conversion churn, but
    regressed HTTP/event JSON decode where compatibility adapters still build
    owned typed object trees early.
69. JSON ingress optimization now means direct decode, not map removal. Hot
    adapters should walk JSON tokens, generated schema fields, or protobuf
    reflection directly into `extension.Object`, domain structs, or preserved raw
    payload bytes. A `json.Unmarshal` to `interface{}` followed by typed
    conversion is an explicit compatibility fallback.
70. Binary/event envelopes should preserve raw payload bytes until the owner
    needs a typed object. Lazy object decode, borrowed views, and schema-guided
    validation are the preferred way to keep binary lanes healthy while retaining
    external JSON support.
71. Hermes service-backed projector performance depends on avoiding per-field
    object churn in trusted batch lanes. `BulkLoad` and `ApplyRecords` should keep
    growing toward borrowed or builder-backed `RecordData` flows, while
    `ApplyBatch` remains the durable mixed-mutation path.
72. Route-planned HTTP dispatch is now an opt-in generated/scaffolded lane.
    Compile path params and included headers once with `CompileDispatchRoute`,
    but do not copy an already-decoded payload merely to pre-size it; the copy
    can cost more than ordinary map growth.
73. Event JSON compatibility should parse envelope control fields separately from
    payload ownership. Single-pass top-level parsing plus lazy payload
    materialization gives the best current balance: time below the old baseline,
    old allocation count retained, and typed payload safety preserved.
74. JSON encoders now have two lanes: deterministic `MarshalJSON` for canonical
    output, drift, signing, and stable logs; unordered `MarshalJSONFast` for
    non-canonical compatibility responses where key order is irrelevant.
75. Hermes rebuild now supports an optional normalized snapshot interface. Keep
    `StateStore` canonical, and let high-performance sources opt into
    `NormalizedSnapshotStore` only when they can hand over already-normalized
    `RecordData` without JSONB re-materialization.
76. HTTP JSON dispatch should not retain raw request bytes unless the route
    explicitly asks for `IncludeRawBody`. Protobuf request bytes are the payload
    contract and remain retained; JSON routes should carry typed payload objects
    and preserve raw body only for audit/replay/streaming compatibility.
77. Redis Stream eventlog drains should avoid per-entry map adapters. Durable
    relay bursts use an ordered field/value append path for the common
    single-envelope field shape, while generic `XAddMany` remains available for
    multi-field stream entries.
78. Binary frame regressions must be split before optimization. Keep separate
    append-only, view-read-only, and full append/view benchmarks so nanosecond
    hot-lane movement can be attributed to write growth, field validation, or
    benchmark noise before changing the codec.
79. JSON encoding is an append-down lane, not a per-node lane. `extension`
    `MarshalJSON`/`MarshalJSONFast` write through one growing buffer via internal
    `appendJSON` helpers; canonical output stays byte-identical while allocations
    drop ~81%/93% on a nested document (2026-06-14). This mirrors the decode-side
    token parser — the encode side had the same intermediate-allocation shape.
80. Go SIMD is now a real, opt-in lane behind one experimental gate.
    `Float64Vector.Sum` is the first instance: an AVX2 `float64` column reduction
    over the Arrow SoA buffer, behind `amd64 && goexperiment.simd` with a scalar
    fallback, runtime feature check, tolerance-based parity test, and the
    `make bench-simd` gate. Public APIs stay portable and never expose archsimd
    vector types; ordinary builds stay scalar. Measured ~33% faster than scalar
    on amd64 (Rosetta-emulated; native AVX2 host expected larger). Validity-masked
    reduction and additional numeric kernels (filter, min/max) are the next steps.

81. Hot-path resource handles should be returned and stored as by-value structs
    with release methods, not capture closures or method values. The
    `database.acquireConn` cancel closure and `conn.Release` method values were
    the largest per-op allocators on the DB hot path (2026-07-09); `connLease`
    carries the same semantics allocation-free.
82. Per-operation metric keys with bounded vocabularies must use composite
    struct map keys internally and build display strings only at snapshot time.
    String concatenation per recorded operation is an avoidable hot-path
    allocation (see `observability.opStateKey`, gated by a zero-alloc test).
83. Per-batch builders that hand results to immutable COW snapshots should
    transfer ownership of their maps/slices instead of cloning, when the
    builder is provably discarded after publish (`hermes.indexPublisher`).
84. `pprof alloc_objects` shares are extrapolated from sampled bytes and
    overstate tiny allocations. Use the profile to *locate* allocators, but
    size and verify each cut with `-benchmem` physical allocs/op before and
    after; a "20% of objects" closure can be 2 physical allocs/op.
85. Cumulative allocation and retained footprint are separate evidence lanes.
    Capture `alloc_space`/`alloc_objects` for churn and
    `inuse_space`/`inuse_objects` for retention under the same active workload;
    a small live heap can coexist with gigabytes of short-lived construction.
86. Hermes compact index traversal must not allocate a full-size reconciliation
    map. Count-only reads traverse live indexed candidates directly instead of
    materializing a columnar batch; equality-index counts are guarded at zero
    timed allocations and scale with selected candidates.
87. Predicate pushdown without indexed candidate selection is late
    materialization, not an indexed query. Large range-filter scopes require a
    declared ordered/range or bitmap index with candidates-inspected counters,
    memory/write-amplification budgets, and full-scan parity evidence.
88. Hermes ordered numeric candidate indexes are now an explicit read/write
    trade through `RangeIndexedFields`. Binary-searched intervals preserve the
    full-scan fallback and delivered ~9.1× faster 100K range reads on the
    reference fixture, while one 10K index added ~38% build time and ~27%
    allocated bytes. Promote only measured range-heavy fields.
89. Ordered indexes publish immutable addition/removal deltas and compact at a
    hard depth of 32. This replaced rejected eager rebuilding (~4.9 ms/2.84 MB
    for one 10K update) with amortized updates (~211 µs/133 KB) while preserving
    full-scan and post-compaction parity.
90. Runtime worker scheduling must account for current in-flight ownership, not
    only readiness. The browser runtime pool uses least-in-flight selection with
    rotating tie-breaking so continuously ready workers share bounded work
    without changing request/result semantics.
91. Packet-ring bursts reserve and publish one valid prefix per call. Capacity
    and payload bounds are checked before publication, counters update once per
    burst, and the single-packet API remains the correctness fallback. The
    initial Apple M1 Pro run kept x128 lifecycle work near 45.8 microseconds;
    this is an orchestration/atomicity improvement, not yet a claimed material
    throughput win over the prior 47.9-microsecond reference.
92. Go runtime process execution now exposes `ExecuteInto` as a caller-owned
    output lane while preserving `Execute` as the owned compatibility API. On
    the 1KB fake-exchange benchmark, caller ownership reduced 1681 B/op and 11
    allocs/op to 656 B/op and 10 allocs/op, with mean latency moving from about
    1.74 microseconds to 1.66 microseconds. A bounded persistent exchange loop
    now removes the per-call goroutine and channel: the follow-up measured 1456-
    1457 B/op and 8 allocs/op for owned output, and 432 B/op and 7 allocs/op for
    caller-owned output. Cancellation still terminates the worker before the
    loop reports completion, and restart remains the compatibility fallback.
93. Browser runtime orchestration coverage is a performance guard because
    timeout, saturation, worker removal, pulse fallback, ring backpressure, and
    shutdown cleanup are tail-latency states. The browser-host suite now gates
    at 90% statements/lines/functions and 80% branches; the 2026-07-12 pass also
    fixed orchestrator shutdown so pending timers and promises are rejected and
    removed before worker/pulse ownership is released.
94. Hermes Streaming Accumulator Projections (`AccumulatorStateStore`):
    Maintains running aggregate state, facet frequency tables, running numeric
    metrics (sum, min, max, count, mean), and distinct value reference counts
    updated on every mutation and eviction. Reduces manifest and facet reads
    from O(N) full scans to O(1) constant-time memory lookups (<1.5 microseconds).
95. Multi-Attribute Inverted Bitmaps (`BitmapIndexRegistry`):
    Indexes secondary attributes into packed bit-vectors using stable partition
    slot allocation. Evaluates composite queries (`country:JP AND domain:climate`)
    via word-parallel bitwise AND without memory pointer traversal, executing
    compound queries in <7 microseconds across 10,000 items.
96. Vectorized Columnar Pushdown & SIMD Selection:
    Processes numeric filter comparisons in 64-element block chunks with SIMD
    acceleration under `GOEXPERIMENT=simd` and unrolled word-level scalar fallbacks,
    eliminating per-row branch mispredictions across contiguous numeric vectors.
97. Tiered Chunked Snapshots (`HCS2`):
    Partitions projection snapshots into independently checksummed columnar chunks
    indexed by a root manifest header. Eliminates memory allocation spikes during
    snapshotting of 500k+ records while preserving transparent legacy HCS1 and
    protobuf decoding.
98. In-Memory Catalog Memoization & Short-TTL Facet Caching:
    Memoizes serialized tool descriptors, manifest trees, and multi-source fusion
    models under 10-15s TTL locks for AI agent and MCP query endpoints, reducing
    repeat query latencies from >500ms to <2ms.
99. Server-Kit and Runtime Hot-Path Allocation Ratchet (2026-10-16):
    Precomputed HMAC pads, stack-buffered base64 decoding, and single-string flat
    JSON scanning reduce `JWTManager.ValidateToken` from 27 to 3 allocations.
    Shared header backing arrays and single-key context injection reduce
    `BenchmarkNullLane_06_HTTPSecuredChain` from 68 to 24 allocations.
    Direct `metadata.NormalizeObjectToTransportProto` conversion reduces
    `BenchmarkEnvelope_ToBinary` from 20 to 9 allocations. Uncontended
    `bootstrap.acquireSlot` fast paths, streaming FNV-1a shard hashing in
    `hermes.shardedMap`, stack-buffered hex codecs in `placement`, and reusable
    `ovrt-native` stdio frame buffers complete the pass.
100. Vectorized Multi-Byte ASCII Delimiter Scanners & Arrow Selection (2026-10-23):
    `hermes.ScanDelimiter2`, `ScanDelimiter4`, and `ScanByte` accelerate delimiter
    searching via Go 1.26 `simd/archsimd` AVX2 vectorization (`amd64 && goexperiment.simd`)
    and branch-free 64-bit SWAR kernels on scalar/ARM64. Evaluates `SelectContainsDelimiter`
    over Arrow `StringVector.BytesSlice()` memory in 53 microseconds across 10,000 rows
    (44% faster) with strictly 0 heap allocations when reusing bitmaps, saturating
    bandwidth at 9.05 GB/s (SWAR) and 30+ GB/s (AVX2).
101. In-Place Storage Reclamation & Kernel Extent Hole Punching (2026-10-23):
    `kernellane.PunchHole` and `PunchHolePrefix` dynamically deallocate physical disk
    blocks via Linux `fallocate(FALLOC_FL_PUNCH_HOLE)` and Darwin APFS `fcntl(F_PUNCHHOLE)`
    without modifying logical file sizes. Punch ranges align inward to whole 4 KiB blocks on
    every platform, so partial blocks keep their bytes. `kernellane.Reclaimer` frees the
    consumed prefix of a streamed source file. It is write-ahead: the checkpoint is synced
    before any block is freed. A restart must resume at a part or frame boundary, because a
    compressed stream cannot resume mid-frame and a freed prefix cannot be read again.
    Status (2026-11-01): the only production caller is `bulk.Manager.IngestFile` with the
    opt-in `ReclaimSource`, for same-host spool files (see `transfer_lane.md`). In-memory
    lanes (HTTP and WebSocket compression, streamed parts) have no source file, and S3
    `PutFile` and Hermes snapshots must keep their source bytes, so they do not use it.
102. Runtime Buffer Zero-Copy Deserialization and Memset Eradication (2026-10-27):
    Removing eager output buffer zeroing and empty diagnostic memsets in `ovrt-native/src/stdio.rs`
    eradicates 2,816 bytes of redundant memory writes per exchange. `native process_runtime_buffer_in_place`
    drops from 61.93 ns to 29.55 ns per operation (a 52% latency reduction). Monolithic 32-byte
    descriptor table slice reads in `ovrt-native/src/arena.rs` reduce slab descriptor overhead
    from 11.24 ns to 6.48 ns per operation (42% faster). Rust epoch wait policy default sleep
    caps align with Go at 20 microseconds, and `ovrt-core::maplet` introduces zero-allocation
    cuckoo structures (`WideMaplet`, `CountingMaplet`) with power-of-two bitwise masking.
103. Bulk Auto Compression by Trial (2026-11-01): `EncodingAuto` compresses a 64 KiB
    sample with pooled zstd and stores identity when the sample does not shrink to 90%.
    On 1 MiB parts, zstd fastest gave the smallest output on JSON (0.094 against gzip
    0.106), logs (0.149 against 0.180), CSV (0.493 against 0.509), and structured binary
    (0.469 against 0.559), and ran 1.4x to 2.2x faster. The old byte heuristic stored
    structured binary raw. Choosing a codec for each payload gave no further gain.
104. Server-to-Browser Runtime Frames (2026-11-01): the WebSocket server sends a binary
    envelope of 384 B or more as a gzip runtime frame (`OVRT` header, the layout in
    `runtime-transport/ts/src/compression.ts`) when the client lists gzip in `?compression=`.
    `@ovasabi/runtime-transport` advertises what `DecompressionStream` can decode by default;
    `compression: { enabled: false }` turns it off, and `wsCompressionEnabled` turns it off on
    the server. A frame that does not shrink is sent raw. `compress.EncodeRuntimeFrameGzip`
    and `DecodeRuntimeFrame` are the Go codec, and a shared hex fixture keeps both sides equal.
    Only the server-to-browser lane is compressed: direct dispatch is in process, and Redis
    and eventlog messages stay small on a datacenter network.
    Measured with `make bench-ws-netlab` (see `foundation_benchmarks.md`): on a typical
    Nigerian 4G link a 33 KB push after idle drops from 238.5 ms to 115.4 ms, because the
    frame fits TCP's initial window. On EDGE a 269 KB push drops from 9.9 s to 2.1 s.
    Tuning (2026-11-01): frames use gzip level 6; hosts that end browser TCP set
    `tcp_slow_start_after_idle = 0` and BBR. See the frame tuning entry in
    `foundation_benchmarks.md`.
105. GPU Host, Wasmtime, and Native Rust Performance Pass (2026-11-27):
    - **GPU Host and Surface Pacing**: `RuntimeWebGpuHost` adds a 128-entry bind-group LRU
      cache, a 4 MiB staging scratch cap, and `beginComputeBatch()` for multi-pass chains.
      `GpuFramePacer` uses pre-allocated `timestampWrites` descriptors and `sampleStride`.
      `renderSurfaceClient.ts` adds optional epoch-deduplicated `gpuMs / frameBudgetMs`
      demotion with `0.75x` promotion hysteresis and ignores `"completion"` IPC timestamps.
      `renderSurfaceWorker.ts` forwards `framesInFlight` and `warm()` state to `build()`.
    - **Wasmtime and Browser Guest**: `ovrt-wasm-host` reuses the 4 KiB control buffer in
      place (`~1,500 -> ~510 ns/op`, same release guest), borrows slice snapshots, and gates
      watchdog wakes. The bench guest is now a release build; see `foundation_benchmarks.md`.
      `ovrt-browser` uses `with_bytes`, coalesces 8 header writes, and uses a 64-slot array.
    - **Native Rust, Dispatch, and `SoABTree`**: `ovrt-dispatch` uses a `u64` latency fast
      path, single tick load, and active-lane `DispatchBlock::decide`. `ovrt-native` uses
      a stack `[u8; 64]` route buffer and a bounded `ResponseSlotPool` (`5.98 -> 2.00`
      allocations). `SoABTreeMap` uses iterative lookup, `PREFIX_IS_EXACT`, and split arenas.
      Only the `u64` lookup is faster (`~28.5 -> ~20.6 ns`); string lookups did not change.
    - **Declined lever**: `NativeGpuSlot` kept its `RwLock` owner and every
      `owner_scope.validate()` call. The proposed `ArcSwapOption` and 128-byte alignment
      saved about 3 ns, within noise. They removed a Tier 1 check and added a dependency.
    - **Cross-Language `shm-epoch` Waiter Gating**: Claimed Cap'n Proto slots `8`
      (`idxHostWaiting`) and `9` (`idxKernelWaiting`) in `runtime_buffer.capnp`. Each slot
      holds `waiterUnknown` (0), `waiterParked` (1), or `waiterActive` (2). A waker skips
      the doorbell only for `waiterActive`. A peer built before these slots leaves 0, so it
      always gets the doorbell and never waits for the 5 ms fallback.
      Echo kernel, 0 us service time: `~6.0 -> ~2.9 us/op`. At 100 us or more: no change.
    - **Evidence for the waiter slots**: A loom model proves the store-fence-load pattern,
      and it fails when the producer fence is removed. Go tests cover the doorbell for
      unknown, active, and parked kernels, and fail if the unknown case is skipped.
      The epoch transport tests with the real kernel run only when `OVRT_REFERENCE_KERNEL`
      names a release `reference_kernel`.
      CAUTION: `go test -race` does not instrument mmap memory, so it is not evidence
      for these slots.
106. Frontend Lab Process, SSR, and Real-GPU Metal Pass (2026-11-27):
    - **Vitest Isolation and Shutdown**: `frontend-lab/vitest.config.ts` instantiates one
      `wyw` plugin per project, stubs virtual CSS imports in `dom`, and closes `wyw`
      eval brokers when `server.httpServer` is absent (`dom + ssr + browser` drops from
      14.90 s + 10 s hang to 7.78 s).
    - **SSR Cascade and Critical CSS**: `src/ssr/cascade.ts` indexes parsed selectors by
      rarest required class (`2,230 -> 179 ms`, identical output on 2,304 cases).
      `buildKit.mjs` skips a rebuild only when a content hash of every build input is
      unchanged: kit sources, both lockfiles, tool versions, and the Node version.
      `frontend-kit/ts/vite/criticalCss.ts` runs one pass.
    - **Real-GPU Metal and WebGL2 Backpressure**: `labSurfaces.worker.ts` requests
      `timestamp-query`, compiles one shared WGSL module per cold surface, adds
      `gpu-paced` and `gpu-pipelined` surfaces, and binds WebGL2 fence `settled()`.
      `surfaceLane.gpu.test.ts` verifies hardware duty demotion, 2-frame pipelining,
      and 3-pass `beginComputeBatch()` parity on Apple M1 Pro Metal. The parity test
      uses a `3x + 1` step shader and compares all 16,384 outputs, so a lost pass fails.
    - **Profiling Harnesses**: `loadProfile.mjs` caches Brotli-11 responses,
      `scrollProfile.mjs` stream-aggregates trace events, `cdp-trace.mjs` avoids
      argument spread. `profile/feed.tsx` is not optimized: it is the measured fixture,
      and a faster fixture would make later profile runs look faster with no product change.
107. CPU and Memory Mechanical Sympathy Pass (2026-12-13, [memory_cpu_sympathy_practices.md](memory_cpu_sympathy_practices.md)):
    - **Cache-Line Cadence Isolation**: Padded `security.RateLimiter` (`[16]rateShard`) and `security.TrafficLimiter` (`classStats`) with `cpu.CacheLinePad`, and separated read-only config at offset 0. `RateLimiterAllow_DisjointShardsParallel` dropped from `56.63–60.16` to `11.90–14.46 ns/op` (`~4.8x` faster). `TrafficLimiter_ParallelMixedClasses` dropped from `31.05–32.64` to `24.74–26.98 ns/op`. Isolated `bootstrap.AdaptiveConcurrencyController` across seven cache-line cadence bands and skipped no-op EWMA CAS writes (`AllowReleaseParallel`: `358.4–375.0` to `258.6–262.8 ns/op`).
    - **Hermes Lock-Free Store Snapshots and Partition Split**: Replaced per-read `Store.mu.RLock()` bouncing with immutable `projectionsSnap` (`atomic.Pointer`) and `obsCount` (`atomic.Int64`). Separated reader-hot `partition` pointers from writer-hot `mu`, `epoch`, and `watermark`. `BenchmarkHermesConcurrentReadWrite` dropped from `145.7–160.1` to `77.14–82.07 ns/op` (`~1.9x`), and `PrebuiltKeys` dropped from `133.5–140.9` to `54.06–57.47 ns/op` (`~2.4x`).
    - **Zero-Churn Telemetry Rings and Composite Keys**: Replaced reslice-and-append in `wsmetrics.Collector.RecordLatency` with a fixed circular ring (`22 -> 0 B/op`). Replaced O(N^2) insertion sort in `Snapshot` with `slices.Sort` (`371.8–375.1 us` to `12.1–12.9 us`, `~30x`). Converted `observability.Collector` HTTP, dispatch, worker, and concurrency counters to composite struct keys (`httpRequestKey`, `opStateKey`, `tripleKey`), eliminating 100% of steady-state allocations (`1 -> 0 allocs/op`, `1.24x–2.0x` faster).
    - **Aligned Scratch Arenas and Inward THP Alignment**: Added `scratch.Arena.AllocAligned` (`3.97–4.05 ns/op`, 0 allocs), `scratch.AllocSliceAligned`, inward page-aligned `scratch.AdviseHugePage` (100% test coverage), Rust `ovrt_core::ScratchArena::alloc_bytes_aligned`, and Linux 2 MiB `MADV_HUGEPAGE` in `ovrt_core::SharedMapping`.

**Phase 2 Implementation (Binary-First & Zero-Copy)**:

- **Singleflight Cache**: `GetOrSet` prevents cache stampedes via concurrent request coalescing and double-check locking.
- **Adaptive Concurrency**: Worker engine dynamically scales goroutine pools based on queue depth (up to 64 per queue) to handle traffic spikes.
- **Vectorized Batching**: Support for bulk `EventBatch` envelopes reduces syscall and JS event-loop overhead for high-frequency streams.
- **SharedArrayBuffer Ring Buffer**: Zero-copy log streaming from WASM to the host without main-thread blocking.
- **Beautiful Diagnostics**: High-density, table-aligned logging for sub-millisecond anomaly detection.

**Scale Pressure Pass (2026-05-09)**:

- **Exact Event Fanout**: Exact subscribers are separated from wildcard subscribers; hot tenant events avoid wildcard scans.
- **Prefix Event Fanout**: colon-prefix wildcards are bucketed by prefix so tenant wildcard routes scale with event depth and matching subscribers instead of total wildcard subscriptions.
- **Recent Event Ring**: In-memory and Redis event buses keep bounded recent history with a fixed ring buffer.
- **No-Alloc Event Validation**: common normalized envelopes validate event type and simple metadata without `strings.Split` or metadata map materialization.
- **WebSocket Route Index**: local broadcast resolves from a contiguous connection order index; user and device routes stay map-indexed.
- **Adaptive Broadcast Batches**: broad WebSocket fanout can iterate borrowed target chunks so routing scales by batch count instead of copying a huge slice or invoking one callback per connection.
- **Frame Control String Interning**: owned binary frame decode reuses low-cardinality event/schema strings while keeping correlation IDs owned per message.
- **MemoryDB Filter/Order Index**: scalar `Data` filters narrow tenant-list candidates and order-aware index logs let bounded reads stop at `LIMIT` before broad materialization.
- **Scale Harness**: `appbench` now exercises DB pressure, Redis fanout, WebSocket churn, cache stampedes, queue saturation, config convergence, and mixed p95/p99 latency without external services.
- **1M Scale Slice**: `BenchmarkScale1M_*` validates 1M record/connection/subscription shapes with fixed benchmark iteration counts.
- **Postgres State Store Alignment**: scalar JSONB filters push down before `LIMIT`, state-store methods use acquire/query budgets, raw JSON writes preserve bytes when map mutation is unnecessary, and the scaffold migration creates `governance_state_records` plus scoped indexes.
- **EventEmitter Struct Payload Optimization**: removed `json.Marshal` round-trip from the event publication path by implementing direct reflection-based conversion for custom structs within `extension.FromJSON`.
- **Deduplicated Correlation Extraction**: extracted correlation ID once from prepared metadata context to avoid redundant map lookups.
- **Registry Envelope Ownership**: skipped redundant envelope metadata cloning after decoding fresh payloads in the service registry dispatch.
- **Extended Registry Metrics**: added queue capacity and current length fields to `MetricsSnapshot` to monitor backpressure.
- **Handler Context Cancellation Check**: added context error checks in `graceful.Handler` to prune event emission on aborted requests.
- **Worker Backoff Timer Leak Fix**: ensured `timer.Stop` is always invoked when retrying worker jobs to prevent memory leaks.
- **Memory Client Batch Allocation Reduction**: reused buffer allocations within the Redis memory client when retrieving key arrays.
- **Lazy Metadata Deserialization**: Binary envelope decoders (`FromBinary`/`FromBatchBinary`) now defer metadata map creation by utilizing a `lazyMetadata` field, materializing the map only when `MaterializeMetadata()` is explicitly called. A zero-allocation fast-path validation is executed directly on the un-materialized protobuf structure.
- **Direct Struct Reflection Mapping**: Added direct `reflect.Struct` mapping support in `extension.valueFromReflect` to dynamically convert Go structs to `extension.Object` maps without a heavy `json.Marshal`/`json.Unmarshal` round-trip fallback.
- **Binary Envelope Allocation Regression Gates**: Added regression check test case ensuring binary envelope decoding allocations remain bounded under 10 allocs/op to prevent performance drift.
- **WebSocket Routing Singleflight Coalescer**: Implemented singleflight coalescing keyed by Device ID and User ID in route registration to eliminate Redis connection lock storm bottlenecks during reconnect spikes.
- **Columnar Projection Lane Design**: Authored specification and interface layout for Arrow-compatible Columnar Projection Lane (Structure-of-Arrays) in Hermes to optimize scan-heavy analytical telemetry queries.

- **Runtime Transport Rebuild (2026-08-13)**: both ends of both shared regions now map the same file, so the `shm` exchange copies nothing. Deleted the arena staging buffer, its per-exchange publish copy, `msync`, and the mapped-writer/positional-reader coherence hazard that forced them. Control buffer body 1,903 -> 130 ns; a 64 KiB arena slab read 4,781 -> 10 ns, because `Arena::descriptor` had been issuing four separate four-byte `pread`s per table entry, making a columnar batch cost a syscall and an allocation per column. Full reasoning in `runtime_transport_optimization.md`.
- **Epoch Doorbell Transport (`shm-epoch`, opt-in)**: the crossing is a release store to a shared epoch slot rather than a pipe frame and a blocking read. End to end 16us -> ~4us against a reference kernel; 10^6-exchange soak clean; SIGKILL detected in 0.01s against a one-hour timeout via a supervisor goroutine, since a dead kernel and a slow one write the same nothing to a slot. `ProcessTransportAuto` still resolves to `shm`; a transport that silently upgrades itself moves every pool at once.
- **Epoch Wait Cap Correction**: `DefaultEpochMaxSleep` 200us -> 20us. A parked waiter overshoots the reply by up to its sleep cap, which made the epoch transport *slower than the pipe it replaces* for any kernel taking hundreds of microseconds — measured 32% slower at 500us of service time, and reported independently at 38% from a real workload. A pipe cannot overshoot. `ProcessPoolOptions.EpochWaitTuning` now exposes spin and cap per pool, which the field documentation had claimed for some time while nothing reached it.
- **Pool Warm-Up**: `warmMapping` walks one byte per page of a host mapping at startup (1.499 ms cold -> 16.2 us warmed on 8 MiB) and each worker runs one throwaway exchange to fault the child process in. A cold first exchange costs about 17x its warm price and previously landed on whichever caller arrived first.
- **FFI Allocation Removal**: `FFIPool.ExecuteInto` writes into a caller-owned destination, the ABI error buffer is pooled rather than allocated per call, and the buffer pool holds `*Buffer` rather than `*[]byte`. Steady state is zero allocations per call, asserted by `AllocsPerRun`. `ovrt_ffi::process_buffer` also catches panics at the ABI boundary, because an unwind escaping `extern "C"` aborts the entire Go host.
- **Transport Evidence In Foundation**: `reference_kernel` (echo plus a `runtime.busy` unit with tunable service time) and `transport_evidence_test.go` keep transport benchmarks, the soak and the kill test in the repository that owns the transport. Every previous transport number came from an application repository, which is why a bad default survived unnoticed.
- **Stack-First Allocation, Lazy `ArenaProvider`, and Stack Sets (2026-11-30)**: Verified on Apple M1 Pro (`Go 1.26`) that fixed stack buffers (`BenchmarkStackAlloc_64B`: ~3.1–3.5 ns, 0 allocs) beat `scratch.Arena` (~5.1–5.4 ns) and `sync.Pool` (~15 ns) for small non-escaping frames, and `database.QueryAllInto` (`96.4–97.5 ns`, 0 allocs) beats `QueryAllArena` (`111 ns`) while supporting pointer-carrying structs. Added lock-free `scratch.ArenaProvider` (`WithLazyScratchArena` default on `httpserver.Server`) to avoid pinning `64 KiB` slabs on stack-only or early-exit routes. Replaced small-N (`<= 8..12`) heap maps with stack arrays across `logger` (`AddContext` 442 → ~334 ns, 6 → 4 allocs; `Discriminator` 194 → ~118 ns), `projectiongw.audienceDigest` (177–342 ns / 2–3 allocs → 106–133 ns / 1 alloc, 32 B), `security.allowedRequestHeaders` (1118 ns / 18 allocs → ~208 ns / 1 alloc), `hermes.normalizeIndexedFields` (125 → ~79 ns), `extension.Object.MarshalJSON` (304 B / 3 allocs → 160 B / 1 alloc), and `worker.Job` serialization (6 → 3 allocs). Confirmed via `-gcflags="-m"` that mutually recursive JSON encoders (`extension.Object.MarshalJSONInto`) still mark `dst` as escaping, so `scratch.Arena` or caller-reused slices remain the zero-alloc path there.
- **Hierarchical Bitmask Scheduling, Busy-Mask Selection, and Browser Frame/GPU Priority Lanes (2026-12-20)**: Replaced `ovrt-native`'s shared `Arc<Mutex<mpsc::Receiver>>` queue with safe-Rust 128-byte-aligned 4-priority `BitmaskScheduler` (`9.2x–11.5x` steady-state scaling at 6–8 threads on Apple M1 Pro, `p99 3.2 µs` `Realtime` wait, `100%` starvation coverage, Loom-verified with explicit `SeqCst` Dekker fences). Added 64-bit `busyMask` O(1) idle selection to Go `runtimehost.ProcessPool` (`~3.5x` single-goroutine, `~52x` parallel at 64 workers, `0 allocs`) and zero-alloc `decide_with_locality_tiers` / `DecideWithLocalityTiers` (`28 ns`). Extended `@ovasabi/runtime-browser` with priority/budget `frameClock`, pacer-gated `GpuComputeScheduler` (`1.23 M` 4-pass batches/s), 128-byte-strided `SabBitmaskQueue` (`7.16 M ops/s`, `~6.8x` over `RuntimeSharedArena` FIFO), and zero-alloc bitmask selection in `RuntimeWorkerPool` (`35.5 M ops/s`, `~8.1x`). See `docs/foundation_benchmarks.md`.

## Deferred behind stubs

1. Native Rust render RPC for server-authoritative media execution
2. Live social connector execution
3. Production webhook reconciliation
4. Shared `runtime-transport`, `config-contracts`, and `ui-minimal` extraction after cross-app convergence is proven

## First optimization targets after the scaffold

1. Add bridge-aware queue and reconnect replay helpers so apps can reuse the same request lifecycle discipline without copying store logic.
2. Emit transport diagnostics for replay hits, coalesced requests, queue drain counts, and concurrency-limit rejects.
3. Add service-worker stale-build recovery helpers and tests to the foundation runtime package family.
4. Tighten Rust/Go media-engine boundaries around manifest and quality-report contracts.
5. Promote parser hot-path helpers for regex/date caching into shared utilities once two apps converge on the same fixtures.
6. Add a recurring benchmark/profile review note for runtime lanes, database hot queries, WebSocket saturation paths, and worker queues.
7. Add a docs-tracking check in PR review templates for optimization changes that alter defaults, budgets, or benchmark expectations.
8. Add a Go concurrency review helper that flags risky `WaitGroup`, channel-close, timer, select, and lock/message combinations, then promote only low-noise patterns into hard CP checks.
9. Build a direct streaming JSON decoder for `extension.Object`/`extension.Value`, then route HTTP JSON dispatch, `events.FromJSON`, and JSON payload handling through it without `any` staging.
10. Add benchmark guards for `BenchmarkAppLane_HTTPIngress_JSONToDispatchRequest`, `BenchmarkEnvelope_FromJSON`, `BenchmarkEnvelope_FromBinary`, and service-backed Hermes rebuild/apply allocation budgets so typed-contract work cannot silently move cost into compatibility lanes.
11. Add a Hermes trusted-batch builder that can populate `RecordData` from validated projector rows with fewer per-field owned conversions, then compare it against the current `ApplyRecords` and `ApplyBatch` lanes.
12. Add bounded Hermes ordered/range or bit-sliced bitmap candidate indexes for
    declared high-value numeric fields; benchmark 1K/10K/100K/1M scopes and
    preserve the current full-scan predicate path as the correctness fallback.
13. Decide per pool whether process isolation is still worth its cost. `ffi` is
    about 3x faster than the best process transport and its panic boundary is
    now closed, so for a kernel that is safe Rust with `forbid(unsafe_code)` the
    isolation buys protection against failures that are close to unreachable.
    `internal/kernelhost`-style specs that only build process pools need an FFI
    mode before this can be acted on.
14. Re-measure any `shm-epoch` result taken before the sleep-cap correction.
    Those were taken with a 200us cap and understate the transport by up to a
    third for slow kernels.
15. Consider a futex or `__ulock` parking primitive only if a workload appears
    that parks often *and* is sensitive to wake latency. The sleep-cap fix
    removed the known case; the reasoning that dismissed futexes originally was
    wrong even though its conclusion survived, so reopen this with measurements
    rather than argument.
16. Adopt linear scratch bump arenas (`server-kit/go/scratch`) and 2 MiB Huge-Page mappings (`MADV_HUGEPAGE`) across hot compression codecs, protobuf frame encoders, and shared memory slabs to eliminate megabytes of heap garbage per call and avoid GC mark-assist latency spikes.
17. Compile Hermes projections holding >1,000 records into contiguous Arrow-style columnar tables (`hermes.ColumnarTable`; Go heap vectors, not off-heap). In-memory representation collapses from ~2,430 B/record in `sync.Map` down to 58.75 B/record (16x to 40x memory reduction). Point reads over `ColumnarRowView` drop to ~160 ns with zero allocations.
18. Do not use approximate maplets for routing tables, rate limiters, or any decision lane (coding practice 20c). Exact replacements measured as fast: route cache 19 ns, sharded rate limiter 56 ns (old limiter 859 ns), flag snapshot 13.5 ns.
