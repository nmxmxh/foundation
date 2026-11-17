package eventlog

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	redispkg "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
)

// scriptRow scans fixed values into pointers of the matching type.
type scriptRow struct {
	values []any
	err    error
}

func (r scriptRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(r.values[i]))
	}
	return nil
}

type scriptRows struct {
	rows  []scriptRow
	index int
}

func (r *scriptRows) Close()                 {}
func (r *scriptRows) Err() error             { return nil }
func (r *scriptRows) Next() bool             { r.index++; return r.index <= len(r.rows) }
func (r *scriptRows) Scan(dest ...any) error { return r.rows[r.index-1].Scan(dest...) }

// scriptDB is a plain DBTX: each chunk read pops the next queued chunk.
type scriptDB struct {
	missing  bool
	tableErr error
	chunks   [][]ArchivedEvent
	chunkErr error
	execErr  error
	deleted  [][]int64
}

func (s *scriptDB) QueryRow(context.Context, string, ...any) database.RowScanner {
	return scriptRow{values: []any{!s.missing}, err: s.tableErr}
}

func (s *scriptDB) Query(context.Context, string, ...any) (database.Rows, error) {
	if s.chunkErr != nil {
		return nil, s.chunkErr
	}
	if len(s.chunks) == 0 {
		return &scriptRows{}, nil
	}
	next := s.chunks[0]
	s.chunks = s.chunks[1:]
	rows := make([]scriptRow, 0, len(next))
	for _, e := range next {
		rows = append(rows, scriptRow{values: []any{e.ID, e.CreatedAt, e.EventID, e.EventType, e.OrganizationID, e.Envelope, e.Published, e.DeadLetter}})
	}
	return &scriptRows{rows: rows}, nil
}

func (s *scriptDB) Exec(_ context.Context, query string, args ...any) error {
	if s.execErr != nil {
		return s.execErr
	}
	if strings.Contains(query, "DELETE FROM") {
		s.deleted = append(s.deleted, args[1].([]int64))
	}
	return nil
}

// resultDB adds ExecResult, so Deleted counts what the database reports.
type resultDB struct{ *scriptDB }

type affected int64

func (a affected) RowsAffected() int64 { return int64(a) }

func (r resultDB) ExecResult(ctx context.Context, query string, args ...any) (database.CommandResult, error) {
	if err := r.Exec(ctx, query, args...); err != nil {
		return nil, err
	}
	return affected(len(args[1].([]int64)) - 1), nil // one row was reset meanwhile
}

var maintNow = time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)

func archivedOn(day time.Time, ids ...int64) []ArchivedEvent {
	rows := make([]ArchivedEvent, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, ArchivedEvent{ID: id, CreatedAt: day.Add(time.Hour), EventID: "evt", Published: true})
	}
	return rows
}

func TestMaintainValidatesInput(t *testing.T) {
	ctx := context.Background()
	if _, err := Maintain(ctx, nil, MaintenanceOptions{}); !errors.Is(err, ErrStoreRequired) {
		t.Fatalf("nil db error = %v", err)
	}
	if _, err := Maintain(ctx, &scriptDB{}, MaintenanceOptions{}); !errors.Is(err, ErrArchiveSinkRequired) {
		t.Fatalf("no sink error = %v", err)
	}
	discard := MaintenanceOptions{DiscardWithoutArchive: true}
	if _, err := Maintain(ctx, &scriptDB{missing: true}, discard); !errors.Is(err, ErrEventLogMissing) {
		t.Fatalf("missing table error = %v", err)
	}
	boom := errors.New("boom")
	if _, err := Maintain(ctx, &scriptDB{tableErr: boom}, discard); !errors.Is(err, boom) {
		t.Fatalf("table check error = %v", err)
	}
}

func TestNormalizeMaintenance(t *testing.T) {
	opts := normalizeMaintenance(MaintenanceOptions{ChunkRows: MaxArchiveChunkRows * 2})
	if opts.ChunkRows != MaxArchiveChunkRows || opts.Retention != DefaultRetention ||
		opts.ArchivePrefix != DefaultArchivePrefix || opts.MaxAttempts != DefaultMaxAttempts ||
		opts.MaxChunks != DefaultMaxChunks || opts.Now == nil {
		t.Fatalf("normalized = %+v", opts)
	}
	if got := normalizeMaintenance(MaintenanceOptions{}).ChunkRows; got != DefaultArchiveChunkRows {
		t.Fatalf("default ChunkRows = %d", got)
	}
}

