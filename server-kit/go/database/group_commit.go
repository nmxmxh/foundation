package database

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// GroupCommitter merges many small independent writes into shared transactions.
//
// Each Submit returns only after the transaction that holds its item commits,
// so the acknowledgement stays durable. Batching is adaptive: a writer takes
// the first queued item, then every item already queued, up to MaxBatch. It
// never waits for a batch to fill. Under light load a batch holds one item and
// adds no delay. Under heavy load batches grow, and transaction overhead falls.
//
// Use it for append-style writes that need no per-request read-modify-write:
// charges, ledger entries, audit and event rows. The flush function must make
// every item idempotent (for example, ON CONFLICT DO NOTHING on a key), because
// a Submit whose context ends can still commit.
//
// See docs/database_practices.md, "Group commit lane", for the measurements.
type GroupCommitter[T any] struct {
	db    DBTX
	flush GroupFlushFunc[T]
	opts  GroupCommitOptions

	mu     sync.RWMutex // Guards closed and the send on in.
	closed bool
	in     chan *groupItem[T]
	wg     sync.WaitGroup

	commits   atomic.Int64
	items     atomic.Int64
	fallbacks atomic.Int64
	failures  atomic.Int64
	abandoned atomic.Int64
	unknown   atomic.Int64
}

// GroupFlushFunc writes one batch inside one transaction. The batch is never empty.
// With ImplicitTransaction, tx is the committer's database, and the single round trip is the transaction.
type GroupFlushFunc[T any] func(ctx context.Context, tx DBTX, batch []T) error

// GroupCommitOptions bounds a GroupCommitter. Zero fields take the defaults.
type GroupCommitOptions struct {
	MaxBatch     int           // Items per transaction. Default 256.
	Writers      int           // Concurrent flushing transactions. Default 2.
	QueueSize    int           // Items waiting for a writer. Default 4096.
	FlushTimeout time.Duration // Deadline for one flush, fallback included. Default 5s.
	// DefiniteFailure reports that a failed flush wrote nothing, so each item
	// may retry alone. Default IsDefiniteFailure. An error it rejects ends the
	// batch with ErrGroupCommitOutcomeUnknown and no retry.
	DefiniteFailure func(error) bool
	// ImplicitTransaction declares that the flush sends one statement, or one
	// pgx batch (one pipeline, one Sync). PostgreSQL commits either as one
	// implicit transaction, so the committer skips BEGIN and COMMIT and saves
	// two round trips per batch. Leave it false when the flush needs more than
	// one round trip; it then runs inside Atomic.
	ImplicitTransaction bool
}

// GroupCommitStats is a snapshot of committer counters.
type GroupCommitStats struct {
	Commits   int64 // Transactions committed.
	Items     int64 // Items committed.
	Fallbacks int64 // Batches split into single-item transactions after an error.
	Failures  int64 // Items that returned an error to Submit.
	Abandoned int64 // Items dropped unwritten because their Submit context ended first.
	Unknown   int64 // Items that got ErrGroupCommitOutcomeUnknown.
	Queued    int   // Items waiting now.
}

// ErrGroupCommitClosed reports a Submit after Close.
var ErrGroupCommitClosed = errors.New("database group committer is closed")

// ErrGroupCommitOutcomeUnknown reports a batch that failed without a definite
// answer from the server, for example a timeout or a lost connection. The
// batch can have committed. Retry only with an idempotency key.
var ErrGroupCommitOutcomeUnknown = errors.New("database group commit outcome unknown")

// errGroupFlushRejected marks a flush error that happened before any write.
var errGroupFlushRejected = errors.New("group flush rejected before write")

// RejectGroupFlush marks err as a failure that wrote nothing, for example a
// validation error found before the flush sends its statement.
func RejectGroupFlush(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", errGroupFlushRejected, err)
}

// errGroupBatchFailed marks a flush error that wrote nothing and is not about one item.
var errGroupBatchFailed = errors.New("group batch failed before write")

