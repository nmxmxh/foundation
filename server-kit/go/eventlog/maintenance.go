package eventlog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

// Maintain keeps foundation_event_log small. The table is an outbox, not a
// history: once a row is settled and older than Retention, Maintain writes it
// to a daily archive file and deletes it.
//
// A row is settled when it is published or it reached MaxAttempts (a dead
// letter). Unsettled rows are never archived or deleted, however old, unless
// ArchiveUnpublished says no relay will ever publish them.
//
// Each archive file holds rows of one UTC day, named by that day, for example
// eventlog/2026-11-10/2026-11-10_120-4810.fea.zst. A quiet day fits in one
// file; a busy day is split every ChunkRows rows. The ID range in the name
// keeps names unique and stable, so a retry after a crash rewrites the same
// file instead of making a second one.
//
// The table is not partitioned. With a one-day window it stays small, so a
// bounded DELETE is cheap, and event_id stays globally unique. Partitioning
// pays only when a day's volume makes the DELETE and its vacuum expensive.
const (
	// DefaultRetention is how long a settled row stays in the table before maintenance archives it.
	DefaultRetention = 24 * time.Hour
	// DefaultArchiveChunkRows is the number of rows in one archive chunk.
	DefaultArchiveChunkRows = 20000
	// MaxArchiveChunkRows is the largest archive chunk.
	MaxArchiveChunkRows = 100000
	// DefaultMaxChunks bounds the chunks of one maintenance pass. The rest waits for the next pass.
	DefaultMaxChunks = 64
	// DefaultArchivePrefix starts each archive file name.
	DefaultArchivePrefix = "eventlog"

	settledPredicate = `(published_at IS NOT NULL OR publish_attempts >= $1)`
)

// ErrEventLogMissing reports that the event log table does not exist. Run the migration.
var ErrEventLogMissing = errors.New("eventlog table foundation_event_log does not exist")

// MaintenanceOptions configures Maintain.
type MaintenanceOptions struct {
	// Retention keeps settled rows younger than this. Default 24 hours.
	Retention time.Duration
	// MaxAttempts must match the relay's PublishOptions.MaxAttempts.
	MaxAttempts int
	// ArchiveUnpublished archives and deletes rows past retention whether or
	// not they were published. Set it only for an app that appends to the
	// event log as an audit record and runs no relay (no PublishPending).
	// WARNING: with a relay, it removes rows the relay has not published yet.
	ArchiveUnpublished bool
	// Archive receives every row before it is deleted.
	Archive ArchiveSink
	// ArchivePrefix starts every file key. Default "eventlog".
	ArchivePrefix string
	// DiscardWithoutArchive permits deletion with no Archive sink.
	// WARNING: the deleted facts are then gone. Set it only on purpose.
	DiscardWithoutArchive bool
	// ChunkRows bounds one archive file. Default 20000.
	ChunkRows int
	// MaxChunks bounds the files one run writes. Default 64.
	MaxChunks int
	// Now overrides the clock for tests.
	Now func() time.Time
}

// MaintenanceResult reports one run.
type MaintenanceResult struct {
	// Files lists the archive keys written, in order.
	Files    []string
	Archived int
	Deleted  int
	// Remaining reports that MaxChunks stopped the run before all expired
	// rows were archived. Run again, or raise MaxChunks.
	Remaining bool
}

// Maintain runs one bounded pass. Run it from one scheduled worker, for
// example hourly or daily. A second concurrent run only repeats work: a file
// is rewritten with the same content, and a delete finds no rows.
func Maintain(ctx context.Context, db database.DBTX, opts MaintenanceOptions) (MaintenanceResult, error) {
	if db == nil {
		return MaintenanceResult{}, ErrStoreRequired
	}
	ctx = normalizeContext(ctx)
	opts = normalizeMaintenance(opts)
	if opts.Archive == nil && !opts.DiscardWithoutArchive {
		return MaintenanceResult{}, ErrArchiveSinkRequired
	}
	if err := requireTable(ctx, db); err != nil {
		return MaintenanceResult{}, err
	}
	m := maintainer{db: db, opts: opts, now: opts.Now().UTC()}
	m.cutoff = m.now.Add(-opts.Retention)
	err := m.run(ctx)
	return m.result, err
}

func normalizeMaintenance(opts MaintenanceOptions) MaintenanceOptions {
	if opts.Retention <= 0 {
		opts.Retention = DefaultRetention
	}
	opts.MaxAttempts = normalizeMaxAttempts(opts.MaxAttempts)
	if opts.ArchivePrefix == "" {
		opts.ArchivePrefix = DefaultArchivePrefix
	}
	if opts.ChunkRows <= 0 {
		opts.ChunkRows = DefaultArchiveChunkRows
	}
	opts.ChunkRows = min(opts.ChunkRows, MaxArchiveChunkRows)
	if opts.MaxChunks <= 0 {
		opts.MaxChunks = DefaultMaxChunks
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return opts
}

func requireTable(ctx context.Context, db database.DBTX) error {
	var exists bool
	if err := db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, DefaultTable).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrEventLogMissing
	}
	return nil
}

