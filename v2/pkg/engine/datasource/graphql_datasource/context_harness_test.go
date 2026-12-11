package graphql_datasource

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wundergraph/astjson"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astnormalization"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astvalidation"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/postprocess"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafeparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/operationreport"
)

// ctxRequest is one upstream request that a recording subgraph received.
type ctxRequest struct {
	Query     string          `json:"query"`
	Variables json.RawMessage `json:"variables"`
}

// calls describes each active occurrence of a field in the upstream query as
// "<argument>=<value> ... reps=<representations>". The representations are those of the
// enclosing _entities field. The description does not depend on aliases, variable names,
// or on how many groups one request carries.
func (r ctxRequest) calls(t *testing.T, field string, arguments ...string) []string {
	t.Helper()
	document, report := astparser.ParseGraphqlDocumentString(r.Query)
	require.False(t, report.HasErrors(), "upstream query %q: %s", r.Query, report.Error())
	variables := map[string]any{}
	if len(r.Variables) > 0 {
		require.NoError(t, json.Unmarshal(r.Variables, &variables))
	}
	walk := &ctxCallWalk{document: &document, variables: variables, field: field, arguments: arguments}
	walk.selectionSet(document.OperationDefinitions[0].SelectionSet, "")
	return walk.out
}

type ctxCallWalk struct {
	document  *ast.Document
	variables map[string]any
	field     string
	arguments []string
	out       []string
}

func (w *ctxCallWalk) selectionSet(set int, representations string) {
	for _, ref := range w.document.SelectionSets[set].SelectionRefs {
		selection := w.document.Selections[ref]
		switch selection.Kind {
		case ast.SelectionKindInlineFragment:
			fragment := w.document.InlineFragments[selection.Ref]
			if ctxActive(w.document, fragment.Directives.Refs, w.variables) {
				w.selectionSet(fragment.SelectionSet, representations)
			}
		case ast.SelectionKindField:
			if !ctxActive(w.document, w.document.Fields[selection.Ref].Directives.Refs, w.variables) {
				continue
			}
			args := ctxArgumentValues(w.document, selection.Ref, w.variables)
			name := w.document.FieldNameString(selection.Ref)
			if name == "_entities" {
				representations = ctxCompact(args["representations"])
			}
			if name == w.field {
				parts := make([]string, 0, len(w.arguments)+1)
				for _, argument := range w.arguments {
					value, ok := args[argument]
					if !ok {
						parts = append(parts, argument+"=<absent>")
						continue
					}
					parts = append(parts, argument+"="+ctxCompact(value))
				}
				if representations != "" {
					parts = append(parts, "reps="+representations)
				}
				w.out = append(w.out, strings.Join(parts, " "))
			}
			if set, ok := w.document.FieldSelectionSet(selection.Ref); ok {
				w.selectionSet(set, representations)
			}
		}
	}
}

// ctxActive evaluates @include and @skip.
func ctxActive(document *ast.Document, directives []int, variables map[string]any) bool {
	for _, ref := range directives {
		name := document.DirectiveNameString(ref)
		if name != "include" && name != "skip" {
			continue
		}
		value, ok := document.DirectiveArgumentValueByName(ref, []byte("if"))
		if !ok {
			continue
		}
		condition := false
		switch value.Kind {
		case ast.ValueKindBoolean:
			condition = bool(document.BooleanValue(value.Ref))
		case ast.ValueKindVariable:
			condition, _ = variables[document.VariableValueNameString(value.Ref)].(bool)
		}
		if (name == "include") != condition {
			return false
		}
	}
	return true
}

// ctxArgumentValues returns the arguments of a field with their variables resolved.
func ctxArgumentValues(document *ast.Document, field int, variables map[string]any) map[string]any {
	args := map[string]any{}
	for _, ref := range document.FieldArguments(field) {
		value := document.ArgumentValue(ref)
		name := document.ArgumentNameString(ref)
		if value.Kind == ast.ValueKindVariable {
			if v, ok := variables[document.VariableValueNameString(value.Ref)]; ok {
				args[name] = v
			}
			continue
		}
		raw, err := document.ValueToJSON(value)
		if err != nil {
			continue
		}
		var decoded any
		if json.Unmarshal(raw, &decoded) == nil {
			args[name] = decoded
		}
	}
	return args
}

