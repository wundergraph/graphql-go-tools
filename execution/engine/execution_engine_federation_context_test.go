package engine

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/execution/graphql"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/graphql_datasource"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

// Context arguments: the federation directives @context and @fromContext.
//
// A type annotated with @context(name: "userContext") sets a context. A field argument
// annotated with @fromContext(field: "$userContext { isoCode }") takes its value from the
// nearest enclosing object that sets that context, instead of from the client. Composition
// removes such arguments from the client schema, so clients never see or pass them.
//
// The engine does not read the directives. Each data source's metadata lists its context
// providers (the types that set a context) and its context arguments (the field arguments
// that read one, with the selection to read). The subgraph schemas in these tests show the
// directives as comments for that reason.
//
// To fill a context argument the engine:
//   - adds the selected field to the provider's selection set, if the client didn't select it,
//     and hides it from the client response;
//   - fetches the field with the context argument in its own entity fetch, because a value
//     can't be read from a response and sent in the same request;
//   - sends the value read from each object's own provider as a request variable. A variable
//     has one value per request, so objects with different values go in different requests.
//
// Tests for behaviour the engine doesn't have yet are skipped with one of the reasons below.

// Reasons a context argument test is skipped. When the engine gains one of these
// capabilities, delete its constant: the compiler then lists the tests to unskip.
const (
	skipNoContextPlanning = "the planner does not resolve context arguments yet"
	skipNoContextValues   = "the engine does not send context values to subgraphs yet"
	skipNoContextGrouping = "the loader does not split requests by context value yet"
)

// federationContextSDL is the accounts subgraph. User and Team set userContext, and every
// Transaction field with an isoCode or locale argument reads it from the nearest of the two.
const federationContextSDL = `
	type Query {
		user: User!
		users: [User!]!
		team: Team!
		# Reaches Transaction with no object that sets userContext on the way.
		transaction: Transaction!
	}

	# @context(name: "userContext")
	type User @key(fields: "id") {
		id: ID!
		isoCode: String
		locale: String
		lastTransaction: Transaction!
		transactions: [Transaction!]!
		account: Account!
	}

	# Also sets userContext, so a member's transactions have two enclosing objects that set it.
	# @context(name: "userContext")
	type Team {
		isoCode: String
		locale: String
		members: [User!]!
	}

	type Account {
		lastTransaction: Transaction!
	}

	type Transaction @key(fields: "id") {
		id: ID!
		amount: Int!
		# isoCode: String @fromContext(field: "$userContext { isoCode }")
		amountInUserCurrency(isoCode: String): Int!
		# A second field reading the same context.
		# isoCode: String @fromContext(field: "$userContext { isoCode }")
		feeInUserCurrency(isoCode: String): Int!
		# A client argument next to a context argument.
		# isoCode: String @fromContext(field: "$userContext { isoCode }")
		convertedAmount(precision: Int, isoCode: String): Int!
		# Two context arguments on one field.
		# isoCode: String @fromContext(field: "$userContext { isoCode }")
		# locale: String @fromContext(field: "$userContext { locale }")
		formattedAmount(isoCode: String, locale: String): String!
	}`

// federationContextClientSDL is the client schema for federationContextSDL. It has none of the context arguments.
const federationContextClientSDL = `
	type Query {
		user: User!
		users: [User!]!
		team: Team!
		transaction: Transaction!
	}

	type User {
		id: ID!
		isoCode: String
		locale: String
		lastTransaction: Transaction!
		transactions: [Transaction!]!
		account: Account!
	}

	type Team {
		isoCode: String
		locale: String
		members: [User!]!
	}

	type Account {
		lastTransaction: Transaction!
	}

	type Transaction {
		id: ID!
		amount: Int!
		amountInUserCurrency: Int!
		feeInUserCurrency: Int!
		convertedAmount(precision: Int): Int!
		formattedAmount: String!
	}`

// federationContextEntityQuery is the entity fetch for amountInUserCurrency.
// $a carries the isoCode read from the enclosing User.
const federationContextEntityQuery = `query($representations: [_Any!]!, $a: String){_entities(representations: $representations){... on Transaction {__typename amountInUserCurrency(isoCode: $a)}}}`

