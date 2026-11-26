package database

// Hot-row research: many requests debit a few balances and append a ledger row.
// Run against a disk-backed, throwaway PostgreSQL:
//
//	FOUNDATION_GROUP_COMMIT_RESEARCH_URL=postgres://... go test -run TestHotRowResearch -v ./database
//
// Optional: HOT_ROW_RESEARCH_SECONDS (default 5), HOT_ROW_RESEARCH_ACCOUNTS (default 1,16,1024),
// HOT_ROW_RESEARCH_CONCURRENCY (default 64,256), HOT_ROW_RESEARCH_OUTPUT (JSON path).

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// debitSQL is one guarded statement: the balance never goes below zero, and a
// ledger row exists only when the debit applied. It returns a row only on success.
const debitSQL = `WITH d AS (
		UPDATE hr_accounts SET balance = balance - $2 WHERE id = $1 AND balance >= $2 RETURNING id)
	INSERT INTO hr_ledger (account_id, amount, correlation_id)
	SELECT d.id, $2, $3 FROM d RETURNING id`

type debitReq struct {
	account int64
	amount  int64
	corr    string
	applied bool // Set by the flush.
}

func pipelinedDebitFlush(ctx context.Context, db DBTX, batch []*debitReq) error {
	pg, ok := db.(*PostgresDB)
	if !ok {
		return errors.New("pipelined debit flush needs *PostgresDB")
	}
	// Lock rows in account order so two writers never deadlock. The sort is
	// stable, so each account keeps the arrival order of its debits.
	ordered := slices.Clone(batch)
	slices.SortStableFunc(ordered, func(a, b *debitReq) int { return cmp.Compare(a.account, b.account) })
	// One pgx batch: one pipeline, one Sync, so one implicit transaction.
	// Each statement runs in order, so the guard sees every earlier debit.
	return pg.SendBatch(ctx, func(b *pgx.Batch) {
		for _, req := range ordered {
			b.Queue(debitSQL, req.account, req.amount, req.corr)
		}
	}, func(results pgx.BatchResults) error {
		for _, req := range ordered {
			var id int64
			err := results.QueryRow().Scan(&id)
			switch {
			case err == nil:
				req.applied = true
			case errors.Is(err, pgx.ErrNoRows):
				req.applied = false
			default:
				return err
			}
		}
		return nil
	})
}

type hrResult struct {
	Lane        string  `json:"lane"`
	Accounts    int     `json:"accounts"`
	Concurrency int     `json:"concurrency"`
	Debits      int64   `json:"debits"`
	PerSec      float64 `json:"debits_per_sec"`
	P50Ms       float64 `json:"p50_ms"`
	P99Ms       float64 `json:"p99_ms"`
	Rejected    int64   `json:"rejected"`
	Errors      int64   `json:"errors"`
}

func hrEnvInts(t *testing.T, name string, def []int) []int {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	var out []int
	for _, part := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n <= 0 || n > 100000 {
			t.Fatalf("bad %s value %q", name, part)
		}
		out = append(out, n)
	}
	return out
}

