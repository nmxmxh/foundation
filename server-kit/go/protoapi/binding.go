package protoapi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

const (
	// PayloadEncodingJSON is a payload as a JSON object. An empty encoding means JSON.
	PayloadEncodingJSON = "json"
	// PayloadEncodingProtobuf is a payload as binary protobuf bytes.
	PayloadEncodingProtobuf = "protobuf"
)

// MessageFactory returns a new empty message.
type MessageFactory func() proto.Message

// ProtobufDecodeReuseMode says whether a request message may be reused across decodes.
type ProtobufDecodeReuseMode string

const (
	// ProtobufDecodeReuseDisabled resets the message before each decode. It is the default.
	ProtobufDecodeReuseDisabled ProtobufDecodeReuseMode = ""
	// ProtobufDecodeReuseCompleteMessages merges into the old message with no reset.
	// CAUTION: Use it only when every request sets every field. An absent field keeps the old value.
	ProtobufDecodeReuseCompleteMessages ProtobufDecodeReuseMode = "complete_messages"
)

// Binding connects one event type to its protobuf request and response messages.
type Binding struct {
	Request             MessageFactory
	Response            MessageFactory
	ProtobufDecodeReuse ProtobufDecodeReuseMode
}

// TypedHandlerFunc answers one decoded request message.
type TypedHandlerFunc func(context.Context, proto.Message) (proto.Message, error)

// DecodeRequestBytesIntoOptions configures DecodeRequestBytesIntoObject.
type DecodeRequestBytesIntoOptions struct {
	// CompleteMessage enables protobuf Merge reuse. Only use it when the payload
	// contract does not rely on absent fields clearing prior state, or after the
	// caller has explicitly cleared every field that may be absent.
	CompleteMessage bool
}

// Validate reports a binding with no request factory or another configuration error.
func (b Binding) Validate() error {
	if b.Request == nil {
		return errors.New("request message factory is required")
	}
	if b.Response == nil {
		return errors.New("response message factory is required")
	}
	if b.Request() == nil {
		return errors.New("request message factory returned nil")
	}
	if b.Response() == nil {
		return errors.New("response message factory returned nil")
	}
	switch b.ProtobufDecodeReuse {
	case ProtobufDecodeReuseDisabled, ProtobufDecodeReuseCompleteMessages:
	default:
		return fmt.Errorf("unsupported protobuf decode reuse mode %q", b.ProtobufDecodeReuse)
	}
	return nil
}

// AllowsProtobufDecodeReuse reports whether the binding uses ProtobufDecodeReuseCompleteMessages.
func (b Binding) AllowsProtobufDecodeReuse() bool {
	return b.ProtobufDecodeReuse == ProtobufDecodeReuseCompleteMessages
}

// NewRequest returns a new request message.
func (b Binding) NewRequest() (proto.Message, error) {
	if b.Request == nil {
		return nil, errors.New("request message factory is required")
	}
	msg := b.Request()
	if msg == nil {
		return nil, errors.New("request message factory returned nil")
	}
	return msg, nil
}

// NewResponse returns a new response message.
func (b Binding) NewResponse() (proto.Message, error) {
	if b.Response == nil {
		return nil, errors.New("response message factory is required")
	}
	msg := b.Response()
	if msg == nil {
		return nil, errors.New("response message factory returned nil")
	}
	return msg, nil
}

// DecodeRequestObject decodes a JSON object payload into a new request message.
// It copies metadata into the message metadata field, if the message has one.
func (b Binding) DecodeRequestObject(payload extension.Object, metadata extension.Object) (proto.Message, error) {
	msg, err := b.NewRequest()
	if err != nil {
		return nil, err
	}
	if err := decodeObjectIntoMessage(msg, payload, metadata); err != nil {
		return nil, err
	}
	return msg, nil
}

// DecodeRequestBytesObject decodes protobuf bytes into a new request message, with metadata.
func (b Binding) DecodeRequestBytesObject(payload []byte, metadata extension.Object) (proto.Message, error) {
	msg, err := b.NewRequest()
	if err != nil {
		return nil, err
	}
	return b.DecodeRequestBytesIntoObject(msg, payload, metadata, DecodeRequestBytesIntoOptions{})
}

