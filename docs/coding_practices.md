# Ovasabi Coding Practices (Pragmatic Strict-Core)

Status: v2.6
Date: 2026-05-22
Owner: Platform Architecture

## Purpose and scope

This document defines enforceable coding practices for Ovasabi services and clients built with Go, TypeScript, PostgreSQL, Redis, WebSocket event contracts, and River workers.

It is intentionally strict on reliability-critical behavior and practical on delivery speed. Rules are designed to be checkable by tooling or code review.

Primary references used for synthesis:

- `/Users/okhai/Desktop/OVASABI STUDIOS/blueprint/JSF-AV-rules.pdf`
- `/Users/okhai/Desktop/OVASABI STUDIOS/blueprint/P10.pdf`
- `/Users/okhai/Desktop/go-study.pdf` (Go concurrency bug taxonomy and mitigation synthesis)
- `/Users/okhai/Desktop/Real-World Bug Hunting - A Field Guide to Web Hacking by Peter Yaworski.pdf` (defensive vulnerability taxonomy synthesis; no exploit payloads embedded)

Related architecture blueprint:

- `/Users/okhai/Desktop/OVASABI STUDIOS/blueprint/standalone_apps_architecture_blueprint.md`
- `docs/go_concurrency_bug_practices.md`

Related frontend practice docs:

- `docs/styling_design_practices.md`
- `docs/references/README.md`

Related security practice docs:

- `docs/security_practices.md`

## Rule levels

- `Mandatory`: required for merge unless a documented exception is approved.
- `Recommended`: strong default; deviations require rationale in PR notes.
- `Contextual`: apply when the condition is present (for example, hot paths, external integrations, safety-sensitive flows).

## Security posture assumptions

1. Assume deployment in a hostile environment with anonymous internet users, authenticated users, tenant adversaries, third-party API consumers/webhook callers, and limited insiders.
2. Treat browser state, route params, headers, cookies, websocket payloads, uploaded files, queue payloads, object-storage callbacks, and third-party responses as untrusted until validated.
3. Protect tokens, secrets, organization-scoped records, admin capabilities, signed URLs, audit trails, and billing/publish/approval flows as sensitive assets.
4. Review new externally reachable features for entry points, trust boundaries, and plausible chained exploits, not only single-issue failures.

## Rules (`CP-*`)

### CP-01: Keep control flow simple and explicit

Level: `Mandatory`

Requirements:

1. Do not use hidden or confusing control flow patterns in production paths.
2. `goto` is disallowed except tightly scoped cleanup exits where alternatives reduce clarity.
3. Recursion is disallowed in request handlers, workers, and critical business logic unless explicitly approved.

Enforcement:

- Code review check on changed files.
- Static lint checks for prohibited constructs where tool support exists.

### CP-02: Bound loops, retries, and time-consuming operations

Level: `Mandatory`

Requirements:

1. Loops over variable-size inputs must have explicit practical bounds or timeout guards.
2. Worker retries must use explicit `max_attempts` and backoff policy.
3. All external calls must use bounded context deadlines/timeouts.
4. Runtime list and summary endpoints must keep bounded defaults. Expanded report/export reads require explicit report-scoped metadata and a finite service-side cap; sentinel values such as `-1` must not mean unbounded in dashboard, bootstrap, or generic API contexts.

Enforcement:

- Review of worker/job options and timeout configuration.
- Integration tests for retry/failure termination behavior.

### CP-03: Control function size and decision complexity

Level: `Mandatory`

Requirements:

1. Keep function size within maintainable limits (target <= 80 logical lines; hard cap <= 120 unless justified).
2. Keep cyclomatic complexity reasonable (target <= 15; hard cap <= 20 unless justified).
3. Split orchestration from transformation logic when limits are exceeded.

Enforcement:

- Complexity tools in CI where available.
- Reviewer gate on large/complex functions.

### CP-04: Check return values and propagate errors intentionally

Level: `Mandatory`

Requirements:

1. Do not ignore return values from non-void/non-nil-producing calls unless explicitly intentional.
2. If ignored intentionally, annotate rationale in code or PR.
3. Error handling must preserve operational context (correlation/user/org where relevant).
4. Runtime parsing and extraction failures must return controlled errors rather than panic.
5. Error handling in multi-stage parsers and extractors must preserve stage/context so failures can be diagnosed without blind reproduction.
6. Error handling in batch processing and multi-stage pipelines must preserve record identifiers and processing stages. Diagnostic logs must pinpoint exactly which record in a batch failed and at which stage, such as `upload`, `decode`, `validate`, or `DB insert`.

Enforcement:

- Lint/static checks for unchecked errors.
- Reviewer gate for ignored returns and wrapped error context.
- Reviewer gate on panic-prone parser paths and missing stage/context preservation.

### CP-05: Use assertions/invariants at boundaries

Level: `Recommended`

Requirements:

1. Validate preconditions/postconditions on domain boundaries.
2. Assertions must be side-effect free.
3. Assertion failures in runtime paths must fail safely and return controlled errors/events.

Enforcement:

- Unit and integration tests for boundary invariants.
- Reviewer checks for side-effect-free assertion behavior.

### CP-06: Minimize mutable shared state and scope data tightly

Level: `Mandatory`

Requirements:

1. Declare data at the smallest practical scope.
2. Avoid unencapsulated global mutable state.
3. Shared state access must be synchronized or isolated by design.
4. Goroutine closures must not accidentally share mutable loop, request, tenant, or correlation state. Pass values as parameters or copy them locally when the value is part of the concurrency contract.
5. Values passed through channels, contexts, worker args, or library objects can still point to mutable shared state. Passing a pointer through a channel is not data privatization.
6. Channel, goroutine, timer, ticker, and context ownership must be explicit in code structure: identify who sends, receives, closes, cancels, stops, and observes terminal failure.
7. **Lock-Free COW Pointer-Swap**: For high-concurrency read-heavy caching and projection stores (for example, Hermes), prefer using atomic pointer swaps (`atomic.Pointer`) of immutable configurations or state snapshots (Copy-On-Write) to eliminate read locks and spin-loops entirely, ensuring zero-blocking reads.
8. **Scope Transaction Limits**: In-memory projections and caching partitions must restrict transactional lock boundaries to a single partition scope (for example, per-tenant/per-collection); do not attempt multi-partition atomic transactions.

Enforcement:

- Reviewer gate on package-level mutable variables.
- Concurrency-focused tests where shared state exists.
- Reviewer gate on goroutine closures and channel/context handoffs that carry mutable references.

### Shell gates and managed patches (CP-38)

Anchor-grepping gate scripts fail in ways unit tests do not reach. These rules are enforced by `tooling/scripts/check_managed_patches.sh` through the `check-coding-practices` target.

1. Never put a regex escape inside a `grep -F` pattern. `-F` matches backslashes literally, so `\*` searches for a backslash before a star and the gate never fires. Drop the escape, switch to `grep -E`, or add a `grep-f-ok` waiver comment for intentional literal-backslash searches. `$'...'` segments are shell-interpreted and exempt.
2. Gate multi-edit clusters behind one precondition. Partial application of a Go-source patch leaves the project uncompilable. Verify every anchor exists before applying the first edit.
3. Order remove-before-insert when replacement text contains the search text. A global substitute would then corrupt both copies.
4. Every managed patch carries three proofs: it applies to an old seed, it is a no-op on a current seed, and each change writes one `.foundation-patches.tsv` ledger entry. Test all three against a synthetic tree built from `templates/backend`.
5. Finish file-writing patches with `gofmt -w`; field-alignment drift is otherwise shipped to projects.
6. Patch functions must be invoked exactly once each. Definition without call site is dead drift; call without definition is a runtime error mid-update.

### CP-07: Apply allocation discipline in hot paths

Level: `Contextual`

Requirements:

1. Avoid unnecessary allocations in per-event/per-message hot paths.
2. Do not introduce allocation patterns that create unpredictable latency under load.
3. Prefer deterministic resource use in workers and realtime ingress paths.
4. Reusable parsing artifacts used in hot paths must be initialized once and reused.
5. Do not compile regexes inside per-record, per-line, or per-page loops when the pattern is static.
6. Prefer `strings.Builder`, `bytes.Buffer`, or pre-sized slices for repeated text assembly in loops; avoid repeated string concatenation in accumulation paths.
7. For large structured inputs, prefer bounded preview plus streaming iteration over full in-memory materialization when the downstream contract supports streaming.
8. Precompute static lookup structures such as normalized header maps, token sets, compiled boundary patterns, and semantic lookup tables when they are reused across many records.
9. Repeated normalization/parsing logic must be centralized; when identical raw values recur at scale, bounded caches may be used to avoid repeated work.
10. Optimize proven hot paths first; precompute static work and stream variable work rather than expanding the same discipline indiscriminately across the whole codebase.
11. Do not use `map[string]any` JSON envelopes on hot communication paths. Internal lanes must prefer typed protobuf, Cap'n Proto, raw byte frames, or shared-memory descriptors. Compatibility adapters may decode dynamic JSON only at explicit ingress/egress boundaries that do not feed product hot paths.
12. Performance-sensitive gRPC calls must use generated proto messages or `grpcsvc.Frame`; `grpcsvc.Envelope` is compatibility-only and must not become the default for new service-to-service traffic.
13. Foundation defaults assume every project can become performance-demanding. New communication APIs must provide a binary/typed path first and make JSON an explicit fallback.
14. Typed registry, WebSocket, HTTP, and gRPC paths must preserve payload bytes until the owning handler validates/decodes them; avoid intermediate map materialization for observability, routing, or convenience.
14a. Open extension data must use a typed extension container, raw JSON bytes, protobuf `Struct/Value`, or a domain-specific typed record. Do not use `any` or `map[string]any` as the generic extension value for scaffolded product code; `any` is only an alias for `interface{}` and does not improve type safety or dispatch cost.
14b. JSON encode/decode is a boundary adapter, not an internal communication primitive. New scaffolded app commands, workers, realtime events, and projections must default to generated types or byte-preserving transport and may expose JSON only as an explicit compatibility edge.
14c. Typed open containers do not make a JSON path fast by themselves. A compatibility decoder that reads JSON into `interface{}`, a generic object tree, or an owned extension object before the owner needs it can be slower and larger than the former dynamic map path.
14d. JSON compatibility adapters on measured ingress, event, and projection paths must decode directly into the target typed structure with a token decoder, generated field walker, protobuf reflection walker, or raw-byte-preserving lazy payload. Do not stage through `any` or `map[string]any` just to populate the typed value later.
14e. Typed-contract refactors must benchmark every active lane separately: the
     binary/typed hot lane, HTTP JSON ingress, event JSON decode, and any
     compatibility adapter that remains shipped. An improvement in frame
     dispatch, indexed query, or typed list paths does not prove that JSON
     compatibility stayed healthy.
