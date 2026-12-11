package graphql_datasource

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/postprocess"
)

const ctxPlanDefinition = `
	type Query {
		employees: [Employee]
		wallet: Wallet
		region: String
	}
	type Employee {
		id: ID!
		tier: String
		code: String!
		manager: Employee
		wallet: Wallet
		nickname: String
	}
	type Wallet {
		id: ID!
		tier: String
		currency: String
		quote: String
		priced: String
		label: String
	}`

const ctxPlanEmployeesSDL = `
	type Query {
		employees: [Employee]
		wallet: Wallet
		region: String
	}
	type Employee @key(fields: "id") {
		id: ID!
		tier: String
		code: String!
		manager: Employee
		wallet: Wallet
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
		currency: String
	}`

func ctxPlanEmployee(id string, tier any, walletID string) ctxObject {
	return ctxObject{
		"__typename": "Employee",
		"id":         id,
		"tier":       tier,
		"code":       "code-" + id,
		"wallet":     ctxObject{"__typename": "Wallet", "id": walletID, "currency": "EUR"},
	}
}

// ctxPlanEmployees is the employees subgraph with Query.wallet and Query.region next to the scalar fixture.
func ctxPlanEmployees(root ctxObject, employees ...ctxObject) ctxSubgraph {
	list := make([]any, len(employees))
	for i := range employees {
		list[i] = employees[i]
	}
	data := ctxObject{"employees": list}
	for key, value := range root {
		data[key] = value
	}
	return ctxSubgraph{
		name: "employees",
		sdl:  ctxPlanEmployeesSDL,
		rootNodes: []plan.TypeField{
			{TypeName: "Query", FieldNames: []string{"employees", "wallet", "region"}},
			{TypeName: "Employee", FieldNames: []string{"id", "tier", "code", "wallet", "manager"}},
		},
		childNodes: []plan.TypeField{
			{TypeName: "Wallet", FieldNames: []string{"id", "currency"}},
		},
		keys: plan.FederationFieldConfigurations{
			{TypeName: "Employee", SelectionSet: "id"},
			{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
		},
		respond: ctxExecutor{root: data}.respond,
	}
}

type ctxQuotesConfig struct {
	name       string
	sdl        string
	rootFields []string
	external   []string
	requires   plan.FederationFieldConfigurations
	providers  []plan.ContextProvider
	arguments  []plan.ContextArgument
}

// ctxPlanQuotes resolves Wallet by id. Each field returns the context value that it received.
func ctxPlanQuotes(c ctxQuotesConfig) ctxSubgraph {
	text := func(value any) string {
		if s, ok := value.(string); ok {
			return s
		}
		return "UNSET"
	}
	return ctxSubgraph{
		name: c.name,
		sdl:  c.sdl,
		rootNodes: []plan.TypeField{
			{TypeName: "Wallet", FieldNames: c.rootFields, ExternalFieldNames: c.external},
		},
		keys:      plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
		requires:  c.requires,
		providers: c.providers,
		arguments: c.arguments,
		respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
			return ctxObject{
				"__typename": "Wallet",
				"id":         representation["id"],
				"tier":       "WALLET-TIER",
				"quote":      ctxResolver(func(args map[string]any) any { return text(args["tier"]) }),
				"priced": ctxResolver(func(args map[string]any) any {
					return text(args["tier"]) + "|" + fmt.Sprint(representation["currency"])
				}),
			}
		}}.respond,
	}
}

func ctxBind(contextName, typeName, field, selection string) plan.ContextArgument {
	return plan.ContextArgument{
		ContextName: contextName, TypeName: typeName, FieldName: field, ArgumentName: "tier", ContextSelection: selection,
	}
}

func ctxPlanQuotesSubgraph(sdl string, selection string) ctxSubgraph {
	return ctxPlanQuotes(ctxQuotesConfig{
		name:       "quotes",
		sdl:        sdl,
		rootFields: []string{"id", "quote"},
		providers:  []plan.ContextProvider{ctxStaffProvider()},
		arguments:  []plan.ContextArgument{ctxBind("staff", "Wallet", "quote", selection)},
	})
}

// ctxPlanError returns the construction or planning error of an operation.
func ctxPlanError(g *ctxGateway, operation string) error {
	g.t.Helper()
	if _, err := g.dataSources(); err != nil {
		return err
	}
	_, err := g.plan(operation)
	return err
}

