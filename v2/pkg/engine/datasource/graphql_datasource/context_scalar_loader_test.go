package graphql_datasource

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wundergraph/astjson"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/caching"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

// The loader fixture extends the scalar fixture with a non-contextual Wallet.label, a
// non-null contextual Wallet.strict, an independent profiles subgraph, a dependent
// summaries subgraph that requires the contextual quote, and an orders subgraph with
// mutation roots.

const ctxLoaderDefinition = `
	type Query {
		employees(group: String): [Employee]
	}
	type Mutation {
		place: OrderPayload
		audit: OrderPayload
	}
	type Subscription {
		employeeUpdated: Employee
	}
	type OrderPayload {
		employee: Employee
	}
	type Employee {
		id: ID!
		tier: String
		nickname: String
		wallet: Wallet
	}
	type Wallet {
		id: ID!
		quote: String
		strict: String!
		label: String
		summary: String
	}`

const ctxLoaderEmployeesSDL = `
	type Query {
		employees(group: String): [Employee]
	}
	type Subscription {
		employeeUpdated: Employee
	}
	type Employee @key(fields: "id") {
		id: ID!
		tier: String
		wallet: Wallet
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
	}`

const ctxLoaderQuotesSDL = `
	type Wallet @key(fields: "id") {
		id: ID!
		quote(tier: String): String
		strict(tier: String): String!
		label: String
	}`

const ctxLoaderProfilesSDL = `
	type Employee @key(fields: "id") {
		id: ID!
		nickname: String
	}`

const ctxLoaderSummariesSDL = `
	type Wallet @key(fields: "id") {
		id: ID!
		quote: String @external
		summary: String @requires(fields: "quote")
	}`

const ctxLoaderOrdersSDL = `
	type Query {
		unused: String
	}
	type Mutation {
		place: OrderPayload
		audit: OrderPayload
	}
	type OrderPayload {
		employee: Employee
	}
	type Employee @key(fields: "id") {
		id: ID!
		tier: String
		wallet: Wallet
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
	}`

func ctxLoaderBindings() []plan.ContextArgument {
	strict := ctxQuoteBinding()
	strict.FieldName = "strict"
	return []plan.ContextArgument{ctxQuoteBinding(), strict}
}

// ctxLoaderEmployees answers Query.employees by the client argument "group".
func ctxLoaderEmployees(byGroup func(group string) []any) ctxSubgraph {
	subgraph := ctxEmployeesSubgraph()
	subgraph.sdl = ctxLoaderEmployeesSDL
	subgraph.rootNodes = append(subgraph.rootNodes, plan.TypeField{TypeName: "Subscription", FieldNames: []string{"employeeUpdated"}})
	subgraph.respond = ctxExecutor{root: ctxObject{
		"employees": ctxResolver(func(args map[string]any) any {
			group, _ := args["group"].(string)
			return byGroup(group)
		}),
	}}.respond
	return subgraph
}

func ctxLoaderEmployeeList(employees ...ctxObject) func(string) []any {
	return func(string) []any {
		list := make([]any, len(employees))
		for i := range employees {
			list[i] = employees[i]
		}
		return list
	}
}

type ctxLoaderQuotesOptions struct {
	// value computes quote and strict for a wallet from the upstream arguments.
	value func(id string, args map[string]any) any
	// nullEntity makes the entity of a wallet null and adds an error at its path.
	nullEntity func(id string) bool
	// before runs when a request arrives, before the response is built.
	before func(t *testing.T, request ctxRequest)
}

