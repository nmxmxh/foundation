# Edge Architecture Research

Status: research, nothing promoted  
Date: 2026-11-13  
Owner: Platform Architecture

## Purpose

This document records research on four edge roles for Foundation: edge server,
edge compute, edge storage, and mesh network. It answers three questions:

1. Can Foundation do these four roles?
2. Must the capability come from Cloudflare, or from Foundation Core?
3. Can each change be backward compatible and opt-in for current projects?

Scope:

1. The server, compute, storage, and mesh lanes in `server-kit`,
   `runtime-sdk`, `runtime-transport`, and `frontend-kit`.
2. Cloudflare as one optional provider adapter.
3. The compatibility class of each proposed change.

Not in scope: implementation, dependency selection, and scaffold changes. Each
of these needs its own review before work starts.

## How To Use This Document

This is a research ledger entry, not adopted practice. Under the promotion
rules in [future_practices_research.md](future_practices_research.md), a finding
becomes Foundation practice only after it maps to a contract, invariant, test,
benchmark, scaffold default, or review checklist, and its owning document is
updated. Section 9 names the owning document for each proposal.

Read in this order:

1. Section 1 for the verdict.
2. Section 2 for what the repository contains today.
3. Section 5 for the proposals and their compatibility class.
4. Section 6 before you plan work: it lists the changes that are not opt-in.
5. Section 10 for the claims that this research did not verify.

## 1. Verdict

1. **The four roles are possible.** The repository already contains the
   contracts that the roles need. The gaps are specific and bounded.
2. **Foundation must be edge-capable without Cloudflare.** Air-gapped
   deployments ([foundation_distribution.md](foundation_distribution.md)),
   sovereign Linux hosts
   ([foundation_linux_experimental.md](foundation_linux_experimental.md)), and
   native shells ([runtime_native.md](runtime_native.md)) cannot depend on one
   provider.
3. **Cloudflare is an optional adapter.** It must live in templates and
   configuration, never in `server-kit` or `runtime-sdk` runtime code.
4. **Most changes can be additive.** Four changes are not opt-in as first
   proposed. Section 6 gives the correction for each.
5. **This is a program, not one change.** Section 8 gives the order.

## 2. Verified Baseline

Each row was checked in the repository on 2026-11-13.

| Claim | Evidence | Result |
| :--- | :--- | :--- |
| Mirror gossip is coupled to Redis | `server-kit/go/placement/listener.go` takes `rediskit.Client` in `PublishLaneMirrors` and `ListenMirrors` | Confirmed. `rediskit.Client` is an interface, not a struct. |
| Mirror frames are not signed | `MirrorWireVersion = 1` in `server-kit/go/placement/mirror.go`; `ValidateMirrorStats` checks only the latency floor | Confirmed. The decoder refuses every version except 1. |
| Two-choice placement exists only in Rust | `decide_power_of_two` in `ovrt-dispatch/src/decide.rs`; no match in `runtime-sdk/go/runtimehost` | Confirmed. |
| Object storage uses AWS SDK v1 | `github.com/aws/aws-sdk-go v1.55.7`; `S3ForcePathStyle` is fixed in two places in `object_store.go` | Confirmed. |
| The offline queue is not durable | `const entries: OfflineQueueEntry[] = []` in `runtime-transport/ts/src/offlineQueue.ts` | Confirmed. The queue already removes credentials before it stores an entry. |
| Only PostgreSQL implements `RuntimeStore` | `server-kit/go/database/postgres.go` | Confirmed. |
| The Go host has no WASM pool | Only `NewFFIPool` and `NewProcessPool` exist in `runtimehost` | Confirmed. `wasmtime` is an optional feature of `ovrt-wasm-host`. |
| No edge profile gate exists | No edge entry in `templates/scaffold.manifest.tsv` | Confirmed. The gate must be built before any edge template. |
| Raw SQL use outside `database` | `database.DBTX` and `database.Tx` appear in `eventlog` (3 files) and `hermes` (1 file) | Measured. The count is small inside `server-kit`. Project code was not measured. |

The mesh practice document already names the signing gap. See item 5 in
[mesh_dispatch_practices.md](mesh_dispatch_practices.md): attribution "belongs
to the transport lane".

## 3. Environment Limits

Four environments run Foundation code at the edge. Their limits decide the
design.

| Environment | Limits that matter |
| :--- | :--- |
| Provider isolate (Cloudflare Worker) | Small memory ceiling, one thread, no `SharedArrayBuffer`, no GPU. |
| WASM sandbox on a server (`wasmtime`) | Fuel, memory limit, and deadline are set by the host. No direct I/O. |
| Native server or edge host (Go and Rust) | Full cores, FFI, shared memory, native GPU. |
| Device (browser, Tauri shell, Linux board) | `SharedArrayBuffer` needs cross-origin isolation. No inbound ports. Storage can be evicted. |

