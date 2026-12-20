package statemachine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
)

// Runner limits. Each bound keeps one command finite (CP-02).
const (
	DefaultMaxAttempts         = 4
	MaxAttemptsLimit           = 16
	DefaultMaxEventsPerCommand = 64
	MaxEventsPerCommandLimit   = 1024
)

// Outbox metadata attribute keys. Consumers read the aggregate identity of an event from them.
const (
	AttributeAggregateType    = "aggregate_type"
	AttributeAggregateID      = "aggregate_id"
	AttributeAggregateVersion = "aggregate_version"
)

// Options tunes a Runner. Zero values select the defaults.
type Options struct {
	// Now returns the event time. The default is time.Now. Simulation tests pass a virtual clock.
	Now func() time.Time
	// NewEventID returns a unique event ID. The default is "evt_" and 16 random bytes in hex.
	NewEventID func() (string, error)
	// MaxAttempts bounds retries after a version conflict. Default 4, at most 16.
	MaxAttempts int
	// MaxEventsPerCommand bounds the events that one Decide call may return. Default 64, at most 1024.
	MaxEventsPerCommand int
}

// Runner executes commands for one Machine against one Store.
type Runner[S, C any, E Event] struct {
	machine Machine[S, C, E]
	store   Store
	opts    Options
}

// Result is the outcome of one command.
type Result[S any] struct {
	State   S
	Version int64
	Records []Record
	// Duplicate is true when the idempotency key was already committed. Nothing new was written.
	Duplicate bool
}