// TestExecutionEngine_FederationContext checks the requests each subgraph receives for
// context arguments, and the response the client gets back.
func TestExecutionEngine_FederationContext(t *testing.T) {
	t.Parallel()

	t.Run("consumer directly beneath its provider", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { lastTransaction { amountInUserCurrency } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				// The client didn't select isoCode: it is fetched for the engine and left out of the response.
				`{"query":"{user {lastTransaction {id __typename} isoCode}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"lastTransaction":{"id":"t1","__typename":"Transaction"},"isoCode":"EUR"}}}`,
				},
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"EUR","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":92}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"user":{"lastTransaction":{"amountInUserCurrency":92}}}}`,
	}))

	t.Run("consumer below an intermediate object", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { account { lastTransaction { amountInUserCurrency } } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				// isoCode is added to user, two levels above the consumer.
				`{"query":"{user {account {lastTransaction {id __typename}} isoCode}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"account":{"lastTransaction":{"id":"t1","__typename":"Transaction"}},"isoCode":"EUR"}}}`,
				},
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"EUR","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":92}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"user":{"account":{"lastTransaction":{"amountInUserCurrency":92}}}}}`,
	}))

	t.Run("providers in a list, each with its own value", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextGrouping,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ users { lastTransaction { amountInUserCurrency } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				// u1 (EUR) -> t1, u2 (USD) -> t2, u3 (EUR) -> t3.
				`{"query":"{users {lastTransaction {id __typename} isoCode}}"}`: {
					statusCode: 200,
					body:       `{"data":{"users":[{"lastTransaction":{"id":"t1","__typename":"Transaction"},"isoCode":"EUR"},{"lastTransaction":{"id":"t2","__typename":"Transaction"},"isoCode":"USD"},{"lastTransaction":{"id":"t3","__typename":"Transaction"},"isoCode":"EUR"}]}}`,
				},
				// One request per distinct value. Transactions whose users share a value share a request.
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"EUR","representations":[{"__typename":"Transaction","id":"t1"},{"__typename":"Transaction","id":"t3"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":92},{"__typename":"Transaction","amountInUserCurrency":37}]}}`,
				},
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"USD","representations":[{"__typename":"Transaction","id":"t2"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":110}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"users":[{"lastTransaction":{"amountInUserCurrency":92}},{"lastTransaction":{"amountInUserCurrency":110}},{"lastTransaction":{"amountInUserCurrency":37}}]}}`,
	}))

	t.Run("client passes a value for the context argument", runWithAndCompareError(ExecutionEngineTestCase{
		schema:    federationContextSchema(t, federationContextClientSDL),
		operation: federationContextOperation(`{ user { lastTransaction { amountInUserCurrency(isoCode: "USD") } } }`),
		dataSources: []plan.DataSource{
			// Validation rejects the operation before any request is sent, so this response is never used.
			federationContextAccounts(t, map[string]sendResponse{
				`{"query":"{user {lastTransaction {id __typename} isoCode}}"}`: {statusCode: 200, body: `{}`},
			}),
		},
	}, `Unknown argument "isoCode" on field "Transaction.amountInUserCurrency"., locations: [{Line:1 Column:49}], path: []`))
}

