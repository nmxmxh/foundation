package hermes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

type commitChange struct {
	xid     uint64
	rec     database.DomainRecord
	deleted bool
}

// fakeCommitDB is a source table plus a horizon that a test moves by hand.
type fakeCommitDB struct {
	horizon    uint64
	horizonErr error
	sourceErr  error
	changes    []commitChange
	windows    [][2]uint64
}

func (f *fakeCommitDB) horizonFunc(context.Context) (uint64, error) {
	return f.horizon, f.horizonErr
}

func (f *fakeCommitDB) source(_ context.Context, from, to uint64, visit func(database.DomainRecord, bool) error) error {
	f.windows = append(f.windows, [2]uint64{from, to})
	if f.sourceErr != nil {
		return f.sourceErr
	}
	for _, change := range f.changes {
		if change.xid >= from && change.xid < to {
			if err := visit(change.rec, change.deleted); err != nil {
				return err
			}
		}
	}
	return nil
}

func commitRecord(id string) database.DomainRecord {
	return database.DomainRecord{
		Domain: "menu", Collection: "dishes", OrganizationID: "org_1", RecordID: id,
		Data: testRecordData(map[string]any{"name": id}),
	}
}

func newCommitSweeper(t *testing.T, db *fakeCommitDB) (*MirrorSweeper, *ProjectedRuntimeStore) {
	t.Helper()
	store, err := WrapRuntimeStore(database.NewMemoryDB(),
		RuntimeStoreOptions{MaxRecordsPerScope: 16, MaxBytesPerScope: 1 << 20})
	if err != nil {
		t.Fatalf("WrapRuntimeStore() error = %v", err)
	}
	sweeper, err := NewMirrorSweeper(store, MirrorSweepOptions{BatchSize: 2, CommitHorizon: db.horizonFunc})
	if err != nil {
		t.Fatalf("NewMirrorSweeper() error = %v", err)
	}
	if err := sweeper.AddScopeCommitSource("menu", "dishes", db.source); err != nil {
		t.Fatalf("AddScopeCommitSource() error = %v", err)
	}
	return sweeper, store
}

func projected(t *testing.T, store *ProjectedRuntimeStore, id string) bool {
	t.Helper()
	_, ok, err := store.GetRecord(context.Background(), "menu", "dishes", "org_1", id)
	if err != nil {
		t.Fatalf("GetRecord(%s) error = %v", id, err)
	}
	return ok
}

func TestAddCommitSourceRequiresHorizon(t *testing.T) {
	sweeper, _ := newSweeperForSourceTest(t)
	err := sweeper.AddCommitSource("dishes", (&fakeCommitDB{}).source)
	if !errors.Is(err, errCommitHorizonRequired) {
		t.Fatalf("AddCommitSource() without horizon error = %v, want errCommitHorizonRequired", err)
	}
	db := &fakeCommitDB{}
	sweeper, _ = newCommitSweeper(t, db)
	if err := sweeper.AddCommitSource(" ", db.source); err == nil {
		t.Fatal("AddCommitSource() with blank name must fail")
	}
}

// The core contract: each window is [cursor, horizon), the next window starts
// at the old horizon, and a row stamped below a horizon is never read twice
// nor skipped. A row whose writer is still running sits at or above the
// horizon, so it waits for a later window.
func TestCommitSourceReadsContiguousWindows(t *testing.T) {
	db := &fakeCommitDB{horizon: 100, changes: []commitChange{
		{xid: 90, rec: commitRecord("a")},
		{xid: 100, rec: commitRecord("late")}, // writer still in progress at horizon 100
	}}
	sweeper, store := newCommitSweeper(t, db)
	ctx := context.Background()

	if n, err := sweeper.SweepOnce(ctx); err != nil || n != 1 {
		t.Fatalf("first SweepOnce() = %d, %v; want 1, nil", n, err)
	}
	if !projected(t, store, "a") || projected(t, store, "late") {
		t.Fatal("first window must hold a and exclude the in-progress writer")
	}
	db.horizon = 120 // the late writer committed
	if n, err := sweeper.SweepOnce(ctx); err != nil || n != 1 {
		t.Fatalf("second SweepOnce() = %d, %v; want 1, nil", n, err)
	}
	if !projected(t, store, "late") {
		t.Fatal("late commit must converge once the horizon passes it")
	}
	want := [][2]uint64{{0, 100}, {100, 120}}
	if len(db.windows) != len(want) || db.windows[0] != want[0] || db.windows[1] != want[1] {
		t.Fatalf("windows = %v, want %v", db.windows, want)
	}
}

