// Package extension provides a typed open-value container for extension data.
//
// It is intentionally narrower than any/interface{}: callers keep an open
// schema surface without pushing type assertions into hot product paths.
//
// # Cost model
//
// Object is a map[string]Value, and Value is 112 bytes wide (see
// value_size_test.go, which gates that number). One key/value entry is
// therefore 128 bytes, and Go allocates map buckets eight entries at a time —
// so writing the first key into any Object costs roughly 1 KB, whether it ends
// up holding one field or eight.
//
// Three rules follow, in order of how much they save:
//
//  1. On a path that runs per request, prefer a struct. Object is for open
//     schema at serialization boundaries. A handler that needs three known
//     fields should not reach for Object to carry them.
//  2. Omit empty fields rather than materializing them. Nine string fields of
//     which two are set still costs a full bucket, and the seven empty ones
//     travel through every downstream clone and encode.
//  3. Prefer ObjectValueOwned over ObjectValue when wrapping an object you
//     just built and do not retain. ObjectValue deep-clones; on a freshly
//     constructed map that clone is pure waste.
//
// These are not micro-optimizations at this scale: 25 packages hold
// extension.Object on request paths, so a habit here is multiplied everywhere.
// docs/foundation_benchmarks.md records what the HTTP null lane pays.
package extension

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

// Kind names the type that a Value holds.
type Kind uint8

const (
	// KindNull is the zero Value: JSON null.
	KindNull Kind = iota
	// KindString holds a string.
	KindString
	// KindBool holds a bool.
	KindBool
	// KindInt holds an int64.
	KindInt
	// KindUint holds a uint64.
	KindUint
	// KindFloat holds a float64.
	KindFloat
	// KindBytes holds a byte slice. JSON writes it as base64.
	KindBytes
	// KindList holds a list of Values.
	KindList
	// KindObject holds an Object.
	KindObject
)

// Value is a tagged union: kind selects exactly one of the fields below, and
// the rest are dead weight for the lifetime of the Value.
//
// The layout is unpacked on purpose: readable, no unsafe, and safe for a type
// this widely held. Packing it into ptr/len/cap reaches 48 bytes but was
// measured and declined — it saves bytes and latency, not allocations. See
// value_size_test.go for the numbers and the reasoning.
//
// Adding a field here is not free anywhere. See the package cost model.
type Value struct {
	kind  Kind
	str   string
	i64   int64
	u64   uint64
	f64   float64
	b     bool
	bytes []byte
	list  []Value
	obj   Object
}

// Object is an open map of extension values. Populating it costs about 1 KB
// for the first key; see the package cost model before using it on a path that
// runs per request.
type Object map[string]Value

// ObjectFromMap converts an open JSON-like map into a typed extension object.
// Use it at serialization boundaries; hot handlers should prefer constructing
// extension.Object directly when the fields are known.
func ObjectFromMap(input map[string]any) Object {
	if len(input) == 0 {
		return Object{}
	}
	out := make(Object, len(input))
	for key, value := range input {
		typed, err := FromJSON(value)
		if err != nil {
			out[key] = String(fmt.Sprint(value))
			continue
		}
		out[key] = typed
	}
	return out
}

// Null returns the null Value.
func Null() Value { return Value{kind: KindNull} }

// String returns a string Value.
func String(v string) Value { return Value{kind: KindString, str: v} }

// Bool returns a bool Value.
func Bool(v bool) Value { return Value{kind: KindBool, b: v} }

// Int returns a signed integer Value.
func Int(v int64) Value { return Value{kind: KindInt, i64: v} }

// Uint returns an unsigned integer Value.
func Uint(v uint64) Value { return Value{kind: KindUint, u64: v} }

// Float returns a float Value.
func Float(v float64) Value { return Value{kind: KindFloat, f64: v} }

// Bytes returns a bytes Value that holds a copy of v.
func Bytes(v []byte) Value { return Value{kind: KindBytes, bytes: append([]byte(nil), v...)} }

// List returns a list Value that holds a copy of the slice v.
// The items are not cloned.
func List(v []Value) Value { return Value{kind: KindList, list: append([]Value(nil), v...)} }

// ObjectValue returns an object Value that holds a deep copy of v.
func ObjectValue(v Object) Value {
	return Value{kind: KindObject, obj: v.Clone()}
}

// ObjectValueOwned wraps v without cloning it. The Value takes ownership: the
// caller must not read or mutate v afterwards. Use it only for objects built
// immediately beforehand and never aliased elsewhere; otherwise use
// ObjectValue. Same contract as ObjectView, in the other direction.
func ObjectValueOwned(v Object) Value { return objectValueOwned(v) }

func listValueOwned(v []Value) Value {
	return Value{kind: KindList, list: v}
}

func objectValueOwned(v Object) Value {
	if v == nil {
		v = Object{}
	}
	return Value{kind: KindObject, obj: v}
}

// Kind returns the type that v holds.
func (v Value) Kind() Kind { return v.kind }

// StringValue returns the string in v. ok is false when v is not a string.
func (v Value) StringValue() (string, bool) { return v.str, v.kind == KindString }

// BoolValue returns the bool in v. ok is false when v is not a bool.
func (v Value) BoolValue() (bool, bool) { return v.b, v.kind == KindBool }

// IntValue returns the int64 in v. ok is false when v is not KindInt.
// It does not convert a uint or a float.
func (v Value) IntValue() (int64, bool) { return v.i64, v.kind == KindInt }

// UintValue returns the uint64 in v. ok is false when v is not KindUint.
func (v Value) UintValue() (uint64, bool) { return v.u64, v.kind == KindUint }