// DecodeRequestBytesIntoObject decodes protobuf bytes into target, with metadata.
// It resets target first, unless opts.CompleteMessage is true and the payload is not empty.
func (b Binding) DecodeRequestBytesIntoObject(target proto.Message, payload []byte, metadata extension.Object, opts DecodeRequestBytesIntoOptions) (proto.Message, error) {
	if target == nil {
		return nil, errors.New("target request message is required")
	}
	if !opts.CompleteMessage || len(payload) == 0 {
		proto.Reset(target)
	}
	if len(payload) > 0 {
		if opts.CompleteMessage {
			if err := (proto.UnmarshalOptions{Merge: true}).Unmarshal(payload, target); err != nil {
				return nil, err
			}
		} else if err := proto.Unmarshal(payload, target); err != nil {
			return nil, err
		}
	}
	if len(metadata) == 0 || !hasMetadataField(target) {
		return target, nil
	}
	if err := mergeMetadataIntoMessage(target.ProtoReflect(), metadata); err != nil {
		return nil, err
	}
	return target, nil
}

// EncodeResponseObject converts msg to a JSON object payload. A nil msg gives an empty object.
func (b Binding) EncodeResponseObject(msg proto.Message) (extension.Object, error) {
	if msg == nil {
		return extension.Object{}, nil
	}
	return MessageToObject(msg)
}

// EncodeResponseBytes encodes msg as protobuf. A nil msg gives empty bytes.
func (b Binding) EncodeResponseBytes(msg proto.Message) ([]byte, error) {
	if msg == nil {
		return []byte{}, nil
	}
	return proto.Marshal(msg)
}

// EncodeResponseBytesInto encodes a response proto.Message directly into dst using proto.MarshalAppend.
func (b Binding) EncodeResponseBytesInto(dst []byte, msg proto.Message) ([]byte, error) {
	if msg == nil {
		return dst, nil
	}
	return proto.MarshalOptions{}.MarshalAppend(dst, msg)
}

// EncodeResponseBytesArena encodes a response proto.Message into memory reserved from the given scratch arena.
// If arena is nil or cannot reserve capacity, it falls back to EncodeResponseBytes.
func (b Binding) EncodeResponseBytesArena(arena *scratch.Arena, msg proto.Message) ([]byte, error) {
	if msg == nil {
		return []byte{}, nil
	}
	if arena == nil {
		return b.EncodeResponseBytes(msg)
	}
	size := proto.Size(msg)
	buf, err := arena.Alloc(size)
	if err != nil {
		return b.EncodeResponseBytes(msg)
	}
	return proto.MarshalOptions{}.MarshalAppend(buf[:0], msg)
}

// ResponseFromObject decodes a JSON object into a new response message.
// An unknown field is an error.
func (b Binding) ResponseFromObject(payload extension.Object) (proto.Message, error) {
	msg, err := b.NewResponse()
	if err != nil {
		return nil, err
	}
	if err := decodeObjectIntoMessage(msg, payload, nil); err != nil {
		return nil, err
	}
	return msg, nil
}

// DecodeRequestFields decodes protobuf bytes to an object of the fields that the caller set.
// A field at its default is absent, because protobuf does not send it.
// Mark a field optional when a handler must tell "empty" from "not sent".
func (b Binding) DecodeRequestFields(payload []byte) (extension.Object, error) {
	msg, err := b.NewRequest()
	if err != nil {
		return nil, err
	}
	if err := proto.Unmarshal(payload, msg); err != nil {
		return nil, err
	}
	fields := setFieldsToObject(msg.ProtoReflect())
	// The handler gets request metadata from the context, as it does for a JSON request.
	if metadata := metadataFieldDescriptor(msg); metadata != nil && metadata.Message().FullName() == "foundation.v1.Metadata" {
		delete(fields, "metadata")
	}
	for name, value := range fields {
		fields[name] = wholeNumbers(value)
	}
	return fields, nil
}

