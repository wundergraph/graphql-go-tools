package graphql_datasource

import (
	"encoding/json"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/postprocess"
)

// The abstract fixture: the accounts subgraph owns Query.accounts and Account.customer, a union of
// Team and Person. Team and Account provide the context "pricing". The quotes subgraph echoes the
// list that Wallet.quotes(tiers:) received.

const ctxAbstractDefinition = `
	directive @defer(label: String, if: Boolean = true) on FRAGMENT_SPREAD | INLINE_FRAGMENT

	type Query {
		accounts: [Account]
	}
	type Subscription {
		accountUpdated: Account
	}
	type Account {
		id: ID!
		customer: Customer
		fallbackTiers: [String]
	}
	union Customer = Team | Person
	type Team {
		id: ID!
		teamTiers: [String]
		wallet: Wallet
	}
	type Person {
		id: ID!
		wallet: Wallet
	}
	type Wallet {
		id: ID!
		quotes(tiers: [String]): String
	}`

const ctxAbstractAccountsSDL = `
	type Query {
		accounts: [Account]
	}
	type Subscription {
		accountUpdated: Account
	}
	type Account @key(fields: "id") {
		id: ID!
		customer: Customer
		fallbackTiers: [String]
	}
	union Customer = Team | Person
	type Team @key(fields: "id") {
		id: ID!
		teamTiers: [String]
		wallet: Wallet
	}
	type Person @key(fields: "id") {
		id: ID!
		wallet: Wallet
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
	}`

const ctxAbstractQuotesSDL = `
	type Wallet @key(fields: "id") {
		id: ID!
		quotes(tiers: [String]): String
	}`

const ctxAbstractSelection = "{ ... on Team { teamTiers } ... on Account { fallbackTiers } }"

const ctxAbstractQuery = `
	query AbstractQuotes {
		accounts {
			customer {
				... on Team {
					teamWallet: wallet {
						...WalletQuotes
					}
				}
				... on Person {
					personWallet: wallet {
						...WalletQuotes
					}
				}
			}
		}
	}
	fragment WalletQuotes on Wallet {
		quotes
	}`

const ctxAbstractQueryReversed = `
	query AbstractQuotes {
		accounts {
			customer {
				... on Person {
					personWallet: wallet {
						...WalletQuotes
					}
				}
				... on Team {
					teamWallet: wallet {
						...WalletQuotes
					}
				}
			}
		}
	}
	fragment WalletQuotes on Wallet {
		quotes
	}`

// ctxEchoList returns the received argument as JSON text, or UNSET when the argument is absent.
func ctxEchoList(argument string) ctxResolver {
	return func(args map[string]any) any {
		value, ok := args[argument]
		if !ok {
			return "UNSET"
		}
		return ctxCompact(value)
	}
}

// ctxEchoWalletSubgraph is a quotes subgraph. Each field of fields echoes the argument that it maps to.
func ctxEchoWalletSubgraph(sdl string, fields map[string]string, providers []plan.ContextProvider, arguments []plan.ContextArgument) ctxSubgraph {
	names := []string{"id"}
	for field := range fields {
		names = append(names, field)
	}
	sort.Strings(names)
	return ctxSubgraph{
		name:      "quotes",
		sdl:       sdl,
		rootNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: names}},
		keys:      plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
		providers: providers,
		arguments: arguments,
		respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
			wallet := ctxObject{"__typename": "Wallet", "id": representation["id"]}
			for field, argument := range fields {
				wallet[field] = ctxEchoList(argument)
			}
			return wallet
		}}.respond,
	}
}

func ctxWalletRef(id string) ctxObject {
	return ctxObject{"__typename": "Wallet", "id": id}
}

func ctxTeam(id string, tiers any, wallet string) ctxObject {
	return ctxObject{"__typename": "Team", "id": id, "teamTiers": tiers, "wallet": ctxWalletRef(wallet)}
}

func ctxPerson(id, wallet string) ctxObject {
	return ctxObject{"__typename": "Person", "id": id, "wallet": ctxWalletRef(wallet)}
}

func ctxAccount(id string, customer ctxObject, fallback any) ctxObject {
	return ctxObject{"__typename": "Account", "id": id, "customer": customer, "fallbackTiers": fallback}
}

func ctxObjects(objects ...ctxObject) []any {
	out := make([]any, len(objects))
	for i := range objects {
		out[i] = objects[i]
	}
	return out
}

func ctxAbstractProviders() []plan.ContextProvider {
	return []plan.ContextProvider{
		{ContextName: "pricing", Provider: plan.ConcreteContextProvider{TypeName: "Team"}},
		{ContextName: "pricing", Provider: plan.ConcreteContextProvider{TypeName: "Account"}},
	}
}

func ctxAbstractBinding() plan.ContextArgument {
	return plan.ContextArgument{
		ContextName: "pricing", TypeName: "Wallet", FieldName: "quotes", ArgumentName: "tiers", ContextSelection: ctxAbstractSelection,
	}
}

func newCtxAbstractGateway(t *testing.T, accounts ...ctxObject) *ctxGateway {
	return newCtxAbstractGatewayWithEvents(t, nil, accounts...)
}

