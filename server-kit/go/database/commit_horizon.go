package database

import (
	"context"
	"errors"
)

// ChangeXIDColumn is the column name that a commit-ordered change source uses.
// The column holds pg_current_xact_id() of the transaction that last wrote
// the row. ChangeXIDTriggerSQL keeps it current on UPDATE.
const ChangeXIDColumn = "change_xid"

// ChangeXIDTriggerSQL defines the trigger function that stamps change_xid.
// Attach it to a source table with a BEFORE INSERT OR UPDATE trigger. The
// template migration installs the same function.
const ChangeXIDTriggerSQL = `
CREATE OR REPLACE FUNCTION foundation_stamp_change_xid()
RETURNS TRIGGER AS $$
BEGIN
    NEW.change_xid := pg_current_xact_id();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
`

// ErrCommitHorizonUnavailable reports that the database returned no horizon.
var ErrCommitHorizonUnavailable = errors.New("database commit horizon is unavailable")

// CommitHorizon returns the oldest transaction ID that is still in progress.
//
// Every transaction with an ID below the horizon has committed or aborted.
// A row stamped with such an ID is therefore visible to any statement that
// starts after this call, and no row can later appear below the horizon.
// That is the property a time cursor does not have: NOW() is the start time
// of a transaction, so a slow writer can commit a row behind a cursor that
// already moved past it.
//
// Read the horizon BEFORE the rows. Read rows with change_xid in
// [cursor, horizon), then move the cursor to the horizon. A long transaction
// holds the horizon back. That delays rows but never loses them.
func CommitHorizon(ctx context.Context, db DBTX) (uint64, error) {
	if db == nil {
		return 0, ErrCommitHorizonUnavailable
	}
	var horizon uint64
	if err := db.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())`).Scan(&horizon); err != nil {
		return 0, err
	}
	if horizon == 0 {
		return 0, ErrCommitHorizonUnavailable
	}
	return horizon, nil
}
