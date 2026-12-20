package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

// RecordValueKind is the type of a RecordValue.
type RecordValueKind byte

const (
	// RecordValueNull is a JSON null, and the zero kind.
	RecordValueNull RecordValueKind = iota
	// RecordValueString is a UTF-8 string.
	RecordValueString
	// RecordValueBool is a boolean, stored as "true" or "false".
	RecordValueBool
	// RecordValueInt is a signed integer in base 10.
	RecordValueInt
	// RecordValueUint is an unsigned integer in base 10.
	RecordValueUint
	// RecordValueFloat is a float in its shortest exact text form.
	RecordValueFloat
	// RecordValueRaw is raw JSON, for arrays, objects, and other types.
	RecordValueRaw
)

// RecordValue is one typed field value. Scalars keep their text form in Text, so equality is exact.
// Raw holds JSON for arrays, objects, and other values.
type RecordValue struct {
	Kind RecordValueKind
	Text string
	Raw  []byte
}

// RecordField is one named value of a record.
type RecordField struct {
	Name  string
	Value RecordValue
}

// RecordData is the field list of a record. Normalize sorts it by name and keeps one field per name.
type RecordData []RecordField

// RecordFilter matches records whose Field equals Value.
type RecordFilter struct {
	Field string
	Value RecordValue
}

// RecordQuery selects records: every filter must match. A Limit of zero or less means no limit.
type RecordQuery struct {
	Filters []RecordFilter
	Limit   int
}

// StringValue returns a string value.
func StringValue(value string) RecordValue {
	return RecordValue{Kind: RecordValueString, Text: value}
}

// BoolValue returns a boolean value.
func BoolValue(value bool) RecordValue {
	if value {
		return RecordValue{Kind: RecordValueBool, Text: "true"}
	}
	return RecordValue{Kind: RecordValueBool, Text: "false"}
}

// IntValue returns a signed integer value.
func IntValue(value int64) RecordValue {
	return RecordValue{Kind: RecordValueInt, Text: strconv.FormatInt(value, 10)}
}

// UintValue returns an unsigned integer value.
func UintValue(value uint64) RecordValue {
	return RecordValue{Kind: RecordValueUint, Text: strconv.FormatUint(value, 10)}
}

// FloatValue returns a float value in the shortest exact text form.
func FloatValue(value float64) RecordValue {
	return RecordValue{Kind: RecordValueFloat, Text: strconv.FormatFloat(value, 'g', -1, 64)}
}

// RawValue returns raw JSON. Empty input gives a null value.
func RawValue(value []byte) RecordValue {
	trimmed := bytes.TrimSpace(value)
	if len(trimmed) == 0 {
		return RecordValue{Kind: RecordValueNull}
	}
	return RecordValue{Kind: RecordValueRaw, Raw: append([]byte(nil), trimmed...)}
}

// RecordValueFromAny converts a Go value. Strings, booleans, integers, and floats keep their kind.
// Other values are encoded as raw JSON. It reports false only when JSON encoding fails.
func RecordValueFromAny(value any) (RecordValue, bool) {
	switch typed := value.(type) {
	case nil:
		return RecordValue{Kind: RecordValueNull}, true
	case RecordValue:
		return typed.Clone(), true
	case string:
		return StringValue(typed), true
	case bool:
		return BoolValue(typed), true
	case int:
		return IntValue(int64(typed)), true
	case int8:
		return IntValue(int64(typed)), true
	case int16:
		return IntValue(int64(typed)), true
	case int32:
		return IntValue(int64(typed)), true
	case int64:
		return IntValue(typed), true
	case uint:
		return UintValue(uint64(typed)), true
	case uint8:
		return UintValue(uint64(typed)), true
	case uint16:
		return UintValue(uint64(typed)), true
	case uint32:
		return UintValue(uint64(typed)), true
	case uint64:
		return UintValue(typed), true
	case float32:
		return FloatValue(float64(typed)), true
	case float64:
		return FloatValue(typed), true
	case json.RawMessage:
		return RawValue(typed), true
	case []byte:
		return RawValue(typed), true
	default:
		raw, err := json.Marshal(typed)
		if err != nil {
			return RecordValue{}, false
		}
		return RawValue(raw), true
	}
}