// FloatValue returns the float64 in v. ok is false when v is not KindFloat.
func (v Value) FloatValue() (float64, bool) { return v.f64, v.kind == KindFloat }

// BytesValue returns a copy of the bytes in v. ok is false when v is not bytes.
func (v Value) BytesValue() ([]byte, bool) {
	if v.kind != KindBytes {
		return nil, false
	}
	return append([]byte(nil), v.bytes...), true
}

// ListValue returns a copy of the list in v. ok is false when v is not a list.
func (v Value) ListValue() ([]Value, bool) {
	if v.kind != KindList {
		return nil, false
	}
	return append([]Value(nil), v.list...), true
}

// ObjectValue returns a deep copy of the object in v. ok is false when v is not an object.
// Use ObjectView to read without the copy.
func (v Value) ObjectValue() (Object, bool) {
	if v.kind != KindObject {
		return nil, false
	}
	return v.obj.Clone(), true
}

// ObjectView returns the object stored in v without cloning. Callers must not
// mutate the returned object unless they own the Value.
func (v Value) ObjectView() (Object, bool) {
	if v.kind != KindObject {
		return nil, false
	}
	if v.obj == nil {
		return Object{}, true
	}
	return v.obj, true
}

// Clone returns a deep copy of o. A nil or empty o gives an empty, non-nil Object.
func (o Object) Clone() Object {
	if len(o) == 0 {
		return Object{}
	}
	out := make(Object, len(o))
	for key, value := range o {
		out[key] = value.Clone()
	}
	return out
}

// InterfaceMap converts o to a map of plain Go values, as Value.Interface does.
// It allocates the whole tree. Prefer the typed getters on a hot path.
func (o Object) InterfaceMap() map[string]any {
	if len(o) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(o))
	for key, value := range o {
		out[key] = value.Interface()
	}
	return out
}

// Clone returns a deep copy of v. Scalars are returned as they are.
func (v Value) Clone() Value {
	switch v.kind {
	case KindBytes:
		return Bytes(v.bytes)
	case KindList:
		return List(v.list)
	case KindObject:
		return ObjectValue(v.obj)
	default:
		return v
	}
}

// Interface converts v to a plain Go value: nil, string, bool, int64, uint64,
// float64, []byte, []any, or map[string]any. A list of objects gives []map[string]any.
func (v Value) Interface() any {
	switch v.kind {
	case KindNull:
		return nil
	case KindString:
		return v.str
	case KindBool:
		return v.b
	case KindInt:
		return v.i64
	case KindUint:
		return v.u64
	case KindFloat:
		return v.f64
	case KindBytes:
		return append([]byte(nil), v.bytes...)
	case KindList:
		if allListItemsAreObjects(v.list) {
			out := make([]map[string]any, 0, len(v.list))
			for _, item := range v.list {
				out = append(out, item.obj.InterfaceMap())
			}
			return out
		}
		out := make([]any, 0, len(v.list))
		for _, item := range v.list {
			out = append(out, item.Interface())
		}
		return out
	case KindObject:
		return v.obj.InterfaceMap()
	default:
		return nil
	}
}

func allListItemsAreObjects(values []Value) bool {
	if len(values) == 0 {
		return false
	}
	for _, value := range values {
		if value.kind != KindObject {
			return false
		}
	}
	return true
}

// MarshalJSON emits canonical JSON (object keys sorted). Use it for drift,
// signing, and stable logs. It writes through a single growing buffer via the
// internal append-down path so a nested document costs one backing allocation
// (plus the sorted-key slice per object) instead of one buffer per node.
func (v Value) MarshalJSON() ([]byte, error) {
	return v.appendJSON(make([]byte, 0, 64))
}

func (v Value) appendJSON(dst []byte) ([]byte, error) {
	switch v.kind {
	case KindNull:
		return append(dst, "null"...), nil
	case KindString:
		return AppendJSONQuote(dst, v.str), nil
	case KindBool:
		return strconv.AppendBool(dst, v.b), nil
	case KindInt:
		return strconv.AppendInt(dst, v.i64, 10), nil
	case KindUint:
		return strconv.AppendUint(dst, v.u64, 10), nil
	case KindFloat:
		// JSON has no NaN or Infinity. encoding/json also refuses them.
		if math.IsNaN(v.f64) || math.IsInf(v.f64, 0) {
			return nil, fmt.Errorf("%w: %v", ErrUnsupportedFloat, v.f64)
		}
		return strconv.AppendFloat(dst, v.f64, 'g', -1, 64), nil
	case KindBytes:
		return AppendJSONQuote(dst, base64.StdEncoding.EncodeToString(v.bytes)), nil
	case KindList:
		return appendValueList(dst, v.list)
	case KindObject:
		return v.obj.appendJSON(dst)
	default:
		return nil, fmt.Errorf("unknown extension value kind %d", v.kind)
	}
}

// MarshalJSONInto appends canonical JSON for o into dst and returns the extended slice.
func (o Object) MarshalJSONInto(dst []byte) ([]byte, error) {
	return o.appendJSON(dst)
}

// MarshalJSONFastInto appends non-canonical JSON for o into dst without sorting keys.
func (o Object) MarshalJSONFastInto(dst []byte) ([]byte, error) {
	return o.appendJSONFast(dst)
}

// MarshalJSONInto appends canonical JSON for v into dst and returns the extended slice.
func (v Value) MarshalJSONInto(dst []byte) ([]byte, error) {
	return v.appendJSON(dst)
}

// MarshalJSONFastInto appends non-canonical JSON for v into dst without sorting keys.
func (v Value) MarshalJSONFastInto(dst []byte) ([]byte, error) {
	return v.appendJSONFast(dst)
}

