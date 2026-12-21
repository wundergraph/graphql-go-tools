package grpcdatasource

import (
	"fmt"

	"google.golang.org/protobuf/encoding/protojson"
	protoref "google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"
)

// ScalarCodec maps a GraphQL leaf to a protobuf message in both directions.
type ScalarCodec struct {
	FromJSON func(*astjson.Value, protoref.Message) error
	ToJSON   func(arena.Arena, protoref.Message) (*astjson.Value, error)
}

var protoJSONCodec = ScalarCodec{
	FromJSON: func(data *astjson.Value, msg protoref.Message) error {
		return protojson.Unmarshal(data.MarshalTo(nil), msg.Interface())
	},
	ToJSON: func(a arena.Arena, msg protoref.Message) (*astjson.Value, error) {
		value, err := protojson.Marshal(msg.Interface())
		if err != nil {
			return nil, err
		}
		return astjson.ParseBytesWithArena(a, value)
	},
}

var scalarCodecs = map[protoref.FullName]ScalarCodec{
	"google.protobuf.Timestamp": protoJSONCodec,
	"google.protobuf.Duration":  protoJSONCodec,
	"google.protobuf.Struct":    protoJSONCodec,
	"google.protobuf.Value":     protoJSONCodec,
	"google.protobuf.ListValue": protoJSONCodec,
}

var scalarFiles = make(map[string]protoref.FileDescriptor)

// RegisterScalar makes a message and its proto import available to all compilers.
// Call it during package initialization, before compiling schemas. Duplicate
// names, conflicting imports and incomplete codecs are programming errors.
func RegisterScalar(desc protoref.MessageDescriptor, codec ScalarCodec) {
	name, file := desc.FullName(), desc.ParentFile()
	if codec.FromJSON == nil || codec.ToJSON == nil || file.Path() == "" {
		panic(fmt.Sprintf("invalid scalar registration for %s", name))
	}
	if _, exists := scalarCodecs[name]; exists {
		panic(fmt.Sprintf("scalar %s already registered", name))
	}
	if existing := scalarFiles[file.Path()]; existing != nil && existing != file {
		panic(fmt.Sprintf("conflicting scalar import %s", file.Path()))
	}
	scalarFiles[file.Path()] = file
	scalarCodecs[name] = codec
}

func isScalarMessage(desc protoref.MessageDescriptor) bool {
	// The service schema is compiled at the empty path. Only imported
	// descriptors may opt into conversions for registered names.
	if desc == nil || desc.ParentFile().Path() == "" {
		return false
	}
	_, ok := scalarCodecs[desc.FullName()]
	return ok
}

func (m *runtimeMessage) parseScalar(data *astjson.Value) (protoref.Message, error) {
	msg := m.newEmptyMessage()
	codec := scalarCodecs[m.desc.FullName()]
	if err := codec.FromJSON(data, msg); err != nil {
		return nil, fmt.Errorf("invalid %s scalar: %w", m.desc.FullName(), err)
	}
	return msg, nil
}

func (f *runtimeField) scalarValue(data *astjson.Value) (protoref.Value, error) {
	if f.message != nil && isScalarMessage(f.message.desc) {
		msg, err := f.message.parseScalar(data)
		if err != nil {
			return protoref.Value{}, err
		}
		return protoref.ValueOfMessage(msg), nil
	}
	return scalarProtoValue(f.dataType, data)
}

func scalarMessageJSON(a arena.Arena, msg protoref.Message) (*astjson.Value, error) {
	return scalarCodecs[msg.Descriptor().FullName()].ToJSON(a, msg)
}