func TestContextScalarPlanNearestOccurrence(t *testing.T) {
	manager := func(id, tier, walletID string) ctxObject {
		return ctxObject{
			"__typename": "Employee",
			"id":         id,
			"tier":       tier,
			"wallet":     ctxObject{"__typename": "Wallet", "id": walletID},
		}
	}
	employee := ctxPlanEmployee("e1", "FREE", "w1")
	employee["manager"] = manager("m1", "GOLD", "wm1")

	t.Run("consumer below the manager receives the manager tier", func(t *testing.T) {
		g := newCtxGateway(t, ctxPlanDefinition,
			ctxPlanEmployees(nil, employee),
			ctxPlanQuotesSubgraph(ctxQuotesSDL, "{ tier }"),
		)
		out := g.execute(`{ employees { manager { wallet { quote } } } }`)
		assert.Equal(t, `{"data":{"employees":[{"manager":{"wallet":{"quote":"GOLD"}}}]}}`, out)
		assert.Equal(t, []string{
			`tier="GOLD" reps=[{"__typename":"Wallet","id":"wm1"}]`,
		}, g.calls("quotes", "quote", "tier"))
	})

	t.Run("employee and manager consumers each receive their own nearest tier", func(t *testing.T) {
		g := newCtxGateway(t, ctxPlanDefinition,
			ctxPlanEmployees(nil, employee),
			ctxPlanQuotesSubgraph(ctxQuotesSDL, "{ tier }"),
		)
		out := g.execute(`{ employees { wallet { quote } manager { wallet { quote } } } }`)
		assert.Equal(t, `{"data":{"employees":[{"wallet":{"quote":"FREE"},"manager":{"wallet":{"quote":"GOLD"}}}]}}`, out)
		assert.Equal(t, []string{
			`tier="FREE" reps=[{"__typename":"Wallet","id":"w1"}]`,
			`tier="GOLD" reps=[{"__typename":"Wallet","id":"wm1"}]`,
		}, g.calls("quotes", "quote", "tier"))
	})
}

func TestContextScalarPlanOwnerAbsent(t *testing.T) {
	t.Run("wallet reached from a root field has no employee ancestor", func(t *testing.T) {
		wallet := ctxObject{"__typename": "Wallet", "id": "w1"}
		g := newCtxGateway(t, ctxPlanDefinition,
			ctxPlanEmployees(ctxObject{"wallet": wallet}, ctxPlanEmployee("e1", "FREE", "w1")),
			ctxPlanQuotesSubgraph(ctxQuotesSDL, "{ tier }"),
		)
		assert.Error(t, ctxPlanError(g, `{ wallet { quote } }`))

		// The same fixture plans when an employee is an ancestor.
		assert.NoError(t, ctxPlanError(g, `{ employees { wallet { quote } } }`))
	})

	t.Run("context declared on the wallet alone is no ancestor of the consumer", func(t *testing.T) {
		const walletTierSDL = `
			type Wallet @key(fields: "id") {
				id: ID!
				tier: String
				quote(tier: String): String
			}`
		quotes := ctxPlanQuotes(ctxQuotesConfig{
			name:       "quotes",
			sdl:        walletTierSDL,
			rootFields: []string{"id", "tier", "quote"},
			providers:  []plan.ContextProvider{{ContextName: "staff", Provider: plan.ConcreteContextProvider{TypeName: "Wallet"}}},
			arguments:  []plan.ContextArgument{ctxBind("staff", "Wallet", "quote", "{ tier }")},
		})
		g := newCtxGateway(t, ctxPlanDefinition,
			ctxPlanEmployees(nil, ctxPlanEmployee("e1", "FREE", "w1")),
			quotes,
		)
		assert.Error(t, ctxPlanError(g, `{ employees { wallet { quote } } }`))
	})
}

