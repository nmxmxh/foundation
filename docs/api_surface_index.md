# Foundation Public API Surface Index

Status: v1.0
Date: 2026-11-18
Owner: Platform Architecture

Use this index to find public Foundation imports during routine product work.
Vendored files under `foundation/` stay hidden from routine search by design.
Open specialist documents only when a task escalates to a Tier 1 or low-level lane.

---

## Tier A: Everyday Product Go Packages

Import prefix: `github.com/nmxmxh/ovasabi_foundation/server-kit/go/<pkg>`

| Package | Purpose | Primary Entrypoints |
| :--- | :--- | :--- |
| `auth` | JWT issue and validation | `auth.JWTManager`, `auth.NewJWTManager`, `auth.ParseBearerToken` |
| `security` | Verified tenant and principal extraction, capability masks | `security.GetOrganizationIDFromContext`, `security.GetUserIDFromContext`, `security.CapabilityMaskFor` |
| `bootstrap` | Typed protobuf handler registration | `bootstrap.ProtoHandler`, `bootstrap.TypedServiceHandlers`, `bootstrap.ServiceHandlers` |
| `contracttest` | Event lifecycle contract verification | `contracttest.NewLifecycleRecorder`, `contracttest.VerifyCommandLifecycle` |
| `database` | PostgreSQL executors and atomic transactions | `database.DBTX`, `database.QueryOne`, `database.QueryAll`, `database.ExecCommand`, `database.ExecRowsAffected`, `database.AtomicLane`, `database.StateStore` |
| `domainerr` | Typed domain errors with HTTP mapping | `domainerr.New`, `domainerr.NotFound`, `domainerr.Conflict`, `domainerr.Forbidden` |
| `errors` | Categorized Foundation error taxonomy | `errors.New`, `errors.Wrap`, `errors.CodeValidation`, `errors.CodeNotFound` |
| `events` | Domain event bus and envelopes | `events.Envelope`, `events.Bus`, `events.NewRedisBus`, `graceful.EventEmitter` |
| `httpapi` | Declarative HTTP route definitions | `httpapi.MakeEventRoute`, `httpapi.RoutesFromHandlerMap` |
| `logger` | Redacting context-aware logger | `logger.Logger`, `logger.Install`, `logger.RuntimeConfig` |
| `metadata` | Correlation, tenant, and request context | `httpapi.WithCorrelationMetadata`, `metadata.FromContext`, `metadata.IntoContext` |
| `money` | Checked minor-unit financial arithmetic (Tier 1) | `money.Money`, `money.Add`, `money.Sub`, `money.Allocate` |
| `policy` | Object-level authorization rules (Tier 1) | `policy.Evaluate`, `policy.Request` |
| `projectiongw` | Hermes projection audience and HTTP gateway | `projectiongw.AudienceConfig`, `projectiongw.AudiencePolicy`, `projectiongw.AudiencePerRecord`, `projectiongw.AudienceTenant` |
| `redis` | Pool-configured Redis client and ranked windows | `redis.ConnectWithOptions`, `redis.BumpRanked`, `redis.TrimRankedWindow`, `redis.Field` |
| `registry` | Route catalogue and handler dispatch | `registry.HTTPRoute`, `registry.ServiceRegistry`, `registry.New`, `registry.ErrDuplicateEventType` |
| `worker` | River job engine and bounded contexts | `worker.Job`, `worker.DetachedContextWithTimeout` |

---

## Tier B: Specialist And Infrastructure Go Packages

All other vendored packages in `server-kit/go/` belong to infrastructure wiring or specialist lanes.
Consult [Foundation Glossary](foundation_glossary.md) before importing any package below:

- **HTTP, gRPC, and API surface**: `apidocs`, `compress`, `discovergw`, `graceful`, `grpcsvc`, `httpserver`, `protoapi`, `security`, `versioning`, `wsmetrics`, `wsrouting`
- **Projections and event evidence**: `eventlog`, `extension`, `hermes`, `hermessnapshot`
- **Resilience, scheduling, and delivery**: `adapter`, `bulk`, `cache`, `chain`, `circuitbreaker`, `connector`, `degradation`, `featureflags`, `healthcheck`, `objectstore`, `resilience`, `retry`, `scaling`, `startup`, `transfer`
- **Observability, testing, and profiling**: `appbench`, `chaos`, `dst`, `intelligence`, `metrics`, `observability`, `profiling`, `slo`, `tracing`
- **Compute, memory, and placement (Tier 1)**: `placement`, `sampling`, `scratch`, `vectorstr`. Native compute dispatch is `runtime-sdk/go/runtimehost`.
- **OS-kernel I/O lanes**: `kernellane` (file clone and copy, hole punching, MPTCP, `SO_REUSEPORT`)

---

## Frontend And Native TypeScript Packages

Consume Foundation TypeScript modules only through these package names.
Never import paths inside `foundation/*/ts/src`.

| Package | Scope | Primary Entrypoints |
| :--- | :--- | :--- |
| `@ovasabi/runtime-transport` | Commands, envelopes, HTTP/WS transport, projection status | `createAppRuntime`, `createCommandBus`, `createRouteRegistry`, `createEnvelope`, `createHTTPTransport`, `type RuntimeRoute`, `type RuntimeEnvelope`, `type ProjectionTransportStatus` |
| `@ovasabi/frontend-kit` | Timestamps, IndexedDB, stores, transfer progress, lazy routes | `chunkGate`, `indexedDBStorage`, `lazyPage`, `metadata`, `mountRoot`, `projectionWorkerPipeline`, `runtimeExternalStore`, `storeHandles`, `timestamp`, `transferProgress`, `wasmManifest` |
| `@ovasabi/ui-minimal` | Structural React UI primitives, theme, motion | `MinimalButton`, `MinimalInput`, `MinimalAppShell`, `motion`, `presence`, `timeline`, `interactions`, `theme`, `variantRules` |
| `@ovasabi/ui-minimal/tokens` | Runtime-free semantic design tokens | Design token exports for static CSS and Linaria styles |
| `@ovasabi/runtime-browser` | Specialist browser WASM, SAB, and WebGPU lane (Tier 1) | `createUiQuality`, `GpuFramePacer`, `GpuComputeScheduler`, `SabBitmaskQueue`, `renderSurface`, `frameClock`, `lanePlanner`, `arena`, `webgpuHost`, `pulse/pulseManager` |
| `@ovasabi/runtime-native` | Specialist Tauri native bridge and GPU handles (Tier 1) | `NATIVE_DISPATCH_COMMAND`, `NATIVE_CAPABILITIES_COMMAND`, `NativeRuntimeCapabilities`, `nativeGpu` |

---

## Shared Protobuf Contracts

Shared schemas are synced directly into the project tree under `api/protos/foundation/v1/`:

- `api/protos/foundation/v1/metadata.proto` — `foundation.v1.Metadata` and `foundation.v1.GlobalContext`
- `api/protos/foundation/v1/envelope.proto` — `foundation.v1.RuntimeEnvelope`
- `api/protos/foundation/v1/projection.proto` — `foundation.v1.RecordMutationBatch`
- `api/protos/foundation/v1/types.proto` — Shared pagination, money, location, audit, and policy types

Never define app-local `common/v1` protobuf packages for these shared types.

---

## Escape Hatch: Inspecting `foundation/` Directly

Routine feature work should not require reading vendored files inside `foundation/`.
When you debug a Foundation defect or plan an upstream contribution:

1. Open the specific file by exact path, or run `rg --no-ignore-dot <pattern> foundation/`.
2. Report or fix the change upstream in Foundation Core; never patch vendored `foundation/` files permanently inside an application.
