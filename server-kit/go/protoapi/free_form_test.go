package protoapi

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	foundationpb "github.com/nmxmxh/ovasabi_foundation/runtime-transport/go/generated/foundation/v1"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

func TestFreeFormFieldsArePlainJSON(t *testing.T) {
	const want = `{"a":1.5,"b":["x",true,null],"c":{"d":"e"},"f":[{"g":[{"h":2}]}]}`
	var fields map[string]any
	if err := json.Unmarshal([]byte(want), &fields); err != nil {
		t.Fatal(err)
	}
	object := extension.ObjectFromMap(fields)

	for _, msg := range []proto.Message{&structpb.Struct{}, &structpb.Value{}} {
		if err := valueIntoMessage(msg.ProtoReflect(), extension.ObjectValue(object), true); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(freeFormToValue(msg))
		if err != nil || string(got) != want {
			t.Errorf("%T = %s %v, want %s", msg, got, err, want)
		}
	}
	list := &structpb.ListValue{}
	if err := freeFormFromValue(list, object["b"]); err != nil || len(list.GetValues()) != 3 {
		t.Errorf("list = %v %v", list, err)
	}
	if err := freeFormFromValue(&structpb.Struct{}, extension.String("x")); err == nil {
		t.Error("text was accepted as an object")
	}
	if err := freeFormFromValue(list, extension.String("x")); err == nil {
		t.Error("text was accepted as a list")
	}
}

func TestFreeFormFieldInsideAMessage(t *testing.T) {
	message, field := &foundationpb.GenericEvent{}, "payload"
	object := extension.Object{field: extension.ObjectValue(extension.Object{"note": extension.String("hi"), "gone": extension.Null()})}
	binding := Binding{
		Request:  func() proto.Message { return proto.Clone(message) },
		Response: func() proto.Message { return proto.Clone(message) },
	}
	for _, difference := range binding.AnswerDifferences(object) {
		if strings.HasPrefix(difference, field+" ") || strings.HasPrefix(difference, field+".") {
			t.Error(difference)
		}
	}
	encoded, err := binding.EncodeResponseFields(object)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := binding.DecodeRequestFields(encoded)
	if err != nil {
		t.Fatal(err)
	}
	inner, _ := decoded[field].ObjectValue()
	if note, _ := inner["note"].StringValue(); note != "hi" || len(inner) != 2 {
		t.Errorf("decoded = %v", decoded.InterfaceMap())
	}
}

// A handler must not see 5e+06 where a JSON caller's 5000000 was an integer.
func TestRequestNumbersAreTheSameInBothFormats(t *testing.T) {
	const sent = `{"payload":{"cap":5000000,"rate":1.5,"list":[1,2.5,{"n":-3}],"huge":1e300}}`
	var asJSON extension.Object
	if err := json.Unmarshal([]byte(sent), &asJSON); err != nil {
		t.Fatal(err)
	}
	binding := Binding{
		Request:  func() proto.Message { return &foundationpb.GenericEvent{} },
		Response: func() proto.Message { return &foundationpb.GenericEvent{} },
	}
	encoded, err := binding.EncodeResponseFields(asJSON)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := binding.DecodeRequestFields(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if want, got := asJSON.InterfaceMap(), decoded.InterfaceMap(); !reflect.DeepEqual(want, got) {
		t.Errorf("JSON gives %#v\nprotobuf gives %#v", want, got)
	}
}
