package database

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresBulkHelpersValidateInputs(t *testing.T) {
	var db *PostgresDB
	if _, err := db.CopyFromRows(context.Background(), []string{"items"}, []string{"id"}, [][]any{{1}}); err == nil {
		t.Fatal("CopyFromRows nil db error = nil")
	}
	db = &PostgresDB{}
	if _, err := db.CopyFromRows(context.Background(), nil, []string{"id"}, [][]any{{1}}); err == nil {
		t.Fatal("CopyFromRows nil table path error = nil")
	}
	if err := db.SendBatch(context.Background(), nil, nil); err == nil {
		t.Fatal("SendBatch nil db pool error = nil")
	}
}

// TestBuildBatchUpsertInputDedupesKeepLast pins the batch-input builder: the
// validated array form preserves input order, deduplicates identities
// keep-last (the sequential UpsertRecord outcome), maps every input position —
// including duplicates — to its identity's slot, and rejects invalid records.
func TestBuildBatchUpsertInputDedupesKeepLast(t *testing.T) {
	mk := func(id, state string) DomainRecord {
		return DomainRecord{
			Domain: "menu", Collection: "dishes", OrganizationID: "org_1", RecordID: id,
			Data: RecordData{{Name: "state", Value: StringValue(state)}},
		}
	}
	input, err := buildBatchUpsertInput([]DomainRecord{
		mk("dish_1", "draft"),
		mk("dish_2", "published"),
		mk("dish_1", "published"), // duplicate identity: keep-last
	})
	if err != nil {
		t.Fatalf("buildBatchUpsertInput() error = %v", err)
	}
	if len(input.domains) != 2 || len(input.out) != 3 {
		t.Fatalf("arrays=%d out=%d, want 2 deduped rows for 3 inputs", len(input.domains), len(input.out))
	}
	if input.recordIDs[0] != "dish_1" || input.recordIDs[1] != "dish_2" {
		t.Fatalf("recordIDs = %v, want first-seen order", input.recordIDs)
	}
	// The duplicate's later payload must have replaced the earlier one.
	if !strings.Contains(input.payloads[0], `"state":"published"`) || strings.Contains(input.payloads[0], "draft") {
		t.Fatalf("dish_1 payload = %s, want keep-last published", input.payloads[0])
	}
	// Both dish_1 positions map to slot 0; dish_2 maps to slot 1.
	if input.rowFor[0] != 0 || input.rowFor[2] != 0 || input.rowFor[1] != 1 {
		t.Fatalf("rowFor = %v, want [0 1 0]", input.rowFor)
	}

	// Invalid record rejected before any SQL.
	if _, err := buildBatchUpsertInput([]DomainRecord{{Domain: "", Collection: "dishes", OrganizationID: "org_1", RecordID: "x"}}); err == nil {
		t.Fatal("invalid record error = nil")
	}
}

// TestUpsertRecordsBatchGuardsAndConnLease covers the batch entry guards and
// the by-value connection lease that replaced the per-op capture closure: the
// zero value and partially-populated leases must be safe to release on every
// exit path.
func TestUpsertRecordsBatchGuardsAndConnLease(t *testing.T) {
	var db *PostgresDB
	if _, err := db.UpsertRecordsBatch(context.Background(), []DomainRecord{{Domain: "d"}}); err == nil {
		t.Fatal("nil db error = nil")
	}
	db = &PostgresDB{}
	if _, err := db.UpsertRecordsBatch(context.Background(), []DomainRecord{{Domain: "d"}}); err == nil {
		t.Fatal("nil pool error = nil")
	}
	// Pool guard precedes the empty-batch fast path, matching the sibling
	// helpers: a pool-less store errors even for an empty batch.
	if _, err := db.UpsertRecordsBatch(context.Background(), nil); err == nil {
		t.Fatal("empty batch on pool-less store error = nil")
	}

	// Zero-value lease: both fields nil, release must be a safe no-op.
	connLease{}.release()
	// Cancel-only lease: cancel must run exactly once through release.
	ran := 0
	connLease{queryCancel: func() { ran++ }}.release()
	if ran != 1 {
		t.Fatalf("lease cancel ran %d times, want 1", ran)
	}
	// db-only lease with nil pool: recordPoolPressure guard must hold.
	connLease{db: &PostgresDB{}}.release()
}

// buildBatchDeleteInput trims identities and drops duplicates, so the arrays
// sent to Postgres carry each identity once. A DELETE cannot match one row
// twice, and the sequential lane's second delete of an identity is a no-op, so
// dropping the duplicate is the same outcome for less work.

func TestBuildBatchDeleteInputTrimsAndDeduplicates(t *testing.T) {
	input := buildBatchDeleteInput([]DomainRecord{
		{Domain: " menu ", Collection: " dishes ", OrganizationID: " org_1 ", RecordID: " dish_1 "},
		{Domain: "menu", Collection: "dishes", OrganizationID: "org_1", RecordID: "dish_1"},
		{Domain: "menu", Collection: "dishes", OrganizationID: "org_1", RecordID: "dish_2"},
	})
	if len(input.recordIDs) != 2 {
		t.Fatalf("record ids = %v, want the duplicate dropped", input.recordIDs)
	}
	if input.domains[0] != "menu" || input.collections[0] != "dishes" {
		t.Fatalf("identity not trimmed: %q/%q", input.domains[0], input.collections[0])
	}
	if input.organizations[0] != "org_1" || input.recordIDs[0] != "dish_1" {
		t.Fatalf("identity not trimmed: %q/%q", input.organizations[0], input.recordIDs[0])
	}
	if input.recordIDs[1] != "dish_2" {
		t.Fatalf("record ids = %v, want dish_2 second", input.recordIDs)
	}
	// Every array stays the same length, or the unnest would misalign columns.
	if len(input.domains) != 2 || len(input.collections) != 2 || len(input.organizations) != 2 {
		t.Fatalf("array lengths diverged: %d/%d/%d/%d",
			len(input.domains), len(input.collections), len(input.organizations), len(input.recordIDs))
	}
}