14f. If a typed payload change touches a public command, event, transport frame,
     scaffolded handler, or projection, the regression guard must include a
     JSON compatibility fixture or benchmark before the optimization is treated
     as complete. This exists because a 2026-06 typed payload pass improved
     typed lanes while a reviewed JSON ingress path regressed roughly 2x.
14g. Graceful event emission, registry dispatch, and extension-value hot paths
     should receive already-typed `extension.Object`, generated protobuf, raw
     bytes, or an explicit owned-object fast path. Generic `any` conversion is a
     compatibility fallback, not the preferred path for high-throughput domain
     events.
14h. Declarative route manifests must be validated before publication or doc
     generation. Unknown registry event types must leave a debug signal or
     metric so contract drift is observable instead of silently hidden.
15. Same-process hot communication must not use gRPC, HTTP, Redis, or JSON. Use direct typed calls, direct frame dispatch, worker channels, or shared-memory descriptors so the hot path can remain zero-copy or near-zero allocation.
16. Serialization boundaries should expose both owned and borrowed decode APIs where safe. Borrowed views are preferred inside synchronous hot paths; owned decoded values are required when data escapes the frame lifetime.
16a. De-serialize protobuf event envelope metadata lazily. Store raw metadata pointers and parse the metadata map only when explicitly requested (for example, via `MaterializeMetadata()`). Enable fast-path validation directly on the protobuf structure to bypass map allocations.
16b. Convert custom structs directly to generic extension containers (like `extension.Object` maps) using reflection (`reflect.Struct` kinds) instead of performing expensive `json.Marshal`/`json.Unmarshal` round-trips in hot paths.
17. Prefer Foundation database executor helpers for repository code. Use `QueryOne`, `QueryEach`, `QueryAll`, `ExecRowsAffected`, `AtomicLane`, and only then driver-native `pgx.Batch`/`CopyFrom` through the Foundation Postgres adapter for high-volume paths. `AtomicLane` closures must stay pure database work so query, lock, and idle-transaction budgets remain meaningful.
18. When populating a Hermes projection from validated materialized records, prefer `ApplyRecords` for incremental pure-upsert projector batches and `BulkLoad` for trusted snapshot replacement. Avoid constructing `Event` values unless the batch needs delete operations, per-event idempotency, source correlation, or mixed mutation semantics.
19. Fixed-size checksum, random suffix, and short redaction hash encodings in hot paths should use stack-backed `hex.Encode`/`hex.Decode` into fixed arrays before final string conversion. `hex.EncodeToString`/`hex.DecodeString` are acceptable in cold paths, tests, or one-off setup code.
20. Stream APIs with a declared size should prefer exact-size bounded reads or caller-owned copy buffers over hidden scratch allocation. When both materialized and callback/borrowed APIs exist, benchmark and document them separately.
20a. Hot paths in Go must follow this four-tier allocation order:
     1. Place small bounded temporaries (up to 1 KiB), small deduplication sets (at most 64 rows via `scratch.StackIndex`), and small pointer-carrying slices on the caller stack using fixed arrays (`var stack [N]T`) and iterative `*Into` helpers (`database.QueryAllInto`), verified by `-gcflags="-m"`.
     2. Use linear scratch arenas (`server-kit/go/scratch`, or lazy `scratch.ArenaProvider`) for dynamic or larger pointer-free frame buffers, recursive encoders, and slices that cross helper returns within a request. Profile the whole function first: deduplication was about 1% of the paths that this rule was first applied to.
     3. Use caller-owned reusable buffers (`ExecuteInto`, `MarshalJSONInto`) when the output size is bounded or the callee is recursive.
     4. Reserve `sync.Pool` for large or stateful reusable objects such as compressors and `64 KiB` arena slabs. Slices and string views from a scratch arena remain valid only until arena reset.
20b. Hermes collection queries must avoid unbounded owned slice materialization (`ListRecords`). For collections exceeding 1,000 items, enforce borrowed callbacks (`ForEachView`) or contiguous Arrow-style columnar serving (`GetColumnarTable`, `GetColumnarView`). The vectors are ordinary Go heap slices, not off-heap memory; the gain is contiguous layout and no per-record pointers. Calling `ListRecords` allocates full domain records on the heap.
20c. Approximate structures (cuckoo maplets, Bloom-style filters, fingerprint tables) must never decide authorization, rate limits, routing, deduplication, or feature-flag gates. A false positive or an alias collision in those lanes grants access, skips a limit, misroutes traffic, or drops work. Use exact maps there; at the cardinalities measured in this repository they are as fast (route cache 19 ns versus 22 ns, flag snapshot 13.5 ns). Use `metadata.LatticeMaplet`, `metadata.WideMaplet`, or `metadata.CountingMaplet` only where a wrong answer is safe, such as a cache hint or an approximate statistic.
21. Parallelize independent I/O-bound operations, such as object-storage uploads during batch ingestion, with bounded goroutines or the project chain helper. Preserve per-record diagnostics and cancellation semantics.
22. Initial dashboard and bootstrap summaries must request the smallest useful projection: explicit compact/light metadata, bounded recent items, and expensive sections disabled unless the first viewport actually renders them.
23. Frontend cache keys for summary/list hot paths must be semantic and stable. Include filters that change the response; exclude volatile metadata such as correlation IDs, timestamps, trace IDs, and retry markers.
24. Service metadata must use Foundation metadata helpers so request context, tags, categories, knowledge graph, source reference, and bounded attributes merge centrally. Tags are semantic indexes for analytics/search/security; high-cardinality actor/entity facts belong in `knowledge_graph`, `source_ref`, explicit schema columns, or `attributes`.
25. Do not log full summary/list payloads in store setters, reducers, or render-adjacent code. Hot UI paths may log compact counters/keys only behind a development guard.
26. Scan-heavy analytical flows should use compact projections, materialized views, or columnar/export lanes before scanning wide transactional tables in product traffic.
27. Runtime batches that operate over many records should prefer structure-of-arrays layouts and shared arena descriptors over arrays of row objects when benchmarks show scan/vector locality matters.
28. FFI surfaces must remain C-compatible and versioned: scalar integers, lengths, raw byte buffers, opaque handles, and explicit diagnostics only.
29. Repository SQL must be pushdown-friendly: select only needed columns, keep tenant/auth/time/state predicates inside SQL, push `LIMIT` to the database boundary, and keep partition/index columns in simple comparable forms.
30. Update-heavy tables must not index every mutable field by default. Indexes on frequently updated columns require query-plan evidence and a write-amplification review.
31. Large JSONB/text/binary payloads must not sit in the same hot mutable row when compact state updates dominate the workload. Use sidecar/detail tables or append facts when that preserves the domain contract.
32. Hot loops must account for cache-line locality. Prefer contiguous typed buffers, structure-of-arrays layouts, borrowed frame views, and fixed-width descriptors over pointer-heavy graphs, dynamic maps, or per-record object materialization.
33. Contended atomics, ring cursors, per-worker counters, and queue ownership words must be reviewed for false sharing. Padding, sharding, or ownership separation is required when benchmarks or profiles show cache-line bouncing.
34. Branchless code, manual prefetch, SIMD, and alignment-specific layouts require benchmark evidence, scalar fallbacks, and parity tests. Do not introduce them into tenant/auth/orchestration paths as speculative cleanup.
35. Batch-size changes in runtime, database, websocket, worker, or analytical paths must state the intended working-set budget: payload bytes, descriptor count, cache-line footprint, and downstream backpressure limit.
36. GPU/WebGPU kernels must state workload shape, buffer layout, transfer/readback budget, synchronization scope, capability gate, async error-drain points, numeric tolerance, fallback lane, and benchmarked tuning parameters before promotion. Keep shader/kernel code out of auth, tenant, idempotency, orchestration, and request-handler control paths.
37. Interactive rendering, media, canvas, map, visual dashboard, and native preview code must state frame budget, hitch budget, pass boundaries, resource lifetimes, culling/LOD/filter strategy, first-use warmup, quality profile, and capture evidence when it touches user-visible deadlines.
38. Hot collection operations must avoid accidental repeated whole-slice or
    whole-buffer copying. Prepend/insert/concatenate paths that grow with stored
    state require a deque/ring/chunked representation, reserved capacity, or
    other benchmark-proven amortized strategy.
39. Scan and filtered-list paths must expose or benchmark candidate work before
    materialization. At large scope, prefer selective equality/range/bitmap/
    composite indexes and report candidates inspected per returned row.
40. Memory optimization evidence must distinguish allocation churn from retained
    footprint. Use cumulative and live profile views under load; do not justify
    pooling, unsafe reuse, or complex ownership solely from RSS or a sampled
    profile percentage.
41. Separate hot shared struct fields by access cadence: immutable config, read-mostly pointers, co-mutated lock state, and contended per-shard counters. Pad across cache lines with `golang.org/x/sys/cpu.CacheLinePad` in Go or `#[repr(align(128))]` in Rust, not hardcoded 64-byte arrays. Guard critical layouts with `reflect` offset tests (`CP-38`).
42. On read-heavy bounded registries where `sync.RWMutex` reader counts bounce across cores, publish immutable snapshots through `atomic.Pointer` (Go) or `ArcSwap` (Rust) while keeping explicit cardinality bounds.
43. Prefer direct atomic arithmetic (`atomic.Add`, `fetch_add`) over CAS retry loops for counters. When a CAS loop is required, skip the CAS when the next value equals the old value to avoid unnecessary RFO traffic.
44. Place critical lookup pointers or state tags at offset 0 of hot structs. Place pointer-carrying Go fields before scalars for early GC scan termination. Avoid power-of-two strides that trigger L1d conflict misses.
45. Preserve ASLR, enforce W^X (no self-modifying code), keep Tier 1 crypto constant-time against cache and SMT side channels, and retain tenant-safe buffer clearing when tuning memory paths. See [memory_cpu_sympathy_practices.md](memory_cpu_sympathy_practices.md).

Enforcement:

- Reviewer gate on regex compilation inside hot loops, repeated parsing of identical values, and unnecessary full-buffer reads.
- Benchmark/profile or representative fixture evidence for parser, ingestion, worker, and realtime hot path changes.
- Load test regression gate for queue and WS critical paths.
- Dev-only performance guard: `foundation/tooling/scripts/performance_check.sh`.

### CP-07b: Specify hot-path behavior before optimizing

Level: `Contextual`

Requirements:

1. High-risk performance changes must identify visible state, hidden/internal state, allowed transitions, invariants, liveness/fairness expectations, and worst-case bounds before implementation.
2. Keep hard behavioral bounds separate from statistical performance targets. Deadlines, queue caps, retry limits, and acquire timeouts are architecture properties; p95/p99, RPS, CPU, heap, and allocation trends are benchmark/telemetry properties.
3. Optimized lanes must refine the original behavior. Direct dispatch, binary frames, gRPC, WebSocket, HTTP fallback, `ffi`, `shm`, `stdio`, and JSON compatibility paths must preserve canonical metadata, payload semantics, terminal events, and controlled error classes.
4. Coarsening an operation into a larger atomic step requires a commutativity check: reordering must not change visible state, authorization, idempotency, capacity, deadlines, or diagnostics.
5. No-op/stuttering behavior such as retries, duplicate suppression, cache hits, empty polls, and reconnect attempts must be explicitly safe for the visible contract.
6. Columnar projections must define replay, lag, and freshness semantics. Projection lag must not alter command acceptance, authorization, or security-critical reads.
7. Native/shared-memory performance changes must state whether cold page cache, warm page cache, page faults, mmap footprint, or NUMA placement affect the benchmark result.
8. Database performance changes must state whether the improvement comes from
   projection pushdown, predicate pushdown, limit pushdown, partition pruning,
   index-only scan, join selection, batching, WAL/checkpoint reduction, HOT
   updates, page-cache locality, lock/pool backpressure, replica-lag reduction,
   or materialized/read-model projection.
9. GPU/WebGPU performance changes must state the bottleneck class, data layout,
   workgroup/dispatch shape, transfer/readback cost, synchronization scope,
   stream/queue ordering, graph or memory-pool reuse if any, fallback lane, and
   parity tolerance. Use `docs/gpu_practices.md` as the review checklist.
10. Realtime interactive changes must state whether the improvement comes from
    culling, LOD, batching, instancing, pass-graph scheduling, shader/pipeline
    warmup, asset streaming, quality-tier reduction, or target-device profile
    selection. Use `docs/game_runtime_practices.md` as the review checklist.

Enforcement:

- Reviewer gate against `foundation/docs/tla_architecture_practices.md` for hot-path transport, runtime, worker, cache, DB, and WebSocket changes.
- Parity/refinement tests when an optimized path claims to replace or bypass an existing path.
- Benchmark/load evidence for statistical claims; integration/property-style tests for hard bounds and invariants.

### CP-08: Zero-warning mindset and static analysis in CI

Level: `Mandatory`

Requirements:

1. Compile with strict warning settings and keep warnings at zero for supported toolchains.
2. Run static analysis/lint checks in CI on every PR.
3. Treat analyzer confusion as code clarity debt; simplify code when needed.
4. Run Go modernization checks after each Go toolchain bump. `go fix -diff ./...` is a lint signal; schema-affecting suggestions such as `json:",omitzero"` require tests that lock the intended JSON shape.

Enforcement:

- CI gates for `go test`, `golangci-lint`, Rust `fmt`/`clippy`, frontend ESLint, TypeScript checks, and scaffolded `scripts/checks/*`.
- Foundation `lint` / scaffold `lint-foundation` run `go_fix_check.sh`, which fails when `go fix -diff` finds unapplied language modernizations.
- Foundation runtime, transport, server-kit, and SDK lanes use the strictest CP automation because resource leaks, compatibility envelopes, or dynamic JSON materialization become platform-wide costs.
- Project and frontend lanes inherit the same boundary checks, but React complexity and app-composition rules may start as ESLint warnings when strictness would create migration noise rather than better resource behavior.
- Managed `.foundation` projects must pass `server_kit_usage_check.sh`, which verifies that generated backend startup/server/worker paths actually bind server-kit runtime surfaces instead of merely carrying vendored packages.

### CP-09: Restrict unsafe and reflection-heavy patterns

Level: `Mandatory`

Requirements:

1. `unsafe` usage is prohibited unless absolutely required and ADR-approved.
2. Reflection-heavy logic in core domain paths requires justification and tests.
3. Dynamic behavior must not obscure call/control flow in critical logic.

Enforcement:

- Search-based CI checks for `unsafe`.
- Reviewer + ADR gate for exceptional use.

### CP-10: Keep event contracts deterministic and idempotent

Level: `Mandatory`

Requirements:

1. Mutating command flows must preserve stable request identity (`correlation_id` and idempotency keys where required).
2. Emitted events must keep envelope contract fields complete and versioned when semantics break.
3. Worker side effects must be idempotent under retries/duplicates.

Enforcement:

- Contract tests (integration/e2e).
- Schema/event validation checks in CI.

### CP-10A: One handler per event type, reconciled with the route table

Level: `Mandatory`

A project's HTTP surface is declared in two places that must agree:
`Services.AllHandlers()` (whose keys become the route table, the OpenAPI
document, and the generated frontend commands) and the `ServiceRegistry`
registration calls that install dispatch handlers. Nothing used to reconcile
them, and both directions of divergence have shipped.

Requirements:

1. An event type may be claimed once. Registration is first-claim-wins and
   returns `registry.ErrDuplicateEventType`; do not discard that error. Two
   claims mean the served handler is chosen by registration order.
2. Every advertised route must have a registered handler.
   `httpserver.Server.Run` calls `ServiceRegistry.VerifyRoutes` and refuses to
   start otherwise. Do not bypass it by serving a hand-built mux.
3. A handler with no route is allowed — worker- and bus-driven events are not
   HTTP-facing — so the reconciliation is one-directional by design.

Why this is `Mandatory` rather than advisory, from two real defects:

- A service registered a ranked read path and an unranked one under the same
  event name. The map assignment resolved it silently, the unranked handler won
  on ordering, and an entire ranking subsystem became unreachable from the client
  while every test of that subsystem still passed.
- Billing and MCP routes were published from `AllHandlers()` while no handler was
  registered for their events. The server advertised four routes at startup — in
  its own catalogue and its docs — and answered each with `handler_not_found`.

Both are invisible failures: the code compiles, the wiring looks present, and the
symptom appears only at call time, or not at all.

Enforcement:

- `registry.ErrDuplicateEventType` returned from all `Register*` methods.
- `httpserver.Server.VerifyRouteCoverage`, called by `Run`.
- Project-level test asserting `reg.VerifyRoutes(services.HTTPRoutes())`.

### CP-10B: Keep state machine transitions pure

Level: `Mandatory`

A `statemachine.Machine` declares `Initial`, `Decide`, and `Evolve`. Replay,
retries, and replicas run these functions again. Thus the same input must give
the same output on every run and on every node.

Requirements:

1. A transition must not read the clock, random sources, the environment, files,
   the database, or the network.
2. A transition must not start goroutines, use channels, or lock shared state.
3. Put time, IDs, and outside facts in the command. The `Runner` stamps event
   IDs and times after `Decide` returns.
4. Put a waiver `// cp:allow-impure-transition` on a line only with a recorded
   reason.

Enforcement:

- `tooling/scripts/statemachine_purity_check.sh` walks each `Machine` literal and
  the same-package functions that it calls.
- `tests/statemachine_purity_check_test.sh` plants each forbidden shape.
- `statemachine` DST and replay tests prove that the stored state equals a replay
  of the event stream.

NOTE: The check uses syntax only. Review owns calls into other packages, map
iteration order, and package-level variables.

### CP-11: Code for testability-first behavior

Level: `Mandatory`

Requirements:

1. New behavior must include unit tests for logic and failure paths.
2. Critical flows must include integration coverage.
3. User journey and guard behavior must be covered in e2e where applicable.
4. Performance optimizations in correctness-sensitive code must keep or add regression tests for known edge cases and large representative fixtures.
5. Centralizing parsers, adding caches, or changing fallback logic requires tests for false positives, stale reuse, and behavioral drift.
6. Treat correctness regressions from cleanup refactors as a normal risk and test for them explicitly.
7. Hot-path optimizations are not complete until both correctness and performance-sensitive regression suites pass.
8. When mocking complex interfaces such as `pgx.Batch`, use a wrapper pattern like `BatchableMock` in tests. Simulate batch results without adding `isMock` flags, type switches, or test-only branching to production code.

Enforcement:

- PR test evidence requirements.
- CI execution of required test slices by change class.

### CP-11A: Use cleanup and unlock patterns deliberately

Level: `Mandatory`

Requirements:

1. In Go, use `defer` immediately after acquiring resources that must be released on every exit path: `cancel`, `Close`, `Unlock`, `RUnlock`, `wg.Done`, `span.End`, timer/ticker stop, and temporary file cleanup.
2. In hot loops, replace repeated `defer` with explicit cleanup only when profiling or allocation/latency evidence shows the deferred calls matter. Keep the explicit cleanup mechanically simple and covered by tests.
3. Do not hold locks, DB transactions, or file descriptors across network calls, unbounded waits, or callbacks into user-controlled logic.
4. In Rust, prefer RAII guards for symmetric cleanup such as counters, locks, temporary state, and FFI handles. Avoid duplicated decrement/release branches that can drift during later edits.
5. Do not hold `Mutex`/`RWMutex` locks across blocking channel sends/receives, `WaitGroup.Wait`, `Cond.Wait`, context waits, or select cases that can block.
6. `sync.WaitGroup.Add` must happen before a goroutine can call `Done` and before another goroutine can observe `Wait`. Do not call `Wait` inside the same loop that is still launching the group unless serial execution is explicitly intended.
7. Channel close ownership must be single and visible. If multiple call paths can close a channel, guard with `sync.Once` or move close responsibility to a single owner.
8. Do not use `select { default: close(ch) }` as a close guard; it is a check-then-act race and can still double-close.
9. Avoid `time.NewTimer(0)` placeholder timers. Create timeout channels only when the timeout is enabled, and stop timers/tickers on every exit path when they own resources.
10. Avoid re-entering the same `sync.RWMutex` with `RLock` when a writer may be pending. Go's writer-preference behavior can block read re-entry.