func newCtxAbstractGatewayWithEvents(t *testing.T, events []ctxObject, accounts ...ctxObject) *ctxGateway {
	return newCtxGateway(t, ctxAbstractDefinition,
		ctxSubgraph{
			name:   "accounts",
			sdl:    ctxAbstractAccountsSDL,
			events: events,
			rootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"accounts"}},
				{TypeName: "Subscription", FieldNames: []string{"accountUpdated"}},
				{TypeName: "Account", FieldNames: []string{"id", "customer", "fallbackTiers"}},
				{TypeName: "Team", FieldNames: []string{"id", "teamTiers", "wallet"}},
				{TypeName: "Person", FieldNames: []string{"id", "wallet"}},
			},
			childNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id"}}},
			keys: plan.FederationFieldConfigurations{
				{TypeName: "Account", SelectionSet: "id"},
				{TypeName: "Team", SelectionSet: "id"},
				{TypeName: "Person", SelectionSet: "id"},
				{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
			},
			respond: ctxExecutor{root: ctxObject{"accounts": ctxObjects(accounts...)}}.respond,
		},
		ctxEchoWalletSubgraph(ctxAbstractQuotesSDL, map[string]string{"quotes": "tiers"}, ctxAbstractProviders(), []plan.ContextArgument{ctxAbstractBinding()}),
	)
}

const (
	ctxTeamQuotes    = `{"teamWallet":{"quotes":"[\"FREE\",null]"}}`
	ctxPersonQuotes  = `{"personWallet":{"quotes":"[\"PRO\"]"}}`
	ctxTeamCall      = `tiers=["FREE",null] reps=[{"__typename":"Wallet","id":"w1"}]`
	ctxPersonCall    = `tiers=["PRO"] reps=[{"__typename":"Wallet","id":"w2"}]`
	ctxAbstractMixed = `{"data":{"accounts":[{"customer":` + ctxTeamQuotes + `},{"customer":` + ctxPersonQuotes + `}]}}`
)

func ctxMixedAccounts() []ctxObject {
	return []ctxObject{
		ctxAccount("a1", ctxTeam("t1", []any{"FREE", nil}, "w1"), []any{"PRO"}),
		ctxAccount("a2", ctxPerson("p1", "w2"), []any{"PRO"}),
	}
}

func TestContextCompatibilityUnion(t *testing.T) {
	t.Run("teams use the nearer provider and persons the outer provider", func(t *testing.T) {
		g := newCtxAbstractGateway(t, ctxMixedAccounts()...)
		assert.Equal(t, ctxAbstractMixed, g.execute(ctxAbstractQuery))
		assert.Equal(t, []string{ctxTeamCall, ctxPersonCall}, g.calls("quotes", "quotes", "tiers"))
		assert.Equal(t, "[String]", ctxVariableType(t, g, "quotes", "quotes", "tiers"))
	})

	t.Run("reversing the client fragment order keeps the result and the sent values", func(t *testing.T) {
		g := newCtxAbstractGateway(t, ctxMixedAccounts()...)
		assert.Equal(t, `{"data":{"accounts":[{"customer":`+ctxTeamQuotes+`},{"customer":`+ctxPersonQuotes+`}]}}`, g.execute(ctxAbstractQueryReversed))
		assert.Equal(t, []string{ctxTeamCall, ctxPersonCall}, g.calls("quotes", "quotes", "tiers"))
	})

	t.Run("only teams", func(t *testing.T) {
		g := newCtxAbstractGateway(t, ctxAccount("a1", ctxTeam("t1", []any{"FREE", nil}, "w1"), []any{"PRO"}))
		assert.Equal(t, `{"data":{"accounts":[{"customer":`+ctxTeamQuotes+`}]}}`, g.execute(ctxAbstractQuery))
		assert.Equal(t, []string{ctxTeamCall}, g.calls("quotes", "quotes", "tiers"))
	})

	t.Run("only persons", func(t *testing.T) {
		g := newCtxAbstractGateway(t, ctxAccount("a2", ctxPerson("p1", "w2"), []any{"PRO"}))
		assert.Equal(t, `{"data":{"accounts":[{"customer":`+ctxPersonQuotes+`}]}}`, g.execute(ctxAbstractQuery))
		assert.Equal(t, []string{ctxPersonCall}, g.calls("quotes", "quotes", "tiers"))
	})

	t.Run("a null value of the nearer source does not move the binding outward", func(t *testing.T) {
		g := newCtxAbstractGateway(t, ctxAccount("a1", ctxTeam("t1", nil, "w1"), []any{"PRO"}))
		assert.Equal(t, `{"data":{"accounts":[{"customer":{"teamWallet":{"quotes":"null"}}}]}}`, g.execute(ctxAbstractQuery))
		assert.Equal(t, []string{`tiers=null reps=[{"__typename":"Wallet","id":"w1"}]`}, g.calls("quotes", "quotes", "tiers"))
	})

	t.Run("a different outer value reaches only the persons", func(t *testing.T) {
		g := newCtxAbstractGateway(t,
			ctxAccount("a1", ctxTeam("t1", []any{"FREE", nil}, "w1"), []any{"GOLD"}),
			ctxAccount("a2", ctxPerson("p1", "w2"), []any{"GOLD"}),
		)
		assert.Equal(t, `{"data":{"accounts":[{"customer":`+ctxTeamQuotes+`},{"customer":{"personWallet":{"quotes":"[\"GOLD\"]"}}}]}}`, g.execute(ctxAbstractQuery))
	})
}

// The interface fixture: Party is an interface provider of the context "pricing" with one
// selection fragment per implementation.