func ctxLoaderQuotes(options ctxLoaderQuotesOptions) ctxSubgraph {
	subgraph := ctxQuotesSubgraph(ctxLoaderBindings()...)
	subgraph.sdl = ctxLoaderQuotesSDL
	subgraph.rootNodes = []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id", "quote", "strict", "label"}}}
	value := options.value
	if value == nil {
		value = func(_ string, args map[string]any) any {
			if tier, ok := args["tier"].(string); ok {
				return tier
			}
			return "UNSET"
		}
	}
	resolver := func(id string) ctxResolver {
		return func(args map[string]any) any { return value(id, args) }
	}
	executor := ctxExecutor{entity: func(representation ctxObject) ctxObject {
		id, _ := representation["id"].(string)
		if options.nullEntity != nil && options.nullEntity(id) {
			return nil
		}
		return ctxObject{
			"__typename": "Wallet",
			"id":         id,
			"quote":      resolver(id),
			"strict":     resolver(id),
			"label":      "L:" + id,
		}
	}}
	subgraph.respond = func(t *testing.T, request ctxRequest) string {
		if options.before != nil {
			options.before(t, request)
		}
		body := executor.respond(t, request)
		if options.nullEntity == nil {
			return body
		}
		var response struct {
			Data   map[string]any   `json:"data"`
			Errors []map[string]any `json:"errors"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &response))
		for key, value := range response.Data {
			items, ok := value.([]any)
			if !ok {
				continue
			}
			for i, item := range items {
				if item == nil {
					response.Errors = append(response.Errors, map[string]any{"message": "entity failed", "path": []any{key, i}})
				}
			}
		}
		out, err := json.Marshal(response)
		require.NoError(t, err)
		return string(out)
	}
	return subgraph
}

func ctxLoaderProfiles() ctxSubgraph {
	return ctxSubgraph{
		name:      "profiles",
		sdl:       ctxLoaderProfilesSDL,
		rootNodes: []plan.TypeField{{TypeName: "Employee", FieldNames: []string{"id", "nickname"}}},
		keys:      plan.FederationFieldConfigurations{{TypeName: "Employee", SelectionSet: "id"}},
		respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
			return ctxObject{"__typename": "Employee", "id": representation["id"], "nickname": fmt.Sprintf("N:%v", representation["id"])}
		}}.respond,
	}
}

func ctxLoaderSummaries() ctxSubgraph {
	return ctxSubgraph{
		name: "summaries",
		sdl:  ctxLoaderSummariesSDL,
		rootNodes: []plan.TypeField{
			{TypeName: "Wallet", FieldNames: []string{"id", "summary"}, ExternalFieldNames: []string{"quote"}},
		},
		keys:     plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
		requires: plan.FederationFieldConfigurations{{TypeName: "Wallet", FieldName: "summary", SelectionSet: "quote"}},
		respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
			return ctxObject{"__typename": "Wallet", "id": representation["id"], "summary": fmt.Sprintf("S:%v", representation["quote"])}
		}}.respond,
	}
}

func ctxLoaderOrders(employee ctxObject) ctxSubgraph {
	payload := ctxObject{"employee": employee}
	return ctxSubgraph{
		name: "orders",
		sdl:  ctxLoaderOrdersSDL,
		rootNodes: []plan.TypeField{
			{TypeName: "Mutation", FieldNames: []string{"place", "audit"}},
			{TypeName: "Employee", FieldNames: []string{"id", "tier", "wallet"}},
		},
		childNodes: []plan.TypeField{
			{TypeName: "OrderPayload", FieldNames: []string{"employee"}},
			{TypeName: "Wallet", FieldNames: []string{"id"}},
		},
		keys: plan.FederationFieldConfigurations{
			{TypeName: "Employee", SelectionSet: "id"},
			{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
		},
		respond: ctxExecutor{root: ctxObject{"place": payload, "audit": payload}}.respond,
	}
}

func newCtxLoaderGateway(t *testing.T, subgraphs ...ctxSubgraph) *ctxGateway {
	g := newCtxGateway(t, ctxLoaderDefinition, subgraphs...)
	g.fields = plan.FieldConfigurations{{
		TypeName:  "Query",
		FieldName: "employees",
		Arguments: plan.ArgumentsConfigurations{{Name: "group", SourceType: plan.FieldArgumentSource}},
	}}
	return g
}

type ctxLoaderError struct {
	Message string `json:"message"`
	Path    []any  `json:"path"`
}

// ctxLoaderSplit separates a client response into its compact data and its errors.
func ctxLoaderSplit(t *testing.T, out string) (string, []ctxLoaderError) {
	t.Helper()
	var response struct {
		Data   json.RawMessage  `json:"data"`
		Errors []ctxLoaderError `json:"errors"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response), out)
	var data bytes.Buffer
	require.NoError(t, json.Compact(&data, response.Data), out)
	return data.String(), response.Errors
}

// ctxLoaderNoInternalNames fails when an error path or message exposes a planner name.
func ctxLoaderNoInternalNames(t *testing.T, errors []ctxLoaderError) {
	t.Helper()
	for _, e := range errors {
		encoded, err := json.Marshal(e)
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), "__internal", "error %s", encoded)
	}
}

func ctxLoaderTiers(g *ctxGateway) []string {
	return g.calls("quotes", "quote", "tier")
}