// A file never mixes two UTC days: the chunk is cut at the first day change
// and the rest is read again from the last kept ID.
func TestMaintainWritesOneFilePerDay(t *testing.T) {
	d1 := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	mixed := append(archivedOn(d1, 1, 2), archivedOn(d2, 3)...)
	db := &scriptDB{chunks: [][]ArchivedEvent{mixed, archivedOn(d2, 3)}}
	var segments []ArchiveSegment
	sink := ArchiveSinkFunc(func(_ context.Context, s ArchiveSegment) error { segments = append(segments, s); return nil })
	result, err := Maintain(context.Background(), db, MaintenanceOptions{
		Archive: sink, ChunkRows: 3, Now: func() time.Time { return maintNow },
	})
	if err != nil {
		t.Fatalf("Maintain() error = %v", err)
	}
	want := []string{"eventlog/2026-11-08/2026-11-08_1-2.fea.zst", "eventlog/2026-11-09/2026-11-09_3-3.fea.zst"}
	if !slices.Equal(result.Files, want) || result.Archived != 3 || result.Deleted != 3 || result.Remaining {
		t.Fatalf("result = %+v, want files %v", result, want)
	}
	if !slices.Equal(db.deleted[0], []int64{1, 2}) || !slices.Equal(db.deleted[1], []int64{3}) {
		t.Fatalf("deleted = %v", db.deleted)
	}
	for _, s := range segments {
		rows, err := ReadArchive(s.Payload, 0)
		if err != nil || rows[0].CreatedAt.Format(time.DateOnly) != rows[len(rows)-1].CreatedAt.Format(time.DateOnly) {
			t.Fatalf("segment %s mixes days or is unreadable: %v", s.Key, err)
		}
	}
}

func TestMaintainReportsRemainingAndCountsDatabaseDeletes(t *testing.T) {
	day := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	db := resultDB{&scriptDB{chunks: [][]ArchivedEvent{archivedOn(day, 1, 2), archivedOn(day, 3)}}}
	result, err := Maintain(context.Background(), db, MaintenanceOptions{
		DiscardWithoutArchive: true, ChunkRows: 2, MaxChunks: 1,
	})
	if err != nil || !result.Remaining || result.Deleted != 1 || result.Archived != 0 || len(result.Files) != 0 {
		t.Fatalf("result = %+v, %v; want one database-reported delete and work remaining", result, err)
	}
}