const ctxInterfaceDefinition = `
	type Query {
		parties: [Party]
	}
	interface Party {
		id: ID!
		wallet: Wallet
	}
	type Team implements Party {
		id: ID!
		wallet: Wallet
		teamTiers: [String]
	}
	type Person implements Party {
		id: ID!
		wallet: Wallet
		personTiers: [String]
	}
	type Wallet {
		id: ID!
		quotes(tiers: [String]): String
	}`

const ctxInterfacePartiesSDL = `
	type Query {
		parties: [Party]
	}
	interface Party {
		id: ID!
		wallet: Wallet
	}
	type Team implements Party @key(fields: "id") {
		id: ID!
		wallet: Wallet
		teamTiers: [String]
	}
	type Person implements Party @key(fields: "id") {
		id: ID!
		wallet: Wallet
		personTiers: [String]
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
	}`

func newCtxInterfaceGateway(t *testing.T, parties ...ctxObject) *ctxGateway {
	return newCtxGateway(t, ctxInterfaceDefinition,
		ctxSubgraph{
			name: "accounts",
			sdl:  ctxInterfacePartiesSDL,
			rootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"parties"}},
				{TypeName: "Team", FieldNames: []string{"id", "wallet", "teamTiers"}},
				{TypeName: "Person", FieldNames: []string{"id", "wallet", "personTiers"}},
			},
			childNodes: []plan.TypeField{
				{TypeName: "Party", FieldNames: []string{"id", "wallet"}},
				{TypeName: "Wallet", FieldNames: []string{"id"}},
			},
			keys: plan.FederationFieldConfigurations{
				{TypeName: "Team", SelectionSet: "id"},
				{TypeName: "Person", SelectionSet: "id"},
				{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
			},
			respond: ctxExecutor{root: ctxObject{"parties": ctxObjects(parties...)}}.respond,
		},
		ctxEchoWalletSubgraph(ctxAbstractQuotesSDL, map[string]string{"quotes": "tiers"},
			[]plan.ContextProvider{{ContextName: "pricing", Provider: plan.AbstractContextProvider{
				TypeName: "Party", ConcreteTypeNames: []string{"Team", "Person"},
			}}},
			[]plan.ContextArgument{{
				ContextName: "pricing", TypeName: "Wallet", FieldName: "quotes", ArgumentName: "tiers",
				ContextSelection: "{ ... on Team { teamTiers } ... on Person { personTiers } }",
			}},
		),
	)
}

func TestContextCompatibilityInterface(t *testing.T) {
	const query = `
		query AbstractQuotes {
			parties {
				... on Team {
					teamWallet: wallet {
						quotes
					}
				}
				... on Person {
					personWallet: wallet {
						quotes
					}
				}
			}
		}`
	person := ctxPerson("p1", "w2")
	person["personTiers"] = []any{"PRO"}

	t.Run("each implementation supplies its own value", func(t *testing.T) {
		g := newCtxInterfaceGateway(t, ctxTeam("t1", []any{"FREE", nil}, "w1"), person)
		assert.Equal(t, `{"data":{"parties":[`+ctxTeamQuotes+`,`+ctxPersonQuotes+`]}}`, g.execute(query))
		assert.Equal(t, []string{ctxTeamCall, ctxPersonCall}, g.calls("quotes", "quotes", "tiers"))
	})

	t.Run("reversing the client fragments keeps the result", func(t *testing.T) {
		g := newCtxInterfaceGateway(t, person, ctxTeam("t1", []any{"FREE", nil}, "w1"))
		out := g.execute(`
			query AbstractQuotes {
				parties {
					... on Person {
						personWallet: wallet {
							quotes
						}
					}
					... on Team {
						teamWallet: wallet {
							quotes
						}
					}
				}
			}`)
		assert.Equal(t, `{"data":{"parties":[`+ctxPersonQuotes+`,`+ctxTeamQuotes+`]}}`, out)
		assert.Equal(t, []string{ctxTeamCall, ctxPersonCall}, g.calls("quotes", "quotes", "tiers"))
	})

	t.Run("a wallet selected through the interface field gets the value of its concrete type", func(t *testing.T) {
		g := newCtxInterfaceGateway(t, ctxTeam("t1", []any{"FREE", nil}, "w1"), person)
		out := g.execute(`{ parties { wallet { quotes } } }`)
		assert.Equal(t, `{"data":{"parties":[{"wallet":{"quotes":"[\"FREE\",null]"}},{"wallet":{"quotes":"[\"PRO\"]"}}]}}`, out)
	})
}

func ctxVariableType(t *testing.T, g *ctxGateway, subgraph, field, argument string) string {
	t.Helper()
	for _, request := range g.recorded(subgraph) {
		if got := request.variableType(t, field, argument); got != "<no variable>" {
			return got
		}
	}
	return "<no variable>"
}

// The list fixture: Account provides the context "lists" with several list shaped sources.
// The consumers on Wallet take list arguments of different wrappers.

const ctxListDefinition = `
	type Query {
		accounts: [Account]
		matrix: [[Account]]
	}
	type Account {
		id: ID!
		tiers: [String]
		strictTiers: [String!]
		rows: [[String!]!]!
		wallet: Wallet
	}
	type Wallet {
		id: ID!
		nullable(tiers: [String]): String
		strict(tiers: [String!]): String
		quotes(tiers: [String]): String
		grid(cells: [[String]]): String
	}`

