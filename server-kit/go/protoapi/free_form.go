package protoapi

import (
	"errors"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
)

// isFreeForm reports whether a message holds any JSON value.
// Such a message is plain JSON in an object, as protobuf's own JSON format has it.
func isFreeForm(message protoreflect.MessageDescriptor) bool {
	switch message.FullName() {
	case "google.protobuf.Struct", "google.protobuf.Value", "google.protobuf.ListValue":
		return true
	default:
		return false
	}
}

func freeFormFromValue(msg proto.Message, value extension.Value) error {
	plain, err := toStructValue(value)
	if err != nil {
		return err
	}
	var source proto.Message
	switch msg.(type) {
	case *structpb.Struct:
		source = plain.GetStructValue()
		if plain.GetStructValue() == nil {
			return errors.New("expected object")
		}
	case *structpb.ListValue:
		source = plain.GetListValue()
		if plain.GetListValue() == nil {
			return errors.New("expected list")
		}
	case *structpb.Value:
		source = plain
	default:
		return errors.New("expected a generated google.protobuf message")
	}
	proto.Reset(msg)
	proto.Merge(msg, source)
	return nil
}

// toStructValue converts lists and objects itself, because structpb refuses a list of objects
// in the form that extension.Value gives it.
func toStructValue(value extension.Value) (*structpb.Value, error) {
	if object, ok := value.ObjectView(); ok {
		fields := make(map[string]*structpb.Value, len(object))
		for name, item := range object {
			field, err := toStructValue(item)
			if err != nil {
				return nil, err
			}
			fields[name] = field
		}
		return structpb.NewStructValue(&structpb.Struct{Fields: fields}), nil
	}
	if items, ok := value.ListValue(); ok {
		values := make([]*structpb.Value, len(items))
		for i, item := range items {
			element, err := toStructValue(item)
			if err != nil {
				return nil, err
			}
			values[i] = element
		}
		return structpb.NewListValue(&structpb.ListValue{Values: values}), nil
	}
	return structpb.NewValue(value.Interface())
}

func freeFormToValue(msg proto.Message) extension.Value {
	var plain any
	switch typed := msg.(type) {
	case *structpb.Struct:
		plain = typed.AsMap()
	case *structpb.ListValue:
		plain = typed.AsSlice()
	case *structpb.Value:
		plain = typed.AsInterface()
	}
	value, err := extension.FromJSON(plain)
	if err != nil {
		return extension.Null()
	}
	return value
}
