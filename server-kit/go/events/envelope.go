package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// PayloadEncodingJSON marks a JSON object payload. It is the default.
	PayloadEncodingJSON = "json"
	// PayloadEncodingProtobuf marks a protobuf payload in PayloadBytes.
	PayloadEncodingProtobuf = "protobuf"
	// PayloadEncodingCapnp marks a Cap'n Proto payload in PayloadBytes.
	PayloadEncodingCapnp = "capnp"
	// PayloadEncodingBinary marks an opaque binary payload in PayloadBytes.
	PayloadEncodingBinary = "binary"

	maxInternCacheEntries = 2048
	maxInternStringLength = 256
)

var (
	internCache      sync.Map
	internCacheCount atomic.Int64
)

func internString(s string) string {
	if s == "" {
		return ""
	}
	if len(s) > maxInternStringLength {
		return s
	}
	if val, ok := internCache.Load(s); ok {
		return val.(string)
	}
	if internCacheCount.Load() >= maxInternCacheEntries {
		return s
	}
	if _, loaded := internCache.LoadOrStore(s, s); !loaded {
		internCacheCount.Add(1)
	}
	return s
}

// Envelope is one event on the bus: type, payload, metadata, and correlation ID.
// A decoded envelope can hold its payload and metadata in encoded form until first use.
// Call MaterializePayload and MaterializeMetadata before you read Payload or Metadata directly.
type Envelope struct {
	ID              string           `json:"id,omitempty"`
	EventType       string           `json:"event_type"`
	Payload         extension.Object `json:"payload"`
	PayloadBytes    []byte           `json:"-"`
	PayloadEncoding string           `json:"payload_encoding,omitempty"`
	Metadata        extension.Object `json:"metadata"`
	CorrelationID   string           `json:"correlation_id"`
	SchemaVersion   string           `json:"schema_version"`
	Timestamp       time.Time        `json:"timestamp"`
	SourceNodeID    string           `json:"-"`

	lazyMetadata *foundationpb.Metadata `json:"-"`
}

// MaterializeMetadata decodes metadata that was kept in wire form during decode.
// It does nothing when Metadata is already set. Call it before you read Metadata directly.
func (e *Envelope) MaterializeMetadata() error {
	if e == nil || e.Metadata != nil {
		return nil
	}
	if e.lazyMetadata == nil {
		e.Metadata = extension.Object{}
		return nil
	}
	md, err := metadata.FromTransportProto(e.lazyMetadata)
	if err != nil {
		return err
	}
	e.Metadata = md.ToObject()
	e.lazyMetadata = nil
	return nil
}

// Validate checks the event type, the correlation ID, and the metadata tokens.
// The envelope must have a correlation ID, and a metadata correlation ID must match it.
func (e *Envelope) Validate() error {
	if err := ValidateEventType(e.EventType); err != nil {
		return err
	}

	if e.lazyMetadata != nil {
		pb := e.lazyMetadata
		if pb.AiConfidence != 0 || pb.ValidityPeriod != nil || len(pb.Tags) > 0 || len(pb.Categories) > 0 || len(pb.Attributes) > 0 || len(pb.ExtrasJson) > 0 {
			if err := e.MaterializeMetadata(); err != nil {
				return err
			}
		} else {
			correlationID := strings.TrimSpace(e.CorrelationID)
			metadataCorrelationID := strings.TrimSpace(pb.CorrelationId)
			if correlationID == "" {
				correlationID = metadataCorrelationID
			}
			if correlationID == "" {
				return errors.New("missing correlation_id")
			}
			if e.CorrelationID != "" && pb.CorrelationId != "" && pb.CorrelationId != e.CorrelationID {
				return errors.New("metadata.correlation_id must match envelope correlation_id")
			}
			if err := validateMetadataTokenFast("correlation_id", correlationID); err != nil {
				return err
			}
			tokens := [...]string{pb.CausationId, pb.RequestId, pb.IdempotencyKey, pb.TraceId, pb.SpanId}
			for _, tok := range tokens {
				t := strings.TrimSpace(tok)
				if t != "" {
					if err := validateMetadataTokenFast("token", t); err != nil {
						return err
					}
				}
			}
			return e.validatePostMetadata()
		}
	}

	if fast, err := validateEnvelopeMetadataFast(e.Metadata, e.CorrelationID); fast {
		if err != nil {
			return err
		}
	} else {
		md := metadata.FromObject(e.Metadata)
		metadataCorrelationID := md.CorrelationID
		correlationID := md.NormalizeCorrelation(e.CorrelationID)
		if correlationID == "" {
			return errors.New("missing correlation_id")
		}
		if e.CorrelationID != "" && metadataCorrelationID != "" && metadataCorrelationID != e.CorrelationID {
			return errors.New("metadata.correlation_id must match envelope correlation_id")
		}
		if err := md.Validate(); err != nil {
			return err
		}
	}

	return e.validatePostMetadata()
}

