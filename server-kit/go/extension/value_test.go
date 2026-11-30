package extension

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"
)

func TestValueRoundTripPreservesIntegerShape(t *testing.T) {
	raw := []byte(`{"amount_minor":1200,"symbol":"OVS","active":true}`)
	var value Value
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("unmarshal extension value: %v", err)
	}

	obj, ok := value.ObjectValue()
	if !ok {
		t.Fatalf("expected object value")
	}
	amount, ok := obj["amount_minor"].IntValue()
	if !ok || amount != 1200 {
		t.Fatalf("amount_minor = %v, %v; want 1200, true", amount, ok)
	}
	symbol, ok := obj.GetString("symbol")
	if !ok || symbol != "OVS" {
		t.Fatalf("symbol = %q, %v; want OVS, true", symbol, ok)
	}
}

func TestObjectFromJSONDecodesNestedValuesWithoutAnyStaging(t *testing.T) {
	obj, err := ObjectFromJSON([]byte(`{"amount":1200,"ratio":1.25,"active":true,"tags":["a","b"],"nested":{"id":"n1"},"empty":null}`))
	if err != nil {
		t.Fatalf("ObjectFromJSON() error = %v", err)
	}
	if amount, ok := obj["amount"].IntValue(); !ok || amount != 1200 {
		t.Fatalf("amount = %d, %v; want 1200, true", amount, ok)
	}
	if ratio, ok := obj["ratio"].FloatValue(); !ok || ratio != 1.25 {
		t.Fatalf("ratio = %v, %v; want 1.25, true", ratio, ok)
	}
	if active, ok := obj["active"].BoolValue(); !ok || !active {
		t.Fatalf("active = %v, %v; want true, true", active, ok)
	}
	tags, ok := obj["tags"].ListValue()
	if !ok || len(tags) != 2 {
		t.Fatalf("tags len = %d, %v; want 2, true", len(tags), ok)
	}
	nested, ok := obj["nested"].ObjectValue()
	if !ok {
		t.Fatalf("expected nested object")
	}
	if id, ok := nested.GetString("id"); !ok || id != "n1" {
		t.Fatalf("nested.id = %q, %v; want n1, true", id, ok)
	}
	if obj["empty"].Kind() != KindNull {
		t.Fatalf("empty kind = %v; want null", obj["empty"].Kind())
	}
}

func TestObjectFromMapPreservesApplicationPayloadShapes(t *testing.T) {
	priority := int64(7)
	when := time.Date(2026, 5, 28, 21, 31, 28, 123, time.FixedZone("WAT", 3600))
	obj := ObjectFromMap(map[string]any{
		"metadata": map[string]any{
			"scope":    "docs",
			"priority": &priority,
		},
		"items": []map[string]any{
			{"id": "first", "active": true},
			{"id": "second", "score": float32(0.75)},
		},
		"created_at": when,
		"nil_ptr":    (*string)(nil),
		"blob":       []byte("ovasabi"),
	})

	metadata, ok := obj.GetObject("metadata")
	if !ok {
		t.Fatalf("expected metadata object, got %v", obj["metadata"].Kind())
	}
	if scope, ok := metadata.GetString("scope"); !ok || scope != "docs" {
		t.Fatalf("metadata.scope = %q, %v; want docs, true", scope, ok)
	}
	if got, ok := metadata.GetInt("priority"); !ok || got != 7 {
		t.Fatalf("metadata.priority = %d, %v; want 7, true", got, ok)
	}

	items, ok := obj.GetList("items")
	if !ok || len(items) != 2 {
		t.Fatalf("items len = %d, %v; want 2, true", len(items), ok)
	}
	first, ok := items[0].ObjectValue()
	if !ok {
		t.Fatalf("expected first item object")
	}
	if id, ok := first.GetString("id"); !ok || id != "first" {
		t.Fatalf("items[0].id = %q, %v; want first, true", id, ok)
	}

	if created, ok := obj.GetString("created_at"); !ok || created != "2026-05-28T20:31:28.000000123Z" {
		t.Fatalf("created_at = %q, %v; want UTC RFC3339Nano timestamp, true", created, ok)
	}
	if obj["nil_ptr"].Kind() != KindNull {
		t.Fatalf("nil_ptr kind = %v; want null", obj["nil_ptr"].Kind())
	}
	if blob, ok := obj.GetBytes("blob"); !ok || string(blob) != "ovasabi" {
		t.Fatalf("blob = %q, %v; want ovasabi, true", string(blob), ok)
	}
}

func TestInterfaceMapPreservesObjectListsAsMapSlices(t *testing.T) {
	obj := ObjectFromMap(map[string]any{
		"items": []map[string]any{
			{"id": "one"},
			{"id": "two"},
		},
	})

	items, ok := obj.InterfaceMap()["items"].([]map[string]any)
	if !ok || len(items) != 2 {
		t.Fatalf("items = %T len %d; want []map[string]any len 2", obj.InterfaceMap()["items"], len(items))
	}
	if items[0]["id"] != "one" || items[1]["id"] != "two" {
		t.Fatalf("items = %#v; want ids one/two", items)
	}
}

func TestObjectFromJSONRejectsNonObjectAndTrailingData(t *testing.T) {
	if _, err := ObjectFromJSON([]byte(`[1,2]`)); err == nil {
		t.Fatalf("expected non-object rejection")
	}
	if _, err := ObjectFromJSON([]byte(`{"ok":true} false`)); err == nil {
		t.Fatalf("expected trailing data rejection")
	}
}

func TestObjectCloneDoesNotShareNestedState(t *testing.T) {
	original := Object{
		"nested": ObjectValue(Object{"k": String("v")}),
	}
	clone := original.Clone()
	nested, ok := clone["nested"].ObjectValue()
	if !ok {
		t.Fatalf("expected nested object")
	}
	nested["k"] = String("changed")

	originalNested, ok := original["nested"].ObjectValue()
	if !ok {
		t.Fatalf("expected original nested object")
	}
	got, _ := originalNested.GetString("k")
	if got != "v" {
		t.Fatalf("original nested value changed to %q", got)
	}
}

func TestObjectValidateKeysRejectsUnknownExtensionField(t *testing.T) {
	obj := Object{"known": String("ok"), "unknown": Bool(true)}
	err := obj.ValidateKeys(map[string]struct{}{"known": {}})
	if err == nil {
		t.Fatalf("expected unknown field rejection")
	}
}
func TestMarshalPropagatesNestedInvalidKindErrors(t *testing.T) {
	bad := Value{kind: Kind(200)}
	if _, err := List([]Value{bad}).MarshalJSON(); err == nil {
		t.Fatal("list marshal should propagate element error")
	}
	if _, err := ObjectValue(Object{"k": bad}).MarshalJSON(); err == nil {
		t.Fatal("object marshal should propagate value error")
	}
	if _, err := (Object{"k": bad}).MarshalJSONFast(); err == nil {
		t.Fatal("fast object marshal should propagate value error")
	}
	if _, err := List([]Value{bad}).appendJSONFast(nil); err == nil {
		t.Fatal("fast list marshal should propagate element error")
	}
}

func TestParserRejectsErrorsInsideContainers(t *testing.T) {
	if _, err := ObjectFromJSON([]byte(`{"a":[}`)); err == nil {
		t.Fatal("invalid value inside list should error")
	}
	var v Value
	if err := v.UnmarshalJSON([]byte("@")); err == nil {
		t.Fatal("invalid leading byte should error")
	}
}

