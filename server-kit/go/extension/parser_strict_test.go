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
	"unicode/utf8"
)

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
}