// TestExecutionEngine_FederationContextValues checks which value a context argument receives:
// when the client also selects the provider field, when two enclosing objects set the context,
// when another subgraph owns the provider field, and when the value is null.
func TestExecutionEngine_FederationContextValues(t *testing.T) {
	t.Parallel()

	t.Run("client selects the provider field", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { isoCode lastTransaction { amountInUserCurrency } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				// The client's isoCode is used: it is not selected a second time.
				`{"query":"{user {isoCode lastTransaction {id __typename}}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"isoCode":"EUR","lastTransaction":{"id":"t1","__typename":"Transaction"}}}}`,
				},
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"EUR","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":92}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"user":{"isoCode":"EUR","lastTransaction":{"amountInUserCurrency":92}}}}`,
	}))

	t.Run("client selects the provider field under an alias", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { code: isoCode lastTransaction { amountInUserCurrency } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				// The value is read through the client's alias.
				`{"query":"{user {code: isoCode lastTransaction {id __typename}}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"code":"EUR","lastTransaction":{"id":"t1","__typename":"Transaction"}}}}`,
				},
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"EUR","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":92}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"user":{"code":"EUR","lastTransaction":{"amountInUserCurrency":92}}}}`,
	}))

	t.Run("two enclosing objects set the same context", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ team { isoCode members { lastTransaction { amountInUserCurrency } } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				// The team is EUR and its member is USD. isoCode is added to the member, the nearer of the two.
				`{"query":"{team {isoCode members {lastTransaction {id __typename} isoCode}}}"}`: {
					statusCode: 200,
					body:       `{"data":{"team":{"isoCode":"EUR","members":[{"lastTransaction":{"id":"t1","__typename":"Transaction"},"isoCode":"USD"}]}}}`,
				},
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"USD","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":110}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"team":{"isoCode":"EUR","members":[{"lastTransaction":{"amountInUserCurrency":110}}]}}}`,
	}))

	t.Run("provider field owned by another subgraph", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { lastTransaction { amountInUserCurrency } } }`),
		dataSources: federationContextAccountsAndUsers(t,
			map[string]sendResponse{
				// accounts doesn't resolve isoCode, so it returns the user's key for the users subgraph.
				`{"query":"{user {lastTransaction {id __typename} __typename id}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"lastTransaction":{"id":"t1","__typename":"Transaction"},"__typename":"User","id":"u1"}}}`,
				},
				// Sent after the users subgraph has returned isoCode.
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"EUR","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":92}]}}`,
				},
			},
			map[string]sendResponse{
				`{"query":"query($representations: [_Any!]!){_entities(representations: $representations){... on User {__typename isoCode}}}","variables":{"representations":[{"__typename":"User","id":"u1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"User","isoCode":"EUR"}]}}`,
				},
			},
		),
		expectedResponse: `{"data":{"user":{"lastTransaction":{"amountInUserCurrency":92}}}}`,
	}))

	t.Run("provider field value is null", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { lastTransaction { amountInUserCurrency } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				`{"query":"{user {lastTransaction {id __typename} isoCode}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"lastTransaction":{"id":"t1","__typename":"Transaction"},"isoCode":null}}}`,
				},
				// null is sent as the value. What it means is up to the subgraph.
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":null,"representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":50}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"user":{"lastTransaction":{"amountInUserCurrency":50}}}}`,
	}))

	t.Run("no provider on the path", runWithAndCompareError(ExecutionEngineTestCase{
		skipReason: skipNoContextPlanning,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ transaction { amountInUserCurrency } }`),
		dataSources: []plan.DataSource{
			// Planning fails before any request is sent, so this response is never used.
			federationContextAccounts(t, map[string]sendResponse{
				`{"query":"{transaction {amountInUserCurrency}}"}`: {statusCode: 200, body: `{}`},
			}),
		},
	}, `context argument Transaction.amountInUserCurrency(isoCode:): no type on the path sets context "userContext"`))
}

// TestExecutionEngine_FederationContextRequests checks what is sent to the subgraph for context
// arguments: how objects are grouped into requests, how context arguments sit next to client
// arguments and each other, and what happens when the provider can't be fetched.
func TestExecutionEngine_FederationContextRequests(t *testing.T) {
	t.Parallel()

	t.Run("several consumers in a list under one provider", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { transactions { amountInUserCurrency } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				`{"query":"{user {transactions {id __typename} isoCode}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"transactions":[{"id":"t1","__typename":"Transaction"},{"id":"t2","__typename":"Transaction"}],"isoCode":"EUR"}}}`,
				},
				// All transactions share their user's value, so one request carries them all.
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"EUR","representations":[{"__typename":"Transaction","id":"t1"},{"__typename":"Transaction","id":"t2"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":92},{"__typename":"Transaction","amountInUserCurrency":37}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"user":{"transactions":[{"amountInUserCurrency":92},{"amountInUserCurrency":37}]}}}`,
	}))

	t.Run("same entity under two providers with different values", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextGrouping,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ users { lastTransaction { amountInUserCurrency } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				// u1 (EUR) and u2 (USD) share transaction t1.
				`{"query":"{users {lastTransaction {id __typename} isoCode}}"}`: {
					statusCode: 200,
					body:       `{"data":{"users":[{"lastTransaction":{"id":"t1","__typename":"Transaction"},"isoCode":"EUR"},{"lastTransaction":{"id":"t1","__typename":"Transaction"},"isoCode":"USD"}]}}`,
				},
				// t1 is fetched once per value: results for different values are not deduplicated.
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"EUR","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":92}]}}`,
				},
				`{"query":"` + federationContextEntityQuery + `","variables":{"a":"USD","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":100}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"users":[{"lastTransaction":{"amountInUserCurrency":92}},{"lastTransaction":{"amountInUserCurrency":100}}]}}`,
	}))

	t.Run("client argument next to a context argument", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { lastTransaction { convertedAmount(precision: 2) } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				`{"query":"{user {lastTransaction {id __typename} isoCode}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"lastTransaction":{"id":"t1","__typename":"Transaction"},"isoCode":"EUR"}}}`,
				},
				// The client's precision is $a and the context value is $b.
				`{"query":"query($representations: [_Any!]!, $a: Int, $b: String){_entities(representations: $representations){... on Transaction {__typename convertedAmount(precision: $a, isoCode: $b)}}}","variables":{"a":2,"b":"EUR","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","convertedAmount":9200}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"user":{"lastTransaction":{"convertedAmount":9200}}}}`,
	}))

	t.Run("two context arguments on one field", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { lastTransaction { formattedAmount } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				// Both selected fields are added to the user.
				`{"query":"{user {lastTransaction {id __typename} isoCode locale}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"lastTransaction":{"id":"t1","__typename":"Transaction"},"isoCode":"EUR","locale":"de-DE"}}}`,
				},
				`{"query":"query($representations: [_Any!]!, $a: String, $b: String){_entities(representations: $representations){... on Transaction {__typename formattedAmount(isoCode: $a, locale: $b)}}}","variables":{"a":"EUR","b":"de-DE","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","formattedAmount":"92,00 €"}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"user":{"lastTransaction":{"formattedAmount":"92,00 €"}}}}`,
	}))

	t.Run("two consumer fields read the same context", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { lastTransaction { amountInUserCurrency feeInUserCurrency } } }`),
		dataSources: []plan.DataSource{
			federationContextAccounts(t, map[string]sendResponse{
				// isoCode is added once for both fields.
				`{"query":"{user {lastTransaction {id __typename} isoCode}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"lastTransaction":{"id":"t1","__typename":"Transaction"},"isoCode":"EUR"}}}`,
				},
				// Both fields read the same value, so they share one variable.
				`{"query":"query($representations: [_Any!]!, $a: String){_entities(representations: $representations){... on Transaction {__typename amountInUserCurrency(isoCode: $a) feeInUserCurrency(isoCode: $a)}}}","variables":{"a":"EUR","representations":[{"__typename":"Transaction","id":"t1"}]}}`: {
					statusCode: 200,
					body:       `{"data":{"_entities":[{"__typename":"Transaction","amountInUserCurrency":92,"feeInUserCurrency":2}]}}`,
				},
			}),
		},
		expectedResponse: `{"data":{"user":{"lastTransaction":{"amountInUserCurrency":92,"feeInUserCurrency":2}}}}`,
	}))

	t.Run("fetching the provider field fails", runWithoutError(ExecutionEngineTestCase{
		skipReason: skipNoContextValues,
		schema:     federationContextSchema(t, federationContextClientSDL),
		operation:  federationContextOperation(`{ user { lastTransaction { amountInUserCurrency } } }`),
		dataSources: federationContextAccountsAndUsers(t,
			// There is no entity fetch for amountInUserCurrency: without isoCode it is not sent.
			map[string]sendResponse{
				`{"query":"{user {lastTransaction {id __typename} __typename id}}"}`: {
					statusCode: 200,
					body:       `{"data":{"user":{"lastTransaction":{"id":"t1","__typename":"Transaction"},"__typename":"User","id":"u1"}}}`,
				},
			},
			map[string]sendResponse{
				`{"query":"query($representations: [_Any!]!){_entities(representations: $representations){... on User {__typename isoCode}}}","variables":{"representations":[{"__typename":"User","id":"u1"}]}}`: {
					statusCode: 200,
					body:       `{"errors":[{"message":"users subgraph unavailable"}]}`,
				},
			},
		),
		// Errors follow the engine's existing rules for a failed fetch and a missing non-null field.
		expectedResponse: `{"errors":[{"message":"Failed to fetch from Subgraph 'users' at Path 'user'."},{"message":"Cannot return null for non-nullable field 'Query.user.lastTransaction.amountInUserCurrency'.","path":["user","lastTransaction","amountInUserCurrency"]}],"data":null}`,
	}))
}