func ctxCompact(value any) string {
	out, err := json.Marshal(value)
	if err != nil {
		return "<invalid>"
	}
	return string(out)
}

// variableType returns the declared type of the variable that an argument of a field uses.
func (r ctxRequest) variableType(t *testing.T, field, argument string) string {
	t.Helper()
	document, report := astparser.ParseGraphqlDocumentString(r.Query)
	require.False(t, report.HasErrors(), report.Error())
	for ref := range document.Fields {
		if document.FieldNameString(ref) != field {
			continue
		}
		for _, arg := range document.FieldArguments(ref) {
			v := document.ArgumentValue(arg)
			if document.ArgumentNameString(arg) != argument || v.Kind != ast.ValueKindVariable {
				continue
			}
			name := document.VariableValueNameString(v.Ref)
			for i := range document.VariableDefinitions {
				if document.VariableValueNameString(document.VariableDefinitions[i].VariableValue.Ref) == name {
					typeName, err := document.PrintTypeBytes(document.VariableDefinitions[i].Type, nil)
					require.NoError(t, err)
					return string(typeName)
				}
			}
		}
	}
	return "<no variable>"
}

// ctxSubgraph is one recording subgraph of an end-to-end context fixture.
type ctxSubgraph struct {
	name       string
	sdl        string
	rootNodes  []plan.TypeField
	childNodes []plan.TypeField
	keys       plan.FederationFieldConfigurations
	requires   plan.FederationFieldConfigurations
	providers  []plan.ContextProvider
	arguments  []plan.ContextArgument
	// respond returns the response body for a request. It can block to reorder responses.
	respond func(t *testing.T, request ctxRequest) string
	// headers are added to each response, for example Cache-Control for the response cache.
	headers map[string]string
	// events are the root objects of the subscription events, answered in order
	// against the upstream subscription query.
	events []ctxObject
}

// ctxSubscriptionClient answers a subscription with one update per event, then completes.
type ctxSubscriptionClient struct {
	t      *testing.T
	g      *ctxGateway
	name   string
	events []ctxObject
}

func (c *ctxSubscriptionClient) Subscribe(_ *resolve.Context, options GraphQLSubscriptionOptions, updater resolve.SubscriptionUpdater) error {
	request := ctxRequest{Query: options.Body.Query, Variables: options.Body.Variables}
	c.g.mu.Lock()
	c.g.requests[c.name] = append(c.g.requests[c.name], request)
	c.g.mu.Unlock()
	go func() {
		for _, event := range c.events {
			updater.Update([]byte(ctxExecutor{root: event}.respond(c.t, request)), nil)
		}
		updater.Complete()
		updater.Done()
	}()
	return nil
}

// ctxGateway plans, postprocesses and resolves operations against recording subgraphs.
type ctxGateway struct {
	t           *testing.T
	definition  string
	fields      plan.FieldConfigurations
	subgraphs   []ctxSubgraph
	urls        map[string]string
	postprocess []postprocess.ProcessorOption
	// configure adjusts each request context, for example to set a response cache or tracing.
	configure func(ctx *resolve.Context)

	// extractedVariables holds the client variables that normalization extracted from the last operation.
	extractedVariables []byte

	mu       sync.Mutex
	requests map[string][]ctxRequest
	// events holds "start <subgraph>" and "end <subgraph>" in the order the subgraphs saw them.
	events []string
}

// timeline returns the start and end events of all subgraph requests in order.
func (g *ctxGateway) timeline() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.events...)
}

func newCtxGateway(t *testing.T, definition string, subgraphs ...ctxSubgraph) *ctxGateway {
	t.Helper()
	g := &ctxGateway{
		t:          t,
		definition: definition,
		subgraphs:  subgraphs,
		urls:       map[string]string{},
		requests:   map[string][]ctxRequest{},
	}
	for i := range subgraphs {
		subgraph := subgraphs[i]
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var request ctxRequest
			if err := json.Unmarshal(body, &request); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			g.mu.Lock()
			g.requests[subgraph.name] = append(g.requests[subgraph.name], request)
			g.events = append(g.events, "start "+subgraph.name)
			g.mu.Unlock()
			response := `{"data":null,"errors":[{"message":"no responder"}]}`
			if subgraph.respond != nil {
				response = subgraph.respond(t, request)
			}
			g.mu.Lock()
			g.events = append(g.events, "end "+subgraph.name)
			g.mu.Unlock()
			for name, value := range subgraph.headers {
				w.Header().Set(name, value)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(response))
		}))
		t.Cleanup(server.Close)
		g.urls[subgraph.name] = server.URL
	}
	return g
}

