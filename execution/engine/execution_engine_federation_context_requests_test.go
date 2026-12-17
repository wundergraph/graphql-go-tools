package engine

import (
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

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