// federationContextSchema parses the client schema sdl.
func federationContextSchema(t *testing.T, sdl string) *graphql.Schema {
	t.Helper()

	schema, err := graphql.NewSchemaFromString(sdl)
	require.NoError(t, err)
	return schema
}

// federationContextOperation returns the client request for query, which has no variables or operation name.
func federationContextOperation(query string) func(t *testing.T) graphql.Request {
	return func(t *testing.T) graphql.Request {
		return graphql.Request{Query: query}
	}
}

// federationContextAccounts builds the accounts subgraph of federationContextSDL.
func federationContextAccounts(t *testing.T, responses map[string]sendResponse) plan.DataSource {
	t.Helper()

	return federationContextDataSource(t, "accounts", federationContextSDL,
		&plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"user", "users", "team", "transaction"}},
				{TypeName: "User", FieldNames: []string{"id", "isoCode", "locale", "lastTransaction", "transactions", "account"}},
				{TypeName: "Transaction", FieldNames: []string{"id", "amount", "amountInUserCurrency", "feeInUserCurrency", "convertedAmount", "formattedAmount"}},
			},
			ChildNodes: []plan.TypeField{
				{TypeName: "Team", FieldNames: []string{"isoCode", "locale", "members"}},
				{TypeName: "Account", FieldNames: []string{"lastTransaction"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "User", SelectionSet: "id"},
					{TypeName: "Transaction", SelectionSet: "id"},
				},
				ContextProviders: []plan.ContextProvider{
					{ContextName: "userContext", Provider: plan.ConcreteContextProvider{TypeName: "User"}},
					{ContextName: "userContext", Provider: plan.ConcreteContextProvider{TypeName: "Team"}},
				},
				ContextArguments: []plan.ContextArgument{
					federationContextArgument("amountInUserCurrency", "isoCode"),
					federationContextArgument("feeInUserCurrency", "isoCode"),
					federationContextArgument("convertedAmount", "isoCode"),
					federationContextArgument("formattedAmount", "isoCode"),
					federationContextArgument("formattedAmount", "locale"),
				},
			},
		},
		responses,
	)
}

