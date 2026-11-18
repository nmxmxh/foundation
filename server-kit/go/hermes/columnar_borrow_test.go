package hermes

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

func TestWithColumnarBatchLendsAScopedBatch(t *testing.T) {
	store := arenaGuardStore(t, 300)
	query := Query{OrganizationID: "org_1"}
	var sum int64
	err := store.WithColumnarBatch(context.Background(), "ticks", query, []string{"bucket", "record_id"}, Fence{}, func(batch *RecordBatch) error {
		for _, value := range batch.Columns[0].Data.Int64Values() {
			sum += value
		}
		return nil
	})
	if err != nil || sum != 299*300/2 {
		t.Fatalf("sum=%d err=%v", sum, err)
	}

	stop := errors.New("stop")
	if err := store.WithColumnarBatch(context.Background(), "ticks", query, []string{"bucket"}, Fence{}, func(*RecordBatch) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("callback err = %v", err)
	}
	if err := store.WithColumnarBatch(context.Background(), "missing", query, []string{"bucket"}, Fence{}, func(*RecordBatch) error {
		t.Fatal("callback ran for a missing projection")
		return nil
	}); err == nil {
		t.Fatal("missing projection returned no error")
	}
}

func TestWithColumnarBatchWhereFiltersBeforeTheCallback(t *testing.T) {
	store := arenaGuardStore(t, 100)
	query := Query{OrganizationID: "org_1", Limit: 10}
	rows := 0
	err := store.WithColumnarBatchWhere(context.Background(), "ticks", query, []string{"bucket"}, nil, Fence{}, func(batch *RecordBatch) error {
		rows = batch.Rows
		return nil
	})
	if err != nil || rows != 10 {
		t.Fatalf("rows=%d err=%v", rows, err)
	}
	if err := store.WithColumnarBatchWhere(context.Background(), "missing", query, []string{"bucket"}, nil, Fence{}, func(*RecordBatch) error { return nil }); err == nil {
		t.Fatal("missing projection returned no error")
	}
}

// Parallel scans each own an arena. The race detector guards this test.
func TestWithColumnarBatchParallelScansDoNotShareMemory(t *testing.T) {
	store := arenaGuardStore(t, 500)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for range 25 {
				err := store.WithColumnarBatch(context.Background(), "ticks", Query{OrganizationID: "org_1"}, []string{"bucket"}, Fence{}, func(batch *RecordBatch) error {
					for i, value := range batch.Columns[0].Data.Int64Values() {
						if value < 0 || value >= 500 {
							return fmt.Errorf("row %d holds %d", i, value)
						}
					}
					return nil
				})
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestReturnColumnarArenaGrowsWithinTheBound(t *testing.T) {
	takeArena := func() *scratch.Arena {
		arena, _ := columnarArenas.Get().(*scratch.Arena)
		return arena
	}
	for takeArena() != nil { // empty this P's pool for a deterministic result
	}
	full := scratch.New(1024)
	if _, err := full.Alloc(1024); err != nil {
		t.Fatal(err)
	}
	returnColumnarArena(full)
	if got := takeArena(); got != nil && (got.Capacity() != 2048 || got.Allocated() != 0) {
		t.Fatalf("grown arena: cap=%d used=%d", got.Capacity(), got.Allocated())
	}
	largest := scratch.New(columnarArenaMaxBytes)
	if _, err := largest.Alloc(columnarArenaMaxBytes); err != nil {
		t.Fatal(err)
	}
	returnColumnarArena(largest)
	if got := takeArena(); got != nil && got.Capacity() != columnarArenaMaxBytes {
		t.Fatalf("arena passed its bound: %d", got.Capacity())
	}
}

func BenchmarkHermesWithColumnarBatch(b *testing.B) {
	store, err := NewStore(ProjectionSpec{Name: "ticks", Domain: "signals", Collection: "ticks",
		IndexedFields: []string{"symbol", "bucket", "price"}, MaxRecords: 100000})
	if err != nil {
		b.Fatal(err)
	}
	records := make([]database.DomainRecord, 10000)
	for i := range records {
		records[i] = database.DomainRecord{Domain: "signals", Collection: "ticks", OrganizationID: "org_1",
			RecordID: fmt.Sprintf("tick_%06d", i),
			Data: database.RecordDataFromPairs(
				database.RecordField{Name: "symbol", Value: database.StringValue("OVS")},
				database.RecordField{Name: "bucket", Value: database.IntValue(int64(i % 16))},
				database.RecordField{Name: "price", Value: database.FloatValue(float64(i) * 1.5)},
			)}
	}
	if _, err := store.BulkLoad(context.Background(), "ticks", records); err != nil {
		b.Fatal(err)
	}
	fields := []string{"record_id", "symbol", "bucket", "price"}
	b.ReportAllocs()
	for b.Loop() {
		err := store.WithColumnarBatch(context.Background(), "ticks", Query{OrganizationID: "org_1"}, fields, Fence{}, func(batch *RecordBatch) error {
			if batch.Rows != 10000 {
				return errors.New("short batch")
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}
