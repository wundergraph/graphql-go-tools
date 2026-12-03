// Package grpcdatasource provides a GraphQL datasource implementation for gRPC services.
// It allows GraphQL servers to connect to gRPC backends and execute RPC calls
// as part of GraphQL query resolution.
//
// The package includes tools for parsing Protobuf definitions, building execution plans,
// and converting GraphQL queries into gRPC requests.
package grpcdatasource

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/cespare/xxhash/v2"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/metadata"
	protoref "google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/httpclient"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

type fetchResult struct {
	kind            CallKind
	responseMessage *dynamicpb.Message
	response        *astjson.Value
	responsePath    ast.Path
	entityIndexMap  entityIndexMap
	skipped         bool
	// metadata is the call's response metadata; nil when skipped.
	metadata *callMetadata
}

// Verify DataSource implements the resolve.DataSource interface
var _ resolve.DataSource = (*DataSource)(nil)

// DataSource implements the resolve.DataSource interface for gRPC services.
// It handles the conversion of GraphQL queries to gRPC requests and
// transforms the responses back to GraphQL format.
type DataSource struct {
	plan              *RPCExecutionPlan
	transport         RPCTransport
	mapping           *GRPCMapping
	federationConfigs plan.FederationFieldConfigurations
	definition        *ast.Document
	disabled          bool
	useProtoReflect   bool

	pool    *arena.Pool
	program *program
}

type DataSourceConfig struct {
	// Operation is the GraphQL operation to plan.
	Operation *ast.Document
	// Definition is the GraphQL schema of the subgraph.
	Definition *ast.Document
	// Compiler holds the compiled protobuf schema.
	Compiler *RPCCompiler
	// SubgraphName is the name of the subgraph.
	SubgraphName string
	// Mapping maps GraphQL types and fields to gRPC messages and RPCs.
	Mapping *GRPCMapping
	// FederationConfigs holds the federation field configurations.
	FederationConfigs plan.FederationFieldConfigurations
	// Disabled returns an error instead of executing the operation.
	Disabled bool
	// UseProtoReflect builds gRPC requests with protoreflect instead of wire encoding.
	UseProtoReflect bool
}

// NewDataSource creates a new datasource with the given RPCTransport.
func NewDataSource(transport RPCTransport, config DataSourceConfig) (*DataSource, error) {
	// A disabled datasource only returns an error on Load.
	// It does not need a plan or a compiled program.
	if config.Disabled {
		return &DataSource{disabled: true}, nil
	}

	if config.Compiler == nil {
		return nil, fmt.Errorf("compiler is required")
	}

	planner, err := NewPlanner(config.SubgraphName, config.Mapping, config.FederationConfigs)
	if err != nil {
		return nil, err
	}
	plan, err := planner.PlanOperation(config.Operation, config.Definition)
	if err != nil {
		return nil, err
	}
	program, err := compileProgram(plan, config.Compiler.runtime)
	if err != nil {
		return nil, err
	}

	return &DataSource{
		plan:              plan,
		transport:         transport,
		mapping:           config.Mapping,
		definition:        config.Definition,
		federationConfigs: config.FederationConfigs,
		disabled:          config.Disabled,
		useProtoReflect:   config.UseProtoReflect,
		pool:              arena.NewArenaPool(),
		program:           program,
	}, nil
}

// Load implements resolve.DataSource interface.
// It processes the input JSON data to make gRPC calls and returns
// the response data.
//
// Headers are converted to gRPC metadata and are part of gRPC calls.
//
// The input is expected to contain the necessary information to make
// a gRPC call, including service name, method name, and request data.
func (d *DataSource) Load(ctx context.Context, headers http.Header, input []byte) (data []byte, err error) {
	// If the datasource is disabled we will return an error message instead of executing the query.
	if d.disabled {
		reportResponse(ctx, headers, nil, false)
		return newJSONBuilder(nil, d.mapping).writeErrorBytes(fmt.Errorf("gRPC / connect datasource needs to be enabled to be used")), nil
	}

	// If the transport is nil we will return the following error message instead
	if d.transport == nil {
		reportResponse(ctx, headers, nil, false)
		return nil, fmt.Errorf("gRPC / connect configuration requires an rpc transport")
	}

	// convert headers to grpc metadata and attach to ctx
	if len(headers) > 0 {
		// assume that each header has exactly one value for default pairs size
		pairs := make([]string, 0, len(headers)*2)
		for headerName, headerValues := range headers {
			headerName = strings.ToLower(headerName)
			for _, v := range headerValues {
				pairs = append(pairs, headerName, v)
			}
		}
		ctx = metadata.AppendToOutgoingContext(ctx, pairs...)
	}

	var called []*callMetadata
	var ok bool
	switch d.transport.(type) {
	case *grpcTransport:
		data, called, ok, err = d.loadWithGRPC(ctx, input)
	default:
		data, called, ok, err = d.loadWithConnect(ctx, input)
	}
	reportResponse(ctx, headers, called, ok && err == nil)
	return data, err
}

