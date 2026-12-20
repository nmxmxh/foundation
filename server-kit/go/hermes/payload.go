package hermes

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	redispkg "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
)

// RecordPayload is one record mutation as raw bytes, before an app decoder turns it into a record.
type RecordPayload struct {
	Operation     Operation
	SourceID      string
	Version       uint64
	EventType     string
	SchemaVersion string
	Payload       []byte
}

// RecordPayloadDecoder decodes one payload into a record.
type RecordPayloadDecoder func(context.Context, RecordPayload) (database.DomainRecord, error)

// RecordPayloadEventDecoder decodes a batch of payloads into events at once, appending to the given slice.
type RecordPayloadEventDecoder func(context.Context, []RecordPayload, []Event) ([]Event, error)

// PayloadMessage is one payload from a PayloadSource and the ID that acknowledges it.
type PayloadMessage struct {
	AckID   string
	Payload RecordPayload
}

// PayloadSource reads record payloads and acknowledges them after they apply.
type PayloadSource interface {
	ReadPayloads(context.Context, int) ([]PayloadMessage, error)
	Ack(context.Context, ...string) error
}

// PayloadTailer applies decoded record payloads to one projection.
type PayloadTailer struct {
	store      *Store
	projection string
	source     PayloadSource
	decode     RecordPayloadDecoder
	maxBatch   int
	idleWait   time.Duration
}

// ApplyRecordPayloads keeps transport bytes opaque until the caller-owned
// decoder turns them into canonical records. Use generated Cap'n Proto,
// protobuf, or runtime frame decoders here; JSON belongs only in compatibility
// adapters outside Hermes.
func (s *Store) ApplyRecordPayloads(
	ctx context.Context,
	projection string,
	payloads []RecordPayload,
	decode RecordPayloadDecoder,
) (ApplyResult, error) {
	if decode == nil {
		return ApplyResult{}, errors.New("hermes record payload decoder is required")
	}
	events := make([]Event, 0, len(payloads))
	for _, payload := range payloads {
		if err := ctxErr(ctx); err != nil {
			return ApplyResult{}, err
		}
		record, err := decode(ctx, payload)
		if err != nil {
			return ApplyResult{}, err
		}
		operation := payload.Operation
		if operation == "" {
			operation = OperationUpsert
		}
		events = append(events, Event{
			Operation: operation,
			SourceID:  strings.TrimSpace(payload.SourceID),
			Version:   payload.Version,
			Record:    record,
		})
	}
	return s.ApplyBatch(ctx, projection, events)
}

// ApplyRecordPayloadEvents is the generated-decoder lane. The decoder receives
// the whole payload batch and appends ready-to-apply Events into caller-provided
// storage, avoiding a per-payload callback and allowing generated schemas to
// preserve operation/source/version metadata without generic transport maps.
func (s *Store) ApplyRecordPayloadEvents(
	ctx context.Context,
	projection string,
	payloads []RecordPayload,
	decode RecordPayloadEventDecoder,
) (ApplyResult, error) {
	if decode == nil {
		return ApplyResult{}, errors.New("hermes record payload event decoder is required")
	}
	if err := ctxErr(ctx); err != nil {
		return ApplyResult{}, err
	}
	events, err := decode(ctx, payloads, make([]Event, 0, len(payloads)))
	if err != nil {
		return ApplyResult{}, err
	}
	return s.ApplyBatch(ctx, projection, events)
}

// NewPayloadTailer returns a tailer for projection. Zero options take the defaults.
func NewPayloadTailer(store *Store, projection string, source PayloadSource, decode RecordPayloadDecoder, opts TailerOptions) (*PayloadTailer, error) {
	projection = strings.TrimSpace(projection)
	if store == nil || projection == "" || source == nil || decode == nil {
		return nil, errors.New("hermes payload tailer configuration is invalid")
	}
	if opts.MaxBatch <= 0 {
		opts.MaxBatch = defaultTailerBatch
	}
	if opts.IdleWait <= 0 {
		opts.IdleWait = defaultTailerIdle
	}
	return &PayloadTailer{store: store, projection: projection, source: source, decode: decode, maxBatch: opts.MaxBatch, idleWait: opts.IdleWait}, nil
}

// PollOnce reads one batch, applies it, and acknowledges it. A payload that does not decode
// is quarantined: it is acknowledged and dropped.
func (t *PayloadTailer) PollOnce(ctx context.Context) (TailResult, error) {
	if err := ctxErr(ctx); err != nil {
		return TailResult{}, err
	}
	messages, err := t.source.ReadPayloads(ctx, t.maxBatch)
	if err != nil || len(messages) == 0 {
		return TailResult{Read: len(messages)}, err
	}
	payloads := make([]RecordPayload, len(messages))
	ids := make([]string, 0, len(messages))
	for i, message := range messages {
		payloads[i] = message.Payload
		if strings.TrimSpace(message.AckID) != "" {
			ids = append(ids, message.AckID)
		}
	}
	result := TailResult{Read: len(messages), Decoded: len(payloads)}
	result.Apply, err = t.store.ApplyRecordPayloads(ctx, t.projection, payloads, t.decode)
	if err != nil {
		return result, err
	}
	if len(ids) > 0 {
		if err := t.source.Ack(ctx, ids...); err != nil {
			return result, err
		}
		result.Acked = len(ids)
	}
	return result, nil
}