// wholeNumbers turns 5.0 into the integer 5. A browser writes both as 5 in JSON, so a handler that reads
// integers, or prints a number, gets the same value in both formats.
func wholeNumbers(value extension.Value) extension.Value {
	if number, ok := value.FloatValue(); ok {
		if number == math.Trunc(number) && number >= math.MinInt64 && number < math.MaxInt64 {
			return extension.Int(int64(number))
		}
		return value
	}
	if object, ok := value.ObjectView(); ok {
		for name, item := range object {
			object[name] = wholeNumbers(item)
		}
		return extension.ObjectValueOwned(object)
	}
	if items, ok := value.ListValue(); ok {
		out := make([]extension.Value, len(items))
		for i, item := range items {
			out[i] = wholeNumbers(item)
		}
		return extension.List(out)
	}
	return value
}

// EncodeResponseFields encodes an answer object as the response message.
// It is an error when protobuf would lose something: an unknown field, a value of another type,
// or null in a field that cannot be null.
func (b Binding) EncodeResponseFields(payload extension.Object) ([]byte, error) {
	msg, err := b.NewResponse()
	if err != nil {
		return nil, err
	}
	if err := checkNulls(msg.ProtoReflect().Descriptor(), payload); err != nil {
		return nil, err
	}
	if err := objectIntoMessage(msg.ProtoReflect(), payload, true); err != nil {
		return nil, err
	}
	return b.EncodeResponseBytes(msg)
}

// ResponseHas reports whether the response message has a field with this protobuf name.
func (b Binding) ResponseHas(name string) bool {
	msg, err := b.NewResponse()
	return err == nil && msg.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(name)) != nil
}

// AnswerDifferences lists what a caller of the protobuf format would see that a JSON caller would not.
// Use it in tests of an object handler that has a binding. An empty result means both callers see the same.
func (b Binding) AnswerDifferences(payload extension.Object) []string {
	encoded, err := b.EncodeResponseFields(payload)
	if err != nil {
		return []string{err.Error()}
	}
	msg, err := b.NewResponse()
	if err != nil {
		return []string{err.Error()}
	}
	if err := proto.Unmarshal(encoded, msg); err != nil {
		return []string{err.Error()}
	}
	differences := objectDifferences("", payload, messageToObject(msg.ProtoReflect()))
	sort.Strings(differences)
	return differences
}

func objectDifferences(path string, want, got extension.Object) []string {
	var out []string
	for key, value := range got {
		original, sent := want[key]
		at := strings.TrimPrefix(path+"."+key, ".")
		if !sent {
			// An absent message, an empty list, and null all read as "nothing" in both formats.
			if value.Kind() != extension.KindNull && value.Kind() != extension.KindList &&
				value.Kind() != extension.KindObject {
				out = append(out, fmt.Sprintf("%s is absent in JSON and %v in protobuf", at, value.Interface()))
			}
			continue
		}
		out = append(out, valueDifferences(at, original, value)...)
	}
	return out
}

func valueDifferences(at string, want, got extension.Value) []string {
	if object, ok := want.ObjectValue(); ok {
		decoded, _ := got.ObjectValue()
		return objectDifferences(at, object, decoded)
	}
	if items, ok := want.ListValue(); ok {
		var out []string
		decoded, _ := got.ListValue()
		for i := range min(len(items), len(decoded)) {
			out = append(out, valueDifferences(at+"[]", items[i], decoded[i])...)
		}
		return out
	}
	if want.Kind() == extension.KindNull && got.Kind() == extension.KindList {
		return nil
	}
	want, got = wholeNumbers(want), wholeNumbers(got)
	if fmt.Sprint(want.Interface()) != fmt.Sprint(got.Interface()) {
		return []string{fmt.Sprintf("%s is %v in JSON and %v in protobuf", at, want.Interface(), got.Interface())}
	}
	return nil
}

