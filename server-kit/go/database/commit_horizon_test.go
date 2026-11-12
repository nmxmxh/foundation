package database

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type horizonRow struct {
	value uint64
	err   error
}

func (r horizonRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*(dest[0].(*uint64)) = r.value
	return nil
}

type horizonDB struct {
	row   horizonRow
	query string
}

func (h *horizonDB) Exec(context.Context, string, ...any) error { return nil }
func (h *horizonDB) Query(context.Context, string, ...any) (Rows, error) {
	return nil, errors.New("not used")
}
func (h *horizonDB) QueryRow(_ context.Context, query string, _ ...any) RowScanner {
	h.query = query
	return h.row
}

func TestCommitHorizon(t *testing.T) {
	ctx := context.Background()
	if _, err := CommitHorizon(ctx, nil); !errors.Is(err, ErrCommitHorizonUnavailable) {
		t.Fatalf("nil db error = %v", err)
	}
	db := &horizonDB{row: horizonRow{value: 754}}
	got, err := CommitHorizon(ctx, db)
	if err != nil || got != 754 {
		t.Fatalf("CommitHorizon() = %d, %v; want 754, nil", got, err)
	}
	// xmin, never xmax: xmax is the next ID to assign, and in-progress
	// writers sit below it. The live hermes test proves xmax loses rows.
	if !strings.Contains(db.query, "pg_snapshot_xmin(pg_current_snapshot())") {
		t.Fatalf("horizon query = %q, want pg_snapshot_xmin", db.query)
	}
	db.row = horizonRow{}
	if _, err := CommitHorizon(ctx, db); !errors.Is(err, ErrCommitHorizonUnavailable) {
		t.Fatalf("zero horizon error = %v", err)
	}
	boom := errors.New("boom")
	db.row = horizonRow{err: boom}
	if _, err := CommitHorizon(ctx, db); !errors.Is(err, boom) {
		t.Fatalf("scan error = %v, want boom", err)
	}
}