const ctxListAccountsSDL = `
	type Query {
		accounts: [Account]
		matrix: [[Account]]
	}
	type Account @key(fields: "id") {
		id: ID!
		tiers: [String]
		strictTiers: [String!]
		rows: [[String!]!]!
		wallet: Wallet
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
	}`

const ctxListWalletsSDL = `
	type Wallet @key(fields: "id") {
		id: ID!
		nullable(tiers: [String]): String
		strict(tiers: [String!]): String
		quotes(tiers: [String]): String
		grid(cells: [[String]]): String
	}`

func ctxListBindings() []plan.ContextArgument {
	return []plan.ContextArgument{
		{ContextName: "lists", TypeName: "Wallet", FieldName: "nullable", ArgumentName: "tiers", ContextSelection: "{ strictTiers }"},
		{ContextName: "lists", TypeName: "Wallet", FieldName: "strict", ArgumentName: "tiers", ContextSelection: "{ strictTiers }"},
		{ContextName: "lists", TypeName: "Wallet", FieldName: "quotes", ArgumentName: "tiers", ContextSelection: "{ tiers }"},
		{ContextName: "lists", TypeName: "Wallet", FieldName: "grid", ArgumentName: "cells", ContextSelection: "{ rows }"},
	}
}

func ctxListAccount(id, wallet string, sources ctxObject) ctxObject {
	account := ctxObject{
		"__typename": "Account", "id": id, "wallet": ctxWalletRef(wallet),
		"tiers": nil, "strictTiers": []any{}, "rows": []any{},
	}
	for key, value := range sources {
		account[key] = value
	}
	return account
}

func newCtxListGateway(t *testing.T, root ctxObject) *ctxGateway {
	return newCtxGateway(t, ctxListDefinition,
		ctxSubgraph{
			name: "accounts",
			sdl:  ctxListAccountsSDL,
			rootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"accounts", "matrix"}},
				{TypeName: "Account", FieldNames: []string{"id", "tiers", "strictTiers", "rows", "wallet"}},
			},
			childNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id"}}},
			keys: plan.FederationFieldConfigurations{
				{TypeName: "Account", SelectionSet: "id"},
				{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
			},
			respond: ctxExecutor{root: root}.respond,
		},
		ctxEchoWalletSubgraph(ctxListWalletsSDL,
			map[string]string{"nullable": "tiers", "strict": "tiers", "quotes": "tiers", "grid": "cells"},
			[]plan.ContextProvider{{ContextName: "lists", Provider: plan.ConcreteContextProvider{TypeName: "Account"}}},
			ctxListBindings(),
		),
	)
}

func ctxSorted(values ...string) []string {
	sort.Strings(values)
	return values
}

func TestContextCompatibilitySiblingConsumers(t *testing.T) {
	t.Run("sibling consumers keep their declared list wrappers and both receive the value", func(t *testing.T) {
		g := newCtxListGateway(t, ctxObject{"accounts": ctxObjects(
			ctxListAccount("a1", "w1", ctxObject{"strictTiers": []any{"FREE", "PRO"}}),
		)})
		out := g.execute(`{ accounts { wallet { nullable strict } } }`)
		assert.Equal(t, `{"data":{"accounts":[{"wallet":{"nullable":"[\"FREE\",\"PRO\"]","strict":"[\"FREE\",\"PRO\"]"}}]}}`, out)
		assert.Equal(t, []string{`tiers=["FREE","PRO"] reps=[{"__typename":"Wallet","id":"w1"}]`}, g.calls("quotes", "nullable", "tiers"))
		assert.Equal(t, []string{`tiers=["FREE","PRO"] reps=[{"__typename":"Wallet","id":"w1"}]`}, g.calls("quotes", "strict", "tiers"))
		assert.Equal(t, "[String]", ctxVariableType(t, g, "quotes", "nullable", "tiers"))
		assert.Equal(t, "[String!]", ctxVariableType(t, g, "quotes", "strict", "tiers"))
	})

	t.Run("a [[String!]!]! source keeps its list rank for a [[String]] argument", func(t *testing.T) {
		g := newCtxListGateway(t, ctxObject{"accounts": ctxObjects(
			ctxListAccount("a1", "w1", ctxObject{"rows": []any{[]any{"A", "B"}, []any{}}}),
		)})
		out := g.execute(`{ accounts { wallet { grid } } }`)
		assert.Equal(t, `{"data":{"accounts":[{"wallet":{"grid":"[[\"A\",\"B\"],[]]"}}]}}`, out)
		assert.Equal(t, []string{`cells=[["A","B"],[]] reps=[{"__typename":"Wallet","id":"w1"}]`}, g.calls("quotes", "grid", "cells"))
		assert.Equal(t, "[[String]]", ctxVariableType(t, g, "quotes", "grid", "cells"))
	})
}