// Run calls PollOnce until ctx ends or an error occurs. It waits IdleWait after an empty read.
func (t *PayloadTailer) Run(ctx context.Context) error {
	for {
		if err := ctxErr(ctx); err != nil {
			return err
		}
		result, err := t.PollOnce(ctx)
		if err != nil {
			return err
		}
		if result.Read > 0 {
			continue
		}
		if err := waitForTailerIdle(ctx, t.idleWait); err != nil {
			return err
		}
	}
}

// RedisStreamPayloadSource reads record payloads from a Redis stream through a consumer group.
type RedisStreamPayloadSource struct {
	client       redispkg.Client
	stream       string
	group        string
	consumer     string
	payloadField string
}

// NewRedisStreamPayloadSource returns a source for stream, group, and consumer. The payload bytes are in payloadField.
func NewRedisStreamPayloadSource(client redispkg.Client, stream string, group string, consumer string, payloadField string) (*RedisStreamPayloadSource, error) {
	stream = strings.TrimSpace(stream)
	group = strings.TrimSpace(group)
	consumer = strings.TrimSpace(consumer)
	payloadField = strings.TrimSpace(payloadField)
	if payloadField == "" {
		payloadField = "payload"
	}
	if client == nil || stream == "" || group == "" || consumer == "" {
		return nil, errors.New("hermes redis payload source configuration is invalid")
	}
	return &RedisStreamPayloadSource{client: client, stream: stream, group: group, consumer: consumer, payloadField: payloadField}, nil
}

// ReadPayloads reads up to count messages for the consumer, pending ones first.
func (s *RedisStreamPayloadSource) ReadPayloads(ctx context.Context, count int) ([]PayloadMessage, error) {
	messages, err := s.client.XReadGroupPending(ctx, s.stream, s.group, s.consumer, int64(count))
	if err != nil {
		return nil, err
	}
	if len(messages) == 0 {
		messages, err = s.client.XReadGroup(ctx, s.stream, s.group, s.consumer, int64(count))
	}
	if err != nil || len(messages) == 0 {
		return nil, err
	}
	out := make([]PayloadMessage, 0, len(messages))
	for _, message := range messages {
		payload, ok := payloadBytes(message.Values, s.payloadField)
		if !ok {
			return nil, fmt.Errorf("%w: redis stream payload field %q is required", ErrInvalidEvent, s.payloadField)
		}
		operation, _ := message.Values.Get("operation")
		version, _ := message.Values.Get("version")
		eventType, _ := message.Values.Get("event_type")
		schemaVersion, _ := message.Values.Get("schema_version")
		out = append(out, PayloadMessage{
			AckID: message.ID,
			Payload: RecordPayload{
				Operation:     operationValue(operation),
				SourceID:      sourceIDValue(message),
				Version:       uint64Value(version),
				EventType:     stringValue(eventType),
				SchemaVersion: stringValue(schemaVersion),
				Payload:       payload,
			},
		})
	}
	return out, nil
}

// Ack acknowledges messages by ID in the consumer group.
func (s *RedisStreamPayloadSource) Ack(ctx context.Context, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.client.XAck(ctx, s.stream, s.group, ids...)
}

// SourceMessagePayload returns the bytes of field in message. ok is false when the field is absent.
func SourceMessagePayload(message SourceMessage, field string) ([]byte, bool) {
	return payloadBytes(message.Values, field)
}

func payloadBytes(values redispkg.Values, field string) ([]byte, bool) {
	value, ok := values.Get(field)
	if !ok {
		return nil, false
	}
	switch typed := value.(type) {
	case []byte:
		return typed, true
	case string:
		return []byte(typed), true
	default:
		return nil, false
	}
}

func sourceIDValue(message redispkg.StreamMessage) string {
	raw, _ := message.Values.Get("source_id")
	if value := strings.TrimSpace(stringValue(raw)); value != "" {
		return value
	}
	return message.ID
}

func operationValue(value any) Operation {
	switch strings.ToLower(strings.TrimSpace(stringValue(value))) {
	case string(OperationPatch):
		return OperationPatch
	case string(OperationDelete):
		return OperationDelete
	default:
		return OperationUpsert
	}
}

func stringValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case []byte:
		return string(typed)
	default:
		return fmt.Sprint(value)
	}
}

func uint64Value(value any) uint64 {
	switch typed := value.(type) {
	case uint64:
		return typed
	case uint:
		return uint64(typed)
	case int:
		if typed > 0 {
			return uint64(typed)
		}
	case int64:
		if typed > 0 {
			return uint64(typed)
		}
	case float64:
		if typed > 0 && math.Trunc(typed) == typed {
			return uint64(typed)
		}
	case string:
		parsed, _ := strconv.ParseUint(strings.TrimSpace(typed), 10, 64)
		return parsed
	}
	return 0
}