func TestContextScalarPlanSameSubgraph(t *testing.T) {
	const sdl = `
		type Query {
			employees: [Employee]
		}
		type Employee @key(fields: "id") {
			id: ID!
			tier: String
			wallet: Wallet
		}
		type Wallet @key(fields: "id") {
			id: ID!
			quote(tier: String): String
		}`
	employees := []any{
		ctxEmployee("e1", "FREE", "w1"),
		ctxEmployee("e2", "PRO", "w2"),
	}
	subgraph := ctxSubgraph{
		name: "all",
		sdl:  sdl,
		rootNodes: []plan.TypeField{
			{TypeName: "Query", FieldNames: []string{"employees"}},
			{TypeName: "Employee", FieldNames: []string{"id", "tier", "wallet"}},
			{TypeName: "Wallet", FieldNames: []string{"id", "quote"}},
		},
		keys: plan.FederationFieldConfigurations{
			{TypeName: "Employee", SelectionSet: "id"},
			{TypeName: "Wallet", SelectionSet: "id"},
		},
		providers: []plan.ContextProvider{ctxStaffProvider()},
		arguments: []plan.ContextArgument{ctxQuoteBinding()},
		respond: ctxExecutor{
			root: ctxObject{"employees": employees},
			entity: func(representation ctxObject) ctxObject {
				return ctxObject{
					"__typename": "Wallet",
					"id":         representation["id"],
					"quote": ctxResolver(func(args map[string]any) any {
						if tier, ok := args["tier"].(string); ok {
							return tier
						}
						return "UNSET"
					}),
				}
			},
		}.respond,
	}

	t.Run("consumer receives the source value from the same subgraph", func(t *testing.T) {
		g := newCtxGateway(t, ctxScalarDefinition, subgraph)
		out := g.execute(`{ employees { wallet { quote } } }`)
		assert.Equal(t, `{"data":{"employees":[{"wallet":{"quote":"FREE"}},{"wallet":{"quote":"PRO"}}]}}`, out)

		calls := g.calls("all", "quote", "tier")
		require.Len(t, calls, 2)
		assert.True(t, strings.HasPrefix(calls[0], `tier="FREE"`), calls[0])
		assert.True(t, strings.HasPrefix(calls[1], `tier="PRO"`), calls[1])
	})
}

func TestContextScalarPlanHiddenFieldCollision(t *testing.T) {
	employees := func() []ctxObject {
		return []ctxObject{
			ctxEmployee("e1", "FREE", "w1"),
			ctxEmployee("e2", "PRO", "w2"),
		}
	}
	wantCalls := []string{
		`tier="FREE" reps=[{"__typename":"Wallet","id":"w1"}]`,
		`tier="PRO" reps=[{"__typename":"Wallet","id":"w2"}]`,
	}

	t.Run("client selects tier itself next to the alias tier: id", func(t *testing.T) {
		g := newCtxScalarGateway(t, employees()...)
		out := g.execute(`{ employees { tier: id employeeTier: tier wallet { quote } } }`)
		assert.Equal(t, `{"data":{"employees":[{"tier":"e1","employeeTier":"FREE","wallet":{"quote":"FREE"}},{"tier":"e2","employeeTier":"PRO","wallet":{"quote":"PRO"}}]}}`, out)
		assert.Equal(t, wantCalls, g.calls("quotes", "quote", "tier"))
	})

	t.Run("client selects the unaliased tier", func(t *testing.T) {
		g := newCtxScalarGateway(t, employees()...)
		out := g.execute(`{ employees { tier wallet { quote } } }`)
		assert.Equal(t, `{"data":{"employees":[{"tier":"FREE","wallet":{"quote":"FREE"}},{"tier":"PRO","wallet":{"quote":"PRO"}}]}}`, out)
		assert.Equal(t, wantCalls, g.calls("quotes", "quote", "tier"))
	})

	t.Run("client aliases another field to tier", func(t *testing.T) {
		g := newCtxScalarGateway(t, employees()...)
		out := g.execute(`{ employees { tier: wallet { id } wallet { quote } } }`)
		assert.Equal(t, `{"data":{"employees":[{"tier":{"id":"w1"},"wallet":{"quote":"FREE"}},{"tier":{"id":"w2"},"wallet":{"quote":"PRO"}}]}}`, out)
		assert.Equal(t, wantCalls, g.calls("quotes", "quote", "tier"))
	})
}

func TestContextScalarPlanContextAndRequires(t *testing.T) {
	const sdl = `
		type Wallet @key(fields: "id") {
			id: ID!
			currency: String @external
			priced(tier: String): String @requires(fields: "currency")
		}`
	quotes := ctxPlanQuotes(ctxQuotesConfig{
		name:       "quotes",
		sdl:        sdl,
		rootFields: []string{"id", "priced"},
		external:   []string{"currency"},
		requires:   plan.FederationFieldConfigurations{{TypeName: "Wallet", FieldName: "priced", SelectionSet: "currency"}},
		providers:  []plan.ContextProvider{ctxStaffProvider()},
		arguments:  []plan.ContextArgument{ctxBind("staff", "Wallet", "priced", "{ tier }")},
	})
	g := newCtxGateway(t, ctxPlanDefinition,
		ctxPlanEmployees(nil, ctxPlanEmployee("e1", "FREE", "w1")),
		quotes,
	)
	out := g.execute(`{ employees { wallet { priced } } }`)
	assert.Equal(t, `{"data":{"employees":[{"wallet":{"priced":"FREE|EUR"}}]}}`, out)
	assert.Equal(t, []string{
		`tier="FREE" reps=[{"__typename":"Wallet","currency":"EUR","id":"w1"}]`,
	}, g.calls("quotes", "priced", "tier"))
	assert.Equal(t, "String", g.recorded("quotes")[0].variableType(t, "priced", "tier"))
}

