package database

// Group commit research: many independent small writes, one transaction each
// versus coalesced into shared transactions. This is a measurement harness,
// not a production primitive. Run it against a disk-backed PostgreSQL;
// tmpfs makes fsync free and hides the effect under study.
//
//	FOUNDATION_GROUP_COMMIT_RESEARCH_URL=postgres://... go test -run TestGroupCommitResearch -v ./database
//
// Optional: GROUP_COMMIT_RESEARCH_SECONDS (default 5), GROUP_COMMIT_RESEARCH_CONCURRENCY (default 16,64,256),
// GROUP_COMMIT_RESEARCH_LANES (default all), GROUP_COMMIT_RESEARCH_OUTPUT (JSON path).

import (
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

	"github.com/jackc/pgx/v5/pgxpool"
)

type gcRow struct {
	account int64
	amount  int64
	corr    string
}

type gcItem struct {
	row  gcRow
	done chan error
}

// gcCommitter coalesces submitted rows into shared transactions.
// window > 0 waits up to window for maxBatch rows (fixed-window group commit).
// window == 0 takes whatever is queued when the writer becomes free (adaptive).
type gcCommitter struct {
	in       chan *gcItem
	pool     *pgxpool.Pool
	maxBatch int
	window   time.Duration
	commits  atomic.Int64
	rows     atomic.Int64
	wg       sync.WaitGroup
}

func newGCCommitter(pool *pgxpool.Pool, capacity, maxBatch int, window time.Duration, writers int) *gcCommitter {
	g := &gcCommitter{in: make(chan *gcItem, capacity), pool: pool, maxBatch: maxBatch, window: window}
	for range writers {
		g.wg.Add(1)
		go g.run()
	}
	return g
}

