# Foundation Glossary & Agent Q&A Reference

Status: 0.0.1
Date: 2026-06-28
Owner: Platform Architecture

This is the lookup companion for every Foundation document. Use it to find
concept definitions, module purposes, invariant summaries, practice IDs, and
pre-answered questions without scanning multiple files.

---

## Part 1: Concept Glossary

| Term | Definition | Owning Doc |
| :--- | :--- | :--- |
| **appkit** | Planned `server-kit/go/appkit` package that extracts foundation-owned runtime wiring out of project-owned composition roots, preventing drift. | `foundation_project_standardization.md` |
| **Bounded work** | The invariant that all loops, retries, queue depths, Redis waits, request handling, and worker execution have finite caps or deadlines (CP-02). | `coding_practices.md` |
| **Bulk** | `server-kit/go/bulk` — bounded large-payload and resumable multipart upload helpers with idempotent part replay. | `transfer_lane.md` |
| **Cache-line padding** | Isolating independent hot variables on distinct CPU cache lines using `golang.org/x/sys/cpu.CacheLinePad` in Go or `#[repr(align(128))]` in Rust to prevent false sharing across 64-byte x86-64 and 128-byte ARM64 lines. | `memory_cpu_sympathy_practices.md` |
| **Cap'n Proto** | Zero-copy serialization format used for runtime contracts: SAB layouts, syscalls, compute capsules, and chunk descriptors. | `runtime_sab_capnp_contracts.md` |
| **Capability planner** | Runtime decision layer that selects an eligible execution lane from workload shape, trust, locality, platform capability, deadline, budgets, and fallback requirements while preserving the visible contract. | `runtime_foundation.md` |
| **Chain** | `server-kit/go/chain` — bounded parallel fan-out of operations with critical-failure checks. No fleet app uses it yet. | `coding_practices.md` |
| **Circuit breaker** | `server-kit/go/circuitbreaker` — fault tolerance pattern that stops calling a failing dependency after a threshold, auto-recovering after a timeout. | `foundation_guide.md` |
| **ColumnarTable** | `server-kit/go/hermes.ColumnarTable` — contiguous Arrow-style columnar serving table (Go heap vectors) with indexed primary key lookup and zero-copy `ColumnarRowView` accessors. The cache is scoped per tenant and table shape. | `hermes_read_modes.md` |
| **Command bus** | `createCommandBus` in `@ovasabi/runtime-transport` — resolves an event type to a route and dispatches it over HTTP or WebSocket. | `frontend_command_registry.md` |
| **Config-contracts** | Cross-language configuration schemas shared between frontend and backend, ensuring validated parity. | `foundation_architecture_contract.md` |
| **Conflict miss** | A cache eviction caused when multiple hot memory addresses map to the same set-associative cache index (often triggered by power-of-two strides such as 4,096 bytes on a 32 KiB 8-way L1d). | `memory_cpu_sympathy_practices.md` |
| **Correlation ID** | A unique identifier carried through every mutating command, all workers, events, logs, and traces. Required by the nervous system lifecycle. | `foundation_nervous_system.md` |
| **Create mode** | Scaffold manifest mode: file is seeded once during project generation, then project-owned. Existing files are preserved during updates. | `scaffold_manifest.md` |
| **Critical word** | The first word a CPU needs from a fetched cache line. Placing critical lookup pointers or immutable config at struct offset 0 benefits from critical-word-first delivery. | `memory_cpu_sympathy_practices.md` |
| **Degradation** | `server-kit/go/degradation` — health monitoring with automatic state transitions (normal → degraded → unavailable) and configurable fallback. | `foundation_guide.md` |
| **Domain service** | Application-owned business logic under `internal/service/<domain>`. Foundation provides execution lanes; the domain owns meaning. | `foundation_architecture_contract.md` |
| **Envelope** | `RuntimeEnvelope` — the universal message wrapper carrying identity, metadata, tenant scope, correlation, and payload across all transport lanes. | `foundation_nervous_system.md` |
| **Event bus** | `server-kit/go/events` — multi-driver (Redis/in-memory) pattern-matching bus for decoupled domain event communication. | `foundation_guide.md` |
| **Event lifecycle** | The `<domain>:<action>[:vN]:requested → :success / :failed` pattern. Every mutating command must produce these terminal bookend events. | `foundation_nervous_system.md` |
| **Eventlog** | `server-kit/go/eventlog` — append-only lifecycle evidence store for traces, inspection, and contract verification. | `foundation_guide.md` |
| **Extension** | `server-kit/go/extension` — typed payload wrappers for event bus payloads, supporting direct struct serialization without JSON round-trips. | `foundation_guide.md` |
| **False sharing** | Cache-coherency thrashing where two cores write independent variables stored on the same cache line, triggering repeated MESI invalidations and RFO bus traffic. | `memory_cpu_sympathy_practices.md` |
| **Feature flags** | `server-kit/go/featureflags` — structured feature toggles with percentage rollouts, user/org targeting, and environment overrides. | `foundation_guide.md` |
| **Force mode** | Scaffold manifest mode: foundation-managed baseline, overwritten only when `--force` is used or the file does not exist. | `scaffold_manifest.md` |
| **Foundation Core** | This repository — the shared infrastructure containing `server-kit`, `runtime-transport`, `runtime-sdk`, and related modules. | `AGENTS.md` |
| **Foundation Profile** | Configuration level (`core`, `lite`, `performance`, `regulated`) that controls which scaffold surfaces a generated project receives. | `foundation_architecture_contract.md` |
| **Foundation Project** | A specific application generated from Foundation templates (for example, Trader, Civic, Global). | `AGENTS.md` |
| **Foundation Reference** | The `/foundation` directory inside a generated project — a local copy/reference to Core modules. Read-only. | `AGENTS.md` |
| **Foundation Template** | The skeletal structure in `templates/` used to bootstrap new projects via `init-project.sh`. | `AGENTS.md` |
| **Ovasabi CLI** | Planned distribution CLI exposed as `@ovasabi/cli`; wraps scaffold init/update, package registry setup, license verification, agent config generation, and baseline checks. | `foundation_distribution.md` |
| **Agent config bundle** | Generated developer-environment files (`AGENTS.md`, `.cursorrules`, `.clauderules`, `CLAUDE.md`, `.agents/*`) that make AI coding tools follow Foundation ownership, read-order, and evidence rules. | `foundation_distribution.md` |
| **Frontend-kit** | `@ovasabi/frontend-kit` — operational frontend utilities: IndexedDB storage, metadata, runtime artifacts, transfer progress, and store helpers. | `foundation_guide.md` |
| **Graceful signaler** | `server-kit/go/graceful` — consistently formats error and success streams into conforming envelopes, with context cancellation awareness. | `foundation_guide.md` |
| **Hermes** | `server-kit/go/hermes` — bounded, node-local projection read cache. Not the source of truth. Falls back to Postgres when stale. **CRITICAL WARNING**: Hermes is a stale-read projection and must NEVER be used for writes, transactional integrity, or financial reconciliation. | `hermes_hotplane.md` |
| **Hotplane** | The Hermes node-local projection layer: bounded memory, freshness contracts, rebuild policies, and degradation fallback. | `hermes_hotplane.md` |
| **httpapi** | `server-kit/go/httpapi` — HTTP route generation from event types, transfer routes, and the route catalog projection for frontend command generation. | `frontend_command_registry.md` |
| **Idempotency key** | Token carried on mutating commands ensuring retries and duplicate deliveries do not duplicate durable side effects. | `foundation_nervous_system.md` |
| **Intelligence** | `server-kit/go/intelligence` — registry-level signal extraction: keyword hints, graph edges, entity references, and relevance vectors. | `ai_practices.md` |
| **Lexicographical timestamp trap** | The ordering defect where ASCII space (32) sorts before 'T' (84), causing space-delimited timestamps to sort before ISO-8601 timestamps on the same date. | `database_practices.md` |
| **Kernellane** | `server-kit/go/kernellane` — OS-kernel I/O lanes with portable fallbacks: reflink and `copy_file_range` copies, hole punching, MPTCP, `SO_REUSEPORT`. Native compute dispatch is `runtime-sdk/go/runtimehost`, not this package. | `performance_practices.md` |
| **Lifecycle manifest** | Machine-readable JSON at `docs/references/lifecycle/lifecycle_contract.json` derived from protobuf request/response pairs. | `foundation_nervous_system.md` |
| **Managed scaffold** | Files generated and synchronized from `templates/scaffold.manifest.tsv` — Makefile, CI, Docker, config, checks, and baseline wiring. | `foundation_architecture_contract.md` |
| **Maplet** | `server-kit/go/metadata` — approximate cuckoo-hashed key-value tables (`WideMaplet`, `CountingMaplet`, `LatticeMaplet`). Absent keys can match and stored keys can alias. Never use one for authorization, rate limits, routing, or deduplication. | `coding_practices.md` 20c |
| **Mechanical sympathy** | Designing data layouts, concurrency primitives, and allocators in harmony with CPU cache geometry, MESI coherency, virtual memory TLBs, and DRAM row buffers. | `memory_cpu_sympathy_practices.md` |
| **Metadata** | `server-kit/go/metadata` — context-aware request metadata: correlation ID, tenant ID, request ID, user, session, tags, locale, and trace fields. | `foundation_guide.md` |
| **Movement accounting** | Counts executed payload operations within an explicit measurement boundary. Allocation counts, declared copies, and hardware traffic remain separate evidence. | `performance_lab.md` |
| **Money** | `server-kit/go/money` — integer minor-unit financial arithmetic with checked operations. Floats are forbidden for ledger balances. | `coding_practices.md` |
| **Nervous system** | The canonical lifecycle path connecting contracts, metadata, dispatch, workers, Redis, WebSocket, frontend stores, and observability. | `foundation_nervous_system.md` |
| **Object store** | `server-kit/go/objectstore` — object-storage helpers with tenant-scoped key derivation, streaming put/get, presigned URLs and manifests, an adaptive write limit, and the archive envelope. | `object_archive_lane.md`, `transfer_lane.md` |
| **Overwrite mode** | Scaffold manifest mode: foundation-owned file, always synchronized during updates. | `scaffold_manifest.md` |
| **Platform module** | Shared modules versioned, tested, and rarely edited inside applications: `server-kit`, `runtime-transport`, `runtime-sdk`, and related modules. | `foundation_architecture_contract.md` |
| **Policy engine** | `server-kit/go/policy` — Cedar-inspired policy-as-code authorization with principal/action/resource matching. | `foundation_guide.md` |
| **Post-quantum** | Crypto agility posture: hybrid TLS, configurable algorithms, artifact signing for long-lived data. No PQ crypto on hot render paths. | `post_quantum_security.md` |
| **Practice controls** | Machine-readable matrix at `tooling/practice_controls.psv` mapping every CP/TE rule to enforcement, evidence, and merge-gate posture. | `practice_controls.md` |
| **Projection freshness** | Contract governing staleness modes for Hermes, read models, search, materialized views, and Redis caches. | `projection_freshness_contract.md` |
| **Projection gateway** | `server-kit/go/projectiongw` — HTTP read surface for Hermes-backed projection queries. | `foundation_project_standardization.md` |
| **Range index** | Optional Hermes tenant-scoped ordered numeric candidate index declared through `RangeIndexedFields`; accelerates bounded range predicates while retaining full-scan fallback and explicit write/memory cost. | `hermes_hotplane.md` |
| **Progressive disclosure** | Documentation and agent interface principle: expose behavior and guarantees first, contracts and domain mechanics next, architectural trade-offs next, and low-level runtime internals only when the task or decision requires them. | `PHILOSOPHY.md` |
| **Protocol Buffers** | Primary contract format for app/domain/backend business services, Hermes events, durable API messages, and generated TypeScript types. | `foundation_architecture_contract.md` |
| **Registry** | `server-kit/go/registry` — central route registration, dispatch, metrics, and queue management for HTTP and WebSocket handlers. | `foundation_guide.md` |
| **Resilience** | `server-kit/go/resilience` — coordinated dependency model: health, circuit breakers, retry, degradation, and failure-drill behavior. | `foundation_guide.md` |
| **Retry policy** | `server-kit/go/retry` — exponential backoff with jitter, max attempts, context-aware cancellation, and preset policies. | `foundation_guide.md` |
| **RFO (Request For Ownership)** | A MESI cache-coherency transaction issued when a core writes to a shared or uncached line, invalidating copies on sibling cores before the write proceeds. | `memory_cpu_sympathy_practices.md` |
| **River** | Go-based background job queue used for durable worker execution with bounded retries and dead-letter support. | `foundation_guide.md` |
| **Route catalog** | Machine-readable JSON projection of all registered server routes, used to generate `runtimeRoutes.ts` for the frontend. | `frontend_command_registry.md` |
| **Ranked window** | A Redis sorted set grown only through `rediskit.BumpRanked` (ranked counters) or `rediskit.TrimRankedWindow` (window indexes with payload rows); members carry no TTL, so every writer trims. Enforced by `redis_practices_check`. | `redis_practices.md` |
| **Redis budget manifest** | `config/redis_budget.tsv`: per-key-family entries x bytes, summed within 80% of `maxmemory`, with every bound env/const default equal to its row. Required when an app writes sorted sets. | `redis_practices.md` |
| **Resource binding** | A versioned operation attached to an owned resource, with checked types, access, generations, and performance budgets. | `native_resource_bindings.md` |
| **Runtime envelope** | See *Envelope* above. | `foundation_nervous_system.md` |
| **Runtime-native** | `@ovasabi/runtime-native` — Tauri-backed native shell bridge: binary frames, secure storage, capability discovery, and native dispatch. | `runtime_native.md` |
| **Runtime-sdk** | WASM/Rust/Go runtime kernel with a 4KB control-buffer contract for high-performance JS/Rust communication. | `foundation_guide.md` |
| **Runtime-transport** | `@ovasabi/runtime-transport` — universal client wire: command bus, envelope creation, WebSocket/HTTP fallback, route registry, and metadata stores. | `foundation_guide.md` |
| **Scaffold manifest** | `templates/scaffold.manifest.tsv` — the contract declaring which files are managed, their destination, profile, feature gate, and ownership mode. | `scaffold_manifest.md` |
| **Scratch** | `server-kit/go/scratch` — zero-allocation linear bump arena with 8-byte alignment, typed generics, and scoped checkpoint unwinding for frame-scoped hot paths. | `coding_practices.md` |
| **Seed ledger** | `.foundation-seeds.tsv` in a generated project — per create-mode file, the template hash and rendered hash at seed time. Update/refresh warn when the Foundation template evolves after seeding; user edits are never flagged and project-owned files are never rewritten. | `scaffold_manifest.md` |
| **Seed tombstone** | `.foundation-seeds.ignore` in a generated project — one project-relative destination per line, recording create-mode seeds the project deliberately removed. Without it, deletion reads as "never seeded" and the next update writes the file back. Tombstoned paths are never seeded, never drift-checked, and dropped from the seed ledger. | `scaffold_manifest.md` |
| **Signed license file** | Offline `ovasabi.lic` JWT validated with Ovasabi's public key for air-gapped enterprise package/update authorization. | `foundation_distribution.md` |
| **Server-kit** | Go backend platform primitives: the largest Foundation module containing 50+ packages for events, workers, database, resilience, auth, and more. | `foundation_guide.md` |
| **Simplified Technical English (STE)** | ASD-STE100 controlled-language standard adapted for Foundation documentation and code comments. Governs sentence length, noun clusters, vocabulary, voice, and safety alerts. | `ste_documentation_practices.md` |
| **STE controlled vocabulary** | The set of approved words with single-meaning assignments and approved parts of speech. Technical names from the Foundation glossary and module API surface are always permitted as nouns. | `ste_documentation_practices.md` |
| **STE noun cluster** | A group of nouns or adjectives functioning as a single noun phrase. Foundation limits noun clusters to a maximum of 3 words and requires expansion with prepositions for longer names. | `ste_documentation_practices.md` |
| **State machine lane** | `server-kit/go/statemachine` — replicated state machine: pure `Decide`/`Evolve`, one transaction for state, events, and outbox, and a replay that must equal the state row. The same transition runs in Rust/WASM, a TLA+ spec validates DST traces, and a `Follower` replicates in version order. | `state_machine_lane.md` |
| **Tenant isolation** | Organization scope derived from authenticated context, never from client-supplied data. Preserved through all lifecycle lanes. | `foundation_nervous_system.md` |
| **Timestamp ordering invariant** | The requirement that all wire timestamps use RFC3339 UTC strings, and all client comparisons use numeric epoch milliseconds with sub-millisecond precision. | `coding_practices.md` |
| **Tracing** | `server-kit/go/tracing` — OpenTelemetry integration with correlation ID bridging and HTTP middleware for automatic span creation. | `foundation_guide.md` |
| **Transfer lane** | `server-kit/go/transfer` — progress-bearing operation lifecycle: monotonic byte progress on an ephemeral lane, bracketed by durable bookend events. | `transfer_lane.md` |
| **UI-minimal** | `@ovasabi/ui-minimal` — shared structural UI primitives, semantic theme tokens, and motion helpers. App components should be thin wrappers. | `styling_design_practices.md` |
| **Vector projection** | Hermes dense-vector delivery policy. Record views exclude vectors unless compute consumers request them. | `vector_projection_practices.md` |
| **WASM control buffer** | Fixed 4KB layout for runtime headers, epochs, and payload regions. Borrowed access, publication copies, clearing, and owned results have distinct costs. | `runtime_sab_capnp_contracts.md` |
| **Worker** | `server-kit/go/worker` — River-based background job handling with bounded queues, retry policies, and correlation metadata propagation. | `foundation_guide.md` |

