package engine

// Full federation integration tests for @context and @fromContext.
//
// The example: the users subgraph owns each user's currency, and Cart.total in the prices
// subgraph takes the currency of the User above the cart as a hidden argument.
// The client never sees the argument, so the engine has to fetch the currency itself
// and send prices one request per distinct currency.

import (
	"context"
	"testing"

	"github.com/jensneuse/abstractlogger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/execution/graphql"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/graphql_datasource"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

const (
	// contextClientSchema is the schema the client sees: Cart.total has no arguments.
	contextClientSchema = `
		type Query { users: [User!]! }
		type User { id: ID! currency: String! cart: Cart }
		type Cart { id: ID! total: Float }`

	contextUsersSDL = `
		type Query { users: [User!]! }
		type User @key(fields: "id") { id: ID! currency: String! }`

	contextPricesSDL = `
		type User @key(fields: "id") @context(name: "userCtx") {
			id: ID!
			currency: String! @external
			cart: Cart
		}
		type Cart @key(fields: "id") {
			id: ID!
			total(currency: String @fromContext(field: "$userCtx { currency }")): Float
		}`

	contextQuery = `{ users { cart { total } } }`

	// users: the engine adds currency to fill the argument, and id for the prices entity request.
	contextUsersBody = `{"query":"{users {currency __typename id}}"}`
	contextUsersData = `{"data":{"users":[{"__typename":"User","id":"1","currency":"EUR"},{"__typename":"User","id":"2","currency":"USD"},{"__typename":"User","id":"3","currency":"EUR"}]}}`

	// prices: one request per distinct currency, each with only that currency's users.
	contextPricesEURBody = `{"query":"query($representations: [_Any!]!, $contextArg_currency: String){_entities(representations: $representations){... on User {__typename cart {total(currency: $contextArg_currency)}}}}","variables":{"representations":[{"__typename":"User","id":"1"},{"__typename":"User","id":"3"}],"contextArg_currency":"EUR"}}`
	contextPricesEURData = `{"data":{"_entities":[{"__typename":"User","cart":{"total":10.5}},{"__typename":"User","cart":{"total":3}}]}}`
	contextPricesUSDBody = `{"query":"query($representations: [_Any!]!, $contextArg_currency: String){_entities(representations: $representations){... on User {__typename cart {total(currency: $contextArg_currency)}}}}","variables":{"representations":[{"__typename":"User","id":"2"}],"contextArg_currency":"USD"}}`
	contextPricesUSDData = `{"data":{"_entities":[{"__typename":"User","cart":{"total":7}}]}}`

	// The users keep their original order, and currency is not in the response.
	contextClientResponse = `{"data":{"users":[{"cart":{"total":10.5}},{"cart":{"total":7}},{"cart":{"total":3}}]}}`
)

func contextDataSources(t *testing.T, usersRec, pricesRec *multiFetchRecorder, usersResponses, pricesResponses map[string]sendResponse) []plan.DataSource {
	t.Helper()

	users := mustGraphqlDataSourceConfiguration(t,
		"users",
		mustFactory(t, recordingClient(t, usersRec, "users", "/", usersResponses)),
		&plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"users"}},
				{TypeName: "User", FieldNames: []string{"id", "currency"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "User", SelectionSet: "id"},
				},
			},
		},
		mustConfiguration(t, graphql_datasource.ConfigurationInput{
			Fetch: &graphql_datasource.FetchConfiguration{URL: "http://users/", Method: "POST"},
			SchemaConfiguration: mustSchemaConfig(t,
				&graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: contextUsersSDL},
				contextUsersSDL,
			),
		}),
	)

	prices := mustGraphqlDataSourceConfiguration(t,
		"prices",
		mustFactory(t, recordingClient(t, pricesRec, "prices", "/", pricesResponses)),
		&plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "User", FieldNames: []string{"id", "cart"}, ExternalFieldNames: []string{"currency"}},
				{TypeName: "Cart", FieldNames: []string{"id", "total"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "User", SelectionSet: "id"},
					{TypeName: "Cart", SelectionSet: "id"},
				},
				ContextProviders: []plan.ContextProvider{
					{ContextName: "userCtx", Provider: plan.ConcreteContextProvider{TypeName: "User"}},
				},
				ContextArguments: []plan.ContextArgument{
					{ContextName: "userCtx", TypeName: "Cart", FieldName: "total", ArgumentName: "currency", ContextSelection: "{ currency }"},
				},
			},
		},
		mustConfiguration(t, graphql_datasource.ConfigurationInput{
			Fetch: &graphql_datasource.FetchConfiguration{URL: "http://prices/", Method: "POST"},
			SchemaConfiguration: mustSchemaConfig(t,
				&graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: contextPricesSDL},
				contextPricesSDL,
			),
		}),
	)

	return []plan.DataSource{users, prices}
}