// MarshalJSON writes o as a JSON object with sorted keys, so equal objects give equal bytes.
func (o Object) MarshalJSON() ([]byte, error) {
	return o.appendJSON(make([]byte, 0, len(o)*24+2))
}

func (o Object) appendJSON(dst []byte) ([]byte, error) {
	if len(o) == 0 {
		return append(dst, '{', '}'), nil
	}
	dst = append(dst, '{')
	var stack [16]string
	keys := o.sortedKeysInto(stack[:0])
	for i, key := range keys {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = AppendJSONQuote(dst, key)
		dst = append(dst, ':')
		var err error
		if dst, err = o[key].appendJSON(dst); err != nil {
			return nil, err
		}
	}
	return append(dst, '}'), nil
}

func appendValueList(dst []byte, values []Value) ([]byte, error) {
	if len(values) == 0 {
		return append(dst, '[', ']'), nil
	}
	dst = append(dst, '[')
	for i := range values {
		if i > 0 {
			dst = append(dst, ',')
		}
		var err error
		if dst, err = values[i].appendJSON(dst); err != nil {
			return nil, err
		}
	}
	return append(dst, ']'), nil
}

// MarshalJSONFast emits valid JSON without sorting object keys. Use it for
// non-canonical compatibility responses where stable byte order is unnecessary.
// It shares the same single-buffer append-down path as MarshalJSON.
func (o Object) MarshalJSONFast() ([]byte, error) {
	return o.appendJSONFast(make([]byte, 0, len(o)*24+2))
}

func (o Object) appendJSONFast(dst []byte) ([]byte, error) {
	if len(o) == 0 {
		return append(dst, '{', '}'), nil
	}
	dst = append(dst, '{')
	i := 0
	for key, value := range o {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = AppendJSONQuote(dst, key)
		dst = append(dst, ':')
		var err error
		if dst, err = value.appendJSONFast(dst); err != nil {
			return nil, err
		}
		i++
	}
	return append(dst, '}'), nil
}

func (v Value) appendJSONFast(dst []byte) ([]byte, error) {
	switch v.kind {
	case KindObject:
		return v.obj.appendJSONFast(dst)
	case KindList:
		return appendValueListFast(dst, v.list)
	default:
		return v.appendJSON(dst)
	}
}

func appendValueListFast(dst []byte, values []Value) ([]byte, error) {
	if len(values) == 0 {
		return append(dst, '[', ']'), nil
	}
	dst = append(dst, '[')
	for i := range values {
		if i > 0 {
			dst = append(dst, ',')
		}
		var err error
		if dst, err = values[i].appendJSONFast(dst); err != nil {
			return nil, err
		}
	}
	return append(dst, ']'), nil
}

// MarshalJSONWithArena emits canonical JSON using a scratch arena.
// When arena is nil or full, it falls back to standard MarshalJSON.
func (v Value) MarshalJSONWithArena(arena *scratch.Arena) ([]byte, error) {
	if arena == nil {
		return v.MarshalJSON()
	}
	buf, err := arena.AllocBytes(0, v.capEstimate())
	if err != nil {
		return v.MarshalJSON()
	}
	return v.appendJSONWithArena(buf, arena)
}

// MarshalJSONFast emits non-canonical JSON without sorting keys.
func (v Value) MarshalJSONFast() ([]byte, error) {
	return v.appendJSONFast(make([]byte, 0, v.capEstimate()))
}

// MarshalJSONFastWithArena emits non-canonical JSON using a scratch arena.
// When arena is nil or full, it falls back to standard MarshalJSONFast.
func (v Value) MarshalJSONFastWithArena(arena *scratch.Arena) ([]byte, error) {
	if arena == nil {
		return v.MarshalJSONFast()
	}
	buf, err := arena.AllocBytes(0, v.capEstimate())
	if err != nil {
		return v.MarshalJSONFast()
	}
	return v.appendJSONFast(buf)
}

func (v Value) capEstimate() int {
	switch v.kind {
	case KindObject:
		return max(len(v.obj)*32+64, 256)
	case KindList:
		return max(len(v.list)*24+32, 128)
	case KindString:
		return max(len(v.str)+16, 64)
	case KindBytes:
		return max(len(v.bytes)*2+16, 64)
	default:
		return 64
	}
}

// MarshalJSONWithArena emits canonical JSON with sorted keys using a scratch arena.
// When arena is nil or full, it falls back to standard MarshalJSON.
func (o Object) MarshalJSONWithArena(arena *scratch.Arena) ([]byte, error) {
	if arena == nil {
		return o.MarshalJSON()
	}
	capEstimate := max(len(o)*32+64, 256)
	buf, err := arena.AllocBytes(0, capEstimate)
	if err != nil {
		return o.MarshalJSON()
	}
	return o.appendJSONWithArena(buf, arena)
}

// MarshalJSONFastWithArena emits valid JSON without sorting object keys.
// When arena is nil or full, it falls back to standard MarshalJSONFast.
func (o Object) MarshalJSONFastWithArena(arena *scratch.Arena) ([]byte, error) {
	if arena == nil {
		return o.MarshalJSONFast()
	}
	capEstimate := max(len(o)*32+64, 256)
	buf, err := arena.AllocBytes(0, capEstimate)
	if err != nil {
		return o.MarshalJSONFast()
	}
	return o.appendJSONFast(buf)
}