---

## Part 2: Module Reference Cards

### server-kit (Go backend)

| Package | What | Why | Contract / Invariant | Key Types | Practice Rules |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `auth` | JWT issue and validation | Trusted claims | Tenant comes from `security`, never from the client | `JWTManager`, `ParseBearerToken` | CP-20 |
| `bulk` | Resumable multipart uploads | Survive dropped connections | Idempotent part replay | `Manager`, `Plan` | CP-02, CP-18 |
| `cache` | Cache-aside with TTL | Reduce DB pressure | Tag-based invalidation | `GetOrSet`, `Invalidator` | CP-07 |
| `chain` | Parallel fan-out | Run independent operations together | Bounded by the operation count; caller-owned results | `RunParallel`, `RunParallelInto`, `HasCriticalFailure` | CP-02, CP-24 |
| `circuitbreaker` | Fault tolerance | Stop cascading failures | Half-open recovery | `Execute`, `ExecuteWithFallback` | CP-02 |
| `compress` | Codecs and response compression | Reduce bandwidth | Decode size is always bounded | `HTTPMiddleware`, `NewStreamingCompressor` | CP-33 |
| `contracttest` | Lifecycle verification | Prove event contracts | Requested before terminal | `VerifyCommandLifecycle` | TE-10 |
| `database` | PostgreSQL helpers | Timeouts, pools, tx discipline | Source of truth | `Connect`, `BeginTx`, `Classify` | CP-04 |
| `degradation` | Graceful fallback | Handle dependency loss | Auto state transitions | `Manager`, `Sentinel` | CP-02 |
| `domainerr` | Domain error helpers | Typed business errors | Maps to HTTP status | `New`, `KindOf`, `WriteHTTP` | CP-04 |
| `errors` | Error taxonomy | Categorized error codes | HTTP mapping | `New`, `CodeNotFound` | CP-04 |
| `eventlog` | Durable fact outbox | Postgres to Redis Streams delivery | Unique event ID; settled rows are archived | `Append`, `FetchPending`, `Maintain` | CP-12 |
| `events` | Event bus | Decoupled communication | Pattern matching | `Bus`, `Envelope` | CP-10 |
| `extension` | Typed payloads | Zero-copy event data | Direct struct serialization | `Value`, `Object` | CP-07 |
| `featureflags` | Feature toggles | Safe rollouts | Percentage + targeting | `IsEnabled` | CP-22 |
| `graceful` | Response formatting | Consistent envelopes | Context cancellation aware | `Handler`, `EmitEvent` | CP-04 |
| `healthcheck` | Health probes | Dependency readiness | Concurrent checks | `AddCheck`, `Handler` | CP-22 |
| `hermes` | Hot projection reads | Reduce DB load | Bounded, falls back to PG | `Store`, `ApplyEnvelope`, `AddCommitSource` | CP-02 |
| `httpapi` | Route generation | Event→HTTP mapping | Route catalog projection | `MakeEventRoute` | CP-18 |
| `intelligence` | Signal extraction | Graph/relevance hints | Bounded, drop under pressure | `Signal` | CP-02 |
| `kernellane` | OS-kernel I/O lanes | Copy, reclaim, and listen without extra userspace work | Every lane has a byte-identical portable fallback | `CloneFile`, `CopyFile`, `PunchHole`, `NewReclaimer`, `ReusePortListenConfig` | CP-09 |
| `metadata` | Request context | Identity propagation | Survives all lanes | `FromContext`, `IntoContext`, `EnsureCorrelation` | CP-12 |
| `money` | Financial arithmetic | Integer minor units | No floats for money | `Amount`, `Add` | CP-05 |
| `objectstore` | Object storage | Tenant-scoped keys | Streaming put/get | `PutStream`, `GetRange` | CP-23 |
| `observability` | Metrics/traces | System inspection | Bounded ring collector | `RecordTrace` | CP-34 |
| `policy` | Authorization | Policy-as-code | Default-deny | `Evaluate`, `Policy` | CP-20 |
| `projectiongw` | Projection HTTP gateway | Read surface for Hermes | Tenant-scoped queries | `Handler` | CP-20 |
| `redis` | Redis client | Coordination/cache | Not durable truth | `Client` | TE-13 |
| `registry` | Route dispatch | Central HTTP routing | Validates method/path/event | `Register`, `HTTPRoute` | CP-18 |
| `resilience` | Dependency coordination | Unified health model | All deps registered | `New`, `Execute`, `HealthHandler` | CP-22 |
| `retry` | Retry policies | Handle transients | Bounded attempts + jitter | `Do`, `NewPolicy` | CP-02 |
| `security` | Auth middleware | Trust boundaries | Tenant only from verified context | `GetOrganizationIDFromContext`, `GetUserIDFromContext`, `ApplyPostQuantumTLS` | CP-20, CP-33 |
| `transfer` | Transfer lifecycle | Progress + bookends | Monotonic, bounded | `Tracker`, `Manager` | CP-02, CP-10 |
| `versioning` | API versioning | Backward compat | Deprecation headers | `HandleVersion` | CP-12 |
| `worker` | Background jobs | Bounded async work | River-backed, correlation | `Register`, `Enqueue` | CP-02, CP-35 |
| `wsmetrics` | WebSocket metrics | Socket observability | Bounded counters | `Collector` | CP-34 |
| `wsrouting` | WebSocket routing across instances | Deliver to the node that holds a socket | Exact, bounded route caches; opt-in through `httpserver` `WithRouter` | `Router`, `SecureRouteMaplet` | CP-17 |

