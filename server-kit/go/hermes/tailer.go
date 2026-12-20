package hermes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	redispkg "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
)

const (
	defaultTailerBatch = 64
	defaultTailerIdle  = 25 * time.Millisecond
)

// SourceMessage is one stream message: its ID and its field values.
type SourceMessage struct {
	ID     string
	Values redispkg.Values
}

// MessageSource reads stream messages and acknowledges them after they apply.
type MessageSource interface {
	Read(context.Context, int) ([]SourceMessage, error)
	Ack(context.Context, ...string) error
}

// MessageDecoder turns one message into events. An error quarantines the message.
type MessageDecoder func(context.Context, SourceMessage) ([]Event, error)

// Tailer applies decoded stream messages to one projection.
type Tailer struct {
	store      *Store
	projection string
	source     MessageSource
	decode     MessageDecoder
	maxBatch   int
	idleWait   time.Duration
}

// TailerOptions bounds a tailer. Zero values take the defaults.
type TailerOptions struct {
	MaxBatch int
	IdleWait time.Duration
}

// TailResult counts what one PollOnce did.
type TailResult struct {
	Read    int
	Decoded int
	Acked   int
	// Quarantined counts messages whose decode failed. They are acked and
	// dropped so a poison message cannot halt the tail loop or redeliver
	// forever; the count is the operator's signal to inspect the producer.
	Quarantined int
	Apply       ApplyResult
}

// NewTailer returns a tailer for projection. Zero options take the defaults.
func NewTailer(store *Store, projection string, source MessageSource, decode MessageDecoder, opts TailerOptions) (*Tailer, error) {
	projection = strings.TrimSpace(projection)
	if store == nil || projection == "" || source == nil || decode == nil {
		return nil, errors.New("hermes tailer configuration is invalid")
	}
	if opts.MaxBatch <= 0 {
		opts.MaxBatch = defaultTailerBatch
	}
	if opts.IdleWait <= 0 {
		opts.IdleWait = defaultTailerIdle
	}
	return &Tailer{store: store, projection: projection, source: source, decode: decode, maxBatch: opts.MaxBatch, idleWait: opts.IdleWait}, nil
}

// PollOnce reads one batch, applies it, and acknowledges it. A message that does not decode
// is quarantined: it is acknowledged and dropped. A system error from apply returns without
// an acknowledgement, so the source delivers the batch again.
func (t *Tailer) PollOnce(ctx context.Context) (TailResult, error) {
	if err := ctxErr(ctx); err != nil {
		return TailResult{}, err
	}
	messages, err := t.source.Read(ctx, t.maxBatch)
	if err != nil || len(messages) == 0 {
		return TailResult{Read: len(messages)}, err
	}
	events, ids, quarantined := t.decodeMessages(ctx, messages)
	result := TailResult{Read: len(messages), Decoded: len(events), Quarantined: quarantined}
	if len(events) > 0 {
		result.Apply, err = t.store.ApplyBatch(ctx, t.projection, events)
		if err != nil {
			// Event-level rejections (invalid scope, capacity) already skipped
			// only the offending events and are counted in Apply.Ignored; the
			// batch's accepted events applied and fanned out. Acking here keeps
			// the loop moving instead of redelivering poison forever. System
			// errors abort without acking so nothing is lost.
			if !errors.Is(err, ErrInvalidEvent) && !errors.Is(err, ErrProjectionLimit) {
				return result, err
			}
		}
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
func (t *Tailer) Run(ctx context.Context) error {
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

// decodeMessages decodes each message independently. A message whose decode
// fails is quarantined — still acked, its events dropped — so one poison
// message cannot block the healthy messages read alongside it or halt the
// tail loop by redelivering forever.
func (t *Tailer) decodeMessages(ctx context.Context, messages []SourceMessage) ([]Event, []string, int) {
	events := make([]Event, 0, len(messages))
	ids := make([]string, 0, len(messages))
	quarantined := 0
	for _, message := range messages {
		decoded, err := t.decode(ctx, message)
		if err != nil {
			quarantined++
		} else {
			for i := range decoded {
				fillEventSource(&decoded[i], message, i, len(decoded))
				events = append(events, decoded[i])
			}
		}
		if strings.TrimSpace(message.ID) != "" {
			ids = append(ids, message.ID)
		}
	}
	return events, ids, quarantined
}

// fillEventSource assigns Event.SourceID when the decoder did not provide one.
//
// Producer-side dedup (e.g. River's IdempotencyKey) and consumer-side dedup
// (hermes' applied-events / tombstone map) must share a key, or a producer
// retry that republishes the same envelope will land on a fresh Redis stream
// ID and be applied twice. To keep those namespaces joined by construction,
// we prefer idempotency_key from the message payload, then correlation_id,
// and only fall back to the stream ID when neither is present.
func fillEventSource(event *Event, message SourceMessage, index int, total int) {
	if event.SourceID != "" {
		return
	}
	if key := firstStringField(message.Values, "idempotency_key", "correlation_id"); key != "" {
		if total <= 1 {
			event.SourceID = key
		} else {
			event.SourceID = fmt.Sprintf("%s#%d", key, index)
		}
		return
	}
	if message.ID == "" {
		return
	}
	if total <= 1 {
		event.SourceID = message.ID
		return
	}
	event.SourceID = fmt.Sprintf("%s#%d", message.ID, index)
}

func firstStringField(values redispkg.Values, fields ...string) string {
	for _, field := range fields {
		raw, ok := values.Get(field)
		if !ok {
			continue
		}
		if s, ok := raw.(string); ok {
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
	}
	return ""
}

func waitForTailerIdle(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// RedisStreamSource reads messages from a Redis stream through a consumer group.
type RedisStreamSource struct {
	client   redispkg.Client
	stream   string
	group    string
	consumer string
}

// NewRedisStreamSource returns a source for stream, group, and consumer.
func NewRedisStreamSource(client redispkg.Client, stream string, group string, consumer string) (*RedisStreamSource, error) {
	stream = strings.TrimSpace(stream)
	group = strings.TrimSpace(group)
	consumer = strings.TrimSpace(consumer)
	if client == nil || stream == "" || group == "" || consumer == "" {
		return nil, errors.New("hermes redis stream source configuration is invalid")
	}
	return &RedisStreamSource{client: client, stream: stream, group: group, consumer: consumer}, nil
}

// Read reads up to count messages for the consumer, pending ones first.
func (s *RedisStreamSource) Read(ctx context.Context, count int) ([]SourceMessage, error) {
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
	out := make([]SourceMessage, len(messages))
	for i, message := range messages {
		out[i] = SourceMessage{ID: message.ID, Values: message.Values}
	}
	return out, nil
}

// Ack acknowledges messages by ID in the consumer group.
func (s *RedisStreamSource) Ack(ctx context.Context, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.client.XAck(ctx, s.stream, s.group, ids...)
}