func TestCommitSourceSkipsReadWhenHorizonHasNotMoved(t *testing.T) {
	db := &fakeCommitDB{horizon: 50}
	sweeper, _ := newCommitSweeper(t, db)
	ctx := context.Background()
	for range 3 {
		if _, err := sweeper.SweepOnce(ctx); err != nil {
			t.Fatalf("SweepOnce() error = %v", err)
		}
	}
	if len(db.windows) != 1 {
		t.Fatalf("source read %d times, want 1: a still horizon has nothing new", len(db.windows))
	}
}

func TestCommitSourceHoldsCursorOnError(t *testing.T) {
	db := &fakeCommitDB{horizon: 10, horizonErr: errors.New("horizon down")}
	sweeper, _ := newCommitSweeper(t, db)
	ctx := context.Background()
	if _, err := sweeper.SweepSource(ctx, ScopeSourceName("menu", "dishes")); err == nil {
		t.Fatal("SweepSource() must report a horizon error")
	}
	if len(db.windows) != 0 {
		t.Fatal("no rows may be read without a horizon")
	}
	db.horizonErr = nil
	db.sourceErr = errors.New("source down")
	if _, err := sweeper.SweepSource(ctx, ScopeSourceName("menu", "dishes")); err == nil {
		t.Fatal("SweepSource() must report a source error")
	}
	db.sourceErr = nil
	db.horizon = 20
	if _, err := sweeper.SweepSource(ctx, ScopeSourceName("menu", "dishes")); err != nil {
		t.Fatalf("SweepSource() error = %v", err)
	}
	last := db.windows[len(db.windows)-1]
	if last != [2]uint64{0, 20} {
		t.Fatalf("window after failures = %v, want [0 20]: a failed window must be re-read", last)
	}
	if got := sweeper.Stats().Errors; got != 2 {
		t.Fatalf("Errors = %d, want 2", got)
	}
}

// Visit order is apply order. A delete then a re-create must leave the
// record; a create then a delete must remove it. BatchSize 2 makes the
// batcher flush between kinds and on size, so both paths run.
func TestCommitSourceAppliesChangesInVisitOrder(t *testing.T) {
	db := &fakeCommitDB{horizon: 100, changes: []commitChange{
		{xid: 1, rec: commitRecord("kept")},
		{xid: 2, rec: commitRecord("gone")},
		{xid: 3, rec: commitRecord("other")},
		{xid: 4, rec: commitRecord("kept"), deleted: true},
		{xid: 4, rec: commitRecord("gone"), deleted: true},
		{xid: 5, rec: commitRecord("kept")},
	}}
	sweeper, store := newCommitSweeper(t, db)
	if n, err := sweeper.SweepOnce(context.Background()); err != nil || n != 6 {
		t.Fatalf("SweepOnce() = %d, %v; want 6, nil", n, err)
	}
	if !projected(t, store, "kept") {
		t.Fatal("record deleted then re-created must remain")
	}
	if projected(t, store, "gone") {
		t.Fatal("record created then deleted must be removed")
	}
	if !projected(t, store, "other") {
		t.Fatal("unrelated record must remain")
	}
}

// liveCommitTable creates a source table with change_xid and the stamp trigger.
func liveCommitTable(ctx context.Context, t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	table := fmt.Sprintf("hermes_commit_live_%d", time.Now().UnixNano())
	ddl := database.ChangeXIDTriggerSQL + fmt.Sprintf(`
		CREATE TABLE %[1]s (
			id TEXT PRIMARY KEY,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			change_xid xid8 NOT NULL DEFAULT pg_current_xact_id()
		);
		CREATE INDEX ON %[1]s (change_xid);
		CREATE TRIGGER %[1]s_xid BEFORE INSERT OR UPDATE ON %[1]s
			FOR EACH ROW EXECUTE FUNCTION foundation_stamp_change_xid();`, table)
	if _, err := pool.Exec(ctx, ddl); err != nil {
		t.Fatalf("create live table: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DROP TABLE IF EXISTS "+table); err != nil {
			t.Errorf("drop live table: %v", err)
		}
	})
	return table
}

func liveCommitSource(pool *pgxpool.Pool, table string) ChangedInCommits {
	return func(ctx context.Context, from, to uint64, visit func(database.DomainRecord, bool) error) error {
		rows, err := pool.Query(ctx, fmt.Sprintf(
			`SELECT id FROM %s WHERE change_xid >= $1 AND change_xid < $2 ORDER BY change_xid, id LIMIT 1000`, table), from, to)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := visit(commitRecord(id), false); err != nil {
				return err
			}
		}
		return nil
	}
}