func TestMaintainStopsOnErrors(t *testing.T) {
	ctx := context.Background()
	day := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	boom := errors.New("boom")
	discard := MaintenanceOptions{DiscardWithoutArchive: true}
	if _, err := Maintain(ctx, &scriptDB{chunkErr: boom}, discard); !errors.Is(err, boom) {
		t.Fatalf("read error = %v", err)
	}
	if _, err := Maintain(ctx, &scriptDB{execErr: boom, chunks: [][]ArchivedEvent{archivedOn(day, 1)}}, discard); !errors.Is(err, boom) {
		t.Fatalf("delete error = %v", err)
	}
	rdb := resultDB{&scriptDB{execErr: boom, chunks: [][]ArchivedEvent{archivedOn(day, 1)}}}
	if _, err := Maintain(ctx, rdb, discard); !errors.Is(err, boom) {
		t.Fatalf("delete result error = %v", err)
	}
	db := &scriptDB{chunks: [][]ArchivedEvent{archivedOn(day, 1)}}
	_, err := Maintain(ctx, db, MaintenanceOptions{Archive: ArchiveSinkFunc(func(context.Context, ArchiveSegment) error { return boom })})
	if !errors.Is(err, boom) || len(db.deleted) != 0 {
		t.Fatalf("sink error = %v, deleted = %v; a failed archive must delete nothing", err, db.deleted)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Maintain(cancelled, &scriptDB{}, discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled error = %v", err)
	}
}

// liveMaintenanceDB creates a fresh database with the template migration.
func liveMaintenanceDB(t *testing.T) (context.Context, *database.PostgresDB) {
	t.Helper()
	dsn := os.Getenv("FOUNDATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_TEST_DATABASE_URL to run the live event log maintenance check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	name := fmt.Sprintf("eventlog_maint_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + name
	pool, err := pgxpool.New(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		if _, err := admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop live database: %v", err)
		}
	})
	sql, err := os.ReadFile(filepath.Join("..", "..", "..", "templates", "backend", "migrations", "000001_init.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("apply template migration: %v", err)
	}
	return ctx, database.WrapPostgresPool(pool)
}

func liveEnvelope(id string, at time.Time) events.Envelope {
	return events.Envelope{
		ID:            id,
		EventType:     "order:place:success",
		Payload:       eventlogObject(map[string]any{"order_id": id}),
		Metadata:      eventlogObject(map[string]any{"organization_id": "org_1", "correlation_id": "corr_" + id}),
		CorrelationID: "corr_" + id,
		SchemaVersion: events.EnvelopeSchemaVersion,
		Timestamp:     at,
	}
}

// seedEvent appends one real envelope and moves it to createdAt.
func seedEvent(ctx context.Context, t *testing.T, db *database.PostgresDB, id string, createdAt time.Time, published bool, attempts int) {
	t.Helper()
	entry, err := Append(ctx, db, liveEnvelope(id, createdAt))
	if err != nil {
		t.Fatalf("Append(%s) error = %v", id, err)
	}
	var publishedAt *time.Time
	if published {
		publishedAt = &createdAt
	}
	if err := db.Exec(ctx, `UPDATE foundation_event_log SET created_at = $2, published_at = $3, publish_attempts = $4 WHERE id = $1`,
		entry.ID, createdAt, publishedAt, attempts); err != nil {
		t.Fatalf("move %s: %v", id, err)
	}
}

// readArchiveDir returns every archived row and the relative file keys.
func readArchiveDir(t *testing.T, root string) ([]ArchivedEvent, []string) {
	t.Helper()
	var all []ArchivedEvent
	var keys []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		payload, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rows, err := ReadArchive(payload, 0)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		keys = append(keys, filepath.ToSlash(rel))
		all = append(all, rows...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(keys)
	return all, keys
}

func archivedEventIDs(t *testing.T, rows []ArchivedEvent) []string {
	t.Helper()
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		envelope, err := events.FromBinary(row.Envelope)
		if err != nil || envelope.ID != row.EventID {
			t.Fatalf("archived envelope %s does not decode to itself: %v", row.EventID, err)
		}
		ids = append(ids, row.EventID)
	}
	slices.Sort(ids)
	return ids
}

func eventIDsInTable(ctx context.Context, t *testing.T, db *database.PostgresDB) []string {
	t.Helper()
	rows, err := db.Query(ctx, `SELECT event_id FROM foundation_event_log ORDER BY event_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func TestMaintainLive(t *testing.T) {
	ctx, db := liveMaintenanceDB(t)
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	d3, d2 := today.AddDate(0, 0, -3), today.AddDate(0, 0, -2)
	at := func(day time.Time) time.Time { return day.Add(3 * time.Hour) }
	seedEvent(ctx, t, db, "evt_d3_a", at(d3), true, 1)
	seedEvent(ctx, t, db, "evt_d3_dead", at(d3), false, DefaultMaxAttempts) // a dead letter is settled
	seedEvent(ctx, t, db, "evt_d2_a", at(d2), true, 1)
	seedEvent(ctx, t, db, "evt_d2_b", at(d2), true, 1)
	seedEvent(ctx, t, db, "evt_d2_c", at(d2), true, 1)
	seedEvent(ctx, t, db, "evt_old_wait", at(d3), false, 2) // still retrying: kept
	seedEvent(ctx, t, db, "evt_fresh", now, true, 1)        // inside retention: kept

	root := t.TempDir()
	opts := MaintenanceOptions{ChunkRows: 2, Archive: DirArchiveSink{Root: root}}
	result, err := Maintain(ctx, db, opts)
	if err != nil {
		t.Fatalf("Maintain() error = %v", err)
	}
	if result.Archived != 5 || result.Deleted != 5 || len(result.Files) != 3 || result.Remaining {
		t.Fatalf("result = %+v", result)
	}
	rows, keys := readArchiveDir(t, root)
	day3, day2 := d3.Format(time.DateOnly), d2.Format(time.DateOnly)
	// IDs follow seed order: d3 holds 1-2, d2 holds 3-5 split at ChunkRows.
	wantKeys := []string{
		"eventlog/" + day3 + "/" + day3 + "_1-2.fea.zst",
		"eventlog/" + day2 + "/" + day2 + "_3-4.fea.zst",
		"eventlog/" + day2 + "/" + day2 + "_5-5.fea.zst",
	}
	if !slices.Equal(keys, wantKeys) || !slices.Equal(result.Files, wantKeys) {
		t.Fatalf("archive files = %v, result.Files = %v; want %v", keys, result.Files, wantKeys)
	}
	wantArchived := []string{"evt_d2_a", "evt_d2_b", "evt_d2_c", "evt_d3_a", "evt_d3_dead"}
	if got := archivedEventIDs(t, rows); !slices.Equal(got, wantArchived) {
		t.Fatalf("archived = %v, want %v", got, wantArchived)
	}
	if got := eventIDsInTable(ctx, t, db); !slices.Equal(got, []string{"evt_fresh", "evt_old_wait"}) {
		t.Fatalf("rows left = %v", got)
	}

	again, err := Maintain(ctx, db, opts)
	if err != nil || again.Archived != 0 || again.Deleted != 0 || len(again.Files) != 0 {
		t.Fatalf("second run must be a no-op: %+v, %v", again, err)
	}
	seedEvent(ctx, t, db, "evt_more_1", at(d2), true, 1)
	seedEvent(ctx, t, db, "evt_more_2", at(d2), true, 1)
	seedEvent(ctx, t, db, "evt_more_3", at(d2), true, 1)
	bounded, err := Maintain(ctx, db, MaintenanceOptions{ChunkRows: 2, MaxChunks: 1, Archive: DirArchiveSink{Root: root}})
	if err != nil || bounded.Deleted != 2 || !bounded.Remaining {
		t.Fatalf("bounded run = %+v, %v; want 2 deleted with work remaining", bounded, err)
	}
}

// TestMaintainArchiveUnpublishedLive covers an app with no relay, such as an
// audit-only event log: unpublished rows past retention are archived too.
func TestMaintainArchiveUnpublishedLive(t *testing.T) {
	ctx, db := liveMaintenanceDB(t)
	old := time.Now().UTC().AddDate(0, 0, -3)
	seedEvent(ctx, t, db, "evt_audit_1", old, false, 0)
	seedEvent(ctx, t, db, "evt_audit_2", old, false, 0)
	seedEvent(ctx, t, db, "evt_audit_fresh", time.Now().UTC(), false, 0)
	root := t.TempDir()
	kept, err := Maintain(ctx, db, MaintenanceOptions{Archive: DirArchiveSink{Root: root}})
	if err != nil || kept.Deleted != 0 {
		t.Fatalf("default run = %+v, %v; unpublished rows must stay", kept, err)
	}
	result, err := Maintain(ctx, db, MaintenanceOptions{Archive: DirArchiveSink{Root: root}, ArchiveUnpublished: true})
	if err != nil || result.Archived != 2 || result.Deleted != 2 {
		t.Fatalf("ArchiveUnpublished run = %+v, %v", result, err)
	}
	if got := eventIDsInTable(ctx, t, db); !slices.Equal(got, []string{"evt_audit_fresh"}) {
		t.Fatalf("rows left = %v", got)
	}
}

// TestEventIDStaysUniqueLive guards the reason the table is not partitioned:
// a replayed envelope with the same event_id must be rejected.
func TestEventIDStaysUniqueLive(t *testing.T) {
	ctx, db := liveMaintenanceDB(t)
	envelope := liveEnvelope("evt_once", time.Now().UTC())
	if _, err := Append(ctx, db, envelope); err != nil {
		t.Fatal(err)
	}
	_, err := Append(ctx, db, envelope)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23505" {
		t.Fatalf("second Append() error = %v; want unique violation 23505", err)
	}
}

type liveStreamAppender struct{ next int }

func (a *liveStreamAppender) XAdd(context.Context, string, redispkg.Values) (string, error) {
	a.next++
	return fmt.Sprintf("%d-0", a.next), nil
}

// TestPublishPendingLive runs the relay's claim and mark queries on the
// template table.
func TestPublishPendingLive(t *testing.T) {
	ctx, db := liveMaintenanceDB(t)
	now := time.Now().UTC()
	seedEvent(ctx, t, db, "evt_pub_a", now, false, 0)
	seedEvent(ctx, t, db, "evt_pub_b", now.Add(-time.Hour), false, 0)
	result, err := PublishPending(ctx, db, &liveStreamAppender{}, PublishOptions{Stream: "events"})
	if err != nil || result.Read != 2 || result.Published != 2 {
		t.Fatalf("PublishPending() = %+v, %v", result, err)
	}
	var pending int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM foundation_event_log WHERE published_at IS NULL`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending after publish = %d, %v", pending, err)
	}
}
