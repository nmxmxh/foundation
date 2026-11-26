# Group commit evidence: 2026-11-24

## Question

Many requests each write one small row. Does merging those writes into shared
transactions raise throughput while each acknowledgement stays durable?
The question came from a single-node Go and SQLite design that batches writes
every 15 ms or 64 rows. This record adapts that design to PostgreSQL.

## Rig

- Apple M1 Pro, eight cores. Docker Desktop with six virtual CPUs.
- `postgres:18` (18.7) on a named Docker volume, not tmpfs.
  `fsync=on`, `synchronous_commit=on`, `wal_sync_method=fdatasync`, `shared_buffers=512MB`.
- The client runs on the host. Each round trip crosses the Docker network (about 0.5 to 1 ms).
- Each lane runs a closed loop for 5 seconds. Each caller writes one row, waits for the acknowledgement, and repeats.
- Each lane uses one pgx pool with at most 32 connections.
- Every lane checks that acknowledged rows equal stored rows. All runs matched with zero errors.

CAUTION: the Docker network round trip inflates the cost of each statement. On a
host with a local socket, the gap between lanes is smaller. Repeat on the
deployment shape before you set production defaults.

## Lanes

| Lane | Meaning |
| --- | --- |
| `autocommit` | One `INSERT` per request, autocommit. The default shape today. |
| `autocommit_6_writers` | The same, with at most six concurrent writers. |
| `group_15ms_64` | One writer waits up to 15 ms for 64 rows, then commits one multi-row `INSERT`. The source design. |
| `group_adaptive` | One writer takes every row that is already queued (up to 512) and commits. It never waits. |
| `group_adaptive_2w` | The same with two writers. |
| `autocommit_sync_off` | `autocommit` with `synchronous_commit=off`. The acknowledgement is not durable. |
| `autocommit_commit_delay` | `autocommit` with `commit_delay=1000` and `commit_siblings=5`. |
| `group_committer_prod` | `database.GroupCommitter` with defaults: one explicit transaction per batch. |
| `group_committer_prod_implicit` | `database.GroupCommitter` with `ImplicitTransaction`: one autocommit statement per batch. |

## Prototype matrix

| Lane | Callers | Rows/s (run 1 / run 2) | p50 ms | p99 ms | Rows per commit | WAL B/row |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `autocommit` | 16 | 9,739 / 11,491 | 1.40 | 6.01 | 1.0 | 213 |
| `autocommit_6_writers` | 16 | 5,926 / 6,185 | 2.54 | 5.99 | 1.0 | 211 |
| `group_15ms_64` | 16 | 884 / 874 | 17.88 | 22.82 | 16.0 | 172 |
| `group_adaptive` | 16 | 15,167 / 13,545 | 0.99 | 2.33 | 8.0 | 178 |
| `group_adaptive_2w` | 16 | 13,534 / 16,111 | 1.00 | 4.36 | 5.3 | 180 |
| `autocommit_sync_off` | 16 | 18,582 / 15,274 | 0.80 | 1.95 | 1.0 | 213 |
| `autocommit_commit_delay` | 16 | 6,934 / 6,727 | 2.33 | 5.32 | 1.0 | 212 |
| `autocommit` | 64 | 17,432 / 16,659 | 3.43 | 7.76 | 1.0 | 213 |
| `autocommit_6_writers` | 64 | 6,603 / 4,454 | 9.26 | 16.41 | 1.0 | 212 |
| `group_15ms_64` | 64 | 75,060 / 65,639 | 0.75 | 2.65 | 64.0 | 174 |
| `group_adaptive` | 64 | 45,510 / 50,417 | 1.17 | 6.33 | 32.5 | 174 |
| `group_adaptive_2w` | 64 | 51,431 / 61,869 | 1.05 | 4.41 | 21.2 | 175 |
| `autocommit_sync_off` | 64 | 18,579 / 20,721 | 2.90 | 10.95 | 1.0 | 213 |
| `autocommit_commit_delay` | 64 | 11,100 / 11,763 | 5.51 | 11.44 | 1.0 | 215 |
| `autocommit` | 256 | 11,792 / 16,956 | 19.78 | 52.99 | 1.0 | 213 |
| `autocommit_6_writers` | 256 | 5,152 / 6,546 | 47.15 | 82.37 | 1.0 | 211 |
| `group_15ms_64` | 256 | 80,041 / 81,655 | 2.94 | 7.95 | 64.0 | 174 |
| `group_adaptive` | 256 | 136,503 / 126,494 | 1.80 | 4.93 | 156.7 | 174 |
| `group_adaptive_2w` | 256 | 159,376 / 183,704 | 1.39 | 5.04 | 85.3 | 174 |
| `autocommit_sync_off` | 256 | 15,937 / 23,939 | 12.69 | 70.86 | 1.0 | 213 |
| `autocommit_commit_delay` | 256 | 11,445 / 11,318 | 21.60 | 37.58 | 1.0 | 212 |