// checkNulls refuses null where the message would turn it into zero, false, or empty text.
func checkNulls(message protoreflect.MessageDescriptor, payload extension.Object) error {
	for key, value := range payload {
		field := message.Fields().ByJSONName(key)
		if field == nil {
			field = message.Fields().ByName(protoreflect.Name(key))
		}
		if field == nil {
			return fmt.Errorf("unknown protobuf field %q", key)
		}
		if value.Kind() == extension.KindNull {
			if !field.HasPresence() && !field.IsList() && !field.IsMap() {
				return fmt.Errorf("field %q is null, but the message does not mark it optional", key)
			}
			continue
		}
		if field.Kind() != protoreflect.MessageKind || field.IsMap() {
			continue
		}
		if isFreeForm(field.Message()) {
			continue
		}
		if object, ok := value.ObjectValue(); ok {
			if err := checkNulls(field.Message(), object); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
		if items, ok := value.ListValue(); ok {
			for _, item := range items {
				if object, ok := item.ObjectValue(); ok {
					if err := checkNulls(field.Message(), object); err != nil {
						return fmt.Errorf("%s: %w", key, err)
					}
				}
			}
		}
	}
	return nil
}

func setFieldsToObject(msg protoreflect.Message) extension.Object {
	out := extension.Object{}
	msg.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		name := string(field.Name())
		message := field.Kind() == protoreflect.MessageKind || field.Kind() == protoreflect.GroupKind
		switch {
		case field.IsMap():
			out[name] = mapToExtension(field.MapValue(), value.Map())
		case field.IsList() && message:
			items := make([]extension.Value, value.List().Len())
			for i := range items {
				items[i] = setMessageToValue(value.List().Get(i).Message())
			}
			out[name] = extension.List(items)
		case field.IsList():
			out[name] = listToExtension(field, value.List())
		case message:
			out[name] = setMessageToValue(value.Message())
		default:
			out[name] = protoValueToExtension(field, value)
		}
		return true
	})
	return out
}

func setMessageToValue(msg protoreflect.Message) extension.Value {
	if isFreeForm(msg.Descriptor()) {
		return freeFormToValue(msg.Interface())
	}
	return extension.ObjectValueOwned(setFieldsToObject(msg))
}

// MessageToObject converts msg to an extension.Object with protobuf field names.
// A field that tracks presence is null when it is not set. An empty list or map stays empty.
func MessageToObject(msg proto.Message) (extension.Object, error) {
	if msg == nil {
		return extension.Object{}, nil
	}
	return messageToObject(msg.ProtoReflect()), nil
}

func decodeObjectIntoMessage(msg proto.Message, payload extension.Object, metadata extension.Object) error {
	if msg == nil {
		return errors.New("message is required")
	}
	reflected := msg.ProtoReflect()
	if err := objectIntoMessage(reflected, payload, true); err != nil {
		return err
	}
	return mergeMetadataIntoMessage(reflected, metadata)
}

func hasMetadataField(msg proto.Message) bool {
	return metadataFieldDescriptor(msg) != nil
}

func metadataFieldDescriptor(msg proto.Message) protoreflect.FieldDescriptor {
	if msg == nil {
		return nil
	}
	field := msg.ProtoReflect().Descriptor().Fields().ByName("metadata")
	if field == nil || field.Kind() != protoreflect.MessageKind {
		return nil
	}
	return field
}

// DecodeObjectByEncoding decodes the request from payloadBytes for protobuf, or from payload for JSON.
// An empty encoding means JSON. Any other encoding is an error.
func DecodeObjectByEncoding(binding Binding, encoding string, payload extension.Object, payloadBytes []byte, metadata extension.Object) (proto.Message, error) {
	switch normalizeEncoding(encoding) {
	case PayloadEncodingProtobuf:
		return binding.DecodeRequestBytesObject(payloadBytes, metadata)
	case PayloadEncodingJSON:
		return binding.DecodeRequestObject(payload, metadata)
	default:
		return nil, fmt.Errorf("unsupported payload encoding %q", encoding)
	}
}

