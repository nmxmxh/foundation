package statemachine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
)

// Follower limits.
const (
	DefaultFollowerMaxKeys = 10_000
	FollowerMaxKeysLimit   = 1_000_000
)

// ErrNotOutboxEvent reports an envelope that has the aggregate type of the follower but no valid
// aggregate ID, tenant, or version attribute.
var ErrNotOutboxEvent = errors.New("statemachine: envelope is not an aggregate outbox event")

// ApplyOutcome tells what Follower.Apply did with one event.
type ApplyOutcome int

// Apply outcomes.
const (
	// ApplyIgnored: the event belongs to another aggregate type.
	ApplyIgnored ApplyOutcome = iota
	// ApplyApplied: the event was the next version, and the replica applied it.
	ApplyApplied
	// ApplyDuplicate: the replica already has this version. Nothing changed.
	ApplyDuplicate
	// ApplyResynced: the event skipped a version, so the replica read the missing events from the source.
	ApplyResynced
)

// String returns the outcome name, for logs and metrics.
func (o ApplyOutcome) String() string {
	switch o {
	case ApplyApplied:
		return "applied"
	case ApplyDuplicate:
		return "duplicate"
	case ApplyResynced:
		return "resynced"
	default:
		return "ignored"
	}
}

// FollowerOptions configures a Follower.
type FollowerOptions struct {
	// MaxKeys bounds the aggregates the replica keeps. The oldest key goes first.
	// An evicted key resyncs from the source at its next event. Default DefaultFollowerMaxKeys.
	MaxKeys int
}

// FollowerStats counts what a Follower did.
type FollowerStats struct {
	Applied    int
	Duplicates int
	Resyncs    int
	Evictions  int
}

type replica[S any] struct {
	state   S
	version int64
}

// Follower keeps a read replica of the aggregates of one machine on another node.
// It applies events in version order with Evolve only, so it never runs Decide and never writes.
// A duplicate is dropped. A gap makes the replica read the missing events from the source Store.
// The replica state at version v always equals a replay of the first v events.
// A lost last event leaves the replica behind until the next event or CatchUp, so run CatchUp on a schedule.
// It is safe for concurrent use. Resync reads the source outside the lock.
type Follower[S, C any, E Event] struct {
	machine  Machine[S, C, E]
	source   Store
	maxKeys  int
	mu       sync.Mutex
	replicas map[Key]*replica[S]
	order    []Key
	stats    FollowerStats
}

// NewFollower returns a Follower that resyncs from source, for example a read replica of the leader database.
func NewFollower[S, C any, E Event](machine Machine[S, C, E], source Store, opts FollowerOptions) (*Follower[S, C, E], error) {
	if err := machine.Validate(); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, errors.New("statemachine: follower source store is required")
	}
	return &Follower[S, C, E]{machine: machine, source: source,
		maxKeys:  clampOption(opts.MaxKeys, DefaultFollowerMaxKeys, FollowerMaxKeysLimit),
		replicas: map[Key]*replica[S]{}}, nil
}

// Get returns the replica state of aggregate id in the tenant of ctx.
// found is false when the replica does not hold the aggregate. The tenant comes from security.GetOrganizationIDFromContext.
func (f *Follower[S, C, E]) Get(ctx context.Context, id string) (S, int64, bool, error) {
	if ctx == nil {
		return f.machine.Initial(), 0, false, errors.New("statemachine: context is required")
	}
	org := strings.TrimSpace(security.GetOrganizationIDFromContext(ctx))
	if org == "" {
		return f.machine.Initial(), 0, false, domainerr.Unauthorized("tenant_required", "a read needs an authenticated tenant")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.replicas[Key{Type: f.machine.Type, OrganizationID: org, ID: id}]
	if !ok {
		return f.machine.Initial(), 0, false, nil
	}
	return r.state, r.version, true, nil
}

// Stats returns the counters.
func (f *Follower[S, C, E]) Stats() FollowerStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats
}

// Subscriber returns a bus subscriber that applies outbox envelopes. It reports errors to onError, which may be nil.
func (f *Follower[S, C, E]) Subscriber(onError func(events.Envelope, error)) events.Subscriber {
	return func(ctx context.Context, env events.Envelope) {
		if _, err := f.ApplyEnvelope(ctx, env); err != nil && onError != nil {
			onError(env, err)
		}
	}
}