// reportResponse gives the loader what an HTTP response would: request,
// headers (per call when several), and a 200/500 for cache decisions only.
func reportResponse(ctx context.Context, sent http.Header, called []*callMetadata, ok bool) {
	rc := httpclient.GetResponseContext(ctx)
	if rc == nil {
		return
	}
	// No URL to report, but readers of a request expect one.
	request := (&http.Request{Method: http.MethodPost, URL: &url.URL{}, Header: sentRequestHeaders(ctx, sent, called)}).WithContext(ctx)
	if !ok {
		rc.DecisionStatusCode = http.StatusInternalServerError
		rc.Response = &http.Response{Header: http.Header{}, Request: request}
		return
	}
	rc.DecisionStatusCode = http.StatusOK
	parts := make([]http.Header, 0, len(called))
	for _, m := range called {
		parts = append(parts, m.header)
	}
	if len(parts) > 1 {
		rc.ResponseParts = parts
	}
	rc.Response = &http.Response{Header: combinedHeaders(parts), Request: request}
}

// sentRequestHeaders is what the calls went out with: the outgoing metadata,
// context metadata included, with any value a transport saw changed after.
func sentRequestHeaders(ctx context.Context, sent http.Header, called []*callMetadata) http.Header {
	out := make(http.Header)
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		for name, values := range md {
			out[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
		}
	} else {
		out = sent.Clone()
		if out == nil {
			out = make(http.Header)
		}
	}
	for _, m := range called {
		if m.wire == nil {
			continue
		}
		// Connect sends -bin values base64 encoded: not a change.
		for name, values := range m.wire {
			if !strings.HasSuffix(strings.ToLower(name), "-bin") && !slices.Equal(out.Values(name), values) {
				out[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
			}
		}
		for name := range out {
			if !strings.HasSuffix(strings.ToLower(name), "-bin") && len(m.wire.Values(name)) == 0 {
				delete(out, name)
			}
		}
	}
	return out
}

func (d *DataSource) loadWithGRPC(ctx context.Context, input []byte) ([]byte, []*callMetadata, bool, error) {
	builder := wireRequestBuilder
	if d.useProtoReflect {
		builder = messageRequestBuilder
	}

	return d.execute(ctx, input, builder)
}

// loadWithConnect is the Connect-style load path. It walks the precompiled
// program stages (same as loadWithGRPC) but builds real protoref.Message values
// instead of raw wire bytes, so transports that need proto.Marshal /
// protojson.Marshal (e.g. the Connect client) can serialize them directly.
func (d *DataSource) loadWithConnect(ctx context.Context, input []byte) ([]byte, []*callMetadata, bool, error) {
	return d.execute(ctx, input, messageRequestBuilder)
}

// execute walks the precompiled program stages, running each stage's fetches in
// parallel via runFetch and merging their responses into a single result object.
// The only thing that varies between transports is buildRequest.
// Also returns the metadata of the calls made and whether all succeeded.
func (d *DataSource) execute(ctx context.Context, input []byte, buildRequest requestBuilder) (data []byte, called []*callMetadata, ok bool, err error) {
	var poolItems []*arena.PoolItem
	defer func() {
		d.pool.ReleaseMany(poolItems)
	}()

	item := d.acquirePoolItem(input, 0)
	poolItems = append(poolItems, item)

	value, err := astjson.ParseBytesWithArena(item.Arena, input)
	if err != nil {
		return nil, nil, false, err
	}

	if value.Exists("body") {
		value = value.Get("body")
	}

	astJsonVariables := value.Get("variables")
	builder := newJSONBuilder(item.Arena, d.mapping)

	root := astjson.ObjectValue(nil)
	callMap := make(map[int]fetchResult)
	// Calls made, in program order, for their metadata.
	var tagged []callTags

	for _, stage := range d.program.stages {
		results := make([]fetchResult, len(stage.fetches))

		errGrp, errCtx := errgroup.WithContext(ctx)

		for i, fetch := range stage.fetches {
			// Each fetch gets its own arena so the request builder and
			// marshalResponseJSON never share allocator state across goroutines.
			fetchItem := d.acquirePoolItem(input, fetch.id+1)
			poolItems = append(poolItems, fetchItem)
			fetchBuilder := newJSONBuilder(fetchItem.Arena, d.mapping)

			errGrp.Go(func() error {
				result, err := d.runFetch(
					errCtx,
					&fetch,
					fetchItem.Arena,
					fetchBuilder,
					callMap,
					astJsonVariables,
					buildRequest,
				)
				if err != nil {
					return err
				}
				results[i] = result
				return nil
			})
		}

		if err := errGrp.Wait(); err != nil {
			return builder.writeErrorBytes(err), metadataOf(tagged), false, nil
		}

		// Populate callMap and merge into root serially — no concurrent map access.
		for i, result := range results {
			callMap[stage.fetches[i].id] = result

			if result.skipped {
				continue
			}

			var positions []int
			switch result.kind {
			case CallKindResolve, CallKindRequired:
				positions, err = builder.mergeWithPath(root, result.response, result.responsePath, result.entityIndexMap)
			default:
				root, err = builder.mergeValues(root, result)
				if result.kind == CallKindEntity {
					positions = result.entityIndexMap
				}
			}
			tagged = append(tagged, callTags{metadata: result.metadata, positions: positions})
			if err != nil {
				return builder.writeErrorBytes(err), metadataOf(tagged), false, nil
			}
		}
	}

	resultValue := builder.toDataObject(root)
	flat, perEntity := cacheTags(tagged, len(getRepresentations(astJsonVariables)), d.program.answersEntities())
	builder.setCacheTags(resultValue, flat, perEntity)
	return resultValue.MarshalTo(nil), metadataOf(tagged), true, err
}

func metadataOf(calls []callTags) []*callMetadata {
	out := make([]*callMetadata, len(calls))
	for i, c := range calls {
		out[i] = c.metadata
	}
	return out
}

// runFetch executes one fetch: build request → invoke transport → marshal response → validate entity.
// The caller owns the per-fetch arena and builder so parallel callers do not share allocator state.
func (d *DataSource) runFetch(
	ctx context.Context,
	fetch *fetchProgram,
	a arena.Arena,
	fetchBuilder *jsonBuilder,
	callMap map[int]fetchResult,
	astJsonVariables *astjson.Value,
	buildRequest requestBuilder,
) (_ fetchResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			// The error is sent to the client. Do not include the panic value.
			err = errors.New("internal error during gRPC call")
		}
	}()

	request, skip, err := buildRequest(a, fetch, callMap, astJsonVariables)
	if err != nil {
		return fetchResult{}, err
	}

	if skip {
		return fetchResult{
			kind:         fetch.kind,
			responsePath: fetch.responsePath,
			skipped:      true,
		}, nil
	}

	responseMessage := dynamicpb.NewMessage(fetch.response.responseType.desc)
	ctx, md := withCallMetadata(ctx)
	if err := d.transport.Invoke(ctx, fetch.methodFullName, request, responseMessage); err != nil {
		return fetchResult{}, err
	}

	responseJson, err := fetchBuilder.marshalResponseJSON(&fetch.response.rpcMessage, responseMessage)
	if err != nil {
		return fetchResult{}, err
	}

	result := fetchResult{
		kind:            fetch.kind,
		response:        responseJson,
		responseMessage: responseMessage,
		responsePath:    fetch.responsePath,
		metadata:        md,
	}

	// A resolver below _entities only gets the entities of one type as context.
	// It uses the index map of the call it depends on to find these entities in the response.
	if fetch.kind == CallKindResolve {
		result.entityIndexMap = callMap[fetch.dependentCall.ID].entityIndexMap
	}

	// Entity and required calls only get the representations of one entity type.
	// The index map gives the position of each result in the _entities array.
	switch fetch.kind {
	case CallKindEntity:
		// The number of entities must match the number of representations of the type.
		// mergeEntities uses the index map to place each entity.
		representations := getRepresentations(astJsonVariables)
		if err := validateEntityResponse(responseJson, fetch.requestedEntityType, representations); err != nil {
			return fetchResult{}, err
		}
		result.entityIndexMap = newEntityIndexMap(fetch.requestedEntityType, representations)
	case CallKindRequired:
		// A required call only gets the representations of its own entity type.
		// mergeWithPath checks that the number of results matches.
		result.entityIndexMap = newEntityIndexMap(fetch.requestedEntityType, getRepresentations(astJsonVariables))
	}

	return result, nil
}

