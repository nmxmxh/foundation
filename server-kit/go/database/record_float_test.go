package database

import (
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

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
