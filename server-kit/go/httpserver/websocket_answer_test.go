package httpserver

import (
	"bytes"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"
)

// A binary answer must not repeat the caller's identity. A JSON answer keeps it, because
// older clients read it.
func TestBinaryAnswerCarriesOnlyWhatMatchesIt(t *testing.T) {
	request := events.Envelope{EventType: "ledger:list_rules:v1:requested", CorrelationID: "corr_one"}
	md := metadata.FromObject(extension.Object{
		"request_id": extension.String("req_one"), "idempotency_key": extension.String("idem_one"),
		"global_context": extension.ObjectValue(extension.Object{"user_id": extension.String("person_one")}),
	})

	answer := buildWSDispatchResponseEnvelope(request, md, registry.DispatchResult{PayloadEncoding: events.PayloadEncodingProtobuf})
	raw, err := answer.ToBinary()
	if err != nil {
		t.Fatal(err)
	}
	for _, repeated := range []string{"person_one", "idem_one"} {
		if bytes.Contains(raw, []byte(repeated)) {
			t.Errorf("the answer repeats %q", repeated)
		}
	}
	decoded, err := events.FromBinary(raw)
	if err != nil || decoded.CorrelationID != "corr_one" || decoded.EventType != "ledger:list_rules:v1:success" {
		t.Fatalf("the answer cannot be matched: %+v, %v", decoded, err)
	}
	if err := decoded.MaterializeMetadata(); err != nil || metadata.FromObject(decoded.Metadata).RequestID != "req_one" {
		t.Fatalf("the answer lost its request id: %+v, %v", decoded.Metadata, err)
	}

	answer = buildWSDispatchResponseEnvelope(request, md, registry.DispatchResult{Payload: extension.Object{}})
	if raw, err = answer.ToJSON(); err != nil || !bytes.Contains(raw, []byte("person_one")) {
		t.Fatalf("a JSON answer changed: %s, %v", raw, err)
	}
}
