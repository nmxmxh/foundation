package statemachine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
)

// Codec turns events into payload bytes and back. The bytes go into the event stream and,
// without a second encode, into the PayloadBytes of the outbox envelope.
// Decode receives the factory that Machine.Events registers for the event type.
type Codec[E Event] interface {
	// Encoding returns the envelope payload encoding, for example events.PayloadEncodingProtobuf.
	Encoding() string
	Encode(ev E) ([]byte, error)
	Decode(payload []byte, factory func() E) (E, error)
}

// JSONCodec stores events as JSON objects. It is the default codec.
// NOTE: The event must encode to a JSON object, because envelope consumers read JSON payloads as objects.
// Use ProtoCodec, or a codec of your own, for any other payload shape.
type JSONCodec[E Event] struct{}

// Encoding returns events.PayloadEncodingJSON.
func (JSONCodec[E]) Encoding() string { return events.PayloadEncodingJSON }

// Encode returns the JSON object of ev.
func (JSONCodec[E]) Encode(ev E) ([]byte, error) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return nil, fmt.Errorf("event %s encodes to %s; the JSON codec needs an object, so use ProtoCodec or a struct event",
			ev.EventType(), clip(payload))
	}
	return payload, nil
}

// Decode fills a new event from factory with payload.
func (JSONCodec[E]) Decode(payload []byte, factory func() E) (E, error) {
	ev := factory()
	if err := json.Unmarshal(payload, ev); err != nil {
		var zero E
		return zero, err
	}
	return ev, nil
}

// ProtoCodec stores events as deterministic protobuf. Each event type must be a generated protobuf message
// with an EventType method, and each factory must return a new message.
type ProtoCodec[E Event] struct{}

// errNotProto reports an event that is not a protobuf message.
var errNotProto = errors.New("event is not a protobuf message")

// Encoding returns events.PayloadEncodingProtobuf.
func (ProtoCodec[E]) Encoding() string { return events.PayloadEncodingProtobuf }

// Encode returns the deterministic protobuf encoding of ev. Equal events give equal bytes.
func (ProtoCodec[E]) Encode(ev E) ([]byte, error) {
	msg, ok := any(ev).(proto.Message)
	if !ok {
		return nil, fmt.Errorf("%s: %w", ev.EventType(), errNotProto)
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(msg)
}

// Decode fills a new message from factory with payload.
func (ProtoCodec[E]) Decode(payload []byte, factory func() E) (E, error) {
	ev := factory()
	msg, ok := any(ev).(proto.Message)
	if !ok {
		var zero E
		return zero, fmt.Errorf("%s: %w", ev.EventType(), errNotProto)
	}
	if err := proto.Unmarshal(payload, msg); err != nil {
		var zero E
		return zero, err
	}
	return ev, nil
}
