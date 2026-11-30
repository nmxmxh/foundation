# Quantum-Mimetic State Engine Research

Status: research
Date: 2026-11-29
Owner: Platform Architecture

## Purpose

This document defines an observer-relative runtime thesis for Foundation.
It maps information propagation, lazy state resolution, and causal horizons onto existing Foundation primitives.
It does not simulate quantum hardware or qubits.

> [!NOTE]
> This document is a research baseline.
> Adopted changes must move into the owning practice documents with benchmark and test evidence.

## Core Thesis

Classical distributed systems compute and serialize state eagerly on every write.
That model wastes compute on state transitions that no consumer ever queries.

A quantum-mimetic state engine keeps committed causal deltas uncollapsed until an observer queries them.
The query supplies a projection schema within an explicit latency horizon.
Durable truth remains classical, while operational reads resolve state on demand.

```mermaid
flowchart LR
    W["Committed Deltas (eventlog / ApplyEnvelope)"] --> R["Bounded Delta Ring (hermes)"]
    R -->|"Query + Projection Lens"| C["Lazy Collapse (ColumnarTable)"]
    C -->|"Non-blocking ReadObserver"| O["Observer Feedback (cache weight / routing)"]
    S["Intelligence Signals"] -->|"Phase-weighted Vector Sum"| I["InterferenceAccumulator"]
    I -->|"Amplitude >= Threshold"| T["Commit Terminal Event"]
    I -->|"Amplitude < Threshold"| D["Destructive Cancel (Drop)"]
```

## Regime Boundary

> [!WARNING]
> Hermes projections must never replace Postgres for writes, authentication, money math, or uniqueness checks.
> Those paths must use `postgres_required` mode as defined in `docs/hermes_hotplane.md`.

Foundation separates the runtime into two strict regimes:

| Regime | Responsibility | Existing Modules |
| :--- | :--- | :--- |
| Classical Durable | Command truth, ledger math, idempotency, outbox | `database`, `eventlog`, `money`, `security` |
| Quantum-Mimetic | Lazy reads, atomic epoch slots, horizon fences, signal interference | `hermes`, `runtimehost`, `intelligence`, `placement` |

### Mandatory RSM Safety Invariants

Three invariants keep the operational regime from breaking replicated state machine (RSM) determinism:

1. **Read-Only Lazy Projections**: Lazy projections must never feed back into the command path. Command processors and side-effecting workers must read `postgres_required` state or the committed `eventlog`.
2. **Hot-Path Cache Only**: The bounded delta ring is a cache, not a source of truth. Slow observers that lag past ring capacity must fall back to Postgres and `eventlog` via `HermesFallbackRefinement`.
3. **Non-Authoritative Interference**: Lossy signal cancellation applies only to non-durable `intelligence` telemetry, routing, or prioritization. Durable commands must append to `eventlog` before any filtering runs.

## Four Architectural Pillars

### 1. Lazy State Collapse and Observer Feedback

Today, `server-kit/go/hermes` applies committed mutations eagerly through `Store.ApplyEnvelope` and notifies `AppliedBatchObserver`.
Meanwhile, `columnar.go` already projects caller-selected field subsets at read time via `GetColumnarBatch` and `GetColumnarView`.

A lazy projection mode extends this pattern:

1. Store committed, unprojected deltas in a bounded per-scope ring buffer (`HermesBoundedMemory`) as a hot-path cache.
2. Collapse only the fields that a caller lens requests during a read.
3. Fall back to Postgres and `eventlog` (`HermesFallbackRefinement`) if the delta ring evicts history before a slow reader observes it.
4. Emit a non-blocking observation event (`requested` then `observed`) via a buffered `ReadObserver` channel.

> [!CAUTION]
> Read-side observation must stay off the critical read goroutine, similar to `ScopeSignal`.
> Blocking on telemetry or feedback channels will regress the node-local read budget.

### 2. Atomic Epoch Entanglement in Shared Memory

`runtime-sdk/go/runtimehost/epoch_exchange_unix.go` already synchronizes Go hosts and Rust/WASM workers over `sharedMemorySegment`.
It uses monotonic 4-byte atomic epochs (`publishEpoch` and `observeEpoch`) without pipe reads or writes during an exchange.

To model correlated collapse without message passing:

1. Pack `(epoch uint32, basis uint32)` into one 64-bit atomic word in shared memory.
2. When two modules map the same region, either module can execute `CompareAndSwapUint64` first.
3. The winning write pins the committed basis for the other module on its next atomic load.

> [!NOTE]
> Shared-memory atomic CAS is strictly node-local across co-located Go and Rust/WASM processes.
> Cross-node correlation still runs through `eventlog`, Redis Streams, and `placement` mirrors.

### 3. Performance Planes as Causal Horizons

Foundation benchmarks in `docs/foundation_benchmarks.md` separate work into distinct latency planes:

- Scratch control plane: ~2.6 ns
- Route maplet lookup: ~15 ns
- Hermes node-local read: ~20-30 µs
- Network and Postgres boundaries: millisecond scale

A `CausalHorizon` policy attaches a `PlaneBudget` and local causal lineage to `hermes` `Fence` checks.
When a remote transition falls outside the reader latency budget, the reader does not block on a global lock.
Instead, it returns the local prior (`stale_while_revalidate`) and updates as the causal wave front arrives.

### 4. Interference Patterns in Stream Routing

`server-kit/go/intelligence/intelligence.go` extracts `Signal` structs with `Relevance []float32` vectors (`DefaultVectorDims` = 64).
`AsyncObserver` forwards each signal through a bounded channel.

An `InterferenceAccumulator` adds a phase-weighted vector accumulator before downstream worker dispatch:

1. Project each incoming `Signal.Relevance` vector scaled by `cos(phase)` into the scope accumulator.
2. Opposing signals cancel out (destructive interference) and drop before spawning optional hint workers.
3. Aligned signals amplify past `CommitThreshold` (constructive interference) and emit a terminal signal event.

> [!WARNING]
> `InterferenceAccumulator` applies only to non-authoritative `intelligence` hints, routing, and prioritization.
> Never drop or cancel a command that can cause a durable business side effect.

## Network-Computer Monte Carlo and Variance Reduction

Foundation operates as a network computer across `server-kit/go/placement` and `docs/mesh_dispatch_practices.md`.
A seed, hub, and edge topology mirrors compute lanes (`compute:lane:v1`) across nodes without blocking hot paths.

This topology supports large-scale classical and quantum-mimetic Monte Carlo workloads:

1. **Horizontal Throughput**: Workers execute independent trajectories in `runtimehost` Rust/WASM and SIMD lanes, scaling throughput as `N / P` across `P` nodes.
2. **Exact Distributed Variance**: `server-kit/go/hermes/columnar_moments.go` provides the `(count, mean, M2)` monoid to merge means and variances across nodes without catastrophic cancellation.
3. **Anytime Estimation**: Causal-horizon reads return live partial distributions as node results arrive within the latency budget.

### Addressing the Statistical Error Bottleneck

Classical random sampling converges at `O(1 / sqrt(N))` statistical error.
Foundation does not yet include dedicated sampling or variance-reduction packages.
To reduce error faster than brute-force sampling, future prototypes should add four primitives:

| Technique | Mechanism | Foundation Fit |
| :--- | :--- | :--- |
| Quasi-Monte Carlo | Scrambled Sobol or Halton sequences | Assign disjoint sequence strides per `placement` node |
| Stratified Sampling | Disjoint domain partitions | One stratum per node; merge `(count, mean, M2)` at hubs |
| Antithetic Variates | Evaluate `(U, 1 - U)` pairs together | Compute inside each `runtimehost` batch with zero extra wire traffic |
| Adaptive Importance | Steer samples toward high-variance regions | Use `ReadObserver` plus `M2` per stratum as the feedback signal |
| Multilevel Monte Carlo | Telescope coarse and fine trajectories | Map fidelity levels directly to Foundation latency planes |

## Single Parallel Computer Model

When distributed processes act as one parallel computer, every node operates like a core in a single machine.
Processes are separated by latency planes rather than synchronous RPC barriers.

### Unified Memory Hierarchy

| Tier | Latency Plane | Foundation Mechanism | Role |
| :--- | :--- | :--- | :--- |
| L1 Host | Nanosecond | `sharedMemorySegment`, atomic epochs | Zero-copy Go and Rust/WASM coordination |
| L2 Node | Microsecond | `hermes` `ColumnarTable` | Local read projections and monoid state |
| NUMA Mesh | Millisecond | `placement`, `compute:lane:v1` | Local-memory routing via `decide_power_of_two` |
| Durable Store | Multi-millisecond | Postgres, `eventlog`, `objectstore` | Anchored truth and replayable outbox |

### Monoid Merging Over Data Shipping

A parallel computer does not ship raw event logs to a central server for aggregation.
Each node reduces its local slice into fixed-size associative monoids, such as `(count, mean, M2)` in `columnar_moments.go`.
Hubs merge those summaries in constant space, so adding nodes scales throughput without saturating network links.

### Straggler Immunity and Edge Participation

Synchronous barriers stall every fast node when one slow node lags.
With `CausalHorizon` fences, edge and browser WebAssembly nodes contribute local compute within their latency budget.
Fast readers collapse the available wave front immediately and refine estimates as slower nodes report.

## Open Research Questions

1. Should lazy Hermes collapse run as an opt-in partition policy alongside eager `ApplyEnvelope`?
2. Should multi-hypothesis superpositions use lightweight Go structs in `hermes` or a Cap'n Proto descriptor in `runtime-sdk`?
3. Which benchmark workload best proves lazy-collapse savings under asymmetric write-to-read ratios?
