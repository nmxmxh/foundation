# Performance Practices

Status: baseline
Date: 2026-05-22
Owner: Platform Architecture

## Purpose

This document synthesizes the useful performance guidance from Go production patterns, Go networking practices, PostgreSQL tuning notes, Rust optimization notes, and the local `Specifying Systems` book context into practices that apply to Foundation projects. The TLA+ architecture details live in `foundation/docs/tla_architecture_practices.md`.

The rule is simple: specify the behavior and bounds first, measure the system, then optimize the proven bottleneck without weakening contracts, tenancy, security, or diagnostics.

Related docs:

- `foundation/docs/coding_practices.md`
- `foundation/docs/database_practices.md`
- `foundation/docs/foundation_benchmarks.md`
- `foundation/docs/game_runtime_practices.md`
- `foundation/docs/go_concurrency_bug_practices.md`
- `foundation/docs/memory_cpu_sympathy_practices.md`
- `foundation/docs/performance_lab.md`
- `foundation/docs/runtime_foundation.md`
- `foundation/docs/rust_runtime_practices.md`
- `foundation/docs/system_profiling_practices.md`
- `foundation/docs/tla_architecture_practices.md`
- `foundation/docs/websocket_scaling.md`

## Operating model

1. Define the system boundary before tuning: actor, tenant scope, visible state, hidden/internal state, state transition, payload size, concurrency bound, timeout, and failure behavior.
2. Keep invariants explicit. Performance work must not make idempotency, authorization, ordering, replay, cache coherence, epoch monotonicity, or backpressure implicit.
3. Separate safety from liveness: first define what must never happen, then define what must eventually happen under fair/healthy conditions.
4. Benchmark before and after. A change without a baseline is a hypothesis, not an optimization.
5. Optimize the cheapest correct layer first: query shape before more hardware, batching before fanout, typed frames before JSON maps, direct dispatch before RPC.
6. Treat each lower-level performance lane as a refinement of a higher-level contract. Faster implementations must preserve canonical metadata, payload semantics, terminal events, and error classes.
7. Track every adopted optimization in docs when it changes a project default, benchmark expectation, concurrency budget, invariant, or operational runbook.
8. Agent-suggested optimizations remain hypotheses until the owning lane has a
   baseline, before/after measurement, invariant mapping, and fallback path.

## Realtime and frame-budget posture

Use `game_runtime_practices.md` for interactive loops, canvas/WebGL/WebGPU,
media, maps, dashboards, native previews, and any user-visible runtime surface
where hitches matter.

1. Use frame time and deadline budgets, not average FPS or mean latency. Track
   first-use, p95, p99, and max hitch separately.
2. Treat every visible interaction as a bounded frame transaction: main thread,
   worker, GPU queue, decode, network, database, object-store, and compose work
   each need a visible budget.
3. Data reduction comes before acceleration. Cull by viewport, subscription,
   tenant, permission, time window, visibility, interest, and quality tier
   before decoding, ranking, rendering, or dispatching GPU work.
4. Complex interactive work should use a pass graph: declare pass inputs,
   outputs, resources, barriers, transient lifetimes, fallback lanes, and
   validation rules before optimizing.
5. Stable performance markers are mandatory for interactive hot paths. Marker
   names must be low-cardinality and hierarchical; entropy belongs in fields.
6. Avoid first-use hitches. Prewarm shader/pipeline state, WebGPU modules,
   WASM modules, FFI backends, prepared SQL, route handlers, and cache entries
   where the first interaction would otherwise pay the compile/load cost.
7. Use capability profiles and quality tiers. Degrade visual/detail quality,
   update cadence, resolution, sample count, and refinement frequency before
   violating tenant, auth, idempotency, or command truth.
8. Capture-backed evidence is required for serious rendering/media/GPU changes:
   include build SHA, browser/runtime, driver, device, quality profile,
   feature flags, input seed, and whether async overlap was enabled.

## TLA+ specification layer

Use `tla_architecture_practices.md` for granular modeling guidance. The short version:

1. Model important behavior as `Init`, `Next`, invariants, liveness/fairness, real-time bounds, and refinement.
2. Use lightweight specs for queues, cache coherence, runtime epochs, WebSocket lifecycle, transport fallback, DB idempotency, outbox flows, load shedding, and scheduler behavior.
3. Name hidden state: queues, caches, locks, epochs, buffers, retries, and pool counters.
4. Name visible behavior: accepted/rejected command, terminal event, emitted response, persisted record, diagnostics, and observable delivery semantics.
5. Use weak fairness for normal progress guarantees: if work remains enabled and capacity is healthy, it eventually runs or fails visibly.
6. Use real-time bounds for deadlines, TTLs, acquire timeouts, retry ceilings, ping intervals, and execution budgets.
7. Use refinement/parity tests to prove optimized lanes still implement the original command/event contract.
8. Keep worst-case behavior and statistical performance separate: hard bounds belong in architecture/spec docs; p95/p99, RPS, CPU, heap, and allocation trends belong in benchmark and telemetry docs.

### Worst-case vs statistical performance

Hard upper bounds are contract facts: deadline, queue depth, retry cap, acquire
timeout, frame size, ping interval, lease duration, and execution budget.
Statistical measurements are evidence facts: p50/p95/p99, RPS, allocs/op,
bytes/op, CPU counters, heap profiles, trace spans, and benchmark deltas. Do
not replace one with the other. A fast path that can hang violates the contract;
a bounded path that is too slow needs benchmark and telemetry evidence.

## Go service hot paths

Use these defaults for `server-kit`, app services, workers, registries, and WebSocket handlers.

### Measure before changing code