func TestContextCompatibilityListValues(t *testing.T) {
	t.Run("one id with distinct list values keeps type, nulls and order", func(t *testing.T) {
		g := newCtxListGateway(t, ctxObject{"accounts": ctxObjects(
			ctxListAccount("a1", "w1", ctxObject{"tiers": []any{"A"}}),
			ctxListAccount("a2", "w1", ctxObject{"tiers": []any{}}),
			ctxListAccount("a3", "w1", ctxObject{"tiers": nil}),
			ctxListAccount("a4", "w1", ctxObject{"tiers": []any{"A", "A"}}),
			ctxListAccount("a5", "w1", ctxObject{"tiers": []any{"A", nil}}),
			ctxListAccount("a6", "w1", ctxObject{"tiers": []any{nil, "B", nil}}),
		)})
		out := g.execute(`{ accounts { wallet { quotes } } }`)
		assert.Equal(t, `{"data":{"accounts":[`+
			`{"wallet":{"quotes":"[\"A\"]"}},`+
			`{"wallet":{"quotes":"[]"}},`+
			`{"wallet":{"quotes":"null"}},`+
			`{"wallet":{"quotes":"[\"A\",\"A\"]"}},`+
			`{"wallet":{"quotes":"[\"A\",null]"}},`+
			`{"wallet":{"quotes":"[null,\"B\",null]"}}]}}`, out)
		const rep = ` reps=[{"__typename":"Wallet","id":"w1"}]`
		assert.Equal(t, ctxSorted(
			`tiers=["A"]`+rep,
			`tiers=[]`+rep,
			`tiers=null`+rep,
			`tiers=["A","A"]`+rep,
			`tiers=["A",null]`+rep,
			`tiers=[null,"B",null]`+rep,
		), g.calls("quotes", "quotes", "tiers"))
		assert.Equal(t, "[String]", ctxVariableType(t, g, "quotes", "quotes", "tiers"))
	})

	t.Run("equal values on different ancestors share one call", func(t *testing.T) {
		g := newCtxListGateway(t, ctxObject{"accounts": ctxObjects(
			ctxListAccount("a1", "w1", ctxObject{"tiers": []any{"A"}}),
			ctxListAccount("a2", "w2", ctxObject{"tiers": []any{"A"}}),
			ctxListAccount("a3", "w1", ctxObject{"tiers": []any{"A"}}),
		)})
		out := g.execute(`{ accounts { wallet { quotes } } }`)
		assert.Equal(t, `{"data":{"accounts":[{"wallet":{"quotes":"[\"A\"]"}},{"wallet":{"quotes":"[\"A\"]"}},{"wallet":{"quotes":"[\"A\"]"}}]}}`, out)
		assert.Equal(t, []string{`tiers=["A"] reps=[{"__typename":"Wallet","id":"w1"},{"__typename":"Wallet","id":"w2"}]`},
			g.calls("quotes", "quotes", "tiers"))
	})
}

func TestContextCompatibilityNestedLists(t *testing.T) {
	t.Run("each entity keeps the ancestor at its own response path across empty and null rows", func(t *testing.T) {
		g := newCtxListGateway(t, ctxObject{"matrix": []any{
			[]any{},
			[]any{nil, ctxListAccount("a1", "w1", ctxObject{"tiers": []any{"FREE"}})},
			nil,
			[]any{ctxListAccount("a2", "w1", ctxObject{"tiers": []any{"PRO"}}), ctxListAccount("a3", "w2", ctxObject{"tiers": nil})},
		}})
		out := g.execute(`{ matrix { wallet { quotes } } }`)
		assert.Equal(t, `{"data":{"matrix":[[],[null,{"wallet":{"quotes":"[\"FREE\"]"}}],null,`+
			`[{"wallet":{"quotes":"[\"PRO\"]"}},{"wallet":{"quotes":"null"}}]]}}`, out)
		assert.Equal(t, ctxSorted(
			`tiers=["FREE"] reps=[{"__typename":"Wallet","id":"w1"}]`,
			`tiers=["PRO"] reps=[{"__typename":"Wallet","id":"w1"}]`,
			`tiers=null reps=[{"__typename":"Wallet","id":"w2"}]`,
		), g.calls("quotes", "quotes", "tiers"))
	})
}

