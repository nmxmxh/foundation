# Foundation Intelligence

> Universal instruction file for AI coding assistants (Claude, Codex, Cursor, Copilot, Windsurf, and similar).

**New here?** Start with [`README.md`](README.md) → [`docs/PHILOSOPHY.md`](docs/PHILOSOPHY.md) → [`docs/foundation_quick_start.md`](docs/foundation_quick_start.md), then come back to this file for the agent operating contract.

## Terminology

| Term | Definition |
| :--- | :--- |
| **Foundation Core** | The shared infrastructure repository containing `server-kit`, `runtime-transport`, `runtime-sdk`, and related modules. |
| **Foundation Template** | The skeletal structure in `templates/` used to bootstrap new projects. |
| **Foundation Project** | A specific application (for example, `trader_os`, `fintech_v1`) generated from the template. |
| **Foundation Reference** | The `/foundation` directory inside a **Project**, which is a local copy/reference to Core modules. |

## Project Context

This is a **Foundation** project - a production-grade full-stack application using Go backend, TypeScript/React frontend, and Rust/WASM for high-performance compute. The foundation provides shared infrastructure for event-driven, tenant-isolated, realtime applications.

## Agent Operating Baseline

Before editing architecture-sensitive code, read these files in order:

1. `docs/foundation_glossary.md` or `docs/foundation/foundation_glossary.md` — concept lookup and agent Q&A
2. `docs/foundation_quick_start.md` or `docs/foundation/foundation_quick_start.md`
3. `docs/foundation_tour.md` or `docs/foundation/foundation_tour.md`
4. `docs/foundation_architecture_contract.md` or `docs/foundation/foundation_architecture_contract.md`
5. `docs/agent_operating_contract.md` or `docs/foundation/agent_operating_contract.md`
6. `docs/practice_controls.md` or `docs/foundation/practice_controls.md`
7. `docs/ai_threat_model.md` or `docs/foundation/ai_threat_model.md` when tool, model, retrieved, generated, package, or security-sensitive input affects the change
8. The relevant practice file for the lane you are changing
9. `docs/future_practices_research.md` or `docs/foundation/future_practices_research.md` when proposing a new practice, security posture, performance lane, or agent workflow

Definition of Done for agent-authored changes:

1. State whether a public contract changed.
2. Identify the invariant that must still hold.
3. Leave evidence: test, benchmark, static check, review note, or migration proof.
4. Preserve or document the fallback path.
5. Name the scope boundary touched.
6. Add or update a regression guard.
7. Update docs or explain why no documentation changed.

## Tech Stack (2026 Standards)

| Layer | Technology | Version |
| ------- | ------------ | --------- |
| Backend | Go | 1.26+ |
| Frontend | TypeScript, React | 5.9+, 19.2+ |
| High-Performance | Rust, WASM | 1.95+ |
| Database | PostgreSQL | 18+ |
| Cache/Pubsub | Redis | 8+ |
| Queue | River (Go) | Latest |
| Protocol | Protocol Buffers, Cap'n Proto | 3.x |

## Architecture Overview

A **Foundation Project** is structured to separate shared infrastructure from application logic:

```text
project/
├── cmd/                    # Entry points (server, worker)
├── internal/               # Application logic
│   ├── service/           # Domain services (for example, service/order, service/user)
│   ├── worker/            # Background job handlers
│   └── startup/           # App-specific initialization
├── api/                    # Protocol definitions
│   ├── protos/            # App-specific Protobuf schemas
│   └── schemas/           # Cap'n Proto schemas
├── frontend/              # React SPA
│   └── src/
│       ├── features/      # Feature modules
│       ├── components/    # Shared UI (wrapping foundation primitives)
│       ├── runtime/       # WASM bridge, transport adapters
│       └── stores/        # State management (Zustand + transport)
├── docs/
│   └── foundation/        # Foundation practices (copied from Core)
├── foundation/            # Shared infrastructure (READ-ONLY REFERENCE)
│   ├── server-kit/go/     # Backend modules
│   ├── runtime-transport/ # Client transport
│   ├── runtime-sdk/       # WASM kernel
│   ├── ui-minimal/        # UI Primitives
│   └── frontend-kit/      # Frontend operational utilities
└── rust/                  # Native Rust crates
```

## Critical Rules (Mandatory)

### 1. Foundation Dependency Boundary

**NEVER** import or alias raw source files from `foundation/*/ts/src` or internal Go packages.

- **Frontend**: Consume foundation logic via package boundaries: `@ovasabi/runtime-transport`, `@ovasabi/frontend-kit`, `@ovasabi/ui-minimal`.
- **Backend**: Use the `server-kit` module exports.