### Frontend packages (TypeScript)

| Package | What | Why | Key Exports |
| :--- | :--- | :--- | :--- |
| `@ovasabi/runtime-transport` | Client wire | Command bus, envelopes, WS/HTTP, route registry | `createCommandBus`, `createAppRuntime`, `createRouteRegistry` |
| `@ovasabi/runtime-browser` | Browser runtime SDK | WebGPU compute, pacer-gated priority scheduling, SAB bitmask queue, render surface lane, canvas stage, pulse clock | `createRenderSurfaceHost`, `serveRenderSurface`, `createCanvasStage`, `onFrame`, `createGpuComputeScheduler`, `SabBitmaskQueue`, `createPulseManager` |
| `@ovasabi/frontend-kit` | Operational utilities | IndexedDB, metadata, stores, transfer progress, timestamp ordering | `useTransfer`, `createTenantProjectionStore`, `compareTimestamps`, `parseTimestamp` |
| `@ovasabi/ui-minimal` | UI primitives | Theme, components, motion | `MinimalButton`, `MinimalAppShell`, `useMinimalMotion` |
| `@ovasabi/runtime-native` | Native shell bridge | Tauri IPC, secure storage, capability detection | `dispatchNativeFrame` |

---

## Part 3: Invariant Quick Reference

