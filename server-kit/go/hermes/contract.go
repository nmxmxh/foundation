package hermes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	redispkg "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
	"google.golang.org/protobuf/proto"
)

const (
	// ProjectionEnvelopeEventType is the event type of a projection envelope.
	ProjectionEnvelopeEventType = "hermes:projection:v1:success"
	// ProjectionPayloadSchema is the schema version of a projection envelope payload.
	ProjectionPayloadSchema = "foundation.hermes.projection.v1"
	maxProjectionMutations  = 4096
)

// EnvelopeMessage is one envelope from an EnvelopeSource and the ID that acknowledges it.
type EnvelopeMessage struct {
	AckID    string
	Envelope events.Envelope
}

// EnvelopeSource reads envelopes and acknowledges them after they apply.
type EnvelopeSource interface {
	ReadEnvelopes(context.Context, int) ([]EnvelopeMessage, error)
	Ack(context.Context, ...string) error
}

// EnvelopeTailer applies projection envelopes from an EnvelopeSource to one projection.
type EnvelopeTailer struct {
	store      *Store
	projection string
	source     EnvelopeSource
	maxBatch   int
	idleWait   time.Duration
}

// NewProjectionEnvelope wraps record mutations in a protobuf projection envelope with correlationID.
func NewProjectionEnvelope(mutations []*foundationpb.RecordMutation, correlationID string) (events.Envelope, error) {
	raw, err := proto.Marshal(&foundationpb.RecordMutationBatch{Mutations: mutations})
	if err != nil {
		return events.Envelope{}, err
	}
	correlationID = strings.TrimSpace(correlationID)
	if correlationID == "" {
		return events.Envelope{}, errors.New("hermes projection envelope correlation_id is required")
	}
	return events.Envelope{
		EventType:       ProjectionEnvelopeEventType,
		PayloadBytes:    raw,
		PayloadEncoding: events.PayloadEncodingProtobuf,
		Metadata:        metadata.CorrelationObject(correlationID),
		CorrelationID:   correlationID,
		SchemaVersion:   events.EnvelopeSchemaVersion,
		Timestamp:       time.Now().UTC(),
	}, nil
}

// ApplyEnvelopeBytes decodes one binary envelope and applies it to projection.
func (s *Store) ApplyEnvelopeBytes(ctx context.Context, projection string, raw []byte) (ApplyResult, error) {
	envelope, err := events.FromBinary(raw)
	if err != nil {
		return ApplyResult{}, err
	}
	return s.ApplyEnvelope(ctx, projection, envelope)
}

// ApplyEnvelope applies the record mutations of one projection envelope.
func (s *Store) ApplyEnvelope(ctx context.Context, projection string, envelope events.Envelope) (ApplyResult, error) {
	return s.ApplyEnvelopes(ctx, projection, []events.Envelope{envelope})
}

// ApplyEnvelopes applies the record mutations of envelopes as one batch. Each envelope must
// be a terminal protobuf projection envelope; see EventsFromEnvelope.
func (s *Store) ApplyEnvelopes(ctx context.Context, projection string, envelopes []events.Envelope) (ApplyResult, error) {
	if err := ctxErr(ctx); err != nil {
		return ApplyResult{}, err
	}
	out := make([]Event, 0, len(envelopes))
	for _, envelope := range envelopes {
		if err := ctxErr(ctx); err != nil {
			return ApplyResult{}, err
		}
		decoded, err := EventsFromEnvelope(envelope)
		if err != nil {
			return ApplyResult{}, err
		}
		out = append(out, decoded...)
	}
	if len(out) == 0 {
		part, err := s.partition(projection)
		if err != nil {
			return ApplyResult{}, err
		}
		return ApplyResult{Epoch: part.epoch.Load()}, nil
	}
	return s.ApplyBatch(ctx, projection, out)
}