func TestContextScalarPlanVariableType(t *testing.T) {
	cases := []struct {
		name      string
		argument  string
		selection string
		quote     string
		variable  string
	}{
		{"nullable argument", "String", "{ tier }", "FREE", "String"},
		{"non-null id argument", "ID!", "{ id }", "e1", "ID!"},
		{"non-null string argument", "String!", "{ code }", "code-e1", "String!"},
	}
	for _, c := range cases {
		t.Run("upstream variable has the "+c.name+" type", func(t *testing.T) {
			sdl := fmt.Sprintf(`type Wallet @key(fields: "id") { id: ID! quote(tier: %s): String }`, c.argument)
			g := newCtxGateway(t, ctxPlanDefinition,
				ctxPlanEmployees(nil, ctxPlanEmployee("e1", "FREE", "w1")),
				ctxPlanQuotesSubgraph(sdl, c.selection),
			)
			out := g.execute(`{ employees { wallet { quote } } }`)
			assert.Equal(t, `{"data":{"employees":[{"wallet":{"quote":"`+c.quote+`"}}]}}`, out)
			require.NotEmpty(t, g.recorded("quotes"))
			assert.Equal(t, c.variable, g.recorded("quotes")[0].variableType(t, "quote", "tier"))
		})
	}

	t.Run("each subgraph keeps its own argument type for the same coordinate", func(t *testing.T) {
		build := func(name, argument, selection string) ctxSubgraph {
			return ctxPlanQuotes(ctxQuotesConfig{
				name:       name,
				sdl:        fmt.Sprintf(`type Wallet @key(fields: "id") { id: ID! quote(tier: %s): String }`, argument),
				rootFields: []string{"id", "quote"},
				providers:  []plan.ContextProvider{ctxStaffProvider()},
				arguments:  []plan.ContextArgument{ctxBind("staff", "Wallet", "quote", selection)},
			})
		}
		g := newCtxGateway(t, ctxPlanDefinition,
			ctxPlanEmployees(nil, ctxPlanEmployee("e1", "FREE", "w1")),
			build("quotesNullable", "String", "{ tier }"),
			build("quotesStrict", "ID!", "{ id }"),
		)
		out := g.execute(`{ employees { wallet { quote } } }`)

		nullable := g.recorded("quotesNullable")
		strict := g.recorded("quotesStrict")
		require.Equal(t, 1, len(nullable)+len(strict), "exactly one subgraph resolves the quote")
		if len(nullable) == 1 {
			assert.Equal(t, `{"data":{"employees":[{"wallet":{"quote":"FREE"}}]}}`, out)
			assert.Equal(t, "String", nullable[0].variableType(t, "quote", "tier"))
		} else {
			assert.Equal(t, `{"data":{"employees":[{"wallet":{"quote":"e1"}}]}}`, out)
			assert.Equal(t, "ID!", strict[0].variableType(t, "quote", "tier"))
		}
	})
}

func TestContextScalarPlanQueryRootProvider(t *testing.T) {
	newGateway := func(t *testing.T) *ctxGateway {
		quotes := ctxPlanQuotes(ctxQuotesConfig{
			name:       "quotes",
			sdl:        ctxQuotesSDL,
			rootFields: []string{"id", "quote"},
			providers:  []plan.ContextProvider{{ContextName: "region", Provider: plan.ConcreteContextProvider{TypeName: "Query"}}},
			arguments:  []plan.ContextArgument{ctxBind("region", "Wallet", "quote", "{ region }")},
		})
		root := ctxObject{
			"region": "EU",
			"wallet": ctxObject{"__typename": "Wallet", "id": "w9"},
		}
		return newCtxGateway(t, ctxPlanDefinition,
			ctxPlanEmployees(root, ctxPlanEmployee("e1", "FREE", "w1")),
			quotes,
		)
	}
	readsRegion := func(g *ctxGateway) bool {
		for _, request := range g.recorded("employees") {
			if strings.Contains(request.Query, "region") {
				return true
			}
		}
		return false
	}

	t.Run("consumer below an employee receives the query root value", func(t *testing.T) {
		g := newGateway(t)
		out := g.execute(`{ employees { wallet { quote } } }`)
		assert.Equal(t, `{"data":{"employees":[{"wallet":{"quote":"EU"}}]}}`, out)
		assert.Equal(t, []string{`tier="EU" reps=[{"__typename":"Wallet","id":"w1"}]`}, g.calls("quotes", "quote", "tier"))
		assert.True(t, readsRegion(g), "the upstream query must read Query.region")
	})

	t.Run("consumer below a root field receives the query root value", func(t *testing.T) {
		g := newGateway(t)
		out := g.execute(`{ wallet { quote } }`)
		assert.Equal(t, `{"data":{"wallet":{"quote":"EU"}}}`, out)
		assert.Equal(t, []string{`tier="EU" reps=[{"__typename":"Wallet","id":"w9"}]`}, g.calls("quotes", "quote", "tier"))
		assert.True(t, readsRegion(g), "the upstream query must read Query.region")
	})
}