// FailGroupBatch marks err as a failure that wrote nothing and that a retry per
// item would not fix, for example a pool acquire timeout. Every caller in the
// batch gets err, with no retry. Use it only for an error that holds no row data.
func FailGroupBatch(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", errGroupBatchFailed, err)
}

// IsDefiniteFailure reports that err proves the write did not happen: the
// server returned an error, which rolls the transaction back, or the flush
// marked the error with RejectGroupFlush. A timeout, a cancel, or a lost
// connection is not definite, because the commit can have happened.
func IsDefiniteFailure(err error) bool {
	if errors.Is(err, errGroupFlushRejected) || errors.Is(err, errGroupBatchFailed) {
		return true
	}
	_, ok := errors.AsType[*pgconn.PgError](err)
	return ok
}

const (
	defaultGroupMaxBatch     = 256
	defaultGroupWriters      = 2
	defaultGroupQueueSize    = 4096
	defaultGroupFlushTimeout = 5 * time.Second
	maxGroupWriters          = 64
)

type groupItem[T any] struct {
	ctx   context.Context
	value T
	done  chan error
}

// NewGroupCommitter starts the writers. Call Close to stop them.
func NewGroupCommitter[T any](db DBTX, flush GroupFlushFunc[T], opts GroupCommitOptions) (*GroupCommitter[T], error) {
	if db == nil {
		return nil, errors.New("database is required for group commit")
	}
	if flush == nil {
		return nil, errors.New("flush function is required for group commit")
	}
	opts = normalizeGroupCommitOptions(opts)
	g := &GroupCommitter[T]{db: db, flush: flush, opts: opts, in: make(chan *groupItem[T], opts.QueueSize)}
	for range opts.Writers {
		g.wg.Add(1)
		go g.run()
	}
	return g, nil
}

func normalizeGroupCommitOptions(opts GroupCommitOptions) GroupCommitOptions {
	if opts.MaxBatch <= 0 {
		opts.MaxBatch = defaultGroupMaxBatch
	}
	if opts.Writers <= 0 {
		opts.Writers = defaultGroupWriters
	}
	opts.Writers = min(opts.Writers, maxGroupWriters)
	if opts.QueueSize <= 0 {
		opts.QueueSize = defaultGroupQueueSize
	}
	if opts.FlushTimeout <= 0 {
		opts.FlushTimeout = defaultGroupFlushTimeout
	}
	if opts.DefiniteFailure == nil {
		opts.DefiniteFailure = IsDefiniteFailure
	}
	return opts
}