func TestContextScalarLoader(t *testing.T) {
	const query = `{ employees { wallet { id quote } } }`

	t.Run("result order is independent of response completion order", func(t *testing.T) {
		released := make(chan struct{})
		var release sync.Once
		quotes := ctxLoaderQuotes(ctxLoaderQuotesOptions{before: func(t *testing.T, request ctxRequest) {
			calls := request.calls(t, "quote", "tier")
			onlyFree := len(calls) > 0
			for _, call := range calls {
				if strings.HasPrefix(call, `tier="PRO"`) {
					release.Do(func() { close(released) })
				}
				if !strings.HasPrefix(call, `tier="FREE"`) {
					onlyFree = false
				}
			}
			if onlyFree {
				select {
				case <-released:
				case <-time.After(3 * time.Second):
				}
			}
		}})
		g := newCtxLoaderGateway(t,
			ctxLoaderEmployees(ctxLoaderEmployeeList(
				ctxEmployee("e1", "FREE", "w1"),
				ctxEmployee("e2", "PRO", "w1"),
				ctxEmployee("e3", "FREE", "w1"),
			)),
			quotes,
		)
		out := g.execute(query)
		assert.Equal(t, `{"data":{"employees":[{"wallet":{"id":"w1","quote":"FREE"}},{"wallet":{"id":"w1","quote":"PRO"}},{"wallet":{"id":"w1","quote":"FREE"}}]}}`, out)
		assert.Equal(t, []string{
			`tier="FREE" reps=[{"__typename":"Wallet","id":"w1"}]`,
			`tier="PRO" reps=[{"__typename":"Wallet","id":"w1"}]`,
		}, ctxLoaderTiers(g))
	})

	t.Run("equal wallets with different tiers keep their own quote", func(t *testing.T) {
		newGateway := func(t *testing.T) *ctxGateway {
			return newCtxLoaderGateway(t,
				ctxLoaderEmployees(ctxLoaderEmployeeList(
					ctxEmployee("e1", "FREE", "w1"),
					ctxEmployee("e2", "PRO", "w1"),
				)),
				ctxLoaderQuotes(ctxLoaderQuotesOptions{}),
			)
		}
		t.Run("the second write preserves the first quote and merges the unrelated field", func(t *testing.T) {
			g := newGateway(t)
			out := g.execute(`{ employees { wallet { id quote label } } }`)
			assert.Equal(t, `{"data":{"employees":[{"wallet":{"id":"w1","quote":"FREE","label":"L:w1"}},{"wallet":{"id":"w1","quote":"PRO","label":"L:w1"}}]}}`, out)
			assert.Equal(t, []string{
				`tier="FREE" reps=[{"__typename":"Wallet","id":"w1"}]`,
				`tier="PRO" reps=[{"__typename":"Wallet","id":"w1"}]`,
			}, ctxLoaderTiers(g))
		})
		t.Run("control without a contextual field merges the unrelated field for both", func(t *testing.T) {
			g := newGateway(t)
			out := g.execute(`{ employees { wallet { id label } } }`)
			assert.Equal(t, `{"data":{"employees":[{"wallet":{"id":"w1","label":"L:w1"}},{"wallet":{"id":"w1","label":"L:w1"}}]}}`, out)
			assert.Empty(t, ctxLoaderTiers(g))
		})
	})

	t.Run("a failed provider is skipped beside a healthy provider and an explicit null", func(t *testing.T) {
		g := newCtxLoaderGateway(t,
			ctxLoaderEmployees(ctxLoaderEmployeeList(
				ctxEmployee("e1", ctxFieldError("tier failed"), "w1"),
				ctxEmployee("e2", "PRO", "w2"),
				ctxEmployee("e3", nil, "w3"),
			)),
			ctxLoaderQuotes(ctxLoaderQuotesOptions{}),
		)
		out := g.execute(`{ employees { id wallet { id quote } } }`)
		data, errors := ctxLoaderSplit(t, out)
		assert.Equal(t, `{"employees":[{"id":"e1","wallet":{"id":"w1","quote":null}},{"id":"e2","wallet":{"id":"w2","quote":"PRO"}},{"id":"e3","wallet":{"id":"w3","quote":"UNSET"}}]}`, data)
		assert.NotEmpty(t, errors, out)
		ctxLoaderNoInternalNames(t, errors)
		assert.Equal(t, []string{
			`tier="PRO" reps=[{"__typename":"Wallet","id":"w2"}]`,
			`tier=null reps=[{"__typename":"Wallet","id":"w3"}]`,
		}, ctxLoaderTiers(g))
	})

	t.Run("a consumer group that fails after its provider succeeded does not stop healthy groups and independent fetches", func(t *testing.T) {
		g := newCtxLoaderGateway(t,
			ctxLoaderEmployees(ctxLoaderEmployeeList(
				ctxEmployee("e1", "FREE", "w1"),
				ctxEmployee("e2", "PRO", "w2"),
			)),
			ctxLoaderQuotes(ctxLoaderQuotesOptions{value: func(id string, args map[string]any) any {
				if args["tier"] == "FREE" {
					return ctxFieldError("quote failed")
				}
				return args["tier"]
			}}),
			ctxLoaderProfiles(),
		)
		out := g.execute(`{ employees { id nickname wallet { id quote } } }`)
		data, errors := ctxLoaderSplit(t, out)
		assert.Equal(t, `{"employees":[{"id":"e1","nickname":"N:e1","wallet":{"id":"w1","quote":null}},{"id":"e2","nickname":"N:e2","wallet":{"id":"w2","quote":"PRO"}}]}`, data)
		assert.NotEmpty(t, errors, out)
		ctxLoaderNoInternalNames(t, errors)
	})

	t.Run("a failed representation does not stop the surviving representation of its context group", func(t *testing.T) {
		g := newCtxLoaderGateway(t,
			ctxLoaderEmployees(ctxLoaderEmployeeList(
				ctxEmployee("e1", "PRO", "w1"),
				ctxEmployee("e2", "PRO", "w2"),
			)),
			ctxLoaderQuotes(ctxLoaderQuotesOptions{nullEntity: func(id string) bool { return id == "w1" }}),
			ctxLoaderSummaries(),
		)
		out := g.execute(`{ employees { wallet { id quote summary } } }`)
		data, errors := ctxLoaderSplit(t, out)
		assert.Contains(t, data, `{"id":"w2","quote":"PRO","summary":"S:PRO"}`, out)
		assert.NotEmpty(t, errors, out)
		ctxLoaderNoInternalNames(t, errors)
		assert.Equal(t, []string{`reps=[{"__typename":"Wallet","id":"w2","quote":"PRO"}]`}, g.calls("summaries", "summary"))
	})
}