func (g *gcCommitter) submit(ctx context.Context, row gcRow) error {
	item := &gcItem{row: row, done: make(chan error, 1)}
	select {
	case g.in <- item:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-item.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// close drains the queue: every accepted item is committed before close returns.
func (g *gcCommitter) close() {
	close(g.in)
	g.wg.Wait()
}

func (g *gcCommitter) run() {
	defer g.wg.Done()
	batch := make([]*gcItem, 0, g.maxBatch)
	var timer *time.Timer
	for {
		first, ok := <-g.in
		if !ok {
			return
		}
		batch = append(batch[:0], first)
		if g.window > 0 {
			if timer == nil {
				timer = time.NewTimer(g.window)
			} else {
				timer.Reset(g.window)
			}
		collect:
			for len(batch) < g.maxBatch {
				select {
				case item, ok := <-g.in:
					if !ok {
						break collect
					}
					batch = append(batch, item)
				case <-timer.C:
					break collect
				}
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		} else {
		drain:
			for len(batch) < g.maxBatch {
				select {
				case item, ok := <-g.in:
					if !ok {
						break drain
					}
					batch = append(batch, item)
				default:
					break drain
				}
			}
		}
		err := g.flush(batch)
		for _, item := range batch {
			item.done <- err
		}
	}
}

func (g *gcCommitter) flush(batch []*gcItem) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	accounts := make([]int64, len(batch))
	amounts := make([]int64, len(batch))
	corrs := make([]string, len(batch))
	for i, item := range batch {
		accounts[i], amounts[i], corrs[i] = item.row.account, item.row.amount, item.row.corr
	}
	// One statement, one transaction: autocommit around a multi-row insert.
	_, err := g.pool.Exec(ctx, `INSERT INTO gc_research_charges (account_id, amount, correlation_id)
		SELECT u.account_id, u.amount, u.correlation_id
		FROM unnest($1::bigint[], $2::bigint[], $3::text[]) AS u(account_id, amount, correlation_id)`, accounts, amounts, corrs)
	if err == nil {
		g.commits.Add(1)
		g.rows.Add(int64(len(batch)))
	}
	return err
}

func gcProductionFlush(ctx context.Context, tx DBTX, batch []gcRow) error {
	accounts := make([]int64, len(batch))
	amounts := make([]int64, len(batch))
	corrs := make([]string, len(batch))
	for i, row := range batch {
		accounts[i], amounts[i], corrs[i] = row.account, row.amount, row.corr
	}
	return tx.Exec(ctx, `INSERT INTO gc_research_charges (account_id, amount, correlation_id)
		SELECT u.account_id, u.amount, u.correlation_id
		FROM unnest($1::bigint[], $2::bigint[], $3::text[]) AS u(account_id, amount, correlation_id)`, accounts, amounts, corrs)
}

const gcInsertOne = `INSERT INTO gc_research_charges (account_id, amount, correlation_id) VALUES ($1, $2, $3)`

type gcLane struct {
	name                string
	runtimeArgs         map[string]string // Session settings for the pool.
	writerLimit         int               // Autocommit lanes: concurrent writers allowed (0 = pool).
	groupWindow         time.Duration     // Group lanes only.
	groupBatch          int
	groupMode           bool
	writers             int
	production          bool // Use database.GroupCommitter instead of the prototype.
	implicitTransaction bool
}

func gcLanes() []gcLane {
	return []gcLane{
		{name: "autocommit"},
		{name: "autocommit_6_writers", writerLimit: 6},
		{name: "group_15ms_64", groupMode: true, groupWindow: 15 * time.Millisecond, groupBatch: 64, writers: 1},
		{name: "group_adaptive", groupMode: true, groupBatch: 512, writers: 1},
		{name: "group_adaptive_2w", groupMode: true, groupBatch: 512, writers: 2},
		{name: "group_committer_prod", production: true},
		{name: "group_committer_prod_implicit", production: true, implicitTransaction: true},
		{name: "autocommit_sync_off", runtimeArgs: map[string]string{"synchronous_commit": "off"}},
		{name: "autocommit_commit_delay", runtimeArgs: map[string]string{"commit_delay": "1000", "commit_siblings": "5"}},
	}
}

type gcResult struct {
	Lane          string  `json:"lane"`
	Concurrency   int     `json:"concurrency"`
	Rows          int64   `json:"rows"`
	RowsPerSec    float64 `json:"rows_per_sec"`
	P50Ms         float64 `json:"p50_ms"`
	P99Ms         float64 `json:"p99_ms"`
	MaxMs         float64 `json:"max_ms"`
	Commits       int64   `json:"commits"`
	RowsPerCommit float64 `json:"rows_per_commit"`
	WALBytesRow   float64 `json:"wal_bytes_per_row"`
	WALFsyncs     int64   `json:"wal_fsyncs"`
	Errors        int64   `json:"errors"`
}

func TestGroupCommitResearch(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_GROUP_COMMIT_RESEARCH_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_GROUP_COMMIT_RESEARCH_URL (disk-backed, throwaway database) to run group commit research")
	}
	seconds := 5
	if raw := os.Getenv("GROUP_COMMIT_RESEARCH_SECONDS"); raw != "" {
		seconds, _ = strconv.Atoi(raw)
	}
	levels := []int{16, 64, 256}
	if raw := os.Getenv("GROUP_COMMIT_RESEARCH_CONCURRENCY"); raw != "" {
		levels = levels[:0]
		for _, part := range strings.Split(raw, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || n <= 0 || n > 4096 {
				t.Fatalf("bad concurrency %q", part)
			}
			levels = append(levels, n)
		}
	}
	lanes := gcLanes()
	if raw := os.Getenv("GROUP_COMMIT_RESEARCH_LANES"); raw != "" {
		want := strings.Split(raw, ",")
		lanes = slices.DeleteFunc(lanes, func(l gcLane) bool { return !slices.Contains(want, l.name) })
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, `DROP TABLE IF EXISTS gc_research_charges;
		CREATE TABLE gc_research_charges (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			account_id bigint NOT NULL,
			amount bigint NOT NULL,
			correlation_id text NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	var results []gcResult
	for _, concurrency := range levels {
		for _, lane := range lanes {
			res, err := runGCLane(ctx, t, admin, dsn, lane, concurrency, time.Duration(seconds)*time.Second)
			if err != nil {
				t.Fatalf("%s c=%d: %v", lane.name, concurrency, err)
			}
			t.Logf("%-24s c=%-4d %9.0f rows/s  p50 %7.2fms  p99 %7.2fms  max %7.1fms  commits %7d  rows/commit %6.1f  WAL %5.0f B/row  fsyncs %6d  errors %d",
				res.Lane, res.Concurrency, res.RowsPerSec, res.P50Ms, res.P99Ms, res.MaxMs, res.Commits, res.RowsPerCommit, res.WALBytesRow, res.WALFsyncs, res.Errors)
			results = append(results, res)
		}
	}
	if out := os.Getenv("GROUP_COMMIT_RESEARCH_OUTPUT"); out != "" {
		data, _ := json.MarshalIndent(results, "", "  ")
		if err := os.WriteFile(out, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func gcSnapshot(ctx context.Context, admin *pgxpool.Pool) (lsn string, fsyncs int64, commits int64, err error) {
	err = admin.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text,
		COALESCE((SELECT sum(fsyncs)::bigint FROM pg_stat_io WHERE object = 'wal'), 0),
		(SELECT xact_commit FROM pg_stat_database WHERE datname = current_database())`).Scan(&lsn, &fsyncs, &commits)
	return
}

// gcSettleStats flushes PostgreSQL stats and polls until WAL fsyncs settle.
func gcSettleStats(ctx context.Context, admin *pgxpool.Pool) error {
	if _, err := admin.Exec(ctx, "SELECT pg_stat_force_next_flush(), pg_stat_clear_snapshot()"); err != nil {
		return err
	}
	_, prevFsyncs, _, err := gcSnapshot(ctx, admin)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for range 12 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		if _, err := admin.Exec(ctx, "SELECT pg_stat_force_next_flush(), pg_stat_clear_snapshot()"); err != nil {
			return err
		}
		_, nextFsyncs, _, err := gcSnapshot(ctx, admin)
		if err != nil {
			return err
		}
		if nextFsyncs == prevFsyncs {
			return nil
		}
		prevFsyncs = nextFsyncs
	}
	return nil
}

