# Hermes Read Mode Contract

Status: **stable v1.0** — read modes are finalized and backward-compatible.
App teams may build fenced read paths against this contract.
Date: 2026-06-08
Owner: Platform Architecture

Related: [`hermes_hotplane.md`](hermes_hotplane.md),
[`projection_freshness_contract.md`](projection_freshness_contract.md)

---

## Overview

Hermes exposes four read modes for every projection call. These modes control
how staleness, watermark fences, and Postgres fallback interact. They are now
**stable** and backward-compatible. A fifth mode (`optimistic`) is reserved for
future use and must not be used in product code until promoted.

Changing the behavior of any stable mode is a **breaking contract change**
requiring a version bump in `hermes_hotplane.md` and an ADR.

---

## Mode Reference

### `fenced`

> "Give me a read that has definitely seen at least this watermark."

**Behavior:**

- The caller supplies a minimum source watermark, event ID, revision, or
  `updated_at` fence value.
- Hermes checks the partition's current `source_watermark` against the fence.
- If the partition is behind the fence, Hermes waits up to a short bounded
  timeout (default: 50ms, configurable via `HermesReadFenceTimeoutMs`).
- If the fence is not satisfied within the timeout, Hermes falls back to
  Postgres and emits `hermes.read.fallback` metric with reason `fence_timeout`.
- If Hermes is `degraded` or `fallback`, the call goes directly to Postgres.

**Use when:** The caller just wrote a record and wants to read it back (read-your-write), or a downstream consumer needs to confirm a specific event has been projected.

**Not for:** Unauthenticated reads, bulk analytics, or any path where the
fence value comes from client-supplied input without server-side validation.

**Tenant rule:** The fence is always scoped to the calling tenant's partition.
Cross-tenant fence comparisons are rejected with `ErrInvalidScope`.

**Invariant:** `HermesFenceSatisfied` — fenced reads only answer when the
partition has reached or exceeded the required source watermark.

---

### `live`

> "Give me the current projection with metadata so the caller can reason about freshness."

**Behavior:**

- Returns the current node-local snapshot for the tenant/domain/collection scope.
- Response includes `epoch`, `source_watermark`, and `fresh_at` fields.
- No wait, no fence check.
- If the partition is `cold` or `rebuilding`, returns `ErrProjectionBusy` with
  a retry hint — callers must handle this gracefully and not treat it as
  data corruption.
- If the partition is `degraded` or `fallback`, reads are served from Postgres.

**Use when:** Dashboard panels, WebSocket fanout, and operational views where
the caller understands it may see data up to `freshness_budget` seconds old and
includes the `source_watermark` in the response for the consumer to evaluate.

**Not for:** Authorization decisions, balance reads, uniqueness checks, or any
read where staleness could produce an incorrect business outcome.

**Invariant:** `HermesEpochMonotonic` — the epoch returned is always ≥ any
prior epoch returned for the same partition.

---

### Bounded wait for a known version (`GetRecordWithin`)

Use `Store.GetRecordWithin` for read-your-writes on a replica. The writer returns the source version, and the reader passes it with a budget.

- The read returns at once when the record or its tombstone has that version.
- Otherwise it waits for the next publish, at most the budget, and at most 5 seconds.
- After the budget it returns the local prior with `Stale` set. It does not read Postgres.
- A projection admits 1,024 waiting readers. The next reader gets the prior at once.
- A publish with no waiting reader costs 2.5 ns and no allocation.

> [!WARNING]
> A `Fence` epoch is a counter of one process. Do not send it to another node. Use a source version there.
> Writes, authorization, and money must read Postgres.

### `stale_while_revalidate`

> "Serve the current local snapshot immediately; schedule a refresh in the background if it is getting old."

**Behavior:**

- Returns the current local snapshot immediately without blocking.
- If `fresh_at` is more than `staleness_budget_ms` milliseconds ago, Hermes
  schedules a background refresh of the partition from the source stream.
- Callers receive the stale data without error; the response includes
  `stale: true` and `fresh_at` so the caller can display a freshness indicator.
- Background refresh is bounded — it will not re-fetch if a refresh is already
  in flight for the same partition.