NOTE: The source proposal gave exact provider figures. This research did not
verify them. Section 10 lists them.

## 4. Design Rules

### 4.1 One unit, several execution classes

The ABI already isolates time and randomness behind host imports. A unit is
therefore deterministic at the ABI boundary. The environments differ only in
memory topology and concurrency. A unit must declare the classes that it can
run in. The planner must refuse a placement that the unit did not declare.

### 4.2 Placement must stay hierarchical

The dispatch table holds 32 lanes by design. A global mesh has more nodes than
that. The Seed, Hub, and Edge hierarchy in
[mesh_dispatch_practices.md](mesh_dispatch_practices.md) is therefore required,
not optional. An edge node holds its local lanes and a small number of hubs.

Mirror data on a wide-area link is stale for tens to hundreds of milliseconds.
A deterministic minimum then sends every router to the same lane. Two-choice
selection bounds this effect. The Rust crate already proves it in the test
`power_of_two_prevents_stale_snapshot_herding`.

### 4.3 Storage is classified by merge algebra

PostgreSQL stays the durable system of record. An offline cache cannot
authorize a server mutation. Edge storage therefore has four classes:

| Class | Contract | Edge behavior |
| :--- | :--- | :--- |
| Immutable content | Addressed by hash; the reader verifies it | Cache anywhere. |
| Read projection | Monotonic prefix with a watermark | Serve bounded-stale reads. See [projection_freshness_contract.md](projection_freshness_contract.md). |
| Authoritative write | Linearizable, one owner | Queue the command at the edge. Apply it at the origin only. |
| Commuting state | Associative, commutative, idempotent merge | Merge at the edge. Prove the laws with `contracttest.AssertACILaws`. |

### 4.4 Servers and devices need different networks

A browser or mobile shell cannot open a tunnel interface or reach an internal
bus. It needs WebTransport, WebSocket, or a peer data channel. A server or
gateway needs outbound-only links and store-and-forward delivery. One overlay
cannot serve both groups.

## 5. Proposals

Compatibility classes:

- **Additive**: new API or file. Current behavior does not change.
- **Additive with condition**: additive only if the stated condition holds.
- **Default change**: every project gets the change. It is not opt-in.

| ID | Proposal | Class | Invariant | Evidence gate | Fallback |
| :--- | :--- | :--- | :--- | :--- | :--- |
| E1 | Go `DecidePowerOfTwo` | Additive | Same lane as Rust for the same inputs | Golden vectors shared with Rust; 0 allocations | `Decide` stays the default. |
| E2 | `MirrorTransport` interface | Additive with condition | Frames are unchanged | Current tests pass with no caller edit | Keep the current function signatures as wrappers. |
| E3 | Signed mirror frames | Additive with condition | A node writes only its own rows | Rejection tests; mixed-version fleet test | Version 1 stays the publish default. |
| E4 | Object storage SDK v2 | Default change | Keys, presigned URLs, and error classes do not change | Parity suite against MinIO before and after | Path style stays the default when not configured. |
| E5 | Durable offline queue | Additive | No credential is stored; drain is idempotent | Reload test; token leak test | In-memory queue stays the default. |
| E6 | SQLite `StateStore` | Additive | Same contract tests as PostgreSQL | Shared store contract suite | PostgreSQL stays the only default. |
| E7 | WASM pool in `runtimehost` | Additive | Fuel, memory, and deadline limits hold | Negative tests for each limit | Build tag; process pool otherwise. |
| E8 | WebTransport ingress | Additive | Same registry dispatch and auth lifecycle | Transport ladder check | WebSocket, then HTTP. |
| E9 | Projection edge relay | Additive | Watermark never moves backward | Fan-out benchmark; origin-loss test | Clients connect to the origin. |
| E10 | Bus over a store-and-forward broker | Additive | Metadata and correlation survive | Bus contract tests | Redis bus stays the default. |
| E11 | Unit class bits and planner localities | Additive with condition | Current bit values do not change | Binding drift check | Unknown class is refused. |
| E12 | Cloudflare template profile | Additive | No provider import in Core | Local provider harness | Portable edge node. |
| E13 | Peer QUIC and chunk striping | Additive | Chunk hash is verified before use | Loss and dedup tests | Current race rung. |

## 6. Changes That Are Not Opt-In As First Proposed

### 6.1 Dependencies reach every project

If `server-kit/go/go.mod` gains QUIC, broker, and SQLite libraries, every
vendored project receives them. A runtime flag does not change the dependency
graph. Each of E6, E8, and E10 must be a separate Go module. The
`check-server-kit-module-parity` gate must then learn the new modules.

### 6.2 Signed frames break a mixed fleet

The decoder refuses every version except 1. A node that publishes version 2
is ignored by every current node. The safe order is:

1. Release a decoder that accepts versions 1 and 2. Continue to publish 1.
2. Make version 2 publishing an explicit setting for each node.
3. Refuse unsigned frames only on transports that are configured as untrusted.

### 6.3 The object storage migration changes every project

E4 replaces the client for all callers. It cannot be opt-in. The compatibility
duty is in the evidence, not in a flag. Path style must stay enabled when the
configuration does not set it.

### 6.4 SQLite at the edge is a replica, not a second origin

Code that uses `database.DBTX` sends PostgreSQL dialect SQL. That code does
not run on SQLite. Inside `server-kit` the count is small (section 2). Project
code can contain more. The edge node must therefore have a bounded role:

1. It serves read projections through the `StateStore` methods.
2. It queues commands for the origin.
3. It does not run domain services that write through raw SQL.

NOTE: The first review said that the River queue supports only PostgreSQL.
Foundation pins River v0.44.1 with the `riverpgxv5` driver only. River can
have a SQLite driver at that version, but this research did not confirm it.
Treat workers at the edge as not supported until that check is done.

## 7. Design Corrections

### 7.1 Durable Object hibernation and upstream streams conflict

The source proposal has one Durable Object that both hibernates and holds a
stream to the origin. An object with an open outbound connection probably
cannot hibernate. If that is true, the two goals conflict. The correction: the
origin sends deltas to the object by request, and the object holds no upstream
stream. This claim was not verified against provider documentation.

### 7.2 A relay widens the projection trust boundary

WARNING: The projection read path authorizes by tenant only, and broadcast is
the default. A relay at an edge site holds full tenant scopes outside the
origin. A relayed scope must require audience-partitioned policies in strict
mode. Do not relay a scope that uses the broadcast default.

### 7.3 The durable queue needs an explicit hydration contract

`createOfflineQueue` is synchronous. Durable storage is asynchronous. E5 must
define when the queue is ready and what `enqueue` does before that point. A
silent drop before hydration is a data-loss defect.

### 7.4 The scope is larger than the need

E13 and the provider container, tunnel, and relay pieces have no current
project that needs them. Defer them until a project asks.

## 8. Recommended Order

| Phase | Proposals | Reason |
| :--- | :--- | :--- |
| 1 | E1, E2, E5, E4 configuration fields | Small, additive, and each closes a verified gap. |
| 2 | E3 step 1, E4 client migration | Default changes. Do them alone, with parity evidence. |
| 3 | E9, E6 | First real edge node: relay and local replica. |
| 4 | E10, E3 steps 2 and 3 | Wide-area bus and untrusted transports. |
| 5 | E12 minimum: object storage, ingress worker, socket concentrator | First provider adapter. |
| 6 | E7, E8, E11 | Compute and transport expansion. |
| Deferred | E13, provider containers, tunnel, relay credentials | No current need. |

Formal work: the placement specification must cover two-choice selection and
signed attribution before phase 4. An outbox specification must cover queue
idempotency and watermark convergence before phase 3 ends. See
[tla_architecture_practices.md](tla_architecture_practices.md).

## 9. Owning Documents

| Proposal | Owning document on promotion |
| :--- | :--- |
| E1, E2, E3, E11 | [mesh_dispatch_practices.md](mesh_dispatch_practices.md) |
| E4, E6 | [database_practices.md](database_practices.md) and the object storage section of [foundation_guide.md](foundation_guide.md) |
| E5 | [frontend_resilience_practices.md](frontend_resilience_practices.md) |
| E7 | [runtime_foundation.md](runtime_foundation.md) |
| E8 | [websocket_scaling.md](websocket_scaling.md) |
| E9 | [projection_freshness_contract.md](projection_freshness_contract.md) |
| E10 | [redis_practices.md](redis_practices.md) |
| E12 | [foundation_distribution.md](foundation_distribution.md) |

## 10. Not Verified

This research did not verify these claims. Verify each one against a primary
source before it supports a decision.

1. Every provider figure in the source proposal: memory ceilings, connection
   counts, storage sizes, cold-start times, and release dates.
2. Durable Object hibernation behavior with outbound connections (section 7.1).
3. WebTransport support on each browser and WebView that Foundation targets.
4. SQLite driver support in River v0.44.1, the version that Foundation pins.
5. The amount of raw SQL in generated projects.
6. The benchmark figures that the source proposal quoted for placement.
7. License and supply-chain status of each proposed dependency.

## 11. Open Decisions

| Decision | Recommendation |
| :--- | :--- |
| Wide-area bus | Broker with leaf nodes for servers first. Peer QUIC for devices later. |
| SQLite driver for Go | A driver without CGO. Select it by the cross-compile and license review. |
| Browser storage | Durable queue on IndexedDB first. Gate SQLite on OPFS behind a bundle-size budget. |
| First provider scope | Object storage, ingress worker, and socket concentrator only. |
| Formal gates | Required for phases 3 and 4, as section 8 states. |