Enforcement:

- Reviewer gate for missing `defer`/RAII cleanup after resource acquisition.
- Reviewer gate for explicit cleanup in loops without a hot-path rationale.
- Automated CP checks for known dangerous timer and channel-close guard patterns.
- `atomic_lane_purity_check.sh` (Go AST analyzer) fails the build on network/coordination calls (HTTP, gRPC, Redis, event publication) inside an `AtomicLane` transaction closure; annotate a justified exception with `// cp:allow-tx-io`.
- Broad `go_concurrency_practices_check.sh` review output for lock/channel/select/timer/close ownership risks; use `GO_CONCURRENCY_STRICT=1` during hardening passes.
- Reviewer gate on mixed lock/channel/wait code paths and `WaitGroup` Add/Wait ordering.

### CP-44: Use OS-level blocking instead of spin-sleep ladders for IPC wait loops

Level: `Mandatory`

Requirements:

1. Cross-process transport waits must not use `time.Sleep` ladders or aggressive spin loops (for example, `runtime.Gosched()` inside a `for` loop) to poll for IPC events.
2. In Rust, use `std::thread::park_timeout()` and a notification unpark mechanism instead of manual sleep ladders, ensuring the worker thread goes to OS state `S` (zero CPU) when idle.
3. In Go, wait loops for shared-memory or piped IPC must block on an OS-level primitive, such as an `io.Reader.Read()` from a pipe (a "doorbell") or a futex wait, rather than polling an atomic slot with increasing `time.Sleep` delays.
4. Transport backends that rely on shared memory (shm-epoch) must pair the atomic state change with a cheap OS-level wakeup (like writing a 1-byte frame to a pipe) to wake the blocking peer.

Enforcement:

- Reviewer gate on new IPC or worker wait loop implementations.
- Load-test and telemetry evidence for zero-CPU idle states on wait-bound loops.
- `make check-go-concurrency-practices` and architectural review of IPC handoff design.

### CP-12: Keep documentation and traceability current

Level: `Recommended`

Requirements:

1. When contracts/routes/guards change, update test traceability docs (for example e2e matrix).
2. Keep architecture and testing docs aligned with actual repo structure.
3. Capture notable rule exceptions in ADRs.

Enforcement:

- Reviewer gate for doc updates on contract-sensitive changes.
- Architecture review checklist.

### CP-13: Prefer styled-component architecture and shared UI primitives

Level: `Mandatory`

Requirements:

1. UI styling should be componentized through shared primitives, not repeated page-local inline styles.
2. Reusable component surfaces (buttons, alerts, segmented controls, modal layouts, form rows) should wrap `foundation/ui-minimal` `Minimal*` primitives from app-local `components/ui`; app-local components own brand defaults, not structural reimplementation.
3. Theme and motion tokens must be consumed via shared primitives before introducing per-page style overrides.
4. New styled-component modules should group declarations in a single object: `const Style = { Container: styled.div... }`. This is the preferred Ovasabi review format for application and feature code.
5. Do not carry forward large inline style objects from legacy components into new shared primitives or product surfaces. Inline style usage is reserved for runtime coordinates, CSS custom-property injection, or motion-library transform values that are impractical to express in styled components.
6. Separate styling, motion, and async-state concerns. Theme tokens belong in theme modules, loading boundaries belong in dedicated loader/skeleton components or route wrappers, and business components should compose them rather than owning every concern directly.
7. New animation work must follow `styling_design_practices.md` and the animation reference notes under `docs/references/`.
8. `ui-minimal` must be consumed as `@ovasabi/ui-minimal` through the local file package dependency. Do not alias raw source under `foundation/ui-minimal/ts/src`; keep `preserveSymlinks` enabled in frontend Vite, Vitest, and TypeScript config to avoid duplicate peer graphs.
9. IndexedDB persistence, metadata normalization, store reset handles, and runtime/WASM external stores should use `@ovasabi/frontend-kit` before introducing app-local infrastructure.

Enforcement:

- Reviewer gate on high-volume inline style additions.
- Frontend lint/review checklist for shared primitive reuse, grouped `Style` declarations, and loader/skeleton separation.

### CP-14: Form state should default to a single object model

Level: `Recommended`

Requirements:

1. Forms with multiple fields should use a single object state plus one named update function (for example `updateFormState`).
2. Prefer shallow spread updates for flat form models.
3. For nested form structures, use path-based update helpers to avoid repetitive state setters.
4. Keep visual busy state explicit. `isSubmitting`, keyed loading flags, and validation state should not be hidden inside unrelated field setters or derived from ad-hoc DOM inspection.

Enforcement:

- Reviewer check on new form implementations.
- Unit/UI behavior tests for form updates and validation paths.

### CP-15: Use lodash intentionally to reduce code bloat (not hide logic)

Level: `Recommended`

Requirements:

1. Use lodash helpers (`set`, `get`, `pick`, `omit`, `debounce`, `throttle`, `groupBy`, `keyBy`) when they reduce repeated boilerplate.
2. Avoid chaining patterns that make business intent unclear.
3. Keep lodash usage centralized in utilities for repeated patterns (state updates, normalization, grouping).

Enforcement:

- Reviewer check on readability and maintainability.
- Bundle-size and performance review for frontend utility additions.

### CP-16: Prefer adaptive concurrency over fixed internal request pacing

Level: `Mandatory`

Requirements:

1. Internal service dispatch must use bounded concurrency and timeout-based backpressure, not hardcoded tiny per-second caps.
2. All concurrency and queue worker limits must be environment-driven configuration.
3. Rate limiting is allowed at ingress or abuse-prone edges, with explicit `rate + period + burst`.
4. Saturation behavior must emit measurable signals (timeouts, queue depth, retries, rejects).
5. Acquire-timeout saturation must surface an explicit concurrency-limit error instead of silently collapsing into a generic deadline path.
6. Listener and dispatch loops must prefer blocking fan-in worker pools over sleep-based busy polling.
7. Every goroutine launched for request, event, worker, registry, Redis, or runtime work must have a cancellation path and a terminal observation path.
8. Channel operations in long-lived loops must handle shutdown/cancellation explicitly. If shutdown must win over ready work, structure the select loop so nondeterministic selection cannot publish or mutate after terminal cancellation.
9. Unbuffered channels and buffered channels must both be intentional. Unbuffered channels are rendezvous points; buffered channels are bounded queues and require capacity and overflow policy.

Enforcement:

- Review gate on hardcoded throttle values in runtime code.
- Benchmark/load evidence for hot path changes.
- Config and runbook updates in the same PR when limits change.
- Leak/blocking tests for long-lived goroutine owners where shutdown or backpressure behavior changes.
- Scaffolded projects inherit `check-go-concurrency-practices` so broad lifecycle risks stay visible in project lint output.

### CP-17: Frontend realtime architecture must stay contract-first and minimal

Level: `Mandatory`

Requirements:

1. Frontend route/auth behavior must preserve guest-to-user upgrade flow on the same websocket connection where applicable.
2. Shared `Minimal*` UI primitives (including header/table/calendar baselines) must be used before page-local UI reinvention.
3. Generated contracts (`proto-ts` and route metadata/docgen output) must be the source of truth for command routing and RBAC UI gating.
4. Frontend utility additions (`lodash`, motion helpers, style primitives) must reduce repeated code and include typecheck/build evidence.
5. New or refactored frontend domain types must import from `frontend/src/types/protos` when a matching protobuf exists. Hand-written files under `frontend/src/types` are limited to UI-only helper types and adapters around generated contracts.

Enforcement:

- Frontend architecture review against `/Users/okhai/Desktop/OVASABI STUDIOS/blueprint/frontend_optimization_practices.md`.
- CI typecheck/build and contract-drift checks when route/proto surfaces change.
- Reviewer gate on handwritten API contract types when `api/protos` already contains the schema.

### CP-18: Ingress Edge Security, Abuse Resistance, and Origin Controls

Level: `Mandatory`

Requirements:

1. **Rate Limiting**: All ingress API routes must use explicit rate controls (`rate + period + burst`) to prevent spam/abuse vectors and unbound hosting bill inflations. Auth, password-reset, OTP, upload, search, and webhook endpoints require tighter per-actor and per-source budgets than generic read APIs.
2. **CORS Policy**: Explicit whitelisting is required. `Access-Control-Allow-Origin: *` is disallowed for authenticated pathways, and credentialed routes must use exact origin matching rather than broad regex or suffix shortcuts.
3. **Origin Checks**: Cookie-authenticated mutation routes and websocket upgrades must validate `Origin` (and forwarded host where relevant) to reduce CSRF and cross-site socket abuse.
4. **Webhook Verification**: Incoming webhooks (for example, Stripe, Twilio) must verify signature and freshness, enforce body-size limits, dedupe provider event IDs, and hand off slow work asynchronously.
5. **Debug Surface Control**: Debug, profiling, and admin-only endpoints must be disabled or separately gated outside local development.
6. **HTTP Parameter Pollution**: Security-sensitive query/form parameters must reject duplicate keys instead of relying on parser first-value or last-value behavior. Foundation HTTP dispatch rejects duplicate GET/DELETE query parameters by default.
7. **Redirect Safety**: Redirect targets must be relative same-origin paths or exact-match allowlisted absolute hosts. Schemeless URLs, userinfo URLs, CRLF/control characters, backslashes, and suffix-style host checks are disallowed.

Enforcement:

- Gateway/Middleware configuration audit.
- Integration tests for origin rejection, abuse budgets, and webhook verification failure paths.
- PR reviewer checks on new integration handlers.

### CP-19: Frontend Token & Secret Lifecycle Safety

Level: `Mandatory`

Requirements:

1. **Frontend secrets**: Do not expose or hardcode private API keys in the frontend bundle. Use backend proxies for secure external call coordination.
2. **Token Storage**: Auth tokens must prioritize Secure, `HttpOnly`, and `SameSite` cookie delivery paths over `localStorage`/`sessionStorage`. Storage exceptions require explicit rationale because they widen XSS impact.
3. **Leak Prevention**: Never place bearer tokens, session IDs, signed URLs, password-reset tokens, invite tokens, or API secrets in query strings, analytics payloads, referer-bearing links, or client logs/crash reports.
4. **Expiry policy**: Sensitive one-time tokens (for example, password reset, invites, email verification) must use short-lived TTLs (15–60 mins), enforce single-use consumption, and be stored server-side as digests or encrypted values rather than raw bearer material where lookup by digest suffices.
5. **Rotation and Revocation**: Rotate session identifiers on login, privilege elevation, password change, and suspected compromise, and support server-side revocation/logout across devices where product risk warrants it.