The 8 canonical invariants from `foundation_nervous_system.md`:

| # | Invariant | Definition | What Breaks If Violated | Verification |
| :--- | :--- | :--- | :--- | :--- |
| 1 | **MetadataPreserved** | Correlation ID, request ID, idempotency key, user, session, org, schema version, locale, and trace fields survive every lane. | Lost audit trail, broken tracing, orphaned events. | `contracttest.VerifyCommandLifecycle` |
| 2 | **TenantScopeStable** | Organization scope derived from auth context does not change between request, job, terminal event, and projection. | Cross-tenant data leakage. | TE-09 tenant-negative tests |
| 3 | **RequestedBeforeTerminal** | A mutating command has a `:requested` event before `:success` or `:failed` is visible. | Consumers miss the start of a lifecycle. | TE-10 lifecycle tests |
| 4 | **ExactlyOneTerminalVisible** | An accepted command exposes one semantic terminal state. Duplicates share idempotency identity. | Double-processing, phantom success. | Idempotency integration tests |
| 5 | **IdempotentRetry** | Retries and duplicate deliveries do not duplicate durable side effects. | Double charges, duplicate records. | TE-14 worker idempotency tests |
| 6 | **BoundedWork** | Retries, queue depth, Redis waits, request handling, and worker execution all have finite caps or deadlines. | Resource exhaustion, unbounded loops. | CP-02 enforcement checks |
| 7 | **FallbackRefinement** | All transport lanes (direct, binary, WS, HTTP, Redis, WASM, FFI, JSON) preserve the same command semantics. | Silent behavior change on lane switch. | TE-11 parity tests |
| 8 | **ProjectionAfterTerminal** | Frontend-visible projection changes are causally tied to success/failed events or explicitly documented optimistic UI. | Phantom UI state, stale reads. | Frontend transport tests |