func liveTimeSource(pool *pgxpool.Pool, table string) ChangedSince {
	return func(ctx context.Context, cursor time.Time, visit func(database.DomainRecord, time.Time) error) error {
		rows, err := pool.Query(ctx, fmt.Sprintf(
			`SELECT id, updated_at FROM %s WHERE updated_at > $1 ORDER BY updated_at LIMIT 1000`, table), cursor)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var at time.Time
			if err := rows.Scan(&id, &at); err != nil {
				return err
			}
			if err := visit(commitRecord(id), at); err != nil {
				return err
			}
		}
		return rows.Err()
	}
}

// interleaveLateCommit runs the race: a slow writer starts first, a fast
// writer starts later and commits, the sweep runs, and the slow writer
// commits last. sweep is called between the two commits and after both.
func interleaveLateCommit(ctx context.Context, t *testing.T, pool *pgxpool.Pool, table string, sweep func()) {
	t.Helper()
	slow, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slow.Rollback(context.Background()) }()
	if _, err := slow.Exec(ctx, "INSERT INTO "+table+" (id) VALUES ('slow')"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // the fast writer's NOW() is strictly later
	if _, err := pool.Exec(ctx, "INSERT INTO "+table+" (id) VALUES ('fast')"); err != nil {
		t.Fatal(err)
	}
	sweep()
	if err := slow.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	sweep()
}

func openLivePool(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("FOUNDATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_TEST_DATABASE_URL to run the live commit-order check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

// TestCommitSourceConvergesLateCommitLive is the regression guard for the
// commit-order skip. It fails if the commit lane ever loses the slow row.
func TestCommitSourceConvergesLateCommitLive(t *testing.T) {
	ctx, pool := openLivePool(t)
	table := liveCommitTable(ctx, t, pool)
	horizon := func(ctx context.Context) (uint64, error) {
		return database.CommitHorizon(ctx, poolDBTX{pool})
	}
	sweeper, store := newCommitSweeperWith(t, horizon, liveCommitSource(pool, table))

	interleaveLateCommit(ctx, t, pool, table, func() {
		if _, err := sweeper.SweepOnce(ctx); err != nil {
			t.Fatalf("SweepOnce() error = %v", err)
		}
	})
	if !projected(t, store, "fast") || !projected(t, store, "slow") {
		t.Fatalf("commit lane lost a row: fast=%v slow=%v", projected(t, store, "fast"), projected(t, store, "slow"))
	}
}

// TestTimeCursorSkipsLateCommitLive is evidence for the WARNING on
// ChangedSince: the same race loses the slow row under a time cursor. If this
// test starts to fail, the time lane gained a guard and the WARNING is stale.
func TestTimeCursorSkipsLateCommitLive(t *testing.T) {
	ctx, pool := openLivePool(t)
	table := liveCommitTable(ctx, t, pool)
	sweeper, store := newSweeperForSourceTest(t)
	if err := sweeper.AddSource("dishes", liveTimeSource(pool, table)); err != nil {
		t.Fatal(err)
	}
	interleaveLateCommit(ctx, t, pool, table, func() {
		if _, err := sweeper.SweepOnce(ctx); err != nil {
			t.Fatalf("SweepOnce() error = %v", err)
		}
	})
	if !projected(t, store, "fast") {
		t.Fatal("time lane must see the fast row")
	}
	if projected(t, store, "slow") {
		t.Fatal("time lane converged the slow row; the documented skip no longer reproduces")
	}
}

func newCommitSweeperWith(t *testing.T, horizon CommitHorizonFunc, source ChangedInCommits) (*MirrorSweeper, *ProjectedRuntimeStore) {
	t.Helper()
	store, err := WrapRuntimeStore(database.NewMemoryDB(),
		RuntimeStoreOptions{MaxRecordsPerScope: 16, MaxBytesPerScope: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	sweeper, err := NewMirrorSweeper(store, MirrorSweepOptions{CommitHorizon: horizon})
	if err != nil {
		t.Fatal(err)
	}
	if err := sweeper.AddScopeCommitSource("menu", "dishes", source); err != nil {
		t.Fatal(err)
	}
	return sweeper, store
}

// poolDBTX adapts a pgx pool to database.DBTX for CommitHorizon.
type poolDBTX struct{ pool *pgxpool.Pool }

func (p poolDBTX) Exec(ctx context.Context, sql string, args ...any) error {
	_, err := p.pool.Exec(ctx, sql, args...)
	return err
}

func (p poolDBTX) QueryRow(ctx context.Context, sql string, args ...any) database.RowScanner {
	return p.pool.QueryRow(ctx, sql, args...)
}

func (p poolDBTX) Query(ctx context.Context, sql string, args ...any) (database.Rows, error) {
	return p.pool.Query(ctx, sql, args...)
}