func (e *Envelope) validatePostMetadata() error {
	if err := ValidateSchemaVersion(e.SchemaVersion); err != nil {
		return err
	}
	if e.Timestamp.IsZero() {
		return errors.New("missing timestamp")
	}
	switch normalized := normalizePayloadEncoding(e.PayloadEncoding); normalized {
	case PayloadEncodingJSON:
		return nil
	case PayloadEncodingProtobuf:
		// Zero bytes is the valid encoding of a protobuf message with every field at its default.
		return nil
	case PayloadEncodingCapnp, PayloadEncodingBinary:
		if len(e.PayloadBytes) == 0 {
			return fmt.Errorf("%s payload_encoding requires payload bytes", normalized)
		}
		return nil
	default:
		return errors.New("unsupported payload_encoding")
	}
}

func validateEnvelopeMetadataFast(raw extension.Object, envelopeCorrelationID string) (bool, error) {
	correlationID := strings.TrimSpace(envelopeCorrelationID)
	metadataCorrelationID := ""
	metadataCorrelationIDRaw := ""
	tokenFields := [5]string{}
	tokenCount := 0

	for key, value := range raw {
		switch key {
		case "ai_confidence", "aiConfidence", "validity_period", "validityPeriod", "attributes", "tags", "categories":
			return false, nil
		case "correlation_id", "correlationId":
			str, ok := value.StringValue()
			if !ok {
				continue
			}
			metadataCorrelationIDRaw = str
			metadataCorrelationID = strings.TrimSpace(str)
		case "causation_id", "causationId", "request_id", "requestId", "idempotency_key", "idempotencyKey", "trace_id", "traceId", "span_id", "spanId":
			str, ok := value.StringValue()
			if !ok || strings.TrimSpace(str) == "" {
				continue
			}
			if tokenCount == len(tokenFields) {
				return false, nil
			}
			tokenFields[tokenCount] = strings.TrimSpace(str)
			tokenCount++
		default:
			continue
		}
	}

	if correlationID == "" {
		correlationID = metadataCorrelationID
	}
	if correlationID == "" {
		return true, errors.New("missing correlation_id")
	}
	if envelopeCorrelationID != "" && metadataCorrelationIDRaw != "" && metadataCorrelationIDRaw != envelopeCorrelationID {
		return true, errors.New("metadata.correlation_id must match envelope correlation_id")
	}
	if err := validateMetadataTokenFast("correlation_id", correlationID); err != nil {
		return true, err
	}
	for i := 0; i < tokenCount; i++ {
		if err := validateMetadataTokenFast("token", tokenFields[i]); err != nil {
			return true, err
		}
	}
	return true, nil
}

func validateMetadataTokenFast(name, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > 128 {
		return fmt.Errorf("metadata.%s has invalid format", name)
	}
	for _, r := range value {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == ':' || r == '-' {
			continue
		}
		return fmt.Errorf("metadata.%s has invalid format", name)
	}
	return nil
}

// Normalize mutates envelope defaults for schema version and timestamp.
func (e *Envelope) Normalize() {
	if e == nil {
		return
	}
	e.normalizeScalars()
	_ = e.MaterializeMetadata()
	md := metadata.FromObject(e.Metadata)
	if e.CorrelationID != "" && md.CorrelationID != "" && e.CorrelationID != md.CorrelationID {
		return
	}
	e.CorrelationID = md.EnsureCorrelation(e.CorrelationID)
	e.Metadata = md.ToObject()
}

func (e *Envelope) normalizeScalars() {
	e.SchemaVersion = NormalizeSchemaVersion(e.SchemaVersion)
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}
	e.PayloadEncoding = normalizePayloadEncoding(e.PayloadEncoding)
	if e.PayloadEncoding == PayloadEncodingJSON && e.Payload == nil && len(e.PayloadBytes) == 0 {
		e.Payload = extension.Object{}
	}
}