// ApplyEnvelope applies one outbox envelope that a Runner wrote.
// The key and version come from the aggregate attributes and the tenant in the envelope metadata.
func (f *Follower[S, C, E]) ApplyEnvelope(ctx context.Context, env events.Envelope) (ApplyOutcome, error) {
	if metadata.AttributeFromObject(env.Metadata, AttributeAggregateType) != f.machine.Type {
		return ApplyIgnored, nil
	}
	key := Key{Type: f.machine.Type, OrganizationID: metadata.OrganizationIDFromObject(env.Metadata),
		ID: metadata.AttributeFromObject(env.Metadata, AttributeAggregateID)}
	if err := key.validate(); err != nil {
		return ApplyIgnored, fmt.Errorf("%w: %v", ErrNotOutboxEvent, err)
	}
	version, err := strconv.ParseInt(metadata.AttributeFromObject(env.Metadata, AttributeAggregateVersion), 10, 64)
	if err != nil || version < 1 {
		return ApplyIgnored, fmt.Errorf("%w: aggregate version is not a positive integer", ErrNotOutboxEvent)
	}
	return f.Apply(ctx, key, Record{Version: version, EventID: env.ID, EventType: env.EventType,
		PayloadEncoding: env.PayloadEncoding, Payload: env.PayloadBytes, CorrelationID: env.CorrelationID})
}

// Apply applies one event record of key. A record that cannot decode changes nothing and returns an error.
func (f *Follower[S, C, E]) Apply(ctx context.Context, key Key, rec Record) (ApplyOutcome, error) {
	if key.Type != f.machine.Type {
		return ApplyIgnored, nil
	}
	f.mu.Lock()
	state, local := f.current(key)
	switch {
	case rec.Version <= local:
		f.stats.Duplicates++
		f.mu.Unlock()
		return ApplyDuplicate, nil
	case rec.Version == local+1:
		defer f.mu.Unlock()
		ev, err := f.machine.decodeEvent(rec)
		if err != nil {
			return ApplyIgnored, err
		}
		f.put(key, f.machine.Evolve(state, ev), rec.Version)
		f.stats.Applied++
		return ApplyApplied, nil
	}
	f.mu.Unlock()
	if err := f.resync(ctx, key, local); err != nil {
		return ApplyIgnored, err
	}
	return ApplyResynced, nil
}

// CatchUp reads every event of key after the replica version from the source and applies it.
// It is a system operation: key names the tenant, so never build key from client input.
func (f *Follower[S, C, E]) CatchUp(ctx context.Context, key Key) error {
	if key.Type != f.machine.Type {
		return fmt.Errorf("statemachine: follower of %s cannot catch up %s", f.machine.Type, key.Type)
	}
	f.mu.Lock()
	_, local := f.current(key)
	f.mu.Unlock()
	return f.resync(ctx, key, local)
}

// resync streams the events after version from and applies the ones the replica still needs.
// The stream is read without the lock. Events that arrived meanwhile are not applied twice.
func (f *Follower[S, C, E]) resync(ctx context.Context, key Key, from int64) error {
	records, err := streamAfter(ctx, f.source, key, from)
	if err != nil {
		return err
	}
	for i, rec := range records {
		if rec.Version != from+int64(i)+1 {
			return fmt.Errorf("%w: %s want version %d, found %d", ErrStreamGap, key, from+int64(i)+1, rec.Version)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stats.Resyncs++
	state, local := f.current(key)
	if local < from {
		// The key was evicted during the read. Its next event resyncs it again.
		return nil
	}
	changed := false
	for _, rec := range records[min(int(local-from), len(records)):] {
		ev, err := f.machine.decodeEvent(rec)
		if err != nil {
			return err
		}
		state, local, changed = f.machine.Evolve(state, ev), rec.Version, true
	}
	if changed {
		f.put(key, state, local)
	}
	return nil
}

// current returns the replica state and version of key, or Initial and 0. The caller holds the lock.
func (f *Follower[S, C, E]) current(key Key) (S, int64) {
	if r, ok := f.replicas[key]; ok {
		return r.state, r.version
	}
	return f.machine.Initial(), 0
}

// put stores a replica. A new key past MaxKeys evicts the oldest key. The caller holds the lock.
func (f *Follower[S, C, E]) put(key Key, state S, version int64) {
	if r, ok := f.replicas[key]; ok {
		r.state, r.version = state, version
		return
	}
	for len(f.replicas) >= f.maxKeys && len(f.order) > 0 {
		delete(f.replicas, f.order[0])
		f.order = f.order[1:]
		f.stats.Evictions++
	}
	f.replicas[key] = &replica[S]{state: state, version: version}
	f.order = append(f.order, key)
}