Enforcement:

- Reviewer checks on cookie config, Storage usage, and client-side leak paths.
- Tests for token expiry, single-use, rotation, and revocation behavior.

### CP-20: Defence in Depth Validation, Authorization, and State Safety

Level: `Mandatory`

Requirements:

1. **Input Validation**: All untrusted input must be validated and normalized server-side with explicit allowlists for shape, length, enum values, and character class where applicable. Reject ambiguous or overlong values early.
2. **Safe Rendering**: Render untrusted content through safe templating/escaping APIs. `dangerouslySetInnerHTML` or equivalent raw HTML sinks require approved sanitization allowlists and tests.
3. **Server-side Authorization**: Sensitive routes must enforce authorization on both the action and the target object (BOLA/IDOR protection). Never trust client-supplied org, user, or resource identifiers without re-deriving scope from the authenticated principal.
4. **Mass-assignment Protection**: Mutation handlers must allowlist writable fields and reject or ignore ownership, role, billing, or system-managed attributes from clients.
5. **State-transition Safety**: High-risk transitions (payments, refunds, approvals, invitations, role changes, publish/unpublish, file promotion) must re-check current state and actor authority inside the same transaction/lock boundary to resist race conditions and double-submit paths.
6. **Interpreter and Egress Safety**: Outbound fetchers, template engines, shell/CLI calls, and dynamic interpreters must use allowlists, sandboxing, or disabled-by-default posture to prevent SSRF, command injection, template injection, and arbitrary file access.
7. **SSRF Controls**: Server-side URL fetches must require `https` by default, exact host allowlists for partner integrations, DNS/IP checks that block loopback/private/link-local/metadata networks, bounded lookup/connect/read timeouts, and redirect re-validation before each hop.
8. **Path and File Safety**: File paths derived from user input must normalize under an approved root and reject absolute paths, traversal, and control characters. Upload handlers must enforce size, extension, MIME, and magic-byte allowlists and store untrusted bytes outside executable roots.
9. **Header/Cookie Safety**: Header, cookie, filename, and redirect values derived from input must reject CRLF/control characters before they reach response writers or proxy clients.

Enforcement:

- Backend test validation for route access controls, object-level authorization, and mass-assignment rejection.
- Reviewer checks on form render boundaries, outbound call sites, path joins, and state-transition guards.
- Unit tests around `server-kit/go/security` URL, duplicate-parameter, and path-safety helpers for new exposed flows.

### CP-21: Frontend Resilience and Error Isolation

Level: `Mandatory`

Requirements:

1. Use React Error Boundaries at route, page, and feature container depths to isolate rendering failures and prevent full white-screen lockouts.
2. Always present helpful fallback views allowing the user to retry or return home.

Enforcement:

- Review gate on route/page component wrappers.

### CP-22: Operational Monitoring & Startup Safety

Level: `Recommended`

Requirements:

1. **Startup Validation**: System startup must validate all required environment variables. Fail fast (panic/exit code 1) with descriptive audit trails for missing configs.
2. **Health endpoint**: Every API service must expose a `/health` or `/status` endpoint returning system vitality for load balancers and upstream orchestrators.
3. **Structured Logging**: Use the Foundation logger facade (`server-kit/go/logger`) instead of raw package-level loggers. Production logs must be structured JSON; development logs may use compact color output. Every context-aware log should inherit correlation, request, trace, organization, actor, event, projection, and epoch fields where available.
4. Fallback selection, extraction failure, and degraded parsing paths must emit structured logs with explicit reason codes.
5. Security-significant events (for example, login-failure bursts, privilege changes, token resets, webhook signature failures, and rate-limit trips) must emit structured logs or audit records without raw secrets.

Enforcement:

- CI validation on config binding setup.
- Container/Cluster manifest verification for health check integration.
- `make check-logging-practices` blocks raw slog/zap drift in scaffolded applications and verifies Foundation logger redaction/context wiring.
- Reviewer gate on missing reason-coded logs for degraded runtime/parser paths.

### CP-23: Safe Asset Management and Storage

Level: `Mandatory`

Requirements:

1. Do not store uploaded images or assets directly on the API server local file system.
2. Use remote object-storage buckets (for example, GCS, AWS S3) that are private by default, with public access only through CDN policy or signed URLs with short TTLs and scoped permissions.
3. File uploads must enforce allowed MIME/extension combinations, size/count limits, filename randomization, content sniffing, and quarantine/scanning for high-risk types before serving or downstream processing.
4. Never trust user-supplied file names, path fragments, content types, or image metadata for storage keys, authorization, or processing decisions.

Enforcement:

- Review on file handler implementation.
- Upload tests for type, size, and path-traversal rejection.

### CP-24: Offload Slow Context Operations to Background Workers

Level: `Mandatory`

Requirements:

1. Critical request path handlers must not wait on slow external services (for example, SMTP servers, external lookups).
2. Offload slower I/O bounded side-effects to asynchronous queue workers (for example, River workers) to prevent handler thread starvation and app hangs.

Enforcement:

- Reviewer assessment of synchronous handler side-effects.

### CP-25: Frontend request replay, dedupe, and loading state must be scoped

Level: `Mandatory`

Requirements:

1. Replay/cache defaults must apply only to replay-safe read requests; auth and mutation flows require explicit opt-in if they want reuse or inflight dedupe.
2. Replay and inflight keys must include current runtime identity context (for example session/user/org) so responses never bleed across auth transitions or organization switches.
3. Concurrent UI actions must use reference-counted loading keys or equivalent scoped loading state, not a single boolean that can be cleared by the wrong request.
4. Mutation flows that intentionally coalesce in flight must declare that intent explicitly in the command helper/store surface.

Enforcement:

- Unit tests for context separation, replay safety, and mutation opt-in behavior.
- Reviewer gate on broad replay/dedupe applied to auth or mutating commands.

### CP-26: Frontend boot, runtime singleton, and stale-build recovery must be deliberate

Level: `Mandatory`

Requirements:

1. Landing/public routes must lazy-load heavy authenticated shells, runtime bridges, and dashboard-only stores unless there is a measured reason not to.
2. Asset warmup and prefetch logic must be route-family aware and must respect offline and save-data signals.
3. Runtime bootstrap state that must survive HMR, code splitting, or shell remounts must live in a stable process-level singleton (`window`, `globalThis`, or equivalent module singleton).
4. Dynamic-import and chunk-load failures must trigger a guarded stale-build recovery path (cache/service-worker refresh plus reload) instead of leaving the app stuck.

Enforcement:

- Bundle/build review for new public-route dependencies.
- Smoke or integration coverage for stale-build recovery and runtime bootstrap behavior.

### CP-27: Browser boundary, headers, and cache control must be explicit

Level: `Mandatory`

Requirements:

1. Set CSP, `frame-ancestors`, `X-Content-Type-Options: nosniff`, `Referrer-Policy`, `Permissions-Policy`, and `Strict-Transport-Security` in TLS-backed environments; any exception must be documented.
2. `SharedArrayBuffer` deployments must intentionally combine `Cross-Origin-Opener-Policy`, `Cross-Origin-Embedder-Policy`, and compatible asset policies (`CORP`/CORS) so cross-origin isolation does not silently fail or widen exposure.
3. Authenticated or sensitive responses must default to `Cache-Control: no-store` or tightly scoped private caching. Shared CDN caches must never key only on path for user/org-specific data.
4. Websocket connections must validate origin, authenticate explicitly, bind to current session context, and re-authorize privileged subscriptions/actions after connect.
5. Disable compression on responses that reflect attacker-controlled input alongside secrets or one-time tokens when compression side channels become plausible.

Enforcement:

- Deployment/security-header review.
- Integration tests for cache headers, cross-origin isolation, and websocket origin/auth behavior.

### CP-28: Dependency, third-party integration, and secret supply chain hygiene

Level: `Mandatory`

Requirements:

1. Commit lockfiles and use reproducible installs for production builds. New dependencies require review of maintenance posture, transitive risk, and install/build scripts.
2. CI must run dependency vulnerability scanning and flag critical/high findings before merge or release unless a documented exception exists.
3. Third-party integrations must use least-privilege credentials, explicit outbound timeouts, retry limits, and signature or response validation where supported.
4. Secrets must come from environment or secret managers, never source control, demo seeds, screenshots, or client bundles. Suspected leaks require rotation, not just deletion.
5. Non-local environments must disable sample credentials, debug panels, verbose stack-trace pages, and unsafe developer toggles by default.

Enforcement:

- Dependency and lockfile diff review.
- Foundation Core uses `make install-ts-deps`, `make audit-ts-deps`, and the fail-closed `.github/workflows/core-ci.yml` verification lane.
- CI vulnerability scan / secret scan gates where available.
- Config review for new external integrations.

### CP-29: Adversarial threat modeling and attack-chain review are required for exposed features

Level: `Mandatory`

Requirements:

1. New externally reachable or privilege-sensitive capabilities must document attacker profiles, entry points, trust boundaries, and sensitive assets in the PR, design note, or ADR.
2. Reviews must consider chained exploits combining lower-severity issues (for example, XSS -> token theft -> websocket reuse -> BOLA, or weak upload validation -> CDN cache poisoning -> stored execution).
3. High-risk changes must include negative tests for replay, race/double submit, privilege escalation, tenant bleed, stale cache reuse, and impossible-state transitions where applicable.
4. If context is incomplete, record the assumption and compensating control instead of assuming safety.

Enforcement:

- PR template/security checklist completion for exposed features.
- Reviewer gate on missing adversarial tests or undocumented trust-boundary changes.

### CP-30: Use coverage plus complexity to prioritize change risk

Level: `Mandatory`

Requirements:

1. Coverage alone is not enough; changed methods/functions with meaningful branching must be reviewed as hotspot candidates using complexity plus coverage together.
2. New and changed production code should target line coverage >= 95%, branch coverage >= 90%, and CRAP-style hotspot scores < 30 where the stack/tooling can calculate them.
3. Changed methods with projected hotspot scores > 30, or with high complexity and coverage below the module threshold, must gain tests or lose complexity before feature work continues unless an exception is documented.
4. Coverage collection must exclude test projects, benchmarks, migrations, generated files, and similarly non-production artifacts so hotspot signals remain useful.
5. Legacy code can phase in lower thresholds, but touching high-risk methods must improve either coverage or complexity; do not leave both risk factors untouched, and do not reduce module coverage without an approved exception.
6. CI should publish machine-readable coverage output and a human-readable hotspot summary for changed modules where the app stack supports it.