// ToJSON serializes envelope into canonical JSON.
func (e Envelope) ToJSON() ([]byte, error) {
	env := e
	env.Normalize()
	if env.PayloadEncoding != PayloadEncodingJSON {
		return nil, errors.New("json envelope serialization only supports json payload encoding")
	}
	if err := env.MaterializePayload(); err != nil {
		return nil, err
	}
	return json.Marshal(envelopeJSON{
		ID:              env.ID,
		EventType:       env.EventType,
		Payload:         env.Payload,
		Metadata:        env.Metadata,
		CorrelationID:   env.CorrelationID,
		SchemaVersion:   env.SchemaVersion,
		Timestamp:       env.Timestamp.UTC().Format(time.RFC3339),
		PayloadEncoding: normalizePayloadEncoding(env.PayloadEncoding),
	})
}

type envelopeJSON struct {
	ID              string           `json:"id,omitempty"`
	EventType       string           `json:"event_type"`
	Payload         extension.Object `json:"payload,omitempty"`
	Metadata        extension.Object `json:"metadata"`
	CorrelationID   string           `json:"correlation_id"`
	SchemaVersion   string           `json:"schema_version"`
	Timestamp       string           `json:"timestamp"`
	PayloadEncoding string           `json:"payload_encoding"`
}

// ToBinary encodes the envelope as a foundation.v1.EventEnvelope protobuf message.
func (e Envelope) ToBinary() ([]byte, error) {
	msg, err := encodeEnvelopeProto(e)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(msg)
}

// ToBinaryWithArena serializes the envelope using a scratch arena for output buffering.
// When arena is nil or full, it falls back to standard ToBinary.
func (e Envelope) ToBinaryWithArena(arena *scratch.Arena) ([]byte, error) {
	if arena == nil {
		return e.ToBinary()
	}
	msg, err := encodeEnvelopeProtoWithArena(e, arena)
	if err != nil {
		return nil, err
	}
	size := proto.Size(msg)
	buf, err := arena.AllocBytes(0, size)
	if err != nil {
		return proto.Marshal(msg)
	}
	return proto.MarshalOptions{}.MarshalAppend(buf, msg)
}

func encodeEnvelopeProtoWithArena(env Envelope, arena *scratch.Arena) (*foundationpb.EventEnvelope, error) {
	env.normalizeScalars()
	if err := ValidateEventType(env.EventType); err != nil {
		return nil, err
	}
	if env.Metadata == nil && env.lazyMetadata != nil {
		if err := env.MaterializeMetadata(); err != nil {
			return nil, err
		}
	}
	metadataProto, correlationID, err := metadata.NormalizeObjectToTransportProto(env.Metadata, env.CorrelationID)
	if err != nil {
		return nil, err
	}
	env.CorrelationID = correlationID
	if err := env.validatePostMetadata(); err != nil {
		return nil, err
	}

	payload := env.PayloadBytes
	if env.PayloadEncoding == PayloadEncodingJSON {
		// A decoded envelope keeps its JSON payload in PayloadBytes until MaterializePayload.
		// Pass those bytes through, so that a decode and re-encode keeps the payload.
		if env.Payload == nil && len(bytes.TrimSpace(env.PayloadBytes)) > 0 {
			if !isJSONObjectShape(env.PayloadBytes) {
				return nil, errors.New("json payload_encoding requires PayloadBytes to hold a JSON object")
			}
		} else if env.Payload == nil {
			payload = []byte("{}")
		} else if arena != nil {
			payload, err = env.Payload.MarshalJSONWithArena(arena)
			if err != nil {
				return nil, err
			}
		} else {
			payload, err = encodePayloadObject(env.Payload)
			if err != nil {
				return nil, err
			}
		}
	}

	return &foundationpb.EventEnvelope{
		Id:              env.ID,
		EventType:       env.EventType,
		Payload:         payload,
		Metadata:        metadataProto,
		CorrelationId:   env.CorrelationID,
		SchemaVersion:   env.SchemaVersion,
		OccurredAt:      timestamppb.New(env.Timestamp.UTC()),
		PayloadEncoding: payloadEncodingToProto(env.PayloadEncoding),
		SourceNodeId:    env.SourceNodeID,
	}, nil
}

func encodeEnvelopeProto(env Envelope) (*foundationpb.EventEnvelope, error) {
	return encodeEnvelopeProtoWithArena(env, nil)
}

