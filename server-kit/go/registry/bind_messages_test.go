package registry

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi"
	testprotos "github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi/testprotos"
	"google.golang.org/protobuf/proto"
)

const bridgedEvent = "media:upload_file:v1:requested"

func bridgeBinding() protoapi.Binding {
	return protoapi.Binding{
		Request:  func() proto.Message { return &testprotos.TestRequest{} },
		Response: func() proto.Message { return &testprotos.TestResponse{} },
	}
}

// bridged returns a registry with one object handler that has messages, and the last payload it saw.
func bridged(t *testing.T, answer any) (*ServiceRegistry, *extension.Object) {
	t.Helper()
	seen := &extension.Object{}
	reg := New(nil, nil, nil)
	if err := reg.Register(bridgedEvent, func(_ context.Context, payload extension.Object) (any, error) {
		*seen = payload
		return answer, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.BindMessages(bridgedEvent, bridgeBinding()); err != nil {
		t.Fatal(err)
	}
	return reg, seen
}

func TestBoundHandlerServesBothFormats(t *testing.T) {
	reg, seen := bridged(t, map[string]any{"resource_id": "r1", "status": "ready"})
	body, err := proto.Marshal(&testprotos.TestRequest{WorkspaceId: "w1", Size: 7})
	if err != nil {
		t.Fatal(err)
	}

	result, _, err := reg.DispatchInput(context.Background(), bridgedEvent, DispatchInput{
		PayloadBytes: body, PayloadEncoding: protoapi.PayloadEncodingProtobuf,
	})
	if err != nil {
		t.Fatal(err)
	}
	answer := &testprotos.TestResponse{}
	if err := proto.Unmarshal(result.PayloadBytes, answer); err != nil || result.PayloadEncoding != protoapi.PayloadEncodingProtobuf {
		t.Fatalf("answer = %q %v, want protobuf", result.PayloadEncoding, err)
	}
	if answer.GetResourceId() != "r1" || answer.GetStatus() != "ready" {
		t.Fatalf("answer = %v", answer)
	}
	size, _ := (*seen)["size"].IntValue()
	if workspace, _ := (*seen)["workspace_id"].StringValue(); workspace != "w1" || size != 7 || len(*seen) != 2 {
		t.Fatalf("handler saw %v, want only the two fields that were sent", *seen)
	}

	// JSON callers keep the request and the answer exactly as they were.
	request := extension.Object{"anything": extension.String("kept")}
	result, _, err = reg.DispatchInput(context.Background(), bridgedEvent, DispatchInput{Payload: request})
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := result.Payload["status"].StringValue(); status != "ready" || result.PayloadEncoding != protoapi.PayloadEncodingJSON {
		t.Fatalf("JSON answer = %v %q", result.Payload, result.PayloadEncoding)
	}
	if value, _ := (*seen)["anything"].StringValue(); value != "kept" {
		t.Fatalf("JSON handler saw %v", *seen)
	}

	// A GET carries its fields in the query and asks for protobuf in Accept.
	result, _, err = reg.DispatchInput(context.Background(), bridgedEvent, DispatchInput{
		Payload: request, ResponseEncoding: protoapi.PayloadEncodingProtobuf,
	})
	if err != nil || result.PayloadEncoding != protoapi.PayloadEncodingProtobuf {
		t.Fatalf("GET answer = %q %v, want protobuf", result.PayloadEncoding, err)
	}
}

func TestBoundHandlerNeverLosesAField(t *testing.T) {
	for name, answer := range map[string]map[string]any{
		"unknown field": {"resource_id": "r1", "extra": "x"},
		"wrong type":    {"resource_id": 12},
		"null as empty": {"resource_id": nil},
	} {
		t.Run(name, func(t *testing.T) {
			reg, _ := bridged(t, answer)
			result, _, err := reg.DispatchInput(context.Background(), bridgedEvent, DispatchInput{
				ResponseEncoding: protoapi.PayloadEncodingProtobuf,
			})
			if err != nil {
				t.Fatal(err)
			}
			if result.PayloadEncoding != protoapi.PayloadEncodingJSON || len(result.Payload) != len(answer) || result.PayloadBytes != nil {
				t.Fatalf("result = %+v, want the whole answer as JSON", result)
			}
		})
	}
}

func TestBoundHandlerRefusesABrokenRequest(t *testing.T) {
	reg, _ := bridged(t, map[string]any{})
	_, _, err := reg.DispatchInput(context.Background(), bridgedEvent, DispatchInput{
		PayloadBytes: []byte{0xff}, PayloadEncoding: protoapi.PayloadEncodingProtobuf,
	})
	if err == nil || !strings.Contains(err.Error(), "invalid_payload") && !strings.Contains(err.Error(), "proto") {
		t.Fatalf("err = %v, want an invalid payload", err)
	}
}

func TestBindMessagesNeedsAnUnboundObjectHandler(t *testing.T) {
	reg, _ := bridged(t, map[string]any{})
	if err := reg.BindMessages(bridgedEvent, bridgeBinding()); err == nil {
		t.Fatal("a second binding was accepted")
	}
	if err := reg.BindMessages("media:missing:v1:requested", bridgeBinding()); err == nil {
		t.Fatal("an event without a handler was accepted")
	}
	if err := reg.BindMessages(bridgedEvent, protoapi.Binding{}); err == nil {
		t.Fatal("an empty binding was accepted")
	}
}

func TestTypedWithJSONKeepsTheJSONAnswer(t *testing.T) {
	reg := New(nil, nil, nil)
	err := reg.RegisterTypedWithJSON(bridgedEvent, bridgeBinding(),
		func(context.Context, proto.Message) (proto.Message, error) {
			return &testprotos.TestResponse{Status: "typed"}, nil
		},
		func(context.Context, extension.Object) (any, error) {
			return extension.Object{"oldShape": extension.Bool(true)}, nil
		}, ConcurrencyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := reg.DispatchInput(context.Background(), bridgedEvent, DispatchInput{})
	if _, kept := result.Payload["oldShape"]; err != nil || !kept {
		t.Fatalf("JSON answer = %v %v", result.Payload, err)
	}
	result, _, err = reg.DispatchInput(context.Background(), bridgedEvent, DispatchInput{ResponseEncoding: protoapi.PayloadEncodingProtobuf})
	if err != nil || result.PayloadEncoding != protoapi.PayloadEncodingProtobuf {
		t.Fatalf("protobuf answer = %+v %v", result, err)
	}
}

func TestAnswerDifferencesNamesWhatChanges(t *testing.T) {
	binding := bridgeBinding()
	if got := binding.AnswerDifferences(extension.Object{"resource_id": extension.String("a"), "status": extension.String("")}); len(got) != 0 {
		t.Fatalf("differences = %v, want none", got)
	}
	got := binding.AnswerDifferences(extension.Object{"resource_id": extension.String("a")})
	if !slices.Equal(got, []string{"status is absent in JSON and  in protobuf"}) {
		t.Fatalf("differences = %q", got)
	}
}

func TestBindRoutesUsesTheMessagesOfTheRoute(t *testing.T) {
	reg := New(nil, nil, nil)
	handler := func(context.Context, extension.Object) (any, error) {
		return map[string]any{"status": "ready"}, nil
	}
	for _, event := range []string{bridgedEvent, "media:plain:v1:requested"} {
		if err := reg.Register(event, handler); err != nil {
			t.Fatal(err)
		}
	}
	routes := []HTTPRoute{
		{EventType: bridgedEvent, RequestType: &testprotos.TestRequest{}, ResponseType: &testprotos.TestResponse{}},
		{EventType: "media:plain:v1:requested"},
		{EventType: "media:elsewhere:v1:requested", RequestType: &testprotos.TestRequest{}, ResponseType: &testprotos.TestResponse{}},
	}
	// The second time finds everything bound.
	for range 2 {
		if err := reg.BindRoutes(routes); err != nil {
			t.Fatal(err)
		}
	}
	input := DispatchInput{PayloadEncoding: protoapi.PayloadEncodingProtobuf}
	result, _, err := reg.DispatchInput(context.Background(), bridgedEvent, input)
	if err != nil || result.PayloadEncoding != protoapi.PayloadEncodingProtobuf {
		t.Fatalf("answer = %q %v, want protobuf", result.PayloadEncoding, err)
	}
	if _, _, err := reg.DispatchInput(context.Background(), "media:plain:v1:requested", input); err == nil {
		t.Fatal("a route without messages took protobuf")
	}
}

func TestLabelsOfTheEnvelopeAreNotPartOfTheMessage(t *testing.T) {
	for state, want := range map[string]string{"success": protoapi.PayloadEncodingProtobuf, "cancelled": protoapi.PayloadEncodingJSON} {
		answer := map[string]any{"resource_id": "r1", "domain": "media", "event": bridgedEvent, "state": state}
		reg, _ := bridged(t, answer)
		result, _, err := reg.DispatchInput(context.Background(), bridgedEvent, DispatchInput{
			PayloadEncoding: protoapi.PayloadEncodingProtobuf,
		})
		if err != nil {
			t.Fatal(err)
		}
		// A state that says more than the envelope must not disappear.
		if result.PayloadEncoding != want {
			t.Fatalf("state %q travelled as %q, want %q", state, result.PayloadEncoding, want)
		}
	}
}