1. Use `pprof` for CPU, heap, goroutine, block, and mutex profiles on load-tested paths.
2. Use `go test -bench ... -benchmem` for micro-level decisions such as allocation shape, parser changes, frame codecs, batching helpers, and lock strategy.
3. Capture p50, p95, p99, error rate, pool acquire latency, queue depth, and rejection counts during networked tests.
4. Treat `runtime.convT2I`, `runtime.assertI2T`, high allocation counts, mutex wait, and goroutine growth as signals to inspect, not automatic refactor triggers.
5. For Go concurrency changes, capture active goroutines by component, queue depth/capacity, blocked or rejected channel sends, shutdown drain duration, work-after-cancel count, and block/mutex profile samples.
6. A passing race run or absent runtime deadlock is not enough performance evidence. Pair `go test -race` with explicit leak/blocking tests and metrics for the specific goroutine/channel/lock boundary.
7. Profile a representative active workload, not an idle process. An empty CPU
   profile is still evidence: inspect waiting, syscalls, scheduler activity,
   allocation churn, blocking, and external round trips before concluding that
   the path has no bottleneck.
8. Separate cumulative allocation from retained memory. Capture
   `alloc_space`/`alloc_objects` to find garbage and construction churn, and
   `inuse_space`/`inuse_objects` to find footprint and retention. Neither view
   substitutes for the other.
9. Inspect cumulative work as well as time per operation. Record the counters
   appropriate to the lane: candidates inspected, results produced, bytes
   copied/touched, sort comparisons, rows removed by filter, serialization
   bytes, database/network round trips, syscalls, host/device transfers, or
   queue hops.
10. State the expected complexity class for data-structure and scan changes.
    A normal live heap can hide quadratic copying or repeated linear scans;
    source-line allocation profiles and size-series benchmarks must distinguish
    `O(1)`, amortized `O(1)`, `O(log N + K)`, bounded `O(N)`, and accidental
    superlinear behavior.

### Allocation discipline

Allocation budgets and movement budgets describe different costs.
For audited movement paths, count executed payload operations and preserve the source audit with the measurement.
Use `performance_lab.md` for accounting boundaries, diagnostic builds, and regression evidence.
The Core movement gate covers selected Hermes and Go FFI operations.
Browser, game, WASM, process, and GPU lanes require their own reviewed movement evidence under RUNTIME-02.
Zero allocations can coexist with repeated copies or clearing of existing buffers.
Preserve required ownership copies and tenant-safe clearing when evaluating an optimization.

1. Preallocate slices and maps when the expected size is known.
2. Use `strings.Builder`, `bytes.Buffer`, or append-style byte builders for repeated accumulation.
3. Reuse temporary buffers with `sync.Pool` only for stateless, recreatable, high-churn objects. Always reset before reuse.

   Two rules follow from "stateless" and "always reset".

   - Detach the sink before returning the object to the pool. A writer left
     pointing at a finished request body keeps that body reachable from the pool.
     Reset to `io.Discard` on release and to the new destination on acquire.
   - Normalize a pool key once and reuse that one value for both the acquire and
     the release. A codec cannot change level after construction, so a writer
     belongs to exactly one level. Normalizing separately at the two sites is
     correct only while both normalizers happen to agree.

3a. Do not assert an allocation ceiling under `-race`. The race detector drains
    `sync.Pool` per-P caches and instruments every allocation, so a pooled object
    that costs about 1.5 KB per call in a production build measures around 210 KB
    per call under the detector. That difference is a property of the detector,
    not a regression in the pool, and a budget asserted in both modes will fail
    for the wrong reason. Gate the budget on a build-tagged constant, and keep
    the interface and correctness tests running in both modes.

1. Copy small retained subslices and fields out of large buffers or structs so long-lived records do not keep large parent allocations alive via interior pointers.
2. Keep hot communication payloads as bytes until the owning handler validates and decodes them. Avoid `map[string]any` materialization in routing, observability, and registry dispatch.
3. Treat JSON encode/decode as a compatibility boundary cost. Product hot paths should use generated protobuf, Cap'n Proto, typed structs, borrowed binary frame views, raw JSON bytes where preservation is required, or shared-memory descriptors.
4. For open extension fields, prefer Foundation's typed extension value container or protobuf `Struct/Value` at protobuf interop boundaries. Do not use `any` as a performance escape hatch; in Go it is an alias for `interface{}` and still requires dynamic dispatch and runtime type checks.
7a. Typed open values improve structural integrity and can reduce dynamic-map pressure in indexed/query/list and frame-adapter lanes, but they can regress JSON ingress when the decoder materializes an owned extension tree too early. Measure typed/binary and JSON compatibility lanes separately.
7b. JSON-to-typed adapters should use token-level decoders, generated field walkers, protobuf reflection walkers, or lazy raw payload preservation. Avoid `json.Unmarshal` into `interface{}` followed by a second typed conversion on any benchmarked ingress, event, or projection path.
7c. For event envelopes and HTTP dispatch, preserve raw payload bytes until the owner requests a typed object. Eager object construction is only acceptable when the owner immediately validates or mutates the value and the benchmark budget covers the allocation.
5. Prefer borrowed frame views for synchronous inspection; use owned decoded values only when data must outlive the input frame.
6. Use concrete types on fixed hot paths. Interfaces are fine at boundaries, but hidden boxing and dynamic dispatch must not sit inside tight loops without measurement.
7. Review struct layout when many instances are stored or scanned. Group pointer-containing fields before pointer-free scalar fields so the Go GC bitmap stops scanning early, and align field sizes to reduce padding waste.
8. Use escape analysis (`go build -gcflags="-m"`) when a hot allocation is unexpected. Avoid contorting code unless the benchmark proves the heap move matters. Note that Go marks `dst` as escaping across mutually recursive encoders (`extension.Object.MarshalJSONInto`); use `scratch.Arena` or a caller-reused buffer there instead of stack arrays.
11a. Follow the four-tier allocation ladder:
     - **Stack values and `[N]T` arrays:** Zero heap cost, zero deallocation cost, and safe for strings or pointers; limit buffer size (`<= 1 KiB`), find duplicates with `scratch.StackIndex` (136 bytes, at most `64` rows, caller-owned keys), and use a `map` above `64` rows.
     - **`scratch.Arena` and lazy `ArenaProvider`:** Use for dynamic or larger pointer-free frame memory (`CP-49`) and recursive encoders; prefer `WithLazyScratchArena` so routes that use only stack memory do not pin `64 KiB` slabs.
     - **Caller-owned `*Into` buffers:** Use `QueryAllInto` for stack-backed small result slices (even with pointers) and `ExecuteInto` for bounded FFI output.
     - **`sync.Pool`:** Reserve for heavy stateful objects (`brotli` writers, `64 KiB` arena slabs).