func TestParserAcceptsEmptyListAndExponentNumbers(t *testing.T) {
	o, err := ObjectFromJSON([]byte(`{"empty":[], "exp":1e3, "negfrac":-0.5}`))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if list, ok := o.GetList("empty"); !ok || len(list) != 0 {
		t.Fatalf("empty list = (%v,%v)", list, ok)
	}
	if o["exp"].Kind() != KindFloat {
		t.Fatalf("exponent kind = %d want KindFloat", o["exp"].Kind())
	}
	if f, ok := o.GetFloat("exp"); !ok || f != 1000 {
		t.Fatalf("exp = (%v,%v) want 1000", f, ok)
	}
	if f, ok := o.GetFloat("negfrac"); !ok || f != -0.5 {
		t.Fatalf("negfrac = (%v,%v)", f, ok)
	}
}

func TestObjectGettersReturnFalseForMissingKeys(t *testing.T) {
	o := Object{}
	if _, ok := o.GetUint("x"); ok {
		t.Fatal("GetUint missing")
	}
	if _, ok := o.GetBytes("x"); ok {
		t.Fatal("GetBytes missing")
	}
	if _, ok := o.GetObject("x"); ok {
		t.Fatal("GetObject missing")
	}
	if _, ok := o.GetList("x"); ok {
		t.Fatal("GetList missing")
	}
}

func TestEmptyObjectCloneAndInterfaceMap(t *testing.T) {
	if got := (Object{}).Clone(); len(got) != 0 {
		t.Fatalf("empty Clone = %v", got)
	}
	if got := (Object{}).InterfaceMap(); len(got) != 0 {
		t.Fatalf("empty InterfaceMap = %v", got)
	}
}

func TestObjectValueOwnedNormalisesNilToEmptyObject(t *testing.T) {
	v := objectValueOwned(nil)
	if v.Kind() != KindObject {
		t.Fatalf("kind = %d want KindObject", v.Kind())
	}
	got, ok := v.ObjectView()
	if !ok || got == nil || len(got) != 0 {
		t.Fatalf("ObjectView = (%v,%v) want (empty,true)", got, ok)
	}
}

func TestReflectionHandlesNilPointerFloatAndNamedSlice(t *testing.T) {
	var p *int
	if v, _ := FromJSON(p); v.Kind() != KindNull {
		t.Fatalf("nil pointer -> %d want KindNull", v.Kind())
	}
	v, _ := FromJSON(map[string]float64{"k": 1.5})
	obj, _ := v.ObjectView()
	if f, ok := obj.GetFloat("k"); !ok || f != 1.5 {
		t.Fatalf("reflected float = (%v,%v)", f, ok)
	}
	type ints []int
	if lv, _ := FromJSON(ints{1, 2}); lv.Kind() != KindList {
		t.Fatalf("named int slice -> %d want KindList", lv.Kind())
	}
}
func TestFromJSONConvertsScalarAndTimeTypes(t *testing.T) {
	if v, err := FromJSON(nil); err != nil || v.Kind() != KindNull {
		t.Fatalf("nil -> (%d,%v)", v.Kind(), err)
	}

	if v, _ := FromJSON(String("x")); func() bool { s, ok := v.StringValue(); return ok && s == "x" }() == false {
		t.Fatal("Value passthrough lost payload")
	}
	if v, _ := FromJSON(Object{"k": Int(1)}); v.Kind() != KindObject {
		t.Fatalf("Object -> %d want KindObject", v.Kind())
	}
	if v, _ := FromJSON(time.Time{}); func() bool { s, ok := v.StringValue(); return ok && s == "" }() == false {
		t.Fatal("zero time should map to empty string")
	}
	tm := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	if v, _ := FromJSON(tm); func() bool { s, _ := v.StringValue(); return s == tm.UTC().Format(time.RFC3339Nano) }() == false {
		t.Fatal("non-zero time should map to RFC3339Nano")
	}
	if v, _ := FromJSON("s"); v.Kind() != KindString {
		t.Fatalf("string -> %d", v.Kind())
	}
	if v, _ := FromJSON(true); v.Kind() != KindBool {
		t.Fatalf("bool -> %d", v.Kind())
	}
	if v, _ := FromJSON(json.Number("7")); func() bool { i, ok := v.IntValue(); return ok && i == 7 }() == false {
		t.Fatal("json.Number integer -> int")
	}
	if v, _ := FromJSON(json.Number("7.5")); func() bool { f, ok := v.FloatValue(); return ok && f == 7.5 }() == false {
		t.Fatal("json.Number float -> float")
	}
	if _, err := FromJSON(json.Number("not-a-number")); err == nil {
		t.Fatal("malformed json.Number should error")
	}
}

func TestFromJSONConvertsNumericWidths(t *testing.T) {
	ints := []any{float64(1), float32(1), int(1), int8(1), int16(1), int32(1), int64(1)}
	for _, in := range ints {
		v, err := FromJSON(in)
		if err != nil {
			t.Fatalf("%T -> error %v", in, err)
		}
		switch in.(type) {
		case float64, float32:
			if v.Kind() != KindFloat {
				t.Fatalf("%T -> %d want KindFloat", in, v.Kind())
			}
		default:
			if v.Kind() != KindInt {
				t.Fatalf("%T -> %d want KindInt", in, v.Kind())
			}
		}
	}
	uints := []any{uint(2), uint8(2), uint16(2), uint32(2), uint64(2)}
	for _, in := range uints {
		v, _ := FromJSON(in)
		if v.Kind() != KindUint {
			t.Fatalf("%T -> %d want KindUint", in, v.Kind())
		}
	}
}

func TestFromJSONConvertsSliceAndMapTypes(t *testing.T) {
	cases := []struct {
		name string
		in   any
		kind Kind
	}{
		{"[]byte", []byte("hi"), KindBytes},
		{"[]Value", []Value{Int(1)}, KindList},
		{"[]any", []any{1, "x"}, KindList},
		{"[]string", []string{"a"}, KindList},
		{"[]int", []int{1, 2}, KindList},
		{"[]int64", []int64{1}, KindList},
		{"[]uint64", []uint64{1}, KindList},
		{"[]float64", []float64{1.5}, KindList},
		{"[]bool", []bool{true}, KindList},
		{"map[string]any", map[string]any{"k": 1}, KindObject},
		{"map[string]string", map[string]string{"k": "v"}, KindObject},
		{"map[string]Value", map[string]Value{"k": Int(1)}, KindObject},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := FromJSON(tc.in)
			if err != nil {
				t.Fatalf("error: %v", err)
			}
			if v.Kind() != tc.kind {
				t.Fatalf("kind = %d want %d", v.Kind(), tc.kind)
			}
		})
	}

	if _, err := FromJSON([]any{make(chan int)}); err == nil {
		t.Fatal("unconvertible slice element should error")
	}
	if _, err := FromJSON(map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("unconvertible map value should error")
	}
}

type convStruct struct {
	Named   string `json:"renamed"`
	Skipped int    `json:"-"`
	Plain   bool
	hidden  int //nolint:unused // exercises the unexported-field skip branch
}

func TestFromJSONReflectionFallback(t *testing.T) {

	n := 5
	if v, _ := FromJSON(&n); func() bool { i, ok := v.IntValue(); return ok && i == 5 }() == false {
		t.Fatal("pointer not dereferenced to int")
	}

	if v, _ := FromJSON(map[string]int{"k": 1}); v.Kind() != KindObject {
		t.Fatalf("map[string]int -> %d want KindObject", v.Kind())
	}

	s := convStruct{Named: "n", Skipped: 9, Plain: true, hidden: 1}
	v, err := FromJSON(s)
	if err != nil {
		t.Fatalf("struct error: %v", err)
	}
	obj, ok := v.ObjectView()
	if !ok {
		t.Fatal("struct did not become object")
	}
	if got, ok := obj.GetString("renamed"); !ok || got != "n" {
		t.Fatalf("renamed = (%q,%v)", got, ok)
	}
	if obj.Has("Skipped") {
		t.Fatal(`json:"-" field should be skipped`)
	}
	if !obj.Has("Plain") {
		t.Fatal("exported field should be present")
	}
	if obj.Has("hidden") {
		t.Fatal("unexported field should be dropped")
	}

	if v, _ := FromJSON([2]int{1, 2}); v.Kind() != KindList {
		t.Fatalf("array -> %d want KindList", v.Kind())
	}
	// Named byte slice maps to bytes via reflection.
	type byteSlice []byte
	if v, _ := FromJSON(byteSlice("hi")); v.Kind() != KindBytes {
		t.Fatalf("named byte slice -> %d want KindBytes", v.Kind())
	}

	if _, err := FromJSON(make(chan int)); err == nil {
		t.Fatal("channel should error")
	}

	if _, err := FromJSON(map[int]int{1: 1}); err == nil {
		t.Fatal("non-string map key should error")
	}
}