// dataSources constructs one data source configuration for each subgraph.
func (g *ctxGateway) dataSources() ([]plan.DataSource, error) {
	out := make([]plan.DataSource, 0, len(g.subgraphs))
	for _, s := range g.subgraphs {
		input := ConfigurationInput{
			Fetch: &FetchConfiguration{URL: g.urls[s.name]},
			SchemaConfiguration: mustSchema(g.t, &FederationConfiguration{
				Enabled:    true,
				ServiceSDL: s.sdl,
			}, s.sdl),
		}
		if s.events != nil {
			input.Subscription = &SubscriptionConfiguration{URL: g.urls[s.name]}
		}
		config, err := NewConfiguration(input)
		if err != nil {
			return nil, err
		}
		ds, err := plan.NewDataSourceConfiguration[Configuration](s.name, &Factory[Configuration]{
			executionContext:   context.Background(),
			httpClient:         http.DefaultClient,
			subscriptionClient: &ctxSubscriptionClient{t: g.t, g: g, name: s.name, events: s.events},
		}, &plan.DataSourceMetadata{
			RootNodes:  s.rootNodes,
			ChildNodes: s.childNodes,
			FederationMetaData: plan.FederationMetaData{
				Keys:             s.keys,
				Requires:         s.requires,
				ContextProviders: s.providers,
				ContextArguments: s.arguments,
			},
		}, config)
		if err != nil {
			return nil, err
		}
		out = append(out, ds)
	}
	return out, nil
}

// plan returns the postprocessed plan of the operation, or the planning error.
func (g *ctxGateway) plan(operation string) (plan.Plan, error) {
	g.t.Helper()
	dataSources, err := g.dataSources()
	require.NoError(g.t, err)

	definition := unsafeparser.ParseGraphqlDocumentString(g.definition)
	require.NoError(g.t, asttransform.MergeDefinitionWithBaseSchema(&definition))
	document := unsafeparser.ParseGraphqlDocumentString(operation)

	var report operationreport.Report
	astnormalization.NewWithOpts(
		astnormalization.WithExtractVariables(),
		astnormalization.WithInlineFragmentSpreads(),
		astnormalization.WithRemoveFragmentDefinitions(),
		astnormalization.WithRemoveUnusedVariables(),
		astnormalization.WithEnableDefer(),
	).NormalizeOperation(&document, &definition, &report)
	require.False(g.t, report.HasErrors(), report.Error())
	astvalidation.DefaultOperationValidator().Validate(&document, &definition, &report)
	require.False(g.t, report.HasErrors(), report.Error())

	planner, err := plan.NewPlanner(plan.Configuration{
		DataSources:                  dataSources,
		Fields:                       g.fields,
		DisableResolveFieldPositions: true,
	})
	require.NoError(g.t, err)
	result := planner.Plan(&document, &definition, "", &report)
	if report.HasErrors() {
		return nil, &report
	}
	postprocess.NewProcessor(g.postprocess...).Process(result)
	g.extractedVariables = document.Input.Variables
	return result, nil
}

// execute runs a query or a mutation and returns the client response.
func (g *ctxGateway) execute(operation string) string {
	g.t.Helper()
	p, err := g.plan(operation)
	require.NoError(g.t, err)
	response, ok := p.(*plan.SynchronousResponsePlan)
	require.True(g.t, ok, "expected a synchronous plan, got %T", p)

	var out bytes.Buffer
	_, err = g.resolver().ResolveGraphQLResponse(g.resolveContext(), response.Response, nil, &out)
	require.NoError(g.t, err)
	return out.String()
}