func runGCLane(ctx context.Context, t *testing.T, admin *pgxpool.Pool, dsn string, lane gcLane, concurrency int, duration time.Duration) (gcResult, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return gcResult{}, err
	}
	cfg.MaxConns = 32
	cfg.MinConns = 8
	for k, v := range lane.runtimeArgs {
		cfg.ConnConfig.RuntimeParams[k] = v
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return gcResult{}, err
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return gcResult{}, err
	}
	if _, err := admin.Exec(ctx, "TRUNCATE gc_research_charges"); err != nil {
		return gcResult{}, err
	}
	if err := gcSettleStats(ctx, admin); err != nil {
		return gcResult{}, err
	}
	lsn0, fsync0, _, err := gcSnapshot(ctx, admin)
	if err != nil {
		return gcResult{}, err
	}

	var committer *gcCommitter
	if lane.groupMode {
		committer = newGCCommitter(pool, 8192, lane.groupBatch, lane.groupWindow, lane.writers)
	}
	var prod *GroupCommitter[gcRow]
	if lane.production {
		prod, err = NewGroupCommitter(WrapPostgresPool(pool, DefaultPoolOptionsFor(RuntimeLaneHotWrite)), gcProductionFlush, GroupCommitOptions{ImplicitTransaction: lane.implicitTransaction})
		if err != nil {
			return gcResult{}, err
		}
	}
	var sem chan struct{}
	if lane.writerLimit > 0 {
		sem = make(chan struct{}, lane.writerLimit)
	}
	var autocommits, errorsN atomic.Int64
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
				row := gcRow{account: int64(w % 1024), amount: int64(seq%97 + 1), corr: fmt.Sprintf("c-%d-%d", w, seq)}
				began := time.Now()
				var err error
				if prod != nil {
					err = prod.Submit(context.Background(), row)
				} else if committer != nil {
					err = committer.submit(context.Background(), row)
				} else {
					if sem != nil {
						sem <- struct{}{}
					}
					_, err = pool.Exec(context.Background(), gcInsertOne, row.account, row.amount, row.corr)
					if sem != nil {
						<-sem
					}
					if err == nil {
						autocommits.Add(1)
					}
				}
				if err != nil {
					errorsN.Add(1)
					continue
				}
				local = append(local, time.Since(began))
			}
			latencies[w] = local
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)
	if committer != nil {
		committer.close()
	}
	if prod != nil {
		if err := prod.Close(context.Background()); err != nil {
			return gcResult{}, err
		}
	}
	if err := gcSettleStats(ctx, admin); err != nil {
		return gcResult{}, err
	}
	lsn1, fsync1, _, err := gcSnapshot(ctx, admin)
	if err != nil {
		return gcResult{}, err
	}
	var walBytes float64
	if err := admin.QueryRow(ctx, "SELECT pg_wal_lsn_diff($1::pg_lsn, $2::pg_lsn)", lsn1, lsn0).Scan(&walBytes); err != nil {
		return gcResult{}, err
	}
	var stored int64
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM gc_research_charges").Scan(&stored); err != nil {
		return gcResult{}, err
	}
	var all []time.Duration
	for _, l := range latencies {
		all = append(all, l...)
	}
	slices.Sort(all)
	if int64(len(all)) != stored {
		return gcResult{}, errors.New("acknowledged rows " + strconv.Itoa(len(all)) + " != stored rows " + strconv.FormatInt(stored, 10))
	}
	pct := func(p float64) float64 {
		if len(all) == 0 {
			return 0
		}
		return float64(all[min(len(all)-1, int(float64(len(all))*p))].Microseconds()) / 1000
	}
	commits := autocommits.Load()
	if committer != nil {
		commits = committer.commits.Load()
	}
	if prod != nil {
		commits = prod.Stats().Commits
	}
	res := gcResult{
		Lane: lane.name, Concurrency: concurrency, Rows: stored,
		RowsPerSec: float64(stored) / elapsed.Seconds(),
		P50Ms:      pct(0.50), P99Ms: pct(0.99), MaxMs: pct(1.0),
		Commits: commits, WALFsyncs: fsync1 - fsync0, Errors: errorsN.Load(),
	}
	if commits > 0 {
		res.RowsPerCommit = float64(stored) / float64(commits)
	}
	if stored > 0 {
		res.WALBytesRow = walBytes / float64(stored)
	}
	return res, nil
}