## Production type

| Lane | Callers | Rows/s (run 1 / run 2) | p50 ms | p99 ms | Rows per commit | WAL B/row |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `autocommit` | 16 | 12,297 / 12,815 | 1.21 | 3.26 | 1.0 | 213 |
| `group_adaptive_2w` | 16 | 17,701 / 17,751 | 0.84 | 1.97 | 5.3 | 181 |
| `group_committer_prod` | 16 | 8,393 / 8,423 | 1.84 | 4.00 | 5.3 | 180 |
| `group_committer_prod_implicit` | 16 | 17,950 / 17,832 | 0.84 | 1.91 | 5.3 | 180 |
| `autocommit` | 64 | 18,018 / 16,917 | 3.37 | 7.39 | 1.0 | 213 |
| `group_adaptive_2w` | 64 | 66,332 / 63,557 | 0.92 | 1.90 | 21.2 | 175 |
| `group_committer_prod` | 64 | 31,594 / 31,716 | 1.94 | 4.12 | 21.3 | 175 |
| `group_committer_prod_implicit` | 64 | 63,698 / 50,597 | 0.94 | 2.53 | 21.2 | 175 |
| `autocommit` | 256 | 17,641 / 17,359 | 13.71 | 26.17 | 1.0 | 213 |
| `group_adaptive_2w` | 256 | 200,370 / 189,865 | 1.14 | 3.83 | 83.6 | 197 |
| `group_committer_prod` | 256 | 111,212 / 93,080 | 2.15 | 5.84 | 85.7 | 174 |
| `group_committer_prod_implicit` | 256 | 206,681 / 174,789 | 1.14 | 3.31 | 83.4 | 174 |

## Findings

1. Adaptive group commit with durable acknowledgements is about 10 times
   `autocommit` at 256 callers and about 3.5 times at 64 callers. The p99 latency also falls.
2. The fixed 15 ms window fails when callers wait for an acknowledgement. At 16
   callers it reaches 880 rows/s with an 18 ms median, because a batch rarely
   fills and every row waits for the timer. Adaptive batching never waits.
3. fsync is not the limit on this rig. `synchronous_commit=off` cuts WAL fsyncs
   from about 8,000 to 28 per lane, but throughput rises by only 1.2 to 1.5 times.
   The cost is per-statement and per-transaction overhead. Group commit removes it.
4. `commit_delay` lowers throughput at every level. Do not use it for this workload.
5. Six writers cap single-row autocommit at about 6,000 rows/s. The six-writer
   result from 2026-09-24 was measured on batched writes, and does not apply to single-row writes.
6. Group commit writes about 18% less WAL per row (213 to 174 bytes).
7. An explicit transaction per batch halves the gain: `BEGIN` and `COMMIT` add two
   round trips. A flush that is one statement must set `ImplicitTransaction`.


## Hot-row debits

Each request debits one account and appends a ledger row. The guard keeps every
balance at zero or above. Three shapes:

| Lane | Shape |
| --- | --- |
| `tx_lock_check_update` | `BEGIN`, `SELECT ... FOR UPDATE`, check in Go, `UPDATE`, `INSERT`, `COMMIT`. |
| `cte_autocommit` | One guarded statement: `UPDATE ... WHERE balance >= $2` feeding the ledger `INSERT`. |
| `group_pipeline` | `GroupCommitter` sends the guarded statements as one pgx batch, sorted by account. Two writers. |
| `group_pipeline_1w` | The same with one writer. |