// Submit queues one item and waits for its transaction to commit.
// A full queue applies backpressure until ctx ends.
//
// When ctx ends before the item's batch forms, the item is dropped unwritten.
//
// CAUTION: when ctx ends while the item's batch is in flight, Submit returns
// ctx.Err(), but the item can still commit. Make the flush idempotent.
func (g *GroupCommitter[T]) Submit(ctx context.Context, value T) error {
	if ctx == nil {
		ctx = context.Background()
	}
	item := &groupItem[T]{ctx: ctx, value: value, done: make(chan error, 1)}
	if err := g.enqueue(ctx, item); err != nil {
		return err
	}
	select {
	case err := <-item.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *GroupCommitter[T]) enqueue(ctx context.Context, item *groupItem[T]) error {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.closed {
		return ErrGroupCommitClosed
	}
	select {
	case g.in <- item:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops new Submits, commits every queued item, and waits for the writers.
// It returns ctx.Err() if ctx ends first; the writers then finish in the background.
func (g *GroupCommitter[T]) Close(ctx context.Context) error {
	g.mu.Lock()
	if !g.closed {
		g.closed = true
		close(g.in)
	}
	g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(done)
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stats returns the current counters.
func (g *GroupCommitter[T]) Stats() GroupCommitStats {
	return GroupCommitStats{
		Commits:   g.commits.Load(),
		Items:     g.items.Load(),
		Fallbacks: g.fallbacks.Load(),
		Failures:  g.failures.Load(),
		Abandoned: g.abandoned.Load(),
		Unknown:   g.unknown.Load(),
		Queued:    len(g.in),
	}
}

func (g *GroupCommitter[T]) run() {
	defer g.wg.Done()
	batch := make([]*groupItem[T], 0, g.opts.MaxBatch)
	for first := range g.in {
		batch = append(batch[:0], first)
	drain:
		for len(batch) < g.opts.MaxBatch {
			select {
			case item, ok := <-g.in:
				if !ok {
					break drain
				}
				batch = append(batch, item)
			default:
				break drain
			}
		}
		if live := g.dropAbandoned(batch); len(live) > 0 {
			g.commitBatch(live)
		}
		clear(batch)
	}
}

// dropAbandoned answers items whose Submit context already ended, and
// returns the rest. A caller that stopped waiting never gets a write it no longer expects.
func (g *GroupCommitter[T]) dropAbandoned(batch []*groupItem[T]) []*groupItem[T] {
	live := batch[:0]
	for _, item := range batch {
		if err := item.ctx.Err(); err != nil {
			g.abandoned.Add(1)
			item.done <- err
			continue
		}
		live = append(live, item)
	}
	return live
}

// commitBatch writes the batch in one transaction. After a definite failure,
// each item retries alone, so one bad item fails only its own Submit. After an
// ambiguous failure, nothing retries: the batch can have committed, and a
// retry would apply it twice.
func (g *GroupCommitter[T]) commitBatch(batch []*groupItem[T]) {
	ctx, cancel := context.WithTimeout(context.Background(), g.opts.FlushTimeout)
	defer cancel()
	values := make([]T, len(batch))
	for i, item := range batch {
		values[i] = item.value
	}
	err := g.flushValues(ctx, values)
	switch {
	case err == nil:
		g.finish(batch, nil)
	case !g.opts.DefiniteFailure(err):
		g.unknown.Add(int64(len(batch)))
		g.finish(batch, outcomeUnknown(err))
	case len(batch) == 1 || errors.Is(err, errGroupBatchFailed):
		g.finish(batch, err)
	default:
		g.fallbacks.Add(1)
		for i := range batch {
			g.finish(batch[i:i+1], g.retryAlone(ctx, values[i:i+1]))
		}
	}
}

// retryAlone writes one item after a definite batch failure. An ambiguous
// failure here is also reported as unknown.
func (g *GroupCommitter[T]) retryAlone(ctx context.Context, values []T) error {
	err := g.flushValues(ctx, values)
	if err != nil && !g.opts.DefiniteFailure(err) {
		g.unknown.Add(1)
		return outcomeUnknown(err)
	}
	return err
}

// outcomeUnknown keeps only the error class. The raw text of an ambiguous
// error can describe another caller's row, so it never reaches a caller.
func outcomeUnknown(err error) error {
	for _, class := range []error{ErrQueryTimeout, context.DeadlineExceeded, context.Canceled} {
		if errors.Is(err, class) {
			return fmt.Errorf("%w: %w", ErrGroupCommitOutcomeUnknown, class)
		}
	}
	return ErrGroupCommitOutcomeUnknown
}

func (g *GroupCommitter[T]) flushValues(ctx context.Context, values []T) error {
	if g.opts.ImplicitTransaction {
		return g.flush(ctx, g.db, values)
	}
	return Atomic(ctx, g.db, func(tx DBTX) error {
		return g.flush(ctx, tx, values)
	})
}

func (g *GroupCommitter[T]) finish(batch []*groupItem[T], err error) {
	if err == nil {
		g.commits.Add(1)
		g.items.Add(int64(len(batch)))
	} else {
		g.failures.Add(int64(len(batch)))
	}
	for _, item := range batch {
		item.done <- err
	}
}