// executeDefer runs an operation with @defer and returns each flushed payload.
func (g *ctxGateway) executeDefer(operation string) []string {
	g.t.Helper()
	p, err := g.plan(operation)
	require.NoError(g.t, err)
	response, ok := p.(*plan.DeferResponsePlan)
	require.True(g.t, ok, "expected a defer plan, got %T", p)

	writer := &ctxDeferWriter{}
	_, err = g.resolver().ResolveGraphQLDeferResponse(g.resolveContext(), response.Response, writer)
	require.NoError(g.t, err)
	return writer.payloads
}

// executeSubscription runs a subscription until its source completes and returns each
// client message, in order.
func (g *ctxGateway) executeSubscription(operation string) []string {
	g.t.Helper()
	p, err := g.plan(operation)
	require.NoError(g.t, err)
	response, ok := p.(*plan.SubscriptionResponsePlan)
	require.True(g.t, ok, "expected a subscription plan, got %T", p)

	writer := &ctxSubscriptionWriter{done: make(chan struct{})}
	require.NoError(g.t, g.resolver().ResolveGraphQLSubscription(g.resolveContext(), response.Response, writer))
	select {
	case <-writer.done:
	case <-time.After(10 * time.Second):
		require.FailNow(g.t, "the subscription did not complete")
	}
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.messages
}

type ctxSubscriptionWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	messages []string
	once     sync.Once
	done     chan struct{}
}

func (w *ctxSubscriptionWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *ctxSubscriptionWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.messages = append(w.messages, w.buf.String())
	w.buf.Reset()
	return nil
}

func (w *ctxSubscriptionWriter) Complete() { w.once.Do(func() { close(w.done) }) }

// Heartbeat records nothing, so that the messages hold only events.
func (w *ctxSubscriptionWriter) Heartbeat() error { return nil }

func (w *ctxSubscriptionWriter) Error(data []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.messages = append(w.messages, "error: "+string(data))
}

func (g *ctxGateway) resolver() *resolve.Resolver {
	ctx, cancel := context.WithCancel(context.Background())
	g.t.Cleanup(cancel)
	return resolve.New(ctx, resolve.ResolverOptions{
		MaxConcurrency:               32,
		PropagateSubgraphErrors:      true,
		SubgraphErrorPropagationMode: resolve.SubgraphErrorPropagationModePassThrough,
		AllowedSubgraphErrorFields:   []string{"message", "path"},
	})
}

func (g *ctxGateway) resolveContext() *resolve.Context {
	ctx := resolve.NewContext(context.Background())
	if len(g.extractedVariables) > 0 {
		ctx.Variables = astjson.MustParseBytes(g.extractedVariables)
	}
	if g.configure != nil {
		g.configure(ctx)
	}
	return ctx
}

// recorded returns the requests that a subgraph received, sorted by their variables.
func (g *ctxGateway) recorded(subgraph string) []ctxRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := append([]ctxRequest(nil), g.requests[subgraph]...)
	sort.SliceStable(out, func(i, j int) bool { return string(out[i].Variables) < string(out[j].Variables) })
	return out
}

// reset forgets the recorded requests.
func (g *ctxGateway) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests = map[string][]ctxRequest{}
	g.events = nil
}

type ctxDeferWriter struct {
	buf      bytes.Buffer
	payloads []string
}

