# Standalone Apps Database Practices

Status: baseline
Date: 2026-05-22

## Purpose

This is the cross-app database standard for Ovasabi standalone apps. It is optimized for modular-monolith systems with strong domain boundaries, deterministic migrations, and low operational overhead.

## Architecture posture

Postgres gives this architecture the ACID side of the system: durable state, constraints, transactional idempotency, outbox records, auditability, Postgres-owned search, and analytical read models. The BASE side should be built around append-only events, materialized/read-model tables, bounded caches, River durable workers, Redis ephemeral coordination, and idempotent retry semantics. Do not turn Redis, queues, app memory, or external search indexes into hidden sources of truth.

Default lane budgets:

1. `hot_read`: target single-row/materialized reads, 50ms query timeout, tenant predicate required.
2. `hot_write`: command validation plus one short transaction, 150ms query timeout, idempotency key required where retryable.
3. `default`: normal product API query budget, 250ms query timeout.
4. `background`: bounded batch/worker operations, 2s query timeout, batch diagnostics preserved.
5. `analytics`: report/materialized-view refresh work, 5s query timeout, never called from hot ingress paths.

Use `server-kit/go/database.DefaultPoolOptionsFor` and `QueryBudgetContext` as the default app wiring. Pool budgets are CPU-aware and intentionally conservative so app replicas scale before Postgres connection count becomes the bottleneck.

## PostgreSQL 18 baseline

Foundation scaffolds now default local/test Postgres to version 18 because the release adds primitives that match our performance model:

1. Async I/O improves eligible sequential scans, bitmap heap scans, vacuums, and related operations. The scaffold config enables the portable `io_method = worker` baseline with explicit combine/concurrency settings; production Linux hosts may benchmark `io_uring` if the Postgres build supports it.
2. Multicolumn B-tree skip scans make some composite indexes useful even when the leading column is not fully constrained. This is useful, but it does not remove our rule that hot tenant/campaign paths must filter by tenant/campaign first.
3. Virtual generated columns are now the generated-column default. Use them for derived searchable/display fields when recomputation on read is cheaper than write amplification; use `STORED` only when the read path proves it needs precomputed storage.
4. Parallel GIN index creation and improved hash join/GROUP BY behavior help search and analytics lanes, not unbounded runtime queries. Search paths still need explicit `tsvector`, `pg_trgm`, JSONB, or expression-index design that matches the query shape.
5. `pg_stat_io`, `pg_aios`, vacuum timing, WAL I/O timing, and richer `EXPLAIN` output are part of the operational contract. Production observability should include read/write bytes, WAL pressure, vacuum/analyze timing, pool acquire latency, and top query families.

Production Postgres must still be sized from workload evidence: memory, WAL, autovacuum, partition strategy, and connection pool limits should be derived from p95/p99 latency, write rate, table growth, and EXPLAIN plans.

## Storage-engine translation for Foundation

LSM/SSTable database lessons are useful, but they are not literal instructions
for the Foundation primary store. Postgres remains the heap/WAL/MVCC row store
for command truth. Foundation applies storage-engine ideas through schema shape,
worker pressure, read models, partitions, and observability.

Translation rules:

1. WAL is the durable write boundary. Command state, idempotency records, and
   outbox rows must commit before external effects are considered durable.
   Measure WAL bytes, full-page images, archive throughput, and replica replay
   lag per operation family.
2. Immutable-file thinking maps to append-only domain facts, audit/event
   history, outbox history, telemetry partitions, and Parquet/object-storage
   export lanes. Do not create app-owned file compaction paths for durable
   business truth when Postgres already owns recovery.
3. LSM compaction maps to Postgres vacuum/analyze, partition retention, index
   maintenance, and materialized/read-model refresh. Track dead tuples, bloat,
   visibility-map health, autovacuum lag, and refresh cadence before adding
   indexes or wider read models.
4. Page cache is part of the runtime contract. Measure cold-cache and
   warm-cache paths separately; avoid wide rows, unused indexes, and report
   scans that evict hot tenant/state pages. Treat `effective_cache_size` as a
   planner estimate, not reserved memory. Set `effective_cache_size = 3 * shared_buffers`
   only when that estimate matches available cache under concurrent workloads.
   Include shared buffers and operating system cache without counting overlapping pages twice.
   A fixed ratio does not prove available cache or index efficiency.
5. Backpressure must happen before Postgres becomes an unbounded queue. Runtime
   pools must use conservative `max_conns`, explicit acquire budgets,
   statement budgets, lock budgets, and idle-transaction budgets. River worker
   concurrency, batch size, and ingress fanout must be reduced when WAL, lock,
   pool, replica, or vacuum pressure rises.
6. Replica lag is a correctness input, not only an operations metric. Do not
   serve read-after-write, authorization, idempotency, balance, or policy
   decisions from replicas unless the feature defines an LSN/freshness fence.
   Monitor write, flush, and replay lag plus replication slot WAL retention.
7. Checkpoints are a recovery and write-amplification tradeoff. Frequent
   checkpoints can increase full-page-image WAL; oversized checkpoint windows
   can increase recovery time and dirty-buffer pressure. Tune
   `max_wal_size`, `checkpoint_timeout`, and checkpoint completion behavior
   from load-test evidence, not defaults alone.

## Query-engine optimization posture

Foundation repository code should be written so PostgreSQL's optimizer can do
the same work a standalone analytical query engine would do explicitly:
projection pushdown, predicate pushdown, limit pushdown, partition pruning,
late materialization, and bounded batch/stream execution.

Design rules:

1. Projection pushdown: every repository method must list only the columns it
   needs. This keeps heap/TOAST reads out of paths that only need identifiers,
   states, timestamps, counters, or display summaries.
2. Predicate pushdown: tenant scope, authorization scope, time windows, state,
   cursor bounds, and report mode must be inside the SQL predicate, not applied
   after fetching rows.
3. Limit pushdown: first-page and compact dashboard reads must include finite
   `LIMIT` values at the database boundary. Do not fetch a broad candidate set
   and slice it in Go.
4. Partition pruning: partition keys must appear as simple predicates that the
   planner can recognize. Avoid wrapping partition/index columns in functions
   or casts in hot queries.
5. Late materialization: filter and order on compact indexed columns before
   reading wide JSONB, text, binary, or joined detail payloads.
6. Batch execution: use `QueryEach` for bounded streaming reads and `QueryAll`
   only for small, deliberately retained result sets. Report/export paths must
   process in batches instead of constructing one process-wide row slice.
7. Physical-plan review: important query changes must include `EXPLAIN
   (ANALYZE, BUFFERS, WAL, VERBOSE)` evidence and call out whether the plan
   uses index scan, index-only scan, bitmap heap scan, seq scan, partition
   pruning, sort, hash aggregate, nested loop, hash join, or materialization.
8. CPU locality review: when a repository path feeds Go/Rust/TS scan logic,
   prefer compact columns, ordered cursors, and late materialization so the app
   loop touches predictable cache lines instead of chasing JSON maps, wide row
   objects, or pointer-heavy joined structures.

Index rules from this posture:

1. Hot first-page reads should have one index whose leading columns match scope
   and equality predicates, followed by range/order columns.
2. Covering indexes with `INCLUDE` are allowed only for measured hot reads where
   index-only scans are realistic and the extra index bytes do not hurt write
   lanes more than they help reads.
3. Partial indexes must match the query predicate text closely enough for the
   planner to prove implication. If the predicate is not stable in query code,
   do not rely on the partial index.
4. Query plans that sort after scanning many rows are suspect for runtime
   endpoints. Prefer order-aware indexes or materialized read models.
5. If an optimizer cannot push a predicate through a CTE, view, function,
   window, or JSON expression, rewrite the repository query or add a read model
   rather than assuming the planner will recover the intended shape.

## Postgres search lane

Foundation search is Postgres-first. Searchable projections are durable
database state, not a separate product truth maintained by an external index.
Use Elasticsearch/OpenSearch-style systems only as app-owned secondary
projections after a product requirement proves Postgres cannot meet the
freshness, ranking, or query-shape budget.

Search design rules:

1. Model search as a read model. The searchable row should already contain the
   tenant scope, authorization scope, display fields, ranking fields, and
   deterministic cursor columns needed for the result list.
2. Use weighted `tsvector` values for natural-language fields. Weight names,
   titles, codes, and identifiers above tags and body text. Always `coalesce`
   nullable text before building vectors so missing fields do not erase the
   whole document.
3. Use `websearch_to_tsquery` for ordinary user search boxes because it accepts
   raw user text without surfacing `tsquery` syntax errors. Use `to_tsquery`
   only for app-owned advanced syntax behind an allowlisted parser.
4. Use GIN indexes on `tsvector` columns or matching expression indexes for
   regular full-text search. GIN is the default text-search index shape for
   high-cardinality document search.
5. Use `pg_trgm` for typo tolerance, autocomplete support, and substring or
   `ILIKE` search. Prefer `gin_trgm_ops` for broad filtering and
   `gist_trgm_ops` only when distance-ordered top-N queries or tuned signatures
   are measured to win.
6. Keep exact identifiers, public refs, slugs, emails, and other equality or
   left-prefix lookups on B-tree or expression B-tree indexes. Do not make
   trigram or full-text search carry exact-lookup semantics.
7. Bound weak search patterns. Very short terms, regular expressions, and
   patterns with no extractable trigrams can degrade to broad scans. Enforce
   minimum query length, query timeout, result limit, and operator allowlists.
8. Ranking must be app-owned. Combine `ts_rank` or `ts_rank_cd` with explicit
   business signals such as recency, pinned status, popularity, permission
   weight, or semantic score. Always add deterministic tie-breakers for cursor
   pagination.
9. Search freshness is a visible contract. Hot command acceptance,
   authorization, idempotency, balance, and policy reads must not depend on a
   lagging search projection. If read-your-own-write search matters, define an
   LSN/freshness fence or route the immediate lookup to transactional state.
10. Vector or embedding search remains Postgres-owned when used. Store embedding
    metadata and source fingerprints in Postgres, keep tenant predicates in the
    candidate query, and use extension-specific ANN indexes only with measured
    recall, latency, rebuild, and fallback behavior.

