package engine

import (
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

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