// Clone returns a copy that shares no bytes with v.
func (v RecordValue) Clone() RecordValue {
	out := v
	if len(v.Raw) > 0 {
		out.Raw = append([]byte(nil), v.Raw...)
	}
	return out
}

// ScalarIndex returns a kind tag and a canonical text for a scalar value, for index keys.
// It reports false for null and raw values.
func (v RecordValue) ScalarIndex() (byte, string, bool) {
	switch v.Kind {
	case RecordValueString:
		return 's', v.Text, true
	case RecordValueBool:
		if strings.EqualFold(v.Text, "true") || v.Text == "1" {
			return 'b', "1", true
		}
		return 'b', "0", true
	case RecordValueInt:
		return 'i', strings.TrimSpace(v.Text), true
	case RecordValueUint:
		return 'u', strings.TrimSpace(v.Text), true
	case RecordValueFloat:
		return 'f', strings.TrimSpace(v.Text), true
	default:
		return 0, "", false
	}
}

// Equal reports whether two values have the same kind and the same value.
// Kinds never mix, so IntValue(1) does not equal FloatValue(1) or StringValue("1").
func (v RecordValue) Equal(other RecordValue) bool {
	ak, av, aok := v.ScalarIndex()
	bk, bv, bok := other.ScalarIndex()
	if aok && bok {
		return ak == bk && av == bv
	}
	if v.Kind != other.Kind {
		return false
	}
	if v.Kind == RecordValueRaw {
		return bytes.Equal(bytes.TrimSpace(v.Raw), bytes.TrimSpace(other.Raw))
	}
	return strings.TrimSpace(v.Text) == strings.TrimSpace(other.Text)
}

// MarshalJSON writes the value as its JSON type: string, number, boolean, null, or the raw JSON.
func (v RecordValue) MarshalJSON() ([]byte, error) {
	switch v.Kind {
	case RecordValueNull:
		return []byte("null"), nil
	case RecordValueString:
		return extension.AppendJSONQuote(nil, v.Text), nil
	case RecordValueBool:
		return []byte(strconv.FormatBool(strings.EqualFold(v.Text, "true") || v.Text == "1")), nil
	case RecordValueInt:
		if _, err := strconv.ParseInt(strings.TrimSpace(v.Text), 10, 64); err != nil {
			return nil, err
		}
		return []byte(strings.TrimSpace(v.Text)), nil
	case RecordValueUint:
		if _, err := strconv.ParseUint(strings.TrimSpace(v.Text), 10, 64); err != nil {
			return nil, err
		}
		return []byte(strings.TrimSpace(v.Text)), nil
	case RecordValueFloat:
		return marshalFloatText(v.Text)
	case RecordValueRaw:
		if len(bytes.TrimSpace(v.Raw)) == 0 {
			return []byte("null"), nil
		}
		return append([]byte(nil), bytes.TrimSpace(v.Raw)...), nil
	default:
		return nil, fmt.Errorf("unsupported record value kind %d", v.Kind)
	}
}

// UnmarshalJSON reads a JSON value and sets the matching kind. Arrays and objects become raw values.
func (v *RecordValue) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*v = RecordValue{Kind: RecordValueNull}
		return nil
	}
	switch trimmed[0] {
	case '"':
		text, err := strconv.Unquote(string(trimmed))
		if err != nil {
			return err
		}
		*v = StringValue(text)
	case 't', 'f':
		b, err := strconv.ParseBool(string(trimmed))
		if err != nil {
			return err
		}
		*v = BoolValue(b)
	case '{', '[':
		*v = RawValue(trimmed)
	default:
		text := string(trimmed)
		if strings.ContainsAny(text, ".eE") {
			*v = RecordValue{Kind: RecordValueFloat, Text: text}
		} else if strings.HasPrefix(text, "-") {
			*v = RecordValue{Kind: RecordValueInt, Text: text}
		} else {
			*v = RecordValue{Kind: RecordValueInt, Text: text}
		}
	}
	return nil
}