Search anti-patterns:

1. Dynamic `to_tsvector(...) @@ ...` in runtime `WHERE` clauses without a
   matching expression index or materialized search column.
2. `ILIKE '%term%'`, regex search, or JSONB containment over broad tables
   without a matching index and term-length guard.
3. Search endpoints that filter tenant or authorization scope after ranking.
4. Offset pagination for search results. Use keyset cursors over `(rank,
   updated_at, id)` or another deterministic result order.
5. External indexes that can accept writes, suppress records, or decide
   authorization independently of Postgres.

Search verification:

1. Important search changes must include `EXPLAIN (ANALYZE, BUFFERS, WAL,
   VERBOSE)` evidence for representative exact, full-text, trigram, empty,
   short-term, and no-result queries.
2. Tests must cover tenant bleed, permission filtering, typo/fuzzy behavior,
   deterministic ordering, cursor continuation, stale projection behavior, and
   query-timeout rejection.
3. Search metrics should record query class, normalized term length bucket,
   result count, plan family, p95/p99 latency, rows removed by filter, buffer
   reads/hits, and projection lag.

References checked for wording:

1. PostgreSQL 18 Full Text Search index guidance:
   <https://www.postgresql.org/docs/18/textsearch-indexes.html>
2. PostgreSQL 18 `pg_trgm` index and similarity behavior:
   <https://www.postgresql.org/docs/18/pgtrgm.html>
3. PostgreSQL 18 text search query parsing and ranking:
   <https://www.postgresql.org/docs/18/textsearch-controls.html>

## Non-negotiable rules

1. PostgreSQL is the system of record for durable business state.
2. Every org-scoped table must include `organization_id` and an index path including `organization_id`.
3. Every write path must be idempotent at the command boundary and enforce uniqueness at the data boundary.
4. Duplicate prevention must use deterministic business keys or source fingerprints at the data boundary; fuzzy similarity is only a fallback, never the primary uniqueness rule.
5. Recurring domain events must have explicit uniqueness rules. Example: scheduled runs should be unique on (`organization_id`, `run_type`, `period_start`, `period_end`, `effective_date`).
6. No external network calls inside open DB transactions.
7. No unbounded queries in runtime paths.
8. Queries on filter predicates without supporting indexes are performance bugs. Index queried fields aggressively.
9. Externally referenced rows must expose opaque public identifiers or tightly scoped lookup keys. Authorization must not depend on guess-resistance of sequential IDs.
10. Security-critical uniqueness, balance, and state-transition rules must be enforced by constraints or in-transaction locking, not app-side prechecks alone.
11. Schema changes must be synchronized with service code and integration test mocks in the same commit. A migration is incomplete until all dependent queries and mocks are reconciled.
12. No CPU-bound cryptographic operations, heavy computations, or complex validations inside SQL/database queries on hot runtime lanes. Hash credentials, generate keys, and perform expensive computation/parsing in the application layer (Go/Rust/TS). The database owns durable state, constraints, and relational integrity; the application layer scales compute horizontally.

## Schema design rules

1. Use `BIGSERIAL`/`BIGINT` primary keys and stable external refs (`*_ref`, `public_id` UUID where needed).
2. Use `TIMESTAMPTZ` for all temporal columns. `TIMESTAMPTZ` guarantees durable UTC storage in PostgreSQL, but is not a wire serialization format. Never cast temporal columns to `::text` in SQL queries. Always format wire timestamps as RFC3339 UTC strings (`time.RFC3339Nano`).
3. Use `JSONB` only for flexible metadata, not core filter keys.
4. If a query uses JSONB tags or metadata paths in a recurring path, add a matching GIN or expression index immediately. JSONB is acceptable for cross-cutting metadata only when index-backed.
5. Metadata tags must be low-cardinality, namespaced, and safe to index (`actor:*`, `entity:*`, `domain:*`, `service:*`, `event:*`, `state:*`, `risk:*`, `security:*`, `intent:*`, `source:*`, `channel:*`, `region:*`, `locale:*`, `privacy:*`, `compliance:*`, `kg:*`). Store high-cardinality graph facts in explicit columns, `source_ref`, `knowledge_graph`, or bounded `attributes`, not arbitrary tag strings.
6. Expression indexes must mirror the actual predicate shape. Example: if the query is `LOWER(name)` with `is_active = TRUE`, the index should be `ON (..., LOWER(name)) WHERE is_active = TRUE`.
7. Index all foreign keys and high-selectivity predicates.
8. Keep domain table prefixes explicit (`identity_*`, `operations_*`, `billing_*`, and similar).
9. Store password-reset tokens, invite tokens, API tokens, and other bearer secrets as digests or encrypted blobs when raw-value lookup is unnecessary.
10. Separate especially sensitive fields (PII, tax identifiers, recovery data) from broad read paths and duplicate them as little as possible.
11. App runtime roles must default to least privilege on tables, sequences, functions, and views.

## Timestamp Invariant: Storage vs Wire Format vs Client Ordering

PostgreSQL `TIMESTAMPTZ` stores timestamps as eight-byte integers in UTC. It guarantees storage consistency, but does not enforce wire serialization formatting.

### 1. The Wire Format Discrepancy

Two database data paths can emit different text shapes for the same timestamp:

- **Direct SQL string casts (`created_at::text`)**: PostgreSQL formats `TIMESTAMPTZ` as space-delimited text (`"2026-10-24 22:58:00.123456+00"`).
- **JSON serialization (`to_jsonb(record)`)**: PostgreSQL serializes `TIMESTAMPTZ` as ISO-8601 text (`"2026-10-24T22:58:00.123456Z"`).

### 2. The Lexicographical Sorting Trap

JavaScript string comparison (`localeCompare`, `<`, `>`) sorts by ASCII values:

- The space character (`' '`) is ASCII 32.
- The letter `'T'` is ASCII 84.
- Because `32 < 84`, `"2026-10-24 22:58:00+00".localeCompare("2026-10-24T22:50:00Z") === -1`.
- A newly sent message evaluates as older than existing messages from the same date, causing order inversion in client feeds.

### 3. Mandatory Contract Invariants

1. **Storage**: Always define temporal columns as `TIMESTAMPTZ`.
2. **Backend queries**: Never write `created_at::text` or `updated_at::text` in SQL queries. Scan into Go `time.Time` or normalize using `database.FormatRFC3339UTC`.
3. **Wire format**: Always transmit timestamps as RFC3339 UTC strings with `'T'` and `'Z'` (`time.RFC3339Nano`).
4. **Client comparison**: Never sort timestamp strings directly. Always parse to epoch milliseconds using `@ovasabi/frontend-kit` (`compareTimestamps`).
5. **Optimistic items**: Records without valid timestamps must sort to the end of chronological timelines (`nullsOrder: "last"`).

## Foundation state store

The scaffolded Postgres schema must include `governance_state_records` because `server-kit/go/database.PostgresDB` uses it as the durable implementation of the `StateStore` contract. Generated apps that default `STATE_STORE_DRIVER=postgres` must not require application teams to rediscover this table manually.

Required base shape:

1. Columns: `domain`, `collection_name`, `organization_id`, `record_id`, `data jsonb`, `created_at`, and `updated_at`.
2. Unique identity: `(domain, collection_name, organization_id, record_id)`.
3. Tenant/list index: `(domain, collection_name, organization_id, updated_at DESC, record_id ASC)`.
4. Organization cleanup index: `(organization_id)`.
5. JSONB index: `USING GIN (data jsonb_path_ops)` for app-specific containment/search lanes.
6. Foundation state filter index: `(domain, collection_name, organization_id, btrim(data ->> 'state'), updated_at DESC, record_id ASC) WHERE data ? 'state'` for the common `state` predicate plus first-page ordering.

Adapter semantics:

1. `UpsertRecord` normalizes the durable identity fields and mirrors `organization_id` into `data`.
2. `GetRecord`, `ListRecords`, `CountRecords`, and delete operations must run under `QueryBudgetContext`.
3. Scalar filters must be applied before `LIMIT` in SQL, then rechecked in Go so MemoryDB and Postgres preserve the same visible filter behavior.
4. Recurring JSONB filter fields need app-owned expression indexes that match the exact predicate. Example: if a hot read uses `state`, add a scoped expression index for `btrim(data ->> 'state')`.
5. Bounded list reads should match predicate and order in the same index where possible. A JSONB GIN index can narrow containment searches, but first-page runtime reads also need B-tree order support for `ORDER BY updated_at DESC, record_id ASC LIMIT n`.

## Query and transaction rules

Use `server-kit/go/database` executor helpers for repository operations before
reaching for raw driver calls:

1. `ExecCommand` for command statements that do not need returned rows.
2. `ExecRowsAffected` for strict update/delete paths that must distinguish
   "not found" from "updated" without exposing driver-specific command tags.
3. `QueryOne` for single-row reads/writes with `RETURNING`.
4. `QueryEach` for bounded streaming reads where retaining all rows is not appropriate.
5. `QueryAll` and `QueryAllCapacity` for typed, bounded list reads. Use `QueryAllCapacity` when approximate row count is known to eliminate geometric slice reallocations.
6. `DirectScanInt`, `DirectScanInt64`, and `DirectScanString` for scalar column reads, bypassing the variadic `[]any` interface boxing tax.
7. `AtomicLane` for short transactions with a lane-specific timeout budget.
8. `PostgresDB.SendBatch` for independent statements that should amortize one
   client/server round trip.
9. `PostgresDB.CopyFromSource` / `CopyFromRows` for bulk ingest.

Performance order for write-heavy paths, fastest to slowest when the workload
matches the lane:

1. `COPY`/`CopyFrom` for bulk append/import.
2. Batched statements or prepared repeated statements inside one short transaction.
3. Single `INSERT ... RETURNING` / `UPDATE ... RETURNING` through `QueryOne`.
4. Repeated one-row writes with independent commits.

Service-backed benchmarks must show all relevant lanes, not only the slowest
single-row path. For Foundation state-store writes, compare:

1. single `UpsertRecord` for semantic cost;
2. `RawStateStore.UpsertRecordJSON` for byte-preserving handlers that already own canonical JSON and do not need immediate map mutation;
3. parallel `UpsertRecord` for pool/concurrency behavior;
4. `SendBatch` for independent per-row diagnostics with fewer round trips;
5. `CopyFromRows` for append/import workloads that do not need per-row upsert semantics.

Bound active database writers separately from pool capacity. Start with a small CPU-aware writer budget and measure saturation.
On an eight-core M1 Pro, six writers beat 96 with the same 96-connection pool.
The staged-load default uses at most six database writers above one core; see `docs/foundation_benchmarks.md`.
CAUTION: that result is for batched writes. Six writers cap single-row autocommit writes at about 6,000 rows/s.
For many small independent writes, use the group commit lane instead of a writer cap.
Use `UpsertRecordsBatch` when a batch needs state-store change detection and returned timestamps.
Its bounded lateral lookup reads the base row only for unchanged records.
Measure this richer operation separately from `SendBatch` statements that omit those results.
If a database plan regresses, use bounded `UpsertRecord` calls while repairing the batch query.

`DBTX` intentionally remains small so command-only fakes, transactional helpers,
and state stores are easy to test. Repositories that need streamed rows should
opt into `RowQueryer` instead of widening every fake and store. This keeps the
contract testable while still exposing the fast row path for hot repositories.
Repositories that need row counts should opt into `ResultExecutor`; this keeps
strict conflict/not-found behavior portable across Postgres and tests.
Existing app repositories that still depend on pgxpool or pgxmock should use
the transitional `SQLStore`, `QuerySQLOne`, `QuerySQLEach`, `QuerySQLAll`, and
`ExecSQLRowsAffected` helpers from `server-kit/go/database`. Do not create
app-local `internal/service/persistence` packages for shared SQL or JSONB
helpers; those helpers belong in Foundation, while service packages should
represent actual product domains.

Foundation Postgres connections must keep pgx statement caching enabled for
stable repeated SQL. `PoolOptions.StatementCacheCapacity` defaults to a non-zero
capacity, `PostgresDB` forces `QueryExecModeCacheStatement`, and existing
`pgxpool.Pool` instances should be projected through `WrapPostgresPool` while
legacy services migrate toward the Foundation repository interfaces.
`PoolOptions` also carries explicit query, acquire, lock, and idle-transaction
budgets. `ApplyPoolOptions` installs `statement_timeout`, `lock_timeout`, and
`idle_in_transaction_session_timeout` as session parameters so saturation and
lock contention fail as controlled database errors instead of silent queueing.

1. Use parameterized SQL only.
2. Keep transactions short and scoped.
3. Use explicit ordering + keyset/cursor pagination for all list queries. **Prohibit `OFFSET` for large datasets**; as offset increases, Postgres must still scan and discard the preceding rows, leading to linear performance degradation. Use `WHERE id > last_seen_id` instead.
4. Prefer deterministic upserts (`INSERT ... ON CONFLICT ... DO UPDATE`) for seed and idempotent command handlers.
5. Never perform full-table updates/deletes without explicit scoped predicates.
6. Do not wrap indexed columns in runtime casts/functions on hot paths. Use range predicates like `timestamp >= day_start AND timestamp < day_end` instead of `timestamp::date = ...`.
7. N+1 reads inside write loops are performance bugs. Preload reusable reference data once per command or document.
8. Dynamic sort fields, projection lists, and filter operators must come from allowlists. Do not concatenate user input into SQL identifiers or query fragments.
9. **No `SELECT *`**: Explicitly list required columns. This reduces network I/O, prevents "wide-row" performance penalties, and ensures schema evolution (for example, adding a large JSONB column) does not accidentally degrade unrelated read paths.
10. Authorization predicates must be part of the read/write query itself or enforced by an equivalent DB policy. Do not fetch by ID first and rely on a later in-memory scope check for sensitive rows.
11. High-value or uniqueness-sensitive mutations must use unique constraints, row/advisory locks, or `SERIALIZABLE` transactions to prevent race-driven double execution, quota bypass, or state desynchronization.
12. Audit tables or append-only logs must capture privilege changes, exports, payout/billing actions, and destructive operations with actor and correlation data.

## Migration policy

Detailed migration rules live in `migration_practices.md`. The database lane has
two phases:

1. Active development before schema freeze.
2. Production incremental migration stream after real user data requires
   backward-compatible rollout.

During active v1 development, use the three-group structure:

1. `0001_schema` (all schema + indexes)
2. `0002_seed_system_data` (deterministic baseline seeds)
3. `0003_seed_demo_data` (deterministic demo/test seeds)

Rules:

1. Edit these migration groups directly during active model evolution.
2. Do not add `0004+` migration groups without a Phase 2 ADR and rollout
   justification.
3. Provide paired `up` and `down` scripts for each active migration group.
4. Seed data must carry stable markers (example: `seed_version`) for safe rollback.
5. When databases are resettable, fold new indexes and constraints back into `0001_schema` before release. Temporary incremental migrations are acceptable only as rollout aids and should be squashed on the next reset.
6. Maintain the strict three-group migration structure during active development.
   Folding changes back into `0001_schema`, `0002_seed_system_data`, and
   `0003_seed_demo_data` keeps the bootstrap path deterministic.
7. Once schema freeze is declared for a live product, use expand/contract
   migrations, lock estimation, rollback logs, restartable backfills, and
   verified backups as defined in `migration_practices.md`.

## Performance and operations

1. Measure p50/p95/p99 for write and read critical paths.
2. Track lock wait time and slow query volume.
3. Add indexes based on observed query plans, not guesswork.
4. Batch background writes where possible.
5. Prefer batched writes for child-row inserts. Use `COPY`/`CopyFrom` or batched statements for child rows, association rows, and other repeated inserts.
6. Document-ingestion flows should distinguish re-upload dedupe from legitimate recurring records. Repeated records from valid recurring processes must not be collapsed just because key fields or timestamps are similar.

## SSD and write-amplification posture

The SSD paper's storage-engine recommendation is clear: database engines that
own page placement can reduce total write amplification with out-of-place
writes, page packing, hot/cold grouping by expected deathtime, ZNS/FDP
placement, and GC-unit alignment. Foundation does not own PostgreSQL's storage
engine, so we cannot retrofit those mechanics into heap pages. We can still
reduce the write pattern that Postgres and the SSD observe.

Foundation write-amplification rules:

1. Treat total write amplification as a product metric: logical domain writes
   produce heap writes, index writes, WAL writes, checkpoint writes, vacuum
   work, and finally SSD-internal writes.
2. Minimize indexes on write-heavy tables. Each index improves some reads but
   adds write, WAL, vacuum, cache, and SSD pressure to every relevant mutation.
3. Prefer append-only fact tables and partition drop/attach retention for event,
   audit, telemetry, outbox history, and report facts. Deleting old ranges row
   by row is a write-amplification bug.
4. Separate hot mutable columns from cold/wide detail payloads. Do not update a
   large JSONB or TOAST-heavy row when the command only changes compact state,
   counters, timestamps, or lifecycle metadata.
5. For update-heavy tables, design for HOT updates: avoid indexing frequently
   updated columns unless the read path proves it, and set table `fillfactor`
   below 100 only after measuring the update rate, row width, and bloat trend.
6. Use virtual generated columns when recomputation on read is cheaper than
   stored write amplification. Use `STORED` generated columns only for proven
   hot predicates/projections.
7. Tune checkpoints from evidence. Frequent checkpoints increase full-page WAL
   images after each checkpoint; oversized checkpoint windows can increase
   recovery time and dirty-buffer pressure. Track `pg_stat_wal`, `pg_stat_io`,
   checkpoint logs, and WAL bytes per business operation. A Postgres hint to
   increase `max_wal_size` during a Foundation load ramp means the write lane
   is checkpointing from WAL pressure; tune WAL/checkpoint headroom before
   adding workers.
8. Keep `full_page_writes` on unless storage guarantees and recovery posture are
   formally reviewed. It protects against torn pages; disabling it is not a
   normal Foundation optimization.
9. Consider WAL compression for write-heavy workloads with high full-page image
   volume, but benchmark CPU cost and replica/archive behavior first.
10. Treat canceled autovacuum work as a signal, not noise. Under high write or
   cleanup pressure, inspect dead tuples, bloat, vacuum lag, and index churn
   before changing indexes, table fillfactor, batch size, or retention policy.
11. For SSD/NVMe hosts, random-page-cost tuning should be evidence-based and
    paired with plan review. Lower random I/O cost can make index access more
    attractive, but a bad index still creates write amplification.
12. For high-volume ingest, use `COPY`, batched statements, staging tables, and
    set-based merge/upsert. Per-row command loops multiply parse, round-trip,
    WAL, and index maintenance cost.
13. For append-only and insert-mostly tables, configure insert-triggered vacuum
    and analyze thresholds when index-only scans, visibility maps, or planner
    estimates matter.

SSD evidence to collect on service-backed load tests:

1. WAL bytes and full-page image ratio per operation family.
2. `pg_stat_io` read/write/extend/fsync counts and timings by backend type.
3. Checkpoint frequency, checkpoint write/sync time, and checkpoint-trigger
   reason.
4. Autovacuum/analyze duration, dead tuples, index bloat, table bloat, and HOT
   update ratio for mutable tables.
5. Host-level disk write bytes and utilization; on managed/cloud SSDs, track
   volume write IOPS/throughput, latency, burst-credit exhaustion, and device
   wear/endurance metrics where exposed.

## Database state-machine invariants

Use `foundation/docs/tla_architecture_practices.md` for high-risk DB workflows where concurrency, retries, or performance optimizations can change behavior.