func TestContextScalarPlanRootProviderPolicy(t *testing.T) {
	const definition = `
		schema {
			query: RootQuery
			mutation: RootMutation
			subscription: RootSubscription
		}
		type RootQuery {
			employees: [Employee]
		}
		type RootMutation {
			hire: Employee
			audit: String
		}
		type RootSubscription {
			events: String
		}
		type Employee {
			id: ID!
			tier: String
			wallet: Wallet
		}
		type Wallet {
			id: ID!
			quote: String
		}`
	const employeesSDL = `
		schema {
			query: RootQuery
			mutation: RootMutation
		}
		type RootQuery {
			employees: [Employee]
		}
		type RootMutation {
			hire: Employee
			audit: String
		}
		type Employee @key(fields: "id") {
			id: ID!
			tier: String
			wallet: Wallet
		}
		type Wallet @key(fields: "id", resolvable: false) {
			id: ID!
		}`
	newGateway := func(t *testing.T, extra ...plan.ContextProvider) *ctxGateway {
		employee := ctxEmployee("e1", "FREE", "w1")
		employees := ctxSubgraph{
			name: "employees",
			sdl:  employeesSDL,
			rootNodes: []plan.TypeField{
				{TypeName: "RootQuery", FieldNames: []string{"employees"}},
				{TypeName: "RootMutation", FieldNames: []string{"hire", "audit"}},
				{TypeName: "Employee", FieldNames: []string{"id", "tier", "wallet"}},
			},
			childNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id"}}},
			keys: plan.FederationFieldConfigurations{
				{TypeName: "Employee", SelectionSet: "id"},
				{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
			},
			respond: ctxExecutor{root: ctxObject{"employees": []any{employee}, "hire": employee, "audit": "ok"}}.respond,
		}
		quotes := ctxQuotesSubgraph(ctxQuoteBinding())
		quotes.providers = append(quotes.providers, extra...)
		return newCtxGateway(t, definition, employees, quotes)
	}
	const mutation = `mutation { hire { wallet { quote } } }`

	t.Run("provider on a type below the mutation root is allowed", func(t *testing.T) {
		g := newGateway(t)
		out := g.execute(mutation)
		assert.Equal(t, `{"data":{"hire":{"wallet":{"quote":"FREE"}}}}`, out)
	})

	// The audits subgraph binds Wallet.audited(note:) to the context "ops". Only a root type
	// declares "ops", so no provider can supply the value below that root.
	newRootGateway := func(t *testing.T, root, field string, events []ctxObject) *ctxGateway {
		employee := ctxEmployee("e1", "FREE", "w1")
		employees := ctxSubgraph{
			name: "employees",
			sdl: `
				schema {
					query: RootQuery
					mutation: RootMutation
					subscription: RootSubscription
				}
				type RootQuery {
					employees: [Employee]
				}
				type RootMutation {
					hire: Employee
					audit: String
				}
				type RootSubscription {
					hired: Employee
					audit: String
				}
				type Employee @key(fields: "id") {
					id: ID!
					tier: String
					wallet: Wallet
				}
				type Wallet @key(fields: "id", resolvable: false) {
					id: ID!
				}`,
			rootNodes: []plan.TypeField{
				{TypeName: "RootQuery", FieldNames: []string{"employees"}},
				{TypeName: "RootMutation", FieldNames: []string{"hire", "audit"}},
				{TypeName: "RootSubscription", FieldNames: []string{"hired", "audit"}},
				{TypeName: "Employee", FieldNames: []string{"id", "tier", "wallet"}},
			},
			childNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id"}}},
			keys: plan.FederationFieldConfigurations{
				{TypeName: "Employee", SelectionSet: "id"},
				{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
			},
			respond: ctxExecutor{root: ctxObject{"employees": []any{employee}, "hire": employee, "audit": "ok"}}.respond,
			events:  events,
		}
		audits := ctxSubgraph{
			name: "audits",
			sdl: `
				type Wallet @key(fields: "id") {
					id: ID!
					audited(note: String): String
				}`,
			rootNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id", "audited"}}},
			keys:      plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
			providers: []plan.ContextProvider{{ContextName: "ops", Provider: plan.ConcreteContextProvider{TypeName: root}}},
			arguments: []plan.ContextArgument{{
				ContextName: "ops", TypeName: "Wallet", FieldName: "audited", ArgumentName: "note", ContextSelection: "{ " + field + " }",
			}},
			respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
				return ctxObject{"__typename": "Wallet", "id": representation["id"], "audited": ctxResolver(func(args map[string]any) any {
					return args["note"]
				})}
			}}.respond,
		}
		apiDefinition := `
			schema {
				query: RootQuery
				mutation: RootMutation
				subscription: RootSubscription
			}
			type RootQuery {
				employees: [Employee]
			}
			type RootMutation {
				hire: Employee
				audit: String
			}
			type RootSubscription {
				hired: Employee
				audit: String
			}
			type Employee {
				id: ID!
				tier: String
				wallet: Wallet
			}
			type Wallet {
				id: ID!
				audited: String
			}`
		return newCtxGateway(t, apiDefinition, employees, audits)
	}

	t.Run("a provider on the mutation root never matches, so its only consumer fails to plan", func(t *testing.T) {
		g := newRootGateway(t, "RootMutation", "audit", nil)
		assert.Error(t, ctxPlanError(g, `mutation { hire { wallet { audited } } }`))
		assert.Empty(t, g.recorded("employees"), "no mutation may run")
		assert.Empty(t, g.recorded("audits"))
	})

	t.Run("a provider on the subscription root never matches, so its only consumer fails to plan", func(t *testing.T) {
		g := newRootGateway(t, "RootSubscription", "audit", []ctxObject{{"hired": ctxEmployee("e1", "FREE", "w1"), "audit": "ok"}})
		assert.Error(t, ctxPlanError(g, `subscription { hired { wallet { audited } } }`))
		assert.Empty(t, g.recorded("employees"))
		assert.Empty(t, g.recorded("audits"))
	})

	// A selection through the active root field must not turn the root into a provider either.
	t.Run("a mutation root provider that selects the active root field never matches", func(t *testing.T) {
		g := newRootGateway(t, "RootMutation", "hire { tier }", nil)
		assert.Error(t, ctxPlanError(g, `mutation { hire { wallet { audited } } }`))
		assert.Empty(t, g.recorded("employees"), "no mutation may run")
		assert.Empty(t, g.recorded("audits"))
	})

	t.Run("a subscription root provider that selects the active root field never matches", func(t *testing.T) {
		g := newRootGateway(t, "RootSubscription", "hired { tier }", []ctxObject{{"hired": ctxEmployee("e1", "FREE", "w1")}})
		assert.Error(t, ctxPlanError(g, `subscription { hired { wallet { audited } } }`))
		assert.Empty(t, g.recorded("employees"))
		assert.Empty(t, g.recorded("audits"))
	})

	t.Run("a provider on a payload type below the subscription root matches", func(t *testing.T) {
		g := newRootGateway(t, "Employee", "tier", []ctxObject{{"hired": ctxEmployee("e1", "FREE", "w1")}})
		messages := g.executeSubscription(`subscription { hired { wallet { audited } } }`)
		assert.Equal(t, []string{`{"data":{"hired":{"wallet":{"audited":"FREE"}}}}`}, messages)
	})
}