func (o Object) appendJSONWithArena(dst []byte, arena *scratch.Arena) ([]byte, error) {
	if len(o) == 0 {
		return append(dst, '{', '}'), nil
	}
	dst = append(dst, '{')
	// Keys hold Go pointers, so they use a stack buffer, not the arena.
	var stack [16]string
	keys := o.sortedKeysInto(stack[:0])
	for i, key := range keys {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = AppendJSONQuote(dst, key)
		dst = append(dst, ':')
		var err error
		if dst, err = o[key].appendJSONWithArena(dst, arena); err != nil {
			return nil, err
		}
	}
	return append(dst, '}'), nil
}

// sortedKeysInto appends the sorted keys to dst. A stack-backed dst keeps small
// objects allocation-free. A []string must not live in an arena (see scratch.ErrPointerType).
func (o Object) sortedKeysInto(dst []string) []string {
	for key := range o {
		dst = append(dst, key)
	}
	sort.Strings(dst)
	return dst
}

func (v Value) appendJSONWithArena(dst []byte, arena *scratch.Arena) ([]byte, error) {
	switch v.kind {
	case KindList:
		return appendValueListWithArena(dst, v.list, arena)
	case KindObject:
		return v.obj.appendJSONWithArena(dst, arena)
	default:
		return v.appendJSON(dst)
	}
}

func appendValueListWithArena(dst []byte, values []Value, arena *scratch.Arena) ([]byte, error) {
	if len(values) == 0 {
		return append(dst, '[', ']'), nil
	}
	dst = append(dst, '[')
	for i := range values {
		if i > 0 {
			dst = append(dst, ',')
		}
		var err error
		if dst, err = values[i].appendJSONWithArena(dst, arena); err != nil {
			return nil, err
		}
	}
	return append(dst, ']'), nil
}

// UnmarshalJSON parses one JSON value into v.
func (v *Value) UnmarshalJSON(data []byte) error {
	parsed, err := decodeValueBytes(data)
	if err != nil {
		return err
	}
	*v = parsed
	return nil
}

// UnmarshalJSON parses a JSON object into o. Empty input or null gives an empty Object.
// Any other non-object JSON is an error.
func (o *Object) UnmarshalJSON(data []byte) error {
	trimmed := TrimJSONSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*o = Object{}
		return nil
	}
	parsed, err := decodeObjectBytes(trimmed)
	if err != nil {
		return err
	}
	*o = parsed
	return nil
}

// ObjectFromJSON parses a JSON object, with the rules of Object.UnmarshalJSON.
func ObjectFromJSON(data []byte) (Object, error) {
	var out Object
	if err := out.UnmarshalJSON(data); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeValueBytes(data []byte) (Value, error) {
	trimmed := TrimJSONSpace(data)
	if len(trimmed) == 0 {
		return Null(), io.EOF
	}
	parser := jsonParser{data: trimmed}
	value, err := parser.parseValue()
	if err != nil {
		return Null(), err
	}
	parser.skipSpace()
	if parser.pos != len(parser.data) {
		return Null(), errors.New("extension JSON contains trailing data")
	}
	return value, nil
}

func decodeObjectBytes(data []byte) (Object, error) {
	parser := jsonParser{data: TrimJSONSpace(data)}
	out, err := parser.parseObject()
	if err != nil {
		return nil, err
	}
	parser.skipSpace()
	if parser.pos != len(parser.data) {
		return nil, errors.New("extension JSON contains trailing data")
	}
	return out, nil
}

// ForEachObjectField decodes a JSON object and invokes fn for each key and Value.
// It avoids allocating intermediate map buckets or slice containers.
func ForEachObjectField(data []byte, fn func(key string, val Value) error) error {
	trimmed := TrimJSONSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty JSON data")
	}
	parser := jsonParser{data: trimmed}
	parser.skipSpace()
	if !parser.consumeByte('{') {
		return errors.New("JSON data must be an object")
	}
	parser.depth = 1 // the top-level object counts as one level
	parser.skipSpace()
	if parser.consumeByte('}') {
		parser.skipSpace()
		if parser.pos != len(parser.data) {
			return errors.New("extension JSON contains trailing data")
		}
		return nil
	}
	for {
		key, err := parser.parseString()
		if err != nil {
			return err
		}
		parser.skipSpace()
		if !parser.consumeByte(':') {
			return errors.New("extension object key must be followed by ':'")
		}
		value, err := parser.parseValue()
		if err != nil {
			return err
		}
		if err := fn(key, value); err != nil {
			return err
		}
		parser.skipSpace()
		if parser.consumeByte('}') {
			break
		}
		if !parser.consumeByte(',') {
			return errors.New("extension object fields must be separated by ','")
		}
	}
	parser.skipSpace()
	if parser.pos != len(parser.data) {
		return errors.New("extension JSON contains trailing data")
	}
	return nil
}

// maxParseDepth bounds object and list nesting. It matches the encoding/json limit.
// WARNING: the parser is recursive. Without this bound, deep input overflows the stack.
// A Go stack overflow is fatal and cannot be recovered.
const maxParseDepth = 10000

// ErrUnsupportedFloat reports a NaN or infinite float, which JSON cannot encode.
var ErrUnsupportedFloat = errors.New("extension JSON: unsupported float value")

var (
	errJSONTooDeep     = errors.New("extension JSON exceeds maximum nesting depth")
	errJSONControlChar = errors.New("extension JSON string contains control character")
)

type jsonParser struct {
	data  []byte
	pos   int
	depth int
}

// enter records one nesting level and fails past maxParseDepth.
func (p *jsonParser) enter() error {
	p.depth++
	if p.depth > maxParseDepth {
		return errJSONTooDeep
	}
	return nil
}