---

## Part 4: Practice Control Quick Reference

The canonical rules live in two documents:

- `coding_practices.md`: coding controls (`CP-*`).
- `testing_practices.md`: testing controls (`TE-*`).

`tooling/practice_controls.psv` maps every rule to its owner, enforcement,
evidence, and merge gate. `make check-practice-controls` verifies this mapping.
Use that matrix to distinguish automated checks from review obligations.

This glossary does not duplicate the rule tables. Earlier copies omitted newer
controls and became stale while the canonical documents continued to evolve.

---

## Part 5: Common Agent Questions

### Architecture & Structure

**Q: What are the three ownership layers?**
Platform modules (server-kit, runtime-*, frontend-kit, ui-minimal, config-contracts) → Managed scaffold (generated from templates, synchronized by update) → Project-owned code (domain services, routes, product UI). See `foundation_architecture_contract.md`.

**Q: Which layer owns this file?**
Check `templates/scaffold.manifest.tsv`. If the file has mode `overwrite` or `force`, Foundation owns it. If mode `create`, the project owns it after generation. If the file is not in the manifest, it is project-owned.

**Q: What is the difference between `overwrite`, `force`, and `create` modes?**
`overwrite` = Foundation replaces it every sync. `force` = Foundation replaces only when `--force` is used or file is missing. `create` = seeded once, project-owned forever. See `scaffold_manifest.md`.