func objectIntoMessage(msg protoreflect.Message, payload extension.Object, strictUnknown bool) error {
	if len(payload) == 0 {
		return nil
	}
	fields := msg.Descriptor().Fields()
	for key, value := range payload {
		field := fields.ByJSONName(key)
		if field == nil {
			field = fields.ByName(protoreflect.Name(key))
		}
		if field == nil {
			if strictUnknown {
				return fmt.Errorf("unknown protobuf field %q", key)
			}
			continue
		}
		if err := setFieldValue(msg, field, value, strictUnknown); err != nil {
			return fmt.Errorf("field %s: %w", field.FullName(), err)
		}
	}
	return nil
}

func mergeMetadataIntoMessage(msg protoreflect.Message, metadata extension.Object) error {
	if len(metadata) == 0 {
		return nil
	}
	field := metadataFieldDescriptorForMessage(msg)
	if field == nil {
		return nil
	}
	return objectIntoMessage(msg.Mutable(field).Message(), metadata, false)
}

func metadataFieldDescriptorForMessage(msg protoreflect.Message) protoreflect.FieldDescriptor {
	if !msg.IsValid() {
		return nil
	}
	field := msg.Descriptor().Fields().ByName("metadata")
	if field == nil || field.Kind() != protoreflect.MessageKind || field.IsList() || field.IsMap() {
		return nil
	}
	return field
}

func setFieldValue(msg protoreflect.Message, field protoreflect.FieldDescriptor, value extension.Value, strictUnknown bool) error {
	if value.Kind() == extension.KindNull {
		msg.Clear(field)
		return nil
	}
	if field.IsMap() {
		return setMapValue(msg, field, value, strictUnknown)
	}
	if field.IsList() {
		return setListValue(msg, field, value, strictUnknown)
	}
	if field.Kind() == protoreflect.MessageKind || field.Kind() == protoreflect.GroupKind {
		return valueIntoMessage(msg.Mutable(field).Message(), value, strictUnknown)
	}
	converted, err := scalarToProtoValue(field, value)
	if err != nil {
		return err
	}
	msg.Set(field, converted)
	return nil
}

// setListValue replaces the list in field. It changes nothing when an item is not valid.
func setListValue(msg protoreflect.Message, field protoreflect.FieldDescriptor, value extension.Value, strictUnknown bool) error {
	items, ok := value.ListValue()
	if !ok {
		return errors.New("expected list")
	}
	list := msg.NewField(field).List()
	newElement := list.NewElement
	for i, item := range items {
		element, err := elementToProtoValue(field, item, newElement, strictUnknown)
		if err != nil {
			return fmt.Errorf("item %d: %w", i, err)
		}
		list.Append(element)
	}
	msg.Set(field, protoreflect.ValueOfList(list))
	return nil
}

// setMapValue replaces the map in field. It changes nothing when an entry is not valid.
func setMapValue(msg protoreflect.Message, field protoreflect.FieldDescriptor, value extension.Value, strictUnknown bool) error {
	entries, ok := value.ObjectView()
	if !ok {
		return errors.New("expected object")
	}
	out := msg.NewField(field).Map()
	newValue := out.NewValue
	for name, item := range entries {
		key, err := mapKeyFromName(field.MapKey(), name)
		if err != nil {
			return fmt.Errorf("key %q: %w", name, err)
		}
		if out.Has(key) {
			return fmt.Errorf("key %q: the same key is there twice", name)
		}
		element, err := elementToProtoValue(field.MapValue(), item, newValue, strictUnknown)
		if err != nil {
			return fmt.Errorf("key %q: %w", name, err)
		}
		out.Set(key, element)
	}
	msg.Set(field, protoreflect.ValueOfMap(out))
	return nil
}

// elementToProtoValue converts one list item or map value. newElement makes an empty message.
func elementToProtoValue(field protoreflect.FieldDescriptor, item extension.Value, newElement func() protoreflect.Value, strictUnknown bool) (protoreflect.Value, error) {
	if field.Message() == nil {
		return scalarToProtoValue(field, item)
	}
	element := newElement()
	return element, valueIntoMessage(element.Message(), item, strictUnknown)
}

func valueIntoMessage(msg protoreflect.Message, value extension.Value, strictUnknown bool) error {
	if isFreeForm(msg.Descriptor()) {
		return freeFormFromValue(msg.Interface(), value)
	}
	object, ok := value.ObjectView()
	if !ok {
		return errors.New("expected object")
	}
	return objectIntoMessage(msg, object, strictUnknown)
}