func TestValueCloneCopiesBytesAndListIndependently(t *testing.T) {
	b := Bytes([]byte{1, 2})
	cb := b.Clone()
	if raw, _ := cb.BytesValue(); len(raw) != 2 {
		t.Fatalf("bytes clone lost data: %v", raw)
	}
	l := List([]Value{Int(1)})
	cl := l.Clone()
	got, _ := cl.ListValue()
	if len(got) != 1 {
		t.Fatalf("list clone lost data: %v", got)
	}
	if first, _ := got[0].IntValue(); first != 1 {
		t.Fatalf("list clone element = %d", first)
	}
}

func TestValueInterfaceCoversScalarKinds(t *testing.T) {
	if String("x").Interface() != "x" {
		t.Fatal("string Interface")
	}
	if Bool(true).Interface() != true {
		t.Fatal("bool Interface")
	}
	if Int(3).Interface() != int64(3) {
		t.Fatal("int Interface")
	}
	if Uint(4).Interface() != uint64(4) {
		t.Fatal("uint Interface")
	}
	if Float(1.5).Interface() != 1.5 {
		t.Fatal("float Interface")
	}

	if _, ok := List(nil).Interface().([]any); !ok {
		t.Fatalf("empty list Interface type = %T want []any", List(nil).Interface())
	}
}

func TestObjectGettersRejectWrongTypes(t *testing.T) {
	o := Object{"s": String("x")}
	if _, ok := o.GetInt("s"); ok {
		t.Fatal("GetInt on string returned ok")
	}
	if _, ok := o.GetBytes("s"); ok {
		t.Fatal("GetBytes on string returned ok")
	}
	if _, ok := o.GetObject("s"); ok {
		t.Fatal("GetObject on string returned ok")
	}
	if _, ok := o.GetList("s"); ok {
		t.Fatal("GetList on string returned ok")
	}
	if _, ok := o.GetInt("missing"); ok {
		t.Fatal("GetInt on missing returned ok")
	}
}

func TestValidateKeysRequiresAllowSetAndAcceptsKnownKeys(t *testing.T) {
	if err := (Object{"k": Int(1)}).ValidateKeys(nil); err == nil {
		t.Fatal("nil allow set should error")
	}
	if err := (Object{"k": Int(1)}).ValidateKeys(map[string]struct{}{"k": {}}); err != nil {
		t.Fatalf("known key rejected: %v", err)
	}
}

func TestValueUnmarshalJSONRejectsTrailingData(t *testing.T) {
	var v Value
	if err := v.UnmarshalJSON([]byte("1 2")); err == nil {
		t.Fatal("trailing data after scalar should error")
	}
}
func TestScalarConstructorsSetKindAndGateTypedAccessors(t *testing.T) {
	if got := Null().Kind(); got != KindNull {
		t.Fatalf("Null().Kind()=%d want KindNull", got)
	}
	if s, ok := String("hello").StringValue(); !ok || s != "hello" {
		t.Fatalf("String accessor = (%q,%v) want (hello,true)", s, ok)
	}
	if s, ok := String("").StringValue(); !ok || s != "" {
		t.Fatalf("empty String accessor = (%q,%v) want (\"\",true)", s, ok)
	}
	if b, ok := Bool(true).BoolValue(); !ok || !b {
		t.Fatalf("Bool accessor = (%v,%v) want (true,true)", b, ok)
	}

	if i, ok := Int(math.MinInt64).IntValue(); !ok || i != math.MinInt64 {
		t.Fatalf("Int(min) accessor = (%d,%v)", i, ok)
	}
	if i, ok := Int(math.MaxInt64).IntValue(); !ok || i != math.MaxInt64 {
		t.Fatalf("Int(max) accessor = (%d,%v)", i, ok)
	}
	if u, ok := Uint(math.MaxUint64).UintValue(); !ok || u != math.MaxUint64 {
		t.Fatalf("Uint(max) accessor = (%d,%v)", u, ok)
	}
	if f, ok := Float(-3.5).FloatValue(); !ok || f != -3.5 {
		t.Fatalf("Float accessor = (%v,%v)", f, ok)
	}
}

func TestTypedAccessorsRejectMismatchedKinds(t *testing.T) {
	s := String("x")
	if _, ok := s.IntValue(); ok {
		t.Fatal("StringValue returned int ok")
	}
	if _, ok := s.BoolValue(); ok {
		t.Fatal("StringValue returned bool ok")
	}
	if _, ok := s.BytesValue(); ok {
		t.Fatal("StringValue returned bytes ok")
	}
	if _, ok := s.ListValue(); ok {
		t.Fatal("StringValue returned list ok")
	}
	if _, ok := s.ObjectValue(); ok {
		t.Fatal("StringValue returned object ok")
	}
	if _, ok := s.ObjectView(); ok {
		t.Fatal("StringValue returned object view ok")
	}
	if _, ok := Float(1).IntValue(); ok {
		t.Fatal("FloatValue returned int ok")
	}
}

func TestBytesConstructorAndAccessorDoNotAliasCallerMemory(t *testing.T) {
	src := []byte{1, 2, 3}
	v := Bytes(src)
	src[0] = 9
	got, ok := v.BytesValue()
	if !ok || !reflect.DeepEqual(got, []byte{1, 2, 3}) {
		t.Fatalf("constructor aliased caller memory: got %v ok=%v", got, ok)
	}
	got[1] = 8
	again, _ := v.BytesValue()
	if !reflect.DeepEqual(again, []byte{1, 2, 3}) {
		t.Fatalf("accessor returned aliased slice: %v", again)
	}
	if bs, ok := Bytes(nil).BytesValue(); !ok || len(bs) != 0 {
		t.Fatalf("Bytes(nil) accessor = (%v,%v) want (empty,true)", bs, ok)
	}
}

func TestListConstructorCopiesAndAccessorReturnsCopy(t *testing.T) {
	src := []Value{Int(1), Int(2)}
	v := List(src)
	src[0] = Int(99)
	got, ok := v.ListValue()
	if !ok || len(got) != 2 {
		t.Fatalf("ListValue = (%v,%v)", got, ok)
	}
	if first, _ := got[0].IntValue(); first != 1 {
		t.Fatalf("constructor aliased caller list: first=%d", first)
	}
	got[0] = Int(7)
	again, _ := v.ListValue()
	if first, _ := again[0].IntValue(); first != 1 {
		t.Fatalf("accessor returned aliased list: first=%d", first)
	}
}

func TestObjectValueClonesWhileObjectViewShares(t *testing.T) {
	src := Object{"k": Int(1)}
	v := ObjectValue(src)
	src["k"] = Int(2)
	got, ok := v.ObjectValue()
	if !ok {
		t.Fatal("ObjectValue accessor not ok")
	}
	if iv, _ := got["k"].IntValue(); iv != 1 {
		t.Fatalf("constructor aliased caller object: k=%d", iv)
	}

	view, ok := v.ObjectView()
	if !ok {
		t.Fatal("ObjectView not ok")
	}
	view["k"] = Int(7)
	after, _ := v.ObjectValue()
	if iv, _ := after["k"].IntValue(); iv != 7 {
		t.Fatalf("ObjectView did not share internal object: k=%d", iv)
	}
}