**Use when:** UI panels that can show "as of X seconds ago" indicators, non-
critical aggregate reads, and cases where a slightly stale read is always
preferable to a visible loading state.

**Not for:** Any write-following read, any read where the caller acts on the
data immediately without human review, or any security/billing read.

**Invariant:** `HermesReplayable` — the background refresh always fetches
from canonical storage, so the worst case is a momentary stale window before
convergence.

---

### `postgres_required`

> "Bypass Hermes entirely; read directly from Postgres."

**Behavior:**

- Hermes is not consulted. The call goes directly to the Postgres executor with
  the standard `database.AtomicLane` discipline.
- No epoch, watermark, or freshness metadata is attached.
- The read is always consistent with the latest committed Postgres state.
- This mode is the correct choice whenever correctness absolutely requires it.

**Use when:**

- Command acceptance (can the action be performed given current state?)
- Authorization decisions (does this user own this resource?)
- Balance and quota reads (how much has been consumed?)
- Uniqueness checks (does this identifier already exist?)
- Any read inside a transaction that also writes

**Not for:** Repeated hot reads in a high-frequency fanout path — use `live` or
`stale_while_revalidate` for those after benchmarking that Postgres pressure is
the bottleneck.

**Note:** `postgres_required` is the default for reads that do not explicitly
opt into a Hermes mode. Any new read path that does not specify a mode is
implicitly `postgres_required`.

---

## Mode Selection Flowchart

```text
Is the read security-critical, authorization, or balance?
  → postgres_required

Did the caller just write something and need to read it back?
  → fenced (supply the write's returned watermark/revision as fence)

Does the caller need current data with freshness metadata for display?
  → live

Is a slightly stale read always acceptable and speed is important?
  → stale_while_revalidate

Otherwise:
  → postgres_required (safe default)
```

---

## High-Performance Acceleration Read Paths

### 1. Streaming Accumulator Projections (`AccumulatorStateStore`)

Projections that require aggregate facet distributions, distinct counts, or running metrics
should attach an `AccumulatorStateStore`.

- **Latency:** Instant $O(1)$ constant-time memory lookups (<1.5 microseconds).
- **Operations:**
  - `GetDimensionSummary(scope, dimension, topN)`: Retrieves frequency counts and distinct cardinality.
  - `GetMetricSummary(scope, metricField)`: Returns running Sum, Min, Max, Count, Mean.
  - `GetFacetManifest(scope, topN)`: Returns complete hierarchical facet manifest without buffer scans. Use `GetFacetManifestWithArena` or `GetFacetManifestContext` to allocate manifest buffers out of a `scratch.Arena`, eliminating heap allocations entirely.
- **Maintenance:** Handled incrementally on each `ApplyRecord` and `EvictExpired` cycle with version-aware delta reversals.

### 2. Multi-Attribute Inverted Bitmaps (`BitmapIndexRegistry`)

When queries filter by multiple indexed secondary attributes (for example `country:JP AND status:active AND domain:climate`),
Hermes evaluates candidate intersections using packed bit-vectors.

- **Latency:** Vectorized boolean filtering in <7 microseconds across 10,000 records.
- **Mechanism:** Bitwise word-parallel intersection across secondary attribute inverted bitmaps.
- **Fallback:** Automatically falls back to scalar candidate scanning when unindexed fields or single-filter queries are executed.

### 3. Contiguous Columnar Serving (`ColumnarTable` & `ColumnarRowView`)

Projections holding large record counts should compile into Arrow columnar tables.

- **Latency:** Point reads in 160 ns with zero allocations.
- **Memory density:** 58.75 B per record in raw vectors versus 2,430 B as heap records. The 124.8 B figure with index understates the Go map cost; measure before you rely on it.
- **Placement:** The vectors are ordinary Go heap slices. The gain is contiguous layout and no per-record pointers, not off-heap memory.
- **Isolation:** The sealed cache is keyed by organization, fields, and primary key. A table built for one tenant never answers another.
- **Mechanism:** Contiguous Arrow vector buffers (`StringVector`, `Int64Vector`, `Float64Vector`).
- **Accessors:** `GetColumnarView` returns zero-copy `ColumnarRowView` accessors without heap slice materialization.
- **Sealing:** Call `SealColumnar` or configure `ColumnarPK` on `ProjectionSpec` to cache the compiled table automatically.

