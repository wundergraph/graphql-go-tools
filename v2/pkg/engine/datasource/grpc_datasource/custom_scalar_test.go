package grpcdatasource

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/wundergraph/astjson"
)

func TestCustomScalarMessages(t *testing.T) {
	compiler, err := NewProtoCompiler(`
 syntax = "proto3";
 package test;
 import "google/protobuf/timestamp.proto";
 import "google/protobuf/duration.proto";
 import "google/protobuf/struct.proto";

 message Event {
  google.protobuf.Timestamp created_at = 1;
  google.protobuf.Timestamp updated_at = 2;
  repeated google.protobuf.Timestamp times = 3;
  ListOfDateTime history = 4;
  google.protobuf.Struct metadata = 5;
  google.protobuf.Duration elapsed = 6;
  optional uint64 count = 7;
 }
 message ListOfDateTime {
  message List { repeated google.protobuf.Timestamp items = 1; }
  List list = 1;
 }
 `, testWireMapping())
	require.NoError(t, err)
	runtime := compiler.runtime
	event := runtime.getMessageByName("Event")
	plan := &RPCMessage{Name: "Event", Fields: RPCFields{
		{Name: "created_at", JSONPath: "createdAt", ProtoTypeName: DataTypeBytes},
		{Name: "updated_at", JSONPath: "updatedAt", ProtoTypeName: DataTypeBytes, Optional: true},
		{Name: "times", JSONPath: "times", ProtoTypeName: DataTypeBytes, Repeated: true},
		{Name: "history", JSONPath: "history", ProtoTypeName: DataTypeBytes, IsListType: true, Optional: true, ListMetadata: &ListMetadata{NestingLevel: 1, LevelInfo: []LevelInfo{{Optional: true}}}},
		{Name: "metadata", JSONPath: "metadata", ProtoTypeName: DataTypeBytes, Optional: true},
		{Name: "elapsed", JSONPath: "elapsed", ProtoTypeName: DataTypeBytes, Optional: true},
		{Name: "count", JSONPath: "count", ProtoTypeName: DataTypeBytes, Optional: true},
	}}
	wire := compileTestWireMessage(t, runtime, compileTestProgramMessage(t, runtime, plan, event))
	t.Run("Both encoders preserve scalar values and the response normalizes timestamps to UTC", func(t *testing.T) {
		input := astjson.MustParse(`{"createdAt":"2026-01-02T03:04:05.123456789+01:00","updatedAt":"1970-01-01T00:00:00Z","times":["2026-01-01T00:00:00Z"],"history":["1960-01-01T00:00:00Z"],"metadata":{"enabled":true},"elapsed":"1.500s","count":18446744073709551615}`)
		msg, err := wire.createProtoMessage(input)
		require.NoError(t, err)
		raw, err := wire.createProtoWire(input)
		require.NoError(t, err)
		decoded := event.newEmptyMessage()
		require.NoError(t, proto.Unmarshal(raw, decoded.Interface()))
		assertProtoMessageEqual(t, msg, decoded)
		value, err := newJSONBuilder(nil, testWireMapping()).marshalResponseJSON(plan, decoded)
		require.NoError(t, err)
		require.JSONEq(t, `{"createdAt":"2026-01-02T02:04:05.123456789Z","updatedAt":"1970-01-01T00:00:00Z","times":["2026-01-01T00:00:00Z"],"history":["1960-01-01T00:00:00Z"],"metadata":{"enabled":true},"elapsed":"1.500s","count":18446744073709551615}`, string(value.MarshalTo(nil)))
	})
	t.Run("Missing and null timestamps stay null", func(t *testing.T) {
		msg, err := wire.createProtoMessage(astjson.MustParse(`{"createdAt":"1970-01-01T00:00:00Z","updatedAt":null,"times":[]}`))
		require.NoError(t, err)
		value, err := newJSONBuilder(nil, testWireMapping()).marshalResponseJSON(plan, msg)
		require.NoError(t, err)
		require.JSONEq(t, `{"createdAt":"1970-01-01T00:00:00Z","updatedAt":null,"times":[],"history":null,"metadata":null,"elapsed":null,"count":null}`, string(value.MarshalTo(nil)))
	})
	t.Run("Resolver context keeps timestamp values and absent fields in position", func(t *testing.T) {
		msg, err := wire.createProtoMessage(astjson.MustParse(`{"createdAt":"2026-01-02T03:04:05Z","times":[]}`))
		require.NoError(t, err)
		values := resolveDataForPath(msg, buildPath("created_at"))
		require.Len(t, values, 1)
		value, err := convertProtoRefValue(nil, values[0])
		require.NoError(t, err)
		require.Equal(t, "2026-01-02T03:04:05Z", string(value.GetStringBytes()))
		missing := resolveDataForPath(msg, buildPath("updated_at"))
		require.Len(t, missing, 1)
		require.False(t, missing[0].IsValid())
	})
	t.Run("Both encoders reject invalid timestamps", func(t *testing.T) {
		input := astjson.MustParse(`{"createdAt":"invalid"}`)
		_, err := wire.createProtoMessage(input)
		require.ErrorContains(t, err, "google.protobuf.Timestamp")
		_, err = wire.createProtoWire(input)
		require.ErrorContains(t, err, "google.protobuf.Timestamp")
	})
}