// ApplyEnvelopesObserved decodes projection envelopes and applies them, invoking
// observe for each accepted mutation. It is the gateway's apply seam: the
// gateway broadcasts exactly what observe reports, so a malformed, rejected, or
// duplicate envelope never surfaces as a live delta.
func (s *Store) ApplyEnvelopesObserved(ctx context.Context, projection string, envelopes []events.Envelope, observe func(AppliedMutation)) (ApplyResult, error) {
	if err := ctxErr(ctx); err != nil {
		return ApplyResult{}, err
	}
	out := make([]Event, 0, len(envelopes))
	for _, envelope := range envelopes {
		if err := ctxErr(ctx); err != nil {
			return ApplyResult{}, err
		}
		decoded, err := EventsFromEnvelope(envelope)
		if err != nil {
			return ApplyResult{}, err
		}
		out = append(out, decoded...)
	}
	if len(out) == 0 {
		part, err := s.partition(projection)
		if err != nil {
			return ApplyResult{}, err
		}
		return ApplyResult{Epoch: part.epoch.Load()}, nil
	}
	return s.ApplyBatchObserved(ctx, projection, out, observe)
}

// EventsFromEnvelope decodes the record mutations of a projection envelope into events.
// The envelope must be protobuf, terminal (success or ack), and valid. Otherwise it returns ErrInvalidEvent.
func EventsFromEnvelope(envelope events.Envelope) ([]Event, error) {
	envelope.Normalize()
	if envelope.PayloadEncoding != events.PayloadEncodingProtobuf {
		return nil, fmt.Errorf("%w: hermes projection envelope must use protobuf payload encoding", ErrInvalidEvent)
	}
	if state := events.TerminalState(envelope.EventType); state != "success" && state != "ack" {
		return nil, fmt.Errorf("%w: hermes projection envelope must be terminal", ErrInvalidEvent)
	}
	if err := envelope.Validate(); err != nil {
		return nil, err
	}
	var batch foundationpb.RecordMutationBatch
	if err := proto.Unmarshal(envelope.PayloadBytes, &batch); err != nil {
		return nil, err
	}
	mutations := batch.GetMutations()
	if len(mutations) > maxProjectionMutations {
		return nil, fmt.Errorf("%w: hermes projection envelope mutation count exceeds %d", ErrProjectionLimit, maxProjectionMutations)
	}
	out := make([]Event, 0, len(mutations))
	for i, mutation := range mutations {
		event, err := eventFromMutation(envelope, mutation, i, len(mutations))
		if err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, nil
}

func eventFromMutation(envelope events.Envelope, mutation *foundationpb.RecordMutation, index int, total int) (Event, error) {
	if mutation == nil {
		return Event{}, fmt.Errorf("%w: nil hermes projection mutation", ErrInvalidEvent)
	}
	rec, err := recordFromMutation(mutation)
	if err != nil {
		return Event{}, err
	}
	return Event{
		Operation:     operationFromMutation(mutation.GetOperation()),
		SourceID:      sourceIDFromMutation(envelope, mutation, index, total),
		Version:       mutation.GetVersion(),
		CorrelationID: correlationIDFromMutation(envelope, mutation),
		Record:        rec,
	}, nil
}

func recordFromMutation(mutation *foundationpb.RecordMutation) (database.DomainRecord, error) {
	fields := mutation.GetFields()
	data := make(database.RecordData, 0, len(fields))
	var index scratch.StackIndex
	var seen map[string]struct{}
	if len(fields) > scratch.StackIndexMax {
		seen = make(map[string]struct{}, len(fields))
	}
	for _, field := range fields {
		name := strings.TrimSpace(field.GetName())
		if name == "" {
			return database.DomainRecord{}, fmt.Errorf("%w: hermes projection field name is required", ErrInvalidEvent)
		}
		duplicate := false
		if seen != nil {
			if _, duplicate = seen[name]; !duplicate {
				seen[name] = struct{}{}
			}
		} else {
			_, duplicate = index.FindOrInsert(scratch.StackHash(name), func(row int) bool { return data[row].Name == name })
		}
		if duplicate {
			return database.DomainRecord{}, fmt.Errorf("%w: duplicate hermes projection field %q", ErrInvalidEvent, name)
		}
		recordValue, err := scalarFromProto(field.GetValue())
		if err != nil {
			return database.DomainRecord{}, err
		}
		data = append(data, database.RecordField{Name: name, Value: recordValue})
	}
	return database.DomainRecord{
		Domain:         strings.TrimSpace(mutation.GetDomain()),
		Collection:     strings.TrimSpace(mutation.GetCollection()),
		OrganizationID: strings.TrimSpace(mutation.GetOrganizationId()),
		RecordID:       strings.TrimSpace(mutation.GetRecordId()),
		Data:           data.Normalize(),
		Vector:         append([]float32(nil), mutation.GetVector()...),
		CreatedAt:      timestampTime(mutation.GetCreatedAt()),
		UpdatedAt:      timestampTime(mutation.GetUpdatedAt()),
	}, nil
}

func scalarFromProto(value *foundationpb.ScalarValue) (database.RecordValue, error) {
	if value == nil {
		return database.RecordValue{}, fmt.Errorf("%w: hermes projection field value is required", ErrInvalidEvent)
	}
	switch typed := value.GetKind().(type) {
	case *foundationpb.ScalarValue_StringValue:
		return database.StringValue(typed.StringValue), nil
	case *foundationpb.ScalarValue_Int64Value:
		return database.IntValue(typed.Int64Value), nil
	case *foundationpb.ScalarValue_Uint64Value:
		return database.UintValue(typed.Uint64Value), nil
	case *foundationpb.ScalarValue_DoubleValue:
		return database.FloatValue(typed.DoubleValue), nil
	case *foundationpb.ScalarValue_BoolValue:
		return database.BoolValue(typed.BoolValue), nil
	case *foundationpb.ScalarValue_BytesValue:
		return database.RawValue(append([]byte(nil), typed.BytesValue...)), nil
	default:
		return database.RecordValue{}, fmt.Errorf("%w: unsupported hermes projection field value", ErrInvalidEvent)
	}
}

func operationFromMutation(operation foundationpb.ProjectionOperation) Operation {
	switch operation {
	case foundationpb.ProjectionOperation_PROJECTION_OPERATION_PATCH:
		return OperationPatch
	case foundationpb.ProjectionOperation_PROJECTION_OPERATION_DELETE:
		return OperationDelete
	default:
		return OperationUpsert
	}
}

func sourceIDFromMutation(envelope events.Envelope, mutation *foundationpb.RecordMutation, index int, total int) string {
	if sourceID := strings.TrimSpace(mutation.GetSourceId()); sourceID != "" {
		return sourceID
	}
	base := strings.TrimSpace(envelope.ID)
	if base == "" {
		base = strings.TrimSpace(envelope.CorrelationID)
	}
	if total <= 1 || base == "" {
		return base
	}
	return fmt.Sprintf("%s#%d", base, index)
}

func correlationIDFromMutation(envelope events.Envelope, mutation *foundationpb.RecordMutation) string {
	if correlationID := strings.TrimSpace(mutation.GetCorrelationId()); correlationID != "" {
		return correlationID
	}
	return strings.TrimSpace(envelope.CorrelationID)
}

func timestampTime(ts interface{ AsTime() time.Time }) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime().UTC()
}