1. `DBUniquenessAuthoritative`: security-critical and idempotency-critical uniqueness must be enforced by constraints, indexes, locks, or serializable transactions, not only app prechecks.
2. `TransactionScopeBounded`: DB transactions must have finite scope, finite timeout, and no external network call inside the open transaction.
3. `OutboxRefinement`: publishing an event is a lower-level implementation of the durable state transition; the durable outbox write must exist before publication can be observed as successful.
4. `OutboxClaimExclusive`: multi-drainer outbox/eventlog publication must claim rows before external publication. The Foundation eventlog shape uses `FOR UPDATE SKIP LOCKED` plus `publish_claim_token` and `publish_claim_expires_at`; success/failure marks must clear the claim only when the token still matches.
5. `QueryBounded`: runtime queries must have tenant predicates, explicit order, finite limits, and no unbounded offset scans.
6. `RetryIdempotent`: retrying a DB-backed command must converge on the same visible state or controlled duplicate result.
7. `BatchDiagnosticsPreserved`: batching may change internal execution, but visible per-record success/failure identity and stage diagnostics must remain available.
8. `LockProgressBounded`: lock waits and pool acquire waits must have hard timeouts and visible failure classes.

State-machine candidates that deserve table-driven/property-style tests:

1. outbox insert -> publish -> mark published/failed
2. idempotent command insert/update under duplicate submissions
3. worker lease acquire -> renew -> complete/fail/expire
4. batch ingestion with partial failure and retry
5. report/export expanded reads vs compact dashboard reads

## Ingestion and idempotency

1. Every ingestion pipeline must produce a stable fingerprint for dedupe.
2. Re-upload dedupe must be scoped by source and domain, not just amount/date similarity.
3. Similarity matching may assist recovery of legacy rows, but deterministic keys remain authoritative.
4. Repeated child-row inserts must use batch primitives where supported.
5. Batch handlers must resolve internal organization and user IDs efficiently, such as via one fetch, scoped preload, or short-lived command cache, to avoid N+1 queries during batch-write preparation.
6. Batch ingestion errors must include the record key/index and stage name so retry, quarantine, and operator diagnostics can target the failed record without replaying the whole batch blindly.

## Load-test observations (2026-02-15)

1. Recurring-path throughput improved materially after reducing hot-path query round-trips (auth/scope checks and summary aggregates): 400 concurrency moved from ~281 RPS with ~1364ms average latency to ~1991 RPS with ~186ms average latency at 0.00% errors.
2. Organization summary should follow the same compact-mode pattern as individual summary:
   `summary_mode=compact` disables heavy expansions (large related collections, detailed breakdowns, expensive derived sections).
3. For org-scoped reads, collapse membership + role + permission resolution into one query where possible; avoid sequential role and permission lookups in the request path.
4. Prefer combined aggregate queries (`SUM(CASE ...)`) for related metrics instead of separate per-metric queries.
5. Keep expensive derived sections optional and metadata-driven so high-frequency dashboards can run in compact mode by default.
6. Any runtime summary query must have bounded result sets (`LIMIT`, explicit period window, deterministic order).
7. Report/export views may request expanded transaction detail only with explicit report context metadata (for example `request_context=report`) and must still map to a high but finite backend cap. Dashboard and bootstrap views must use compact or small-limit summary metadata so normal navigation does not inherit report-sized reads.
8. Summary endpoints that combine aggregates with recent activity need matching compound indexes for both the filter and order shape, such as `(tenant/profile_id, transaction_date DESC, created_at DESC)`. A single foreign-key index is not enough for first-page latency.
9. Metadata-driven query options must be parsed consistently from top-level metadata and sanctioned nested metadata containers (`extras`, attributes/fields maps). If a client must place options in metadata, tests must prove the backend honors the exact nesting shape.
10. Treat frontend persistence as part of read-path performance. Persisted report-sized transaction snapshots can slow app hydration even when the backend query is fast; keep offline snapshots intentionally small and refetch expanded reports on demand.

## Connection and concurrency budgets

1. Pool sizing must be environment-driven, never hardcoded in service code.
2. Keep per-instance `max_conns` conservative; scale app/worker replicas before pushing very high per-process pools.
3. Reserve headroom in Postgres for migrations, admin sessions, and failover events.
4. Introduce PgBouncer transaction pooling before large horizontal fanout.
5. Monitor pool acquire latency and timeout rate as saturation signals.
6. **Observability**: Export native `pgxpool` stats (Total, Idle, Active, Acquire Duration) to the Foundation's observability bridge. Alert on high acquire duration or connection exhaustion.
7. Pool saturation must fail under an explicit acquire budget and error class. Tests should simulate `MaxConns` exhaustion with concurrent callers and assert bounded wait, `ErrPoolAcquireTimeout`, and visible pool pressure metrics.
8. Lock pressure must fail under a `lock_timeout` budget and map to a visible `ErrLockTimeout` class. Treat repeated lock timeouts as a schema, transaction-scope, or worker-concurrency problem, not a reason to hide retries in a hot path.
9. Idle transactions are production hazards because they hold snapshots, block vacuum progress, and can amplify replica/WAL pressure. Foundation pools set `idle_in_transaction_session_timeout`; repository code must still keep `AtomicLane` closures tight.
10. **Zero-Allocation Scanning**: In high-throughput paths, use manual `rows.Scan()` or the Foundation's optimized `QueryMaps` bridge to avoid reflection and redundant allocations.
11. **Count Optimization**: Exact `COUNT(*)` is an O(N) operation in Postgres due to MVCC.
    - **Small Sets**: Exact count with index is acceptable.
    - **Large Sets**: Use `EstimateCount` (via `EXPLAIN` plan analysis or `reltuples` catalog statistics) for UI indicators and non-critical analytics.
    - **Hot Counters**: Use a dedicated counter cache table or Redis if exact, high-frequency counting is required.
12. **Index Overhead**: While missing indexes cause slow reads, excessive indexes cause slow writes and increased VACUUM pressure. Audit indexes regularly for usage.
13. Use read models or materialized views for dashboard, feed, search, and analytics reads that would otherwise join many live transactional tables.
14. Use partitioned append tables for high-volume events, audit logs, outbox history, and time/campaign-heavy telemetry. Partition by time, tenant/campaign, or hash only when query pruning and retention policy are explicit.
15. Use `pgx.CopyFrom` or batched statements for high-volume writes. Per-row loops are acceptable only for small control-plane writes.
16. Use `EXPLAIN (ANALYZE, BUFFERS, WAL, VERBOSE)` for slow or important queries on PostgreSQL 18 so CPU, memory, buffer, and WAL costs are visible.
17. Enable `pg_stat_statements` in production and treat top total-time queries as optimization priorities, even if individual latency looks modest.

## Role-level timeout ceilings

PostgreSQL sets `statement_timeout`, `lock_timeout`,
`idle_in_transaction_session_timeout`, `transaction_timeout`, and
`idle_session_timeout` to 0 (no limit) by default.

`ApplyPoolOptions` sends the lane budgets as connection startup parameters.
Only connections from that pool get them. These clients get no limit:

1. psql, `pg_dump`, migrations, and operator scripts.
2. The River pool, which leaves out `statement_timeout` and `lock_timeout` on purpose.
3. Any pool behind PgBouncer in transaction mode. PgBouncer rejects startup
   parameters, or drops them without notice when `ignore_startup_parameters` lists them.

WARNING: a session with no limits can hold the `xmin` horizon for hours.
VACUUM then cannot remove dead tuples, and `CommitHorizon` sweeps wait.

Use role defaults as ceilings. A role default applies to every new session
of that role, whatever the client.

1. `database.ApplyRoleTimeoutCeilings(ctx, db, database.DefaultRoleTimeoutCeilings())`
   stores `statement_timeout` 60s, `idle_in_transaction_session_timeout` 30s, and
   `transaction_timeout` 5min on the current role. It skips
   `transaction_timeout` before PostgreSQL 17. It only tightens: a role value
   that is set and not above the ceiling stays. It is idempotent.
2. `database.AuditRoleTimeouts` lists login roles with no limit, and a value of 0 counts as no limit.
   `deep_resource_profiler.py` prints the same audit in section 9.
3. `PostgresDB.VerifySessionBudgets` compares the live session with the pool budgets.
   A mismatch returns `ErrSessionBudgetNotApplied`. The usual cause is PgBouncer transaction mode.

Every pool built with `ApplyPoolOptions` runs this check on its first connection.
The check only logs, through `logger.Default()`, and it never fails a connection.
`PostureLogger` accepts both `logger.Logger` and `*slog.Logger`.
`DB_ROLE_TIMEOUT_CEILINGS` selects the mode:

| Value | Behavior |
| :--- | :--- |
| `warn` (default) | Log role timeouts with no limit and session budget mismatches. |
| `apply` | Store the default ceilings on the role first, then log as in `warn`. |
| `off` | Skip the check. |

A pool that does not use `ApplyPoolOptions` gets no session budgets and no automatic check.
Call `database.RoleTimeoutPostureFromEnv(ctx, database.WrapPostgresPool(pool), logger)` once
after the pool connects. It runs the role check only, because such a pool sends no budgets.

CAUTION: the role ceilings are the only server-side limit for such a pool. Set
`DB_ROLE_TIMEOUT_CEILINGS=apply` for the process that owns it.

The ceilings sit above every lane budget (the largest is 5s), so the pool
budgets still apply where startup parameters arrive.

CAUTION: the ceilings apply to every session of the role, migrations included.
Run migrations as their own role, or start a long migration with
`SET statement_timeout = 0`. River on a role with ceilings gets the 60s
statement limit; River keeps its own deadlines below that.

NOTE: `idle_session_timeout` stays unset. Pools keep idle connections open on purpose.

## Write amplification and horizon diagnostics

`tooling/scripts/deep_resource_profiler.py` (vendored as
`scripts/deep_resource_profiler.py`) reports these sections in read-only
transactions:

| Section | Source | Signal |
| :--- | :--- | :--- |
| 5. WAL volume by statement | `pg_stat_statements.wal_bytes` | Batch jobs or statements that write the most WAL. The library must be in `shared_preload_libraries`. |
| 6. HOT update ratio | `pg_stat_user_tables` | `n_tup_hot_upd` below 50% of `n_tup_upd` suggests an index on an updated column, or a full page (fillfactor). |
| 7. Session churn | `pg_stat_database` | Rising `sessions_abandoned` or `sessions_fatal` means connection churn or pool leaks. |
| 8. Horizon holders | `pg_stat_activity` | Backends that hold `backend_xmin` and block VACUUM cleanup. |
| 9. Role timeout gaps | `pg_db_role_setting` | Login roles with no timeout limit. |

