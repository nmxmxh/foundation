package database

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kitlogger "github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
)

// UpsertGroupCommitEnv selects the PostgresDB.UpsertRecord lane.
// "hybrid" (the default) groups calls only under load; "off" runs every call directly.
const UpsertGroupCommitEnv = "DB_UPSERT_GROUP_COMMIT"

const (
	// upsertHybridThreshold is the in-flight count above which calls group.
	// At or below it, one direct statement is faster (see docs/evidence/group_commit_2026-11-24.md).
	upsertHybridThreshold = 16
	upsertCloseTimeout    = 5 * time.Second
)

// upsertLane routes UpsertRecord calls. Under light load a call runs one
// direct statement. Above the threshold it joins a GroupCommitter batch that
// UpsertRecordsBatch writes in one statement, which has the same outcome as
// sequential calls (last write wins, unchanged data keeps updated_at).
type upsertLane struct {
	threshold int64
	inflight  atomic.Int64

	mu     sync.Mutex // Guards group and closed.
	group  *GroupCommitter[*upsertCall]
	closed bool
}

type upsertCall struct {
	rec DomainRecord
	out DomainRecord
}

// HybridThresholdForPool returns the in-flight threshold above which direct
// operations switch to group commit so unbatched callers never saturate the pool.
func HybridThresholdForPool(maxConns int) int64 {
	if maxConns <= 0 {
		return upsertHybridThreshold
	}
	return int64(clampInt(maxConns/2, 4, upsertHybridThreshold))
}

// newUpsertLane returns nil when the environment turns grouping off.
func newUpsertLane(getenv func(string) string, maxConns int) *upsertLane {
	raw := strings.ToLower(strings.TrimSpace(getenv(UpsertGroupCommitEnv)))
	switch raw {
	case "off":
		return nil
	case "", "hybrid":
	default:
		kitlogger.Default().Warn("invalid "+UpsertGroupCommitEnv+"; using hybrid", "value", raw)
	}
	return &upsertLane{threshold: HybridThresholdForPool(maxConns)}
}

// committer starts the group on first use. It returns nil after close, so a
// late call runs directly and meets the closed pool's own error.
func (l *upsertLane) committer(db *PostgresDB) *GroupCommitter[*upsertCall] {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	if l.group == nil {
		// The flush is one statement, so the batch is one implicit transaction.
		l.group, _ = NewGroupCommitter(db, upsertGroupFlush, GroupCommitOptions{
			MaxBatch:            256,
			Writers:             2,
			QueueSize:           1024,
			ImplicitTransaction: true,
		})
	}
	return l.group
}

func (l *upsertLane) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.closed = true
	group := l.group
	l.mu.Unlock()
	if group == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), upsertCloseTimeout)
	defer cancel()
	_ = group.Close(ctx)
}

// upsertGrouped submits one validated record and waits for its batch to commit.
func (db *PostgresDB) upsertGrouped(ctx context.Context, group *GroupCommitter[*upsertCall], rec DomainRecord) (DomainRecord, error) {
	start := time.Now()
	call := &upsertCall{rec: rec}
	err := group.Submit(ctx, call)
	recordDatabaseOperation("upsert_record", start, err)
	if err != nil {
		return DomainRecord{}, err
	}
	return call.out, nil
}

// upsertGroupFlush writes one batch. A build error happens before any write,
// so it is marked for a retry per item. A pool acquire timeout also wrote
// nothing, but a retry per item would only add load, so every caller gets it.
func upsertGroupFlush(ctx context.Context, tx DBTX, batch []*upsertCall) error {
	db, ok := tx.(*PostgresDB)
	if !ok {
		return RejectGroupFlush(errors.New("grouped upsert needs *PostgresDB"))
	}
	records := make([]DomainRecord, len(batch))
	for i, call := range batch {
		records[i] = call.rec
	}
	input, err := buildBatchUpsertInput(records)
	if err != nil {
		return RejectGroupFlush(err)
	}
	out, err := db.upsertBatchInput(ctx, input)
	if errors.Is(err, ErrPoolAcquireTimeout) {
		return FailGroupBatch(err)
	}
	if err != nil {
		return err
	}
	for i, call := range batch {
		call.out = out[i]
	}
	return nil
}