func TestObjectViewOnNilObjectReturnsEmptyNonNil(t *testing.T) {
	v := Value{kind: KindObject}
	got, ok := v.ObjectView()
	if !ok || got == nil || len(got) != 0 {
		t.Fatalf("ObjectView(nil) = (%v,%v) want (empty,true)", got, ok)
	}
}

func TestValueCloneDeepCopiesContainersAndPassesScalars(t *testing.T) {
	orig := ObjectValue(Object{"k": Int(1)})
	clone := orig.Clone()
	view, _ := clone.ObjectView()
	view["k"] = Int(42)
	got, _ := orig.ObjectValue()
	if iv, _ := got["k"].IntValue(); iv != 1 {
		t.Fatalf("Clone shared nested object state: k=%d", iv)
	}
	scalar := Int(5).Clone()
	if scalar.Kind() != KindInt {
		t.Fatalf("scalar Clone kind=%d want KindInt", scalar.Kind())
	}
	if iv, _ := scalar.IntValue(); iv != 5 {
		t.Fatalf("scalar Clone value=%d want 5", iv)
	}
}

func TestValueMarshalJSONEmitsCanonicalScalarEncoding(t *testing.T) {
	cases := []struct {
		name string
		v    Value
		want string
	}{
		{"null", Null(), "null"},
		{"string with quote", String(`a"b`), `"a\"b"`},
		{"bool true", Bool(true), "true"},
		{"bool false", Bool(false), "false"},
		{"negative int", Int(-7), "-7"},
		{"uint", Uint(42), "42"},
		{"float", Float(1.5), "1.5"},
		{"bytes as base64", Bytes([]byte("hi")), `"aGk="`},
		{"empty list", List(nil), "[]"},
		{"scalar list", List([]Value{Int(1), String("x")}), `[1,"x"]`},
		{"object", ObjectValue(Object{"k": Bool(false)}), `{"k":false}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.v.MarshalJSON()
			if err != nil {
				t.Fatalf("MarshalJSON error: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("MarshalJSON = %s want %s", got, tc.want)
			}
		})
	}
}

func TestValueMarshalJSONRejectsUnknownKind(t *testing.T) {
	v := Value{kind: Kind(200)}
	if _, err := v.MarshalJSON(); err == nil {
		t.Fatal("expected error marshalling unknown kind")
	}
}

func TestObjectMarshalJSONSortsKeysAndEmptyIsBraces(t *testing.T) {
	o := Object{"b": Int(2), "a": Int(1), "c": Null()}
	got, err := o.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON error: %v", err)
	}
	if want := `{"a":1,"b":2,"c":null}`; string(got) != want {
		t.Fatalf("MarshalJSON = %s want %s", got, want)
	}
	if empty, _ := (Object{}).MarshalJSON(); string(empty) != "{}" {
		t.Fatalf("empty Object MarshalJSON = %s want {}", empty)
	}
}

func TestMarshalJSONFastProducesParseableEquivalentJSON(t *testing.T) {
	o := Object{
		"a":      Int(1),
		"nested": ObjectValue(Object{"n": Bool(true)}),
		"list":   List([]Value{String("x"), Int(2)}),
	}
	fast, err := o.MarshalJSONFast()
	if err != nil {
		t.Fatalf("MarshalJSONFast error: %v", err)
	}

	back, err := ObjectFromJSON(fast)
	if err != nil {
		t.Fatalf("re-parsing fast JSON failed: %v\njson=%s", err, fast)
	}
	if !reflect.DeepEqual(back, o) {
		t.Fatalf("fast round trip mismatch:\n got=%#v\nwant=%#v", back, o)
	}
	if empty, _ := (Object{}).MarshalJSONFast(); string(empty) != "{}" {
		t.Fatalf("empty fast = %s want {}", empty)
	}
}

func TestMarshalJSONWithArena_ParityAndZeroAllocations(t *testing.T) {
	o := Object{
		"id":     String("rec_12345"),
		"size":   Int(4096),
		"active": Bool(true),
		"score":  Float(0.95),
		"tags":   List([]Value{String("a"), String("b"), String("c")}),
		"meta": ObjectValue(Object{
			"locale": String("en-US"),
			"region": String("us-east-1"),
			"nested": ObjectValue(Object{"k": Int(7)}),
		}),
	}

	canonicalExpected, err := o.MarshalJSON()
	if err != nil {
		t.Fatalf("canonical error: %v", err)
	}

	arena := scratch.New(4096)

	// Parity check
	arenaGot, err := o.MarshalJSONWithArena(arena)
	if err != nil {
		t.Fatalf("arena error: %v", err)
	}
	if string(arenaGot) != string(canonicalExpected) {
		t.Fatalf("arena canonical mismatch:\n got=%s\nwant=%s", arenaGot, canonicalExpected)
	}

	// Nil arena fallback
	nilArenaGot, err := o.MarshalJSONWithArena(nil)
	if err != nil {
		t.Fatalf("nil arena error: %v", err)
	}
	if string(nilArenaGot) != string(canonicalExpected) {
		t.Fatalf("nil arena mismatch: got %s, want %s", nilArenaGot, canonicalExpected)
	}

	// Tiny arena fallback
	tinyArena := scratch.New(16)
	tinyGot, err := o.MarshalJSONWithArena(tinyArena)
	if err != nil {
		t.Fatalf("tiny arena error: %v", err)
	}
	if string(tinyGot) != string(canonicalExpected) {
		t.Fatalf("tiny arena fallback mismatch: got %s, want %s", tinyGot, canonicalExpected)
	}

	// Zero allocations check
	allocs := testing.AllocsPerRun(100, func() {
		arena.Reset()
		_, err := o.MarshalJSONWithArena(arena)
		if err != nil {
			t.Fatalf("MarshalJSONWithArena alloc run error: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs for MarshalJSONWithArena, got %f", allocs)
	}

	// Value.MarshalJSONWithArena parity & zero-alloc check
	val := ObjectValue(o)
	valCanonical, err := val.MarshalJSON()
	if err != nil {
		t.Fatalf("val canonical error: %v", err)
	}
	arena.Reset()
	valArenaGot, err := val.MarshalJSONWithArena(arena)
	if err != nil {
		t.Fatalf("val arena error: %v", err)
	}
	if string(valArenaGot) != string(valCanonical) {
		t.Fatalf("val arena mismatch: got %s, want %s", valArenaGot, valCanonical)
	}
	valNil, err := val.MarshalJSONWithArena(nil)
	if err != nil || string(valNil) != string(valCanonical) {
		t.Fatalf("val nil arena fallback failed")
	}

	valAllocs := testing.AllocsPerRun(100, func() {
		arena.Reset()
		_, err := val.MarshalJSONWithArena(arena)
		if err != nil {
			t.Fatalf("val alloc error: %v", err)
		}
	})
	if valAllocs != 0 {
		t.Fatalf("expected 0 allocs for Value.MarshalJSONWithArena, got %f", valAllocs)
	}

	// Test all value kinds with arena
	kinds := []Value{
		Null(),
		Bool(true),
		Bool(false),
		Int(42),
		Uint(100),
		Float(3.14),
		String("hello world"),
		Bytes([]byte("binary payload")),
		List([]Value{Int(1), String("two")}),
		List(nil),
		ObjectValue(Object{}),
	}
	for _, k := range kinds {
		exp, err := k.MarshalJSON()
		if err != nil {
			t.Fatalf("marshal error for kind %d: %v", k.Kind(), err)
		}
		arena.Reset()
		got, err := k.MarshalJSONWithArena(arena)
		if err != nil {
			t.Fatalf("arena marshal error for kind %d: %v", k.Kind(), err)
		}
		if string(got) != string(exp) {
			t.Fatalf("mismatch for kind %d: got %s, want %s", k.Kind(), got, exp)
		}

		// Fast arena
		gotFast, err := k.MarshalJSONFastWithArena(arena)
		if err != nil {
			t.Fatalf("arena fast marshal error for kind %d: %v", k.Kind(), err)
		}
		if len(gotFast) == 0 {
			t.Fatalf("empty fast got for kind %d", k.Kind())
		}
	}

	// Error propagation
	badVal := Value{kind: 99}
	if _, err := badVal.MarshalJSONWithArena(arena); err == nil {
		t.Fatalf("expected error for bad value kind")
	}
	badObj := Object{"bad": badVal}
	if _, err := badObj.MarshalJSONWithArena(arena); err == nil {
		t.Fatalf("expected error for object containing bad value")
	}
}

func TestMarshalJSONFastWithArena_ParityAndZeroAllocations(t *testing.T) {
	o := Object{
		"id":     String("rec_12345"),
		"size":   Int(4096),
		"active": Bool(true),
		"score":  Float(0.95),
		"tags":   List([]Value{String("a"), String("b"), String("c")}),
		"meta": ObjectValue(Object{
			"locale": String("en-US"),
			"region": String("us-east-1"),
			"nested": ObjectValue(Object{"k": Int(7)}),
		}),
	}

	arena := scratch.New(4096)

	fastArenaGot, err := o.MarshalJSONFastWithArena(arena)
	if err != nil {
		t.Fatalf("fast arena error: %v", err)
	}
	back, err := ObjectFromJSON(fastArenaGot)
	if err != nil {
		t.Fatalf("failed to decode fast arena JSON: %v", err)
	}
	if !reflect.DeepEqual(back, o) {
		t.Fatalf("fast arena round trip mismatch:\n got=%#v\nwant=%#v", back, o)
	}

	// Fallback tests
	nilGot, err := o.MarshalJSONFastWithArena(nil)
	if err != nil {
		t.Fatalf("nil fast arena error: %v", err)
	}
	if len(nilGot) == 0 {
		t.Fatalf("expected non-empty nil fast arena output")
	}

	tinyArena := scratch.New(16)
	tinyGot, err := o.MarshalJSONFastWithArena(tinyArena)
	if err != nil || len(tinyGot) == 0 {
		t.Fatalf("tiny arena fast fallback failed")
	}

	// Zero allocations check
	allocs := testing.AllocsPerRun(100, func() {
		arena.Reset()
		_, err := o.MarshalJSONFastWithArena(arena)
		if err != nil {
			t.Fatalf("fast arena alloc run error: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs for MarshalJSONFastWithArena, got %f", allocs)
	}

	// Value.MarshalJSONFastWithArena check
	val := ObjectValue(o)
	valFast, err := val.MarshalJSONFast()
	if err != nil || len(valFast) == 0 {
		t.Fatalf("Value.MarshalJSONFast failed: %v", err)
	}
	valFastNil, err := val.MarshalJSONFastWithArena(nil)
	if err != nil || len(valFastNil) == 0 {
		t.Fatalf("Value.MarshalJSONFastWithArena(nil) failed: %v", err)
	}
	valFastTiny, err := val.MarshalJSONFastWithArena(tinyArena)
	if err != nil || len(valFastTiny) == 0 {
		t.Fatalf("Value.MarshalJSONFastWithArena(tiny) failed: %v", err)
	}

	valAllocs := testing.AllocsPerRun(100, func() {
		arena.Reset()
		_, err := val.MarshalJSONFastWithArena(arena)
		if err != nil {
			t.Fatalf("Value.MarshalJSONFastWithArena alloc run error: %v", err)
		}
	})
	if valAllocs != 0 {
		t.Fatalf("expected 0 allocs for Value.MarshalJSONFastWithArena, got %f", valAllocs)
	}
}

func TestObjectFromJSONParsesAllScalarKindsAndNesting(t *testing.T) {

	src := []byte(`  { "s":"v" , "b":true, "n":null, "i":12, "f":1.25, "list":[1,2,3], "obj":{"x":-4} }  `)
	o, err := ObjectFromJSON(src)
	if err != nil {
		t.Fatalf("ObjectFromJSON error: %v", err)
	}
	if s, ok := o.GetString("s"); !ok || s != "v" {
		t.Fatalf("s = (%q,%v)", s, ok)
	}
	if b, ok := o.GetBool("b"); !ok || !b {
		t.Fatalf("b = (%v,%v)", b, ok)
	}
	if o["n"].Kind() != KindNull {
		t.Fatalf("n kind = %d want KindNull", o["n"].Kind())
	}
	if i, ok := o.GetInt("i"); !ok || i != 12 {
		t.Fatalf("i = (%d,%v)", i, ok)
	}
	if f, ok := o.GetFloat("f"); !ok || f != 1.25 {
		t.Fatalf("f = (%v,%v)", f, ok)
	}
	list, ok := o.GetList("list")
	if !ok || len(list) != 3 {
		t.Fatalf("list = (%v,%v)", list, ok)
	}
	if first, _ := list[0].IntValue(); first != 1 {
		t.Fatalf("list[0] = %d want 1", first)
	}
	obj, ok := o.GetObject("obj")
	if !ok {
		t.Fatal("obj missing")
	}
	if x, ok := obj.GetInt("x"); !ok || x != -4 {
		t.Fatalf("obj.x = (%d,%v)", x, ok)
	}
}

func TestObjectFromJSONNullOrBlankYieldsEmptyObject(t *testing.T) {
	for _, in := range []string{"null", "   ", "", "\t\n"} {
		o, err := ObjectFromJSON([]byte(in))
		if err != nil {
			t.Fatalf("ObjectFromJSON(%q) error: %v", in, err)
		}
		if len(o) != 0 {
			t.Fatalf("ObjectFromJSON(%q) = %v want empty", in, o)
		}
	}
}

func TestObjectFromJSONLargeIntegerBecomesFloat(t *testing.T) {

	o, err := ObjectFromJSON([]byte(`{"big": 99999999999999999999}`))
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if k := o["big"].Kind(); k != KindFloat {
		t.Fatalf("big kind = %d want KindFloat", k)
	}
}

func TestObjectFromJSONDecodesEscapedStrings(t *testing.T) {
	o, err := ObjectFromJSON([]byte(`{"k":"lineA\t\"q\""}`))
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	got, _ := o.GetString("k")
	if want := "lineA\t\"q\""; got != want {
		t.Fatalf("escaped string = %q want %q", got, want)
	}
}

func TestValueUnmarshalJSONParsesScalarAndReportsEmptyAsError(t *testing.T) {
	var v Value
	if err := v.UnmarshalJSON([]byte(" 42 ")); err != nil {
		t.Fatalf("UnmarshalJSON error: %v", err)
	}
	if i, ok := v.IntValue(); !ok || i != 42 {
		t.Fatalf("parsed value = (%d,%v) want (42,true)", i, ok)
	}
	var empty Value
	if err := empty.UnmarshalJSON([]byte("   ")); err == nil {
		t.Fatal("expected error on empty input")
	}
}

func TestObjectFromJSONRejectsMalformedInput(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"non-object top level", `[1,2]`},
		{"trailing data", `{"a":1} extra`},
		{"unterminated string", `{"a":"x`},
		{"control char in string", "{\"a\":\"\x01\"}"},
		{"missing colon", `{"a" 1}`},
		{"missing comma between entries", `{"a":1 "b":2}`},
		{"missing comma in list", `{"a":[1 2]}`},
		{"unterminated list", `{"a":[1`},
		{"bad integer with leading zero", `{"a":01}`},
		{"invalid fraction", `{"a":1.}`},
		{"invalid exponent", `{"a":1e}`},
		{"non-string key", `{1:2}`},
		{"missing value after key", `{"a":`},
		{"partial true literal", `{"a":tru}`},
		{"partial null literal", `{"a":nul}`},
		{"bare minus", `{"a":-}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ObjectFromJSON([]byte(tc.in)); err == nil {
				t.Fatalf("expected error for %q", tc.in)
			}
		})
	}
}

func TestObjectTypedGettersHandlePresentWrongTypeAndMissing(t *testing.T) {
	o := Object{
		"s":         String("x"),
		"b":         Bool(true),
		"u":         Uint(5),
		"f":         Float(2.5),
		"bytes":     Bytes([]byte{1}),
		"obj":       ObjectValue(Object{"k": Int(1)}),
		"list":      List([]Value{String("a"), String("b")}),
		"mixedlist": List([]Value{String("a"), Int(2)}),
	}

	if v, ok := o.GetBool("b"); !ok || !v {
		t.Fatalf("GetBool present = (%v,%v)", v, ok)
	}
	if _, ok := o.GetBool("s"); ok {
		t.Fatal("GetBool wrong type returned ok")
	}
	if _, ok := o.GetBool("missing"); ok {
		t.Fatal("GetBool missing returned ok")
	}
	if v, ok := o.GetUint("u"); !ok || v != 5 {
		t.Fatalf("GetUint = (%d,%v)", v, ok)
	}
	if _, ok := o.GetUint("s"); ok {
		t.Fatal("GetUint wrong type returned ok")
	}
	if v, ok := o.GetFloat("f"); !ok || v != 2.5 {
		t.Fatalf("GetFloat = (%v,%v)", v, ok)
	}
	if _, ok := o.GetFloat("missing"); ok {
		t.Fatal("GetFloat missing returned ok")
	}
	if v, ok := o.GetBytes("bytes"); !ok || len(v) != 1 {
		t.Fatalf("GetBytes = (%v,%v)", v, ok)
	}
	if view, ok := o.GetObjectView("obj"); !ok || !view.Has("k") {
		t.Fatalf("GetObjectView = (%v,%v)", view, ok)
	}
	if _, ok := o.GetObjectView("missing"); ok {
		t.Fatal("GetObjectView missing returned ok")
	}
	if m, ok := o.GetInterfaceMap("obj"); !ok || m["k"] != int64(1) {
		t.Fatalf("GetInterfaceMap = (%v,%v)", m, ok)
	}
	if _, ok := o.GetInterfaceMap("s"); ok {
		t.Fatal("GetInterfaceMap wrong type returned ok")
	}
	if sl, ok := o.GetStringList("list"); !ok || !reflect.DeepEqual(sl, []string{"a", "b"}) {
		t.Fatalf("GetStringList = (%v,%v)", sl, ok)
	}
	if _, ok := o.GetStringList("mixedlist"); ok {
		t.Fatal("GetStringList with non-string element returned ok")
	}
	if _, ok := o.GetStringList("s"); ok {
		t.Fatal("GetStringList on non-list returned ok")
	}
	if !o.Has("s") || o.Has("missing") {
		t.Fatal("Has gave wrong membership")
	}
	if s, err := o.RequireString("s"); err != nil || s != "x" {
		t.Fatalf("RequireString present = (%q,%v)", s, err)
	}
	if _, err := o.RequireString("missing"); err == nil {
		t.Fatal("RequireString missing returned nil error")
	}
	if _, err := o.RequireString("b"); err == nil {
		t.Fatal("RequireString wrong type returned nil error")
	}
}

func TestObjectKeysAreSortedAndEmptyForEmptyObject(t *testing.T) {
	o := Object{"c": Null(), "a": Null(), "b": Null()}
	if got := o.Keys(); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("Keys = %v want [a b c]", got)
	}
	if got := (Object{}).Keys(); len(got) != 0 {
		t.Fatalf("empty Keys = %v want []", got)
	}
}

func TestObjectFromMapEmptyAndUnsupportedValueFallsBackToString(t *testing.T) {
	if got := ObjectFromMap(nil); len(got) != 0 {
		t.Fatalf("ObjectFromMap(nil) = %v want empty", got)
	}
	if got := ObjectFromMap(map[string]any{}); len(got) != 0 {
		t.Fatalf("ObjectFromMap(empty) = %v want empty", got)
	}

	ch := make(chan int)
	got := ObjectFromMap(map[string]any{"ok": "v", "bad": ch})
	if s, ok := got.GetString("ok"); !ok || s != "v" {
		t.Fatalf("ok field = (%q,%v)", s, ok)
	}
	if _, ok := got.GetString("bad"); !ok {
		t.Fatal("unsupported value did not fall back to string")
	}
}

func TestValueInterfaceConvertsListsByElementShape(t *testing.T) {

	lo := List([]Value{ObjectValue(Object{"a": Int(1)}), ObjectValue(Object{"b": Int(2)})})
	maps, ok := lo.Interface().([]map[string]any)
	if !ok || len(maps) != 2 || maps[0]["a"] != int64(1) {
		t.Fatalf("object list Interface = %#v", lo.Interface())
	}

	if _, ok := List([]Value{Int(1), String("x")}).Interface().([]any); !ok {
		t.Fatalf("mixed list Interface type = %T want []any", List([]Value{Int(1), String("x")}).Interface())
	}
	if Null().Interface() != nil {
		t.Fatal("Null().Interface() != nil")
	}
	if bs, ok := Bytes([]byte("hi")).Interface().([]byte); !ok || string(bs) != "hi" {
		t.Fatalf("Bytes Interface = %#v", Bytes([]byte("hi")).Interface())
	}
}

func TestObjectJSONRoundTripPreservesValue(t *testing.T) {

	fixtures := []Object{
		{"s": String("hello"), "b": Bool(false), "i": Int(-42), "f": Float(3.25), "n": Null()},
		{
			"nested": ObjectValue(Object{"x": Int(1), "y": String("v")}),
			"list":   List([]Value{Int(1), Int(2), String("z")}),
		},
	}
	for i, o := range fixtures {
		data, err := o.MarshalJSON()
		if err != nil {
			t.Fatalf("fixture %d marshal error: %v", i, err)
		}
		back, err := ObjectFromJSON(data)
		if err != nil {
			t.Fatalf("fixture %d parse error: %v\njson=%s", i, err, data)
		}
		if !reflect.DeepEqual(back, o) {
			t.Fatalf("fixture %d round trip mismatch:\n got=%#v\nwant=%#v", i, back, o)
		}
	}
}

// Value is the single most widely reused type in server-kit: 25 packages hold
// extension.Object on request paths. Its width is therefore not a local detail
// — every byte added here is multiplied by eight (Go allocates a whole bucket)
// and again by every map on every request.
//
// These are ceilings, in the same spirit as tooling/benchmark_baseline.psv:
// they may fall, never rise. A field added to Value without shrinking another
// fails here rather than showing up months later as unexplained bytes/op in
// the null lane (docs/foundation_benchmarks.md).

const (
	// maxValueSize is the current width of Value on 64-bit platforms.
	//
	// The layout is deliberately unpacked: kind, str, i64, u64, f64, b, bytes,
	// list, obj each occupy their own space even though Kind makes them
	// mutually exclusive.
	//
	// Packing them was measured and declined in August 2026. Per populated
	// Object, on go1.26: 112 bytes costs 1200 B/2 allocs, a packed 48 bytes
	// costs 624 B/2 allocs. The allocation count does not move at any width —
	// the win is bytes and latency only, and the path to single-digit allocs is
	// to not carry an Object per request (rule 1 of the package cost model),
	// not to shrink Value. That did not justify putting unsafe.Pointer into the
	// most widely held type in server-kit.
	//
	// This constant exists so the cost of that decision stays visible and does
	// not quietly grow. Reopen it with new measurements, not with intuition.
	maxValueSize = 112

	// maxObjectEntrySize is what one key/value pair costs inside an Object.
	// Go sizes map buckets for eight entries, so the first key written into any
	// Object allocates roughly 8*maxObjectEntrySize bytes — about 1 KB — no
	// matter how few keys follow it.
	maxObjectEntrySize = 128
)

func TestValueSizeCeiling(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("size ceilings are calibrated for 64-bit platforms")
	}

	if got := unsafe.Sizeof(Value{}); got > maxValueSize {
		t.Fatalf("unsafe.Sizeof(Value{}) = %d bytes, ceiling is %d.\n"+
			"Value is held by every extension.Object in server-kit; widening it "+
			"costs ~8x this delta per populated Object per request. Either shrink "+
			"another field or lower the ceiling deliberately and record the new "+
			"null-lane numbers in docs/foundation_benchmarks.md.", got, maxValueSize)
	}

	entry := unsafe.Sizeof("") + unsafe.Sizeof(Value{})
	if entry > maxObjectEntrySize {
		t.Fatalf("Object entry (string key + Value) = %d bytes, ceiling is %d", entry, maxObjectEntrySize)
	}
}

// TestObjectFirstKeyAllocatesBucket documents the consequence the ceilings
// above exist to bound: an Object holding one key costs about as much as one
// holding eight. Hot paths that need two or three known fields should use a
// struct; Object is for open schema at boundaries, which is what the package
// doc says and what this test prices.

func TestObjectFirstKeyAllocatesBucket(t *testing.T) {
	perOp := testing.AllocsPerRun(100, func() {
		obj := make(Object, 1)
		obj["k"] = String("v")
	})
	if perOp > 2 {
		t.Fatalf("populating a 1-key Object took %.0f allocations, want <= 2", perOp)
	}
}

func TestForEachObjectField(t *testing.T) {
	// Normal object decoding
	src := []byte(`{"id":"order_1","amount":100,"active":true}`)
	keys := make([]string, 0, 3)
	err := ForEachObjectField(src, func(key string, val Value) error {
		keys = append(keys, key)
		return nil
	})
	if err != nil || len(keys) != 3 {
		t.Fatalf("ForEachObjectField valid: keys=%v err=%v", keys, err)
	}

	// Empty object
	count := 0
	if err := ForEachObjectField([]byte(`{}`), func(string, Value) error { count++; return nil }); err != nil || count != 0 {
		t.Fatalf("ForEachObjectField empty: count=%d err=%v", count, err)
	}

	// Empty data error
	if err := ForEachObjectField(nil, func(string, Value) error { return nil }); err == nil {
		t.Fatal("expected empty JSON error")
	}

	// Non-object error
	if err := ForEachObjectField([]byte(`[1, 2]`), func(string, Value) error { return nil }); err == nil {
		t.Fatal("expected non-object error")
	}

	// Missing colon error
	if err := ForEachObjectField([]byte(`{"k" 1}`), func(string, Value) error { return nil }); err == nil {
		t.Fatal("expected missing colon error")
	}

	// Missing comma error
	if err := ForEachObjectField([]byte(`{"a":1 "b":2}`), func(string, Value) error { return nil }); err == nil {
		t.Fatal("expected missing comma error")
	}

	// Bad string key error
	if err := ForEachObjectField([]byte(`{bad_key:1}`), func(string, Value) error { return nil }); err == nil {
		t.Fatal("expected bad string key error")
	}

	// Bad value error
	if err := ForEachObjectField([]byte(`{"k":invalid}`), func(string, Value) error { return nil }); err == nil {
		t.Fatal("expected bad value error")
	}

	// Trailing data error
	if err := ForEachObjectField([]byte(`{"k":1} trailing`), func(string, Value) error { return nil }); err == nil {
		t.Fatal("expected trailing data error")
	}
	if err := ForEachObjectField([]byte(`{} trailing`), func(string, Value) error { return nil }); err == nil {
		t.Fatal("expected empty object trailing data error")
	}

	// User error returned from callback
	userErr := errors.New("abort")
	if err := ForEachObjectField(src, func(string, Value) error { return userErr }); !errors.Is(err, userErr) {
		t.Fatalf("expected userErr, got %v", err)
	}

	// Verify ObjectValueOwned
	owned := ObjectValueOwned(Object{"k": String("v")})
	if owned.Kind() != KindObject {
		t.Fatal("expected owned object")
	}
}

// stdObject decodes input with encoding/json and reports a top-level object.
func stdObject(data []byte) (map[string]any, bool) {
	var out any
	if json.Unmarshal(data, &out) != nil {
		return nil, false
	}
	obj, ok := out.(map[string]any)
	return obj, ok
}

// isNullOrBlank reports input that ObjectFromJSON maps to an empty Object by design.
func isNullOrBlank(data []byte) bool {
	trimmed := TrimJSONSpace(data)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// checkMatchesStdlib asserts that the direct parser accepts exactly what encoding/json accepts.
// For accepted input, both decoders must produce the same document.
func checkMatchesStdlib(t *testing.T, data []byte) {
	t.Helper()
	if isNullOrBlank(data) {
		return
	}
	got, err := ObjectFromJSON(data)
	want, ok := stdObject(data)
	if (err == nil) != ok {
		t.Fatalf("acceptance differs for %q: direct err=%v, stdlib object=%v", data, err, ok)
	}
	if err != nil {
		return
	}
	encoded, err := got.MarshalJSON()
	if err != nil {
		t.Fatalf("re-marshal %q: %v", data, err)
	}
	roundTrip, ok := stdObject(encoded)
	if !ok || !reflect.DeepEqual(roundTrip, want) {
		t.Fatalf("decoded value differs for %q:\n direct=%v\n stdlib=%v", data, roundTrip, want)
	}
}

var strictParserSeeds = []string{
	`{}`, `{"a":1}`, ` {"a":[1,2,{"b":null}]} `, `{"a":"\/"}`, `{"a":"\ud83d\ude00"}`,
	`{"a":"\ud83d"}`, `{"a":"\ud83d\u0041"}`, `{"a":"\x41"}`, `{"a":"\a"}`, `{"a":"\101"}`,
	`{"a":"\U0001F600"}`, `{"a":"\'"}`, `{"a":"\u12"}`, `{"a":"\uZZZZ"}`, `{"a":"tab\there"}`,
	"{\"a\":\"\xff\"}", "\v{}", "{}\v", `{"a":1}x`, `{"a":01}`, `{"a":1.}`, `{"a":-}`,
	`{"a":1e}`, `{"a":12345678901234567890}`, `{"a":1.5e300}`, `{"a":true,"a":false}`,
	`[1]`, `"s"`, `{"a"}`, `{"a":1,}`, `{,}`, `{"a":"\`,
}

// FuzzObjectFromJSONMatchesStdlib is the regression guard for parser strictness.
// The parser once accepted Go-only escapes and rejected the valid escape \/.
func FuzzObjectFromJSONMatchesStdlib(f *testing.F) {
	for _, seed := range strictParserSeeds {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		checkMatchesStdlib(t, data)
	})
}

func TestObjectFromJSONMatchesStdlibSeeds(t *testing.T) {
	for _, seed := range strictParserSeeds {
		checkMatchesStdlib(t, []byte(seed))
	}
}

func TestParserEscapes(t *testing.T) {
	cases := map[string]string{
		`{"a":"\/"}`:           "/",
		`{"a":"\b\f\n\r\t"}`:   "\b\f\n\r\t",
		`{"a":"\u00e9"}`:       "é",
		`{"a":"\ud83d\ude00"}`: "😀",
		`{"a":"\ud83d"}`:       "\uFFFD",
		`{"a":"\ud83d\u0041"}`: "\uFFFDA",
		`{"a":"x\"y\\z"}`:      `x"y\z`,
	}
	for input, want := range cases {
		obj, err := ObjectFromJSON([]byte(input))
		if err != nil {
			t.Fatalf("%s: %v", input, err)
		}
		if got, _ := obj.GetString("a"); got != want {
			t.Fatalf("%s = %q, want %q", input, got, want)
		}
	}
	for _, bad := range []string{`{"a":"\x41"}`, `{"a":"\101"}`, `{"a":"\U0001F600"}`, `{"a":"\u12"}`, `{"a":"\uZZZZ"}`, `{"a":"\`, "{\"a\":\"x\n\"}", "{\"a\":\"\\n\x01\"}"} {
		if _, err := ObjectFromJSON([]byte(bad)); err == nil {
			t.Fatalf("%q: want error", bad)
		}
	}
}

// Regression guard: deep nesting once overflowed the goroutine stack, which is fatal.
func TestParserDepthBound(t *testing.T) {
	nested := func(depth int) []byte {
		return []byte(`{"a":` + strings.Repeat("[", depth) + strings.Repeat("]", depth) + `}`)
	}
	// The top-level object is one level, so maxParseDepth-1 lists still fit.
	if _, err := ObjectFromJSON(nested(maxParseDepth - 1)); err != nil {
		t.Fatalf("depth at limit: %v", err)
	}
	if _, err := ObjectFromJSON(nested(maxParseDepth)); !errors.Is(err, errJSONTooDeep) {
		t.Fatalf("depth past limit: err=%v, want errJSONTooDeep", err)
	}
	unclosed := append([]byte(`{"a":`), bytes.Repeat([]byte("["), 1<<20)...)
	if _, err := ObjectFromJSON(unclosed); !errors.Is(err, errJSONTooDeep) {
		t.Fatalf("1 MiB of '[': err=%v, want errJSONTooDeep", err)
	}
	if _, err := decodeValueBytes(bytes.Repeat([]byte("["), maxParseDepth+1)); !errors.Is(err, errJSONTooDeep) {
		t.Fatalf("value lists: err=%v", err)
	}
	deepObjects := []byte(`{"k":` + strings.Repeat(`{"k":`, maxParseDepth) + `1` + strings.Repeat("}", maxParseDepth+1))
	visit := func(string, Value) error { return nil }
	if err := ForEachObjectField(deepObjects, visit); !errors.Is(err, errJSONTooDeep) {
		t.Fatalf("ForEachObjectField: err=%v", err)
	}
	// The stdlib agrees on the same limit.
	var sink any
	if json.Unmarshal(nested(maxParseDepth), &sink) == nil {
		t.Fatal("stdlib accepted input past its depth limit")
	}
}

func TestTrimJSONSpaceOnlyTrimsJSONWhitespace(t *testing.T) {
	if got := TrimJSONSpace([]byte(" \t\r\n{}\n ")); string(got) != "{}" {
		t.Fatalf("trim = %q", got)
	}
	for _, bad := range []string{"\v{}", "{}\f", "\u00a0{}"} {
		if _, err := ObjectFromJSON([]byte(bad)); err == nil {
			t.Fatalf("%q: want error for non-JSON whitespace", bad)
		}
		var v Value
		if err := v.UnmarshalJSON([]byte(strings.Replace(bad, "{}", "1", 1))); err == nil {
			t.Fatalf("%q: Value want error", bad)
		}
	}
}

var quoteSeeds = []string{
	"", "plain", `q"b\s`, "\b\f\n\r\t", "\a\v\x00\x1f\x7f", "\xff", "a\xc3", "é😀",
	"\u00ad\u200b\u2028", "\U000e0001", "\ufffd", "<&>",
}

// checkJSONQuote asserts valid JSON output and hash stability against strconv.
func checkJSONQuote(t *testing.T, s string) {
	t.Helper()
	got := AppendJSONQuote(nil, s)
	if !json.Valid(got) {
		t.Fatalf("AppendJSONQuote(%q) = %s, not valid JSON", s, got)
	}
	var decoded string
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("decode %s: %v", got, err)
	}
	if want := strings.ToValidUTF8(s, "�"); decoded != strings.ToValidUTF8(want, "�") && !hasInvalidRun(s) {
		t.Fatalf("AppendJSONQuote(%q) decodes to %q", s, decoded)
	}
	// Canonical bytes must not move where the old strconv output was valid JSON.
	if old := strconv.AppendQuote(nil, s); json.Valid(old) && !bytes.Equal(old, got) {
		t.Fatalf("output changed for %q: old %s, new %s", s, old, got)
	}
}

// hasInvalidRun reports invalid UTF-8. ToValidUTF8 folds a run into one U+FFFD,
// but encoding/json emits one U+FFFD per invalid byte, so exact text checks skip it.
func hasInvalidRun(s string) bool {
	return !utf8.ValidString(s)
}

func FuzzAppendJSONQuote(f *testing.F) {
	for _, seed := range quoteSeeds {
		f.Add(seed)
	}
	f.Fuzz(checkJSONQuote)
}

// Regression guard: strings once encoded with Go escapes such as \x01 and \a.
func TestAppendJSONQuoteSeeds(t *testing.T) {
	for _, seed := range quoteSeeds {
		checkJSONQuote(t, seed)
	}
	if got := string(AppendJSONQuote(nil, "\a\x01\x7f\xff\U000e0001")); got != `"\u0007\u0001\u007f\ufffd\udb40\udc01"` {
		t.Fatalf("escapes = %s", got)
	}
	obj := Object{"k\x01": String("v\xff")}
	encoded, err := obj.MarshalJSON()
	if err != nil || !json.Valid(encoded) {
		t.Fatalf("Object.MarshalJSON = %s, err %v", encoded, err)
	}
	fast, err := obj.MarshalJSONFast()
	if err != nil || !json.Valid(fast) {
		t.Fatalf("Object.MarshalJSONFast = %s, err %v", fast, err)
	}
}

// Regression guard: NaN and infinite floats once encoded as invalid JSON.
func TestMarshalRejectsNonFiniteFloats(t *testing.T) {
	for _, f := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := Float(f).MarshalJSON(); !errors.Is(err, ErrUnsupportedFloat) {
			t.Fatalf("Float(%v).MarshalJSON err = %v, want ErrUnsupportedFloat", f, err)
		}
		if _, err := (Object{"f": Float(f)}).MarshalJSONFast(); !errors.Is(err, ErrUnsupportedFloat) {
			t.Fatalf("MarshalJSONFast(%v) err = %v", f, err)
		}
	}
	got, err := Float(1e6).MarshalJSON()
	if err != nil || string(got) != "1e+06" {
		t.Fatalf("finite float = %s, %v", got, err)
	}

	var stack [256]byte
	obj := Object{"a": Int(1), "b": String("ok")}
	out, err := obj.MarshalJSONInto(stack[:0])
	if err != nil || string(out) != `{"a":1,"b":"ok"}` {
		t.Fatalf("Object.MarshalJSONInto = %s, err=%v", out, err)
	}
	fastOut, err := obj.MarshalJSONFastInto(stack[:0])
	if err != nil || !json.Valid(fastOut) {
		t.Fatalf("Object.MarshalJSONFastInto = %s, err=%v", fastOut, err)
	}
	valOut, err := ObjectValue(obj).MarshalJSONInto(stack[:0])
	if err != nil || string(valOut) != `{"a":1,"b":"ok"}` {
		t.Fatalf("Value.MarshalJSONInto = %s, err=%v", valOut, err)
	}
	valFastOut, err := ObjectValue(obj).MarshalJSONFastInto(stack[:0])
	if err != nil || !json.Valid(valFastOut) {
		t.Fatalf("Value.MarshalJSONFastInto = %s, err=%v", valFastOut, err)
	}
}