func TestContextCompatibilityEnumList(t *testing.T) {
	const definition = `
		type Query { accounts: [Account] }
		enum Level { FREE PRO }
		type Account { id: ID! levels: [Level] wallet: Wallet }
		type Wallet { id: ID! levelQuotes(levels: [Level]): String }`
	t.Run("an enum list source and argument keep the enum type and order", func(t *testing.T) {
		g := newCtxGateway(t, definition,
			ctxSubgraph{
				name: "accounts",
				sdl: `
					type Query { accounts: [Account] }
					enum Level { FREE PRO }
					type Account @key(fields: "id") { id: ID! levels: [Level] wallet: Wallet }
					type Wallet @key(fields: "id", resolvable: false) { id: ID! }`,
				rootNodes: []plan.TypeField{
					{TypeName: "Query", FieldNames: []string{"accounts"}},
					{TypeName: "Account", FieldNames: []string{"id", "levels", "wallet"}},
				},
				childNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id"}}},
				keys: plan.FederationFieldConfigurations{
					{TypeName: "Account", SelectionSet: "id"},
					{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
				},
				respond: ctxExecutor{root: ctxObject{"accounts": ctxObjects(
					ctxObject{"__typename": "Account", "id": "a1", "levels": []any{"PRO", nil, "FREE"}, "wallet": ctxWalletRef("w1")},
				)}}.respond,
			},
			ctxEchoWalletSubgraph(`
				enum Level { FREE PRO }
				type Wallet @key(fields: "id") { id: ID! levelQuotes(levels: [Level]): String }`,
				map[string]string{"levelQuotes": "levels"},
				[]plan.ContextProvider{{ContextName: "levels", Provider: plan.ConcreteContextProvider{TypeName: "Account"}}},
				[]plan.ContextArgument{{ContextName: "levels", TypeName: "Wallet", FieldName: "levelQuotes", ArgumentName: "levels", ContextSelection: "{ levels }"}},
			),
		)
		assert.Equal(t, `{"data":{"accounts":[{"wallet":{"levelQuotes":"[\"PRO\",null,\"FREE\"]"}}]}}`, g.execute(`{ accounts { wallet { levelQuotes } } }`))
		assert.Equal(t, []string{`levels=["PRO",null,"FREE"] reps=[{"__typename":"Wallet","id":"w1"}]`}, g.calls("quotes", "levelQuotes", "levels"))
		assert.Equal(t, "[Level]", ctxVariableType(t, g, "quotes", "levelQuotes", "levels"))
	})
}

func TestContextCompatibilitySourceListError(t *testing.T) {
	t.Run("an error in a source list element fails only that argument", func(t *testing.T) {
		g := newCtxListGateway(t, ctxObject{"accounts": ctxObjects(
			ctxListAccount("a1", "w1", ctxObject{"tiers": []any{"A", ctxFieldError("tier unavailable")}}),
			ctxListAccount("a2", "w2", ctxObject{"tiers": []any{"PRO"}}),
		)})
		out := g.execute(`{ accounts { wallet { quotes } } }`)
		var response struct {
			Data   json.RawMessage `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &response), out)
		assert.Equal(t, `{"accounts":[{"wallet":{"quotes":null}},{"wallet":{"quotes":"[\"PRO\"]"}}]}`, string(response.Data))
		require.NotEmpty(t, response.Errors, out)
		assert.Contains(t, out, "tier unavailable")
		assert.NotContains(t, out, "_wg")
		assert.Equal(t, []string{`tiers=["PRO"] reps=[{"__typename":"Wallet","id":"w2"}]`}, g.calls("quotes", "quotes", "tiers"))
	})
}

// The multi fixture: Wallet.price takes two context arguments from the same Employee.

const ctxMultiDefinition = `
	type Query {
		employees: [Employee]
	}
	type Employee {
		id: ID!
		tier: String
		region: String
		wallet: Wallet
	}
	type Wallet {
		id: ID!
		price(tier: String, region: String): String
	}`

const ctxMultiEmployeesSDL = `
	type Query {
		employees: [Employee]
	}
	type Employee @key(fields: "id") {
		id: ID!
		tier: String
		region: String
		wallet: Wallet
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
	}`

const ctxMultiPricesSDL = `
	type Wallet @key(fields: "id") {
		id: ID!
		price(tier: String, region: String): String
	}`

func newCtxMultiGateway(t *testing.T, employees ...ctxObject) *ctxGateway {
	return newCtxGateway(t, ctxMultiDefinition,
		ctxSubgraph{
			name: "employees",
			sdl:  ctxMultiEmployeesSDL,
			rootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"employees"}},
				{TypeName: "Employee", FieldNames: []string{"id", "tier", "region", "wallet"}},
			},
			childNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id"}}},
			keys: plan.FederationFieldConfigurations{
				{TypeName: "Employee", SelectionSet: "id"},
				{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
			},
			respond: ctxExecutor{root: ctxObject{"employees": ctxObjects(employees...)}}.respond,
		},
		ctxSubgraph{
			name:      "prices",
			sdl:       ctxMultiPricesSDL,
			rootNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id", "price"}}},
			keys:      plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
			providers: []plan.ContextProvider{{ContextName: "staff", Provider: plan.ConcreteContextProvider{TypeName: "Employee"}}},
			arguments: []plan.ContextArgument{
				{ContextName: "staff", TypeName: "Wallet", FieldName: "price", ArgumentName: "tier", ContextSelection: "{ tier }"},
				{ContextName: "staff", TypeName: "Wallet", FieldName: "price", ArgumentName: "region", ContextSelection: "{ region }"},
			},
			respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
				return ctxObject{
					"__typename": "Wallet",
					"id":         representation["id"],
					"price": ctxResolver(func(args map[string]any) any {
						return ctxCompact(args["tier"]) + "/" + ctxCompact(args["region"])
					}),
				}
			}}.respond,
		},
	)
}

func ctxMultiEmployee(id string, tier, region any, wallet string) ctxObject {
	return ctxObject{"__typename": "Employee", "id": id, "tier": tier, "region": region, "wallet": ctxWalletRef(wallet)}
}

func TestContextCompatibilityMultipleArguments(t *testing.T) {
	t.Run("a consumer receives every context argument", func(t *testing.T) {
		g := newCtxMultiGateway(t,
			ctxMultiEmployee("e1", "FREE", "EU", "w1"),
			ctxMultiEmployee("e2", "PRO", nil, "w2"),
		)
		out := g.execute(`{ employees { wallet { price } } }`)
		assert.Equal(t, `{"data":{"employees":[{"wallet":{"price":"\"FREE\"/\"EU\""}},{"wallet":{"price":"\"PRO\"/null"}}]}}`, out)
		assert.Equal(t, ctxSorted(
			`tier="FREE" region="EU" reps=[{"__typename":"Wallet","id":"w1"}]`,
			`tier="PRO" region=null reps=[{"__typename":"Wallet","id":"w2"}]`,
		), g.calls("prices", "price", "tier", "region"))
		assert.Equal(t, "String", ctxVariableType(t, g, "prices", "price", "tier"))
		assert.Equal(t, "String", ctxVariableType(t, g, "prices", "price", "region"))
	})

	t.Run("equal tuples share a call and a tuple that differs in the second argument gets its own", func(t *testing.T) {
		g := newCtxMultiGateway(t,
			ctxMultiEmployee("e1", "FREE", "EU", "w1"),
			ctxMultiEmployee("e2", "FREE", "EU", "w2"),
			ctxMultiEmployee("e3", "FREE", "EU", "w1"),
			ctxMultiEmployee("e4", "FREE", "US", "w1"),
		)
		out := g.execute(`{ employees { wallet { price } } }`)
		assert.Equal(t, `{"data":{"employees":[`+
			`{"wallet":{"price":"\"FREE\"/\"EU\""}},{"wallet":{"price":"\"FREE\"/\"EU\""}},`+
			`{"wallet":{"price":"\"FREE\"/\"EU\""}},{"wallet":{"price":"\"FREE\"/\"US\""}}]}}`, out)
		assert.Equal(t, ctxSorted(
			`tier="FREE" region="EU" reps=[{"__typename":"Wallet","id":"w1"},{"__typename":"Wallet","id":"w2"}]`,
			`tier="FREE" region="US" reps=[{"__typename":"Wallet","id":"w1"}]`,
		), g.calls("prices", "price", "tier", "region"))
	})
}

// The plain owner fixture: the contextual owner of Wallet.quote can only be reached through
// Account.token, which no subgraph can supply. A second subgraph owns quote without an argument.

const ctxPlainDefinition = `
	type Query {
		account: Account
	}
	type Account {
		id: ID!
		token: ID!
		locale: String
		wallet: Wallet
	}
	type Wallet {
		id: ID!
		quote: String
		sku: String
	}`

func TestContextCompatibilityPlainOwner(t *testing.T) {
	t.Run("an unreachable contextual source makes the planner use the plain owner without a context argument", func(t *testing.T) {
		g := newCtxGateway(t, ctxPlainDefinition,
			ctxSubgraph{
				name: "source",
				sdl: `
					type Query {
						account: Account
					}
					type Account @key(fields: "id") {
						id: ID!
						wallet: Wallet
					}
					type Wallet @key(fields: "id", resolvable: false) {
						id: ID!
					}`,
				rootNodes: []plan.TypeField{
					{TypeName: "Query", FieldNames: []string{"account"}},
					{TypeName: "Account", FieldNames: []string{"id", "wallet"}},
				},
				childNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id"}}},
				keys: plan.FederationFieldConfigurations{
					{TypeName: "Account", SelectionSet: "id"},
					{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
				},
				respond: ctxExecutor{root: ctxObject{"account": ctxObject{"__typename": "Account", "id": "a1", "wallet": ctxWalletRef("w1")}}}.respond,
			},
			ctxSubgraph{
				name: "contextual",
				sdl: `
					type Account @key(fields: "token") {
						token: ID!
						locale: String
					}
					type Wallet @key(fields: "id") {
						id: ID!
						quote(input: String): String @shareable
						sku: String
					}`,
				rootNodes: []plan.TypeField{
					{TypeName: "Account", FieldNames: []string{"token", "locale"}},
					{TypeName: "Wallet", FieldNames: []string{"id", "quote", "sku"}},
				},
				keys: plan.FederationFieldConfigurations{
					{TypeName: "Account", SelectionSet: "token"},
					{TypeName: "Wallet", SelectionSet: "id"},
				},
				providers: []plan.ContextProvider{{ContextName: "account", Provider: plan.ConcreteContextProvider{TypeName: "Account"}}},
				arguments: []plan.ContextArgument{{ContextName: "account", TypeName: "Wallet", FieldName: "quote", ArgumentName: "input", ContextSelection: "{ locale }"}},
				respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
					return ctxObject{"__typename": "Wallet", "id": representation["id"], "sku": "S1", "quote": "CONTEXTUAL"}
				}}.respond,
			},
			ctxSubgraph{
				name: "ordinary",
				sdl: `
					type Wallet @key(fields: "id") {
						id: ID!
						quote: String @shareable
					}`,
				rootNodes: []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id", "quote"}}},
				keys:      plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
				respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
					return ctxObject{"__typename": "Wallet", "id": representation["id"], "quote": "PLAIN"}
				}}.respond,
			},
		)
		out := g.execute(`{ account { wallet { sku quote } } }`)
		assert.Equal(t, `{"data":{"account":{"wallet":{"sku":"S1","quote":"PLAIN"}}}}`, out)
		assert.Empty(t, g.calls("contextual", "quote", "input"))
		assert.Equal(t, []string{`reps=[{"__typename":"Wallet","id":"w1"}]`}, g.calls("ordinary", "quote"))
		for _, request := range g.recorded("ordinary") {
			assert.NotContains(t, string(request.Variables), "_wg")
		}
	})
}

func TestContextCompatibilityDefer(t *testing.T) {
	t.Run("providers and errors stay local to their patch", func(t *testing.T) {
		failed := ctxTeam("t1", []any{"FREE", nil}, "w1")
		failed["teamTiers"] = ctxFieldError("tiers unavailable")
		g := newCtxAbstractGateway(t,
			ctxAccount("a1", failed, []any{"PRO"}),
			ctxAccount("a2", ctxTeam("t2", []any{"FREE", nil}, "w3"), []any{"PRO"}),
			ctxAccount("a3", ctxPerson("p1", "w2"), []any{"PRO"}),
		)
		payloads := g.executeDefer(`
			query AbstractQuotes {
				accounts {
					id
					... @defer {
						customer {
							... on Team {
								teamWallet: wallet {
									quotes
								}
							}
							... on Person {
								personWallet: wallet {
									quotes
								}
							}
						}
					}
				}
			}`)
		require.NotEmpty(t, payloads)
		type patch struct {
			Data    json.RawMessage `json:"data"`
			SubPath []int           `json:"subPath"`
			Errors  []struct {
				Message string `json:"message"`
				Path    []any  `json:"path"`
			} `json:"errors"`
		}
		patches := map[int]patch{}
		for _, payload := range payloads {
			assert.NotContains(t, payload, "__internal")
			assert.NotContains(t, payload, "_wg")
			var message struct {
				Incremental []patch `json:"incremental"`
			}
			require.NoError(t, json.Unmarshal([]byte(payload), &message), payload)
			for _, p := range message.Incremental {
				require.Len(t, p.SubPath, 1, payload)
				patches[p.SubPath[0]] = p
			}
		}
		require.Len(t, patches, 3, "%q", payloads)
		assert.Equal(t, `{"customer":{"teamWallet":{"quotes":null}}}`, string(patches[0].Data))
		// A hidden source has no public name of its own, so the path must start with the client-selected
		// prefix and may end there or at the source field. The number of errors is not part of the contract.
		require.NotEmpty(t, patches[0].Errors)
		for _, e := range patches[0].Errors {
			assert.Equal(t, "tiers unavailable", e.Message)
			if assert.GreaterOrEqual(t, len(e.Path), 3, "%v", e.Path) {
				assert.Equal(t, []any{"accounts", float64(0), "customer"}, e.Path[:3])
			}
			if len(e.Path) > 3 {
				assert.Equal(t, []any{"teamTiers"}, e.Path[3:])
			}
		}
		assert.Equal(t, `{"customer":{"teamWallet":{"quotes":"[\"FREE\",null]"}}}`, string(patches[1].Data))
		assert.Empty(t, patches[1].Errors)
		assert.Equal(t, `{"customer":{"personWallet":{"quotes":"[\"PRO\"]"}}}`, string(patches[2].Data))
		assert.Empty(t, patches[2].Errors)
		assert.Equal(t, ctxSorted(
			`tiers=["FREE",null] reps=[{"__typename":"Wallet","id":"w3"}]`,
			ctxPersonCall,
		), g.calls("quotes", "quotes", "tiers"))
	})
}

func TestContextCompatibilitySubscription(t *testing.T) {
	t.Run("events alternate provider types and a failed source event leaves the next event unaffected", func(t *testing.T) {
		failedPerson := ctxAccount("a2", ctxPerson("p1", "w2"), ctxFieldError("fallback unavailable"))
		g := newCtxAbstractGatewayWithEvents(t, []ctxObject{
			{"accountUpdated": ctxAccount("a1", ctxTeam("t1", []any{"FREE", nil}, "w1"), []any{"PRO"})},
			{"accountUpdated": failedPerson},
			{"accountUpdated": ctxAccount("a3", ctxTeam("t2", []any{"FREE", nil}, "w3"), []any{"PRO"})},
		})
		messages := g.executeSubscription(`
			subscription AbstractQuotes {
				accountUpdated {
					customer {
						... on Team {
							teamWallet: wallet {
								quotes
							}
						}
						... on Person {
							personWallet: wallet {
								quotes
							}
						}
					}
				}
			}`)
		require.Len(t, messages, 3)
		assert.Equal(t, `{"data":{"accountUpdated":{"customer":`+ctxTeamQuotes+`}}}`, messages[0])
		var failed struct {
			Data   json.RawMessage `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		require.NoError(t, json.Unmarshal([]byte(messages[1]), &failed), messages[1])
		assert.Equal(t, `{"accountUpdated":{"customer":{"personWallet":{"quotes":null}}}}`, string(failed.Data))
		require.NotEmpty(t, failed.Errors, messages[1])
		assert.Contains(t, messages[1], "fallback unavailable")
		assert.Equal(t, `{"data":{"accountUpdated":{"customer":`+ctxTeamQuotes+`}}}`, messages[2])
		for _, message := range messages {
			assert.NotContains(t, message, "__internal")
			assert.NotContains(t, message, "_wg")
		}
		assert.Equal(t, ctxSorted(
			ctxTeamCall,
			`tiers=["FREE",null] reps=[{"__typename":"Wallet","id":"w3"}]`,
		), g.calls("quotes", "quotes", "tiers"))
	})
}

func TestContextCompatibilityPostprocessor(t *testing.T) {
	options := map[string][]postprocess.ProcessorOption{
		"defaults":                 nil,
		"schedule fetches":         {postprocess.EnableScheduleFetches()},
		"multi fetch":              {postprocess.EnableMultiFetch()},
		"schedule and multi fetch": {postprocess.EnableScheduleFetches(), postprocess.EnableMultiFetch()},
	}
	for name, option := range options {
		t.Run(name+" gives the same response for two consumer branches with different providers", func(t *testing.T) {
			g := newCtxAbstractGateway(t, ctxMixedAccounts()...)
			g.postprocess = option
			assert.Equal(t, ctxAbstractMixed, g.execute(ctxAbstractQuery))
			assert.Equal(t, []string{ctxTeamCall, ctxPersonCall}, g.calls("quotes", "quotes", "tiers"))
		})
	}
}