| Lane | Accounts | Callers | Debits/s (run 1 / run 2) | p50 ms | p99 ms |
| --- | ---: | ---: | ---: | ---: | ---: |
| `tx_lock_check_update` | 1 | 64 | 721 / 759 | 73.44 | 252.95 |
| `cte_autocommit` | 1 | 64 | 3,192 / 3,193 | 16.82 | 58.19 |
| `group_pipeline` | 1 | 64 | 37,310 / 40,966 | 1.58 | 4.03 |
| `group_pipeline_1w` | 1 | 64 | 30,280 / 31,049 | 2.02 | 4.13 |
| `tx_lock_check_update` | 1 | 256 | 750 / 778 | 325.75 | 500.38 |
| `cte_autocommit` | 1 | 256 | 3,255 / 3,269 | 75.41 | 113.25 |
| `group_pipeline` | 1 | 256 | 59,145 / 59,336 | 4.09 | 8.31 |
| `group_pipeline_1w` | 1 | 256 | 45,639 / 45,873 | 5.72 | 10.43 |
| `tx_lock_check_update` | 16 | 64 | 4,248 / 4,234 | 14.51 | 22.95 |
| `cte_autocommit` | 16 | 64 | 13,805 / 14,334 | 4.41 | 8.37 |
| `group_pipeline` | 16 | 64 | 40,233 / 41,537 | 1.51 | 3.16 |
| `group_pipeline_1w` | 16 | 64 | 30,966 / 31,408 | 1.96 | 4.33 |
| `tx_lock_check_update` | 16 | 256 | 4,204 / 4,158 | 59.74 | 81.23 |
| `cte_autocommit` | 16 | 256 | 13,923 / 14,121 | 17.88 | 25.19 |
| `group_pipeline` | 16 | 256 | 63,900 / 63,757 | 3.81 | 8.02 |
| `group_pipeline_1w` | 16 | 256 | 44,751 / 45,339 | 5.68 | 11.58 |
| `tx_lock_check_update` | 1024 | 64 | 5,000 / 4,998 | 12.25 | 22.51 |
| `cte_autocommit` | 1024 | 64 | 17,242 / 17,370 | 3.57 | 7.51 |
| `group_pipeline` | 1024 | 64 | 43,670 / 44,109 | 1.32 | 3.97 |
| `group_pipeline_1w` | 1024 | 64 | 27,309 / 20,693 | 2.11 | 6.78 |
| `tx_lock_check_update` | 1024 | 256 | 4,582 / 4,690 | 53.55 | 89.03 |
| `cte_autocommit` | 1024 | 256 | 15,650 / 16,259 | 15.15 | 37.78 |
| `group_pipeline` | 1024 | 256 | 69,847 / 61,267 | 3.58 | 8.58 |
| `group_pipeline_1w` | 1024 | 256 | 45,760 / 42,539 | 5.56 | 10.45 |

After every lane, the harness proves conservation: each acknowledged debit has
one ledger row, and each balance equals its start minus its ledger total. A
guard pass with tight balances forces rejections; no balance went below zero.

### The double-debit finding

The first run of `group_pipeline` failed conservation: 178 ledger rows had no
acknowledgement, and the balances matched the ledger. A batch waited on a row
lock past the 150 ms `hot_write` budget. The client gave up, the server
committed, and the committer retried each row alone, so each row applied twice.
The committer now retries alone only after a definite failure (a server error,
which rolls back). After an ambiguous failure, every caller gets
`ErrGroupCommitOutcomeUnknown`. `normalizePostgresOperationError` now wraps
the server error with `%w`, so `IsDefiniteFailure` can see it.
Sorting the batch by account removed the lock waits that caused the timeouts.

## UpsertRecord as a default lane

`upsert_direct` is today's `PostgresDB.UpsertRecord`. `upsert_grouped` sends
every call through a `GroupCommitter` into `UpsertRecordsBatch`.
`upsert_hybrid16` runs a call directly while 16 or fewer upserts are in flight,
and groups it above that.

| Lane | Callers | Upserts/s (run 1 / run 2) | p50 ms | p99 ms | Errors (run 1) |
| --- | ---: | ---: | ---: | ---: | ---: |
| `upsert_direct` | 1 | 1,476 / 1,289 | 0.49 | 3.96 | 0 |
| `upsert_grouped` | 1 | 1,151 / 1,124 | 0.62 | 4.53 | 0 |
| `upsert_hybrid16` | 1 | 1,416 / 1,211 | 0.55 | 4.03 | 0 |
| `upsert_direct` | 4 | 4,325 / 3,495 | 0.87 | 1.72 | 0 |
| `upsert_grouped` | 4 | 2,248 / 2,453 | 1.25 | 8.78 | 0 |
| `upsert_hybrid16` | 4 | 3,789 / 4,163 | 0.89 | 3.76 | 0 |
| `upsert_direct` | 16 | 7,092 / 9,450 | 1.80 | 8.76 | 0 |
| `upsert_grouped` | 16 | 7,556 / 7,959 | 1.67 | 8.62 | 0 |
| `upsert_hybrid16` | 16 | 7,880 / 6,601 | 1.60 | 8.23 | 0 |
| `upsert_direct` | 64 | 13,227 / 7,471 | 4.44 | 10.27 | 0 |
| `upsert_grouped` | 64 | 19,394 / 9,042 | 2.82 | 9.38 | 0 |
| `upsert_hybrid16` | 64 | 19,279 / 16,161 | 2.79 | 10.29 | 0 |
| `upsert_direct` | 256 | 10,562 / 11,734 | 20.82 | 88.01 | 93 |
| `upsert_grouped` | 256 | 32,842 / 29,755 | 7.67 | 16.20 | 0 |
| `upsert_hybrid16` | 256 | 30,218 / 29,862 | 7.79 | 23.75 | 0 |