`scripts/db_diagnostics.sh` also prints the HOT ratio and the horizon holders.

## Group commit lane

Many requests that each write one small row pay one transaction each. The cost is
round trips and per-transaction overhead, not only fsync.
`database.GroupCommitter` merges those writes into shared transactions. Each
`Submit` returns after the transaction that holds its row commits, so the
acknowledgement stays durable.

Measured on PostgreSQL 18 with fsync on (see `docs/evidence/group_commit_2026-11-24.md`):

| Callers | `autocommit` rows/s | `GroupCommitter` (`ImplicitTransaction`) rows/s |
| ---: | ---: | ---: |
| 16 | 12,300 to 12,800 | 17,800 to 18,000 |
| 64 | 16,900 to 18,000 | 50,600 to 63,700 |
| 256 | 17,400 to 17,600 | 174,800 to 206,700 |

Rules:

1. Use the lane for append writes with no per-request read-modify-write:
   charges, ledger entries, audit rows, event rows, usage records.
2. Batching is adaptive. A writer takes every queued row and never waits for a
   batch to fill. Do not add a fixed flush window when callers wait for the
   acknowledgement. A 15 ms window gave 880 rows/s at 16 callers.
3. Make the flush idempotent, for example `ON CONFLICT (idempotency_key) DO NOTHING`.
   A `Submit` whose context ends can still commit.
4. Set `ImplicitTransaction` when the flush is one statement, such as a multi-row
   `INSERT ... SELECT FROM unnest(...)`. An explicit transaction adds two round trips and halved throughput.
5. After a definite failure (the server returned an error, so the transaction
   rolled back), each row retries alone. One bad row fails only its own `Submit`.
6. After an ambiguous failure (a timeout, a cancel, or a lost connection), nothing
   retries. Every caller gets `ErrGroupCommitOutcomeUnknown`, because the batch can
   have committed. Mark a flush error that happened before any write with
   `RejectGroupFlush`; `IsDefiniteFailure` decides the rest.
7. A row whose `Submit` context ended before its batch formed is dropped unwritten.
8. Call `Close` on shutdown. It rejects new rows and commits every queued row.
9. Carry the correlation ID in each row. A batch is a storage detail, not a domain event.
10. Authorize every row before `Submit`. The committer does not authorize.

WARNING: retrying a batch after an ambiguous failure applies it twice. The first
hot-row run proved it: a lock wait passed the 150 ms `hot_write` budget, the
server committed anyway, and the old per-row retry wrote 178 duplicate debits.
Conservation checks found it. Keep a conservation check in any money-path test.

WARNING: a batch mixes rows from many tenants. That is safe because every row
carries its own `organization_id` and Foundation keeps no tenant state in the
session. A project that adds row-level security keyed on `SET LOCAL` must use one
committer per tenant, or not use group commit.

### Default UpsertRecord lane

`PostgresDB.UpsertRecord` uses a hybrid lane by default. A call runs one direct
statement while 16 or fewer upserts are in flight on that `PostgresDB`. Above that,
it joins a `GroupCommitter` batch that `UpsertRecordsBatch` writes in one statement.
The batch has the same outcome as sequential calls: last write wins, and unchanged
data keeps `updated_at`.

| Callers | Direct upserts/s | Default hybrid upserts/s |
| ---: | ---: | ---: |
| 1 | 1,297 to 1,476 | 1,345 to 1,359 |
| 4 | 4,132 to 4,331 | 4,113 to 4,620 |
| 64 | 9,969 to 10,941 | 18,088 to 21,520 |
| 256 | 10,108 to 10,291 | 29,149 to 34,784 |

At 256 callers the direct lane dropped 15 calls on the 100 ms acquire budget and
the hybrid dropped none. Grouping every call was 10 to 35% slower below 16 callers,
which is why the lane stays direct under light load.

1. `DB_UPSERT_GROUP_COMMIT=off` makes every call direct. Any other value is the hybrid.
2. Calls inside a transaction (`BeginTx`) never group; the lane applies only to the pool.
3. A grouped call can return `ErrGroupCommitOutcomeUnknown` after a timeout or a lost
   connection. The record can have been written. `UpsertRecord` is idempotent, so a retry is safe.
4. A pool acquire timeout reaches every caller in the batch as `ErrPoolAcquireTimeout`, with no retry per item.
5. `Close` commits queued grouped calls before it closes the pool.

### Hot-row balances

For a debit or quota check, use one guarded statement, not lock, check, and write:
`UPDATE accounts SET balance = balance - $2 WHERE id = $1 AND balance >= $2`, with
the ledger `INSERT` fed from its `RETURNING`. A `CHECK (balance >= 0)` constraint is
the last guard. On one hot row at 256 callers, this gave about 3,260 debits/s against
about 760 for `SELECT ... FOR UPDATE` and a separate `UPDATE`.

Group commit then sends the guarded statements as one pgx batch with
`ImplicitTransaction`. Sort the batch by key with a stable sort before you queue it.
Two writers then lock rows in the same order and cannot deadlock, and each key keeps
its arrival order. On the same hot row this gave about 59,000 debits/s, with every
conservation check passing.

NOTE: keep balance and quota decisions in PostgreSQL. An in-process counter is
correct only on one machine; two replicas can spend the same balance.

An ambiguous batch error never reaches a caller as text. Its message can describe
another caller's row, so the caller gets only the error class.

WARNING: do not acknowledge a row before its batch commits. A fire-and-forget
queue loses every queued row on a crash. Use the outbox or a durable stream
when the caller must not wait.

NOTE: `synchronous_commit=off` gave only 1.2 to 1.5 times on the same rig and
makes the acknowledgement non-durable. `commit_delay` lowered throughput.

## Columnar and analytical lane

Postgres remains the authoritative row store for commands, constraints,
idempotency, outbox state, and tenant-scoped transactional reads. Columnar
storage is a separate analytical lane for scan-heavy, append-oriented, or
export-oriented data where the query usually touches a subset of columns across
many rows.

Use the analytical lane for:

1. High-volume telemetry, audit/event history, pricing ticks, media metrics,
   behavioral events, delivery metrics, and report/export facts.
2. Dashboard or cohort reads that scan time windows, group by dimensions, or
   repeatedly recompute aggregates from many transactional rows.
3. ML/signal/vector workloads where the compute path benefits from contiguous
   typed columns, SIMD, GPU buffers, or Rust/WASM/native batch execution.

Do not use the analytical lane for:

1. Hot command validation, balance/ledger mutation, idempotency enforcement, or
   authorization checks.
2. Small single-row lookups where row storage and B-tree indexes already match
   the access path.
3. Any path where eventual projection lag would change visible product
   semantics.

Recommended projection shape:

1. Write durable command state and outbox records in Postgres first.
2. Project append-only facts through a bounded worker using correlation ID,
   organization ID, source event type, schema version, and deterministic
   idempotency/fingerprint fields.
3. Keep compact Postgres read models or materialized views for hot dashboards.
4. Export cold or large analytical partitions to object storage as Parquet or
   another columnar file when report workloads no longer belong on the primary.
5. Use DuckDB, ClickHouse, warehouse jobs, or app-owned Rust/Arrow readers only
   behind report/export/background boundaries unless a benchmark justifies a
   product runtime path.

Columnar-read design rules:

1. Store facts in append-friendly partitions by time and, when query pruning
   proves it, tenant/campaign/hash. Confirm pruning with `EXPLAIN`.
2. Use BRIN for naturally ordered append tables, B-tree for hot dimensions and
   first-page reads, GIN only for indexed JSONB containment/search, and
   materialized summaries for recurring dashboards.
3. Preserve per-record diagnostics when batching projection work. Batching may
   change transport cost, not visible failure identity.
4. Keep projections replayable: the same source event should converge on the
   same fact row or controlled duplicate outcome.
5. Measure warm-cache and cold-cache report runs separately. Page-cache effects
   are part of the lane contract, not noise to hide.
6. Keep runtime columnar projections as structure-of-arrays buffers where
   possible. Contiguous validity, offset, and value buffers let downstream
   filters count cache lines and use SIMD/vector lanes when benchmarks justify
   them.

## Compute vs Durable Truth Separation (The Runtime-Lane/Crypto Conflict)

Placing CPU-bound, blocking, or non-deterministic computation inside SQL queries (the "Durable Truth Lane") violates execution lane budgets, starves pooled connection resources, breaks query duration predictability, and severely degrades horizontal scalability.

The database (PostgreSQL) is a scarce, vertically scaled, state-oriented resource. The application layer (Go/Rust/TS) is a horizontally scaled, compute-oriented resource. Crossing these concerns is a "Wrong Lane" architectural error.

### 1. Cryptographic Hashing and Column Encryption (pgcrypto)

- **The Conflict**: Invoking `pgcrypto` functions like `crypt('password', gen_salt('bf', 12))` directly in SQL. Bcrypt with cost factor 12 takes ~300ms of pure CPU time by design. Under a default database statement timeout of 250ms (`CP-02`), this query will reliably fail with `canceling statement due to statement timeout`, locking database connection slots for 250ms of pure CPU block time and starving other queries.