func TestHotRowResearch(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_GROUP_COMMIT_RESEARCH_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_GROUP_COMMIT_RESEARCH_URL (disk-backed, throwaway database) to run hot-row research")
	}
	seconds := 5
	if raw := os.Getenv("HOT_ROW_RESEARCH_SECONDS"); raw != "" {
		seconds, _ = strconv.Atoi(raw)
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, `DROP TABLE IF EXISTS hr_ledger, hr_accounts;
		CREATE TABLE hr_accounts (id bigint PRIMARY KEY, balance bigint NOT NULL CHECK (balance >= 0));
		CREATE TABLE hr_ledger (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			account_id bigint NOT NULL,
			amount bigint NOT NULL,
			correlation_id text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	lanes := []string{"tx_lock_check_update", "cte_autocommit", "group_pipeline", "group_pipeline_1w"}
	var results []hrResult
	for _, accounts := range hrEnvInts(t, "HOT_ROW_RESEARCH_ACCOUNTS", []int{1, 16, 1024}) {
		for _, concurrency := range hrEnvInts(t, "HOT_ROW_RESEARCH_CONCURRENCY", []int{64, 256}) {
			for _, lane := range lanes {
				// Throughput pass: balances never run out.
				res := runHotRowLane(ctx, t, admin, dsn, lane, accounts, concurrency, time.Duration(seconds)*time.Second, 1<<50)
				t.Logf("%-22s accounts=%-5d c=%-4d %8.0f debits/s  p50 %7.2fms  p99 %7.2fms  rejected %d  errors %d",
					res.Lane, res.Accounts, res.Concurrency, res.PerSec, res.P50Ms, res.P99Ms, res.Rejected, res.Errors)
				results = append(results, res)
			}
		}
	}
	// Guard pass: tight balances force rejections; the invariants must hold.
	for _, lane := range lanes {
		res := runHotRowLane(ctx, t, admin, dsn, lane, 4, 64, 2*time.Second, 5000)
		t.Logf("guard %-16s debits %d rejected %d errors %d (invariants held)", res.Lane, res.Debits, res.Rejected, res.Errors)
	}
	if out := os.Getenv("HOT_ROW_RESEARCH_OUTPUT"); out != "" {
		data, _ := json.MarshalIndent(results, "", "  ")
		if err := os.WriteFile(out, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func runHotRowLane(ctx context.Context, t *testing.T, admin *pgxpool.Pool, dsn, lane string, accounts, concurrency int, duration time.Duration, balance int64) hrResult {
	t.Helper()
	if _, err := admin.Exec(ctx, "TRUNCATE hr_ledger, hr_accounts"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "INSERT INTO hr_accounts SELECT g, $1 FROM generate_series(1, $2::bigint) g", balance, accounts); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns, cfg.MinConns = 32, 8
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	db := WrapPostgresPool(pool, DefaultPoolOptionsFor(RuntimeLaneHotWrite))

	var committer *GroupCommitter[*debitReq]
	if strings.HasPrefix(lane, "group_pipeline") {
		var logged atomic.Int32
		flush := func(ctx context.Context, db DBTX, batch []*debitReq) error {
			err := pipelinedDebitFlush(ctx, db, batch)
			if err != nil && len(batch) > 1 && logged.Add(1) <= 3 {
				t.Logf("batch of %d failed: %T: %v", len(batch), err, err)
			}
			return err
		}
		writers := 2
		if lane == "group_pipeline_1w" {
			writers = 1
		}
		committer, err = NewGroupCommitter(db, flush, GroupCommitOptions{ImplicitTransaction: true, Writers: writers})
		if err != nil {
			t.Fatal(err)
		}
	}
	var applied, rejected, failed atomic.Int64
	latencies := make([][]time.Duration, concurrency)
	runCtx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	var wg sync.WaitGroup
	start := time.Now()
	for w := range concurrency {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			local := make([]time.Duration, 0, 4096)
			for seq := 0; runCtx.Err() == nil; seq++ {
				req := &debitReq{account: int64(seq*concurrency+w)%int64(accounts) + 1, amount: int64(seq%9 + 1), corr: fmt.Sprintf("d-%d-%d", w, seq)}
				began := time.Now()
				err := hotRowDebit(context.Background(), lane, pool, committer, req)
				if err != nil {
					if failed.Add(1) <= 3 {
						t.Logf("%s accounts=%d error: %T %v", lane, accounts, errors.Unwrap(err), err)
					}
					continue
				}
				if req.applied {
					applied.Add(1)
				} else {
					rejected.Add(1)
				}
				local = append(local, time.Since(began))
			}
			latencies[w] = local
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)
	if committer != nil {
		if err := committer.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if committer != nil {
		t.Logf("%s accounts=%d committer stats %+v", lane, accounts, committer.Stats())
	}
	checkHotRowInvariants(ctx, t, admin, lane, accounts, balance, applied.Load())
	var all []time.Duration
	for _, l := range latencies {
		all = append(all, l...)
	}
	slices.Sort(all)
	pct := func(p float64) float64 {
		if len(all) == 0 {
			return 0
		}
		return float64(all[min(len(all)-1, int(float64(len(all))*p))].Microseconds()) / 1000
	}
	return hrResult{
		Lane: lane, Accounts: accounts, Concurrency: concurrency,
		Debits: applied.Load(), PerSec: float64(applied.Load()) / elapsed.Seconds(),
		P50Ms: pct(0.5), P99Ms: pct(0.99), Rejected: rejected.Load(), Errors: failed.Load(),
	}
}

func hotRowDebit(ctx context.Context, lane string, pool *pgxpool.Pool, committer *GroupCommitter[*debitReq], req *debitReq) error {
	switch lane {
	case "group_pipeline", "group_pipeline_1w":
		return committer.Submit(ctx, req)
	case "cte_autocommit":
		var id int64
		err := pool.QueryRow(ctx, debitSQL, req.account, req.amount, req.corr).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		req.applied = err == nil
		return err
	default: // tx_lock_check_update: the common read-lock-check-write shape.
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			var bal int64
			if err := tx.QueryRow(ctx, "SELECT balance FROM hr_accounts WHERE id = $1 FOR UPDATE", req.account).Scan(&bal); err != nil {
				return err
			}
			if bal < req.amount {
				return nil
			}
			if _, err := tx.Exec(ctx, "UPDATE hr_accounts SET balance = balance - $2 WHERE id = $1", req.account, req.amount); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO hr_ledger (account_id, amount, correlation_id) VALUES ($1, $2, $3)", req.account, req.amount, req.corr); err != nil {
				return err
			}
			req.applied = true
			return nil
		})
	}
}

// checkHotRowInvariants proves conservation: every acknowledged debit has one
// ledger row, and each balance equals its start minus its ledger total.
func checkHotRowInvariants(ctx context.Context, t *testing.T, admin *pgxpool.Pool, lane string, accounts int, balance, acked int64) {
	t.Helper()
	var ledgerRows, broken, negative int64
	err := admin.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM hr_ledger),
		(SELECT count(*) FROM hr_accounts a WHERE a.balance <> $1 - COALESCE((SELECT sum(amount) FROM hr_ledger l WHERE l.account_id = a.id), 0)),
		(SELECT count(*) FROM hr_accounts WHERE balance < 0)`, balance).Scan(&ledgerRows, &broken, &negative)
	if err != nil {
		t.Fatal(err)
	}
	if ledgerRows != acked || broken != 0 || negative != 0 {
		t.Fatalf("%s accounts=%d: ledger %d vs acked %d, %d balances off, %d negative", lane, accounts, ledgerRows, acked, broken, negative)
	}
}
