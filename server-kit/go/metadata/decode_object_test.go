package metadata

import (
	"errors"
	"testing"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"
)

// Blank input stays an error, as it was under json.Unmarshal.
func TestFromJSONRejectsBlankInput(t *testing.T) {
	for _, blank := range []string{"", "  \n\t"} {
		if _, err := FromJSON([]byte(blank)); !errors.Is(err, errEmptyJSON) {
			t.Fatalf("FromJSON(%q) err = %v, want errEmptyJSON", blank, err)
		}
	}
}

func TestFromTransportProtoExtras(t *testing.T) {
	md, err := FromTransportProto(&foundationpb.Metadata{ExtrasJson: []byte(`{"tier":"gold"}`)})
	if err != nil {
		t.Fatalf("FromTransportProto: %v", err)
	}
	if got, _ := md.Extras.GetString("tier"); got != "gold" {
		t.Fatalf("extras tier = %q, want gold", got)
	}
	if _, err := FromTransportProto(&foundationpb.Metadata{ExtrasJson: []byte("   ")}); !errors.Is(err, errEmptyJSON) {
		t.Fatalf("blank extras err = %v, want errEmptyJSON", err)
	}
	if _, err := FromTransportProto(&foundationpb.Metadata{ExtrasJson: []byte(`{"a":"\x41"}`)}); err == nil {
		t.Fatal("want error for Go-only escape in extras")
	}
}