func (p *jsonParser) parseValue() (Value, error) {
	p.skipSpace()
	if p.pos >= len(p.data) {
		return Null(), io.EOF
	}
	switch p.data[p.pos] {
	case 'n':
		if p.consumeLiteral("null") {
			return Null(), nil
		}
	case 't':
		if p.consumeLiteral("true") {
			return Bool(true), nil
		}
	case 'f':
		if p.consumeLiteral("false") {
			return Bool(false), nil
		}
	case '"':
		text, err := p.parseString()
		if err != nil {
			return Null(), err
		}
		return String(text), nil
	case '{':
		obj, err := p.parseObject()
		if err != nil {
			return Null(), err
		}
		return Value{kind: KindObject, obj: obj}, nil
	case '[':
		list, err := p.parseList()
		if err != nil {
			return Null(), err
		}
		return Value{kind: KindList, list: list}, nil
	default:
		number, err := p.parseNumber()
		if err != nil {
			return Null(), err
		}
		return valueFromJSONNumber(json.Number(number))
	}
	return Null(), fmt.Errorf("invalid JSON value at byte %d", p.pos)
}

func (p *jsonParser) parseObject() (Object, error) {
	p.skipSpace()
	if !p.consumeByte('{') {
		return nil, errors.New("extension object must be a json object")
	}
	if err := p.enter(); err != nil {
		return nil, err
	}
	// An error ends the whole parse, so only success paths restore the depth.
	out := Object{}
	p.skipSpace()
	if p.consumeByte('}') {
		p.depth--
		return out, nil
	}
	for {
		key, err := p.parseString()
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if !p.consumeByte(':') {
			return nil, errors.New("extension object key must be followed by ':'")
		}
		value, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out[key] = value
		p.skipSpace()
		if p.consumeByte('}') {
			p.depth--
			return out, nil
		}
		if !p.consumeByte(',') {
			return nil, errors.New("extension object entries must be separated by ','")
		}
		p.skipSpace()
	}
}

func (p *jsonParser) parseList() ([]Value, error) {
	p.skipSpace()
	if !p.consumeByte('[') {
		return nil, errors.New("extension list must be a json array")
	}
	if err := p.enter(); err != nil {
		return nil, err
	}
	// An error ends the whole parse, so only success paths restore the depth.
	out := []Value{}
	p.skipSpace()
	if p.consumeByte(']') {
		p.depth--
		return out, nil
	}
	for {
		value, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		out = append(out, value)
		p.skipSpace()
		if p.consumeByte(']') {
			p.depth--
			return out, nil
		}
		if !p.consumeByte(',') {
			return nil, errors.New("extension list entries must be separated by ','")
		}
		p.skipSpace()
	}
}

// parseString reads a JSON string. Strings without escapes take a copy-once path.
func (p *jsonParser) parseString() (string, error) {
	p.skipSpace()
	if p.pos >= len(p.data) || p.data[p.pos] != '"' {
		return "", errors.New("extension JSON string must start with quote")
	}
	p.pos++ // consume '"'
	start := p.pos
	for p.pos < len(p.data) {
		ch := p.data[p.pos]
		switch {
		case ch == '"':
			text := string(p.data[start:p.pos])
			p.pos++ // consume '"'
			return text, nil
		case ch == '\\':
			return p.parseEscapedString(start)
		case ch < 0x20:
			return "", errJSONControlChar
		}
		p.pos++
	}
	return "", io.ErrUnexpectedEOF
}

// parseEscapedString finishes a string after its first backslash.
// It accepts only the RFC 8259 escapes. Go-only escapes such as \x41 are errors.
func (p *jsonParser) parseEscapedString(start int) (string, error) {
	buf := make([]byte, 0, p.pos-start+16)
	buf = append(buf, p.data[start:p.pos]...)
	for p.pos < len(p.data) {
		ch := p.data[p.pos]
		switch {
		case ch == '"':
			p.pos++ // consume '"'
			return string(buf), nil
		case ch < 0x20:
			return "", errJSONControlChar
		case ch != '\\':
			buf = append(buf, ch)
			p.pos++
			continue
		}
		var err error
		if buf, err = p.appendEscape(buf); err != nil {
			return "", err
		}
	}
	return "", io.ErrUnexpectedEOF
}

// appendEscape decodes one escape sequence at p.pos and appends its UTF-8 bytes.
// A lone surrogate becomes U+FFFD, as encoding/json does.
func (p *jsonParser) appendEscape(buf []byte) ([]byte, error) {
	if p.pos+1 >= len(p.data) {
		return buf, io.ErrUnexpectedEOF
	}
	esc := p.data[p.pos+1]
	p.pos += 2
	switch esc {
	case '"', '\\', '/':
		return append(buf, esc), nil
	case 'b':
		return append(buf, '\b'), nil
	case 'f':
		return append(buf, '\f'), nil
	case 'n':
		return append(buf, '\n'), nil
	case 'r':
		return append(buf, '\r'), nil
	case 't':
		return append(buf, '\t'), nil
	case 'u':
		r, err := p.readHex4()
		if err != nil {
			return buf, err
		}
		if utf16.IsSurrogate(r) {
			r = p.readLowSurrogate(r)
		}
		return utf8.AppendRune(buf, r), nil
	}
	return buf, fmt.Errorf("extension JSON string has invalid escape at byte %d", p.pos-1)
}

// readLowSurrogate joins a high surrogate with a following \uXXXX low surrogate.
// When no valid pair follows, it consumes nothing and returns U+FFFD.
func (p *jsonParser) readLowSurrogate(high rune) rune {
	if p.pos+1 >= len(p.data) || p.data[p.pos] != '\\' || p.data[p.pos+1] != 'u' {
		return unicode.ReplacementChar
	}
	save := p.pos
	p.pos += 2
	low, err := p.readHex4()
	if err == nil {
		if joined := utf16.DecodeRune(high, low); joined != unicode.ReplacementChar {
			return joined
		}
	}
	p.pos = save
	return unicode.ReplacementChar
}