func runContextQuery(t *testing.T, dataSources []plan.DataSource, enableMultiFetch bool) (string, error) {
	t.Helper()

	schema, err := graphql.NewSchemaFromString(contextClientSchema)
	require.NoError(t, err)

	engineConf := NewConfiguration(schema)
	engineConf.SetDataSources(dataSources)
	if enableMultiFetch {
		engineConf.EnableMultiFetch()
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// MaxConcurrency 1 is not needed for correctness: the groups of one fetch are sent one after another.
	engine, err := NewExecutionEngine(ctx, abstractlogger.Noop{}, engineConf, resolve.ResolverOptions{MaxConcurrency: 1024})
	require.NoError(t, err)

	operation := graphql.Request{Query: contextQuery}
	resultWriter := graphql.NewEngineResultWriter()
	execErr := engine.Execute(ctx, &operation, &resultWriter)
	return resultWriter.String(), execErr
}

func TestExecutionEngine_FromContext(t *testing.T) {
	t.Parallel()

	usersResponses := map[string]sendResponse{
		contextUsersBody: {statusCode: 200, body: contextUsersData},
	}
	pricesResponses := map[string]sendResponse{
		contextPricesEURBody: {statusCode: 200, body: contextPricesEURData},
		contextPricesUSDBody: {statusCode: 200, body: contextPricesUSDData},
	}

	for _, tc := range []struct {
		name             string
		enableMultiFetch bool
	}{
		{name: "Cart totals are fetched from prices in one request per distinct user currency, with multi-fetch off", enableMultiFetch: false},
		{name: "Cart totals are fetched from prices in one request per distinct user currency, with multi-fetch on", enableMultiFetch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			usersRec, pricesRec := &multiFetchRecorder{}, &multiFetchRecorder{}
			response, err := runContextQuery(t, contextDataSources(t, usersRec, pricesRec, usersResponses, pricesResponses), tc.enableMultiFetch)
			require.NoError(t, err)

			assert.Equal(t, []string{contextUsersBody}, usersRec.requests())
			assert.Equal(t, []string{contextPricesEURBody, contextPricesUSDBody}, pricesRec.requests())
			assert.Equal(t, contextClientResponse, response)
		})
	}

	t.Run("The currency field added for the context is not in the client response", func(t *testing.T) {
		t.Parallel()

		response, err := runContextQuery(t, contextDataSources(t, nil, nil, usersResponses, pricesResponses), false)
		require.NoError(t, err)
		assert.NotContains(t, response, "currency")
		assert.NotContains(t, response, "EUR")
	})
}

const (
	// In the second case only prices has the currency, so total cannot be fetched
	// in the request that brings currency: it gets a request of its own, on Cart.
	contextOwnRequestUsersSDL = `
		type Query { users: [User!]! }
		type User @key(fields: "id") { id: ID! }`

	contextOwnRequestPricesSDL = `
		type User @key(fields: "id") @context(name: "userCtx") {
			id: ID!
			currency: String!
			cart: Cart
		}
		type Cart @key(fields: "id") {
			id: ID!
			total(currency: String @fromContext(field: "$userCtx { currency }")): Float
		}`
)