// mapKeyFromName reads a map key. JSON has only text keys, so a number or a bool arrives as text.
func mapKeyFromName(field protoreflect.FieldDescriptor, name string) (protoreflect.MapKey, error) {
	value := extension.String(name)
	if field.Kind() == protoreflect.BoolKind {
		if name != "true" && name != "false" {
			return protoreflect.MapKey{}, errors.New("expected true or false")
		}
		value = extension.Bool(name == "true")
	}
	key, err := scalarToProtoValue(field, value)
	if err != nil {
		return protoreflect.MapKey{}, err
	}
	return key.MapKey(), nil
}

func scalarToProtoValue(field protoreflect.FieldDescriptor, value extension.Value) (protoreflect.Value, error) {
	switch field.Kind() {
	case protoreflect.BoolKind:
		raw, ok := value.BoolValue()
		if !ok {
			return protoreflect.Value{}, errors.New("expected bool")
		}
		return protoreflect.ValueOfBool(raw), nil
	case protoreflect.StringKind:
		raw, ok := value.StringValue()
		if !ok {
			return protoreflect.Value{}, errors.New("expected string")
		}
		return protoreflect.ValueOfString(raw), nil
	case protoreflect.BytesKind:
		raw, ok := bytesFromValue(value)
		if !ok {
			return protoreflect.Value{}, errors.New("expected bytes")
		}
		return protoreflect.ValueOfBytes(raw), nil
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		raw, ok := int64FromValue(value)
		if !ok || raw < math.MinInt32 || raw > math.MaxInt32 {
			return protoreflect.Value{}, errors.New("expected int32")
		}
		return protoreflect.ValueOfInt32(int32(raw)), nil
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		raw, ok := int64FromValue(value)
		if !ok {
			return protoreflect.Value{}, errors.New("expected int64")
		}
		return protoreflect.ValueOfInt64(raw), nil
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		raw, ok := uint64FromValue(value)
		if !ok || raw > math.MaxUint32 {
			return protoreflect.Value{}, errors.New("expected uint32")
		}
		return protoreflect.ValueOfUint32(uint32(raw)), nil
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		raw, ok := uint64FromValue(value)
		if !ok {
			return protoreflect.Value{}, errors.New("expected uint64")
		}
		return protoreflect.ValueOfUint64(raw), nil
	case protoreflect.FloatKind:
		raw, ok := float64FromValue(value)
		if !ok {
			return protoreflect.Value{}, errors.New("expected float")
		}
		return protoreflect.ValueOfFloat32(float32(raw)), nil
	case protoreflect.DoubleKind:
		raw, ok := float64FromValue(value)
		if !ok {
			return protoreflect.Value{}, errors.New("expected double")
		}
		return protoreflect.ValueOfFloat64(raw), nil
	case protoreflect.EnumKind:
		raw, ok := value.StringValue()
		if !ok {
			return protoreflect.Value{}, errors.New("expected enum string")
		}
		enum := field.Enum().Values().ByName(protoreflect.Name(raw))
		if enum == nil {
			return protoreflect.Value{}, fmt.Errorf("unknown enum value %q", raw)
		}
		return protoreflect.ValueOfEnum(enum.Number()), nil
	default:
		return protoreflect.Value{}, fmt.Errorf("unsupported protobuf field kind %s", field.Kind())
	}
}