// ctxPostGateway adds a dependent fetch (Wallet.label requires Wallet.quote) and an
// independent sibling fetch (Employee.nickname) to the scalar fixture.
func ctxPostGateway(t *testing.T, options []postprocess.ProcessorOption, employees ...ctxObject) *ctxGateway {
	const labelsSDL = `
		type Wallet @key(fields: "id") {
			id: ID!
			quote: String @external
			label: String @requires(fields: "quote")
		}`
	const profilesSDL = `
		type Employee @key(fields: "id") {
			id: ID!
			nickname: String
		}`
	labels := ctxSubgraph{
		name: "labels",
		sdl:  labelsSDL,
		rootNodes: []plan.TypeField{
			{TypeName: "Wallet", FieldNames: []string{"id", "label"}, ExternalFieldNames: []string{"quote"}},
		},
		keys:     plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
		requires: plan.FederationFieldConfigurations{{TypeName: "Wallet", FieldName: "label", SelectionSet: "quote"}},
		respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
			return ctxObject{
				"__typename": "Wallet",
				"id":         representation["id"],
				"label":      "label:" + fmt.Sprint(representation["quote"]),
			}
		}}.respond,
	}
	profiles := ctxSubgraph{
		name: "profiles",
		sdl:  profilesSDL,
		rootNodes: []plan.TypeField{
			{TypeName: "Employee", FieldNames: []string{"id", "nickname"}},
		},
		keys: plan.FederationFieldConfigurations{{TypeName: "Employee", SelectionSet: "id"}},
		respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
			return ctxObject{
				"__typename": "Employee",
				"id":         representation["id"],
				"nickname":   "nick-" + fmt.Sprint(representation["id"]),
			}
		}}.respond,
	}
	g := newCtxGateway(t, ctxPlanDefinition,
		ctxPlanEmployees(nil, employees...),
		ctxPlanQuotesSubgraph(ctxQuotesSDL, "{ tier }"),
		labels,
		profiles,
	)
	g.postprocess = options
	return g
}

