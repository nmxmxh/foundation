package database

// UpsertRecord lane research: the direct one-statement path, every call merged by
// a GroupCommitter into UpsertRecordsBatch, and the default hybrid lane. It decides
// whether grouping can be the default for the state store. Run against a
// disk-backed, throwaway PostgreSQL:
//
//	FOUNDATION_GROUP_COMMIT_RESEARCH_URL=postgres://... go test -run TestUpsertLaneResearch -v ./database
//
// Optional: UPSERT_LANE_RESEARCH_SECONDS (default 5), UPSERT_LANE_RESEARCH_CONCURRENCY (default 1,4,16,64,256).

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type upsertReq struct {
	rec DomainRecord
	out DomainRecord
}

func upsertBatchFlush(ctx context.Context, db DBTX, batch []*upsertReq) error {
	pg := db.(*PostgresDB)
	records := make([]DomainRecord, len(batch))
	for i, req := range batch {
		records[i] = req.rec
	}
	out, err := pg.UpsertRecordsBatch(ctx, records)
	if err != nil {
		return err
	}
	for i, req := range batch {
		req.out = out[i]
	}
	return nil
}

func TestUpsertLaneResearch(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_GROUP_COMMIT_RESEARCH_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_GROUP_COMMIT_RESEARCH_URL (disk-backed, throwaway database) to run upsert lane research")
	}
	seconds := 5
	if raw := os.Getenv("UPSERT_LANE_RESEARCH_SECONDS"); raw != "" {
		seconds, _ = strconv.Atoi(raw)
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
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
			CONSTRAINT governance_state_records_data_object CHECK (jsonb_typeof(data) = 'object'));
		CREATE INDEX idx_governance_state_scope_updated
			ON governance_state_records (domain, collection_name, organization_id, updated_at DESC, record_id ASC);
		CREATE INDEX idx_governance_state_org ON governance_state_records (organization_id);
		CREATE INDEX idx_governance_state_data_gin ON governance_state_records USING GIN (data jsonb_path_ops)`); err != nil {
		t.Fatal(err)
	}
	for _, concurrency := range hrEnvInts(t, "UPSERT_LANE_RESEARCH_CONCURRENCY", []int{1, 4, 16, 64, 256}) {
		for _, lane := range []string{"upsert_direct", "upsert_grouped", "upsert_default_hybrid"} {
			rate, p50, p99, errs := runUpsertLane(ctx, t, admin, dsn, lane, concurrency, time.Duration(seconds)*time.Second)
			t.Logf("%-15s c=%-4d %9.0f upserts/s  p50 %7.2fms  p99 %7.2fms  errors %d", lane, concurrency, rate, p50, p99, errs)
		}
	}
}

func runUpsertLane(ctx context.Context, t *testing.T, admin *pgxpool.Pool, dsn, lane string, concurrency int, duration time.Duration) (float64, float64, float64, int64) {
	t.Helper()
	if _, err := admin.Exec(ctx, "TRUNCATE governance_state_records"); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	opts := DefaultPoolOptionsFor(RuntimeLaneDefault)
	opts.MaxConns = 32
	ApplyPoolOptions(cfg, opts)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	db := WrapPostgresPool(pool, opts)
	if lane != "upsert_default_hybrid" {
		db.upsert = nil // Direct and harness-grouped lanes bypass the default hybrid.
	}
	defer db.upsert.close()
	var committer *GroupCommitter[*upsertReq]
	if lane == "upsert_grouped" {
		committer, err = NewGroupCommitter(db, upsertBatchFlush, GroupCommitOptions{ImplicitTransaction: true})
		if err != nil {
			t.Fatal(err)
		}
	}
	var done, failed atomic.Int64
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
				// Each caller cycles over 100 records: inserts first, then changed updates.
				rec := DomainRecord{
					Domain: "orders", Collection: "order", OrganizationID: fmt.Sprintf("org-%d", w%8),
					RecordID: fmt.Sprintf("r-%d-%d", w, seq%100),
					Data: RecordDataFromPairs(
						RecordField{Name: "status", Value: StringValue("open")},
						RecordField{Name: "seq", Value: IntValue(int64(seq))},
						RecordField{Name: "amount", Value: IntValue(int64(seq % 997))}),
				}
				began := time.Now()
				var err error
				switch {
				case committer != nil:
					err = committer.Submit(context.Background(), &upsertReq{rec: rec})
				default:
					_, err = db.UpsertRecord(context.Background(), rec)
				}
				if err != nil {
					failed.Add(1)
					continue
				}
				done.Add(1)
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
	return float64(done.Load()) / elapsed.Seconds(), pct(0.5), pct(0.99), failed.Load()
}