// bytesFromValue also accepts base64 text, because that is how JSON carries
// bytes and how a response writes them.
func bytesFromValue(value extension.Value) ([]byte, bool) {
	if raw, ok := value.BytesValue(); ok {
		return raw, true
	}
	text, ok := value.StringValue()
	if !ok {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(text)
	return raw, err == nil
}

// int64FromValue also reads a decimal string. The JSON form of protobuf allows
// it for every whole number, and a value in a URL query is always a string.
func int64FromValue(value extension.Value) (int64, bool) {
	if raw, ok := value.StringValue(); ok {
		number, err := strconv.ParseInt(raw, 10, 64)
		return number, err == nil
	}
	if raw, ok := value.IntValue(); ok {
		return raw, true
	}
	if raw, ok := value.UintValue(); ok && raw <= math.MaxInt64 {
		return int64(raw), true
	}
	if raw, ok := value.FloatValue(); ok && math.Trunc(raw) == raw && raw >= math.MinInt64 && raw <= math.MaxInt64 {
		return int64(raw), true
	}
	return 0, false
}

func uint64FromValue(value extension.Value) (uint64, bool) {
	if raw, ok := value.StringValue(); ok {
		number, err := strconv.ParseUint(raw, 10, 64)
		return number, err == nil
	}
	if raw, ok := value.UintValue(); ok {
		return raw, true
	}
	if raw, ok := value.IntValue(); ok && raw >= 0 {
		return uint64(raw), true
	}
	if raw, ok := value.FloatValue(); ok && math.Trunc(raw) == raw && raw >= 0 && raw <= math.MaxUint64 {
		return uint64(raw), true
	}
	return 0, false
}

func float64FromValue(value extension.Value) (float64, bool) {
	if raw, ok := value.FloatValue(); ok {
		return raw, true
	}
	if raw, ok := value.IntValue(); ok {
		return float64(raw), true
	}
	if raw, ok := value.UintValue(); ok {
		return float64(raw), true
	}
	return 0, false
}

func messageToObject(msg protoreflect.Message) extension.Object {
	if !msg.IsValid() {
		return extension.Object{}
	}
	fields := msg.Descriptor().Fields()
	out := make(extension.Object, fields.Len())
	for i := 0; i < fields.Len(); i++ {
		field := fields.Get(i)
		name := string(field.Name())
		switch {
		case field.IsMap():
			out[name] = mapToExtension(field.MapValue(), msg.Get(field).Map())
		case field.IsList():
			out[name] = listToExtension(field, msg.Get(field).List())
		case field.HasPresence() && !msg.Has(field):
			// An absent value is not a zero value.
			out[name] = extension.Null()
		default:
			out[name] = protoValueToExtension(field, msg.Get(field))
		}
	}
	return out
}

func listToExtension(field protoreflect.FieldDescriptor, list protoreflect.List) extension.Value {
	items := make([]extension.Value, list.Len())
	for i := range items {
		items[i] = protoValueToExtension(field, list.Get(i))
	}
	return extension.List(items)
}

// mapToExtension writes keys as text, as protobuf JSON does.
func mapToExtension(value protoreflect.FieldDescriptor, entries protoreflect.Map) extension.Value {
	out := make(extension.Object, entries.Len())
	entries.Range(func(key protoreflect.MapKey, item protoreflect.Value) bool {
		out[key.String()] = protoValueToExtension(value, item)
		return true
	})
	return extension.ObjectValueOwned(out)
}

func protoValueToExtension(field protoreflect.FieldDescriptor, value protoreflect.Value) extension.Value {
	switch field.Kind() {
	case protoreflect.BoolKind:
		return extension.Bool(value.Bool())
	case protoreflect.StringKind:
		return extension.String(value.String())
	case protoreflect.BytesKind:
		return extension.Bytes(value.Bytes())
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return extension.Int(value.Int())
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return extension.Uint(value.Uint())
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return extension.Float(value.Float())
	case protoreflect.EnumKind:
		enum := field.Enum().Values().ByNumber(value.Enum())
		if enum == nil {
			return extension.Int(int64(value.Enum()))
		}
		return extension.String(string(enum.Name()))
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if !value.Message().IsValid() {
			return extension.Null()
		}
		if isFreeForm(value.Message().Descriptor()) {
			return freeFormToValue(value.Message().Interface())
		}
		return extension.ObjectValue(messageToObject(value.Message()))
	default:
		return extension.Null()
	}
}

func normalizeEncoding(value string) string {
	switch value {
	case "", PayloadEncodingJSON:
		return PayloadEncodingJSON
	case PayloadEncodingProtobuf:
		return PayloadEncodingProtobuf
	default:
		return value
	}
}