11b. Keep parked goroutine stacks shallow: spawn long-lived connection or subscription loops from a shallow entry function without large stack buffers, and prefer `runtime/metrics` over `runtime.ReadMemStats` in runtime probes to avoid stop-the-world pauses.
9. For bounded stream copies, use caller-owned buffers or exact-size bounded reads when the size is part of the contract. Avoid accidental scratch allocation in byte loops, and benchmark both the materialized API and any callback/borrowed-view API separately.
10. For fixed-size checksum and identifier encodings, prefer stack-backed `hex.Encode`/`hex.Decode` into fixed arrays before the final string conversion. Reserve `hex.EncodeToString`/`hex.DecodeString` for cold paths or tests where the extra allocation is irrelevant.
11. Validate offset/length arithmetic with checked addition before slicing, issuing range reads, composing manifests, or building object-store byte ranges. Integer wraparound in a hot path is both a correctness bug and a potential unbounded allocation trigger.
14a. Wake/drain loops reading a peer's pipe must read in chunks, not single bytes. ANY bytes on a signaling pipe mean "peer is alive"; per-byte reads turn one log line from the child into thousands of loop iterations and channel operations. `bufio` already amortizes the syscall — chunk the userspace side too.
12. Return borrowed readers or views for immutable in-memory payloads when the caller consumes them synchronously. Make a defensive copy only when storing caller-provided bytes, exposing mutable data, or allowing the view to outlive the owner.
15c. Pooled runtime executors should offer a caller-owned destination API when
    output size is bounded. The compatibility API may return an owned copy;
    the reuse API must reject undersized destinations and must never expose the
    pooled backing buffer after release.
15a. De-serialize protobuf event envelope metadata lazily. Store raw metadata pointers and parse the metadata map only when explicitly requested (for example, via `MaterializeMetadata()`). Perform fast-path validations directly on the protobuf structure to bypass map allocations.
15b. Convert custom structs directly to generic extension containers (like `extension.Object` maps) using reflection (`reflect.Struct` kinds) instead of performing expensive `json.Marshal`/`json.Unmarshal` round-trips in hot paths.
13. Do not infer allocation churn from RSS or live heap alone. A path may retain
    little memory while repeatedly allocating and discarding large backing
    arrays. Compare cumulative and retained profiles under the same workload.
14. Before pooling or shaving individual allocations, determine whether the
    path is CPU/GC-bound or waiting on a database, network, disk, device, or
    lock. Allocation cuts on a wait-bound path are capacity/p99 improvements
    only when GC CPU, throughput, or tail-latency evidence confirms them.
15. Review prepend, insert, concatenate, clone, grow, and exact-fit slice
    patterns for repeated whole-buffer copying. Use a deque/ring, reserved head
    room, chunked representation, builder, or ownership transfer when the
    operation otherwise becomes quadratic; preserve bounds and ownership tests.
16. An allocation budget is a contract, not a comment. Every rule above is a
    judgment call until a number is recorded and enforced, so hot paths carry a
    declared ceiling in `tooling/benchmark_baseline.psv`, gated on the merge
    path by `tooling/scripts/benchmark_ratchet_check.sh`. Ceilings only fall:
    improving a path lowers its ceiling permanently and the improvement cannot
    silently erode. Gate `allocs/op` exactly — it is an exact per-iteration
    count and a property of the code, not the machine. Gate `B/op` only with a
    bounded tolerance; it is an average that absorbs amortized capacity growth
    and was measured drifting between runs on identical hardware. Never gate
    `ns/op` in a merge check; timing belongs to the benchmark ledger under the
    variance rules in `performance_lab.md`. Benchmarks whose allocation shape
    depends on goroutine scheduling cannot be gated and must stay out of the
    baseline rather than be papered over with a wide tolerance.

### CPU microarchitecture posture

Modern cores hide some latency with pipelining, speculation, out-of-order
execution, caches, and SIMD, but Foundation hot paths still need layouts the
hardware can feed predictably.

1. Count cache lines, not just fields or bytes. Account for 64-byte cache lines on x86-64 and 128-byte cache lines on Apple Silicon and ARM64. Use `golang.org/x/sys/cpu.CacheLinePad` in Go and `#[repr(align(128))]` in Rust instead of hardcoded 64-byte arrays.
2. Prefer contiguous typed slices, byte buffers, and structure-of-arrays layouts
   for scan-heavy or vector-capable loops. Avoid pointer-heavy object graphs,
   map iteration, interface boxing, and JSON object materialization inside tight
   loops unless a profile shows the cost is irrelevant.
3. Separate fields inside hot shared structs into four cadence tiers: immutable config, read-mostly pointers, co-mutated lock state, and per-shard contended counters. Add `reflect` layout tests (`CP-38`) to prevent false sharing regressions.
4. Separate hot predictable paths from cold exceptional paths. Unpredictable
   branches, polymorphic dispatch, and repeated type switches belong outside
   per-record loops when a branch-miss profile shows pressure.