// readHex4 reads exactly four hex digits at p.pos.
func (p *jsonParser) readHex4() (rune, error) {
	if len(p.data)-p.pos < 4 {
		return 0, io.ErrUnexpectedEOF
	}
	var r rune
	for _, ch := range p.data[p.pos : p.pos+4] {
		var digit byte
		switch {
		case ch >= '0' && ch <= '9':
			digit = ch - '0'
		case ch >= 'a' && ch <= 'f':
			digit = ch - 'a' + 10
		case ch >= 'A' && ch <= 'F':
			digit = ch - 'A' + 10
		default:
			return 0, fmt.Errorf("extension JSON string has invalid \\u escape at byte %d", p.pos)
		}
		r = r<<4 | rune(digit)
	}
	p.pos += 4
	return r, nil
}

func (p *jsonParser) parseNumber() (string, error) {
	start := p.pos
	if p.pos < len(p.data) && p.data[p.pos] == '-' {
		p.pos++
	}
	if p.pos >= len(p.data) {
		return "", io.ErrUnexpectedEOF
	}
	if p.data[p.pos] == '0' {
		p.pos++
	} else if isDigitOneToNine(p.data[p.pos]) {
		for p.pos < len(p.data) && isDigit(p.data[p.pos]) {
			p.pos++
		}
	} else {
		return "", errors.New("extension JSON number has invalid integer part")
	}
	if p.pos < len(p.data) && p.data[p.pos] == '.' {
		p.pos++
		fracStart := p.pos
		for p.pos < len(p.data) && isDigit(p.data[p.pos]) {
			p.pos++
		}
		if p.pos == fracStart {
			return "", errors.New("extension JSON number has invalid fraction")
		}
	}
	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.data) && (p.data[p.pos] == '+' || p.data[p.pos] == '-') {
			p.pos++
		}
		expStart := p.pos
		for p.pos < len(p.data) && isDigit(p.data[p.pos]) {
			p.pos++
		}
		if p.pos == expStart {
			return "", errors.New("extension JSON number has invalid exponent")
		}
	}
	return string(p.data[start:p.pos]), nil
}

func (p *jsonParser) skipSpace() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\n', '\r', '\t':
			p.pos++
		default:
			return
		}
	}
}

func (p *jsonParser) consumeByte(ch byte) bool {
	if p.pos >= len(p.data) || p.data[p.pos] != ch {
		return false
	}
	p.pos++
	return true
}

func (p *jsonParser) consumeLiteral(literal string) bool {
	if len(p.data)-p.pos < len(literal) || string(p.data[p.pos:p.pos+len(literal)]) != literal {
		return false
	}
	p.pos += len(literal)
	return true
}

func isDigit(ch byte) bool {
	return ch >= '0' && ch <= '9'
}

func isDigitOneToNine(ch byte) bool {
	return ch >= '1' && ch <= '9'
}

func valueFromJSONNumber(number json.Number) (Value, error) {
	if i, err := number.Int64(); err == nil {
		return Int(i), nil
	}
	f, err := number.Float64()
	if err != nil {
		return Null(), err
	}
	return Float(f), nil
}

func fromJSONAnySlice(typed []any) (Value, error) {
	out := make([]Value, 0, len(typed))
	for _, item := range typed {
		value, err := FromJSON(item)
		if err != nil {
			return Null(), err
		}
		out = append(out, value)
	}
	return listValueOwned(out), nil
}

func fromJSONStringSlice(typed []string) Value {
	out := make([]Value, 0, len(typed))
	for _, item := range typed {
		out = append(out, String(item))
	}
	return listValueOwned(out)
}

func fromJSONIntSlice(typed []int) Value {
	out := make([]Value, 0, len(typed))
	for _, item := range typed {
		out = append(out, Int(int64(item)))
	}
	return listValueOwned(out)
}

func fromJSONInt64Slice(typed []int64) Value {
	out := make([]Value, 0, len(typed))
	for _, item := range typed {
		out = append(out, Int(item))
	}
	return listValueOwned(out)
}

func fromJSONUint64Slice(typed []uint64) Value {
	out := make([]Value, 0, len(typed))
	for _, item := range typed {
		out = append(out, Uint(item))
	}
	return listValueOwned(out)
}

func fromJSONFloat64Slice(typed []float64) Value {
	out := make([]Value, 0, len(typed))
	for _, item := range typed {
		out = append(out, Float(item))
	}
	return listValueOwned(out)
}

func fromJSONBoolSlice(typed []bool) Value {
	out := make([]Value, 0, len(typed))
	for _, item := range typed {
		out = append(out, Bool(item))
	}
	return listValueOwned(out)
}

func fromJSONAnyMap(typed map[string]any) (Value, error) {
	out := make(Object, len(typed))
	for key, item := range typed {
		value, err := FromJSON(item)
		if err != nil {
			return Null(), err
		}
		out[key] = value
	}
	return objectValueOwned(out), nil
}

func fromJSONStringMap(typed map[string]string) Value {
	out := make(Object, len(typed))
	for key, item := range typed {
		out[key] = String(item)
	}
	return objectValueOwned(out)
}

func fromJSONValueMap(typed map[string]Value) Value {
	out := make(Object, len(typed))
	for key, item := range typed {
		out[key] = item.Clone()
	}
	return ObjectValue(out)
}