**Q: What are Foundation profiles?**
`core` (default, full backend), `lite` (minimal, no GPU/native/formal), `performance` (WASM/GPU/Hermes-heavy), `regulated` (security/audit emphasis). Profiles remove optional surfaces but never weaken invariants. See `foundation_architecture_contract.md`.

### Lifecycle & Events

**Q: What is the event naming pattern?**
`<domain>:<action>[:vN]:requested`, `<domain>:<action>[:vN]:success`, `<domain>:<action>[:vN]:failed`. The versioned form (`:vN:`) is preferred for new contracts. See `foundation_nervous_system.md`.

**Q: Where does tenant scope come from?**
From authenticated context via `security.GetOrganizationIDFromContext(ctx)`. Never from client-supplied `organization_id`. The scope must remain stable through request → worker → event → projection. See invariant #2 `TenantScopeStable`.

**Q: When should I use Hermes vs direct DB?**
Hermes is for hot operational reads where bounded staleness is acceptable (dashboards, fanout, repeated lookups). Direct DB is for durable truth, writes, and reads requiring strict consistency. Hermes falls back to DB when stale. **WARNING**: Do NOT use Hermes for writes, strict transaction consistency, or financial reconciliation. Writes must go directly to the relational database. See `hermes_hotplane.md` and `hermes_read_modes.md`.