- **The Remediation**: Perform all cryptographic hashing, salt generation, and verification at the application layer (for example, using Go's `bcrypt` package). The database should execute only a trivial, sub-1ms query to retrieve the hashed credential:

  ```sql
  SELECT hashed_password FROM users WHERE email = $1;
  ```

  Verify the password in the Go application (for example, `bcrypt.CompareHashAndPassword(hashedPassword, plaintextPassword)`). Go-level hashing runs on application CPUs, scales horizontally with application replicas, does not hold scarce database pool connections, and fails gracefully with clear application logs.

### 2. Complex Pattern Matching & Regex Parsing

- **The Conflict**: Running sequential evaluations of complex regular expressions (`~`, `~*`, `regexp_like`, `regexp_matches`) over unindexed text columns in a hot database lane. Regex parsing and compilation is highly CPU-bound. Sequential regex checks over millions of rows will instantly consume database CPU cores and trip statement timeouts.

- **The Remediation**: Use `tsvector`/GIN full-text search or trigram search (`pg_trgm`/GiST) for filtering at the database boundary. If complex regex transformation or schema extraction is required, fetch candidates using indexed SQL fields first, and perform the final regex parsing or manipulation in the Go/Rust application.

### 3. JSON/XML Schema Validation & Complex Transformations

- **The Conflict**: Implementing JSON schema validation, deep recursive JSON path traversals (`jsonb_to_recordset`), or complex XML conversions in database triggers and functions. Parsing, validating, and mutating complex document formats in the DB consumes massive amounts of database CPU and memory allocator overhead.

- **The Remediation**: Validate, structure, and serialize document payloads in the application layer. The database should only store fully validated JSONB, or extract key queryable attributes into dedicated relational columns.

### 4. Heavy Spatial / Distance Computations

- **The Conflict**: Calculating exact distances or intersections between complex polygons (for example, PostGIS `ST_Distance` or `ST_Contains`) over large datasets without spatial indexes or pre-filtering. Calculating spatial geometric relations on complex shapes is extremely float-compute intensive.

- **The Remediation**: Always pair spatial operator predicates with the bounding-box overlap operator (`&&`) and ensure a spatial GiST index is defined on geometry fields. If exact, high-precision geo-computations are needed, perform coarse-grained bounding-box filtering in SQL first, then run high-fidelity geometric calculations in the application layer (for example, utilizing a fast native Rust/WASM library).

### 5. Intensive Mathematical / Financial Calculation Loops

- **The Conflict**: Computing amortization schedules, financial forecasts, Monte Carlo simulations, or multi-step statistical projections inside database triggers or PL/pgSQL procedural code.

- **The Remediation**: Implement state-machines and calculation loops in Go or Rust. Fetch the required inputs via simple database queries, compute the calculations in memory, and save the final values in a single database transaction.

### 6. UUID/Key Generation in High-Volume Ingest

- **The Conflict**: Forcing PostgreSQL to generate UUIDs (`uuid_generate_v4()`) during high-frequency bulk insert paths, which introduces unnecessary DB CPU overhead and creates transaction lock contention.

- **The Remediation**: Generate UUIDs (V4 or V7) in the Go application layer and supply them as part of the `INSERT` payload. This ensures the application knows the record identifiers prior to writing them, simplifies idempotency keys, and keeps the database focused purely on write durability.

## Security and compliance

1. Least-privilege DB users per environment. Runtime roles should not own schema objects or run DDL.
2. No credentials in repository.
3. Encrypt transport and implement automated backups (Daily snapshot + Point-In-Time Recovery for production) validated by periodic restore tests.
4. Audit high-risk mutations and policy decisions.
5. Lock down `search_path`, extension installation, function execution privileges, and `SECURITY DEFINER` usage for application roles.
6. For high-risk shared-database multi-tenancy, prefer DB-enforced tenancy controls (for example, RLS or audited security-barrier views) when app-only scoping is too easy to bypass.

## Delivery checklist

1. Migration reset passes from clean database.
2. Integration tests cover new schema behavior.
3. Rollback path validated for seed/data changes.
4. Bootstrap from clean DB must exercise real recurring ingest paths, including duplicate document uploads and recurring business events.
5. Schema/docs updated in same change set.
6. Integration tests cover tenant-isolation, race/duplicate prevention, and sensitive-token storage behavior where applicable.
7. The offline SQL contract check passes (`scripts/checks/sql_contract_alignment_check.go`).

## Offline SQL contract alignment

The check reads `migrations/*.up.sql` and the Go source. It does not need a database. It adds no runtime layer.

The check finds these problems:

- A `SELECT` or `RETURNING` column that is not in the migration table.
- `Scan` destinations in a different order than the projected columns.
- `INSERT` or `UPDATE` arguments in a different order than the target columns.
- An `INSERT` that omits a `NOT NULL` column that has no `DEFAULT`.
- A skipped `$N` placeholder, or a column count that does not match the values.
- `ON CONFLICT` columns or `EXCLUDED` references that do not exist.
- An `UPDATE` or `DELETE` statement without a `WHERE` clause.
- Hermes `IndexedFields`, `projectionSources`, or `projectedFields` that name unknown tables or columns.
- A `.down.sql` file that drops tables that no `.up.sql` file creates.

`database_practices_check.sh` and `sql_prepare_check.sh` run the check. When `DATABASE_URL` is set, `sql_prepare_check.sh` also prepares each statement against the live schema.

NOTE: Use the same name for a scan destination and its column. For example, scan `u.email` into `&user.Email`. The check matches names to find swaps.

To accept a statement that the check cannot parse, put `// cp:allow-sql-shape <reason>` on the call line or on the line above it.

## Field OS observation (2026-02-16)

1. Keeping only three active migration groups is fast, but it increases risk of schema/seed drift while files are edited in place.
2. Add an explicit pre-merge gate that runs a clean bootstrap (`schema -> system seed -> demo seed`) so seed references fail early if column/constraint names diverge.
3. Org-scoped table indexes should be audited continuously; adding domains without matching org predicates causes avoidable contention under recurring load.

## Merchant hub load observation (2026-05-09)

1. Product-layer slowness can come from query shape even when Foundation dispatch is nanosecond-fast. Measure DB-backed domain flows separately from pure dispatch.
2. Dashboard reads must not recompute live aggregates from transactional tables under normal navigation. Use compact read models, counter shards, or materialized refreshes.
3. A single merchant-wide counter row can become a write-contention point during shared-merchant bursts. If exact hot counters are required, shard them by deterministic business key and sum a bounded shard set on read.
4. Do not add synchronous read-model writes to command paths unless the visible state truly requires them. Invoice creation should stay minimal; terminal payment transitions may update operational counters.
5. Load harnesses must propagate pool settings into the actual startup path. `TEST_DB_MAX_CONNS` is not useful if `DB_MAX_CONNS` remains pinned to a smaller runtime default.
6. Scaffolded workers should apply `database.ApplyPoolOptions` to raw `pgxpool.Config` values so River and app RuntimeStore paths share the same connection, cache, and statement-timeout budgets.
7. Failed load steps must report a bounded sample error. A percentage without the representative SQLSTATE or timeout class is not enough to correct the architecture.
8. Deadlock, lock-wait, pool-acquire, and query-timeout failures are different signals. Preserve their error classes in tests and logs.

## Ingestion observations (2026-03-26)

1. The biggest gain was not more SQL tricks; it was removing repeated lookups inside document-processing loops.
2. Batch creation improves most when both sides are addressed together: fewer round trips before insert, then batched inserts for the final write.
3. Similar-entry logic must be source-aware. A document-import duplicate rule should not accidentally catch manual entries or legitimate recurring events.
4. App-level duplicate checks are good UX, but important recurring commands still need DB-backed uniqueness.
5. Query shape matters as much as indexing. A good index can still be bypassed by a bad predicate.

## Cached State-Store Point Reads

`database.CachedStateStore` adds cache-aside point reads over any `StateStore`.
It composes the shared `cache` primitives: singleflight via `GetOrSet`
semantics, tag sweeps through `Invalidator`, and bounded per-operation
timeouts. Postgres stays the durable truth at all times.

Layering rule, evidence-backed:

1. Warm hermes partitions serve point reads fastest: about 630 ns and
   3 allocations per read (`BenchmarkHermesPointReadHotPartition`).
2. The cache layer costs about 5.6 us and 23 allocations per hit
   (`BenchmarkCachedGetHit`). It exists for callers that bypass projections,
   for cold scopes, and for cross-process sharing over Redis.
3. Never stack the cache in front of warm projection reads. That ordering
   regresses latency by roughly nine times. This is a concrete instance of the
   **Braess paradox** in queueing networks: adding an ostensibly "fast" extra
   link (a serialized network cache hop) increases equilibrium latency when the
   existing direct path (`hermes` in-process memory) has lower service time and
   zero serialization overhead.

Contracts:

- Staleness from concurrent writers is bounded by `TTL` (default one minute).
- Version-guarded refreshes stop late commits from clobbering newer values.
- Not-found results cache for `NegativeTTL` (default ten seconds).
- Every cache error degrades to a Postgres read. Reads never fail on cache.
- Bulk upserts bypass this wrapper. Call `InvalidateScope` after bulk writes.
- Values ride `json.RawMessage` opaquely. Integer precision above int64 range
  degrades identically on every lane today; wrap such numbers in raw bytes.

Allocation budgets pin these numbers in CI. `TestAllocationBudgetCachedHit`
fails when a warm hit exceeds 24 allocs/op, and the benchmarks report
`B/op` alongside ns/op. Any new hot-path layer needs the same pairing: a
`testing.AllocsPerRun` guard plus `b.ReportAllocs` benchmarks, and a measured
comparison against existing lanes before the layer is placed in front of them.
The comparison is what produced the layering rule above; without it the cache
would have silently regressed warm-partition reads by roughly nine times.

## River Queue Session Lane

Set `RIVER_DIRECT_URL` to give River a session-mode Postgres endpoint that
bypasses PgBouncer transaction pooling. Native `LISTEN/NOTIFY` then delivers
cross-node wakes, and `FetchPollInterval` returns to being a safety net.
Keep the default interval; do not relax it below the value of lost wakes.

Backlog triage uses `scripts/db_diagnostics.sh` and `scripts/deep_resource_profiler.py`.
They report sequential-read leaders, index scan ratios, cache hit ratios,
river_job state counts, and per-queue backlog from environment-supplied connection details.

River core modules pin v0.44.1. The upgrade brings PgBouncer protocol hardening,
per-queue fetch intervals, full reindex coverage, and bounded backlog deletion tooling.

### River GIN Index Anti-Pattern

The Foundation baseline excludes GIN indexes on `river_job (args)` and `river_job (metadata)`.
GIN maintenance can increase writes and vacuum work on frequently updated queues.
The pinned River API supports metadata containment filters in `JobListParams.Metadata`.
Do not assume that every consumer avoids these predicates.
Inspect actual queries, index sizes, and write costs before planning an index removal.
Use the River B-tree indexes for its standard scheduling and retention paths.
The gate warns about exact historical definitions in recognized baselines and rollback migrations.
Recognized baselines are `000001_init.up.sql`, `0001_schema.up.sql`, `000001_schema.up.sql`, and `0007_river_job_queue.up.sql`.
The gate rejects new queue GIN definitions in other forward migrations.
The compatibility warning does not authorize retaining or removing a live index.

### River Worker Retention Tiers

The River `JobCleaner` deletes finalized jobs older than configured retention periods.
24-hour job retention is acceptable for human-scale workflows like report or PDF generation.
In high-throughput event architectures, 24 hours retains 100k+ completed rows in PostgreSQL.
This dead-row accumulation bloats table heap and degrades index scans.
Foundation defaults high-frequency worker queues to 2–4 hours retention:

- `RetentionTierHuman`: 24 hours retention for human-scale tasks.
- `RetentionTierStandard`: 4 hours retention for general application tasks.
- `RetentionTierHighFrequency`: 2 hours retention for event processing, market data, and projections.

Both template clients use `RIVER_RETENTION_TIER` with a `high_frequency` default.
When `RIVER_COMPLETED_JOB_RETENTION` is absent, the selected tier controls completed retention.
A positive duration overrides completed retention on both clients.
The override does not change canceled or discarded retention.
These template files use `create` ownership.
The updater can reseed untouched files when template hashes change.
Customized files require explicit adoption in existing projects.

### Index Utilization and Swap Audit

The scaffold manifest distributes `scripts/deep_resource_profiler.py` to every profile.
Core maintains its tooling source and verifies copy parity.
Each query uses an explicit read-only transaction with a 5-second statement timeout.
Read locks use a 1-second timeout, and each client process has a 15-second deadline.
SSH arguments use shell quoting, and SQL travels through standard input.
The client ignores startup files and stops when SQL fails.
Missing cache measurements remain unknown, and reports include the database statistics reset time.
It identifies unused indexes, temp disk file spills, buffer cache hit ratios, and queue bloat.

NOTE: Read-only diagnostics still consume database resources and acquire normal read locks.
Zero scans alone do not prove that an index is unnecessary.

## The Queue Is Not A Scheduler Clock

Promoted 2026-08-25 from `future_practices_research.md` lane 8. Source: the
Pronto connector CPU runaway, `pronto_v1/docs/decisions/2026-08-23-connector-scheduling-clock.md`.

A durable queue is a crash-safety mechanism. When it is also asked to be the
clock, uniqueness rejection becomes the hot path and Postgres spends its
capacity arbitrating inserts that are thrown away. Pronto's connector scheduler
swept its catalogue every ten seconds and attempted an insert for every curated
endpoint and every bulk batch — roughly 445 uniqueness transactions per sweep,
about 3.8 million per day — with `UniqueOpts{ByArgs, ByPeriod}` rejecting the
duplicates. The remote server ran at 300% CPU.

Four rules follow, and they apply to every recurring producer.

1. **Cadence lives in the producer, not in the queue.** Keep due-times in cheap
   local state — a `nextDue` map seeded by one bulk read at startup — and submit
   only work that is actually due. A healthy sweep submits zero jobs. Uniqueness
   then guards against a crash-window double-submit, which is what it is for.

2. **Scope recurring uniqueness with an explicit `ByState`.** Verified against
   pinned `rivertype` v0.44.1, `river_type.go:633`: `UniqueOptsByStateDefault()`
   returns `available`, `completed`, `pending`, `retryable`, `running`,
   `scheduled`. With `ByArgs` against that default, one *finished* job blocks
   every future insert for the same key until it is reaped. There is no error
   and no log line — the feed simply stops after one pass. Recurring args must
   exclude the terminal states `completed`, `cancelled`, and `discarded`:

   ```go
   ByState: []rivertype.JobState{
       rivertype.JobStateAvailable,
       rivertype.JobStatePending,
       rivertype.JobStateRetryable,
       rivertype.JobStateRunning,
       rivertype.JobStateScheduled,
   },
   ```

   This is the trap under the obvious fix. Dropping `ByPeriod` and falling back
   to the defaults reads as the conservative change and silently stops
   ingestion. Enforced by `tooling/scripts/river_practices_check.sh`
   ("recurring UniqueOpts scope ByState explicitly").

3. **Bound the backlog: at most one in-flight job per key.** A `ByPeriod` lock
   is a *time* window, not a depth bound. When consumers lag and rows age out of
   the window, the next sweep no longer sees a conflicting row and refills the
   queue instead of skipping. Backlog becomes amplification rather than a
   plateau; one degraded window at Pronto produced 3.1 million duplicate rows.
   A period lock is safe only when the period exceeds the worst-case time to
   drain, which is not a property a sweep can assume.

4. **Seed due-times at startup and stagger across replicas.** An empty in-memory
   due map makes every batch due at once after a restart or failover, so
   recovery begins with a thundering herd against the database that is still
   recovering. Seed once from durable state and phase-shift sweeps per replica.

Regression coverage for rules 2 and 3 belongs in the TE-14 worker suite; the
scaffolded baseline ships `internal/worker/periodic_jobs_test.go`.

## Change Notification On The Record Store (2026-09-10)

Every Foundation project writes its domain state to one table,
`governance_state_records`. That makes it the busiest table in the deployment
and the worst available place to add per-write work.

A projection is a read model held in the process that serves it, filled by the
writes that process applied. Every other writer — the worker, a second replica,
a migration — is invisible to it. Something has to tell it. The obvious
something is a trigger calling `pg_notify`, and it is the one option that must
not be used here.

### Measured

`tooling/scripts/record_store_notify_bench.sh` runs the record store's real
upsert under rising concurrency, with a listener attached and the table reset
before every run. On PG18, 200k rows, 8 cores:

| configuration | c=1 | c=8 | c=32 | c=64 |
| --- | --- | --- | --- | --- |
| no trigger | 4,155 | 15,087 | 23,248 | **27,199** |
| `pg_notify` per statement | 3,886 | 6,532 | 5,976 | **6,027** |
| `pg_notify` per row | 4,197 | 6,199 | 5,616 | **6,028** |

Notification costs **78% of write throughput** at c=64, and the shape matters
more than the number: without it the table scales with concurrency, and with it
throughput is flat from c=8 onward. That is not resource exhaustion. Committing
a transaction that called `NOTIFY` takes a global exclusive lock, so those
commits serialize — which is why the loss is invisible in CPU and I/O, and why
it looks like the database has stopped rather than slowed.

Note the second and third rows are the same. Moving the trigger from per-row to
per-statement changes how many notifications are sent and not how many
*transactions notified*, and the lock is taken per committing transaction. The
common advice to "batch your notifications" only helps when batching removes
transactions from the notifying set — which a trigger, by construction, cannot
do. The upstream fix landed for PG19; nothing before it has it.

Triggers themselves are not the problem. The same benchmark with the trigger
bodies emptied of `pg_notify` measures within noise of no trigger at all.

### The rule

**Do not put `pg_notify` in a trigger on the record store.** Do not put one on
any table on a hot write path. If a projection needs to know that a scope
moved, the writer says so, on the bus the deployment already runs:
`RuntimeStoreOptions.OnCommandWrite` is that seam.

Consequences worth stating plainly:

- **The application already knows what it wrote.** Deriving that from the
  database is paying to rediscover it, on the commit path, in the one place
  where contention is most expensive.
- **The announcement is a hint, never data.** It carries a scope, no records.
  Losing one costs time, not correctness, because the cursor read behind it
  reads everything since the cursor whenever it next runs.
- **Convergence writes must not be announced.** A replica that rebroadcasts
  what it just converged turns a fan-out lane into an echo chamber whose
  traffic grows with the square of the fleet. The store excludes
  `MirrorSweeper` writes for exactly this reason.
- **Keep a slow reconcile.** Signals cover what the application writes; a
  migration or an admin `UPDATE` announces nothing. A minute is ample, and it
  is cheap: see below.

### Wire it with `hermes.ScopeSignal`, not by hand

The seam is three lines, and every one of them has a way to be wrong that looks
like it works. `hermes.ScopeSignal` is the assembled lane, so a project gets the
answers rather than the questions:

```go
signal, err := hermes.NewScopeSignal(hermes.ScopeSignalOptions{Bus: bus})
store, err := hermes.WrapRuntimeStore(db, hermes.RuntimeStoreOptions{
    OnCommandWrite: signal.OnCommandWrite,
})
sweeper, err := hermes.NewMirrorSweeper(store, hermes.MirrorSweepOptions{Interval: time.Minute})
_ = sweeper.AddScopeSource("menu", "dishes", dishesChangedSince)
_ = sweeper.AddScopeDeleteRecordSource("menu", "dishes", dishTombstonesSince)
err = signal.Converge(sweeper)   // subscribe, after the sources exist
go sweeper.Run(ctx)
```

What that buys, in the order these bite:

- **Neither end blocks the goroutine that reached it.** `OnCommandWrite` runs on
  the writer's goroutine right after commit, so announcing hands a scope name to
  a buffered channel and returns — no commit waits on Redis. Receiving runs on
  the one goroutine a bus dispatches every subscription from, so converging
  flags a source (`MirrorSweeper.Notify`) and returns — no bus dispatch waits on
  Postgres. Sweeping inline in a subscriber puts a database round trip in front
  of every other event that process was about to handle.
- **A burst costs one announcement and one sweep, not one of each per write.**
  A hint carries no data, so a second copy of one says exactly what the first
  already said: writes to a scope whose announcement is still in flight are
  folded into it, and signals arriving while a sweep runs collapse onto the flag
  it left, because the sweep that follows reads everything past the cursor
  anyway. Every replica receives every announcement, so without both, a burst of
  *k* writes puts *k* messages on the channel and *k* queries on each of *n*
  processes.
- **The two halves cannot disagree about a name.** `AddScopeSource` registers
  under the name `DefaultScopeSourceName` derives, so a source registered under
  one name and woken under another — which converges nothing while every part
  looks correct alone — is not expressible. Hard deletes converge through the
  tombstone source under its own name, which the announcement knows to use.
- **The identity is random, not a clock.** Two processes started together on one
  host can read the same clock, and two nodes sharing an id each mistake the
  other's announcements for an echo of their own and skip them.
- **The payload is materialized before it is read.** A bus materializes an
  envelope's metadata on receipt and leaves the payload as bytes. Reading
  through the nil payload yields empty strings rather than an error, so a
  subscriber that skips `MaterializePayload` silently discards every message.

`ScopeSignal.Stats()` and `MirrorSweeper.Stats()` are how a working lane is told
from one that looks like it: `Announced` and `Received` rising, `Unroutable` and
`Dropped` flat at zero, and `Signalled` above zero on a process that converged
something — a converged write with `Signalled` still at zero means the timer
did it and the signal lane is dead.

Set `Interval` for staleness tolerance, not latency. With signals wired it is no
longer how long a change takes to arrive; it is the backstop for writers the
application never saw.

### Polling was never the load problem

Worth recording because it is the opposite of what everyone assumes. A sweeper
polling ten sources every two seconds cost **11 transactions/second idle —
0.04%** of what the same table sustains. Moving to signals with a 60-second
reconcile took that to **1.0/second, 0.004%**.

So the case for removing the poll is not load. It is latency: a change made by
another replica waited for the next tick. Measured on the same deployment, a
write on one process became visible on another in **11ms** with signals, against
**60,027ms** on the reconcile timer alone. Optimize the poll interval for
staleness tolerance, not for database load, and do not accept a commit-path cost
to remove a poll that was costing four hundredths of a percent.

### If you need every out-of-band write immediately

Logical replication is the only mechanism that carries every writer at no cost
to the commit path, since the WAL is written regardless. It is also the most
operationally demanding: `wal_level=logical` needs a restart, and a stalled
replication slot retains WAL until the disk fills. Prefer one consumer feeding
the bus over one slot per replica. Unmeasured here — the benchmark environment
could not be restarted — so treat the write-path cost of `wal_level=logical` as
an open question rather than a settled one.

## Commit-Ordered Change Cursors (2026-11-11)

A cursor over a value that a transaction assigns before it commits can skip a
row forever. The time cursor `updated_at > cursor` has this defect, because
`updated_at = NOW()` is the START time of the writing transaction.

1. Transaction A starts at t=10 and writes a row.
2. Transaction B starts at t=11, writes a row, and commits.
3. The sweep reads B and moves the cursor to 11.
4. A commits with `updated_at = 10`. No later sweep reads it.

`TestTimeCursorSkipsLateCommitLive` in `server-kit/go/hermes` reproduces this
on PostgreSQL 18. A `BIGSERIAL` cursor (`id > cursor`) fails the same way.

### The rule

Read change sources by transaction ID, not by time or sequence:

- Stamp each row with `change_xid xid8 NOT NULL DEFAULT pg_current_xact_id()`.
  A `BEFORE INSERT OR UPDATE` trigger with `foundation_stamp_change_xid()`
  keeps it current. The template migration installs the function;
  `database.ChangeXIDTriggerSQL` holds the same text.
- Read the horizon first with `database.CommitHorizon`. It returns
  `pg_snapshot_xmin(pg_current_snapshot())`, the oldest ID still in progress.
- Read rows with `change_xid >= cursor AND change_xid < horizon`, then move the
  cursor to the horizon.

Every ID below the horizon has committed or aborted, so no row can appear
below it later. A transaction gets its ID at its first write, not at its
start, so a slow transaction that writes late still lands above the horizon.

`hermes.MirrorSweeper.AddCommitSource` and `AddScopeCommitSource` implement
this. Set `MirrorSweepOptions.CommitHorizon`. One commit source carries both
upserts and hard deletes for a scope. Visit changes in `change_xid` order,
deletions first at an equal ID.

CAUTION: a long transaction holds the horizon back. Rows wait for it; they are
not lost. Keep `idle_in_transaction_session_timeout` and `transaction_timeout`
set, as the delay is as long as the longest open transaction.

NOTE: `CommitHorizon` uses `xmin`, never `xmax`. `pg_snapshot_xmax` is the next ID to assign, and running writers sit below
it. The live test fails when the horizon query uses `xmax`.

The time lane (`AddSource`, `ChangedSince`) stays for tables that cannot take a
new column. Its cursor holds the WARNING above. Move a source to the commit
lane when you next touch its migration.

## Event Log Archive And Pruning (2026-11-11)

`foundation_event_log` is the outbox. It is not a history. Before this change,
published rows stayed in it forever.

`eventlog.Maintain` runs one bounded pass. It reads settled rows older than
`Retention` (default 24 hours) in ID order, writes them to a daily archive
file, and deletes them. A row is settled when it is published or it reached
`MaxAttempts` (a dead letter). Unsettled rows are never archived or deleted,
however old. The DELETE repeats the settled and cutoff conditions, so a row
reset between the read and the delete stays.

### Daily archive files

Each file holds rows of one UTC day and is named by that day:

```text
eventlog/2026-11-10/2026-11-10_120-4810.fea.zst
```

A quiet day is one file. A busy day is split every `ChunkRows` rows (default
20,000). The ID range keeps names unique and stable, so a retry after a crash
rewrites the same file. `MaxChunks` (default 64) bounds one run, and
`Remaining` reports work left over.

A file keeps the binary envelope (which already carries correlation,
metadata, schema, and timestamp), the ID, `created_at`, `event_id`,
`event_type`, `organization_id`, and a published or dead-letter flag. It drops
claims, attempts, errors, and the JSONB metadata copy. It is zstd-compressed
and carries a SHA-256 digest. `eventlog.ReadArchive` decodes it under a size
bound.

Use `DirArchiveSink` for local files, or `ArchiveSinkFunc` around
`objectstore.Store.PutBytes` with `eventlog.ArchiveContentType`. A sink must be
durable before it returns, because the rows are deleted after it returns.

WARNING: `Maintain` refuses to run without a sink. `DiscardWithoutArchive`
deletes facts with no copy. Set it only on purpose.

### Why the table is not partitioned

Partitioning was built, measured, and removed:

- A unique constraint on a partitioned table must include the partition key.
  `UNIQUE (event_id, created_at)` does not stop a replay, because the replay
  has a new `created_at`. The plain table keeps `event_id` globally unique.
  `TestEventIDStaysUniqueLive` guards it.
- With a one-day window, the table holds about one day of rows. A bounded
  DELETE of a day's rows is cheap, and autovacuum keeps up.
- Each live partition adds lock and planning cost to the relay's claim query.
  pgbench, `-M prepared`, 300,000 rows: a plain table took 5 to 7.7 ms per
  128-row claim, 11 partitions took 4.3 to 6.1 ms, and 39 partitions took
  7.9 to 15.6 ms.

Consider partitioning again only when one day's volume makes the DELETE and
its vacuum expensive. Partition on a key that a replay keeps, such as the
envelope timestamp, or uniqueness is lost.

### Worker wiring

`eventlog.RegisterMaintenance` registers the job on the worker engine and
returns its River periodic job. The template worker main calls it before
`engine.AddToWorkers`. The managed patch `worker_eventlog_maintenance` adds the
same call to existing apps. A worker main without the canonical shape is left
alone and reported as a manual step.

`statemachine.RegisterReplayAudit` uses the same convention for the state
machine lane. See `state_machine_lane.md` and the package doc of
`server-kit/go/worker`.

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `EVENTLOG_ARCHIVE_DIR` | empty (off) | Directory for archive files. Use a durable volume. |
| `EVENTLOG_RETENTION` | `24h` | Settled rows younger than this stay. Minimum `1h`. |
| `EVENTLOG_MAINTENANCE_INTERVAL` | `1h` | Time between passes. Minimum `1m`. |
| `EVENTLOG_ARCHIVE_UNPUBLISHED` | `false` | Archive rows no relay published. |

A malformed value stops the worker at startup. It never falls back to a
default, because a typo in retention must not delete rows early. Each tick
carries a key for its own period, so the engine's replay guard never skips the
next tick.

WARNING: set `EVENTLOG_ARCHIVE_UNPUBLISHED=true` only for an app with no relay,
where the event log is an audit record that nothing publishes. With a relay,
it removes rows the relay has not published yet. Without it, an app with no
relay keeps every row, because no row ever becomes settled.

Run `Maintain` from one scheduled worker. A second concurrent run only repeats
work. Existing apps need no migration: the table shape did not change.

## Context-aware shared cache loads

`cache.GetOrSetContext` adds bounded construction without another value cache.
Existing `GetOrSet` and `Config` contracts remain unchanged.
`cache.NewWithLoadPolicy` configures construction timeout, concurrent keys, and callers per key.
Nonpositive policy fields select five seconds, 64 keys, and 64 callers.
These limits govern construction ownership, not ingress rate.
Capacity rejection returns `ErrLoadBusy`. Conflicting result types return `ErrLoadType`.
Loader panics return `ErrLoadExecution` without panic data.

Each caller retains its cancellation and deadline.
Shared work retains the first caller's context values and uses its own bounded deadline.
The final departing caller cancels the work.
Loaders must honor their supplied context. A stalled loader retains its slot until it returns.
Failed, cancelled, and expired loads do not publish late results.
Writes already dispatched follow the backend cancellation contract.
Cache read or write failures preserve the source fallback.
Source failures remain failures and do not create negative entries.
Nil interface and pointer results retain their declared type.
Use separate policy choices for confirmed absence and dependency failure.

Scope keys by organization, authorization view, payload type, and source generation where needed.
Use PostgreSQL for durable authority and Hermes for validated projections.
Preserve snapshot generation times across cache layers. Cache warming must not restart freshness.
Consult existing residency before fetching or decoding payload bytes.
Do not use shared read construction for mutations or strict authorization decisions.

`loader_test.go` covers cancellation, coalescing, capacity, timeout, failure, type conflicts, and late publication.
Warm reads retain the three-allocation budget enforced by `TestContextLoaderWarmAllocationBound`.

The local warm-read comparison used an Apple M1 Pro and Go 1.26.9.
Three 300-millisecond samples retained three allocations and 165 bytes for both loader APIs.
These allocation results do not establish a production latency improvement.