The second run was noisy (compare `upsert_direct` at 64 callers). The pattern
held in every run: grouping costs 10 to 35% at 1 to 16 callers, and gains 1.5 to 2.8
times at 64 and 256 callers. At 256 callers the direct lane failed 93 calls on the
100 ms pool acquire budget, and the grouped lanes failed none. The hybrid keeps
most of the direct latency under light load and the grouped throughput under heavy load.


### Default hybrid lane

`PostgresDB.UpsertRecord` now runs the hybrid by default. A call runs directly
while 16 or fewer upserts are in flight on that `PostgresDB`, and joins a
`GroupCommitter` batch above that. `DB_UPSERT_GROUP_COMMIT=off` restores the direct
path. This run measures the shipped code (`upsert_default_hybrid`):

| Lane | Callers | Upserts/s (run 1 / run 2) | p99 ms (run 1 / run 2) | Errors (run 1) |
| --- | ---: | ---: | ---: | ---: |
| `upsert_direct` | 1 | 1,297 / 1,476 | 4.03 / 4.31 | 0 |
| `upsert_grouped` | 1 | 1,114 / 1,024 | 4.33 / 4.98 | 0 |
| `upsert_default_hybrid` | 1 | 1,345 / 1,359 | 3.24 / 3.90 | 0 |
| `upsert_direct` | 4 | 4,132 / 4,331 | 2.55 / 2.36 | 0 |
| `upsert_grouped` | 4 | 2,448 / 2,758 | 6.64 / 5.88 | 0 |
| `upsert_default_hybrid` | 4 | 4,113 / 4,620 | 2.62 / 1.57 | 0 |
| `upsert_direct` | 16 | 10,503 / 10,151 | 4.09 / 4.39 | 0 |
| `upsert_grouped` | 16 | 7,310 / 8,374 | 8.16 / 6.27 | 0 |
| `upsert_default_hybrid` | 16 | 8,600 / 8,199 | 6.75 / 9.25 | 0 |
| `upsert_direct` | 64 | 9,969 / 10,941 | 33.32 / 17.76 | 0 |
| `upsert_grouped` | 64 | 20,528 / 17,699 | 7.91 / 14.32 | 0 |
| `upsert_default_hybrid` | 64 | 18,088 / 21,520 | 14.29 / 8.13 | 0 |
| `upsert_direct` | 256 | 10,291 / 10,108 | 66.73 / 60.82 | 15 |
| `upsert_grouped` | 256 | 25,005 / 34,157 | 55.63 / 15.39 | 0 |
| `upsert_default_hybrid` | 256 | 29,149 / 34,784 | 27.72 / 17.43 | 0 |

At 16 callers the hybrid never groups, so the gap in this table is lane-order noise.
Three interleaved repeats at 16 callers gave 7,677 to 9,402 upserts/s for
`upsert_direct` and 8,249 to 8,782 for `upsert_default_hybrid`.
`TestUpsertLaneHybridLive` drives 2,560 calls from 128 callers through the default
path: about 99% grouped, and every returned record matched its stored row.

## Reproduce

```bash
docker run -d --name fdn-gc-research -e POSTGRES_PASSWORD=gcresearch -e POSTGRES_DB=gcresearch \
  -p 127.0.0.1:55432:5432 -v fdn_gc_research_data:/var/lib/postgresql postgres:18 \
  -c max_connections=200 -c shared_buffers=512MB
cd server-kit/go
FOUNDATION_GROUP_COMMIT_RESEARCH_URL='postgres://postgres:gcresearch@127.0.0.1:55432/gcresearch?sslmode=disable' \
  go test -count=1 -run 'TestGroupCommitResearch|TestHotRowResearch|TestUpsertLaneResearch' -v ./database
```

`GROUP_COMMIT_RESEARCH_SECONDS`, `GROUP_COMMIT_RESEARCH_CONCURRENCY`,
`GROUP_COMMIT_RESEARCH_LANES`, and `GROUP_COMMIT_RESEARCH_OUTPUT` narrow or record a run.

## Not measured

- Fire-and-forget submission, where the caller does not wait.
- A Linux host with a local socket, and PgBouncer between client and server.