// RecordDataFromPairs builds normalized data. Fields with an empty name are dropped; the last duplicate wins.
func RecordDataFromPairs(pairs ...RecordField) RecordData {
	if len(pairs) == 0 {
		return nil
	}
	out := make(RecordData, 0, len(pairs))
	for _, field := range pairs {
		field.Name = strings.TrimSpace(field.Name)
		if field.Name == "" {
			continue
		}
		field.Value = field.Value.Clone()
		out = append(out, field)
	}
	return out.Normalize()
}

// Normalize returns a copy sorted by name, with blank names dropped and the last duplicate kept.
func (d RecordData) Normalize() RecordData {
	if len(d) == 0 {
		return nil
	}
	if d.isSortedUnique() {
		out := make(RecordData, len(d))
		for i, field := range d {
			field.Name = strings.TrimSpace(field.Name)
			field.Value = field.Value.Clone()
			out[i] = field
		}
		return out
	}
	out := make(RecordData, 0, len(d))
	seen := make(map[string]int, len(d))
	for _, field := range d {
		name := strings.TrimSpace(field.Name)
		if name == "" {
			continue
		}
		field.Name = name
		field.Value = field.Value.Clone()
		if idx, ok := seen[name]; ok {
			out[idx] = field
			continue
		}
		seen[name] = len(out)
		out = append(out, field)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// IsSortedUnique reports whether d is already normalized, so callers can skip Normalize.
func (d RecordData) IsSortedUnique() bool {
	previous := ""
	for _, field := range d {
		name := strings.TrimSpace(field.Name)
		if name == "" || name <= previous {
			return false
		}
		previous = name
	}
	return true
}

func (d RecordData) isSortedUnique() bool {
	return d.IsSortedUnique()
}

// Clone returns a deep copy.
func (d RecordData) Clone() RecordData {
	if len(d) == 0 {
		return nil
	}
	out := make(RecordData, len(d))
	for i, field := range d {
		out[i] = RecordField{Name: field.Name, Value: field.Value.Clone()}
	}
	return out
}

// Get returns the value of the field named name, and reports whether it exists.
func (d RecordData) Get(name string) (RecordValue, bool) {
	name = strings.TrimSpace(name)
	for _, field := range d {
		if field.Name == name {
			return field.Value, true
		}
	}
	return RecordValue{}, false
}

// With returns a normalized copy with name set to value. d is not changed.
func (d RecordData) With(name string, value RecordValue) RecordData {
	out := d.Clone()
	out = append(out, RecordField{Name: name, Value: value.Clone()})
	return out.Normalize()
}

// Merge returns a normalized copy of d with each field of patch set on it. Patch values win.
// A field in d that patch does not name is kept.
func (d RecordData) Merge(patch RecordData) RecordData {
	base := d.Normalize()
	overrides := patch.Normalize()
	if len(base) == 0 {
		return overrides
	}
	if len(overrides) == 0 {
		return base
	}
	out := make(RecordData, 0, len(base)+len(overrides))
	i, j := 0, 0
	for i < len(base) && j < len(overrides) {
		left := base[i]
		right := overrides[j]
		switch {
		case left.Name < right.Name:
			out = append(out, RecordField{Name: left.Name, Value: left.Value.Clone()})
			i++
		case left.Name > right.Name:
			out = append(out, RecordField{Name: right.Name, Value: right.Value.Clone()})
			j++
		default:
			out = append(out, RecordField{Name: right.Name, Value: right.Value.Clone()})
			i++
			j++
		}
	}
	for ; i < len(base); i++ {
		field := base[i]
		out = append(out, RecordField{Name: field.Name, Value: field.Value.Clone()})
	}
	for ; j < len(overrides); j++ {
		field := overrides[j]
		out = append(out, RecordField{Name: field.Name, Value: field.Value.Clone()})
	}
	return out
}

// Matches reports whether every filter matches a field of d. No filters match all data.
func (d RecordData) Matches(filters []RecordFilter) bool {
	for _, filter := range filters {
		actual, ok := d.Get(filter.Field)
		if !ok || !actual.Equal(filter.Value) {
			return false
		}
	}
	return true
}

// MarshalJSON writes the data as one JSON object in name order. Empty data is {}.
func (d RecordData) MarshalJSON() ([]byte, error) {
	if len(d) == 0 {
		return []byte("{}"), nil
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for i, field := range d.Normalize() {
		if i > 0 {
			b.WriteByte(',')
		}
		value, err := field.Value.MarshalJSON()
		if err != nil {
			return nil, err
		}
		b.Write(extension.AppendJSONQuote(nil, field.Name))
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// UnmarshalJSON reads one JSON object. Null gives nil data. Any other JSON type is an error.
func (d *RecordData) UnmarshalJSON(data []byte) error {
	trimmed := extension.TrimJSONSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*d = nil
		return nil
	}
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return errors.New("record data must be a json object")
	}
	fields := make(RecordData, 0, 8)
	isSorted := true
	var prevKey string
	err := extension.ForEachObjectField(trimmed, func(name string, payload extension.Value) error {
		value, err := recordValueFromExtension(payload)
		if err != nil {
			return err
		}
		if isSorted {
			// The fast path skips Normalize, so it must also see names Normalize
			// would change: empty names are dropped and padded names are trimmed.
			if (len(fields) > 0 && name <= prevKey) || name == "" || name != strings.TrimSpace(name) {
				isSorted = false
			}
			prevKey = name
		}
		fields = append(fields, RecordField{Name: name, Value: value})
		return nil
	})
	if err != nil {
		return err
	}
	if !isSorted {
		*d = fields.Normalize()
	} else {
		*d = fields
	}
	return nil
}

func recordValueFromExtension(value extension.Value) (RecordValue, error) {
	switch value.Kind() {
	case extension.KindNull:
		return RecordValue{Kind: RecordValueNull}, nil
	case extension.KindString:
		text, _ := value.StringValue()
		return StringValue(text), nil
	case extension.KindBool:
		b, _ := value.BoolValue()
		return BoolValue(b), nil
	case extension.KindInt:
		i, _ := value.IntValue()
		return IntValue(i), nil
	case extension.KindUint:
		u, _ := value.UintValue()
		return UintValue(u), nil
	case extension.KindFloat:
		f, _ := value.FloatValue()
		return FloatValue(f), nil
	default:
		raw, err := value.MarshalJSON()
		if err != nil {
			return RecordValue{}, err
		}
		return RawValue(raw), nil
	}
}

// Normalize sorts filters by field, drops blank fields, and keeps the last filter per field.
func (q RecordQuery) Normalize() RecordQuery {
	q.Filters = normalizeRecordFilters(q.Filters)
	return q
}

func normalizeRecordFilters(filters []RecordFilter) []RecordFilter {
	if len(filters) == 0 {
		return nil
	}
	if len(filters) == 1 {
		field := strings.TrimSpace(filters[0].Field)
		if field == "" {
			return nil
		}
		filter := RecordFilter{Field: field, Value: filters[0].Value.Clone()}
		return []RecordFilter{filter}
	}
	out := make([]RecordFilter, 0, len(filters))
	seen := make(map[string]int, len(filters))
	for _, filter := range filters {
		field := strings.TrimSpace(filter.Field)
		if field == "" {
			continue
		}
		filter.Field = field
		filter.Value = filter.Value.Clone()
		if idx, ok := seen[field]; ok {
			out[idx] = filter
			continue
		}
		seen[field] = len(out)
		out = append(out, filter)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Field < out[j].Field })
	return out
}

// marshalFloatText encodes float text as a JSON number.
// Valid JSON number text is kept as written, so canonical bytes do not change.
// Text that only strconv accepts, such as "+1" or "0x1p-2", is formatted again.
// NaN and infinite values are errors, because JSON cannot encode them.
func marshalFloatText(text string) ([]byte, error) {
	trimmed := strings.TrimSpace(text)
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return nil, err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("%w: %s", extension.ErrUnsupportedFloat, trimmed)
	}
	if json.Valid([]byte(trimmed)) {
		return []byte(trimmed), nil
	}
	return strconv.AppendFloat(nil, f, 'g', -1, 64), nil
}