**Q: What is the transfer lane for?**
Operations with user-visible progress: uploads, downloads, exports, transcodes. Progress is ephemeral (never in the event log). Lifecycle bookends (`:requested`/`:success`/`:failed`) are durable. See `transfer_lane.md`.

### Adding New Functionality

**Q: How do I add a new domain service?**
Create `internal/service/<domain>/` with handler, repository, and tests. Register routes through the server bootstrap. Add protobuf schemas in `api/protos/`. Run `make generate-contracts`. Add lifecycle and integration tests. See `foundation_guide.md` §3.

**Q: How do I add a new server-kit module?**
Create `server-kit/go/<package>/` with implementation and tests. Add to `go.mod`. Update `foundation_guide.md` extended modules table, `AGENTS.md` modules table, and `tooling/server_kit_module_manifest.tsv` (checked by `make check-server-kit-module-parity`). Add practice control entries if the module introduces new rules. Run `make test`.

**Q: How do I add a Rust performance unit?**
Create a crate under the project's `rust/crates/` implementing `ovrt_unit::RuntimeUnit` (a validated `RuntimeUnitDescriptor` plus `run`). Expose the lanes: a stdio bin via `ovrt_native::serve_stdio`, FFI via `ovrt_ffi::export_runtime_ffi!`, WASM via `make build-rust-wasm` + `wasm-manifest`. Integrate from Go through `runtimehost.NewProcessPool`/`NewFFIPool` and add a runtimehost integration test for at least one native lane. Full walkthrough: `rust_unit_guide.md`.

**Q: How do I add a new transfer/upload route?**
Use `transferroute.New` (package `server-kit/go/httpapi/transferroute`) for simple streaming uploads. Use `transferroute.NewResumable` for resumable multipart uploads. Both require a `transfer.Manager`. `New` also requires an `objectstore.Store`, and `NewResumable` requires a `bulk.Manager`. See `transfer_lane.md`.

**Q: How do I generate the frontend route registry?**
Run `make communication-contracts` in the app or `make generate-contracts` in Foundation core. This runs `docgen route-catalog` → `generate_frontend_commands.mjs` → `runtimeRoutes.ts`. See `frontend_command_registry.md`.

**Q: Where do generated types live?**
Protobuf Go types: `api/protos/gen/`. Protobuf TypeScript types: `frontend/src/types/protos/`. Runtime routes: `frontend/src/generated/runtimeRoutes.ts`. Lifecycle manifest: `docs/references/lifecycle/lifecycle_contract.json`.

### Evidence & Compliance

**Q: What is the definition of done for an agent change?**
Answer 7 questions: (1) contract changed, (2) invariant preserved, (3) evidence added, (4) fallback path, (5) scope boundary, (6) regression guard, (7) docs updated. See `agent_operating_contract.md`.

**Q: What evidence do I need for a performance claim?**
Benchmark with: command, machine class, payload shape, variance, allocation/copy budget. Before-and-after numbers. All active lanes benchmarked, not just the optimized one. See `performance_practices.md` and `performance_lab.md`.

