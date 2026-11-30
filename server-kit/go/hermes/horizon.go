package hermes

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
)

const (
	// MaxHorizonBudget bounds one horizon wait (CP-02).
	MaxHorizonBudget = 5 * time.Second
	// maxHorizonWaiters bounds the readers that wait on one projection.
	// A reader past the bound gets the local prior at once.
	maxHorizonWaiters = 1024
)

// HorizonRead is one bounded-staleness read.
type HorizonRead struct {
	Record database.DomainRecord
	// Found is false for a deleted record, and for a record that was never applied here.
	Found bool
	// Version is the source version of the record or of its tombstone. Zero means unknown.
	Version uint64
	// Stale means that the basis did not arrive within the budget.
	// The rest of the value is then the local prior.
	Stale bool
	// Waited is the time spent on the horizon.
	Waited time.Duration
}

// horizonGate wakes readers that wait for a partition to publish.
// A publish with no reader costs one atomic load.
type horizonGate struct {
	waiters atomic.Int64
	mu      sync.Mutex
	changed chan struct{}
}

// enter admits one waiter. It returns false when the gate is full.
func (g *horizonGate) enter() bool {
	if g.waiters.Add(1) > maxHorizonWaiters {
		g.waiters.Add(-1)
		return false
	}
	return true
}

func (g *horizonGate) leave() { g.waiters.Add(-1) }

// wait returns the channel that the next publish closes.
func (g *horizonGate) wait() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	return g.changed
}

// published wakes the readers. Call it after the epoch moves: a reader registers before
// it checks the record, so either it sees the new record or this call sees the reader.
func (g *horizonGate) published() {
	if g.waiters.Load() == 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

// GetRecordWithin reads a record at minVersion or later, and waits at most budget for it.
// It gives read-your-writes on a replica that converges from another node: the writer
// returns the version, and the reader passes it here.
//
// When the version does not arrive in time, the result is the local prior with Stale set.
// The read never blocks past the budget and never falls through to Postgres.
// A zero budget checks once.
//
// WARNING: a stale or fresh result is for display and routing. Writes, authorization, and
// money must read Postgres. minVersion must come from the same source as the applied
// events. An epoch from another process is not a version: each process counts its own.
func (s *Store) GetRecordWithin(ctx context.Context, projection string, query Query, recordID string, minVersion uint64, budget time.Duration) (HorizonRead, error) {
	if err := ctxErr(ctx); err != nil {
		return HorizonRead{}, err
	}
	part, err := s.partition(projection)
	if err != nil {
		return HorizonRead{}, err
	}
	read, err := part.readAt(query, recordID, minVersion)
	if err != nil || !read.Stale || budget <= 0 {
		return read, err
	}
	return part.awaitVersion(ctx, query, recordID, minVersion, min(budget, MaxHorizonBudget))
}

func (p *partition) awaitVersion(ctx context.Context, query Query, recordID string, minVersion uint64, budget time.Duration) (HorizonRead, error) {
	if !p.horizon.enter() {
		return p.readAt(query, recordID, minVersion)
	}
	defer p.horizon.leave()
	start := time.Now()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	for expired := false; ; {
		changed := p.horizon.wait()
		read, err := p.readAt(query, recordID, minVersion)
		read.Waited = time.Since(start)
		if err != nil || !read.Stale || expired {
			return read, err
		}
		select {
		case <-changed:
		case <-timer.C:
			expired = true // One last read: a publish can race with the timer.
		case <-ctx.Done():
			return HorizonRead{}, ctx.Err()
		}
	}
}

// readAt reads the record or its tombstone and compares its version with the basis.
func (p *partition) readAt(query Query, recordID string, minVersion uint64) (HorizonRead, error) {
	query = normalizeQuery(query)
	recordID = strings.TrimSpace(recordID)
	if recordID == "" || query.OrganizationID == "" {
		return HorizonRead{}, ErrInvalidEvent
	}
	key := recordKey(p.spec.Domain, p.spec.Collection, query.OrganizationID, recordID)
	var read HorizonRead
	if entry, ok := p.recordEntry(p.activeRegistry(), key); ok {
		read.Version = entry.version
		if recordMatches(entry.record, p.spec, query) {
			read.Record, read.Found = entry.record, true
		}
	} else {
		p.mu.Lock()
		read.Version = p.tombstones[key].version
		p.mu.Unlock()
	}
	read.Stale = read.Version < minVersion
	return read, nil
}