// FromJSON parses and normalizes an envelope.
func FromJSON(data []byte) (Envelope, error) {
	env, err := parseEnvelopeJSON(data)
	if err != nil {
		return Envelope{}, err
	}
	env.Normalize()
	return env, nil
}

func parseEnvelopeJSON(data []byte) (Envelope, error) {
	parser := jsonFieldScanner{data: data}
	return parser.parseEnvelope()
}

type jsonFieldScanner struct {
	data []byte
	pos  int
}

func (s *jsonFieldScanner) parseEnvelope() (Envelope, error) {
	env := Envelope{Metadata: extension.Object{}}
	s.skipSpace()
	if !s.consume('{') {
		return Envelope{}, errors.New("json object expected")
	}
	s.skipSpace()
	if s.consume('}') {
		return env, nil
	}
	for {
		key, err := s.scanString()
		if err != nil {
			return Envelope{}, err
		}
		s.skipSpace()
		if !s.consume(':') {
			return Envelope{}, errors.New("json object key missing ':'")
		}
		s.skipSpace()
		start := s.pos
		if err := s.skipValue(); err != nil {
			return Envelope{}, err
		}
		raw := s.data[start:s.pos]
		if err := assignEnvelopeJSONField(&env, key, raw); err != nil {
			return Envelope{}, err
		}
		s.skipSpace()
		if s.consume('}') {
			s.skipSpace()
			if s.pos != len(s.data) {
				return Envelope{}, errors.New("json envelope contains trailing data")
			}
			return env, nil
		}
		if !s.consume(',') {
			return Envelope{}, errors.New("json object entries must be separated by ','")
		}
		s.skipSpace()
	}
}

func assignEnvelopeJSONField(env *Envelope, key string, raw []byte) error {
	switch key {
	case "id":
		value, err := unquoteJSONField(raw)
		if err != nil {
			return err
		}
		env.ID = value
	case "event_type":
		value, err := unquoteJSONField(raw)
		if err != nil {
			return err
		}
		env.EventType = value
	case "correlation_id":
		value, err := unquoteJSONField(raw)
		if err != nil {
			return err
		}
		env.CorrelationID = value
	case "schema_version":
		value, err := unquoteJSONField(raw)
		if err != nil {
			return err
		}
		env.SchemaVersion = NormalizeSchemaVersion(value)
	case "payload_encoding":
		value, err := unquoteJSONField(raw)
		if err != nil {
			return err
		}
		env.PayloadEncoding = value
	case "timestamp":
		value, err := unquoteJSONField(raw)
		if err != nil {
			return err
		}
		if value == "" {
			return nil
		}
		timestamp, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return errors.New("invalid timestamp format")
		}
		env.Timestamp = timestamp
	case "metadata":
		metadataObject, err := extension.ObjectFromJSON(raw)
		if err != nil {
			return err
		}
		env.Metadata = metadataObject
	case "payload":
		env.PayloadBytes = append(env.PayloadBytes[:0], raw...)
	default:
		return nil
	}
	return nil
}

func unquoteJSONField(raw []byte) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", nil
	}
	if raw[0] != '"' {
		return "", errors.New("json envelope field must be a string")
	}
	if len(raw) >= 2 && raw[len(raw)-1] == '"' {
		escaped := false
		for i := 1; i < len(raw)-1; i++ {
			if raw[i] == '\\' {
				escaped = true
				break
			}
		}
		if !escaped {
			return string(raw[1 : len(raw)-1]), nil
		}
	}
	return strconv.Unquote(string(raw))
}

func (s *jsonFieldScanner) scanString() (string, error) {
	s.skipSpace()
	if s.pos >= len(s.data) || s.data[s.pos] != '"' {
		return "", errors.New("json string expected")
	}
	s.pos++ // consume '"'
	start := s.pos
	escaped := false
	for s.pos < len(s.data) {
		ch := s.data[s.pos]
		if ch == '\\' {
			escaped = true
			s.pos += 2
			continue
		}
		if ch == '"' {
			strData := s.data[start:s.pos]
			s.pos++ // consume '"'
			if escaped {
				return strconv.Unquote(string(s.data[start-1 : s.pos]))
			}
			return string(strData), nil
		}
		if ch < 0x20 {
			return "", errors.New("json string contains control character")
		}
		s.pos++
	}
	return "", io.ErrUnexpectedEOF
}

