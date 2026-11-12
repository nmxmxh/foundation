package hermes

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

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