func TestTimestampInInputObjectAndQueryResponse(t *testing.T) {
	const schema = `
  syntax = "proto3";
  package service.v1;
  import "google/protobuf/timestamp.proto";
  service EventService {
    rpc QueryEvents(QueryEventsRequest) returns (QueryEventsResponse) {}
  }
  message QueryEventsRequest { EventFilter filter = 1; }
  message QueryEventsResponse { repeated Event events = 1; }
  message EventFilter { google.protobuf.Timestamp created_at = 1; }
  message Event { google.protobuf.Timestamp created_at = 2; }
 `
	mapping := &GRPCMapping{
		Service:   "EventService",
		QueryRPCs: map[string]RPCConfig{"events": {RPC: "QueryEvents", Request: "QueryEventsRequest", Response: "QueryEventsResponse"}},
		Fields: map[string]FieldMap{
			"EventFilter": {"createdAt": {TargetName: "created_at"}},
			"Event":       {"createdAt": {TargetName: "created_at"}},
		},
	}
	compiler, err := NewProtoCompiler(schema, mapping)
	require.NoError(t, err)
	plan := planRecursiveTest(t, `query Events($filter: EventFilter) { events(filter:$filter) { createdAt } }`, `scalar DateTime
 type Event { createdAt: DateTime! }
 input EventFilter { createdAt: DateTime }
 type Query { events(filter: EventFilter): [Event!]! }`, mapping)
	program, err := compileProgram(plan, compiler.runtime)
	require.NoError(t, err)
	req := program.stages[0].fetches[0].request
	wire, err := compileWireMessageFromRequest(compiler.runtime, req)
	require.NoError(t, err)
	msg, err := wire.createProtoMessage(astjson.MustParse(`{"filter":{"createdAt":"2026-01-02T03:04:05+01:00"}}`))
	require.NoError(t, err)
	raw, err := protojson.Marshal(msg.Interface())
	require.NoError(t, err)
	require.JSONEq(t, `{"filter":{"createdAt":"2026-01-02T02:04:05Z"}}`, string(raw))
	resp := compiler.runtime.getMessageByName("QueryEventsResponse").newEmptyMessage()
	require.NoError(t, protojson.Unmarshal([]byte(`{"events":[{"createdAt":"2026-01-02T02:04:05Z"}]}`), resp.Interface()))
	value, err := newJSONBuilder(nil, mapping).marshalResponseJSON(&plan.Calls[0].Response, resp)
	require.NoError(t, err)
	require.JSONEq(t, `{"events":[{"createdAt":"2026-01-02T02:04:05Z"}]}`, string(value.MarshalTo(nil)))
}

func TestRegisteredScalarInBothEncodersAndResponse(t *testing.T) {
	desc := (&fieldmaskpb.FieldMask{}).ProtoReflect().Descriptor()
	RegisterScalar(desc, protoJSONCodec)
	t.Cleanup(func() {
		delete(scalarCodecs, desc.FullName())
		delete(scalarFiles, desc.ParentFile().Path())
	})
	compiler, err := NewProtoCompiler(`syntax = "proto3";
 package test;
 import "google/protobuf/field_mask.proto";
 message Filter { google.protobuf.FieldMask fields = 1; repeated google.protobuf.FieldMask masks = 2; }
 message FieldMask { string name = 1; }`, testWireMapping())
	require.NoError(t, err)
	runtime := compiler.runtime
	require.False(t, isScalarMessage(runtime.getMessageByName("FieldMask").desc))
	filter := runtime.getMessageByName("Filter")
	plan := &RPCMessage{Name: "Filter", Fields: RPCFields{
		{Name: "fields", JSONPath: "fields", ProtoTypeName: DataTypeBytes, Optional: true},
		{Name: "masks", JSONPath: "masks", ProtoTypeName: DataTypeBytes, Repeated: true},
	}}
	wire := compileTestWireMessage(t, runtime, compileTestProgramMessage(t, runtime, plan, filter))
	const input = `{"fields":"firstName,lastName","masks":["userId","email"]}`
	data := astjson.MustParse(input)
	msg, err := wire.createProtoMessage(data)
	require.NoError(t, err)
	raw, err := wire.createProtoWire(data)
	require.NoError(t, err)
	decoded := filter.newEmptyMessage()
	require.NoError(t, proto.Unmarshal(raw, decoded.Interface()))
	assertProtoMessageEqual(t, msg, decoded)
	result, err := newJSONBuilder(nil, testWireMapping()).marshalResponseJSON(plan, decoded)
	require.NoError(t, err)
	require.JSONEq(t, input, string(result.MarshalTo(nil)))
}