// NewEnvelopeTailer returns a tailer for projection. Zero options take the defaults.
func NewEnvelopeTailer(store *Store, projection string, source EnvelopeSource, opts TailerOptions) (*EnvelopeTailer, error) {
	projection = strings.TrimSpace(projection)
	if store == nil || projection == "" || source == nil {
		return nil, errors.New("hermes envelope tailer configuration is invalid")
	}
	if opts.MaxBatch <= 0 {
		opts.MaxBatch = defaultTailerBatch
	}
	if opts.IdleWait <= 0 {
		opts.IdleWait = defaultTailerIdle
	}
	return &EnvelopeTailer{store: store, projection: projection, source: source, maxBatch: opts.MaxBatch, idleWait: opts.IdleWait}, nil
}

// PollOnce reads one batch, applies it, and acknowledges it. An envelope that does not decode
// is quarantined: it is acknowledged and dropped, and TailResult counts it. A system error
// from apply returns without an acknowledgement, so the source delivers the batch again.
func (t *EnvelopeTailer) PollOnce(ctx context.Context) (TailResult, error) {
	if err := ctxErr(ctx); err != nil {
		return TailResult{}, err
	}
	messages, err := t.source.ReadEnvelopes(ctx, t.maxBatch)
	if err != nil || len(messages) == 0 {
		return TailResult{Read: len(messages)}, err
	}
	// Decode each envelope independently and quarantine failures (acked,
	// dropped, counted) so one poison envelope cannot halt the tail loop or
	// block the healthy envelopes read alongside it — same contract as
	// Tailer.decodeMessages.
	batch := make([]Event, 0, len(messages))
	ids := make([]string, 0, len(messages))
	result := TailResult{Read: len(messages)}
	for _, message := range messages {
		if strings.TrimSpace(message.AckID) != "" {
			ids = append(ids, message.AckID)
		}
		decoded, err := EventsFromEnvelope(message.Envelope)
		if err != nil {
			result.Quarantined++
			continue
		}
		result.Decoded++
		batch = append(batch, decoded...)
	}
	if len(batch) > 0 {
		result.Apply, err = t.store.ApplyBatch(ctx, t.projection, batch)
		if err != nil {
			// Event-level rejections already skipped only the offending events;
			// ack and keep tailing. System errors abort without acking.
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
func (t *EnvelopeTailer) Run(ctx context.Context) error {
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

// RedisStreamEnvelopeSource reads envelopes from a Redis stream through a consumer group.
type RedisStreamEnvelopeSource struct {
	client   redispkg.Client
	stream   string
	group    string
	consumer string
	field    string
}

// NewRedisStreamEnvelopeSource returns a source for stream, group, and consumer.
// The envelope bytes are in field, default "envelope".
func NewRedisStreamEnvelopeSource(client redispkg.Client, stream string, group string, consumer string, field string) (*RedisStreamEnvelopeSource, error) {
	stream = strings.TrimSpace(stream)
	group = strings.TrimSpace(group)
	consumer = strings.TrimSpace(consumer)
	field = strings.TrimSpace(field)
	if field == "" {
		field = "envelope"
	}
	if client == nil || stream == "" || group == "" || consumer == "" {
		return nil, errors.New("hermes redis envelope source configuration is invalid")
	}
	return &RedisStreamEnvelopeSource{client: client, stream: stream, group: group, consumer: consumer, field: field}, nil
}

// ReadEnvelopes reads up to count messages for the consumer, pending ones first.
func (s *RedisStreamEnvelopeSource) ReadEnvelopes(ctx context.Context, count int) ([]EnvelopeMessage, error) {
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
	out := make([]EnvelopeMessage, 0, len(messages))
	for _, message := range messages {
		// A message with a missing or undecodable envelope is returned with a
		// zero Envelope instead of failing the read: the tailer quarantines it
		// (acked, dropped, counted) so one poison message cannot block the
		// healthy messages read alongside it or redeliver forever.
		raw, ok := payloadBytes(message.Values, s.field)
		if !ok {
			out = append(out, EnvelopeMessage{AckID: message.ID})
			continue
		}
		envelope, err := events.FromBinary(raw)
		if err != nil {
			out = append(out, EnvelopeMessage{AckID: message.ID})
			continue
		}
		out = append(out, EnvelopeMessage{AckID: message.ID, Envelope: envelope})
	}
	return out, nil
}

// Ack acknowledges messages by ID in the consumer group.
func (s *RedisStreamEnvelopeSource) Ack(ctx context.Context, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.client.XAck(ctx, s.stream, s.group, ids...)
}