func TestContextScalarPlanPostprocessor(t *testing.T) {
	optionSets := []struct {
		name    string
		options []postprocess.ProcessorOption
	}{
		{"default", nil},
		{"schedule fetches", []postprocess.ProcessorOption{postprocess.EnableScheduleFetches()}},
		{"multi fetch", []postprocess.ProcessorOption{postprocess.EnableMultiFetch()}},
		{"no single fetch deduplication", []postprocess.ProcessorOption{postprocess.DisableDeduplicateSingleFetches()}},
		{"all combined", []postprocess.ProcessorOption{
			postprocess.EnableScheduleFetches(),
			postprocess.EnableMultiFetch(),
			postprocess.DisableDeduplicateSingleFetches(),
		}},
	}
	employees := func() []ctxObject {
		return []ctxObject{
			ctxEmployee("e1", "FREE", "w1"),
			ctxEmployee("e2", "PRO", "w2"),
		}
	}

	for _, set := range optionSets {
		t.Run("dependent and independent fetches give the same result with "+set.name, func(t *testing.T) {
			g := ctxPostGateway(t, set.options, employees()...)
			out := g.execute(`{ employees { id nickname wallet { id quote label } } }`)
			assert.Equal(t, `{"data":{"employees":[{"id":"e1","nickname":"nick-e1","wallet":{"id":"w1","quote":"FREE","label":"label:FREE"}},{"id":"e2","nickname":"nick-e2","wallet":{"id":"w2","quote":"PRO","label":"label:PRO"}}]}}`, out)

			assert.Equal(t, []string{
				`tier="FREE" reps=[{"__typename":"Wallet","id":"w1"}]`,
				`tier="PRO" reps=[{"__typename":"Wallet","id":"w2"}]`,
			}, g.calls("quotes", "quote", "tier"))

			// The dependent saw the value that the consumer returned.
			dependent := strings.Join(g.calls("labels", "label"), "\n")
			assert.Contains(t, dependent, `"id":"w1","quote":"FREE"`)
			assert.Contains(t, dependent, `"id":"w2","quote":"PRO"`)
			assert.NotContains(t, dependent, "UNSET")
		})

		t.Run("failed source leaves the independent field at its position with "+set.name, func(t *testing.T) {
			list := []ctxObject{
				ctxEmployee("e1", "FREE", "w1"),
				ctxEmployee("e2", ctxFieldError("tier unavailable"), "w2"),
				ctxEmployee("e3", "PRO", "w3"),
			}
			g := ctxPostGateway(t, set.options, list...)
			out := g.execute(`{ employees { id nickname wallet { quote } } }`)
			assert.Equal(t, `{"errors":[{"message":"tier unavailable","path":["employees",1,"tier"]}],"data":{"employees":[{"id":"e1","nickname":"nick-e1","wallet":{"quote":"FREE"}},{"id":"e2","nickname":"nick-e2","wallet":{"quote":null}},{"id":"e3","nickname":"nick-e3","wallet":{"quote":"PRO"}}]}}`, out)
		})
	}
}

