package hermes

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

func horizonStore(t *testing.T) *Store {
	t.Helper()
	return newTestStore(t, ProjectionSpec{
		Name: "ticks", Domain: "signals", Collection: "ticks", IndexedFields: []string{"symbol"},
		MaxRecords: 100, MaxBytes: 1 << 20, MaxTombstones: 16,
	})
}

var horizonQuery = Query{OrganizationID: "org_1"}

func TestGetRecordWithinReturnsAtOnce(t *testing.T) {
	store := horizonStore(t)
	applyTestRecord(t, store, "ticks", "org_1", "r1", 5, map[string]any{"symbol": "OVS"})
	read, err := store.GetRecordWithin(t.Context(), "ticks", horizonQuery, "r1", 5, time.Second)
	if err != nil || !read.Found || read.Stale || read.Version != 5 || read.Waited != 0 {
		t.Fatalf("fresh read = %+v, %v", read, err)
	}
	// A zero budget reports staleness and does not wait.
	if read, err = store.GetRecordWithin(t.Context(), "ticks", horizonQuery, "r1", 6, 0); err != nil || !read.Found || !read.Stale {
		t.Fatalf("zero budget = %+v, %v, want the local prior", read, err)
	}
	// A filter that the record does not match is an answer, not staleness.
	filtered := QueryFromRecordQuery("org_1", testRecordQuery(1, map[string]any{"symbol": "other"}))
	if read, err = store.GetRecordWithin(t.Context(), "ticks", filtered, "r1", 5, time.Second); err != nil || read.Found || read.Stale {
		t.Fatalf("filtered read = %+v, %v", read, err)
	}
}

func TestGetRecordWithinWakesOnTheAwaitedVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := horizonStore(t)
		applyTestRecord(t, store, "ticks", "org_1", "r1", 1, map[string]any{"symbol": "a"})
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				read, err := store.GetRecordWithin(t.Context(), "ticks", horizonQuery, "r1", 3, time.Second)
				if err != nil || read.Stale || read.Version != 3 || read.Waited != 20*time.Millisecond {
					t.Errorf("read = %+v, %v, want version 3 after 20ms", read, err)
				}
			})
		}
		synctest.Wait()
		time.Sleep(10 * time.Millisecond)
		// An older version and another tenant both publish. Neither satisfies the basis.
		applyTestRecord(t, store, "ticks", "org_1", "r1", 2, map[string]any{"symbol": "b"})
		applyTestRecord(t, store, "ticks", "org_2", "r1", 9, map[string]any{"symbol": "x"})
		synctest.Wait()
		time.Sleep(10 * time.Millisecond)
		applyTestRecord(t, store, "ticks", "org_1", "r1", 3, map[string]any{"symbol": "c"})
		wg.Wait()
	})
}

func TestGetRecordWithinReturnsThePriorAfterTheBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := horizonStore(t)
		applyTestRecord(t, store, "ticks", "org_1", "r1", 1, map[string]any{"symbol": "a"})
		read, err := store.GetRecordWithin(t.Context(), "ticks", horizonQuery, "r1", 2, 30*time.Millisecond)
		if err != nil || !read.Stale || !read.Found || read.Version != 1 || read.Waited < 30*time.Millisecond {
			t.Fatalf("read = %+v, %v, want the prior", read, err)
		}
		start := time.Now()
		if _, err := store.GetRecordWithin(t.Context(), "ticks", horizonQuery, "r1", 2, time.Hour); err != nil || time.Since(start) != MaxHorizonBudget {
			t.Fatalf("unbounded budget waited %v, %v", time.Since(start), err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		if _, err := store.GetRecordWithin(ctx, "ticks", horizonQuery, "r1", 2, time.Second); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("cancelled read = %v", err)
		}
		part, _ := store.partition("ticks")
		if part.horizon.waiters.Load() != 0 {
			t.Fatal("a reader did not leave the gate")
		}
	})
}

// TestGetRecordWithinSeesDeletes covers a delete that arrives during the wait.
func TestGetRecordWithinSeesDeletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := horizonStore(t)
		applyTestRecord(t, store, "ticks", "org_1", "r1", 1, map[string]any{"symbol": "a"})
		go func() {
			time.Sleep(5 * time.Millisecond)
			if _, err := store.Apply(t.Context(), "ticks", Event{
				Operation: OperationDelete, SourceID: "del:r1", Version: 4,
				Record: database.DomainRecord{Domain: "signals", Collection: "ticks", OrganizationID: "org_1", RecordID: "r1"},
			}); err != nil {
				t.Error(err)
			}
		}()
		read, err := store.GetRecordWithin(t.Context(), "ticks", horizonQuery, "r1", 4, time.Second)
		if err != nil || read.Found || read.Stale || read.Version != 4 {
			t.Fatalf("read = %+v, %v, want a deleted record at version 4", read, err)
		}
	})
}

func TestGetRecordWithinWakesOnRebuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := horizonStore(t)
		woke := make(chan struct{})
		part, err := store.partition("ticks")
		if err != nil {
			t.Fatal(err)
		}
		changed := part.horizon.wait()
		part.horizon.enter()
		go func() { <-changed; close(woke) }()
		if _, err := store.BulkLoad(t.Context(), "ticks", []database.DomainRecord{{Domain: "signals", Collection: "ticks", OrganizationID: "org_1", RecordID: "r1"}}); err != nil {
			t.Fatal(err)
		}
		<-woke
		part.horizon.leave()
	})
}

func TestGetRecordWithinBoundsWaitersAndInput(t *testing.T) {
	store := horizonStore(t)
	part, err := store.partition("ticks")
	if err != nil {
		t.Fatal(err)
	}
	part.horizon.waiters.Store(maxHorizonWaiters)
	read, err := store.GetRecordWithin(t.Context(), "ticks", horizonQuery, "r1", 1, time.Minute)
	if err != nil || !read.Stale || part.horizon.waiters.Load() != maxHorizonWaiters {
		t.Fatalf("full gate = %+v, %v, want an immediate prior", read, err)
	}
	part.horizon.waiters.Store(0)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.GetRecordWithin(cancelled, "ticks", horizonQuery, "r1", 1, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled = %v", err)
	}
	if _, err := store.GetRecordWithin(t.Context(), "missing", horizonQuery, "r1", 1, 0); !errors.Is(err, ErrProjectionNotFound) {
		t.Fatalf("missing projection = %v", err)
	}
	for _, bad := range []struct {
		q  Query
		id string
	}{{Query{}, "r1"}, {horizonQuery, " "}} {
		if _, err := store.GetRecordWithin(t.Context(), "ticks", bad.q, bad.id, 1, 0); !errors.Is(err, ErrInvalidEvent) {
			t.Fatalf("invalid read = %v", err)
		}
	}
}

func BenchmarkHermesHorizonPublishNoWaiters(b *testing.B) {
	part := newPartition(ProjectionSpec{})
	b.ReportAllocs()
	for b.Loop() {
		part.horizon.published()
	}
}
