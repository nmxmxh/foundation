# Quantum-Mimetic State Engine Research

Status: research, with two parts implemented (see Implementation Review)
Date: 2026-11-29, reviewed 2026-11-30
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
- Hermes node-local record read: ~0.2 µs (`BenchmarkHermesGetRecordCopied`, 204 ns)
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

1. **Horizontal Throughput**: Workers execute independent trajectories in `runtimehost` Rust/WASM and SIMD lanes, which divides the elapsed time by at most `P` on `P` nodes.
2. **Exact Distributed Variance**: `server-kit/go/hermes/columnar_moments.go` provides the `(count, mean, M2)` monoid to merge means and variances across nodes without catastrophic cancellation.
3. **Anytime Estimation**: Causal-horizon reads return live partial distributions as node results arrive within the latency budget.

### Addressing the Statistical Error Bottleneck

Classical random sampling converges at `O(1 / sqrt(N))` statistical error.
`server-kit/go/sampling` supplies the first and third rows. The other rows stay proposals:

| Technique | Mechanism | Foundation Fit |
| :--- | :--- | :--- |
| Quasi-Monte Carlo | Randomly shifted Halton points (`sampling`) | Assign contiguous blocks per `placement` node; strides can lose the low discrepancy |
| Stratified Sampling | Disjoint domain partitions | One stratum per node; merge weighted means. A pooled `M2` overstates the error |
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
Fast readers use the complete replicates immediately and refine the estimate as slower nodes report.
A partial replicate must not count: if slow points have different values, the early mean is biased.

## Implementation Review

An adversarial review on 2026-11-30 tested each part for need, correctness, and cost.
The quantum words are a metaphor. Each part below is judged by its classical mechanism.

| Part | Classical mechanism | Decision | Evidence |
| :--- | :--- | :--- | :--- |
| Causal horizon | Bounded wait for a version, then the local prior | **Implemented**: `hermes.Store.GetRecordWithin` | 2.5 ns for each publish with no reader; `horizon_test.go` |
| Monte Carlo variance reduction | Randomized quasi-Monte Carlo with replicate errors | **Implemented**: `server-kit/go/sampling` | 31x lower RMS error at 16,384 evaluations in 5 dimensions |
| Monoid merging | `(count, mean, M2)` | Already present | `columnar_moments.go` |
| Lazy state collapse | Merge on read | **Deferred** | See below |
| Atomic epoch entanglement | First writer wins with a 64-bit CAS | **Rejected** | See below |
| Interference routing | Signed leaky sum with a threshold | **Rejected** | See below |
| Read observer feedback | Sampled read counters | **Deferred** | No consumer needs it before lazy collapse |

### Causal horizon: what changed from the proposal

A `Fence` epoch cannot cross nodes. Each process counts its own epochs, so epoch 40 on node A says nothing about node B.
The implementation waits for a source version of one record instead. A tombstone with that version also satisfies the read.
It bounds the budget to 5 seconds and the readers to 1,024 for each projection.

### Lazy state collapse: why it waits

- An eager apply costs 3.1 to 4.0 µs for each record (64-record batches, two indexes). A group-committed Postgres write costs about 30 µs. So the ceiling is about 12% of one core at 30,000 writes/s, and only for a scope that nobody reads.
- `projectiongw` pushes each applied batch to its subscribers. A subscribed scope has an observer on each write, so it cannot defer.
- `MaxRecords`, the tombstone order, the watermark fence, and the range indexes are all decided at apply time. A delta ring would need a second copy of each rule.
- A batch that writes one record 64 times costs 197 µs. A batch with 64 different records costs 257 µs. Superseded writes in one batch are therefore the waste that is worth removing first.

Reopen this part when a profile shows apply cost above 10% of CPU for scopes with no subscriber.

### Atomic epoch entanglement: why it is rejected

- `epochExchange` has one writer for each epoch slot. A CAS has nothing to arbitrate, and a plain atomic store is correct.
- The pair needs an 8-byte aligned slot in the generated control-buffer layout. That changes a cross-language contract with no reader.
- A `uint32` epoch wraps, so a delayed CAS could pin an old basis (the ABA problem). A safe version needs a wider word.

### Interference routing: why it is rejected

- `sparseRelevanceVector` only adds positive weights. No two signals can have a negative dot product, so nothing can cancel.
- No producer sets a phase. Destructive interference would need a sign that the platform does not have.
- Payload text selects the vector. If a sign existed, a client could send opposite text to suppress the signals of another client.
- The same goal, fewer optional workers, is met by a bounded queue and deduplication on the event key.

### Statistical corrections

1. A quasi-Monte Carlo point set has no useful `M2`. Its points are not independent. `sampling` runs at least 8 independent shifts, and takes the error from the replicate means.
2. A strided split can destroy the low discrepancy. `sampling` gives contiguous blocks, and any node can repeat a block and get the same bits.
3. An anytime estimate is unbiased only if the stop time does not depend on the estimate. `sampling` drops an incomplete replicate as a whole.
4. Adaptive importance sampling reuses the data that chose the proposal. Keep a separate pilot run for the weights.

## Open Research Questions

1. Should `ApplyBatch` drop superseded upserts of one record inside a batch, with each source ID still recorded?
2. Should multi-hypothesis superpositions use lightweight Go structs in `hermes` or a Cap'n Proto descriptor in `runtime-sdk`?
3. Which fleet app first needs a large estimate, and can it hold the `sampling` limit of 12 dimensions?
