package hermes

import (
	"context"
	"errors"
	"strings"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

// ChangedInCommits streams the changes of one source whose writing
// transaction ID is in the half-open window [from, to). It is the
// commit-ordered counterpart of ChangedSince, and it cannot skip a row.
//
// The source table carries a change_xid xid8 column that the
// foundation_stamp_change_xid trigger keeps equal to pg_current_xact_id() of
// the last writer (see database.ChangeXIDTriggerSQL). A tombstone table that
// announces hard deletes carries the same column. Read both with:
//
//	WHERE change_xid >= $1 AND change_xid < $2
//
// pgx encodes a uint64 argument as xid8, so from and to bind directly.
//
// Visit changes in ascending change_xid order. At an equal change_xid, visit
// deletions before upserts. A record that one transaction deleted and created
// again then ends in the state the table holds. The sweeper keeps visit order:
// it flushes the pending kind before it accepts the other kind.
//
// Bound each query with LIMIT and page by (change_xid, key). The window is
// complete only when visit has seen every row in it. Return an error rather
// than a partial window: the cursor then holds and the next pass re-reads.
type ChangedInCommits func(ctx context.Context, from, to uint64, visit func(rec database.DomainRecord, deleted bool) error) error

// CommitHorizonFunc returns the oldest transaction ID still in progress.
// Use database.CommitHorizon against the same database the sources read.
type CommitHorizonFunc func(ctx context.Context) (uint64, error)

var errCommitHorizonRequired = errors.New("hermes commit source requires MirrorSweepOptions.CommitHorizon")

// AddCommitSource registers one commit-ordered source. Call before Run.
//
// Prefer it to AddSource for any table you can add change_xid to. A time
// cursor reads updated_at > cursor, and updated_at = NOW() is the START time
// of the writing transaction. A transaction that started before a faster one
// but commits after it lands behind the cursor and is never swept. A commit
// source reads [cursor, horizon) and moves the cursor to the horizon. Every
// ID below the horizon has finished, so no row can arrive behind it.
func (m *MirrorSweeper) AddCommitSource(name string, changed ChangedInCommits) error {
	name = strings.TrimSpace(name)
	if name == "" || changed == nil {
		return errors.New("hermes mirror commit source requires a name and a ChangedInCommits")
	}
	if m.opts.CommitHorizon == nil {
		return errCommitHorizonRequired
	}
	return m.register(&mirrorSource{name: name, committed: changed})
}

// AddScopeCommitSource registers a commit-ordered source under the canonical
// name for its (domain, collection) scope, so ScopeSignal can wake it. One
// commit source carries both upserts and deletions for the scope.
func (m *MirrorSweeper) AddScopeCommitSource(domain, collection string, changed ChangedInCommits) error {
	return m.AddCommitSource(ScopeSourceName(domain, collection), changed)
}

// commitBatcher keeps one pending batch of a single kind. A change of kind
// flushes first, so the projected store applies changes in visit order.
type commitBatcher struct {
	sweeper *MirrorSweeper
	batch   []database.DomainRecord
	deletes bool
	swept   int
}

func (c *commitBatcher) add(ctx context.Context, rec database.DomainRecord, deleted bool) error {
	if len(c.batch) > 0 && deleted != c.deletes {
		if err := c.flush(ctx); err != nil {
			return err
		}
	}
	c.deletes = deleted
	c.batch = append(c.batch, rec)
	c.swept++
	if len(c.batch) >= c.sweeper.opts.BatchSize {
		return c.flush(ctx)
	}
	return nil
}

func (c *commitBatcher) flush(ctx context.Context) error {
	if len(c.batch) == 0 {
		return nil
	}
	var err error
	if c.deletes {
		err = c.sweeper.projected.deleteRecordsConverging(ctx, c.batch)
	} else {
		_, err = c.sweeper.projected.upsertRecordsConverging(ctx, c.batch)
	}
	if err != nil {
		return err
	}
	c.batch = c.batch[:0]
	return nil
}

// sweepCommits reads one window [cursor, horizon) and returns the new cursor.
// The horizon is read before the rows: any ID below it finished before the
// rows query took its snapshot, so the window is complete when the query is.
// On error the cursor holds and the window is read again next pass.
func (m *MirrorSweeper) sweepCommits(ctx context.Context, src *mirrorSource) (int, uint64, error) {
	horizon, err := m.opts.CommitHorizon(ctx)
	if err != nil {
		return 0, src.commitCursor, err
	}
	if horizon <= src.commitCursor {
		// No transaction finished since the last window. A long writer holds
		// the horizon back; its rows wait for it, they are not lost.
		return 0, src.commitCursor, nil
	}
	batcher := &commitBatcher{sweeper: m, batch: make([]database.DomainRecord, 0, m.opts.BatchSize)}
	err = src.committed(ctx, src.commitCursor, horizon, func(rec database.DomainRecord, deleted bool) error {
		return batcher.add(ctx, rec, deleted)
	})
	if err == nil {
		err = batcher.flush(ctx)
	}
	if err != nil {
		return batcher.swept - len(batcher.batch), src.commitCursor, err
	}
	return batcher.swept, horizon, nil
}