5. Treat branchless code, manual prefetch, non-temporal streaming, alignment tricks, and SIMD as measured specializations, not style defaults. Verify software prefetch with useful/late counters, issue a store fence after non-temporal writes, and avoid strided non-temporal stores that break write combining.
6. Batch sizes must fit the working set, not only network or API convenience.
   Tile loops to L1d and the per-core fair share of LLC (`LLC_size / shared_cpu_count`), and avoid power-of-two strides that trigger set-associative conflict misses (for example, 4,096-byte strides on a 32 KiB 8-way L1d).
7. More goroutines or workers do not automatically create useful memory-level
   parallelism. Past LLC capacity, parallel threads saturate memory bandwidth without increasing throughput. Size pools to measured scaling knees.
8. Native/runtime benchmark reports for CPU-bound claims should include, where
   available, counter ratios from `memory_cpu_sympathy_practices.md`: CPI, L1d/LLC miss rates, DTLB/ITLB miss rates, branch-miss rate, page faults, allocation counts, and p95/p99 latency.
9. Place the critical lookup pointer, state tag, or immutable configuration at struct offset 0 for critical-word-first cache delivery. On read-heavy bounded maps where `sync.RWMutex` reader counts bounce across cores, publish immutable snapshots via `atomic.Pointer` or `ArcSwap`.
10. Prefer native atomic arithmetic (`atomic.Int64.Add`, `fetch_add`) over CAS retry loops for counters. When a CAS loop is required, skip the store when the next value equals the current value to avoid redundant RFO transactions.
11. Preserve security boundaries during microarchitectural tuning. Keep ASLR active, ban self-modifying code, keep Tier 1 crypto constant-time against cache and SMT side channels, and retain tenant-safe buffer clearing. See [memory_cpu_sympathy_practices.md](memory_cpu_sympathy_practices.md).

### Concurrency discipline

1. Use bounded worker pools for untrusted, bursty, or externally fed work. Do not create unbounded goroutines per event, socket, row, or upload.
2. Prefer `server-kit/go/chain` for independent I/O-bound operations that need shared cancellation and per-step diagnostics.
3. Use buffered channels to absorb small bursts, not to hide unbounded backlog. Buffer size is a budget and should be observable.
4. Use `sync.WaitGroup` or `WaitGroup.Go` where available for waiting on known finite goroutine sets. Do not use sleeps as synchronization.
5. Use `sync.Once` for expensive lazy initialization that is safe to share.
6. Reduce lock scope before replacing locks. In read-heavy shared state, consider `sync.RWMutex`; for counters and flags, consider `sync/atomic`; for maps under high contention, consider sharding (for example, 128/256 independent partitions using a fast hash).
6a. **Lock-Free Reads**: Preserve the lock-free contract of existing Hermes read paths.
    Before extending snapshot publication, measure writer copies, retained memory, and reader latency under concurrent writes.
    Do not impose this design on unrelated shared state without contention evidence.
6b. **Streaming Accumulator Projections**: Use `AccumulatorStateStore` when mutation and eviction can maintain the required aggregate correctly.
    Measure update cost and recovery cost with read cost. Constant-time lookup does not imply constant-time maintenance.
6c. **Vectorized Inverted Bitmaps**: Use packed bitmaps for suitable compound predicates over stable record slots.
    Measure candidate collection and batch construction separately from resident bitmap operations.
    Compare complete request paths before publishing a speedup.
6d. **Discovery Memoization**: Follow the measured cache criteria in `database_practices.md` before adding a cache for serialized catalogs.
    Derive expiration from freshness requirements. Bound keys and bytes, and include tenant scope and invalidation behavior in tests.
