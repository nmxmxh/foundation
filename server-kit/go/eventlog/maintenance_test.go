package eventlog

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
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