func (d *DataSource) acquirePoolItem(input []byte, index int) *arena.PoolItem {
	keyGen := xxhash.New()
	_, _ = keyGen.Write(input)
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(index))
	_, _ = keyGen.Write(b[:])
	key := keyGen.Sum64()
	item := d.pool.Acquire(key)
	return item
}

// requestBuilder produces the per-fetch request value passed to RPCTransport.Invoke.
// loadWithGRPC supplies wireRequestBuilder (pre-encoded bytes wrapped in PreWiredInputMessage);
// loadWithConnect supplies messageRequestBuilder (a populated protoref.Message).
type requestBuilder func(a arena.Arena, fetch *fetchProgram, callMap map[int]fetchResult, requestVariables *astjson.Value) (any, bool, error)

// entityRequestVariables returns the request variables for an entity or a required call.
// They only keep the representations of the requested entity type.
// A call without these representations has nothing to resolve, so it is skipped.
func entityRequestVariables(a arena.Arena, fetch *fetchProgram, variables *astjson.Value) (*astjson.Value, bool) {
	if fetch.requestedEntityType == "" {
		return variables, false
	}

	filtered := filterRepresentations(a, variables, fetch.requestedEntityType)
	return filtered, len(getRepresentations(filtered)) == 0
}

// wireRequestBuilder builds a pre-encoded gRPC request for the fetch, ready to be
// handed to RPCTransport.Invoke via PreWiredInputMessage.
func wireRequestBuilder(a arena.Arena, fetch *fetchProgram, callMap map[int]fetchResult, requestVariables *astjson.Value) (any, bool, error) {
	var buffer []byte
	var err error

	switch fetch.kind {
	case CallKindStandard:
		buffer, err = fetch.request.createProtoWire(requestVariables)
		if err != nil {
			return nil, false, err
		}
	case CallKindEntity, CallKindRequired:
		var skip bool
		requestVariables, skip = entityRequestVariables(a, fetch, requestVariables)
		if skip {
			return nil, true, nil
		}

		buffer, err = fetch.request.createProtoWire(requestVariables)
		if err != nil {
			return nil, false, err
		}
	case CallKindResolve:
		contextFetch, found := callMap[fetch.dependentCall.ID]
		if !found {
			return nil, false, fmt.Errorf("context fetch not found for dependent call %d", fetch.dependentCall.ID)
		}

		if contextFetch.responseMessage == nil || contextFetch.skipped {
			return nil, true, nil
		}

		buffer, err = fetch.request.createProtoWireWithContext(a, requestVariables, contextFetch.responseMessage)
		if err != nil {
			if errors.Is(err, errShouldSkip) {
				return nil, true, nil
			}

			return nil, false, err
		}
	}

	return NewPreWiredInputMessage(buffer), false, nil
}