func TestContextScalarLoaderIntegration(t *testing.T) {
	t.Run("hidden fields stay out of client data and the upstream argument uses the original tier", func(t *testing.T) {
		g := newCtxLoaderGateway(t,
			ctxLoaderEmployees(ctxLoaderEmployeeList(ctxEmployee("e1", "FREE", "w1"))),
			ctxLoaderQuotes(ctxLoaderQuotesOptions{}),
		)
		out := g.execute(`query Quotes { staff: employees { tier: id wallet { id quote } } }`)
		assert.Equal(t, `{"data":{"staff":[{"tier":"e1","wallet":{"id":"w1","quote":"FREE"}}]}}`, out)
		assert.Equal(t, []string{`tier="FREE" reps=[{"__typename":"Wallet","id":"w1"}]`}, ctxLoaderTiers(g))
	})

	t.Run("a provider error keeps healthy positions and reports client paths", func(t *testing.T) {
		g := newCtxLoaderGateway(t,
			ctxLoaderEmployees(ctxLoaderEmployeeList(
				ctxEmployee("e1", ctxFieldError("tier failed"), "w1"),
				ctxEmployee("e2", "PRO", "w2"),
			)),
			ctxLoaderQuotes(ctxLoaderQuotesOptions{}),
		)
		out := g.execute(`query Quotes { staff: employees { tier: id wallet { id quote strict } } }`)
		data, errors := ctxLoaderSplit(t, out)
		assert.Equal(t, `{"staff":[{"tier":"e1","wallet":null},{"tier":"e2","wallet":{"id":"w2","quote":"PRO","strict":"PRO"}}]}`, data)
		require.NotEmpty(t, errors, out)
		ctxLoaderNoInternalNames(t, errors)
		allowed := map[string]bool{"staff": true, "tier": true, "wallet": true, "quote": true, "strict": true, "id": true}
		for _, e := range errors {
			for _, element := range e.Path {
				if name, ok := element.(string); ok {
					assert.True(t, allowed[name], "error path %v uses the name %q that the client did not request", e.Path, name)
				}
			}
		}
		assert.Equal(t, []string{`tier="PRO" reps=[{"__typename":"Wallet","id":"w2"}]`}, ctxLoaderTiers(g))
	})
}