// NewRunner validates machine and returns a Runner. Initial must survive a JSON round trip.
func NewRunner[S, C any, E Event](machine Machine[S, C, E], store Store, opts Options) (*Runner[S, C, E], error) {
	if err := machine.Validate(); err != nil {
		return nil, err
	}
	if store == nil {
		return nil, errors.New("statemachine: store is required")
	}
	if err := machine.checkRoundTrip(machine.Initial()); err != nil {
		return nil, err
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewEventID == nil {
		opts.NewEventID = newEventID
	}
	opts.MaxAttempts = clampOption(opts.MaxAttempts, DefaultMaxAttempts, MaxAttemptsLimit)
	opts.MaxEventsPerCommand = clampOption(opts.MaxEventsPerCommand, DefaultMaxEventsPerCommand, MaxEventsPerCommandLimit)
	return &Runner[S, C, E]{machine: machine, store: store, opts: opts}, nil
}

// Machine returns the machine of the runner.
func (r *Runner[S, C, E]) Machine() Machine[S, C, E] { return r.machine }

// Get returns the state and version of aggregate id in the tenant of ctx, and reports whether it exists.
// A missing aggregate returns Initial with version 0.
func (r *Runner[S, C, E]) Get(ctx context.Context, id string) (S, int64, bool, error) {
	key, err := r.tenantKey(ctx, id)
	if err != nil {
		return r.machine.Initial(), 0, false, err
	}
	state, snap, found, err := r.load(ctx, key)
	return state, snap.Version, found, err
}

// Execute runs command on aggregate id in the tenant of ctx.
// The tenant comes from security.GetOrganizationIDFromContext, and the correlation ID from metadata in ctx.
// A command whose idempotency key is already committed returns the current state with Duplicate set.
// An error from Decide rejects the command, and nothing is written.
// After MaxAttempts version conflicts, Execute returns a Conflict error that wraps ErrVersionConflict.
func (r *Runner[S, C, E]) Execute(ctx context.Context, id string, command C) (Result[S], error) {
	return r.execute(ctx, id, command, rebaseVersion)
}

// ExecuteAt runs command only if the aggregate is still at version expected: the Strict conflict policy.
// Use it when the command means what the user saw, for example an edit of a field they read.
// A different version returns a Conflict error that wraps ErrStaleVersion, and nothing is written.
// Execute is the Rebase policy: it decides again on the newest state, which suits commands that Decide rechecks.
// A command whose idempotency key is already committed returns Duplicate, whatever the version.
func (r *Runner[S, C, E]) ExecuteAt(ctx context.Context, id string, expected int64, command C) (Result[S], error) {
	if expected < 0 {
		return Result[S]{}, domainerr.Validation("invalid_expected_version", "the expected version must be zero or more")
	}
	return r.execute(ctx, id, command, expected)
}

// rebaseVersion tells attempt to decide on whatever version is stored.
const rebaseVersion = -1

func (r *Runner[S, C, E]) execute(ctx context.Context, id string, command C, expected int64) (Result[S], error) {
	key, err := r.tenantKey(ctx, id)
	if err != nil {
		return Result[S]{}, err
	}
	md := metadata.FromContext(ctx)
	correlationID := strings.TrimSpace(md.CorrelationID)
	if correlationID == "" {
		return Result[S]{}, domainerr.Validation("correlation_required", "a command needs a correlation ID")
	}
	idempotencyKey := strings.TrimSpace(md.IdempotencyKey)
	for range r.opts.MaxAttempts {
		result, done, err := r.attempt(ctx, key, command, md, idempotencyKey, expected)
		if err != nil || done {
			return result, err
		}
	}
	return Result[S]{}, domainerr.New(domainerr.KindConflict, "version_conflict",
		"the aggregate changed during the command; retry it", ErrVersionConflict)
}

// attempt runs one load, decide, and commit. done is false only after a version conflict.
// expected is rebaseVersion, or the only version on which the command may decide.
func (r *Runner[S, C, E]) attempt(ctx context.Context, key Key, command C, md metadata.EnvelopeMetadata,
	idempotencyKey string, expected int64) (Result[S], bool, error) {
	if idempotencyKey != "" {
		if _, found, err := r.store.FindIdempotent(ctx, key, idempotencyKey); err != nil || found {
			if err != nil {
				return Result[S]{}, true, err
			}
			state, snap, _, err := r.load(ctx, key)
			return Result[S]{State: state, Version: snap.Version, Duplicate: true}, true, err
		}
	}
	state, snap, _, err := r.load(ctx, key)
	if err != nil {
		return Result[S]{}, true, err
	}
	if expected != rebaseVersion && snap.Version != expected {
		return Result[S]{State: state, Version: snap.Version}, true, domainerr.New(domainerr.KindConflict, "stale_version",
			fmt.Sprintf("the aggregate is at version %d, not %d; read it again", snap.Version, expected), ErrStaleVersion)
	}
	evs, next, err := r.machine.Step(state, command)
	if err != nil {
		return Result[S]{}, true, err
	}
	if len(evs) == 0 {
		return Result[S]{State: state, Version: snap.Version}, true, nil
	}
	change, err := r.buildChange(key, snap.Version, evs, next, md, idempotencyKey)
	if err != nil {
		return Result[S]{}, true, err
	}
	if err := r.store.Commit(ctx, change); err != nil {
		if errors.Is(err, ErrVersionConflict) {
			return Result[S]{}, false, nil
		}
		return Result[S]{}, true, err
	}
	return Result[S]{State: next, Version: change.Records[len(change.Records)-1].Version, Records: change.Records}, true, nil
}

func (r *Runner[S, C, E]) tenantKey(ctx context.Context, id string) (Key, error) {
	if ctx == nil {
		return Key{}, errors.New("statemachine: context is required")
	}
	org := strings.TrimSpace(security.GetOrganizationIDFromContext(ctx))
	if org == "" {
		return Key{}, domainerr.Unauthorized("tenant_required", "a command needs an authenticated tenant")
	}
	key := Key{Type: r.machine.Type, OrganizationID: org, ID: id}
	if err := key.validate(); err != nil {
		return Key{}, domainerr.New(domainerr.KindValidation, "invalid_aggregate_id", err.Error(), err)
	}
	return key, nil
}

// load returns the decoded state of key, or Initial when it does not exist.
func (r *Runner[S, C, E]) load(ctx context.Context, key Key) (S, Snapshot, bool, error) {
	snap, found, err := r.store.Load(ctx, key)
	if err != nil || !found {
		return r.machine.Initial(), Snapshot{}, false, err
	}
	state, err := r.machine.decodeState(snap.State)
	return state, snap, true, err
}

// buildChange encodes the events, the next state, and the outbox envelopes. It runs outside Decide,
// so that time and IDs never enter the pure transition.
func (r *Runner[S, C, E]) buildChange(key Key, version int64, evs []E, next S, md metadata.EnvelopeMetadata,
	idempotencyKey string) (Change, error) {
	if len(evs) > r.opts.MaxEventsPerCommand {
		return Change{}, domainerr.Validation("too_many_events",
			fmt.Sprintf("Decide returned %d events; the limit is %d", len(evs), r.opts.MaxEventsPerCommand))
	}
	state, err := json.Marshal(next)
	if err != nil {
		return Change{}, fmt.Errorf("statemachine %s: encode state: %w", key.Type, err)
	}
	batch := outboxBatch{key: key, metadata: commandMetadata(key, md), correlationID: strings.TrimSpace(md.CorrelationID),
		encoding: r.machine.codec().Encoding(), schemaVersion: events.NormalizeSchemaVersion(""), now: r.opts.Now().UTC()}
	change := Change{Key: key, Expected: version, State: state,
		Records: make([]Record, 0, len(evs)), Outbox: make([]events.Envelope, 0, len(evs))}
	for i, ev := range evs {
		eventType, payload, err := r.machine.encodeEvent(ev)
		if err != nil {
			return Change{}, err
		}
		eventID, err := r.opts.NewEventID()
		if err != nil {
			return Change{}, fmt.Errorf("statemachine: event ID: %w", err)
		}
		rec := Record{Version: version + int64(i) + 1, EventID: eventID, EventType: eventType,
			PayloadEncoding: batch.encoding, Payload: payload, CorrelationID: batch.correlationID, OccurredAt: batch.now}
		if i == 0 {
			rec.IdempotencyKey = idempotencyKey
		}
		envelope, err := batch.envelope(rec)
		if err != nil {
			return Change{}, err
		}
		change.Records = append(change.Records, rec)
		change.Outbox = append(change.Outbox, envelope)
	}
	return change, nil
}

// outboxBatch holds what every outbox envelope of one command shares.
type outboxBatch struct {
	key           Key
	metadata      extension.Object
	correlationID string
	encoding      string
	schemaVersion string
	now           time.Time
}

// envelope builds the delivery copy of one record. The codec bytes go into PayloadBytes as they are.
// The metadata object is shared; only the aggregate version attribute differs per event.
func (b outboxBatch) envelope(rec Record) (events.Envelope, error) {
	envelope := events.Envelope{
		ID: rec.EventID, EventType: rec.EventType, PayloadBytes: rec.Payload, PayloadEncoding: b.encoding,
		Metadata:      metadata.WithAttribute(b.metadata, AttributeAggregateVersion, strconv.FormatInt(rec.Version, 10)),
		CorrelationID: b.correlationID, SchemaVersion: b.schemaVersion, Timestamp: b.now,
	}
	if err := envelope.Validate(); err != nil {
		return events.Envelope{}, fmt.Errorf("statemachine %s: outbox envelope: %w", b.key.Type, err)
	}
	return envelope, nil
}

// commandMetadata returns the metadata object of one command: the request metadata, the tenant,
// and the aggregate type and ID. It is built once per command.
func commandMetadata(key Key, md metadata.EnvelopeMetadata) extension.Object {
	global := metadata.GlobalContext{}
	if md.GlobalContext != nil {
		global = *md.GlobalContext
	}
	global.OrganizationID = key.OrganizationID
	md.GlobalContext = &global
	md.CorrelationID = strings.TrimSpace(md.CorrelationID)
	attributes := make(map[string]string, len(md.Attributes)+2)
	for k, v := range md.Attributes {
		attributes[k] = v
	}
	attributes[AttributeAggregateType] = key.Type
	attributes[AttributeAggregateID] = key.ID
	md.Attributes = attributes
	return md.ToObject()
}

func newEventID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "evt_" + hex.EncodeToString(raw[:]), nil
}

func clampOption(value, fallback, limit int) int {
	if value <= 0 {
		return fallback
	}
	return min(value, limit)
}
