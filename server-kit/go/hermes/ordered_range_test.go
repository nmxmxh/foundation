package hermes

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

func orderedStore(t testing.TB, maxRecords int) *Store {
	t.Helper()
	store, err := NewStore(ProjectionSpec{Name: "feed", Domain: "d", Collection: "feed", MaxRecords: maxRecords,
		EvictOldest: true, RangeIndexedFields: []string{"at"}})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func orderedRecord(id string, at int64) database.DomainRecord {
	ts := time.UnixMilli(at)
	return database.DomainRecord{Domain: "d", Collection: "feed", OrganizationID: "org", RecordID: id,
		Data: database.RecordData{{Name: "at", Value: database.IntValue(at)}}, CreatedAt: ts, UpdatedAt: ts}
}

func readIDs(t testing.TB, store *Store, query Query, predicates []ColumnPredicate) []string {
	t.Helper()
	var ids []string
	err := store.WithColumnarBatchWhere(context.Background(), "feed", query, []string{"record_id"}, predicates, Fence{}, func(b *RecordBatch) error {
		vec := b.Columns[0].Data.(*StringVector)
		for i := range vec.Len() {
			ids = append(ids, vec.ValueAt(i))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// The ordered walk answers exactly what collect-filter-sort answers when the
// order field tracks UpdatedAt, across a layered index carrying re-timestamped
// upserts, deletes and evictions.
func TestOrderedRangeMatchesCollectAndSort(t *testing.T) {
	ctx := context.Background()
	store := orderedStore(t, 3000)
	rng := rand.New(rand.NewPCG(1, 2))
	version := uint64(0)
	for i := range 6000 {
		version++
		id := fmt.Sprintf("r%d", rng.IntN(4000))
		at := int64(1_000_000 + i*10 + rng.IntN(9))
		op := OperationUpsert
		if rng.IntN(10) == 0 {
			op = OperationDelete
		}
		if _, err := store.Apply(ctx, "feed", Event{Operation: op, Version: version, Record: orderedRecord(id, at)}); err != nil {
			t.Fatal(err)
		}
		if i%997 != 0 {
			continue
		}
		for _, limit := range []int{1, 50, 700} {
			for _, preds := range [][]ColumnPredicate{
				nil,
				{PredicateInt64("at", CompareLe, int64(1_000_000+i*7))},
				{PredicateInt64("at", CompareGe, int64(1_000_000+i*3)), PredicateInt64("at", CompareLt, int64(1_000_000+i*9))},
			} {
				want := readIDs(t, store, Query{OrganizationID: "org", Limit: limit}, preds)
				got := readIDs(t, store, Query{OrganizationID: "org", Limit: limit, OrderBy: "at"}, preds)
				if !slices.Equal(got, want) {
					t.Fatalf("step %d limit %d preds %v:\n ordered %v\n sorted  %v", i, limit, preds, head(got), head(want))
				}
			}
		}
	}
	asc := readIDs(t, store, Query{OrganizationID: "org", Limit: 5, OrderBy: "at", Ascending: true}, nil)
	all := readIDs(t, store, Query{OrganizationID: "org"}, nil)
	slices.Reverse(all)
	if !slices.Equal(asc, all[:5]) {
		t.Errorf("ascending walk %v, want oldest %v", asc, all[:5])
	}
}

func head(ids []string) []string { return ids[:min(len(ids), 8)] }

func BenchmarkNewestNWhere(b *testing.B) {
	for _, ordered := range []bool{false, true} {
		b.Run(fmt.Sprintf("ordered=%v", ordered), func(b *testing.B) {
			ctx := context.Background()
			store := orderedStore(b, 50000)
			for i := range 40000 {
				if _, err := store.Apply(ctx, "feed", Event{Operation: OperationUpsert, Version: uint64(i + 1), Record: orderedRecord(fmt.Sprintf("r%d", i), int64(1_000_000+i))}); err != nil {
					b.Fatal(err)
				}
			}
			query := Query{OrganizationID: "org", Limit: 1000}
			if ordered {
				query.OrderBy = "at"
			}
			preds := []ColumnPredicate{PredicateInt64("at", CompareLe, 1_000_000+39_000)}
			b.ReportAllocs()
			for b.Loop() {
				readIDs(b, store, query, preds)
			}
		})
	}
}
