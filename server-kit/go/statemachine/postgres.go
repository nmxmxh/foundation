package statemachine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/eventlog"
)

// SchemaSQL creates the state and event tables of the state machine lane. Every statement is idempotent.
// Add it to a migration. New apps get it in the template init migration.
//
// foundation_aggregate_state holds one row per aggregate: the source of truth for queries.
// foundation_aggregate_events holds the ordered events: the proof that replays to the row.
// Event payloads are bytes in the codec encoding, so protobuf and JSON events share one table.
// The events table is not archived by eventlog maintenance. Its outbox copies are.
const SchemaSQL = `
CREATE TABLE IF NOT EXISTS foundation_aggregate_state (
    aggregate_type TEXT NOT NULL,
    organization_id TEXT NOT NULL,
    aggregate_id TEXT NOT NULL,
    version BIGINT NOT NULL CHECK (version > 0),
    state JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (aggregate_type, organization_id, aggregate_id)
);

CREATE TABLE IF NOT EXISTS foundation_aggregate_events (
    aggregate_type TEXT NOT NULL,
    organization_id TEXT NOT NULL,
    aggregate_id TEXT NOT NULL,
    version BIGINT NOT NULL CHECK (version > 0),
    event_id TEXT NOT NULL,
    event_type TEXT NOT NULL,
    payload_encoding TEXT NOT NULL,
    payload BYTEA NOT NULL,
    correlation_id TEXT NOT NULL,
    idempotency_key TEXT NOT NULL DEFAULT '',
    occurred_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (aggregate_type, organization_id, aggregate_id, version),
    CONSTRAINT foundation_aggregate_events_event_unique UNIQUE (event_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_foundation_aggregate_events_idempotency
    ON foundation_aggregate_events (aggregate_type, organization_id, aggregate_id, idempotency_key)
    WHERE idempotency_key <> '';
`

// SchemaDownSQL drops the tables of SchemaSQL.
// WARNING: It deletes all aggregate state and events. Use it only in a down migration.
const SchemaDownSQL = `
DROP TABLE IF EXISTS foundation_aggregate_events;
DROP TABLE IF EXISTS foundation_aggregate_state;
`

// TransactionalDB is a database that can begin a transaction. PostgresStore needs one,
// because the state, the events, and the outbox must commit together.
type TransactionalDB interface {
	database.DBTX
	database.TxBeginner
}

// PostgresStore is the production Store. Commit writes the state row, the events, and the
// eventlog outbox rows in one transaction.
type PostgresStore struct {
	db TransactionalDB
}

// NewPostgresStore returns a Store on db. The tables of SchemaSQL must exist.
func NewPostgresStore(db TransactionalDB) (*PostgresStore, error) {
	if db == nil {
		return nil, errors.New("statemachine: database is required")
	}
	return &PostgresStore{db: db}, nil
}

const (
	loadStateSQL = `SELECT version, state FROM foundation_aggregate_state
WHERE aggregate_type = $1 AND organization_id = $2 AND aggregate_id = $3`
	findIdempotentSQL = `SELECT version FROM foundation_aggregate_events
WHERE aggregate_type = $1 AND organization_id = $2 AND aggregate_id = $3 AND idempotency_key = $4`
	insertStateSQL = `INSERT INTO foundation_aggregate_state (aggregate_type, organization_id, aggregate_id, version, state)
VALUES ($1, $2, $3, $4, $5::jsonb)
ON CONFLICT (aggregate_type, organization_id, aggregate_id) DO NOTHING
RETURNING version`
	updateStateSQL = `UPDATE foundation_aggregate_state SET version = $4, state = $5::jsonb, updated_at = NOW()
WHERE aggregate_type = $1 AND organization_id = $2 AND aggregate_id = $3 AND version = $6
RETURNING version`
	insertEventSQL = `INSERT INTO foundation_aggregate_events (aggregate_type, organization_id, aggregate_id, version,
    event_id, event_type, payload_encoding, payload, correlation_id, idempotency_key, occurred_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`
	streamSQL = `SELECT version, event_id, event_type, payload_encoding, payload, correlation_id, idempotency_key, occurred_at
FROM foundation_aggregate_events
WHERE aggregate_type = $1 AND organization_id = $2 AND aggregate_id = $3 AND version > $4
ORDER BY version LIMIT $5`
	keysSQL = `SELECT organization_id, aggregate_id FROM foundation_aggregate_state
WHERE aggregate_type = $1 AND (organization_id, aggregate_id) > ($2, $3)
ORDER BY organization_id, aggregate_id LIMIT $4`
)