func TestContextScalarPlanDeferredDependentFailedSource(t *testing.T) {
	optionSets := []struct {
		name    string
		options []postprocess.ProcessorOption
	}{
		{"default", nil},
		{"schedule fetches", []postprocess.ProcessorOption{postprocess.EnableScheduleFetches()}},
		{"multi fetch", []postprocess.ProcessorOption{postprocess.EnableMultiFetch()}},
		{"no single fetch deduplication", []postprocess.ProcessorOption{postprocess.DisableDeduplicateSingleFetches()}},
		{"all combined", []postprocess.ProcessorOption{
			postprocess.EnableScheduleFetches(),
			postprocess.EnableMultiFetch(),
			postprocess.DisableDeduplicateSingleFetches(),
		}},
	}
	const operation = `{ employees { id wallet { quote ... @defer { label } } } }`
	for _, set := range optionSets {
		t.Run("deferred dependent skips the failed position with "+set.name, func(t *testing.T) {
			g := ctxPostGateway(t, set.options,
				ctxPlanEmployee("e1", ctxFieldError("tier unavailable"), "w1"),
				ctxPlanEmployee("e2", "PRO", "w2"),
			)
			assertDeferredFailedSource(t, g.executeDefer(operation))
		})

		t.Run("deferred dependent skips the failed position when both employees share a wallet with "+set.name, func(t *testing.T) {
			g := ctxPostGateway(t, set.options,
				ctxPlanEmployee("e1", ctxFieldError("tier unavailable"), "w1"),
				ctxPlanEmployee("e2", "PRO", "w1"),
			)
			assertDeferredFailedSource(t, g.executeDefer(operation))
		})
	}
}

// assertDeferredFailedSource checks the payloads of the deferred dependent when the first employee's tier fails.
// The failed position skips its dependent. The healthy position has its label and no error.
func assertDeferredFailedSource(t *testing.T, payloads []string) {
	t.Helper()
	require.Len(t, payloads, 2)
	assert.Equal(t, `{"errors":[{"message":"tier unavailable","path":["employees",0,"tier"]}],"data":{"employees":[{"id":"e1","wallet":{"quote":null}},{"id":"e2","wallet":{"quote":"PRO"}}]},"pending":[{"id":"1","path":["employees"]}],"hasNext":true}`, payloads[0])

	var payload struct {
		Incremental []struct {
			Data    json.RawMessage   `json:"data"`
			SubPath json.RawMessage   `json:"subPath"`
			Errors  []json.RawMessage `json:"errors"`
		} `json:"incremental"`
	}
	require.NoError(t, json.Unmarshal([]byte(payloads[1]), &payload))
	require.Len(t, payload.Incremental, 2)
	failed, healthy := payload.Incremental[0], payload.Incremental[1]
	assert.Equal(t, `[0,"wallet"]`, string(failed.SubPath))
	assert.Equal(t, `{"label":null}`, string(failed.Data))
	assert.Equal(t, `[1,"wallet"]`, string(healthy.SubPath))
	assert.Equal(t, `{"label":"label:PRO"}`, string(healthy.Data))
	assert.Empty(t, healthy.Errors, "the healthy position must not carry the failed position's error")
	assert.NotContains(t, payloads[1], "__internal")
}

func TestContextScalarPlanDeferredDependent(t *testing.T) {
	list := []ctxObject{
		ctxEmployee("e1", "FREE", "w1"),
		ctxEmployee("e2", "PRO", "w2"),
	}

	t.Run("dependent in a deferred group reads the consumer value", func(t *testing.T) {
		g := ctxPostGateway(t, nil, list...)
		payloads := g.executeDefer(`{ employees { id wallet { quote ... @defer { label } } } }`)
		assert.Equal(t, []string{
			`{"data":{"employees":[{"id":"e1","wallet":{"quote":"FREE"}},{"id":"e2","wallet":{"quote":"PRO"}}]},"pending":[{"id":"1","path":["employees"]}],"hasNext":true}`,
			`{"incremental":[{"data":{"label":"label:FREE"},"id":"1","subPath":[0,"wallet"]},{"data":{"label":"label:PRO"},"id":"1","subPath":[1,"wallet"]}],"completed":[{"id":"1"}],"hasNext":false}`,
		}, payloads)
	})

	t.Run("consumer and dependent both in a deferred group", func(t *testing.T) {
		g := ctxPostGateway(t, nil, list...)
		payloads := g.executeDefer(`{ employees { id ... @defer { wallet { quote label } } } }`)
		assert.Equal(t, []string{
			`{"data":{"employees":[{"id":"e1"},{"id":"e2"}]},"pending":[{"id":"1","path":["employees"]}],"hasNext":true}`,
			`{"incremental":[{"data":{"wallet":{"quote":"FREE","label":"label:FREE"}},"id":"1","subPath":[0]},{"data":{"wallet":{"quote":"PRO","label":"label:PRO"}},"id":"1","subPath":[1]}],"completed":[{"id":"1"}],"hasNext":false}`,
		}, payloads)
	})
}