### 2. Correlation ID Propagation

Every mutating command MUST carry a `correlationId`. Trace it through all workers, events, and logs.

```go
// CORRECT
ctx = httpapi.WithCorrelationMetadata(ctx, envelope.CorrelationID) // sets metadata and tracing
bus.Publish(ctx, "domain:action:requested", payload)
```

### 3. Event Contract Lifecycle

All domain events follow `<domain>:<action>:<state>` pattern:

- `:requested` - Command received, validation passed
- `:success` - Operation completed
- `:failed` - Operation failed with reason

### 4. Tenant Isolation

Never trust client-supplied `organization_id`. Always derive from authenticated context via `security.GetOrganizationIDFromContext(ctx)`.

### 5. Error Handling

Use the foundation error taxonomy (`foundation/server-kit/go/errors`). Never panic in request handlers.

### 6. Bounded Operations

All loops, retries, and external calls MUST have explicit bounds (timeouts, max attempts).

### 7. Just-in-Time Context Retrieval (Context Budgets)

To avoid context window overload, do NOT read all documentation files in bulk. Always start by reading `docs/foundation/foundation_glossary.md` to get the high-level concept index. Only load specific documentation files (like `transfer_lane.md` or `hermes_projection.md`) on-demand when modifying files that touch those specific domains.

### 8. Scaffold Ownership Verification

Before editing any file in the workspace, you MUST cross-reference `templates/scaffold.manifest.tsv` to check its sync mode. If a file is marked `overwrite` or `force`, it is owned by the Foundation core and must not be edited in project space, as local edits will be wiped on the next fleet update.

### 9. Evidence & Validation Tiers

Apply the appropriate severity validation tier to prevent over-engineering:

- **Tier 1 (Core & Critical)**: Touches money/currency math (`money/`), authentication, authorization (`auth/`, `policy/`), database schema/isolation, or WASM memory buffers. Requires full benchmarks, specs, regression tests, or formal proofs.
- **Tier 2 (Domain & Logic)**: Touches domain services, workers, or API handlers. Requires standard unit tests and static lints.
- **Tier 3 (Presentation & Copy)**: Touches CSS layout styles, copywriting, translation tokens, or non-functional UI code. Requires local lint verification only.

### 10. Database vs Compute Separation (Wrong Lane Prevention)

**NEVER** perform CPU-bound cryptographic operations (for example, `bcrypt`, `pgcrypto` hashing like `crypt` or `gen_salt`), complex validations, regex parsing on unindexed text columns, or heavy mathematical loops inside SQL queries. Keep the database (PostgreSQL) focused on durable truth, constraints, and relational integrity. Perform compute tasks in the application layer (Go, Rust, TypeScript) to scale compute horizontally and protect the connection pool from timeout exhaustion.

### 11. Simplified Technical English (STE) Documentation Standard

All documentation and code comments must follow the ASD-STE100 Simplified Technical English standard as adapted in `docs/ste_documentation_practices.md`. Key constraints:

- Procedural sentences and code comments: maximum 20 words.
- Descriptive sentences: maximum 25 words.
- Noun clusters: maximum 3 words.
- No contractions (`don't` → `do not`), no phrasal verbs (`set up` → `configure`), no Latin abbreviations (`e.g.` → `for example`).
- Safety alerts must use `WARNING` (data loss, security), `CAUTION` (bugs, performance), or `NOTE` (information only).

### 12. Search Before You Write (Reuse Catalog)

Before you add a function, component, hook, style, or token, query the reuse catalog:

```bash
node tooling/scripts/reuse_catalog.mjs query <intent words>
```

- Reuse an existing export through its package boundary. Extend it in Foundation instead of forking it in an app.
- Name new code with the canonical verb from `tooling/naming_lexicon.tsv`.
- Use design tokens through `minimalVars`, not color or spacing literals.
- A changed export or doc comment makes the catalog stale. Run `make reuse-catalog` in the same change.
- A new export with the shape and name or intent of an existing one fails the check. Reuse it, or give a reason in `tooling/reuse_ack.tsv`.
- A new export needs a doc comment. Search matches the comment, and a ratchet holds the undocumented count.
- In an app, run `make reuse-query Q="<intent words>"`. It searches app code and Foundation code together.

See `docs/reuse_catalog.md`.

## Commands