Enforcement:

- CI coverage and hotspot reports where tooling exists.
- Reviewer gate on changed hotspots above threshold without mitigation or documented exception.

### CP-31: MutationObserver is exception-only architecture

Level: `Mandatory`

Requirements:

1. Do not use `MutationObserver` as a general app-state, auth-state, routing, or data-synchronization mechanism.
2. Prefer explicit React/store/event flows first. Use `ResizeObserver` for size measurement and `IntersectionObserver` for visibility before considering `MutationObserver`.
3. `MutationObserver` is allowed only for narrow UI adapters such as third-party widgets, `contenteditable` islands, or Shadow DOM integrations where declarative APIs are insufficient.
4. Approved observers must target the smallest practical subtree, use the narrowest observe options, disconnect on cleanup, and batch expensive follow-up work with `requestAnimationFrame`, microtasks, or debounce/throttle as appropriate.
5. Observer callbacks must not trigger unbounded dispatch loops, websocket emissions, or permission/session decisions from raw DOM mutations.

Enforcement:

- ESLint restriction on direct `MutationObserver` construction with explicit local waiver requirement.
- `scripts/checks/coding_practices_check.sh` blocks direct observer construction unless waived by `// cp:allow-mutation-observer: <reason>` on the same or preceding line.
- Reviewer gate on observer scope, cleanup, and feedback-loop risk.

### CP-32: Runtime communication must use foundation transport contracts

Level: `Mandatory`

Requirements:

1. App code must dispatch browser/backend/runtime messages through `runtime-transport` or `runtime-sdk` host APIs, not ad hoc websocket globals or raw JSON bridges.
2. The 4KB runtime buffer is the control plane only. Large payloads must use transferable buffers, binary envelopes, or the optional `RuntimeSharedArena`.
3. Main-thread code must not call blocking `Atomics.wait`; workers own blocking waits and main-thread code uses `Atomics.waitAsync` or message fallback when needed.
4. `SharedArrayBuffer` execution requires COOP, COEP, and compatible CORP/CORS headers in local, preview, and production serving.
5. Compression settings must be negotiated by transport capability and must retain identity fallback.

Enforcement:

- Scaffold checks for runtime arena schema, COOP/COEP headers, Vite header config, and generated transport/package boundaries.
- CP automation blocks `Atomics.wait` unless `// cp:allow-worker-wait: <reason>` is on the same or preceding line. Use the waiver only in worker code.
- CP automation blocks oversized runtime-control-buffer changes, raw foundation source imports, raw transport globals, and foundation hot-path dynamic JSON envelopes.
- Unit tests for shared-memory fallback, large payload arena movement, and binary frame compression.

### CP-33: Post-quantum readiness must be crypto-agile and hot-path safe

Level: `Mandatory`

Requirements:

1. New cryptography decisions must document algorithm, key lifetime, migration path, and whether the data is long-lived enough to require post-quantum planning.
2. Prefer platform TLS hybrid KEM support and edge termination policy over app-level per-request post-quantum operations.
3. Use standardized post-quantum algorithms only; do not add experimental PQC packages without an ADR and benchmarks.
4. Keep post-quantum signing for release artifacts, durable records, or compliance-driven workflows unless a threat model proves request-path need.
5. Public config must not expose secrets or private key material when advertising runtime security capabilities.

Enforcement:

- Config-contract validation for `security.postQuantum`.
- Reviewer gate on new crypto code without inventory, migration, and performance notes.

### CP-34: Observability, SLOs, and fault tests are foundation requirements

Level: `Mandatory`

Requirements:

1. New externally reachable handlers and workers must record low-cardinality counters, latency histograms, and queue/depth gauges where meaningful.
2. Services with production traffic must define SLO thresholds for dispatch p99 latency, worker success rate, and event delivery lag.
3. Services with production deployments must collect DORA-ready delivery events: change lead time, deployment frequency, failed deployment recovery time, change fail rate, and deployment rework rate.
4. Production incidents, failed deployments, rollbacks, and hotfixes must have incident records that link commit SHA, CI run, deployment run, correlation IDs, and remediation follow-up.
5. New queue, Redis, database, or runtime integration paths must include at least one negative-path or chaos/fault-injection test.
6. Runtime payload movement changes must include unit tests and benchmark coverage for control, arena, and streaming lanes.
7. Profiling and operational endpoints must be disabled by default or protected by admin/operator capability in production.
8. gRPC service-to-service lanes must enforce auth metadata, message-size limits, deadline propagation, and bufconn contract tests.
9. Parallel chains must distinguish critical and non-critical failures; critical failures must cancel dependent work through context cancellation.
10. gRPC hot lanes must include allocation budget tests under the `perf` build tag when they introduce or alter serialization codecs.
11. gRPC allocation budgets are boundary budgets, not hot-path budgets. Same-process frame dispatch must have a zero-allocation or explicitly justified near-zero-allocation benchmark.
12. Frame codec changes must benchmark owned decode, append-buffer decode, borrowed view decode, generated protobuf `MarshalAppend`, and RPC boundary cost separately.
13. Go concurrency changes must include targeted evidence beyond a clean runtime deadlock detector. Partial hangs, goroutine leaks, missed cancellation, and blocked sends can occur while unrelated goroutines keep running.
14. Shared-memory concurrency changes should run `go test -race`, but a clean race run is not proof for order violations, select nondeterminism, channel close panics, or message-passing liveness bugs.
15. Long-lived goroutine owners must expose low-cardinality signals for active workers/listeners, queue depth, blocked/rejected sends, cancellation, and terminal shutdown where meaningful.

Enforcement:

- `server-kit/go/metrics`, `slo`, `chaos`, `contracttest`, and `profiling` unit coverage.
- Scaffold checks for runtime streaming/arena APIs, performance guard tooling, config-contract SLO support, secure operational endpoints, and CI delivery metrics capture.
- Race, leak, blocking, or fault-injection tests for Go concurrency primitives that own worker, runtime, Redis, WebSocket, queue, or registry lifecycles.

### CP-35: River / Background Job Reliability and Scaling

Level: `Mandatory`

Requirements:

1. **Idempotency Deduplication**: In-memory idempotency maps must use TTL-based expiry or a bounded LRU to avoid unbounded memory growth. Default success retention should be 24 hours unless otherwise specified.
2. **Retry Context and Shutdown**: Background retries and re-enqueuing must respect the parent context cancellation/shutdown signals. Do not use `context.Background()` in retry loops that fire during process draining.
3. **Backoff Jitter**: All retry backoff calculations must include ±25% jitter to prevent thundering herd effects on downstream services and databases.
4. **Metadata Sidecar Architecture**: Large binary payloads or extensive tracking metadata should be stored in a dedicated metadata sidecar table (for example, `river_job_metadata` with a `bytea` column) rather than being stuffed into River's `args` JSONB column. Use FK cascades for automatic cleanup.
5. **Postgres Pool Integration**: Metadata stores and job persistence logic must use `*pgxpool.Pool` directly for performance and connection lifecycle management, rather than generic/wrapped database interfaces that may obscure driver-specific optimizations.
6. **Idempotent Migrations**: SQL setup scripts for queue infrastructure must be idempotent. Avoid destructive `DROP TABLE` statements at the top of migrations that might fire against non-empty production environments; use `CREATE TABLE IF NOT EXISTS` and separate reset scripts.
7. **Production-Representative Benchmarks**: Performance-critical workers must include benchmarks that hit the River/Postgres path (using `testcontainers-go`) to capture serialization, indexing, and fsync costs, not just the in-memory fallback path.
8. **Publish Idempotency**: Event-publish jobs should carry an idempotency key
   derived from command metadata where available. River insert options may own
   uniqueness policy, but Foundation job args must preserve the key so callers
   can configure deduplication without re-parsing payloads.
9. **Controlled River Absence**: Server-kit helpers that wrap River must return
   a controlled error when the River client is absent. Library code must not
   panic just because a project uses in-memory or direct Redis emitters instead
   of River.
10. **State-Machine Contract**: Worker queues must document accepted visible states, hidden retry/lease state, terminal states, and liveness expectations. Every accepted job must eventually reach success, failed, cancelled, quarantined, or expired under its retry/deadline budget.
11. **Finite Model Candidate**: New queue semantics that alter leases, retries, dedupe, cancellation, or terminal-state rules should be small enough to model with two workers, queue depth two, and retry cap two, even if implemented only as table-driven tests rather than TLC.
12. **Batch Enqueueing and UniqueOpts**: Avoid bulk `client.InsertMany` when jobs carry `UniqueOpts` (`ByArgs`, `ByPeriod`, `ByKind`, etc.). Bulk CTE array unnesting in `-- name: JobInsertFastMany :many` spills to disk (`pgsql_tmp`) under memory budgets and triggers B-tree index tuple lock contention (`ShareLock` waits). Use `workerkit.Engine.EnqueueMany` / `EnqueueManyTx` or an individual `client.Insert` loop with `res != nil && res.Job != nil` checks.

Enforcement:

- Reviewer gate on worker retry logic, backoff jitter, and metadata storage patterns.
- Automated migration checks for destructive drops.
- CI benchmark evidence for hot-path workers.
- Integration tests for terminal-state reachability and idempotent retry behavior.

### CP-36: Agent-authored changes must carry evidence

Level: `Mandatory`

Requirements:

1. Non-trivial changes produced by an AI agent must answer the seven-question
   definition of done in `docs/agent_operating_contract.md`.
2. The change must identify the owning contract, affected invariant, evidence
   added, fallback path, scope boundary, regression guard, and updated doc.
3. Agents must not change platform modules, managed scaffold, generated
   contracts, benchmark guardrails, or safety checks without updating the
   owning practice document and enforcement path in the same change.
4. Tool output, generated code, retrieved documents, copied snippets, and model
   memory remain untrusted until validated by tests, static checks, benchmarks,
   or review.

Enforcement:

- `agent_contract_check.sh` verifies the scaffold keeps the agent operating
  contract and research ledger available to generated projects.
- Reviewer gate on missing definition-of-done evidence for architecture,
  security, runtime, scaffold, or performance-sensitive changes.

### CP-37: Documentation and comments follow ASD-STE100

