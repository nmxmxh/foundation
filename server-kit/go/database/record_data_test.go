package database

import (
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

// TestRecordDataUnmarshalNormalizesOnSortedFastPath guards parity with
// Normalize: a sorted payload with empty or padded names must not keep them.
func TestRecordDataUnmarshalNormalizesOnSortedFastPath(t *testing.T) {
	cases := map[string][]string{
		`{"":1,"a":2}`:        {"a"},
		`{" a":1,"b":2}`:      {"a", "b"},
		`{"a":1,"b":2,"c":3}`: {"a", "b", "c"},
	}
	for input, want := range cases {
		var d RecordData
		if err := d.UnmarshalJSON([]byte(input)); err != nil {
			t.Fatalf("%s: %v", input, err)
		}
		if len(d) != len(want) {
			t.Fatalf("%s: got %d fields %+v, want %v", input, len(d), d, want)
		}
		for i, name := range want {
			if d[i].Name != name {
				t.Fatalf("%s: field %d = %q, want %q", input, i, d[i].Name, name)
			}
		}
	}
}

// Regression guard: float text such as "NaN" or "+1" once encoded as invalid JSON.
func TestRecordValueFloatMarshal(t *testing.T) {
	keep := map[string]string{"1.50": "1.50", " 2e3 ": "2e3", "-0": "-0"}
	for text, want := range keep {
		got, err := RecordValue{Kind: RecordValueFloat, Text: text}.MarshalJSON()
		if err != nil || string(got) != want {
			t.Fatalf("%q = %s, %v; want %s", text, got, err, want)
		}
	}
	reformat := map[string]string{"+1": "1", "0x1p-2": "0.25", ".5": "0.5", "5.": "5"}
	for text, want := range reformat {
		got, err := RecordValue{Kind: RecordValueFloat, Text: text}.MarshalJSON()
		if err != nil || string(got) != want || !json.Valid(got) {
			t.Fatalf("%q = %s, %v; want %s", text, got, err, want)
		}
	}
	for _, text := range []string{"NaN", "Inf", "-Infinity"} {
		if _, err := (RecordValue{Kind: RecordValueFloat, Text: text}).MarshalJSON(); !errors.Is(err, extension.ErrUnsupportedFloat) {
			t.Fatalf("%q err = %v, want ErrUnsupportedFloat", text, err)
		}
	}
	if _, err := FloatValue(math.NaN()).MarshalJSON(); !errors.Is(err, extension.ErrUnsupportedFloat) {
		t.Fatalf("FloatValue(NaN) err = %v", err)
	}
	if _, err := (RecordValue{Kind: RecordValueFloat, Text: "abc"}).MarshalJSON(); err == nil {
		t.Fatal("want parse error")
	}
}