```bash
# Build & Generation
make generate-contracts      # Full code gen (Protos -> Go/TS)
make build                   # Build all binaries
make frontend-build          # Build frontend production bundle

# Testing & Linting
make test                    # Run all tests (Go, TS, Rust)
make lint                    # Run all linters
make verify                  # Full CI verification suite

# Infrastructure
make docker-up               # Start dev stack (PG, Redis, and supporting services)
make migrate-up              # Run DB migrations
```

## Server-Kit Modules (Key Primitives)

"Apps" is how many fleet apps compile the package in, directly or through another package.
`tooling/scripts/module_consumers.sh` measures it into `tooling/module_consumers.tsv` (12 apps, 2026-12-21).
Compiled in is not switched on: "opt-in" rows do nothing until an app configures them.
A row with 0 apps is frozen in `tooling/frozen_modules.tsv`: it accepts fixes, but no new export until an app needs it.

| Module | Apps | Purpose |
| :--- | :--- | :--- |
| `errors` | 12 | Categorized error taxonomy with HTTP mapping. |
| `metadata` | 12 | Request metadata in context: correlation, tenant, request ID (`FromContext`, `IntoContext`, `EnsureCorrelation`). Owns the metadata object layout: read keys with `CorrelationIDFromObject` and related accessors, never by name. |
| `security` | 12 | Auth middleware, capability masks, and the trusted tenant: `GetOrganizationIDFromContext`, `GetUserIDFromContext`. Owns the deployment policy (`ParseDeploymentEnv`, `DeploymentPolicy`): environment, signing key, and CORS origin checks. |
| `auth` | 12 | JWT issue and validation (`JWTManager`, `ParseBearerToken`). The tenant comes from `security`, not from here. |
| `httpserver` | 12 | HTTP and WebSocket server: middleware chain, WebSocket drain on shutdown, opt-in profiling. |
| `policy` | 0 | Policy-as-code engine (principal, action, resource, conditions) and an ISOP analyzer that minimizes boolean rules. |
| `retry` | 12 | Standardized retry policies with exponential backoff + jitter. |
| `circuitbreaker` | 12 | Fault tolerance for external service calls. |
| `featureflags` | 0 | Percentage rollouts, user targeting, and environment overrides. |
| `tracing` | 12 | OpenTelemetry tracing chained to correlation IDs. Opt-in: no spans export until an app calls `NewProvider`. |
| `observability` | 12 | Low-cost runtime counters for HTTP, dispatch, and worker paths. |
| `profiling` | 12 | Environment-gated pprof handler; `httpserver.Config.EnableProfiling` mounts it behind operational auth. |
| `compress` | 12 | Bounded gzip/zstd/deflate codecs and response compression; decode size is capped against decompression bombs. |
| `cache` | 12 | Cache-aside patterns with TTL policies and invalidation. |
| `healthcheck` | 12 | Liveness/Readiness probes for all dependencies. |
| `worker` | 12 | River-based background job handling. |
| `startup` | 1 | Process wiring: `RunWorker`, `StartEngine`, `OpenRuntimeStore`, projection warming, and health and resilience registration. Call it; do not copy it. |
| `transfer` | 1 | Progress-bearing upload/download lifecycle with bookend events. HTTP upload routes are in `httpapi/transferroute`. |
| `projectiongw` | 10 | HTTP and WebSocket gateway for Hermes-backed read paths. |
| `discovergw` | 1 | Public, anonymous read surface over `projectiongw`: one fixed tenant and a mandatory scope allowlist. |
| `bulk` | 0 | Bounded large-payload and resumable multipart operations. |
| `objectstore` | 8 | Object-storage helpers with tenant-scoped key derivation. |
| `intelligence` | 12 | Registry-level signal extraction: keywords, small vectors, and references, through sync or async observers. |
| `money` | 3 | Integer minor-unit financial arithmetic with checked operations. |
| `kernellane` | 12 | OS-kernel I/O lanes with portable fallbacks: reflink and `copy_file_range` copies, hole punching, MPTCP, `SO_REUSEPORT`. |
| `placement` | 1 | Placement of compute bindings across nodes: binding registry, remote execution frames, lane mirrors. |
| `chain` | 0 | Bounded parallel fan-out (`RunParallel`, `RunParallelInto`) with critical-failure checks. |
| `hermes` | 12 | Bounded projection reads with freshness and rebuild contracts. |
| `hermessnapshot` | 7 | Objectstore-backed durable projection snapshots for warm-from-snapshot. |
| `eventlog` | 12 | Postgres outbox for durable facts: append, publish to Redis Streams, maintain, and archive settled rows. |
| `statemachine` | 0 | Replicated state machine lane: pure `Decide`/`Evolve`, atomic state, events, and outbox commit, and replay comparison. |
| `degradation` | 12 | Health monitoring with automatic fallback behaviors. |
| `versioning` | 0 | Header/path/query HTTP API versioning with deprecation support. |
| `resilience` | 12 | Coordinated health, circuit, retry, and degradation across dependencies. |
| `connector` | 4 | Protocol-agnostic outbound API client (HTTP, WebSocket, gRPC, GraphQL drivers) with supervision and SLO checks. |
| `slo` | 4 | SLO thresholds and breach evaluation, used by `connector`. |
| `wsrouting` | 12 | Redis-backed WebSocket routing across server instances. Opt-in: active only after `httpserver` `WithRouter`. |
| `adapter` | 2 | Outbound external service adapters (push, OAuth, messaging, email, SMS). |
| `sampling` | 0 | Mergeable randomized quasi-Monte Carlo estimates with a measured standard error. |
| `scratch` | 12 | Zero-allocation linear bump arena for frame-scoped hot paths. |