Level: `Recommended` (Mandatory for practice docs and agent contracts)

Requirements:

1. All documentation and code comments must follow the ASD-STE100 Simplified
   Technical English standard as adapted in `docs/ste_documentation_practices.md`.
2. Procedural sentences and code comments: maximum 20 words per sentence.
3. Descriptive sentences in architecture docs: maximum 25 words per sentence.
4. Noun clusters: maximum 3 words. Expand longer clusters with prepositions.
5. No contractions (`don't` → `do not`), no phrasal verbs (`set up` →
   `configure`), no Latin abbreviations (`e.g.` → `for example`).
6. Safety alerts must use `WARNING` (data loss, security), `CAUTION` (bugs,
   performance), or `NOTE` (information only).
7. Active voice and imperative form are required for procedural steps.
8. Paragraphs must contain a maximum of 6 sentences with a topic-sentence lead.

Enforcement:

- Reviewer gate on documentation and comment changes.
- Future: lint script for word count, contraction, and Latin abbreviation scanning.

### CP-38: A safety test must be proved able to fail

Level: `Mandatory` for tests that assert memory ordering, liveness, isolation,
or any property whose violation is silent.

Requirements:

1. Before a safety test is accepted, break the property it guards and confirm
   the test goes red. Record the sabotage and its result in the test comment.
2. A test that cannot be made to fail must be rewritten, not kept as
   reassurance.
3. Prefer sabotages that are one edit and one line, so the check can be repeated
   cheaply by a later reader.

Rationale:

A memory-ordering test written against a `syscall.Mmap` region passed under
`go test -race` with the acquire load replaced by a plain dereference. Go's race
detector does not instrument mapped memory, because the runtime does not know
the region exists. The test would have sat in the suite proving nothing. Moving
it to a heap buffer made the same assertion catch the same sabotage. Two of
three safety tests in that change were worthless until this was applied.

Enforcement:

- Reviewer gate. The test comment must name the sabotage and the observed
  failure.

### CP-39: A test must model the protocol it claims to test

Level: `Mandatory`

Requirements:

1. Concurrency tests must reproduce the real flow-control discipline of the
   thing under test, including request and response pairing and backpressure.
2. If a test fails, first confirm the test models the system correctly before
   changing the system.

Rationale:

A torn-read test used a free-running writer against a strictly request-response
protocol. It failed immediately, but it was measuring overwrite rather than
visibility: no ordering could have satisfied it. The defect was in the test.

Enforcement:

- Reviewer gate on concurrency and protocol tests.

### CP-40: Do not let a comment claim behaviour the code does not have

Level: `Mandatory`

Requirements:

1. A comment that describes configurability, a bound, or a guarantee must have a
   test that pins it.
2. When a field or option is documented as tunable, a caller must be able to
   reach it, and a test must assert the value arrives.

Rationale:

A wait policy documented as "tunable per pool because call rates differ by
orders of magnitude" had one constructor and no option reaching it. The comment
described an intention. The values it fixed were later found to make the
transport slower than the one it replaced for a whole class of workload, and no
caller could correct it.

Enforcement:

- Reviewer gate. `TestEpochWaitTuningReachesTheExchange` is the worked example.

### CP-41: A silent fallback is worse than a loud failure

Level: `Mandatory`

Requirements:

1. When a payload, route, or identifier exceeds a fixed limit, fail with an
   error that names the limit and the offending size.
2. Do not truncate a routing key, an identifier, or a record stream to fit.
3. A degraded path must be observable. If a fast lane falls back, the fallback
   must be counted and surfaced.

Rationale:

Exceeding the 1 KiB control payload was not an error. Callers had a fallback for
every kernel, so the native lane silently ceased to exist while continuing to be
scheduled. Separately, a truncated route resolves to a different unit or to
none, and a truncated record stream decodes as a valid shorter one — both
surface as quietly missing data instead of a failure.

Enforcement:

- Reviewer gate on boundary code and any fixed-width region.

### CP-42: `forbid(unsafe_code)` is a placement decision, not a prohibition

Level: `Recommended`

Requirements:

1. When a crate that forbids unsafe code needs a primitive that requires it,
   place the primitive in a crate that permits unsafe and expose a safe API.
2. Do not reshape a design around the constraint before checking whether the
   primitive can be relocated.
3. Every unsafe block carries a `SAFETY:` comment naming the invariant the
   caller guarantees.

Rationale:

A whole transport was built around positional file I/O because the Rust kernel
crate forbids unsafe and therefore could not call `mmap`. The answer was about
twelve lines of `mmap` in the crate that already permits unsafe. The constraint
was real; the conclusion drawn from it was not.

Enforcement:

- Reviewer gate. `clippy::undocumented_unsafe_blocks` and
  `clippy::missing_safety_doc` are already denied in `check-rust.sh`.

### CP-43: Production paths must not call test-only helpers

Level: `Mandatory`

Requirements:

1. Helpers named or scoped for tests must be `#[cfg(test)]`, `_test.go`, or
   otherwise unreachable from production builds.
2. A production call to a `*_for_test` helper is a defect regardless of whether
   the behaviour is correct.

Rationale:

The shared-memory serve loop called `read_frame_for_test` and
`write_frame_for_test`. The behaviour was correct. The naming was the tell that
the loop had never been treated as a hot path, and it was a hot path in
production. Gating those helpers behind `#[cfg(test)]` makes the compiler
enforce this.

Enforcement:

- Compiler, once the helpers are correctly gated. Reviewer gate otherwise.

### CP-45: An outbound URL guard must cover every hop, not only the first

Level: `Mandatory`

Requirements:

1. A caller that applies an outbound URL policy must re-apply it to each redirect
   hop. Use `http.Client.CheckRedirect`. Validating only the first hop is a defect.
2. When a caller supplies its own `CheckRedirect`, keep it. Do not replace a policy
   you cannot inspect.
3. A response body limit must return a typed error when the body is longer than the
   limit. A silently truncated body is a defect, because a short read is
   indistinguishable from a malformed payload to the caller.
4. The address guard blocks CGNAT, benchmarking, documentation, and reserved
   ranges in addition to loopback, private, and link-local ranges. A cloud or
   cluster egress range is usually CGNAT.

Rationale:

The `httpx` connector validated the first hop and then left `CheckRedirect` unset,
so the standard client followed up to ten redirects unguarded. A public target
could answer 302 to a metadata address and the guard never ran again. The same
driver read at most `max_body_bytes` and returned the short read as a success, so
an oversized JSON document surfaced to the caller as a parse error rather than as a
bounded-response failure. Separately, the address guard relied only on `net.IP`
predicates, which do not classify CGNAT as private, so a CGNAT egress address
passed validation.

Verification stops forgery; a re-check on every hop stops a validated host from
routing somewhere unvalidated.

Enforcement:

- Unit tests for the redirect guard, the oversized-body error, and the blocked
  ranges. Reviewer gate.

### CP-46: A hot path must state its allocation budget and keep its interfaces

Level: `Mandatory`

Requirements:

1. A `ResponseWriter` wrapper must implement `http.Flusher`, `http.Hijacker`,
   `io.ReaderFrom`, and `Unwrap`. A wrapper that drops them silently converts a
   streamed response into a buffered one.
2. A wrapper that buffers must stop buffering when the handler flushes. The
   buffered prefix is already on the wire, so compressing it afterwards would
   emit a second body.
3. A codec or compressor on the request path must be pooled and `Reset`. Building
   one per request is a defect even when the state is small.
4. A byte limit must return an error when the input is longer. A truncated result
   reported as success is a defect.
5. A buffer whose final length is already known must be sized from it. A read of a
   known length must not start at 512 bytes and grow by doubling.
6. An outbound client must set a transport with an explicit
   `MaxIdleConnsPerHost`. A nil `Transport` falls back to a pool of two.
7. A `ReadTimeout` on `http.Server` must be zero when large bodies are served.
   It covers the whole body read, not one read.
8. Every new request-path package carries an allocation ceiling test.
9. Hot parsing loops and columnar scans must operate with zero heap allocations (`AllocsPerRun == 0`). Prefer stack scanners (`parseEncodingScores`), Arrow buffer slice views (`BytesSlice`), linear scratch arenas (`scratch.Arena`), Bounds Check Elimination (BCE) hoisting, and 64-bit SWAR/SIMD delimiter kernels over dynamic maps or per-element `string` materialization.
10. Align mappings of 2 MiB or larger inward to OS page boundaries before calling `MADV_HUGEPAGE` on Linux (`scratch.AdviseHugePage`, `ovrt_core::SharedMapping`). Alignment prevents `EINVAL` and reduces TLB misses.
11. Use fixed circular rings instead of reslicing and appending (`s = s[1:]`) in bounded telemetry paths. Sort latency copies with `slices.Sort`, and key bounded counter maps by composite structs instead of string concatenation.

Rationale:

The compression middleware wrapped the response writer without `Flush`, so
`http.Server` never flushed a streamed body. Measured time to first byte was the
full producer duration: 701 ms against 1 ms for the same handler unwrapped, with
no error and no log. The same middleware allocated a brotli writer per request,
costing 1.1 MB for a 1 KB response. The connector drivers left `Transport` nil
and inherited a two-connection idle pool, so probe traffic re-dialled constantly.
`ReadTimeout` of 15 s severed any upload slower than that, while the transfer
lane exists to carry large bodies.

Each of these was invisible because the affected packages carried no benchmark
and no allocation assertion.

Enforcement:

- Interface assertions and an allocation ceiling test per request-path package.
- A time-to-first-byte test for the streaming path.
- Reviewer gate.

### CP-47: A test file names the source file it exercises

Level: `Mandatory`

Requirements:

1. A test file for `foo.go` is named `foo_test.go`. One source, one test file.
2. A test file name never carries a numeric suffix. `_2` marks a second file
   created for a reason the name does not state.
3. A file may deviate only when it is a benchmark, carries a build constraint,
   or is listed in `tooling/test_naming_baseline.tsv`.
4. Remove a baseline entry in the same change that moves the file.
5. A consolidation must not change the set of tests. Record the package in
   `check-test-preservation`, which compares test names against `HEAD`.

Rationale:

The `compress` package accumulated `pool_test.go`, `pool_coverage_test.go`, and
`pool_coverage2_test.go`. Three files, two of them numbered, none naming the
source they exercised, all testing `compress.go`. Nothing failed; the cost was
that a reader could not tell which file owned a behaviour.