**Q: What evidence do I need for a security change?**
Negative tests for malformed input, privilege escalation, tenant bleed, replay, timeout, and failure logging. Evidence ledger entry. See `security_practices.md` and `agent_operating_contract.md`.

**Q: What is the practice controls matrix?**
`tooling/practice_controls.psv` — machine-readable mapping from every CP/TE rule to its owning doc, risk class, automation strength, enforcement script, required evidence, and merge-gate posture. Checked by `make check-practice-controls`. See `practice_controls.md`.

### Frontend & Runtime

**Q: How do I consume Foundation packages in a frontend?**
Import from package boundaries: `@ovasabi/runtime-transport`, `@ovasabi/frontend-kit`, `@ovasabi/ui-minimal`. Never alias raw `foundation/*/ts/src` paths. Keep `preserveSymlinks` enabled in Vite/Vitest/TS config. See `frontend_scaffold_sync.md`.

**Q: What UI primitives exist?**
Check `ui-minimal` for: `MinimalAppShell`, `MinimalScrollMain`, `MinimalSkipLink`, `MinimalSidebar`, `MinimalButton`, `MinimalCard`, `MinimalInput`, `MinimalTable`, `MinimalCalendar`, `MinimalActionModal`, `MinimalSkeleton`. App components should wrap these, not replace them. See `styling_design_practices.md`.

**Q: When should I use WASM vs Go vs direct JS?**
Use the runtime lane planner. Small bounded payloads → SAB/WASM or transferable workers. Large batches → WebGPU (if transfer amortized). Orchestration/auth/DB → Go. UI thread → control and render only. See `foundation_guide.md` §8.

**Q: What is `createAppRuntime`?**
The recommended facade that wires the generated route registry, HTTP/WS transports, and command bus into one `dispatch(eventType, payload)` call. Replaces hand-rolled runtime seams. See `frontend_command_registry.md`.

---

## Part 6: Document Decision Map

**If you are changing…** → **Read these docs:**

| Change Area | Required Reading |
| :--- | :--- |
| Domain service / handler | `coding_practices.md`, `foundation_nervous_system.md`, `testing_practices.md` |
| Database schema / query | `database_practices.md`, `migration_practices.md` |
| Event contracts / lifecycle | `foundation_nervous_system.md`, `coding_practices.md` (CP-10), `testing_practices.md` (TE-10) |
| Worker / background job | `coding_practices.md` (CP-02, CP-24, CP-35), `testing_practices.md` (TE-14) |
| Redis usage, sorted sets, window sizing | `redis_practices.md` (Bounded ranked windows, Redis budget manifest, Tier ownership), `testing_practices.md` (TE-13) |
| WebSocket routing | `websocket_scaling.md`, `coding_practices.md` (CP-17) |
| Frontend component | `styling_design_practices.md`, `frontend_scaffold_sync.md`, `references/README.md` |
| Frontend transport | `frontend_command_registry.md`, `frontend_scaffold_sync.md` |
| Runtime / WASM / Rust | `runtime_foundation.md`, `rust_runtime_practices.md`, `rust_unit_guide.md`, `performance_lab.md` |
| Native / Tauri | `runtime_native.md`, `rust_runtime_practices.md` |
| GPU / WebGPU | `gpu_practices.md`, `game_runtime_practices.md`, `render_surface_lane.md` |
| Canvas / Render Surface | `render_surface_lane.md`, `game_runtime_practices.md`, `styling_design_practices.md` |
| Security / auth | `security_practices.md`, `coding_practices.md` (CP-18, CP-20, CP-29), `ai_threat_model.md` |
| Performance optimization | `performance_practices.md`, `memory_cpu_sympathy_practices.md`, `performance_lab.md`, `foundation_benchmarks.md` |
| Scaffold / template | `scaffold_manifest.md`, `foundation_architecture_contract.md` |
| AI / model integration | `ai_practices.md`, `ai_threat_model.md` |
| Hermes / projections | `hermes_hotplane.md`, `hermes_read_modes.md`, `projection_freshness_contract.md` |
| Upload / transfer | `transfer_lane.md` |
| Financial arithmetic | `mathematical_practices.md`, `coding_practices.md` (CP-05) |
| Post-quantum / crypto | `post_quantum_security.md`, `coding_practices.md` (CP-33) |
| Delivery metrics / DORA | `delivery_metrics_practices.md` |
| Formal methods / TLA | `tla_architecture_practices.md`, `specs/tla/` |
| Agent workflow / evidence | `agent_operating_contract.md`, `practice_controls.md` |
