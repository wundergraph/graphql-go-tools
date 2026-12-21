package plan

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astnormalization"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astvalidation"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafeparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/operationreport"
)

// contextProvidersSchema is the schema of the accounts subgraph used by the context provider tests.
// The operations never pass the context arguments, so it also serves as the client schema.
const contextProvidersSchema = `
	# This schema has no @key, @context or @fromContext directives on purpose.
	# The engine reads them from the federation metadata, not from the schema,
	# so the tests add them there. The comments below show what they add.

	type Query {
		user: User
		team: Team
		node: Node
		transaction: Transaction
	}

	interface Node {
		id: ID!
	}

	# Tests add: @key(fields: "id") @context(name: "userContext")
	type User implements Node {
		id: ID!
		isoCode: String!
		lastTransaction: Transaction!
	}

	# Some tests add: @context(name: "userContext")
	type Team implements Node {
		id: ID!
		isoCode: String!
		members: [User!]!
		lastTransaction: Transaction!
		# Tests add: isoCode: @fromContext(field: "$userContext { isoCode }")
		budget(isoCode: String): Int!
	}

	# Tests add: @key(fields: "id")
	type Transaction {
		id: ID!
		# Tests add: isoCode: @fromContext(field: "$userContext { isoCode }")
		amount(isoCode: String): Int!
	}
`

// TestNodeSelectionVisitor_ContextArgumentProviders checks which provider node selection finds
// for each context argument, and the error when no type on the path sets the context.
func TestNodeSelectionVisitor_ContextArgumentProviders(t *testing.T) {
	amountArgument := ContextArgument{
		ContextName:      "userContext",
		TypeName:         "Transaction",
		FieldName:        "amount",
		ArgumentName:     "isoCode",
		ContextSelection: "{ isoCode }",
	}
	budgetArgument := ContextArgument{
		ContextName:      "userContext",
		TypeName:         "Team",
		FieldName:        "budget",
		ArgumentName:     "isoCode",
		ContextSelection: "{ isoCode }",
	}

	testCases := []struct {
		name              string
		operation         string
		providerTypeNames []string // providerTypeNames are the types that set the context in the accounts subgraph
		usersSubgraph     bool     // usersSubgraph adds a users subgraph in which User also sets the context
		expectedProviders []contextArgumentProvider
		expectedError     string
	}{
		{
			name:              "field without context arguments",
			operation:         `{ user { isoCode } }`,
			providerTypeNames: []string{"User"},
		},
		{
			name:              "provider directly above the owning object",
			operation:         `{ user { lastTransaction { amount } } }`,
			providerTypeNames: []string{"User"},
			expectedProviders: []contextArgumentProvider{
				{argument: amountArgument, typeName: "User", path: "query.user"},
			},
		},
		{
			name:              "nearest of two providers on the path",
			operation:         `{ team { members { lastTransaction { amount } } } }`,
			providerTypeNames: []string{"User", "Team"},
			expectedProviders: []contextArgumentProvider{
				{argument: amountArgument, typeName: "User", path: "query.team.members"},
			},
		},
		{
			name:              "provider on an inline fragment",
			operation:         `{ node { ... on User { lastTransaction { amount } } } }`,
			providerTypeNames: []string{"User"},
			expectedProviders: []contextArgumentProvider{
				{argument: amountArgument, typeName: "User", path: "query.node.$0User"},
			},
		},
		{
			name:              "same field in two places with different providers",
			operation:         `{ user { lastTransaction { amount } } team { lastTransaction { amount } } }`,
			providerTypeNames: []string{"User", "Team"},
			expectedProviders: []contextArgumentProvider{
				{argument: amountArgument, typeName: "User", path: "query.user"},
				{argument: amountArgument, typeName: "Team", path: "query.team"},
			},
		},
		{
			name:              "no provider on the path",
			operation:         `{ transaction { amount } }`,
			providerTypeNames: []string{"User"},
			expectedError:     `internal: context argument Transaction.amount(isoCode:): no type on the path sets context "userContext"`,
		},
		{
			name:              "owning object sets the context",
			operation:         `{ team { budget } }`,
			providerTypeNames: []string{"Team"},
			expectedError:     `internal: context argument Team.budget(isoCode:): no type on the path sets context "userContext"`,
		},
		{
			name:              "provider only in another subgraph",
			operation:         `{ user { lastTransaction { amount } } }`,
			providerTypeNames: []string{"Team"},
			usersSubgraph:     true,
			expectedError:     `internal: context argument Transaction.amount(isoCode:): no type on the path sets context "userContext"`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			definition := unsafeparser.ParseGraphqlDocumentString(contextProvidersSchema)
			require.NoError(t, asttransform.MergeDefinitionWithBaseSchema(&definition))

			operation := unsafeparser.ParseGraphqlDocumentString(tc.operation)
			report := &operationreport.Report{}
			astnormalization.NewNormalizer(true, true).NormalizeOperation(&operation, &definition, report)
			require.False(t, report.HasErrors(), report.Error())
			astvalidation.DefaultOperationValidator().Validate(&operation, &definition, report)
			require.False(t, report.HasErrors(), report.Error())

			providers := make([]ContextProvider, 0, len(tc.providerTypeNames))
			for _, typeName := range tc.providerTypeNames {
				providers = append(providers, ContextProvider{ContextName: "userContext", Provider: ConcreteContextProvider{TypeName: typeName}})
			}
			dataSources := []DataSource{
				dsb().Hash(1).Id("accounts").
					RootNode("Query", "user", "team", "node", "transaction").
					RootNode("User", "id", "isoCode", "lastTransaction").
					RootNode("Transaction", "id", "amount").
					ChildNode("Team", "id", "isoCode", "members", "lastTransaction", "budget").
					ChildNode("Node", "id").
					KeysMetadata(FederationFieldConfigurations{
						{TypeName: "User", SelectionSet: "id"},
						{TypeName: "Transaction", SelectionSet: "id"},
					}).
					WithMetadata(func(data *FederationMetaData) {
						data.ContextProviders = providers
						data.ContextArguments = []ContextArgument{amountArgument, budgetArgument}
					}).
					SchemaMergedWithBase(contextProvidersSchema).DS(),
			}
			if tc.usersSubgraph {
				dataSources = append(dataSources, dsb().Hash(2).Id("users").
					RootNode("User", "id", "isoCode").
					KeysMetadata(FederationFieldConfigurations{{TypeName: "User", SelectionSet: "id"}}).
					WithMetadata(func(data *FederationMetaData) {
						data.ContextProviders = []ContextProvider{{ContextName: "userContext", Provider: ConcreteContextProvider{TypeName: "User"}}}
					}).
					SchemaMergedWithBase(`type User { id: ID! isoCode: String! }`).DS())
			}

			builder := NewNodeSelectionBuilder(&Configuration{DataSources: dataSources})
			builder.SelectNodes(&operation, &definition, report)

			if tc.expectedError != "" {
				require.True(t, report.HasErrors())
				assert.Equal(t, tc.expectedError, report.Error())
				return
			}
			require.False(t, report.HasErrors(), report.Error())

			var providersFound []contextArgumentProvider
			for _, fieldProviders := range builder.nodeSelectionsVisitor.contextArgumentProviders {
				providersFound = append(providersFound, fieldProviders...)
			}
			assert.ElementsMatch(t, tc.expectedProviders, providersFound)
		})
	}
}