// messageRequestBuilder is the proto-message counterpart of wireRequestBuilder. It
// dispatches on fetch.kind and returns a populated dynamicpb message ready to
// be marshaled by a Connect-style transport.
func messageRequestBuilder(a arena.Arena, fetch *fetchProgram, callMap map[int]fetchResult, requestVariables *astjson.Value) (any, bool, error) {
	var message protoref.Message
	var err error

	switch fetch.kind {
	case CallKindStandard:
		message, err = fetch.request.createProtoMessage(requestVariables)
		if err != nil {
			return nil, false, err
		}
	case CallKindEntity, CallKindRequired:
		var skip bool
		requestVariables, skip = entityRequestVariables(a, fetch, requestVariables)
		if skip {
			return nil, true, nil
		}

		message, err = fetch.request.createProtoMessage(requestVariables)
		if err != nil {
			return nil, false, err
		}
	case CallKindResolve:
		contextFetch, found := callMap[fetch.dependentCall.ID]
		if !found {
			return nil, false, fmt.Errorf("context fetch not found for dependent call %d", fetch.dependentCall.ID)
		}

		if contextFetch.responseMessage == nil || contextFetch.skipped {
			return nil, true, nil
		}

		message, err = fetch.request.createProtoMessageWithContext(a, requestVariables, contextFetch.responseMessage)
		if err != nil {
			if errors.Is(err, errShouldSkip) {
				return nil, true, nil
			}
			return nil, false, err
		}
	}

	return message, false, nil
}

// LoadWithFiles implements resolve.DataSource interface.
// Similar to Load, but handles file uploads if needed.
//
// Note: File uploads are typically not part of gRPC, so this method
// might not be applicable for most gRPC use cases.
//
// Currently unimplemented.
func (d *DataSource) LoadWithFiles(ctx context.Context, headers http.Header, input []byte, files []*httpclient.FileUpload) (data []byte, err error) {
	panic("unimplemented")
}