func TestContextScalarLoaderTracing(t *testing.T) {
	const query = `query Staff($group: String) { employees(group: $group) { wallet { id quote } } }`
	newGateway := func(t *testing.T) *ctxGateway {
		return newCtxLoaderGateway(t,
			ctxLoaderEmployees(func(group string) []any {
				switch group {
				case "free":
					return []any{ctxEmployee("e1", "FREE", "w1")}
				case "pro":
					return []any{ctxEmployee("e2", "PRO", "w2")}
				}
				return []any{ctxObject{"__typename": "Employee", "id": "e3", "tier": "BARE"}}
			}),
			ctxLoaderQuotes(ctxLoaderQuotesOptions{}),
		)
	}
	// resolveTraced runs the shared plan with its own context and returns the client response.
	resolveTraced := func(t *testing.T, resolver *resolve.Resolver, response *resolve.GraphQLResponse, group string) string {
		rc := resolve.NewContext(resolve.SetTraceStart(context.Background(), true))
		rc.TracingOptions.EnableAll()
		rc.Variables = astjson.MustParseBytes([]byte(fmt.Sprintf(`{"group":%q}`, group)))
		var out bytes.Buffer
		_, err := resolver.ResolveGraphQLResponse(rc, response, nil, &out)
		require.NoError(t, err)
		return out.String()
	}
	expected := map[string]string{
		"free": `{"employees":[{"wallet":{"id":"w1","quote":"FREE"}}]}`,
		"pro":  `{"employees":[{"wallet":{"id":"w2","quote":"PRO"}}]}`,
		"bare": `{"employees":[{"wallet":null}]}`,
	}
	markers := map[string]string{"free": `"FREE"`, "pro": `"PRO"`, "bare": `"BARE"`}
	check := func(t *testing.T, group, out string) {
		var response struct {
			Data       json.RawMessage `json:"data"`
			Extensions struct {
				Trace json.RawMessage `json:"trace"`
			} `json:"extensions"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &response), out)
		assert.Equal(t, expected[group], string(response.Data), "group %s", group)
		trace := string(response.Extensions.Trace)
		require.NotEmpty(t, trace, "group %s: the response carries no trace: %s", group, out)
		for other, marker := range markers {
			if other == group {
				assert.Contains(t, trace, marker, "group %s", group)
			} else {
				assert.NotContains(t, trace, marker, "the trace of group %s holds data of group %s", group, other)
			}
		}
	}

	t.Run("simultaneous traced requests on one plan keep their own trace", func(t *testing.T) {
		g := newGateway(t)
		p, err := g.plan(query)
		require.NoError(t, err)
		response := p.(*plan.SynchronousResponsePlan).Response
		resolver := g.resolver()

		groups := []string{"free", "pro", "free", "pro", "free", "pro", "free", "pro"}
		outs := make([]string, len(groups))
		var wg sync.WaitGroup
		for i := range groups {
			wg.Add(1)
			go func() {
				defer wg.Done()
				outs[i] = resolveTraced(t, resolver, response, groups[i])
			}()
		}
		wg.Wait()
		for i := range groups {
			check(t, groups[i], outs[i])
		}
	})

	t.Run("a zero-group request after a traced request reports nothing of the earlier request", func(t *testing.T) {
		g := newGateway(t)
		p, err := g.plan(query)
		require.NoError(t, err)
		response := p.(*plan.SynchronousResponsePlan).Response
		resolver := g.resolver()

		check(t, "free", resolveTraced(t, resolver, response, "free"))
		check(t, "bare", resolveTraced(t, resolver, response, "bare"))
		check(t, "pro", resolveTraced(t, resolver, response, "pro"))
	})
}

func TestContextScalarLoaderDefer(t *testing.T) {
	t.Run("a failed provider affects only its own incremental payload", func(t *testing.T) {
		g := newCtxLoaderGateway(t,
			ctxLoaderEmployees(ctxLoaderEmployeeList(
				ctxEmployee("e1", ctxFieldError("tier failed"), "w1"),
				ctxEmployee("e2", "PRO", "w2"),
			)),
			ctxLoaderQuotes(ctxLoaderQuotesOptions{}),
		)
		payloads := g.executeDefer(`{ employees { id ... @defer { wallet { id quote } } } }`)
		require.NotEmpty(t, payloads)

		for _, payload := range payloads {
			assert.NotContains(t, payload, "__internal")
		}
		joined := strings.Join(payloads, "\n")
		assert.Contains(t, joined, `"id":"w2","quote":"PRO"`)
		assert.NotContains(t, joined, `"id":"w1","quote":"PRO"`)
		assert.NotContains(t, joined, `"id":"w1","quote":"FREE"`)

		type incremental struct {
			SubPath []any             `json:"subPath"`
			Data    json.RawMessage   `json:"data"`
			Errors  []ctxLoaderError  `json:"errors"`
			Items   []json.RawMessage `json:"items"`
		}
		var healthy, failed []incremental
		for _, payload := range payloads {
			var parsed struct {
				Incremental []incremental `json:"incremental"`
			}
			require.NoError(t, json.Unmarshal([]byte(payload), &parsed), payload)
			for _, item := range parsed.Incremental {
				data := string(item.Data)
				switch {
				case strings.Contains(data, `"w2"`):
					healthy = append(healthy, item)
				case strings.Contains(data, `"w1"`):
					failed = append(failed, item)
				}
			}
		}
		require.Len(t, healthy, 1, joined)
		assert.Equal(t, []any{float64(1)}, healthy[0].SubPath)
		assert.Equal(t, `{"wallet":{"id":"w2","quote":"PRO"}}`, string(healthy[0].Data))
		assert.Empty(t, healthy[0].Errors, "the healthy payload carries an error of the failed position")
		require.Len(t, failed, 1, joined)
		assert.Equal(t, []any{float64(0)}, failed[0].SubPath)
		ctxLoaderNoInternalNames(t, failed[0].Errors)
		assert.Equal(t, []string{`tier="PRO" reps=[{"__typename":"Wallet","id":"w2"}]`}, ctxLoaderTiers(g))
	})
}

func TestContextScalarLoaderMutation(t *testing.T) {
	t.Run("a provider below a mutation payload runs the requested root field once and no sibling", func(t *testing.T) {
		g := newCtxLoaderGateway(t,
			ctxLoaderOrders(ctxEmployee("e1", "FREE", "w1")),
			ctxLoaderQuotes(ctxLoaderQuotesOptions{}),
		)
		out := g.execute(`mutation { requested: place { employee { wallet { id quote } } } }`)
		assert.Equal(t, `{"data":{"requested":{"employee":{"wallet":{"id":"w1","quote":"FREE"}}}}}`, out)
		assert.Len(t, g.calls("orders", "place"), 1)
		assert.Empty(t, g.calls("orders", "audit"))
		assert.Len(t, g.recorded("orders"), 1)
		assert.Equal(t, []string{`tier="FREE" reps=[{"__typename":"Wallet","id":"w1"}]`}, ctxLoaderTiers(g))
	})
}

func TestContextScalarLoaderSubscription(t *testing.T) {
	run := func(t *testing.T, events ...ctxObject) (*ctxGateway, []string) {
		subgraph := ctxLoaderEmployees(ctxLoaderEmployeeList())
		subgraph.events = events
		g := newCtxLoaderGateway(t, subgraph, ctxLoaderQuotes(ctxLoaderQuotesOptions{}))
		return g, g.executeSubscription(`subscription { employeeUpdated { id wallet { id quote } } }`)
	}
	event := func(employee ctxObject) ctxObject { return ctxObject{"employeeUpdated": employee} }

	check := func(t *testing.T, message string, wantData string, wantError bool) {
		t.Helper()
		data, errors := ctxLoaderSplit(t, message)
		assert.Equal(t, wantData, data, message)
		if wantError {
			assert.NotEmpty(t, errors, message)
		} else {
			assert.Empty(t, errors, "the healthy event carries an error: %s", message)
		}
		ctxLoaderNoInternalNames(t, errors)
	}

	t.Run("a failed event cannot supply a contextual argument and the next event has fresh state", func(t *testing.T) {
		g, messages := run(t,
			event(ctxEmployee("e1", ctxFieldError("tier failed"), "w1")),
			event(ctxEmployee("e2", "PRO", "w2")),
		)
		require.Len(t, messages, 2)
		check(t, messages[0], `{"employeeUpdated":{"id":"e1","wallet":{"id":"w1","quote":null}}}`, true)
		check(t, messages[1], `{"employeeUpdated":{"id":"e2","wallet":{"id":"w2","quote":"PRO"}}}`, false)
		assert.Equal(t, []string{`tier="PRO" reps=[{"__typename":"Wallet","id":"w2"}]`}, ctxLoaderTiers(g))
	})

	t.Run("a healthy event does not leak its tier into the following failed event", func(t *testing.T) {
		g, messages := run(t,
			event(ctxEmployee("e1", "PRO", "w1")),
			event(ctxEmployee("e2", ctxFieldError("tier failed"), "w2")),
		)
		require.Len(t, messages, 2)
		check(t, messages[0], `{"employeeUpdated":{"id":"e1","wallet":{"id":"w1","quote":"PRO"}}}`, false)
		check(t, messages[1], `{"employeeUpdated":{"id":"e2","wallet":{"id":"w2","quote":null}}}`, true)
		assert.Equal(t, []string{`tier="PRO" reps=[{"__typename":"Wallet","id":"w1"}]`}, ctxLoaderTiers(g))
	})
}

func TestContextScalarLoaderSourceStates(t *testing.T) {
	healthy := func() ctxObject { return ctxEmployee("e4", "PRO", "w4") }
	newGateway := func(t *testing.T, employees ...ctxObject) *ctxGateway {
		return newCtxLoaderGateway(t,
			ctxLoaderEmployees(ctxLoaderEmployeeList(employees...)),
			ctxLoaderQuotes(ctxLoaderQuotesOptions{}),
		)
	}
	const healthyCall = `tier="PRO" reps=[{"__typename":"Wallet","id":"w4"}]`

	t.Run("an absent source supplies no argument and sends no call", func(t *testing.T) {
		g := newGateway(t, ctxEmployee("e1", ctxAbsent, "w1"), healthy())
		data, _ := ctxLoaderSplit(t, g.execute(`{ employees { id wallet { id quote } } }`))
		assert.Equal(t, `{"employees":[{"id":"e1","wallet":{"id":"w1","quote":null}},{"id":"e4","wallet":{"id":"w4","quote":"PRO"}}]}`, data)
		assert.Equal(t, []string{healthyCall}, ctxLoaderTiers(g))
	})

	t.Run("an explicit null source sends tier=null", func(t *testing.T) {
		g := newGateway(t, ctxEmployee("e2", nil, "w2"), healthy())
		out := g.execute(`{ employees { id wallet { id quote } } }`)
		assert.Equal(t, `{"data":{"employees":[{"id":"e2","wallet":{"id":"w2","quote":"UNSET"}},{"id":"e4","wallet":{"id":"w4","quote":"PRO"}}]}}`, out)
		assert.Equal(t, []string{healthyCall, `tier=null reps=[{"__typename":"Wallet","id":"w2"}]`}, ctxLoaderTiers(g))
	})

	t.Run("a failed source supplies no argument and sends no call", func(t *testing.T) {
		g := newGateway(t, ctxEmployee("e3", ctxFieldError("tier failed"), "w3"), healthy())
		data, errors := ctxLoaderSplit(t, g.execute(`{ employees { id wallet { id quote } } }`))
		assert.Equal(t, `{"employees":[{"id":"e3","wallet":{"id":"w3","quote":null}},{"id":"e4","wallet":{"id":"w4","quote":"PRO"}}]}`, data)
		assert.NotEmpty(t, errors)
		assert.Equal(t, []string{healthyCall}, ctxLoaderTiers(g))
	})

	t.Run("a non-null consumer of an absent or failed source nulls its nullable parent only", func(t *testing.T) {
		g := newGateway(t,
			ctxEmployee("e1", ctxAbsent, "w1"),
			ctxEmployee("e3", ctxFieldError("tier failed"), "w3"),
			healthy(),
		)
		data, _ := ctxLoaderSplit(t, g.execute(`{ employees { id wallet { id strict } } }`))
		assert.Equal(t, `{"employees":[{"id":"e1","wallet":null},{"id":"e3","wallet":null},{"id":"e4","wallet":{"id":"w4","strict":"PRO"}}]}`, data)
		assert.Equal(t, []string{healthyCall}, g.calls("quotes", "strict", "tier"))
	})

	t.Run("absent, null, failed and healthy sources together", func(t *testing.T) {
		g := newGateway(t,
			ctxEmployee("e1", ctxAbsent, "w1"),
			ctxEmployee("e2", nil, "w2"),
			ctxEmployee("e3", ctxFieldError("tier failed"), "w3"),
			healthy(),
		)
		data, errors := ctxLoaderSplit(t, g.execute(`{ employees { id wallet { id quote } } }`))
		assert.Equal(t, `{"employees":[{"id":"e1","wallet":{"id":"w1","quote":null}},{"id":"e2","wallet":{"id":"w2","quote":"UNSET"}},{"id":"e3","wallet":{"id":"w3","quote":null}},{"id":"e4","wallet":{"id":"w4","quote":"PRO"}}]}`, data)
		assert.NotEmpty(t, errors)
		ctxLoaderNoInternalNames(t, errors)
		assert.Equal(t, []string{healthyCall, `tier=null reps=[{"__typename":"Wallet","id":"w2"}]`}, ctxLoaderTiers(g))
	})
}

// ctxLoaderStore is an in-memory response cache store.
type ctxLoaderStore struct {
	mu    sync.Mutex
	items map[string]caching.Item
}

func (s *ctxLoaderStore) GetMany(_ context.Context, keys []string) (map[string]caching.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := map[string]caching.Item{}
	for _, key := range keys {
		if item, ok := s.items[key]; ok {
			found[key] = item
		}
	}
	return found, nil
}

func (s *ctxLoaderStore) SetMany(_ context.Context, items []caching.Item) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range items {
		s.items[item.Key] = item
	}
	return nil
}

func TestContextScalarLoaderCache(t *testing.T) {
	// Without a Cache-Control directive the response cache stores nothing.
	cacheable := map[string]string{"Cache-Control": "max-age=60"}

	// mode changes the cache between requests. An only-if-cached request refuses the
	// fetches of subgraphs without a cache too, so the employees must be cached there.
	type cacheMode struct{ onlyIfCached, employeesCached, quotesCached bool }
	newGateway := func(t *testing.T, mode *cacheMode) *ctxGateway {
		employees := ctxLoaderEmployees(func(group string) []any {
			// A group name lists the tiers of its employees, which share one wallet.
			list := []any{}
			for i, tier := range group {
				list = append(list, ctxEmployee(fmt.Sprintf("e%d", i), string(tier), "w1"))
			}
			return list
		})
		employees.headers = cacheable
		quotes := ctxLoaderQuotes(ctxLoaderQuotesOptions{})
		quotes.headers = cacheable
		g := newCtxLoaderGateway(t, employees, quotes)
		store := &ctxLoaderStore{items: map[string]caching.Item{}}
		g.configure = func(ctx *resolve.Context) {
			current := cacheMode{quotesCached: true}
			if mode != nil {
				current = *mode
			}
			ctx.SetResponseCache(resolve.ResponseCacheOptions{
				Store:           store,
				DefaultTTL:      time.Minute,
				DefaultDisabled: true,
				OnlyIfCached:    current.onlyIfCached,
				Subgraphs: map[string]resolve.ResponseCacheSubgraphOptions{
					"quotes":    {DefaultTTL: time.Minute, Disabled: !current.quotesCached},
					"employees": {DefaultTTL: time.Minute, Disabled: !current.employeesCached},
				},
			})
		}
		return g
	}
	// request runs a group and returns the client response and the representations sent upstream.
	request := func(g *ctxGateway, group string) (string, []string) {
		g.reset()
		out := g.execute(fmt.Sprintf(`{ employees(group: %q) { wallet { id quote } } }`, group))
		return out, ctxLoaderTiers(g)
	}
	expected := func(tiers string) string {
		items := make([]string, len(tiers))
		for i, tier := range tiers {
			items[i] = fmt.Sprintf(`{"wallet":{"id":"w1","quote":%q}}`, string(tier))
		}
		return `{"data":{"employees":[` + strings.Join(items, ",") + `]}}`
	}
	call := func(tier string) string {
		return fmt.Sprintf(`tier=%q reps=[{"__typename":"Wallet","id":"w1"}]`, tier)
	}

	t.Run("only the first occurrence of each group fetches its representation", func(t *testing.T) {
		g := newGateway(t, nil)
		sequence := []struct {
			group string
			sent  []string
		}{
			{"A", []string{call("A")}},
			{"AB", []string{call("B")}},
			{"ABC", []string{call("C")}},
			{"CA", nil},
			{"A", nil},
		}
		for _, step := range sequence {
			out, sent := request(g, step.group)
			assert.Equal(t, expected(step.group), out, "group set %s", step.group)
			assert.Equal(t, step.sent, sent, "group set %s", step.group)
		}
	})

	t.Run("equal entities with different context values use separate entries", func(t *testing.T) {
		g := newGateway(t, nil)
		out, sent := request(g, "AB")
		assert.Equal(t, expected("AB"), out)
		assert.Equal(t, []string{call("A"), call("B")}, sent)

		out, sent = request(g, "BA")
		assert.Equal(t, expected("BA"), out)
		assert.Empty(t, sent)
	})

	t.Run("only-if-cached makes no upstream call for an uncached group and keeps a cached group", func(t *testing.T) {
		mode := cacheMode{employeesCached: true, quotesCached: true}
		g := newGateway(t, &mode)
		_, sent := request(g, "A")
		assert.Equal(t, []string{call("A")}, sent)

		// Cache the employees of group AB without caching the quote of tier B.
		mode.quotesCached = false
		_, sent = request(g, "AB")
		assert.Equal(t, []string{call("A"), call("B")}, sent)

		mode = cacheMode{onlyIfCached: true, employeesCached: true, quotesCached: true}
		out, sent := request(g, "A")
		assert.Equal(t, expected("A"), out)
		assert.Empty(t, sent)

		out, sent = request(g, "AB")
		data, errors := ctxLoaderSplit(t, out)
		assert.Equal(t, `{"employees":[{"wallet":{"id":"w1","quote":"A"}},{"wallet":{"id":"w1","quote":null}}]}`, data)
		assert.NotEmpty(t, errors, out)
		assert.Empty(t, sent, "an uncached group must not reach the subgraph")
	})
}