func contextOwnRequestDataSources(t *testing.T, usersRec, pricesRec *multiFetchRecorder, usersResponses, pricesResponses map[string]sendResponse) []plan.DataSource {
	t.Helper()

	users := mustGraphqlDataSourceConfiguration(t,
		"users",
		mustFactory(t, recordingClient(t, usersRec, "users", "/", usersResponses)),
		&plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"users"}},
				{TypeName: "User", FieldNames: []string{"id"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{{TypeName: "User", SelectionSet: "id"}},
			},
		},
		mustConfiguration(t, graphql_datasource.ConfigurationInput{
			Fetch: &graphql_datasource.FetchConfiguration{URL: "http://users/", Method: "POST"},
			SchemaConfiguration: mustSchemaConfig(t,
				&graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: contextOwnRequestUsersSDL},
				contextOwnRequestUsersSDL,
			),
		}),
	)

	prices := mustGraphqlDataSourceConfiguration(t,
		"prices",
		mustFactory(t, recordingClient(t, pricesRec, "prices", "/", pricesResponses)),
		&plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "User", FieldNames: []string{"id", "currency", "cart"}},
				{TypeName: "Cart", FieldNames: []string{"id", "total"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "User", SelectionSet: "id"},
					{TypeName: "Cart", SelectionSet: "id"},
				},
				ContextProviders: []plan.ContextProvider{
					{ContextName: "userCtx", Provider: plan.ConcreteContextProvider{TypeName: "User"}},
				},
				ContextArguments: []plan.ContextArgument{
					{ContextName: "userCtx", TypeName: "Cart", FieldName: "total", ArgumentName: "currency", ContextSelection: "{ currency }"},
				},
			},
		},
		mustConfiguration(t, graphql_datasource.ConfigurationInput{
			Fetch: &graphql_datasource.FetchConfiguration{URL: "http://prices/", Method: "POST"},
			SchemaConfiguration: mustSchemaConfig(t,
				&graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: contextOwnRequestPricesSDL},
				contextOwnRequestPricesSDL,
			),
		}),
	)

	return []plan.DataSource{users, prices}
}

func TestExecutionEngine_FromContextInOwnRequest(t *testing.T) {
	t.Parallel()

	const (
		usersBody = `{"query":"{users {__typename id}}"}`
		usersData = `{"data":{"users":[{"__typename":"User","id":"1"},{"__typename":"User","id":"2"},{"__typename":"User","id":"3"}]}}`

		// prices request 1: currency and the cart keys, so total can be fetched in a later request.
		userEntitiesBody = `{"query":"query($representations: [_Any!]!){_entities(representations: $representations){... on User {__typename cart {__typename id} currency}}}","variables":{"representations":[{"__typename":"User","id":"1"},{"__typename":"User","id":"2"},{"__typename":"User","id":"3"}]}}`
		userEntitiesData = `{"data":{"_entities":[{"__typename":"User","currency":"EUR","cart":{"__typename":"Cart","id":"c1"}},{"__typename":"User","currency":"USD","cart":{"__typename":"Cart","id":"c2"}},{"__typename":"User","currency":"EUR","cart":{"__typename":"Cart","id":"c3"}}]}}`

		// prices request 2, once per currency: the items are carts, and each cart's provider is the user above it.
		cartEntitiesEURBody = `{"query":"query($representations: [_Any!]!, $contextArg_currency: String){_entities(representations: $representations){... on Cart {__typename total(currency: $contextArg_currency)}}}","variables":{"representations":[{"__typename":"Cart","id":"c1"},{"__typename":"Cart","id":"c3"}],"contextArg_currency":"EUR"}}`
		cartEntitiesEURData = `{"data":{"_entities":[{"__typename":"Cart","total":10.5},{"__typename":"Cart","total":3}]}}`
		cartEntitiesUSDBody = `{"query":"query($representations: [_Any!]!, $contextArg_currency: String){_entities(representations: $representations){... on Cart {__typename total(currency: $contextArg_currency)}}}","variables":{"representations":[{"__typename":"Cart","id":"c2"}],"contextArg_currency":"USD"}}`
		cartEntitiesUSDData = `{"data":{"_entities":[{"__typename":"Cart","total":7}]}}`
	)

	usersResponses := map[string]sendResponse{
		usersBody: {statusCode: 200, body: usersData},
	}
	pricesResponses := map[string]sendResponse{
		userEntitiesBody:    {statusCode: 200, body: userEntitiesData},
		cartEntitiesEURBody: {statusCode: 200, body: cartEntitiesEURData},
		cartEntitiesUSDBody: {statusCode: 200, body: cartEntitiesUSDData},
	}

	t.Run("Cart totals get a prices request of their own per distinct currency when only prices has the currency", func(t *testing.T) {
		t.Parallel()

		usersRec, pricesRec := &multiFetchRecorder{}, &multiFetchRecorder{}
		response, err := runContextQuery(t, contextOwnRequestDataSources(t, usersRec, pricesRec, usersResponses, pricesResponses), false)
		require.NoError(t, err)

		assert.Equal(t, []string{usersBody}, usersRec.requests())
		assert.Equal(t, []string{userEntitiesBody, cartEntitiesEURBody, cartEntitiesUSDBody}, pricesRec.requests())
		assert.Equal(t, contextClientResponse, response)
	})
}