A large test file is not the problem this rule addresses. Fragmentation is. The
same consolidation moved roughly 40 test functions into `compress_test.go`,
`middleware_test.go`, and `streaming_writer_test.go` and deleted four files.

Consolidation also found a defect that the fragments had hidden: `put` created a
pool whose constructor could not build a writer, and the first creator won, so
one test poisoned a compression level for the whole binary. No filename rule
catches that. The broken layout is what let it survive.

Two files could not be merged and are baselined with the reason. An ACI test in
`metadata` must stay an external test package, because `contracttest` imports
`events`, which imports `metadata`, so an internal test importing it is an
import cycle. The generated-proto test has no legal paired name, because
`test.pb.go` would require `test.pb_test.go`, which Go will not compile.

Enforcement:

- `tooling/scripts/test_naming_check.cjs`, wired into the lint sweep as
  `check-test-naming`.
- `tooling/scripts/test_preservation_check.py`, wired as
  `check-test-preservation`, which fails the build if a consolidation dropped a
  test. The placement batch lost three tests to a badly formed `mv` before the
  check existed; the same surgery now fails loudly instead.

### CP-48: Timestamp Wire Serialization and Numeric Epoch Comparison

Level: `Mandatory`

Requirements:

1. All wire payloads (RPC responses, JSON bodies, Hermes projections, WebSocket events) must format timestamps as RFC3339 UTC strings (`time.RFC3339Nano`).
2. Never cast PostgreSQL temporal columns to text in SQL queries (`created_at::text` is prohibited). PostgreSQL `TIMESTAMPTZ::text` returns space-delimited text, which causes lexicographical sorting traps.
3. Frontend clients must never compare raw timestamp strings with `localeCompare`, `<`, or `>`. Always parse timestamps to numeric epoch milliseconds using `@ovasabi/frontend-kit` (`compareTimestamps`).
4. Chronological comparisons must resolve ties deterministically using record identifiers and support sub-millisecond precision. Missing or pending timestamps must sort to the end of chronological feeds by default.

Enforcement:

- `tooling/scripts/database_practices_check.sh` fails when Go SQL sources cast temporal columns to `::text`.
- `tooling/scripts/coding_practices_check.sh` fails when frontend code invokes `localeCompare` on timestamp properties.
- `@ovasabi/frontend-kit` unit tests verify space versus ISO sorting, sub-millisecond precision, and tie-breaking.

### CP-49: Scratch arena memory holds no Go pointers and does not outlive its scope

Level: `Mandatory`

Requirements:

1. Allocate only pointer-free types in a `scratch.Arena` (numbers, booleans, and arrays or structs of them). Never place a string, slice, map, pointer, interface, channel, or function in arena memory.
2. A value that refers to arena bytes (`AllocString`, an allocator-backed envelope id, an arena-backed `QueryAllArena` result) is valid only until the arena is reset. Copy it before you store it, queue it, log it asynchronously, or use it as a map or dedup key.
3. Work that outlives the request uses `scratch.Detach(ctx)`, which drops the arena together with cancellation.
4. Approximate structures never decide authorization, rate limits, routing, deduplication, or flag gates (see 20c).

Rationale:

The arena buffer is a `[]byte`, so the GC does not scan it. JWT claims and
`GlobalContext` were stored there, and the heap strings they pointed to could be
freed while a request still used them. Claim strings also aliased the pooled
arena, so a held `*Claims` changed when the next request reused the buffer.
Both were on the default authenticated request path.

Enforcement:

- `scratch.AllocSlice` and `scratch.Alloc` return `ErrPointerType` for any type that holds a Go pointer (runtime check, cached per type).
- `tooling/scripts/coding_practices_check.sh` fails on typed arena allocations of an obviously pointer-carrying type (`*T`, `[]T`, `map`, `string`, `any`, `interface`, `chan`, `func`, `error`). `tests/coding_practices_check_test.sh` plants a violation to prove the gate fires.
- `TestValidateTokenWithArena_ClaimsOwnHeapMemory` poisons and reuses the arena, forces a GC, and checks that held claims stay intact.

## Enforcement matrix

| Rule ID | Primary enforcement | Automation | Merge gate |
| --- | --- | --- | --- |
| `CP-01` | Review + lint | Partial | Yes |
| `CP-02` | Review + integration tests | Partial | Yes |
| `CP-03` | Complexity tools + review | Partial | Yes |
| `CP-04` | Lint/static checks | Strong | Yes |
| `CP-05` | Unit/integration tests | Partial | No (unless safety-critical path) |
| `CP-06` | Review + concurrency tests | Partial | Yes |
| `CP-07` | Bench/load checks | Contextual | Contextual |
| `CP-08` | CI static/lint/compile/go-fix checks | Strong | Yes |
| `CP-09` | Search + ADR + review | Partial | Yes |
| `CP-10` | Contract/integration/e2e tests | Strong | Yes |
| `CP-10B` | Transition purity AST check + replay and DST tests | Strong | Yes |
| `CP-11` | CI tests + review evidence | Strong | Yes |
| `CP-12` | Review checklist | Partial | No |
| `CP-13` | Frontend review + component reuse check | Partial | Yes |
| `CP-14` | Review + UI tests | Partial | No |
| `CP-15` | Review + bundle/perf checks | Partial | No |
| `CP-16` | Review + benchmark/load evidence | Partial | Yes |
| `CP-17` | Frontend architecture + contract drift review | Partial | Yes |
| `CP-18` | Gateway/Middleware review | Partial | Yes |
| `CP-19` | Review + Static analysis | Partial | Yes |
| `CP-20` | Backend Auth Tests + Review | Partial | Yes |
| `CP-21` | Review checklist | Partial | Yes |
| `CP-22` | CI validation + container tests | Partial | No |
| `CP-23` | Review on handlers | Partial | Yes |
| `CP-24` | Review of handlers | Partial | Yes |
| `CP-25` | Unit tests + review | Strong | Yes |
| `CP-26` | Bundle review + smoke tests | Partial | Yes |
| `CP-27` | Security-header/deploy review + integration tests | Partial | Yes |
| `CP-28` | Dependency/config review + CI scans | Partial | Yes |
| `CP-29` | PR security checklist + adversarial tests | Partial | Yes |
| `CP-30` | CI coverage/hotspot reports + review | Partial | Yes |
| `CP-31` | ESLint restriction + architecture review | Partial | Yes |
| `CP-32` | Scaffold checks + runtime tests | Partial | Yes |
| `CP-33` | Config validation + crypto review | Partial | Yes |
| `CP-34` | Metrics/SLO/chaos/runtime benchmark tests | Partial | Yes |
| `CP-35` | Review + automated migration check | Partial | Yes |
| `CP-36` | Agent contract check + review evidence | Partial | Yes |
| `CP-37` | Review gate on doc and comment changes | Contextual | Contextual |
| `CP-38` | Sabotage check + review | No | Yes (safety tests) |
| `CP-39` | Review + concurrency tests | No | Yes |
| `CP-40` | Review + wiring test | Partial | Yes |
| `CP-41` | Review + boundary tests | Partial | Yes |
| `CP-42` | Clippy unsafe-doc lints + review | Strong | Yes |
| `CP-43` | Compiler (cfg-gated helpers) + review | Strong | Yes |
| `CP-45` | Unit tests (redirect guard, bounded body, blocked ranges) + review | Partial | Yes |
| `CP-46` | Allocation and interface tests + benchmark | Partial | Yes |
| `CP-47` | `test_naming_check.cjs` + `test_preservation_check.py` | Strong | Yes |
| `CP-48` | `database_practices_check.sh` + `coding_practices_check.sh` | Strong | Yes |
| `CP-49` | `scratch.ErrPointerType` runtime check + `coding_practices_check.sh` + review | Strong | Yes |

## Exception process and ADR linkage

Exceptions are allowed only when both reliability and delivery impact are evaluated.

Required process:

1. Record exception intent in PR using the relevant `CP-*` rule IDs.
2. Describe risk, compensating controls, and rollback strategy.
3. Create/update ADR using `/Users/okhai/Desktop/OVASABI STUDIOS/blueprint/architecture_decision_log_template.md` for any persistent exception.
4. Add expiry/review date for temporary exceptions.

Approval:

1. Mandatory-rule exceptions require architecture owner approval.
2. Contextual-rule exceptions require service owner approval.

## Traceability: Source rule to Ovasabi adaptation

| Source rule | Ovasabi adaptation | Enforcement method |
| --- | --- | --- |
| Power of Ten Rule 1 (simple control flow, no goto/recursion) | `CP-01` control flow simplicity with narrow cleanup exception | Review + lint |
| Power of Ten Rule 2 (bounded loops) | `CP-02` bounded loops/retries/timeouts | Review + integration tests |
| Power of Ten Rule 3 (no dynamic allocation after init) + JSF AV 206 | `CP-07` allocation discipline for hot paths in Go/TS runtime context | Bench/load + review |
| Power of Ten Rule 4 (small functions) + JSF AV 1 | `CP-03` function size budgets | Complexity/report + review |
| Power of Ten Rule 5 (assertion use) | `CP-05` boundary assertions/invariants | Unit/integration tests |
| Power of Ten Rule 6 (small scope) + JSF coupling/cohesion guidance | `CP-06` minimal mutable shared state and tight scope | Review + tests |
| Power of Ten Rule 7 (check returns) + JSF AV 115 | `CP-04` explicit return/error handling | Lint/static checks |
| Power of Ten Rule 8 (restrict preprocessor complexity) | `CP-09` avoid dynamic/obscure flow patterns (`unsafe`/reflection overuse) | Review + search checks |
| Power of Ten Rule 9 (pointer restriction) + JSF AV 215 pointer arithmetic caution | `CP-09` unsafe/pointer discipline and ADR-gated exceptions | Review + search checks |
| Power of Ten Rule 10 (warnings + static analysis) + JSF AV 218 | `CP-08` zero-warning static-analysis CI baseline | CI merge gates |
| JSF AV 3 (cyclomatic complexity <= 20) | `CP-03` target <= 15, hard cap <= 20 with justification | Complexity tools + review |
| JSF testing guidance (base/derived invariants, structural coverage) | `CP-11` testability-first coverage policy per change class | CI + reviewer evidence |

## Operating note

Rules in this document are normative for new standalone app development and for major refactors in existing services. Teams should prefer verifiable rules over style-only preferences to keep standards enforceable.