// Load returns the state row of key, and reports whether it exists.
func (s *PostgresStore) Load(ctx context.Context, key Key) (Snapshot, bool, error) {
	var snap Snapshot
	err := s.db.QueryRow(ctx, loadStateSQL, key.Type, key.OrganizationID, key.ID).Scan(&snap.Version, &snap.State)
	if isNoRows(err) {
		return Snapshot{}, false, nil
	}
	if err != nil {
		return Snapshot{}, false, fmt.Errorf("statemachine: load %s: %w", key, err)
	}
	return snap, true, nil
}

// FindIdempotent returns the version of the event that carries idempotencyKey, and reports whether it exists.
func (s *PostgresStore) FindIdempotent(ctx context.Context, key Key, idempotencyKey string) (int64, bool, error) {
	var version int64
	err := s.db.QueryRow(ctx, findIdempotentSQL, key.Type, key.OrganizationID, key.ID, idempotencyKey).Scan(&version)
	if isNoRows(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("statemachine: idempotency lookup %s: %w", key, err)
	}
	return version, true, nil
}

// Commit writes change in one transaction. A changed version or a duplicate event returns ErrVersionConflict.
func (s *PostgresStore) Commit(ctx context.Context, change Change) error {
	if len(change.Records) == 0 {
		return errors.New("statemachine: a change needs at least one record")
	}
	err := database.Atomic(ctx, s.db, func(tx database.DBTX) error {
		if err := writeState(ctx, tx, change); err != nil {
			return err
		}
		for _, rec := range change.Records {
			k := change.Key
			if err := tx.Exec(ctx, insertEventSQL, k.Type, k.OrganizationID, k.ID, rec.Version, rec.EventID,
				rec.EventType, rec.PayloadEncoding, rec.Payload, rec.CorrelationID, rec.IdempotencyKey,
				rec.OccurredAt); err != nil {
				return err
			}
		}
		if len(change.Outbox) > 0 {
			if _, err := eventlog.AppendBatch(ctx, tx, change.Outbox); err != nil {
				return err
			}
		}
		return nil
	})
	if isConflict(err) {
		return ErrVersionConflict
	}
	return err
}

// writeState inserts the first state row or moves an existing row from Expected to the new version.
func writeState(ctx context.Context, tx database.DBTX, change Change) error {
	k := change.Key
	next := change.Records[len(change.Records)-1].Version
	var stored int64
	var err error
	if change.Expected == 0 {
		err = tx.QueryRow(ctx, insertStateSQL, k.Type, k.OrganizationID, k.ID, next, string(change.State)).Scan(&stored)
	} else {
		err = tx.QueryRow(ctx, updateStateSQL, k.Type, k.OrganizationID, k.ID, next, string(change.State),
			change.Expected).Scan(&stored)
	}
	if isNoRows(err) {
		return ErrVersionConflict
	}
	return err
}

// Stream returns up to limit events of key with a version above afterVersion, in version order.
func (s *PostgresStore) Stream(ctx context.Context, key Key, afterVersion int64, limit int) ([]Record, error) {
	rows, err := s.db.Query(ctx, streamSQL, key.Type, key.OrganizationID, key.ID, afterVersion, limit)
	if err != nil {
		return nil, fmt.Errorf("statemachine: stream %s: %w", key, err)
	}
	defer rows.Close()
	out := make([]Record, 0, min(limit, replayPageSize))
	for rows.Next() {
		var rec Record
		var occurred time.Time
		if err := rows.Scan(&rec.Version, &rec.EventID, &rec.EventType, &rec.PayloadEncoding, &rec.Payload,
			&rec.CorrelationID, &rec.IdempotencyKey, &occurred); err != nil {
			return nil, err
		}
		rec.OccurredAt = occurred.UTC()
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Keys returns up to limit keys of aggregateType after the key after, ordered by organization ID, then ID.
func (s *PostgresStore) Keys(ctx context.Context, aggregateType string, after Key, limit int) ([]Key, error) {
	rows, err := s.db.Query(ctx, keysSQL, aggregateType, after.OrganizationID, after.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("statemachine: keys %s: %w", aggregateType, err)
	}
	defer rows.Close()
	var out []Key
	for rows.Next() {
		key := Key{Type: aggregateType}
		if err := rows.Scan(&key.OrganizationID, &key.ID); err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	return out, rows.Err()
}

func isNoRows(err error) bool {
	kind, ok := database.ClassifyKind(err)
	return ok && kind == domainerr.KindNotFound
}

// sqlStateUniqueViolation is the Postgres code for a duplicate key. A concurrent commit causes it.
const sqlStateUniqueViolation = "23505"

// isConflict reports a version conflict or a unique violation. Other constraint errors are not retried.
func isConflict(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrVersionConflict) {
		return true
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == sqlStateUniqueViolation
}