func (s *jsonFieldScanner) skipValue() error {
	s.skipSpace()
	if s.pos >= len(s.data) {
		return io.ErrUnexpectedEOF
	}
	switch s.data[s.pos] {
	case '"':
		_, err := s.scanString()
		return err
	case '{':
		return s.skipComposite('{', '}')
	case '[':
		return s.skipComposite('[', ']')
	default:
		start := s.pos
		for s.pos < len(s.data) {
			switch s.data[s.pos] {
			case ' ', '\n', '\r', '\t', ',', '}', ']':
				if s.pos == start {
					return errors.New("json scalar expected")
				}
				return nil
			default:
				s.pos++
			}
		}
		return nil
	}
}

func (s *jsonFieldScanner) skipComposite(open, close byte) error {
	if !s.consume(open) {
		return errors.New("json composite expected")
	}
	for {
		s.skipSpace()
		if s.pos >= len(s.data) {
			return io.ErrUnexpectedEOF
		}
		if s.consume(close) {
			return nil
		}
		if open == '{' {
			if _, err := s.scanString(); err != nil {
				return err
			}
			s.skipSpace()
			if !s.consume(':') {
				return errors.New("json object key missing ':'")
			}
		}
		if err := s.skipValue(); err != nil {
			return err
		}
		s.skipSpace()
		if s.consume(close) {
			return nil
		}
		if !s.consume(',') {
			return errors.New("json composite entries must be separated by ','")
		}
	}
}

func (s *jsonFieldScanner) skipSpace() {
	for s.pos < len(s.data) {
		switch s.data[s.pos] {
		case ' ', '\n', '\r', '\t':
			s.pos++
		default:
			return
		}
	}
}

func (s *jsonFieldScanner) consume(ch byte) bool {
	if s.pos >= len(s.data) || s.data[s.pos] != ch {
		return false
	}
	s.pos++
	return true
}

// FromBinary decodes a protobuf envelope. The payload and metadata stay encoded until they are materialized.
func FromBinary(data []byte) (Envelope, error) {
	message := &foundationpb.EventEnvelope{}
	if err := proto.Unmarshal(data, message); err != nil {
		return Envelope{}, err
	}

	env := Envelope{
		ID:              message.GetId(),
		EventType:       internString(message.GetEventType()),
		PayloadBytes:    message.GetPayload(),
		PayloadEncoding: payloadEncodingFromProto(message.GetPayloadEncoding()),
		CorrelationID:   message.GetCorrelationId(),
		SchemaVersion:   internString(NormalizeSchemaVersion(message.GetSchemaVersion())),
		SourceNodeID:    message.GetSourceNodeId(),
		lazyMetadata:    message.GetMetadata(),
	}
	if occurredAt := message.GetOccurredAt(); occurredAt != nil {
		env.Timestamp = occurredAt.AsTime().UTC()
	}
	if env.Timestamp.IsZero() {
		env.Timestamp = time.Now().UTC()
	}
	return env, nil
}

// MaterializePayload decodes a JSON payload from PayloadBytes into Payload.
// It does nothing for other encodings, or when Payload is already set.
func (e *Envelope) MaterializePayload() error {
	if e == nil || e.Payload != nil {
		return nil
	}
	if normalizePayloadEncoding(e.PayloadEncoding) != PayloadEncodingJSON {
		return nil
	}
	if len(e.PayloadBytes) == 0 {
		e.Payload = extension.Object{}
		return nil
	}
	payload, err := decodePayloadObject(e.PayloadBytes)
	if err != nil {
		return err
	}
	e.Payload = payload
	return nil
}

// Decode reads a protobuf envelope, and falls back to JSON when protobuf decoding fails.
func Decode(data []byte) (Envelope, error) {
	if env, err := FromBinary(data); err == nil {
		return env, nil
	}
	return FromJSON(data)
}

func normalizePayloadEncoding(value string) string {
	switch value {
	case "", PayloadEncodingJSON:
		return PayloadEncodingJSON
	case PayloadEncodingProtobuf, PayloadEncodingCapnp, PayloadEncodingBinary:
		return value
	default:
		return value
	}
}

func payloadEncodingToProto(value string) foundationpb.PayloadEncoding {
	switch normalizePayloadEncoding(value) {
	case PayloadEncodingJSON:
		return foundationpb.PayloadEncoding_PAYLOAD_ENCODING_JSON
	case PayloadEncodingProtobuf:
		return foundationpb.PayloadEncoding_PAYLOAD_ENCODING_PROTOBUF
	case PayloadEncodingCapnp:
		return foundationpb.PayloadEncoding_PAYLOAD_ENCODING_CAPNP
	case PayloadEncodingBinary:
		return foundationpb.PayloadEncoding_PAYLOAD_ENCODING_BINARY
	default:
		return foundationpb.PayloadEncoding_PAYLOAD_ENCODING_UNSPECIFIED
	}
}