> [!CAUTION]
> Do not use `ListRecords` across collections exceeding 1,000 items. Calling `ListRecords` allocates full domain records on the heap. Always use `ForEachView` or `GetColumnarTable`.

### 4. Stack-First Buffers and Linear Scratch Arenas (`scratch.Arena`)

Use caller-stack `[N]T` buffers first for small bounded temporaries and pointer-carrying small sets. Use a scratch bump arena for larger pointer-free working memory in request pipelines.

- **Latency:** Sub-nanosecond stack allocation; ~3–5 ns bump allocation in `scratch.Arena` with zero runtime GC assist overhead.
- **Mechanism:** Stack frames reclaim on return; `scratch.Arena` uses an 8-byte aligned pointer-free buffer with scoped checkpoint rollback (`CP-49`).
- **Pointer rule:** Types that hold Go pointers (`DimensionSummary`, `[]string`) cannot live in `scratch.Arena` (`ErrPointerType`). Use caller-stack slices or `QueryAllInto` for small bounded pointer-carrying sets.
- **Lifetime rule:** Slices and string views borrowed from the arena remain valid only until the next arena reset.

### 5. Approximate Maplets (`metadata.LatticeMaplet` & `metadata.WideMaplet`)

Maplets are approximate. An absent key can match a stored fingerprint, and two stored keys can alias.

- **Allowed:** cache hints and approximate statistics, where a wrong answer is safe.
- **Forbidden:** authorization, rate limiting, routing, deduplication, and feature-flag gates (coding practice 20c).
- **Exact replacements:** `security.RateLimiter` (sharded sliding window), `wsrouting.RouteMaplet` (exact map), and the feature-flag snapshot. Each is as fast as the maplet it replaced.
- **Insert failure:** a failed insert now leaves the table unchanged. Earlier versions dropped a stored key.

---

## Freshness Budget Configuration

Each projection spec declares its `freshness_budget_ms`. Reads using `live` or
`stale_while_revalidate` respect this budget:

| Projection class | Recommended budget |
| --- | --- |
| Dashboard summary panels | 5000 ms |
| WebSocket fanout state | 500 ms |
| Operational admin reads | 2000 ms |
| Real-time activity feeds | 250 ms |

These are starting points. Adjust based on measured Hermes lag metrics
(`hermes.partition.lag`).

---

## Error Classes

| Error | Meaning | Caller action |
| --- | --- | --- |
| `ErrProjectionBusy` | Partition is cold or rebuilding | Retry with backoff or fall back to `postgres_required` |
| `ErrFenceTimeout` | Fence not satisfied within timeout | Fall back to `postgres_required` with fenced Postgres read |
| `ErrInvalidScope` | Cross-tenant fence or scope violation | Return 400/422 to caller, do not retry |
| `ErrPartitionBounds` | Scope exceeds configured Hermes bounds | Fall back to `postgres_required` for this scope |
| `ErrProjectionUnavailable` | Partition is in `fallback` state | Hermes is already using Postgres; result is correct |

---

## Backward Compatibility

This contract is stable. The following are **non-breaking** changes:

- Adding new optional response metadata fields
- Reducing (not increasing) default timeout values with a config override path
- Adding new error classes for new error conditions

The following require a version bump and ADR:

- Changing the semantics of an existing mode
- Removing a mode
- Changing error class names or their recovery semantics
- Changing default timeout values in ways that cannot be overridden

---

## Agent Checklist

Before using a Hermes read mode in app code, verify:

- [ ] Mode is appropriate for the data sensitivity (see flowchart above)
- [ ] `postgres_required` is used for any security, authorization, or balance read
- [ ] `fenced` fence values come from server-side context, not client input
- [ ] `live` and `stale_while_revalidate` callers handle `ErrProjectionBusy`
- [ ] Freshness budget is declared in the projection spec
- [ ] Metric names match `hermes.read.*` taxonomy
- [ ] Read is tested against tenant-scoped data, not cross-tenant fixtures