// FromJSON converts a Go value to a Value. It accepts what encoding/json produces,
// the Go numeric and slice types, Value, Object, and time.Time as RFC 3339 text.
// Other types go through reflection. A type that has no JSON form is an error.
func FromJSON(raw any) (Value, error) {
	switch typed := raw.(type) {
	case nil:
		return Null(), nil
	case Value:
		return typed.Clone(), nil
	case Object:
		return ObjectValue(typed), nil
	case time.Time:
		if typed.IsZero() {
			return String(""), nil
		}
		return String(typed.UTC().Format(time.RFC3339Nano)), nil
	case string:
		return String(typed), nil
	case bool:
		return Bool(typed), nil
	case json.Number:
		if i, err := typed.Int64(); err == nil {
			return Int(i), nil
		}
		f, err := typed.Float64()
		if err != nil {
			return Null(), err
		}
		return Float(f), nil
	case float64:
		return Float(typed), nil
	case float32:
		return Float(float64(typed)), nil
	case int:
		return Int(int64(typed)), nil
	case int8:
		return Int(int64(typed)), nil
	case int16:
		return Int(int64(typed)), nil
	case int32:
		return Int(int64(typed)), nil
	case int64:
		return Int(typed), nil
	case uint:
		return Uint(uint64(typed)), nil
	case uint8:
		return Uint(uint64(typed)), nil
	case uint16:
		return Uint(uint64(typed)), nil
	case uint32:
		return Uint(uint64(typed)), nil
	case uint64:
		return Uint(typed), nil
	case []byte:
		return Bytes(typed), nil
	case []Value:
		return List(typed), nil
	case []any:
		return fromJSONAnySlice(typed)
	case []string:
		return fromJSONStringSlice(typed), nil
	case []int:
		return fromJSONIntSlice(typed), nil
	case []int64:
		return fromJSONInt64Slice(typed), nil
	case []uint64:
		return fromJSONUint64Slice(typed), nil
	case []float64:
		return fromJSONFloat64Slice(typed), nil
	case []bool:
		return fromJSONBoolSlice(typed), nil
	case map[string]any:
		return fromJSONAnyMap(typed)
	case map[string]string:
		return fromJSONStringMap(typed), nil
	case map[string]Value:
		return fromJSONValueMap(typed), nil
	default:
		return valueFromReflect(reflect.ValueOf(raw))
	}
}