NOTE: Native compute dispatch (Rust units over FFI, process pools, and the shared-memory epoch transport) is
`runtime-sdk/go/runtimehost`, with `placement` for multi-node placement. It is not `kernellane`.

## Go SIMD Posture

Go 1.26 includes experimental `simd/archsimd` support behind `GOEXPERIMENT=simd`. Treat this as a measured, architecture-specific optimization lane:

- Do not expose `archsimd` vector types in public APIs.
- Keep scalar Go and Rust/WASM/FFI fallbacks for every SIMD path.
- Use only for bounded, benchmark-proven loops over contiguous numeric or byte data.
- Keep it out of tenant/auth/orchestration code and request handlers unless a benchmark proves the boundary cost is worth it.
- Gate CI/build use explicitly with `GOEXPERIMENT=simd`; ordinary builds must remain portable.

## Frontend & High-Performance

### Transport Layer

Use `@ovasabi/runtime-transport` for all backend communication. It handles binary envelopes, WebSocket routing, and automatic request deduplication.

### UI Primitives (`ui-minimal`)

Check `foundation/ui-minimal` before creating local components. Use `MinimalButton`, `MinimalInput`, `MinimalAppShell`, and related primitives. App-level components should be thin wrappers.

### Runtime SDK (`runtime-sdk`)

The bridge for Rust/WASM execution. It uses a 4KB control-buffer contract for high-performance communication between the JS event loop and the WASM guest.

## Communicative Connections

The Foundation modules are linked through a unified "Nervous System":

1. **Envelopes**: Every message (HTTP, WS, Redis) is wrapped in a `RuntimeEnvelope` (`runtime-transport`).
2. **Resilience Runtime**: The `server-kit/go/resilience` module coordinates health, circuits, and degradation across all backend modules.
3. **WASM Kernel**: `runtime-sdk` provides the 4KB high-speed buffer for JS/Rust communication.
4. **Config Sync**: `config-contracts` ensures frontend and backend use the same validated schema.

## Development Context

| Context | Purpose | Key Commands |
| :--- | :--- | :--- |
| **Core Dev** | Developing the Foundation modules themselves in this repo. | `make test`, `make lint` |
| **Template Dev** | Updating the blueprints in `templates/` and `scaffold.manifest.tsv`. | `make lint-foundation` |
| **Project Dev** | Building a specific app *using* a generated scaffold. | `make dev`, `make foundation-update` |

## Gotchas and Anti-Patterns

1. **Don't ignore context deadlines**: Always pass `ctx` to DB and external calls.
2. **Don't use MutationObserver for business state**: Use Zustand stores.
3. **Don't store secrets in frontend**: Use environment-injected config or secure storage.
4. **Don't skip error wrapping**: Use `errors.Wrap(err, "context")` to preserve stack traces.
5. **Don't put regex escapes in `grep -F` patterns**: `-F` matches backslashes literally, so gates silently never fire. Enforced by `tooling/scripts/check_managed_patches.sh` (CP-38).
6. **Don't add a cache layer without measured layering evidence**: benchmark the existing lane with `b.ReportAllocs`, pin a `testing.AllocsPerRun` budget guard, and prove the new layer is faster before placing it in front (see `docs/database_practices.md`).

## Testing Requirements

- **Unit tests**: ≥95% statement coverage (`go test -cover`) for new/changed production code; legacy modules must improve toward 95% when touched and cannot regress without an approved exception. Enforced by `make check-coverage-ratchet` against per-package floors in `tooling/coverage_baseline.psv`.
- **Integration**: Mandatory for event contracts and critical flows.
- **E2E**: Required for auth guards and core user journeys.