// federationContextAccountsAndUsers builds two subgraphs: accounts, where User sets userContext but
// declares isoCode external, and users, which owns User.isoCode.
func federationContextAccountsAndUsers(t *testing.T, accountsResponses, usersResponses map[string]sendResponse) []plan.DataSource {
	t.Helper()

	accounts := federationContextDataSource(t, "accounts", `
		type Query {
			user: User!
		}

		# @context(name: "userContext")
		type User @key(fields: "id") {
			id: ID!
			isoCode: String @external
			lastTransaction: Transaction!
		}

		type Transaction @key(fields: "id") {
			id: ID!
			amount: Int!
			# isoCode: String @fromContext(field: "$userContext { isoCode }")
			amountInUserCurrency(isoCode: String): Int!
		}`,
		&plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"user"}},
				{TypeName: "User", FieldNames: []string{"id", "lastTransaction"}, ExternalFieldNames: []string{"isoCode"}},
				{TypeName: "Transaction", FieldNames: []string{"id", "amount", "amountInUserCurrency"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "User", SelectionSet: "id"},
					{TypeName: "Transaction", SelectionSet: "id"},
				},
				ContextProviders: []plan.ContextProvider{
					{ContextName: "userContext", Provider: plan.ConcreteContextProvider{TypeName: "User"}},
				},
				ContextArguments: []plan.ContextArgument{
					federationContextArgument("amountInUserCurrency", "isoCode"),
				},
			},
		},
		accountsResponses,
	)

	users := federationContextDataSource(t, "users", `
		type User @key(fields: "id") {
			id: ID!
			isoCode: String
		}`,
		&plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "User", FieldNames: []string{"id", "isoCode"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "User", SelectionSet: "id"},
				},
			},
		},
		usersResponses,
	)

	return []plan.DataSource{accounts, users}
}

// federationContextArgument fills Transaction.<field>(<argument>:) with the field of the same
// name on the nearest enclosing object that sets userContext.
func federationContextArgument(field, argument string) plan.ContextArgument {
	return plan.ContextArgument{
		ContextName:      "userContext",
		TypeName:         "Transaction",
		FieldName:        field,
		ArgumentName:     argument,
		ContextSelection: "{ " + argument + " }",
	}
}

// federationContextDataSource builds a subgraph named name, served at https://<name>/.
// Building it validates the context configuration, even when the test using it is skipped.
func federationContextDataSource(t *testing.T, name, sdl string, metadata *plan.DataSourceMetadata, responses map[string]sendResponse) plan.DataSource {
	t.Helper()

	return mustGraphqlDataSourceConfigurationWithName(t, name, name,
		mustFactory(t, testConditionalNetHttpClient(t, conditionalTestCase{
			expectedHost: name,
			expectedPath: "/",
			responses:    responses,
		})),
		metadata,
		mustConfiguration(t, graphql_datasource.ConfigurationInput{
			Fetch: &graphql_datasource.FetchConfiguration{
				URL:    "https://" + name + "/",
				Method: "POST",
			},
			SchemaConfiguration: mustSchemaConfig(t,
				&graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: sdl},
				sdl,
			),
		}),
	)
}
