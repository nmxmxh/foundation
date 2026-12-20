// Package statemachine runs each command through a declared, pure transition and keeps a log that replays to the stored state.
//
// A Machine declares three pure functions:
//
//   - Initial returns the state of a new aggregate.
//   - Decide returns the events for one command, or an error that rejects the command.
//   - Evolve applies one event to a state.
//
// A Runner loads the state, calls Decide, and folds the events with Evolve.
// It then commits the new state row, the ordered events, and the outbox copies in one transaction.
// The state row stays the source of truth for queries. The ordered events are the proof:
// Replay folds them again from Initial, and CompareReplay reports any difference from the row.
//
// Decide and Evolve must not read the clock, random numbers, the network, or the database.
// The Runner supplies time and IDs outside them. The statemachine purity gate checks this.
package statemachine

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
)

// Event is one fact that a Machine records.
// EventType returns "<machine type>:<action>:success", for example "account:deposited:success".
type Event interface {
	EventType() string
}

// Machine declares an aggregate type and its pure transition.
// S is the state, C the command, and E the event type, usually an interface with one struct per event.
// S and every event must survive a JSON round trip, because the Runner stores both as JSON.
type Machine[S, C any, E Event] struct {
	// Type names the aggregate, for example "account". It is also the domain of every event type.
	Type string
	// Initial returns the state before the first event.
	Initial func() S
	// Decide returns the events for command, or an error that rejects it. It must be pure.
	Decide func(state S, command C) ([]E, error)
	// Evolve returns the state after event. It must be pure and must not fail.
	Evolve func(state S, event E) S
	// Events maps each event type to a factory for an empty event that the codec can fill.
	// The factory must return a pointer, for example func() AccountEvent { return &Deposited{} }.
	Events map[string]func() E
	// Codec sets the event wire format. Nil selects JSONCodec. ProtoCodec stores protobuf.
	Codec Codec[E]
}

var typePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// stateSuccess is the only terminal state a stored event may have.
const stateSuccess = "success"

// ErrDecidePanic reports that Decide or Evolve panicked. The command is not committed.
var ErrDecidePanic = errors.New("statemachine: transition panicked")

// Validate checks that the machine is complete and that each event type follows the event contract.
// Each event type must use the machine type as its domain and "success" as its state.
func (m Machine[S, C, E]) Validate() error {
	if !typePattern.MatchString(m.Type) {
		return fmt.Errorf("statemachine: type %q must be lower snake case, 1 to 63 characters", m.Type)
	}
	if m.Initial == nil || m.Decide == nil || m.Evolve == nil {
		return fmt.Errorf("statemachine %s: Initial, Decide, and Evolve are required", m.Type)
	}
	if len(m.Events) == 0 {
		return fmt.Errorf("statemachine %s: Events must register at least one event type", m.Type)
	}
	for eventType, factory := range m.Events {
		if err := m.validateEventType(eventType); err != nil {
			return err
		}
		if factory == nil {
			return fmt.Errorf("statemachine %s: event %q has a nil factory", m.Type, eventType)
		}
		if got := factory().EventType(); got != eventType {
			return fmt.Errorf("statemachine %s: factory for %q builds an event of type %q", m.Type, eventType, got)
		}
		if _, err := m.codec().Encode(factory()); err != nil {
			return fmt.Errorf("statemachine %s: codec %s cannot encode %q: %w", m.Type, m.codec().Encoding(), eventType, err)
		}
	}
	return nil
}

func (m Machine[S, C, E]) validateEventType(eventType string) error {
	parsed, err := events.ParseEventType(eventType)
	if err != nil {
		return fmt.Errorf("statemachine %s: %w", m.Type, err)
	}
	if parsed.Domain != m.Type {
		return fmt.Errorf("statemachine %s: event %q must use domain %q", m.Type, eventType, m.Type)
	}
	if parsed.State != stateSuccess {
		return fmt.Errorf("statemachine %s: event %q must end in %q; a rejected command is an error, not an event",
			m.Type, eventType, stateSuccess)
	}
	return nil
}

// Fold applies events to state in order with Evolve. It is pure when Evolve is pure.
func (m Machine[S, C, E]) Fold(state S, evs []E) S {
	for _, ev := range evs {
		state = m.Evolve(state, ev)
	}
	return state
}

// Step runs Decide on state and command, then folds the events into the next state.
// A panic in Decide or Evolve becomes an error wrapping ErrDecidePanic.
func (m Machine[S, C, E]) Step(state S, command C) (evs []E, next S, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			evs, next = nil, state
			err = domainerr.New(domainerr.KindInternal, "transition_panic",
				"state transition failed", fmt.Errorf("%w: %v", ErrDecidePanic, recovered))
		}
	}()
	evs, err = m.Decide(state, command)
	if err != nil {
		return nil, state, err
	}
	return evs, m.Fold(state, evs), nil
}

// codec returns the machine codec, or JSONCodec when none is set.
func (m Machine[S, C, E]) codec() Codec[E] {
	if m.Codec == nil {
		return JSONCodec[E]{}
	}
	return m.Codec
}

// encodeEvent returns the event type and its payload in the codec encoding. The type must be registered.
func (m Machine[S, C, E]) encodeEvent(ev E) (string, []byte, error) {
	eventType := ev.EventType()
	if _, ok := m.Events[eventType]; !ok {
		return "", nil, fmt.Errorf("statemachine %s: Decide returned unregistered event type %q", m.Type, eventType)
	}
	payload, err := m.codec().Encode(ev)
	if err != nil {
		return "", nil, fmt.Errorf("statemachine %s: encode %s: %w", m.Type, eventType, err)
	}
	return eventType, payload, nil
}

// decodeEvent builds an event from its stored type, encoding, and payload.
// A stored encoding that differs from the codec encoding is an error, not a guess.
func (m Machine[S, C, E]) decodeEvent(rec Record) (E, error) {
	var zero E
	factory, ok := m.Events[rec.EventType]
	if !ok {
		return zero, fmt.Errorf("statemachine %s: stored event type %q is not registered", m.Type, rec.EventType)
	}
	codec := m.codec()
	if rec.PayloadEncoding != "" && rec.PayloadEncoding != codec.Encoding() {
		return zero, fmt.Errorf("statemachine %s: event %d is stored as %s, but the codec reads %s",
			m.Type, rec.Version, rec.PayloadEncoding, codec.Encoding())
	}
	ev, err := codec.Decode(rec.Payload, factory)
	if err != nil {
		return zero, fmt.Errorf("statemachine %s: decode %s: %w", m.Type, rec.EventType, err)
	}
	return ev, nil
}

// decodeState builds a state from its stored JSON.
func (m Machine[S, C, E]) decodeState(raw []byte) (S, error) {
	var state S
	if err := json.Unmarshal(raw, &state); err != nil {
		return state, fmt.Errorf("statemachine %s: decode state: %w", m.Type, err)
	}
	return state, nil
}

// checkRoundTrip reports a state that changes when it passes through JSON.
// Such a state makes the stored row differ from the replayed state.
func (m Machine[S, C, E]) checkRoundTrip(state S) error {
	first, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("statemachine %s: encode state: %w", m.Type, err)
	}
	decoded, err := m.decodeState(first)
	if err != nil {
		return err
	}
	second, err := json.Marshal(decoded)
	if err != nil {
		return fmt.Errorf("statemachine %s: encode state: %w", m.Type, err)
	}
	if string(first) != string(second) {
		return fmt.Errorf("statemachine %s: state does not survive a JSON round trip: %s became %s", m.Type, first, second)
	}
	return nil
}
