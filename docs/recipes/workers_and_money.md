# Recipe 3: Background Workers, Scheduling Clocks, And Money Boundaries

Status: v1.0
Date: 2026-11-18
Owner: Platform Architecture
Validation Tier: Tier 2 for ordinary River workers; Tier 1 for money, billing, ledger, or payout flows

Use this recipe for durable async jobs, recurring sweeps, deferred workflows, and payment or settlement logic.
Production lineage: Pronto connector scheduling clock incident (2026-08-23), ChooseChow account deletion grace period (2026-09-10), and ChooseChow Paystack split payout settlement (2026-10-02 and 2026-11-02).

---

## Part 1: Durable River Workers

Register workers in `internal/worker/registry.go` and periodic sweeps in `internal/worker/periodic_jobs.go`.

1. Keep queue concurrency configurable via environment variables (`QUEUE_WORKERS_DEFAULT`, `QUEUE_WORKERS_PROCESSING`, `QUEUE_WORKERS_SCHEDULED`).
2. Bound every job with explicit `MaxAttempts`, a finite context timeout (`worker.DetachedContextWithTimeout`), and idempotent state checks.
3. Preserve correlation IDs and tenant scope inside job args and inject them back into `ctx` before logging or emitting terminal events.
4. Keep background DB connections on `database.RuntimeLaneBackground` so slow worker queries never starve request handlers.

---

## Part 2: High-Frequency Scheduling Clocks (The Pronto 300% CPU Trap)

**CAUTION**: Never run a tight periodic ticker (for example, every 10 seconds) that attempts a River `Insert` for every catalog item and relies on `UniqueOpts{ByArgs, ByPeriod}` to skip duplicates. When workers lag, Postgres burns CPU arbitrating millions of throwaway uniqueness transactions per day.

Split responsibility cleanly:

1. **In-memory cadence gate**: Keep a bounded `key -> nextDue` map in the scheduler process so non-due items skip with zero allocations and zero DB round trips.
2. **River as in-flight safety net**: Deduplicate concurrent replicas using `UniqueOpts` restricted **explicitly to non-terminal states**:

```go
var nonTerminalUniqueStates = []rivertype.JobState{
	rivertype.JobStateAvailable,
	rivertype.JobStateScheduled,
	rivertype.JobStatePending,
	rivertype.JobStateRetryable,
	rivertype.JobStateRunning,
}
```

**WARNING**: River's default unique state set includes `completed`. Using `ByArgs` with default unique states causes a finished job to block future inserts for the same key until job reaping. Always pin a regression test (`TestUniqueStatesExcludeTerminalStates`).

For coarse deferred workflows (for example, 30-day account deletion grace periods), store `scheduled_for TIMESTAMPTZ` in PostgreSQL and run a coarse periodic River sweep with idempotent transitions.

---

## Part 3: Money, Fees, And Payout Settlement (Tier 1)

Any change touching `money/`, checkout pricing, provider splits, wallets, or payout releases is **Tier 1**.

Follow five mandatory boundaries:

1. **Checked integer minor units only**: Represent every monetary value with `server-kit/go/money` or `int64` minor units plus explicit currency code. Never use floating-point types.
2. **Derive balances from append-only entries**: Record refunds, fees, and adjustments as immutable ledger rows and compute outstanding owed amounts (`SUM(amount_minor)`) rather than maintaining mutable shadow totals that drift.
3. **Fail closed at split time**: Confirm destination bank or subaccount identity before routing a split. If confirmation is absent or mismatched, route into an explicit `platform_hold` state visible to operations rather than sending funds to an unverified account.
4. **Never project payment secrets or bank details**: Exclude payout bank tables, provider tokens, and full account numbers from Hermes projections. Return only masked last-four digits in authorized API responses.
5. **Preserve legal ledger history on erasure**: On account deletion, delete live bank details while retaining immutable financial ledger rows required for audit.

---

## Verification

```bash
make check-river-practices
make check-go-concurrency-practices
make check-fast
```

For Tier 1 money or billing changes, also add idempotent duplicate-webhook tests, cross-tenant negative tests, and overflow/rounding unit tests.
See [Coding Practices](../coding_practices.md) and [Go Concurrency Practices](../go_concurrency_bug_practices.md) when escalating.