type maintainer struct {
	db     database.DBTX
	opts   MaintenanceOptions
	now    time.Time
	cutoff time.Time
	result MaintenanceResult
}

// settled returns the row filter. $1 is always bound to MaxAttempts, so both
// forms take the same arguments.
func (m *maintainer) settled() string {
	if m.opts.ArchiveUnpublished {
		return `$1::int > 0`
	}
	return settledPredicate
}

// run archives and deletes expired settled rows in ID order, one UTC day per
// file, up to MaxChunks files.
func (m *maintainer) run(ctx context.Context) error {
	var lastID int64
	for range m.opts.MaxChunks {
		if err := ctxErr(ctx); err != nil {
			return err
		}
		rows, err := m.readChunk(ctx, lastID)
		if err != nil || len(rows) == 0 {
			return err
		}
		day := sameDayPrefix(rows)
		if err := m.writeFile(ctx, day); err != nil {
			return err
		}
		if err := m.deleteRows(ctx, day); err != nil {
			return err
		}
		lastID = day[len(day)-1].ID
	}
	more, err := m.readChunk(ctx, lastID)
	if err != nil {
		return err
	}
	m.result.Remaining = len(more) > 0
	return nil
}

// sameDayPrefix returns the leading rows that share the first row's UTC day,
// so one file never mixes two days. The rest is read again next chunk.
func sameDayPrefix(rows []ArchivedEvent) []ArchivedEvent {
	day := rows[0].CreatedAt.UTC().Format(time.DateOnly)
	for i := 1; i < len(rows); i++ {
		if rows[i].CreatedAt.UTC().Format(time.DateOnly) != day {
			return rows[:i]
		}
	}
	return rows
}

// readChunk reads up to ChunkRows settled rows created before the cutoff,
// after afterID, in ID order.
func (m *maintainer) readChunk(ctx context.Context, afterID int64) ([]ArchivedEvent, error) {
	query := fmt.Sprintf(`
		SELECT id, created_at, event_id, event_type, organization_id, envelope,
			published_at IS NOT NULL,
			published_at IS NULL AND publish_attempts >= $1
		FROM %s
		WHERE id > $2 AND created_at < $3 AND `+m.settled()+`
		ORDER BY id
		LIMIT $4`, pgx.Identifier{DefaultTable}.Sanitize())
	rows, err := m.db.Query(ctx, query, m.opts.MaxAttempts, afterID, m.cutoff, m.opts.ChunkRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]ArchivedEvent, 0, m.opts.ChunkRows)
	for rows.Next() {
		var event ArchivedEvent
		if err := rows.Scan(&event.ID, &event.CreatedAt, &event.EventID, &event.EventType,
			&event.OrganizationID, &event.Envelope, &event.Published, &event.DeadLetter); err != nil {
			return nil, err
		}
		event.CreatedAt = event.CreatedAt.UTC()
		events = append(events, event)
	}
	return events, rows.Err()
}

func (m *maintainer) writeFile(ctx context.Context, rows []ArchivedEvent) error {
	if m.opts.Archive == nil {
		return nil // DiscardWithoutArchive
	}
	segment, err := buildArchiveSegment(m.opts.ArchivePrefix, DefaultTable, rows, m.now)
	if err != nil {
		return err
	}
	if err := m.opts.Archive.WriteArchive(ctx, segment); err != nil {
		return fmt.Errorf("eventlog archive %s: %w", segment.Key, err)
	}
	m.result.Files = append(m.result.Files, segment.Key)
	m.result.Archived += len(rows)
	return nil
}

// deleteRows deletes the archived rows. The settled and cutoff conditions are
// repeated, so a row that an operator reset after the read is kept.
func (m *maintainer) deleteRows(ctx context.Context, rows []ArchivedEvent) error {
	ids := make([]int64, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	query := fmt.Sprintf(`DELETE FROM %s WHERE id = ANY($2) AND created_at < $3 AND `+m.settled(),
		pgx.Identifier{DefaultTable}.Sanitize())
	if executor, ok := m.db.(database.ResultExecutor); ok {
		result, err := executor.ExecResult(ctx, query, m.opts.MaxAttempts, ids, m.cutoff)
		if err != nil {
			return err
		}
		m.result.Deleted += int(result.RowsAffected())
		return nil
	}
	if err := m.db.Exec(ctx, query, m.opts.MaxAttempts, ids, m.cutoff); err != nil {
		return err
	}
	m.result.Deleted += len(ids)
	return nil
}
