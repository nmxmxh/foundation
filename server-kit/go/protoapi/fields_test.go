package protoapi

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	testpb "github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi/testprotos"
)

func objectOf(t *testing.T, text string) extension.Object {
	t.Helper()
	var object extension.Object
	if err := json.Unmarshal([]byte(text), &object); err != nil {
		t.Fatal(err)
	}
	return object
}

// both uses one message for the request and the answer.
func both(message proto.Message) Binding {
	fresh := func() proto.Message { return message.ProtoReflect().New().Interface() }
	return Binding{Request: fresh, Response: fresh}
}

func TestFieldsRoundTripThroughNestedMessages(t *testing.T) {
	binding := both(&descriptorpb.FileDescriptorProto{})
	sent := objectOf(t, `{"name":"a","dependency":["b","c"],"public_dependency":[1,2],"options":{"java_multiple_files":false},
		"message_type":[{"name":"M","field":[{"name":"f","number":3}]},{"name":"N"}]}`)
	encoded, err := binding.EncodeResponseFields(sent)
	if err != nil {
		t.Fatal(err)
	}
	got, err := binding.DecodeRequestFields(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.InterfaceMap(), sent.InterfaceMap()) {
		t.Errorf("got %#v\nwant %#v", got.InterfaceMap(), sent.InterfaceMap())
	}
	// Null is "nothing" in both formats.
	sent["package"], sent["dependency"] = extension.Null(), extension.Null()
	if differences := binding.AnswerDifferences(sent); len(differences) > 0 {
		t.Errorf("differences = %v", differences)
	}
}

func TestAnswersThatDoNotFitAreRefused(t *testing.T) {
	nested, flat := both(&descriptorpb.FileDescriptorProto{}), both(&testpb.TestResponse{})
	for _, test := range []struct {
		binding      Binding
		answer, want string
	}{
		{nested, `{"nope":1}`, "nope"},
		{nested, `{"options":{"nope":1}}`, "options: unknown"},
		{nested, `{"message_type":[{"nope":1}]}`, "message_type: unknown"},
		{nested, `{"name":5}`, "name"},
		{flat, `{"status":null}`, "status"},
	} {
		if _, err := test.binding.EncodeResponseFields(objectOf(t, test.answer)); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: error = %v", test.answer, err)
		}
		if differences := test.binding.AnswerDifferences(objectOf(t, test.answer)); len(differences) != 1 {
			t.Errorf("%s: differences = %v", test.answer, differences)
		}
	}
}

func TestAnswerDifferencesNamesWhatChanges(t *testing.T) {
	// A field without presence reads as its default when it was left out.
	got := both(&testpb.TestResponse{}).AnswerDifferences(objectOf(t, `{"resource_id":"r"}`))
	if len(got) != 1 || !strings.HasPrefix(got[0], "status is absent") {
		t.Errorf("differences = %v", got)
	}
	want, changed := extension.String("a"), extension.String("b")
	if got := valueDifferences("x", want, changed); !slices.Equal(got, []string{"x is a in JSON and b in protobuf"}) {
		t.Errorf("differences = %v", got)
	}
	if got := valueDifferences("x", extension.Int(5_000_000), extension.Float(5_000_000)); got != nil {
		t.Errorf("one number in two types differs: %v", got)
	}
}

func TestResponseHas(t *testing.T) {
	binding := both(&testpb.TestResponse{})
	if !binding.ResponseHas("status") || binding.ResponseHas("nope") || (Binding{}).ResponseHas("status") {
		t.Error("wrong fields reported")
	}
}

func TestFieldsNeedABindingAndValidBytes(t *testing.T) {
	var none Binding
	if _, err := none.DecodeRequestFields(nil); err == nil {
		t.Error("no request message was accepted")
	}
	if _, err := none.EncodeResponseFields(extension.Object{}); err == nil {
		t.Error("no response message was accepted")
	}
	if got := none.AnswerDifferences(extension.Object{}); len(got) != 1 {
		t.Errorf("differences = %v", got)
	}
	if _, err := both(&testpb.TestRequest{}).DecodeRequestFields([]byte{0xff}); err == nil {
		t.Error("broken bytes were accepted")
	}
}

func TestFreeFormRefusesWhatJSONCannotHold(t *testing.T) {
	bad := extension.String("\xff")
	for _, value := range []extension.Value{
		bad, extension.List([]extension.Value{bad}), extension.ObjectValue(extension.Object{"a": bad}),
	} {
		if err := freeFormFromValue(&structpb.Value{}, value); err == nil {
			t.Errorf("%v was accepted", value.Interface())
		}
	}
	if err := freeFormFromValue(&testpb.TestResponse{}, extension.String("x")); err == nil {
		t.Error("an ordinary message was accepted")
	}
	list, _ := structpb.NewList([]any{"a"})
	if items, ok := freeFormToValue(list).ListValue(); !ok || len(items) != 1 {
		t.Error("a list did not stay a list")
	}
}