7. Share immutable snapshots freely across goroutines. Mutable shared state needs explicit ownership, synchronization, or copy-on-write semantics.
8. Every goroutine spawned from a request, socket, worker job, or ingestion batch must receive cancellation through `context.Context` or an equivalent lifecycle boundary.
9. In Linux containers, prefer Go 1.25+ runtime handling of cgroup CPU limits.
   Explicit `GOMAXPROCS` settings disable automatic updates. Validate existing
   overrides before adding `automaxprocs`. See the
   [Go runtime notes](https://go.dev/doc/go1.25#runtime).
10. Prefer the primitive that matches ownership: locks for short critical sections, channels for handoff/order/ownership transfer, and atomics for narrow counters or flags.
11. Use Foundation observability concurrency signals for long-lived owners: `RecordConcurrency`, `RecordConcurrencyGauge`, and `RecordConcurrencyDuration` with low-cardinality `component`, `primitive`, `operation`, and `state` values.
12. Treat channel close, timer/ticker lifecycle, and shutdown select priority as performance concerns. Leaks and partial hangs show up as tail latency, queue lag, and failed drain behavior before they show up as obvious crashes.
13. Ready-worker selection must include observable load when multiple workers
    are eligible. Use least-in-flight or another benchmarked bounded policy with
    deterministic tie-breaking, and test that completion, timeout, removal, and
    synchronous dispatch failure all release load accounting.
14. Idle cross-process or shared-memory workers must wait on an OS-level blocking primitive (like reading a 1-byte doorbell from a pipe or a futex wait) that drops the thread to a sleep state (`S`). Do not use polling, sleep-ladders, or spin loops for idle waits, as they consume CPU cycles without doing work.

## Network and transport performance

Ovasabi uses a transport ladder. Pick the lowest layer that preserves the required process boundary.

1. Same-process hot dispatch uses direct typed calls, direct frame dispatch, worker channels, or runtime buffer dispatch. It must not use gRPC, HTTP, Redis, or JSON for convenience. This is enforced, not merely stated: `tooling/scripts/transport_ladder_check.sh` fails a registered frame handler that calls into `http`, `grpc`, `redis`, `nats`, `kafka`, or `encoding/json`. Annotate a genuine exception with `// perf:allow-transport-hop` and record the rationale.
2. Same-host trusted native compute may use `ffi`; isolated same-host compute may use `shm`; portable process boundaries may use framed `stdio`.
3. Cross-host or polyglot service boundaries use generated protobuf or `grpcsvc.Frame`; `grpcsvc.Envelope` and JSON maps are compatibility paths.
4. A typed service binding must feed both registry protobuf dispatch and frame dispatch when the service has typed contracts. Use `bootstrap.RegisterTypedHandlers` for ingress/event/lifecycle dispatch and `bootstrap.RegisterTypedFrameHandlers` for synchronous internal calls.
5. Benchmark the raw lane and the adapter lane separately. Raw frame dispatch tracks router and binary codec cost; typed frame adapter benchmarks include protobuf decode/encode plus bounded handler execution.
6. Browser runtime lanes use `sab -> wasm -> transferable -> ws -> http -> postMessage` according to availability and observed failure.
7. Long-lived sockets must enforce read limits, deadlines, ping/pong health, write queue bounds, topic authorization, auth expiry handling, and cleanup on close.
   They must also drain on shutdown, because `http.Server.Shutdown` does not close hijacked sockets. `httpserver.DrainWebSockets` sends close code 1001 at a paced rate and waits for cleanup.
8. Backpressure is part of the contract. Use queue depth limits, acquire timeouts, load shedding, circuit breakers, and graceful rejection before overload becomes memory growth.
9. Connection lifecycle observability should cover DNS, dial, TLS handshake, protocol negotiation, read/write latency, disconnect cause, and retry path for external dependencies.
10. Use buffered readers/writers for high-volume stream I/O where it reduces syscalls without delaying latency-sensitive flushes.
11. Batch small operations across network and storage boundaries when correctness allows it. Preserve per-item diagnostics inside the batch.
    Eventlog publication is the reference service-backed pattern: fetch pending
    Postgres bytea envelopes through a bounded claim lease, pipeline Redis
    Stream `XADD`, and mark published rows with one token-checked Postgres
    batch update rather than one Postgres/Redis/Postgres cycle per event.
    Multiple drainers must use the claim path, not a plain pending-row select.
12. Tune socket options only after profiling shows the need. `TCP_NODELAY`, keepalive, receive/send buffers, backlog, and reuse settings are operational choices, not defaults to cargo-cult.
13. Optimize TLS with session resumption, ALPN correctness, modern cipher defaults, and cert-chain hygiene. Do not trade away security for small handshake gains.
14. Treat DNS as a latency source. Use resolver metrics, dialer instrumentation, and explicit caching/pre-resolution only when failure modes are understood.
15. Keep native and TypeScript frame codecs in parity with Rust frame limits. Encoders must reject payloads whose declared lengths exceed the shared frame budget; decoders must validate declared field lengths against remaining bytes before slicing or creating views.
16. In TypeScript byte lanes, prefer `subarray` views for same-owner, same-lifetime reads and `slice` copies for retained chunks, worker transfer boundaries, or any path where later mutation would violate the contract.
17. Kernel accelerators follow one shape, and `server-kit/go/kernellane` is their home: a real fast path behind a build tag, a cached capability probe that tests behaviour rather than a flag, a behaviour-preserving portable fallback, and a public API that exposes no OS-specific type. A failed accelerator degrades, never errors. Current rungs: `CloneFile` (reflink, then `copy_file_range`, then userspace — reporting which lane actually ran), `CopyFile` (`copy_file_range`), `MultipathDialer`/`MultipathListenConfig` (MPTCP), and `ReusePortListenConfig` (`SO_REUSEPORT`, moving accept fan-out into the kernel). Every accelerator needs a parity test proving the fast path and the fallback produce identical results, and cross-platform claims need a probe rather than an assumption: `SO_REUSEPORT` load-balances on Linux 3.9+ but hands all connections to the most recent binder on Darwin, so distribution fairness is not portable.
    - Where apps already use the lanes: `objectstore`'s file store copies with `CopyFile`, and `hermessnapshot` clones snapshots with `CloneFile`.
    - `httpserver.Config.ReusePort` (template env `HTTP_REUSE_PORT`) binds with `ReusePortListenConfig`. A new process can then bind before the old one drains. Both processes must share a network namespace, so a plain Compose recreate still has a gap.
    - `PunchHole` and `NewReclaimer` free the consumed start of an append-only spool file without a rewrite. Use them for upload staging and ingest spools, where disk pressure is the risk.
    - `kernellane` is not a compute lane. Native compute dispatch is `runtime-sdk/go/runtimehost`.
18. Do not add an accelerator that the standard library already provides. Go's `io.Copy` already selects `sendfile` and `splice` for the file-to-socket and socket-to-socket cases; wrapping them again adds a maintenance surface and no speed. Add a rung only where the stdlib genuinely leaves the capability unreachable, as with `SO_REUSEPORT` and reflink.
19. Give each long-lived connection a measured idle-memory budget. At scale, the idle cost decides capacity, not the active cost.
    - Measure live heap plus goroutine stacks after GC, per connection, over a sample. `httpserver/ws_idle_memory_test.go` is the reference guard.
    - Do not park the net/http goroutine for the life of a hijacked socket. It holds the request, the middleware stack, and the net/http buffers.
    - Lend frame buffers from a pool for the length of one frame. Do not hold them per connection.
    - Do not use a buffered channel as a per-connection queue. It allocates every slot at creation. Use a queue that grows on demand with the same bound (`httpserver/ws_send_queue.go`).
    - Kernel memory per socket (about 3.4 KB on Linux) is outside the Go budget. Kernel bypass (AF_XDP, DPDK) is the only way to remove it. Keep that in the optional packet-ring lane (`docs/runtime_foundation.md`).

## PostgreSQL performance

The database rules in `database_practices.md` remain authoritative. The synthesized performance posture is:

1. Start with `EXPLAIN (ANALYZE, BUFFERS)` for slow or important queries.
2. Enable and use `pg_stat_statements` to find the highest total-cost queries, not just the most visible slow request.
3. Use the narrowest index that matches the actual query shape: compound, partial, expression, covering, GIN, or BRIN as appropriate.
4. Avoid `SELECT *`, runtime casts/functions on indexed columns, and large `OFFSET` pagination in runtime paths.
5. Batch writes with `COPY`, `pgx.CopyFrom`, or driver-native batch primitives instead of per-row loops.
6. Keep pgx statement caching enabled for repeated repository SQL; Foundation `PostgresDB` forces `QueryExecModeCacheStatement` and exposes cache capacity through `PoolOptions`.
7. Use materialized views, summary tables, Redis counters, or background refresh for repeated heavy joins and dashboards.
8. Tune `work_mem` locally for specific heavy sorts/joins; do not globally inflate it without concurrency math.
9. Treat autovacuum and bloat as production concerns. Track dead tuples, table/index bloat, vacuum lag, and index usage.
10. Use PgBouncer transaction pooling before allowing app replicas to create broad direct connection fanout.
11. Partition only when it matches access patterns such as time, tenant, or append-only history, and confirm pruning with `EXPLAIN`.
12. Read replicas can protect the primary from read load, but consistency expectations must be explicit in the feature contract.
13. Optimize like a query engine: push projections, predicates, limits, and
    partition keys as close to the scan as possible; then materialize wide rows
    only after scope, filter, and order have reduced the candidate set.
14. Read important plans as physical execution, not just SQL text. Identify
    scan type, join algorithm, sort/materialization nodes, rows removed by
    filter, heap fetches, temp files, WAL records, and buffer read/write/hit
    counts before changing indexes or code.
15. Treat SSD write amplification as a cross-layer metric. Minimize needless
    heap rewrites, index maintenance, WAL full-page images, checkpoint bursts,
    vacuum churn, row-by-row deletes, and wide JSONB updates before tuning the
    storage device.
16. HOT-update eligibility, table `fillfactor`, TOAST behavior, WAL compression,
    checkpoint sizing, and insert-triggered autovacuum are performance tools,
    but each changes a different bottleneck and must be validated with
    service-backed measurements.
17. Backpressure is a performance feature. Track acquire timeouts, lock
    timeouts, statement timeouts, idle transaction kills, worker queue depth,
    WAL growth, and replica replay lag together during load tests.
18. Separate storage-engine lessons by lane: Postgres owns durable row truth;
    append partitions, read models, materialized views, and columnar exports
    are where immutable-file and compaction ideas become Foundation practice.
19. Search performance is a Postgres read-model problem by default. Use
    weighted `tsvector`, `pg_trgm`, JSONB/expression indexes, tenant predicates,
    deterministic cursors, and `EXPLAIN` evidence before considering an external
    search projection.

## Columnar analytics performance

Columnar storage and column-shaped runtime buffers are optimization lanes for
wide scans, analytical grouping, reports, telemetry, and batch compute. They are
not replacements for Postgres transactional truth.

1. Start from query shape: columnar wins when the workload reads a few columns
   across many rows, filters whole chunks/partitions, or runs vectorized math.
2. Keep mutations and uniqueness in the row store. Project append-only facts
   into columnar/read-model lanes through bounded workers with replayable
   fingerprints.
3. Prefer compact read models or materialized views for hot dashboards before
   introducing a separate OLAP engine.
4. Use Parquet/Arrow/object-storage exports, DuckDB, ClickHouse, or warehouse
   jobs for report/export workloads that would otherwise scan transactional
   tables under product traffic.
5. Runtime columnar batches should use structure-of-arrays layouts: contiguous
   typed value buffers, optional validity bitmaps, offsets for variable-width
   data, and small metadata descriptors.
6. Benchmark row-oriented, materialized-view, and columnar/export paths against
   the same semantic result. Include bytes read, allocations, page-cache state,
   p95/p99, and projection lag.
7. Late materialization is a review principle: filter/prune on compact columns
   before constructing wide row objects, JSON maps, React state, or response
   DTOs.
8. Report `candidates_inspected`, `rows_selected`, and their ratio for filtered
   scans. Predicate pushdown that avoids materialization but still examines an
   entire large scope is an intermediate improvement, not an indexed query.
9. The planner should begin with the most selective eligible equality, ordered,
   range, bitmap, or composite index, then evaluate residual predicates over
   the reduced candidate set. Index memory, mutation cost, and tenant/scope
   bounds are part of the decision.
10. Benchmark scale series, not one cardinality, for candidate collection and
    data-structure changes. Include enough sizes to expose linear, logarithmic,
    and superlinear growth and report work per returned row.

## GPU and WebGPU performance

The detailed rules in `gpu_practices.md` are authoritative. The synthesized
performance posture is:

1. GPU lanes are batch lanes. Use them for wide homogeneous numeric, vector,
   media, signal, model, simulation, or columnar workloads that amortize
   transfer, dispatch, and readback.
2. Start from a bottleneck label: memory bandwidth, memory latency,
   uncoalesced access, branch divergence, load imbalance, synchronization,
   atomics, host-device transfer, kernel launch throughput, or CPU hot loop.
3. Prefer structure-of-arrays, typed columnar buffers, contiguous arena
   descriptors, and storage-buffer-friendly packing before changing algorithms.
4. Include host-device transfer bytes, queue submit, dispatch count, pipeline
   creation, readback, and fallback cost in benchmarks. Kernel-only timings are
   not enough for a Foundation lane decision.
5. Treat workgroup size, work per invocation, fusion/fission, shared memory,
   register pressure, and auto-tuning parameters as measured choices, not
   defaults.
6. Occupancy is a diagnostic, not the goal. Throughput, p95/p99, memory
   throughput, transfer cost, and parity against the fallback lane decide
   whether GPU promotion stays.
7. Browser WebGPU remains optional and worker-owned. React render paths receive
   state and results; they do not create devices, compile pipelines, dispatch
   workgroups, or map readback buffers. For offscreen canvas raster passes,
   see `render_surface_lane.md`.
8. GPU optimization must preserve Foundation invariants: metadata, tenant
   scope, result semantics, bounded work, fallback refinement, and controlled
   error classes.
9. Native GPU performance reviews must separate cold compile/JIT, first launch,
   warmed cache, steady-state dispatch, and lazy-loading behavior. Benchmark
   notes should include driver/runtime versions and relevant environment flags.
10. Streams, events, async copies, CUDA Graphs or command graphs, and memory
    pools are launch/transfer optimizations. Use them when they reduce measured
    queue, copy, allocation, or launch overhead, and document capture
    invalidation, prohibited operations, reuse rules, and fallback lanes.
11. Unified/managed memory needs page-migration evidence. Prefetch, usage
    hints, direct host access, CPU writes to GPU-resident memory, and
    oversubscription can dominate kernel time and must be measured as part of
    the lane.
12. Launch bounds, max-register controls, `__restrict__`, inline decisions,
    LTO, cooperative groups, warp shuffle/reduce primitives, and async barriers
    require before/after benchmarks plus parity tests. They are not cleanup.
13. Default-stream or implicit-queue serialization is a performance smell.
    Foundation adapters should use explicit streams/queues/events and expose
    ordering edges in diagnostics.

## Shared-memory slot protocols: the baseline-arming contract

Four-slot exchange protocols (input-written / output-written / consumed / ready) lose wakeups in exactly one way: a participant snapshots the epoch it waits on AFTER performing the action that makes its counterpart publish. The counterpart's store then lands inside the already-armed baseline and is never observed — both sides park healthy on different slots until their timeouts fire (production shape: paired 10s timeouts, restart storms, unexplained CPU creep).

Per-exchange ordering contract:

1. Snapshot waited-slot baselines (consumed, input) BEFORE any write that triggers the counterpart.
2. Write payload, publish your own slot.
3. Re-snapshot the input baseline immediately after publishing — the counterpart may consume and publish its next input before you loop.
4. Wait on armed baselines only.

Payload reads paired with a publishing epoch use a seqlock pattern: sample epoch, copy, re-sample epoch; retry while unequal. Never sleep inside the retry — a writer outrunning a sleeping reader livelocks the stabilization loop indefinitely (measured under benchmark-rate publication). Reference implementation: `runtime-sdk/go/runtimehost/process_pool_doorbell_test.go`; wait-loop slope guard: `epoch_wait_test.go`.

## Virtual-memory-aware profiling

For native runtime, shared-memory, ingest, and analytical paths, process memory
behavior is part of the performance contract.

1. Measure cold-cache and warm-cache runs separately when page cache materially
   changes latency.
2. Track minor and major page faults for native/shared-memory benchmarks where
   available.
3. Inspect RSS/PSS and mmap regions for long-running processes that reuse
   arenas, shared segments, memory-mapped files, or large object buffers.
4. Watch TLB/cache behavior with platform tools when a supposedly contiguous
   loop underperforms despite low allocation counts.
5. On multi-socket Linux hosts, treat NUMA placement as evidence for large
   native/columnar workloads. Thread and memory locality can dominate the
   algorithmic improvement.
6. Prefer page-aligned slabs and descriptor reuse for hot arenas. Repeatedly
   allocating and discarding large backing regions can trade heap pressure for
   page-fault pressure.
7. Trim Go byte slices inward to OS page boundaries before calling `MADV_HUGEPAGE` on Linux (`server-kit/go/scratch` `AdviseHugePage`). Advise `MADV_HUGEPAGE` on Linux `MAP_SHARED` mappings of at least 2 MiB (`runtime-sdk/rust/crates/ovrt-core/src/mapping.rs`). Cloud VMs pay nested EPT or NPT page-walk costs on TLB misses, so huge pages and pre-fault warmup deliver larger gains. See [memory_cpu_sympathy_practices.md](memory_cpu_sympathy_practices.md).

## Rust and native compute

Rust/WASM/native paths are reserved for compute locality and runtime parity, not as a blanket rewrite target.

1. Avoid unnecessary cloning; borrow with `&T`/`&str` where ownership is not needed.
2. Prefer contiguous collections such as `Vec` for iteration and cache locality.
3. Use static dispatch in hot generic paths where dynamic trait objects are measurable overhead.
4. Keep `unsafe` exception-only and documented. Techniques such as `MaybeUninit` require a clear benchmark, narrow scope, and correctness tests.
5. Use struct layout discipline for dense data and FFI contracts. Do not use packed layouts unless unaligned-access risks are handled.
6. Add `#[inline]` only for small, frequently called functions after measurement or clear compiler-boundary reasoning.
7. Preserve runtime parity across direct, `ffi`, `stdio`, `shm`, and browser/WASM lanes where the product uses those lanes.
8. Use PGO only after representative profiles exist. It is a release optimization, not a substitute for better algorithms or boundaries.
9. Validate lengths before indexing or allocating. Runtime frame readers must reject oversized declarations before allocating payload buffers.
10. Keep worker waits bounded and observable. A fast lane that can hang is not a valid refinement of the runtime contract.
11. Treat clone-to-borrow changes as first-class performance fixes: add tests for lifetime/ownership behavior and benchmarks for hot-path payloads.
12. Use explicit Cargo profile changes only with benchmark evidence. Profile
    settings are read from the workspace-root `Cargo.toml`, so app-owned Rust
    and vendored Foundation Rust need the owning workspace to record any
    `opt-level`, `lto`, `codegen-units`, `panic`, or `overflow-checks` decision.
13. Clippy's unsafe-documentation lints are part of the performance gate
    because unchecked pointer assumptions are often introduced during hot-path
    optimization. Unsafe optimization is not accepted without a local safety
    invariant and parity tests.

Use `rust_runtime_practices.md` for the detailed Rust runtime checklist and
`make check-rust` before merging Rust/WASM/native runtime changes.

### FFI ABI discipline

1. Treat FFI as a versioned protocol with a calling convention, not as ordinary
   in-process function calls.
2. Keep exported ABI surfaces C-compatible: scalar integers, lengths, raw byte
   buffers, opaque handles, and explicit error buffers.
3. Never pass language-owned strings, slices, trait objects, Go interfaces,
   Cap'n Proto builders, Arrow objects, or allocator-owned ownership across the
   raw ABI.
4. Validate pointers, lengths, UTF-8, schema versions, and writable ranges
   before use on the callee side.
5. Add conformance and parity tests for every product FFI runtime unit before
   treating the lane as production-capable.

## Go SIMD

Go 1.26's experimental `simd/archsimd` package is useful for carefully bounded
CPU kernels, but it is not a general replacement for Go orchestration or Rust
runtime lanes.

1. Build with `GOEXPERIMENT=simd` only in explicit benchmark/test jobs.
2. Keep SIMD code behind internal packages, build tags, and scalar fallbacks.
3. Benchmark before and after with realistic payload sizes; SIMD startup,
   alignment, masking, and tail-handling costs can erase gains on small inputs.
4. Prefer structure-of-arrays or contiguous typed slices so the compiler and
   hardware can amortize vector loads/stores.
5. Do not use experimental SIMD for public APIs, generated contracts, tenant
   isolation, authorization, database semantics, or event lifecycle behavior.
6. Compare against existing Foundation lanes: direct scalar Go, Rust FFI,
   shared-memory Rust, WASM/SAB, and WebGPU where the workload is batch-wide.

## Documentation and tracking workflow

When a performance practice becomes a project default, update the relevant doc in the same change set.

1. `foundation/docs/performance_practices.md`: cross-cutting synthesis and decision rules.
2. `foundation/docs/tla_architecture_practices.md`: state, invariants, liveness, real-time bounds, composition, and refinement mapping.
3. `foundation/docs/coding_practices.md`: enforceable code-review or CI rules.
4. `foundation/docs/database_practices.md`: schema, query, pool, migration, and operational database standards.
5. `foundation/docs/foundation_benchmarks.md`: benchmark commands, reference numbers, allocation guardrails, and interpretation.
6. `foundation/docs/runtime_foundation.md`: runtime ladder, binary transport, WASM/native, compression, and WebSocket posture.
7. `foundation/docs/optimization_points.md`: adopted optimization decisions and future targets.
8. `foundation/docs/websocket_scaling.md`: socket budgets, routing, metrics, and operational scaling notes.

Each tracked change should include:

1. The bottleneck or risk being addressed.
2. The baseline measurement or incident evidence.
3. The adopted practice.
4. The guardrail that prevents regression.
5. The doc and test/benchmark location that will stay updated.
6. The agent or reviewer evidence note when the change was AI-authored or
   AI-assisted, using `agent_operating_contract.md`.
7. The cumulative-work counters and expected complexity class when the change
   affects a loop, collection, index, codec, copy, batch, or projection scan.

## Benchmark validity

Rules extracted from the 2026-08-13 runtime transport work, where each of these
produced a number that was true and wrong. Full narrative in
`runtime_transport_optimization.md`.

**Never benchmark immediately after a build.** A freshly built binary has none
of its executable pages resident and a fresh mapping faults on first touch.
Measured on the runtime transport: 373,888 ns/op on the first run after a
rebuild, 22,118 ns/op on the next. A 17x penalty, reproducible, and it was
reported internally as a 4.7x regression before anyone noticed. Warm the path,
then measure. If a production pool cannot tolerate the cold first call, warm it
at startup rather than letting the first caller pay.

**Never benchmark a mechanism against a trivial workload.** A workload with no
compute measures the mechanism's best case and can hide a crossover completely.
The epoch doorbell measured 3x faster than a pipe against an echo unit and 32%
*slower* against a kernel taking 500us per call, because it wins by spinning and
zero compute always lands inside the spin. A benchmark harness for a mechanism
must include a workload with tunable, realistic service time — see
`runtime.busy` in `reference_kernel.rs`. The echo case is still worth keeping;
it is just not the answer on its own.

**Sweep the parameter before concluding a knob does not help.** "Tuning did not
recover it" and "that was the wrong value" are indistinguishable from one
sample. Sweeping the sleep cap at 500us of service time gave 607us / 530us /
526us at caps of 125us / 25us / 5us — the first value alone would have
justified abandoning the transport.

**Keep the evidence where the thing lives.** Foundation had no runnable kernel,
so every transport number it had came from an application repo, measured against
that application's kernels. That is the wrong place for evidence about
foundation's own transport, and it is why a bad default survived: nothing in
foundation could have caught it.

**A cost nobody measured becomes a design constraint nobody chose.** The 4 KiB
control buffer's latency was never in scope when the arena was designed, so a
~38us crossing became the reason a compute lane degraded into a cross-check —
which then read, from the inside, as a deliberate architectural decision. When a
boundary is introduced, cost it in the same change.

## Review checklist

- [ ] Is the behavior specified with bounds, timeouts, payload limits, and failure semantics?
- [ ] Are visible state, hidden state, invariants, liveness/fairness, and refinement/parity expectations named for high-risk concurrent paths?
- [ ] Is there a baseline benchmark, profile, query plan, or load-test result?
- [ ] Was it measured warm, and against a workload with realistic service time rather than a trivial one?
- [ ] Does the optimization preserve tenant scope, idempotency, authorization, replay safety, and diagnostics?
- [ ] Does it use the correct Ovasabi performance lane for the process/network boundary?
- [ ] Are allocation, copying, locking, and goroutine growth visible in tests or telemetry?
- [ ] Are cumulative allocation and retained memory distinguished where memory behavior is part of the claim?
- [ ] Are algorithmic work, scale behavior, and work-per-result visible for scans and collection operations?
- [ ] Are database indexes and query predicates aligned?
- [ ] Is the documentation updated in the same change set?
