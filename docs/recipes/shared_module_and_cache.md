# Recipe 4: Shared Domain Packs And Budgeted Redis Buffers

Status: v1.0
Date: 2026-11-18
Owner: Platform Architecture
Default Validation Tier: Tier 2 (escalate to Tier 1 when changing `internal/startup/` or migrations)

Use this recipe when two or more applications share a reusable domain pack (for example, logistics), or when you add a bounded Redis read buffer in front of PostgreSQL.
Production lineage: Trotters and ChooseChow shared logistics baseline (2026-11-03).

---

## Part 1: Keep Shared Domain Packs Byte-Exact

When multiple Foundation apps install a shared domain pack (`internal/<pack>/`, proto schemas, and frontend feature slices):

1. **Upstream first, install unchanged**: Never patch installed pack files locally inside one app. Make the fix in the shared pack repository, then run the installer across consuming apps.
2. **Verify conflict-free installation**: Run the pack installer in dry-run mode and confirm zero local drift conflicts before merging.
3. **Keep app-specific wiring in `internal/startup/`**: Pass app-owned dependencies (Postgres pool, operating zones, Foundation Redis client, feature flags) through `internal/startup/<pack>.go` instead of forking pack internals.
4. **Promote platform primitives upstream**: If behavior belongs to every Foundation app (transport, resilience, database, logging), graduate it into Foundation `server-kit` rather than duplicating it in `pkg/` or a domain pack.

---

## Part 2: Three-Tier Write And Read Ordering

When a read-heavy feature needs a Redis buffer alongside Hermes and PostgreSQL:

1. **Commit to PostgreSQL first**: Always persist durable truth in PostgreSQL before publishing to Hermes or writing to Redis.
2. **Publish to Hermes and Redis second**: Populate the Redis edge buffer with an explicit short TTL (for example, 15 minutes) and an app-scoped key prefix.
3. **Fail open to misses on Redis errors**: Bound Redis read timeouts tightly (for example, 500 ms). Treat any Redis timeout or connection error as a cache miss and fall back to PostgreSQL.
4. **Skip Redis cleanly in degraded mode**: When the server falls back to the in-memory event bus without a live Redis client, skip the Redis tier automatically without failing requests.

---

## Part 3: Budget Every Redis Key Family And Sorted Set

Foundation enforces strict Redis memory bounds (`make check-redis-practices`):

- Every Redis key family must carry an explicit key prefix and TTL.
- Sorted-set members have no per-member TTL. Every file calling `ZAdd`, `ZAddMany`, or `ZIncrBy` must trim the window in the same file using `rediskit.BumpRanked` or `rediskit.TrimRankedWindow`.
- Declare every key family in `config/redis_budget.tsv` (`family`, `max_entries`, `bytes_per_entry`, bound `env:VAR` or `const:NAME`).
- Keep summed budgets within 80% of `maxmemory` in `config/redis.conf`, and keep every code/env default equal to its budget row.

---

## Verification

```bash
make check-redis-practices
make check-database-practices
make check-fast
```

Before placing any new cache layer in front of an existing lane, measure baseline allocations and prove the layered path is faster.
See [Redis Practices](../redis_practices.md) and [Database Practices](../database_practices.md) for full details.
