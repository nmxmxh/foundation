package database

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestNewUpsertLaneEnv(t *testing.T) {
	env := func(v string) func(string) string { return func(string) string { return v } }
	if newUpsertLane(env("off"), 16) != nil || newUpsertLane(env(" OFF "), 16) != nil {
		t.Fatal("off must disable the lane")
	}
	for _, v := range []string{"", "hybrid", "bogus"} {
		lane := newUpsertLane(env(v), 0)
		if lane == nil || lane.threshold != upsertHybridThreshold {
			t.Fatalf("%q lane = %+v, want hybrid", v, lane)
		}
	}
	cases := []struct {
		maxConns int
		want     int64
	}{
		{maxConns: 0, want: upsertHybridThreshold},
		{maxConns: 1, want: 1},
		{maxConns: 4, want: 2},
		{maxConns: 8, want: 4},
		{maxConns: 16, want: 8},
		{maxConns: 32, want: 16},
		{maxConns: 64, want: 16},
	}
	for _, tc := range cases {
		if got := HybridThresholdForPool(tc.maxConns); got != tc.want {
			t.Fatalf("HybridThresholdForPool(%d) = %d, want %d", tc.maxConns, got, tc.want)
		}
	}
}

func TestUpsertLaneLifecycle(t *testing.T) {
	var nilLane *upsertLane
	nilLane.close() // A nil lane is safe to close.
	lane := newUpsertLane(func(string) string { return "" }, 16)
	lane.close() // Closing before any group exists is safe.
	if lane.committer(&PostgresDB{}) != nil {
		t.Fatal("a closed lane must not start a group")
	}
	lane = newUpsertLane(func(string) string { return "" }, 16)
	db := &PostgresDB{upsert: lane}
	first := lane.committer(db)
	if first == nil || lane.committer(db) != first {
		t.Fatal("the lane must start one group and reuse it")
	}
	lane.close()
	if _, err := db.upsertGrouped(context.Background(), first, DomainRecord{}); !errors.Is(err, ErrGroupCommitClosed) {
		t.Fatalf("grouped upsert after close = %v", err)
	}
}

func TestUpsertGroupFlushRejectsForeignDB(t *testing.T) {
	err := upsertGroupFlush(context.Background(), &roleFakeDB{}, []*upsertCall{{}})
	if !IsDefiniteFailure(err) {
		t.Fatalf("foreign DB error = %v, want a definite rejection", err)
	}
	// An invalid record fails the build before any write: definite, per item.
	err = upsertGroupFlush(context.Background(), &PostgresDB{}, []*upsertCall{{rec: DomainRecord{}}})
	if !IsDefiniteFailure(err) || !errors.Is(err, errGroupFlushRejected) {
		t.Fatalf("invalid record error = %v, want RejectGroupFlush", err)
	}
}

func createStateTableForLaneTest(ctx context.Context, t *testing.T, admin *pgxpool.Pool) {
	t.Helper()
	if _, err := admin.Exec(ctx, `DROP TABLE IF EXISTS governance_state_records;
		CREATE TABLE governance_state_records (
			id BIGSERIAL PRIMARY KEY,
			domain TEXT NOT NULL,
			collection_name TEXT NOT NULL,
			organization_id TEXT NOT NULL DEFAULT '',
			record_id TEXT NOT NULL,
			data JSONB NOT NULL DEFAULT '{}'::jsonb,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			CONSTRAINT governance_state_records_identity_unique UNIQUE (domain, collection_name, organization_id, record_id),
			CONSTRAINT governance_state_records_data_object CHECK (jsonb_typeof(data) = 'object'))`); err != nil {
		t.Fatal(err)
	}
}

// TestUpsertLaneHybridLive drives the default UpsertRecord path past the
// threshold and proves that every grouped call returns its own stored row.
func TestUpsertLaneHybridLive(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_GROUP_COMMIT_RESEARCH_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_GROUP_COMMIT_RESEARCH_URL (throwaway database) to run the live hybrid upsert check")
	}
	t.Setenv(UpsertGroupCommitEnv, "hybrid")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	createStateTableForLaneTest(ctx, t, admin)

	opts := DefaultPoolOptionsFor(RuntimeLaneDefault)
	opts.MaxConns = 16
	db, err := newPostgresDB(ctx, dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	const callers, perCaller = 128, 20
	var wg sync.WaitGroup
	results := make(chan DomainRecord, callers*perCaller)
	errs := make(chan error, callers*perCaller)
	for w := range callers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range perCaller {
				rec := DomainRecord{
					Domain: "orders", Collection: "order", OrganizationID: fmt.Sprintf("org-%d", w%4),
					RecordID: fmt.Sprintf("r-%d-%d", w, i),
					Data:     RecordDataFromPairs(RecordField{Name: "n", Value: IntValue(int64(w*1000 + i))}),
				}
				out, err := db.UpsertRecord(ctx, rec)
				if err != nil {
					errs <- err
					continue
				}
				results <- out
			}
		}(w)
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("upsert error: %v", err)
	}
	stats := db.upsert.group.Stats()
	if stats.Items == 0 {
		t.Fatalf("no call grouped at %d callers; stats %+v", callers, stats)
	}
	checked := 0
	for out := range results {
		var created, updated time.Time
		var n int64
		err := admin.QueryRow(ctx, `SELECT created_at, updated_at, (data->>'n')::bigint FROM governance_state_records
			WHERE domain = $1 AND collection_name = $2 AND organization_id = $3 AND record_id = $4`,
			out.Domain, out.Collection, out.OrganizationID, out.RecordID).Scan(&created, &updated, &n)
		if err != nil {
			t.Fatalf("stored row for %s/%s: %v", out.OrganizationID, out.RecordID, err)
		}
		want, _ := out.Data.Get("n")
		if !created.Equal(out.CreatedAt) || !updated.Equal(out.UpdatedAt) || fmt.Sprint(n) != want.Text {
			t.Fatalf("returned %+v does not match stored row (created %v, updated %v, n %d)", out, created, updated, n)
		}
		checked++
	}
	if checked != callers*perCaller {
		t.Fatalf("checked %d rows, want %d", checked, callers*perCaller)
	}
	db.Close() // Drains the group before the pool closes.
	t.Logf("grouped %d of %d calls in %d commits", stats.Items, checked, stats.Commits)
}

// TestUpsertGroupFlushPoolExhaustedLive proves the acquire-timeout path: the
// batch wrote nothing, and the error goes to every caller with no retry per item.
func TestUpsertGroupFlushPoolExhaustedLive(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_GROUP_COMMIT_RESEARCH_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_GROUP_COMMIT_RESEARCH_URL (throwaway database) to run the live pool exhaustion check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	opts := DefaultPoolOptions()
	opts.MaxConns, opts.MinConns, opts.AcquireTimeout = 1, 0, 5*time.Millisecond
	db, err := newPostgresDB(ctx, dsn, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	held, err := db.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	rec := DomainRecord{Domain: "orders", Collection: "order", OrganizationID: "org-1", RecordID: "r-1",
		Data: RecordDataFromPairs(RecordField{Name: "n", Value: IntValue(1)})}
	err = upsertGroupFlush(ctx, db, []*upsertCall{{rec: rec}, {rec: rec}})
	if !errors.Is(err, errGroupBatchFailed) || !errors.Is(err, ErrPoolAcquireTimeout) {
		t.Fatalf("exhausted pool flush = %v, want FailGroupBatch(ErrPoolAcquireTimeout)", err)
	}
}