// An empty identity component is kept rather than rejected. The single-row
// DeleteRecord trims its arguments and matches nothing when a component is
// empty, so rejecting here would make the batch stricter than the lane it
// refines.

func TestBuildBatchDeleteInputKeepsEmptyIdentityComponents(t *testing.T) {
	input := buildBatchDeleteInput([]DomainRecord{
		{Domain: "menu", Collection: "dishes", OrganizationID: "org_1", RecordID: "   "},
	})
	if len(input.recordIDs) != 1 || input.recordIDs[0] != "" {
		t.Fatalf("record ids = %v, want one empty entry", input.recordIDs)
	}
}

func TestBuildBatchDeleteInputHandlesEmptyBatch(t *testing.T) {
	input := buildBatchDeleteInput(nil)
	if len(input.domains) != 0 || len(input.recordIDs) != 0 {
		t.Fatalf("empty batch produced %d identities", len(input.domains))
	}
}

func TestBuildBatchInputs_MediumStackHashAndLargeMapTiers(t *testing.T) {
	for _, count := range []int{24, 80} {
		records := make([]DomainRecord, 0, count+2)
		for i := range count {
			records = append(records, DomainRecord{
				Domain: "menu", Collection: "dishes", OrganizationID: "org_1",
				RecordID: string(rune('a'+(i%26))) + "_" + string(rune('0'+(i/26))),
				Data:     RecordData{{Name: "seq", Value: IntValue(int64(i))}},
			})
		}
		// Duplicate first record at the end to verify keep-last on Upsert and drop on Delete.
		dup := records[0]
		dup.Data = RecordData{{Name: "seq", Value: IntValue(999)}}
		records = append(records, dup)

		upsert, err := buildBatchUpsertInput(records)
		if err != nil {
			t.Fatalf("count=%d upsert err=%v", count, err)
		}
		if len(upsert.recordIDs) != count || !strings.Contains(upsert.payloads[0], "999") {
			t.Fatalf("count=%d upsert len=%d payload0=%s", count, len(upsert.recordIDs), upsert.payloads[0])
		}

		del := buildBatchDeleteInput(records)
		if len(del.recordIDs) != count {
			t.Fatalf("count=%d delete len=%d, want %d", count, len(del.recordIDs), count)
		}
	}
}

func BenchmarkBuildBatchDeleteInput_Medium32(b *testing.B) {
	records := make([]DomainRecord, 48)
	for i := range records {
		records[i] = DomainRecord{
			Domain:         "menu",
			Collection:     "dishes",
			OrganizationID: "org_1",
			RecordID:       string(rune('a'+(i%26))) + string(rune('0'+(i%32/26))),
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		out := buildBatchDeleteInput(records)
		if len(out.recordIDs) != 32 {
			b.Fatalf("len = %d", len(out.recordIDs))
		}
	}
}

func BenchmarkBuildBatchUpsertInput_Medium32(b *testing.B) {
	records := make([]DomainRecord, 48)
	for i := range records {
		records[i] = DomainRecord{
			Domain:         "menu",
			Collection:     "dishes",
			OrganizationID: "org_1",
			RecordID:       string(rune('a'+(i%26))) + string(rune('0'+(i%32/26))),
			Data:           RecordData{{Name: "state", Value: StringValue("published")}},
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		out, err := buildBatchUpsertInput(records)
		if err != nil || len(out.recordIDs) != 32 {
			b.Fatalf("len=%d err=%v", len(out.recordIDs), err)
		}
	}
}

// TestSendBatchIsAtomicLive pins the transaction contract that the SendBatch comment states.
func TestSendBatchIsAtomicLive(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_TEST_DATABASE_URL to run the live batch check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	table := fmt.Sprintf("send_batch_%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, "CREATE TABLE "+table+" (id int PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), "DROP TABLE "+table) }()
	db := WrapPostgresPool(pool)
	insert := func(ids ...int) func(*pgx.Batch) {
		return func(b *pgx.Batch) {
			for _, id := range ids {
				b.Queue("INSERT INTO "+table+" VALUES ($1)", id)
			}
		}
	}
	rows := func() (n int) {
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	noRead := func(pgx.BatchResults) error { return nil }
	if err := db.SendBatch(ctx, insert(1, 2, 1), noRead); err == nil || rows() != 0 {
		t.Fatalf("failed statement: err=%v rows=%d, want an error and no rows", err, rows())
	}
	refused := errors.New("refused in Go")
	if err := db.SendBatch(ctx, insert(1, 2), func(pgx.BatchResults) error { return refused }); !errors.Is(err, refused) || rows() != 2 {
		t.Fatalf("consume error: err=%v rows=%d, want the error with 2 committed rows", err, rows())
	}
	if got, want := db.upsert.threshold, HybridThresholdForPool(int(pool.Config().MaxConns)); got != want {
		t.Fatalf("wrapped threshold = %d, want %d from the real pool", got, want)
	}
}
