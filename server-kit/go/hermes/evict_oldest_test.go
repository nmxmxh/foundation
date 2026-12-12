package hermes

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

func rollingRecord(i int, at time.Time) database.DomainRecord {
	return database.DomainRecord{
		Domain: "signals", Collection: "wire", OrganizationID: "org", RecordID: fmt.Sprintf("r%04d", i),
		Data:      database.RecordData{{Name: "n", Value: database.IntValue(int64(i))}},
		CreatedAt: at, UpdatedAt: at,
	}
}

// A rolling window keeps the newest records and never refuses one; a fixed
// projection keeps the oldest and refuses the rest. The first is what a live
// feed needs, and was not expressible: a full projection refused every new
// record until TTL freed room, while its writer had no way to make space.
func TestEvictOldestKeepsTheNewestWindow(t *testing.T) {
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	rolling, err := NewStore(ProjectionSpec{Name: "wire", Domain: "signals", Collection: "wire", MaxRecords: 64, EvictOldest: true})
	if err != nil {
		t.Fatal(err)
	}
	fixed, err := NewStore(ProjectionSpec{Name: "wire", Domain: "signals", Collection: "wire", MaxRecords: 64})
	if err != nil {
		t.Fatal(err)
	}
	var refused int
	for i := range 300 {
		rec := rollingRecord(i, base.Add(time.Duration(i)*time.Second))
		if _, err := rolling.Apply(ctx, "wire", Event{Operation: OperationUpsert, Version: uint64(i + 1), Record: rec}); err != nil {
			t.Fatalf("rolling projection refused record %d: %v", i, err)
		}
		if _, err := fixed.Apply(ctx, "wire", Event{Operation: OperationUpsert, Version: uint64(i + 1), Record: rec}); errors.Is(err, ErrProjectionLimit) {
			refused++
		}
	}
	if refused != 300-64 {
		t.Errorf("fixed projection refused %d, want %d", refused, 300-64)
	}
	stats, _ := rolling.Stats("wire")
	if stats.Records > 64 || stats.Records < 60 {
		t.Fatalf("rolling projection holds %d records, want within capacity and mostly full", stats.Records)
	}
	recs, err := rolling.ListRecords(ctx, "wire", Query{OrganizationID: "org"}, Fence{})
	if err != nil {
		t.Fatal(err)
	}
	newest, oldest := false, false
	for _, r := range recs {
		newest = newest || r.RecordID == "r0299"
		oldest = oldest || r.RecordID == "r0000"
	}
	if !newest || oldest {
		t.Errorf("rolling window kept newest=%v oldest=%v; want the newest kept and the oldest retired", newest, oldest)
	}
}

func TestExpiryScanIsRateLimited(t *testing.T) {
	if got := expiryScanInterval(24 * time.Hour); got != 30*time.Second {
		t.Errorf("24h TTL sweeps every %v, want 30s", got)
	}
	if got := expiryScanInterval(256 * time.Millisecond); got != time.Millisecond {
		t.Errorf("short TTL sweeps every %v, want TTL/256", got)
	}
}
