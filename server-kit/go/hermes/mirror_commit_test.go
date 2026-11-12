package hermes

import (
	"context"
	"errors"
	"testing"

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