## Coding Practice Rules (CP-*)

`tooling/practice_controls.psv` lists the current coding controls and their enforcement. Key examples follow:

| Rule | Summary |
| ------ | --------- |
| CP-01 | No goto, no uncontrolled recursion |
| CP-02 | All loops/retries must be bounded |
| CP-03 | Functions ≤80 lines, complexity ≤15 |
| CP-04 | Never ignore error returns |
| CP-06 | Minimize mutable shared state |
| CP-10 | Events must be idempotent |
| CP-11 | All behavior needs tests |
| CP-16 | Adaptive concurrency, not fixed throttling |
| CP-18 | Rate limit all ingress APIs |
| CP-20 | Server-side authorization on every object |
| CP-36 | Agent-authored changes must carry evidence |
| CP-37 | Documentation and comments follow ASD-STE100 |
| CP-49 | Scratch arena memory holds no Go pointers; approximate structures never decide auth, limits, routing, or dedup |

Full reference: `docs/foundation/coding_practices.md` in generated apps, or `docs/coding_practices.md` in the foundation source repo.

## File References

For deeper context, read these files (`docs/foundation/` in generated apps, `docs/` in the foundation source repo):

| Topic | File |
| ------- | ------ |
| **Glossary and agent Q&A** | `docs/foundation/foundation_glossary.md` or `docs/foundation_glossary.md` |
| Agent operating contract | `docs/foundation/agent_operating_contract.md` or `docs/agent_operating_contract.md` |
| Practice controls matrix | `docs/foundation/practice_controls.md` or `docs/practice_controls.md` |
| AI and agent threat model | `docs/foundation/ai_threat_model.md` or `docs/ai_threat_model.md` |
| Future practices research | `docs/foundation/future_practices_research.md` or `docs/future_practices_research.md` |
| Projection freshness | `docs/foundation/projection_freshness_contract.md` or `docs/projection_freshness_contract.md` |
| Low-level performance lab | `docs/foundation/performance_lab.md` or `docs/performance_lab.md` |
| Coding rules | `docs/foundation/coding_practices.md` or `docs/coding_practices.md` |
| Database patterns | `docs/foundation/database_practices.md` or `docs/database_practices.md` |
| Redis patterns | `docs/foundation/redis_practices.md` or `docs/redis_practices.md` |
| Frontend resilience (routing, selectors, IndexedDB) | `docs/foundation/frontend_resilience_practices.md` or `docs/frontend_resilience_practices.md` |
| Mesh dispatch (placement across nodes) | `docs/foundation/mesh_dispatch_practices.md` or `docs/mesh_dispatch_practices.md` |
| Migration rules | `docs/foundation/migration_practices.md` or `docs/migration_practices.md` |
| Performance | `docs/foundation/optimization_points.md` or `docs/optimization_points.md` |
| Delivery metrics | `docs/foundation/delivery_metrics_practices.md` or `docs/delivery_metrics_practices.md` |
| Runtime architecture | `docs/foundation/runtime_foundation.md` or `docs/runtime_foundation.md` |
| Foundation guide | `docs/foundation/foundation_guide.md` or `docs/foundation_guide.md` |
| Styling and motion | `docs/foundation/styling_design_practices.md` or `docs/styling_design_practices.md` |
| Animation references | `docs/foundation/references/README.md` or `docs/references/README.md` |
| Transfer lane | `docs/foundation/transfer_lane.md` or `docs/transfer_lane.md` |
| Render surface lane | `docs/foundation/render_surface_lane.md` or `docs/render_surface_lane.md` |
| Adding a Rust performance unit | `docs/foundation/rust_unit_guide.md` or `docs/rust_unit_guide.md` |
| Frontend command registry | `docs/foundation/frontend_command_registry.md` or `docs/frontend_command_registry.md` |
| STE documentation standard | `docs/foundation/ste_documentation_practices.md` or `docs/ste_documentation_practices.md` |
| Reuse catalog and naming lexicon | `docs/reuse_catalog.md` |

## Security Checklist

Before merging any PR, verify:

- [ ] No secrets in code or logs
- [ ] Input validation at all boundaries
- [ ] Authorization checks on target objects (not just routes)
- [ ] Rate limiting on exposed endpoints
- [ ] CORS configured with explicit origins
- [ ] Correlation IDs propagated for audit trails
- [ ] AI/tool/retrieved content treated as untrusted input until validated
- [ ] Agent evidence ledger is present for security, persistence, runtime, or scaffold changes

---
Version: 0.0.1 | Last updated: 2026-07-04
