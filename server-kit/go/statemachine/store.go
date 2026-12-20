package statemachine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
)

// ErrVersionConflict reports that another command committed first. The Runner retries the command.
var ErrVersionConflict = errors.New("statemachine: version conflict")

// ErrStaleVersion reports that ExecuteAt found another version than the expected one. Nothing is retried.
var ErrStaleVersion = errors.New("statemachine: command expected another version")

// maxIDLength bounds an aggregate ID, so that keys stay cheap to index.
const maxIDLength = 200

// Key names one aggregate: its type, its tenant, and its ID.
type Key struct {
	Type           string
	OrganizationID string
	ID             string
}

// String returns "type/organization/id", for logs and reports.
func (k Key) String() string { return k.Type + "/" + k.OrganizationID + "/" + k.ID }

func (k Key) validate() error {
	if !typePattern.MatchString(k.Type) {
		return fmt.Errorf("statemachine: aggregate type %q is not valid", k.Type)
	}
	if strings.TrimSpace(k.OrganizationID) == "" {
		return errors.New("statemachine: organization ID is required")
	}
	if k.ID == "" || len(k.ID) > maxIDLength || strings.TrimSpace(k.ID) != k.ID ||
		strings.ContainsFunc(k.ID, unicode.IsControl) {
		return fmt.Errorf("statemachine: aggregate ID must be 1 to %d characters, with no edge space or control characters", maxIDLength)
	}
	return nil
}

// Record is one stored event. Versions of one aggregate start at 1 and have no gaps.
type Record struct {
	Version   int64
	EventID   string
	EventType string
	// PayloadEncoding is the codec encoding of Payload, for example "json" or "protobuf".
	PayloadEncoding string
	Payload         []byte
	CorrelationID   string
	// IdempotencyKey is set on the first record of a command only, so that a retry finds it once.
	IdempotencyKey string
	OccurredAt     time.Time
}

// Snapshot is the stored state of one aggregate and the version it reflects.
type Snapshot struct {
	Version int64
	State   []byte
}

// Change is one command result to commit: the new state, its events, and their outbox copies.
type Change struct {
	Key      Key
	Expected int64
	State    []byte
	Records  []Record
	Outbox   []events.Envelope
}

// Store keeps aggregate state, the ordered event stream, and the outbox.
// Commit must apply the whole Change or none of it.
// Commit returns ErrVersionConflict when the stored version is not Change.Expected.
type Store interface {
	Load(ctx context.Context, key Key) (Snapshot, bool, error)
	FindIdempotent(ctx context.Context, key Key, idempotencyKey string) (int64, bool, error)
	Commit(ctx context.Context, change Change) error
	Stream(ctx context.Context, key Key, afterVersion int64, limit int) ([]Record, error)
	Keys(ctx context.Context, aggregateType string, after Key, limit int) ([]Key, error)
}

// MemoryStore is an in-process Store for tests and simulation. It is safe for concurrent use.
// CAUTION: It keeps everything in memory. Use PostgresStore in production.
type MemoryStore struct {
	mu     sync.Mutex
	states map[Key]Snapshot
	stream map[Key][]Record
	outbox []events.Envelope
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{states: map[Key]Snapshot{}, stream: map[Key][]Record{}}
}

// Load returns the state of key, and reports whether it exists.
func (s *MemoryStore) Load(ctx context.Context, key Key) (Snapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, ok := s.states[key]
	return Snapshot{Version: snap.Version, State: slices.Clone(snap.State)}, ok, nil
}

// FindIdempotent returns the version of the record that carries idempotencyKey, and reports whether it exists.
func (s *MemoryStore) FindIdempotent(ctx context.Context, key Key, idempotencyKey string) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.stream[key] {
		if idempotencyKey != "" && rec.IdempotencyKey == idempotencyKey {
			return rec.Version, true, nil
		}
	}
	return 0, false, nil
}

// Commit applies change when the stored version equals change.Expected.
func (s *MemoryStore) Commit(ctx context.Context, change Change) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(change.Records) == 0 {
		return errors.New("statemachine: a change needs at least one record")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states[change.Key].Version != change.Expected {
		return ErrVersionConflict
	}
	for _, rec := range change.Records {
		if rec.IdempotencyKey == "" {
			continue
		}
		for _, prior := range s.stream[change.Key] {
			if prior.IdempotencyKey == rec.IdempotencyKey {
				return ErrVersionConflict
			}
		}
	}
	last := change.Records[len(change.Records)-1].Version
	s.states[change.Key] = Snapshot{Version: last, State: slices.Clone(change.State)}
	for _, rec := range change.Records {
		rec.Payload = slices.Clone(rec.Payload)
		s.stream[change.Key] = append(s.stream[change.Key], rec)
	}
	s.outbox = append(s.outbox, change.Outbox...)
	return nil
}

// Stream returns up to limit records of key with a version above afterVersion, in version order.
func (s *MemoryStore) Stream(ctx context.Context, key Key, afterVersion int64, limit int) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Record, 0, min(limit, len(s.stream[key])))
	for _, rec := range s.stream[key] {
		if rec.Version > afterVersion && len(out) < limit {
			rec.Payload = slices.Clone(rec.Payload)
			out = append(out, rec)
		}
	}
	return out, nil
}

// Keys returns up to limit keys of aggregateType after the key after, ordered by organization ID, then ID.
func (s *MemoryStore) Keys(ctx context.Context, aggregateType string, after Key, limit int) ([]Key, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	keys := make([]Key, 0, len(s.states))
	for key := range s.states {
		if key.Type == aggregateType && keyAfter(key, after) {
			keys = append(keys, key)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(keys, compareKeys)
	return keys[:min(limit, len(keys))], nil
}

// Outbox returns a copy of every envelope committed so far, in commit order.
func (s *MemoryStore) Outbox() []events.Envelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.outbox)
}

func compareKeys(a, b Key) int {
	if c := strings.Compare(a.OrganizationID, b.OrganizationID); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

func keyAfter(key, after Key) bool { return compareKeys(key, after) > 0 }