func (w *ctxDeferWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func (w *ctxDeferWriter) Flush(bool) error {
	w.payloads = append(w.payloads, w.buf.String())
	w.buf.Reset()
	return nil
}

func (w *ctxDeferWriter) Complete() {}

// calls returns the sorted calls of a field across all requests of a subgraph.
// See ctxRequest.calls for the format.
func (g *ctxGateway) calls(subgraph, field string, arguments ...string) []string {
	g.t.Helper()
	var out []string
	for _, request := range g.recorded(subgraph) {
		out = append(out, request.calls(g.t, field, arguments...)...)
	}
	sort.Strings(out)
	return out
}

// ctxObject is a subgraph object. A value can be a scalar, a ctxObject, a []any,
// a ctxResolver for a field with arguments, or a ctxFieldError.
type ctxObject map[string]any

// ctxResolver computes a field value from its upstream arguments.
type ctxResolver func(args map[string]any) any

// ctxFieldError makes a field null and adds a GraphQL error at its path.
type ctxFieldError string

// ctxAbsent leaves a field out of the subgraph response without an error.
var ctxAbsent = ctxAbsentField{}

type ctxAbsentField struct{}

// ctxExecutor answers upstream requests from data, so that the tests do not depend on
// the aliases or the field order that the planner chooses.
type ctxExecutor struct {
	root ctxObject
	// entity returns the object of a representation, or nil for a null entity.
	entity func(representation ctxObject) ctxObject
}

func (e ctxExecutor) respond(t *testing.T, request ctxRequest) string {
	t.Helper()
	document, report := astparser.ParseGraphqlDocumentString(request.Query)
	require.False(t, report.HasErrors(), "upstream query %q: %s", request.Query, report.Error())
	var variables map[string]any
	if len(request.Variables) > 0 {
		require.NoError(t, json.Unmarshal(request.Variables, &variables))
	}
	run := &ctxExecution{document: &document, variables: variables, entity: e.entity}
	data := run.selectionSet(document.OperationDefinitions[0].SelectionSet, e.root, nil)
	response := map[string]any{"data": data}
	if len(run.errors) > 0 {
		response["errors"] = run.errors
	}
	out, err := json.Marshal(response)
	require.NoError(t, err)
	return string(out)
}

type ctxExecution struct {
	document  *ast.Document
	variables map[string]any
	entity    func(representation ctxObject) ctxObject
	errors    []map[string]any
}

func (x *ctxExecution) selectionSet(set int, object ctxObject, path []any) map[string]any {
	out := map[string]any{}
	x.collect(set, object, path, out)
	return out
}

func (x *ctxExecution) collect(set int, object ctxObject, path []any, out map[string]any) {
	for _, ref := range x.document.SelectionSets[set].SelectionRefs {
		selection := x.document.Selections[ref]
		switch selection.Kind {
		case ast.SelectionKindInlineFragment:
			fragment := x.document.InlineFragments[selection.Ref]
			if !ctxActive(x.document, fragment.Directives.Refs, x.variables) {
				continue
			}
			condition := x.document.InlineFragmentTypeConditionNameString(selection.Ref)
			if condition == "" || condition == object["__typename"] {
				x.collect(fragment.SelectionSet, object, path, out)
			}
		case ast.SelectionKindField:
			if !ctxActive(x.document, x.document.Fields[selection.Ref].Directives.Refs, x.variables) {
				continue
			}
			name := x.document.FieldNameString(selection.Ref)
			key := x.document.FieldAliasOrNameString(selection.Ref)
			fieldPath := append(append([]any(nil), path...), key)
			args := ctxArgumentValues(x.document, selection.Ref, x.variables)
			var value any
			if name == "_entities" {
				value = x.entities(args)
			} else {
				value = object[name]
			}
			if resolver, ok := value.(ctxResolver); ok {
				value = resolver(args)
			}
			if value == ctxAbsent {
				continue
			}
			set, hasSelections := x.document.FieldSelectionSet(selection.Ref)
			out[key] = x.complete(value, set, hasSelections, fieldPath)
		}
	}
}

func (x *ctxExecution) complete(value any, set int, hasSelections bool, path []any) any {
	switch v := value.(type) {
	case ctxFieldError:
		x.errors = append(x.errors, map[string]any{"message": string(v), "path": path})
		return nil
	case ctxObject:
		if !hasSelections {
			return v
		}
		return x.selectionSet(set, v, path)
	case []any:
		items := make([]any, len(v))
		for i := range v {
			items[i] = x.complete(v[i], set, hasSelections, append(append([]any(nil), path...), i))
		}
		return items
	case []ctxObject:
		items := make([]any, len(v))
		for i := range v {
			items[i] = x.complete(v[i], set, hasSelections, append(append([]any(nil), path...), i))
		}
		return items
	default:
		return v
	}
}

func (x *ctxExecution) entities(args map[string]any) any {
	representations, _ := args["representations"].([]any)
	out := make([]any, len(representations))
	for i, representation := range representations {
		fields, _ := representation.(map[string]any)
		if entity := x.entity(ctxObject(fields)); entity != nil {
			out[i] = entity
		}
	}
	return out
}
