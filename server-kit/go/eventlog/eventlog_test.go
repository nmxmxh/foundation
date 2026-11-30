package eventlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	redispkg "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
)

func eventlogObject(values map[string]any) extension.Object {
	value, err := extension.FromJSON(values)
	if err != nil {
		panic(err)
	}
	object, ok := value.ObjectValue()
	if !ok {
		panic("eventlog test value is not object")
	}
	return object
}

func TestAppendPersistsBinaryEnvelope(t *testing.T) {
	db := &fakeDB{
		row: fakeRow{values: []any{int64(7), "evt_existing", time.Unix(10, 0).UTC()}},
	}
	envelope := events.Envelope{
		ID:              "evt_existing",
		EventType:       "media:upload:success",
		Payload:         eventlogObject(map[string]any{"media_id": "m1"}),
		PayloadEncoding: events.PayloadEncodingJSON,
		Metadata: eventlogObject(map[string]any{
			"correlation_id":  "corr_append",
			"organization_id": "org_1",
		}),
		CorrelationID: "corr_append",
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     time.Unix(9, 0).UTC(),
	}

	entry, err := Append(context.Background(), db, envelope)
	if err != nil {
		t.Fatalf("Append() error = %v", err)
	}
	if entry.ID != 7 || entry.EventID != "evt_existing" || entry.OrganizationID != "org_1" {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	decoded, err := events.FromBinary(entry.Envelope)
	if err != nil {
		t.Fatalf("FromBinary() error = %v", err)
	}
	if decoded.ID != "evt_existing" || decoded.EventType != "media:upload:success" {
		t.Fatalf("decoded envelope = %+v", decoded)
	}
	if !strings.Contains(db.lastQuery, "INSERT INTO foundation_event_log") {
		t.Fatalf("append query did not target foundation_event_log: %s", db.lastQuery)
	}
}

func TestAppendBatchPersistsAndPreservesOrder(t *testing.T) {
	if _, err := AppendBatch(context.Background(), nil, nil); !errors.Is(err, ErrStoreRequired) {
		t.Fatalf("nil db error = %v, want ErrStoreRequired", err)
	}
	db := &fakeDB{}
	if entries, err := AppendBatch(context.Background(), db, nil); err != nil || entries != nil {
		t.Fatalf("empty batch = (%+v, %v), want (nil, nil)", entries, err)
	}

	mkEnv := func(id, corr string) events.Envelope {
		return events.Envelope{
			ID:              id,
			EventType:       "stress:record:requested",
			Payload:         eventlogObject(map[string]any{"record_id": id}),
			PayloadEncoding: events.PayloadEncodingJSON,
			Metadata:        eventlogObject(map[string]any{"organization_id": "org_1"}),
			CorrelationID:   corr,
			SchemaVersion:   events.EnvelopeSchemaVersion,
			Timestamp:       time.Unix(10, 0).UTC(),
		}
	}

	// Single-item batch delegates to Append.
	dbSingle := &fakeDB{row: fakeRow{values: []any{int64(1), "evt_1", time.Unix(11, 0).UTC()}}}
	singleEntries, err := AppendBatch(context.Background(), dbSingle, []events.Envelope{mkEnv("evt_1", "c1")})
	if err != nil || len(singleEntries) != 1 || singleEntries[0].ID != 1 {
		t.Fatalf("single AppendBatch = (%+v, %v)", singleEntries, err)
	}

	// Multi-item batch uses unnest query and populates ordered IDs and CreatedAt.
	t0 := time.Unix(12, 0).UTC()
	t1 := time.Unix(13, 0).UTC()
	dbMulti := &fakeDB{
		rows: []fakeRow{
			{values: []any{int64(10), "evt_a", t0}},
			{values: []any{int64(11), "evt_b", t1}},
		},
	}
	entries, err := AppendBatch(context.Background(), dbMulti, []events.Envelope{
		mkEnv("evt_a", "ca"),
		mkEnv("evt_b", "cb"),
	})
	if err != nil {
		t.Fatalf("AppendBatch() error = %v", err)
	}
	if len(entries) != 2 || entries[0].ID != 10 || entries[1].ID != 11 || !entries[1].CreatedAt.Equal(t1) {
		t.Fatalf("entries = %+v", entries)
	}
	if !strings.Contains(dbMulti.lastQuery, "FROM unnest") {
		t.Fatalf("multi AppendBatch did not use unnest: %s", dbMulti.lastQuery)
	}

	if _, err := AppendBatch(context.Background(), db, make([]events.Envelope, MaxAppendBatch+1)); !errors.Is(err, ErrBatchTooLarge) {
		t.Fatalf("oversized batch error = %v, want ErrBatchTooLarge", err)
	}
	if !strings.Contains(dbMulti.lastQuery, "ORDER BY ord\n\t\t\tRETURNING") {
		t.Fatal("AppendBatch must assign IDs in input order")
	}

	// Validation failure happens before DB write.
	bad := mkEnv("evt_bad", "")
	bad.EventType = ""
	if _, err := AppendBatch(context.Background(), dbMulti, []events.Envelope{mkEnv("evt_ok", "c_ok"), bad}); err == nil {
		t.Fatal("expected validation error for invalid envelope in batch")
	}
}

func TestFetchPendingParsesStoredEnvelope(t *testing.T) {
	rawMetadata, err := json.Marshal(map[string]any{"correlation_id": "corr_fetch"})
	if err != nil {
		t.Fatal(err)
	}
	db := &fakeDB{
		rows: []fakeRow{pendingRowWithMetadata(2, "evt_fetch", "corr_fetch", []byte("envelope"), string(rawMetadata), 3, "redis unavailable")},
	}
	entries, err := FetchPending(context.Background(), db, 0, 0)
	if err != nil {
		t.Fatalf("FetchPending() error = %v", err)
	}
	if len(entries) != 1 || string(entries[0].Envelope) != "envelope" || entries[0].PublishAttempts != 3 {
		t.Fatalf("entries = %+v", entries)
	}
}

func TestPublishPendingLeavesFailedEventUnpublished(t *testing.T) {
	db := &fakeDB{
		rows: []fakeRow{pendingRow(5, "evt_fail", "corr_1", []byte("envelope"))},
	}
	result, err := PublishPending(context.Background(), db, failingAppender{}, PublishOptions{Stream: "events"})
	if err == nil {
		t.Fatalf("expected publish error")
	}
	if result.Read != 1 || result.Failed != 1 || result.Published != 0 {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(db.execs[0], "publish_attempts = publish_attempts + 1") {
		t.Fatalf("failure did not mark retry state: %v", db.execs)
	}
}

func TestPublishPendingUsesBatchAppenderAndBatchMark(t *testing.T) {
	db := &fakeDB{
		rows: []fakeRow{
			pendingRow(10, "evt_batch_1", "corr_1", []byte("one")),
			pendingRow(11, "evt_batch_2", "corr_2", []byte("two")),
		},
	}
	appender := &recordingBatchAppender{ids: []string{"1-0", "2-0"}}
	result, err := PublishPending(context.Background(), db, appender, PublishOptions{Stream: "events"})
	if err != nil {
		t.Fatalf("PublishPending() error = %v", err)
	}
	if result.Read != 2 || result.Published != 2 || result.Failed != 0 {
		t.Fatalf("result = %+v", result)
	}
	if appender.batchCalls != 1 || len(appender.batchValues) != 2 {
		t.Fatalf("batch appender calls=%d values=%d", appender.batchCalls, len(appender.batchValues))
	}
	if len(db.execs) != 1 || !strings.Contains(db.execs[0], "UNNEST") {
		t.Fatalf("expected one batch mark query, got %#v", db.execs)
	}
}

func TestPublishPendingClaimsRowsBeforeBatchPublish(t *testing.T) {
	db := &fakeQueryDB{
		rows: []fakeRow{
			pendingRow(20, "evt_claim_1", "corr_1", []byte("one")),
			pendingRow(21, "evt_claim_2", "corr_2", []byte("two")),
		},
	}
	appender := &recordingBatchAppender{ids: []string{"1-0", "2-0"}}
	result, err := PublishPending(context.Background(), db, appender, PublishOptions{
		Stream:     "events",
		ClaimToken: "claim_test",
	})
	if err != nil {
		t.Fatalf("PublishPending() error = %v", err)
	}
	if result.Read != 2 || result.Published != 2 || result.Failed != 0 {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(db.lastQuery, "FOR UPDATE SKIP LOCKED") {
		t.Fatalf("claim query did not use SKIP LOCKED: %s", db.lastQuery)
	}
	if !strings.Contains(db.lastQuery, "publish_claim_expires_at") {
		t.Fatalf("claim query did not set a lease: %s", db.lastQuery)
	}
	if len(db.execs) != 1 || !strings.Contains(db.execs[0], "publish_claim_token = NULL") {
		t.Fatalf("published mark did not clear claim: %#v", db.execs)
	}
	if !strings.Contains(db.execs[0], "event_log.publish_claim_token = $4") {
		t.Fatalf("published mark did not require ownership token: %s", db.execs[0])
	}
}

func pendingRow(id int64, eventID string, correlationID string, envelope []byte) fakeRow {
	return pendingRowWithMetadata(id, eventID, correlationID, envelope, `{}`, 0, "")
}

func pendingRowWithMetadata(id int64, eventID string, correlationID string, envelope []byte, metadataJSON string, attempts int64, lastError string) fakeRow {
	return fakeRow{values: []any{
		id,
		eventID,
		"orders:create:success",
		"org_1",
		correlationID,
		events.EnvelopeSchemaVersion,
		events.PayloadEncodingProtobuf,
		envelope,
		metadataJSON,
		time.Unix(11, 0).UTC(),
		time.Unix(12, 0).UTC(),
		attempts,
		lastError,
	}}
}

type fakeDB struct {
	row       fakeRow
	rows      []fakeRow
	lastQuery string
	execs     []string
}

func (f *fakeDB) Exec(_ context.Context, query string, _ ...any) error {
	f.execs = append(f.execs, query)
	return nil
}

func (f *fakeDB) QueryRow(_ context.Context, query string, _ ...any) database.RowScanner {
	f.lastQuery = query
	return f.row
}

func (f *fakeDB) Query(_ context.Context, query string, _ ...any) (database.Rows, error) {
	f.lastQuery = query
	return &fakeRows{rows: f.rows}, nil
}

type fakeQueryDB struct {
	fakeDB
	rows []fakeRow
}

func (f *fakeQueryDB) Query(_ context.Context, query string, _ ...any) (database.Rows, error) {
	f.lastQuery = query
	return &fakeRows{rows: f.rows}, nil
}

type fakeRow struct {
	values []any
	err    error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		switch ptr := dest[i].(type) {
		case *int64:
			*ptr = r.values[i].(int64)
		case *string:
			*ptr = r.values[i].(string)
		case *time.Time:
			*ptr = r.values[i].(time.Time)
		case *[]byte:
			*ptr = append([]byte(nil), r.values[i].([]byte)...)
		}
	}
	return nil
}

type fakeRows struct {
	rows  []fakeRow
	index int
	err   error
}

func (r *fakeRows) Close() {}

func (r *fakeRows) Next() bool {
	if r.index >= len(r.rows) {
		return false
	}
	r.index++
	return true
}

func (r *fakeRows) Scan(dest ...any) error {
	if r.index == 0 || r.index > len(r.rows) {
		return errors.New("scan without current row")
	}
	return r.rows[r.index-1].Scan(dest...)
}

func (r *fakeRows) Err() error {
	return r.err
}

type failingAppender struct{}

func (failingAppender) XAdd(context.Context, string, redispkg.Values) (string, error) {
	return "", errors.New("redis unavailable")
}

type recordingBatchAppender struct {
	ids         []string
	errs        []error
	batchCalls  int
	batchValues []redispkg.Values
}

func (a *recordingBatchAppender) XAdd(context.Context, string, redispkg.Values) (string, error) {
	return "", errors.New("single append should not be used")
}

func (a *recordingBatchAppender) XAddMany(_ context.Context, _ string, entries []redispkg.Values) ([]string, []error) {
	a.batchCalls++
	a.batchValues = append([]redispkg.Values(nil), entries...)
	ids := append([]string(nil), a.ids...)
	errs := append([]error(nil), a.errs...)
	for len(ids) < len(entries) {
		ids = append(ids, "")
	}
	for len(errs) < len(entries) {
		errs = append(errs, nil)
	}
	return ids[:len(entries)], errs[:len(entries)]
}

// TestAppendBatchLive proves ID order, one-row parity, and whole-batch rejection on PostgreSQL.
func TestAppendBatchLive(t *testing.T) {
	ctx, db := liveMaintenanceDB(t)
	const n = 500
	envelopes := make([]events.Envelope, n)
	for i := range envelopes {
		envelopes[i] = events.Envelope{
			ID: fmt.Sprintf("evt_%03d", n-i), EventType: "stress:record:requested", PayloadEncoding: events.PayloadEncodingJSON,
			Payload:       eventlogObject(map[string]any{"seq": i}),
			Metadata:      eventlogObject(map[string]any{"organization_id": "org_1"}),
			CorrelationID: fmt.Sprintf("c%d", i), SchemaVersion: events.EnvelopeSchemaVersion,
			Timestamp: time.Unix(10, 0).UTC(), SourceNodeID: "node_a",
		}
	}
	entries, err := AppendBatch(ctx, db, envelopes)
	if err != nil {
		t.Fatal(err)
	}
	for i := range entries {
		if entries[i].EventID != envelopes[i].ID || (i > 0 && entries[i].ID <= entries[i-1].ID) {
			t.Fatalf("row %d: id %d event %s, want input order", i, entries[i].ID, entries[i].EventID)
		}
	}
	pending, err := FetchPending(ctx, db, n, 5)
	if err != nil || len(pending) != n || pending[0].CorrelationID != "c0" || pending[n-1].CorrelationID != fmt.Sprintf("c%d", n-1) {
		t.Fatalf("relay order = %d rows, %v", len(pending), err)
	}
	repeated := []events.Envelope{envelopes[0], envelopes[1]}
	repeated[0].ID, repeated[1].ID = "evt_new", "evt_new"
	if _, err := AppendBatch(ctx, db, repeated); err == nil {
		t.Fatal("a repeated event ID must reject the batch")
	}
	if pending, err = FetchPending(ctx, db, n+10, 5); err != nil || len(pending) != n {
		t.Fatalf("after a rejected batch: %d rows, %v", len(pending), err)
	}
}