func valueFromReflect(raw reflect.Value) (Value, error) {
	if !raw.IsValid() {
		return Null(), nil
	}
	if raw.Type() == reflect.TypeFor[time.Time]() {
		t := raw.Interface().(time.Time)
		if t.IsZero() {
			return String(""), nil
		}
		return String(t.UTC().Format(time.RFC3339Nano)), nil
	}
	switch raw.Kind() {
	case reflect.Pointer, reflect.Interface:
		if raw.IsNil() {
			return Null(), nil
		}
		return valueFromReflect(raw.Elem())
	case reflect.String:
		return String(raw.String()), nil
	case reflect.Bool:
		return Bool(raw.Bool()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return Int(raw.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return Uint(raw.Uint()), nil
	case reflect.Float32, reflect.Float64:
		return Float(raw.Convert(reflect.TypeFor[float64]()).Float()), nil
	case reflect.Slice:
		if raw.Type().Elem().Kind() == reflect.Uint8 {
			return Bytes(raw.Bytes()), nil
		}
		fallthrough
	case reflect.Array:
		out := make([]Value, 0, raw.Len())
		for i := 0; i < raw.Len(); i++ {
			value, err := valueFromReflect(raw.Index(i))
			if err != nil {
				return Null(), err
			}
			out = append(out, value)
		}
		return listValueOwned(out), nil
	case reflect.Map:
		if raw.Type().Key().Kind() != reflect.String {
			return Null(), fmt.Errorf("unsupported extension map key type %s", raw.Type().Key())
		}
		out := make(Object, raw.Len())
		for _, key := range raw.MapKeys() {
			value, err := valueFromReflect(raw.MapIndex(key))
			if err != nil {
				return Null(), err
			}
			out[key.String()] = value
		}
		return objectValueOwned(out), nil
	case reflect.Struct:
		t := raw.Type()
		out := make(Object, t.NumField())
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if !field.IsExported() {
				continue
			}
			name := field.Name
			tag := field.Tag.Get("json")
			if tag != "" {
				parts := strings.Split(tag, ",")
				if parts[0] == "-" {
					continue
				}
				if parts[0] != "" {
					name = parts[0]
				}
			}
			value, err := valueFromReflect(raw.Field(i))
			if err != nil {
				return Null(), err
			}
			out[name] = value
		}
		return objectValueOwned(out), nil
	default:
		return Null(), fmt.Errorf("unsupported extension JSON value %s", raw.Type())
	}
}

// Keys returns the keys of o in sorted order.
func (o Object) Keys() []string {
	keys := make([]string, 0, len(o))
	for key := range o {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// GetString returns the string at key. ok is false when the key is absent or not a string.
func (o Object) GetString(key string) (string, bool) {
	value, ok := o[key]
	if !ok {
		return "", false
	}
	return value.StringValue()
}

// GetBool returns the bool at key. ok is false when the key is absent or not a bool.
func (o Object) GetBool(key string) (bool, bool) {
	value, ok := o[key]
	if !ok {
		return false, false
	}
	return value.BoolValue()
}

// GetInt returns the int64 at key. ok is false when the key is absent or not KindInt.
func (o Object) GetInt(key string) (int64, bool) {
	value, ok := o[key]
	if !ok {
		return 0, false
	}
	return value.IntValue()
}

// GetUint returns the uint64 at key. ok is false when the key is absent or not KindUint.
func (o Object) GetUint(key string) (uint64, bool) {
	value, ok := o[key]
	if !ok {
		return 0, false
	}
	return value.UintValue()
}

// GetFloat returns the float64 at key. ok is false when the key is absent or not KindFloat.
func (o Object) GetFloat(key string) (float64, bool) {
	value, ok := o[key]
	if !ok {
		return 0, false
	}
	return value.FloatValue()
}

// GetBytes returns a copy of the bytes at key. ok is false when the key is absent or not bytes.
func (o Object) GetBytes(key string) ([]byte, bool) {
	value, ok := o[key]
	if !ok {
		return nil, false
	}
	return value.BytesValue()
}

// GetObject returns a deep copy of the object at key. ok is false when the key is absent or not an object.
// Use GetObjectView to read without the copy.
func (o Object) GetObject(key string) (Object, bool) {
	value, ok := o[key]
	if !ok {
		return nil, false
	}
	return value.ObjectValue()
}

// GetObjectView returns the object at key without a copy.
// CAUTION: Do not change the result unless you own o.
func (o Object) GetObjectView(key string) (Object, bool) {
	value, ok := o[key]
	if !ok {
		return nil, false
	}
	return value.ObjectView()
}

// GetList returns a copy of the list at key. ok is false when the key is absent or not a list.
func (o Object) GetList(key string) ([]Value, bool) {
	value, ok := o[key]
	if !ok {
		return nil, false
	}
	return value.ListValue()
}

// GetInterfaceMap returns the object at key as a map of plain Go values.
func (o Object) GetInterfaceMap(key string) (map[string]any, bool) {
	value, ok := o.GetObject(key)
	if !ok {
		return nil, false
	}
	return value.InterfaceMap(), true
}

// GetStringList returns the list at key as strings. ok is false when the key is absent,
// not a list, or holds an item that is not a string.
func (o Object) GetStringList(key string) ([]string, bool) {
	values, ok := o.GetList(key)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		item, ok := value.StringValue()
		if !ok {
			return nil, false
		}
		out = append(out, item)
	}
	return out, true
}

// Has reports whether o has key, whatever its value.
func (o Object) Has(key string) bool {
	_, ok := o[key]
	return ok
}

// RequireString returns the string at key, or an error when it is absent or not a string.
func (o Object) RequireString(key string) (string, error) {
	value, ok := o.GetString(key)
	if !ok {
		return "", fmt.Errorf("extension field %q must be a string", key)
	}
	return value, nil
}

// ValidateKeys returns an error for the first key of o that is not in allowed.
// A nil allowed set is an error. Use it to refuse unknown fields at a boundary.
func (o Object) ValidateKeys(allowed map[string]struct{}) error {
	if allowed == nil {
		return errors.New("allowed keys are required")
	}
	for key := range o {
		if _, ok := allowed[key]; !ok {
			return fmt.Errorf("extension field %q is not allowed", key)
		}
	}
	return nil
}

// TrimJSONSpace removes only the four RFC 8259 whitespace bytes from both ends.
// bytes.TrimSpace also removes Unicode spaces such as \v and U+00A0, which JSON rejects.
func TrimJSONSpace(data []byte) []byte {
	start, end := 0, len(data)
	for start < end && isJSONSpace(data[start]) {
		start++
	}
	for end > start && isJSONSpace(data[end-1]) {
		end--
	}
	return data[start:end]
}

func isJSONSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

// AppendJSONQuote appends s as a quoted JSON string.
// It keeps the strconv.AppendQuote output wherever that output is valid JSON.
// Canonical bytes, and so drift hashes, stay stable for existing data.
// It changes only the Go-only escapes, which JSON parsers reject:
//   - \a, \v, \xNN, and DEL become \u00NN.
//   - Invalid UTF-8 bytes become \ufffd, as encoding/json does.
//   - \UNNNNNNNN becomes a UTF-16 surrogate pair.
func AppendJSONQuote(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c >= 0x20 && c < utf8.RuneSelf && c != '"' && c != '\\' && c != 0x7f {
			i++
			continue
		}
		dst = append(dst, s[start:i]...)
		if c < utf8.RuneSelf {
			dst = appendJSONEscapeASCII(dst, c)
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			dst = append(dst, `\ufffd`...)
		case strconv.IsPrint(r):
			dst = append(dst, s[i:i+size]...)
		case r < 0x10000:
			dst = appendJSONEscapeU4(dst, r)
		default:
			high, low := utf16.EncodeRune(r)
			dst = appendJSONEscapeU4(appendJSONEscapeU4(dst, high), low)
		}
		i += size
		start = i
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// appendJSONEscapeASCII escapes one ASCII byte that cannot appear raw.
func appendJSONEscapeASCII(dst []byte, c byte) []byte {
	switch c {
	case '"':
		return append(dst, `\"`...)
	case '\\':
		return append(dst, `\\`...)
	case '\b':
		return append(dst, `\b`...)
	case '\f':
		return append(dst, `\f`...)
	case '\n':
		return append(dst, `\n`...)
	case '\r':
		return append(dst, `\r`...)
	case '\t':
		return append(dst, `\t`...)
	}
	return appendJSONEscapeU4(dst, rune(c))
}

// appendJSONEscapeU4 appends \uNNNN with lowercase hex, as strconv does.
func appendJSONEscapeU4(dst []byte, r rune) []byte {
	const hex = "0123456789abcdef"
	return append(dst, '\\', 'u', hex[r>>12&0xf], hex[r>>8&0xf], hex[r>>4&0xf], hex[r&0xf])
}