func payloadEncodingFromProto(value foundationpb.PayloadEncoding) string {
	switch value {
	case foundationpb.PayloadEncoding_PAYLOAD_ENCODING_PROTOBUF:
		return PayloadEncodingProtobuf
	case foundationpb.PayloadEncoding_PAYLOAD_ENCODING_CAPNP:
		return PayloadEncodingCapnp
	case foundationpb.PayloadEncoding_PAYLOAD_ENCODING_BINARY:
		return PayloadEncodingBinary
	case foundationpb.PayloadEncoding_PAYLOAD_ENCODING_JSON, foundationpb.PayloadEncoding_PAYLOAD_ENCODING_UNSPECIFIED:
		return PayloadEncodingJSON
	default:
		return PayloadEncodingJSON
	}
}

// Batch is a collection of envelopes for vectorized processing.
type Batch struct {
	Envelopes []Envelope `json:"envelopes"`
}

// ToBinary encodes the batch as one foundation.v1.EventBatch protobuf message.
func (b Batch) ToBinary() ([]byte, error) {
	batch := &foundationpb.EventBatch{
		Envelopes: make([]*foundationpb.EventEnvelope, len(b.Envelopes)),
	}
	for i, e := range b.Envelopes {
		msg, err := encodeEnvelopeProto(e)
		if err != nil {
			return nil, err
		}
		batch.Envelopes[i] = msg
	}
	return proto.Marshal(batch)
}

// ToBinaryWithArena serializes the batch using a scratch arena.
// When arena is nil or full, it falls back to standard ToBinary.
func (b Batch) ToBinaryWithArena(arena *scratch.Arena) ([]byte, error) {
	if arena == nil {
		return b.ToBinary()
	}
	batch := &foundationpb.EventBatch{
		Envelopes: make([]*foundationpb.EventEnvelope, len(b.Envelopes)),
	}
	for i, e := range b.Envelopes {
		msg, err := encodeEnvelopeProtoWithArena(e, arena)
		if err != nil {
			return nil, err
		}
		batch.Envelopes[i] = msg
	}
	size := proto.Size(batch)
	buf, err := arena.AllocBytes(0, size)
	if err != nil {
		return proto.Marshal(batch)
	}
	return proto.MarshalOptions{}.MarshalAppend(buf, batch)
}

// FromBatchBinary decodes a protobuf batch. Each payload stays encoded until it is materialized.
func FromBatchBinary(data []byte) (Batch, error) {
	message := &foundationpb.EventBatch{}
	if err := proto.Unmarshal(data, message); err != nil {
		return Batch{}, err
	}

	batch := Batch{
		Envelopes: make([]Envelope, len(message.GetEnvelopes())),
	}
	for i, me := range message.GetEnvelopes() {
		env := Envelope{
			ID:              me.GetId(),
			EventType:       internString(me.GetEventType()),
			PayloadBytes:    me.GetPayload(),
			PayloadEncoding: payloadEncodingFromProto(me.GetPayloadEncoding()),
			CorrelationID:   me.GetCorrelationId(),
			SchemaVersion:   internString(NormalizeSchemaVersion(me.GetSchemaVersion())),
			SourceNodeID:    me.GetSourceNodeId(),
			lazyMetadata:    me.GetMetadata(),
		}
		if occurredAt := me.GetOccurredAt(); occurredAt != nil {
			env.Timestamp = occurredAt.AsTime().UTC()
		}
		if env.Timestamp.IsZero() {
			env.Timestamp = time.Now().UTC()
		}
		batch.Envelopes[i] = env
	}
	return batch, nil
}

// isJSONObjectShape reports whether data starts with "{" and ends with "}", ignoring edge space.
// It is a constant-time guard. A consumer still parses the payload in MaterializePayload.
func isJSONObjectShape(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}'
}

func encodePayloadObject(payload extension.Object) ([]byte, error) {
	if payload == nil {
		payload = extension.Object{}
	}
	return payload.MarshalJSON()
}

func decodePayloadObject(data []byte) (extension.Object, error) {
	return extension.ObjectFromJSON(data)
}
