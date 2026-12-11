package graphql_datasource

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

// ctxConfigDataSource constructs a data source the way the gateway harness does.
func ctxConfigDataSource(t *testing.T, id, sdl string, metadata plan.FederationMetaData) (plan.DataSource, error) {
	t.Helper()
	config, err := NewConfiguration(ConfigurationInput{
		Fetch: &FetchConfiguration{URL: "http://localhost/unused"},
		SchemaConfiguration: mustSchema(t, &FederationConfiguration{
			Enabled:    true,
			ServiceSDL: sdl,
		}, sdl),
	})
	require.NoError(t, err)
	return plan.NewDataSourceConfiguration[Configuration](id, &Factory[Configuration]{
		executionContext: context.Background(),
		httpClient:       http.DefaultClient,
	}, &plan.DataSourceMetadata{
		RootNodes: []plan.TypeField{
			{TypeName: "Wallet", FieldNames: []string{"id", "quote"}},
		},
		FederationMetaData: metadata,
	}, config)
}

func TestContextConfig(t *testing.T) {
	const quotesOptionalSDL = `
		type Wallet @key(fields: "id") {
			id: ID!
			quote(tier: String): String
		}`
	const quotesRequiredSDL = `
		type Wallet @key(fields: "id") {
			id: ID!
			quote(tier: ID!): String
		}`

	t.Run("shared caller metadata builds two data sources with different argument types and stays intact", func(t *testing.T) {
		providers := []plan.ContextProvider{ctxStaffProvider()}
		arguments := []plan.ContextArgument{ctxQuoteBinding()}
		providersBefore := slices.Clone(providers)
		argumentsBefore := slices.Clone(arguments)
		metadata := plan.FederationMetaData{ContextProviders: providers, ContextArguments: arguments}

		optional, err := ctxConfigDataSource(t, "quotes-optional", quotesOptionalSDL, metadata)
		require.NoError(t, err)
		require.NotNil(t, optional)
		required, err := ctxConfigDataSource(t, "quotes-required", quotesRequiredSDL, metadata)
		require.NoError(t, err)
		require.NotNil(t, required)

		assert.Equal(t, providersBefore, providers)
		assert.Equal(t, argumentsBefore, arguments)
		assert.Equal(t, providersBefore, metadata.ContextProviders)
		assert.Equal(t, argumentsBefore, metadata.ContextArguments)
	})

	t.Run("a malformed selection fails construction naming the data source and the coordinate", func(t *testing.T) {
		// Selector aliases, directives and fragment spreads are invalid in a context selection.
		for _, selection := range []string{"{ tier", "tier", "{ }", "", "{ level: tier }", "{ tier @include(if: true) }", "{ ...EmployeeTier }"} {
			t.Run(selection, func(t *testing.T) {
				binding := ctxQuoteBinding()
				binding.ContextSelection = selection
				_, err := ctxConfigDataSource(t, "quotes-ds", quotesOptionalSDL, plan.FederationMetaData{
					ContextProviders: []plan.ContextProvider{ctxStaffProvider()},
					ContextArguments: []plan.ContextArgument{binding},
				})
				require.Error(t, err)
				assert.Contains(t, err.Error(), "quotes-ds")
				assert.Contains(t, err.Error(), "Wallet.quote(tier:)")
			})
		}
	})

	t.Run("a binding to an unknown receiving coordinate fails construction naming the data source and the coordinate", func(t *testing.T) {
		cases := map[string]struct {
			mutate     func(binding *plan.ContextArgument)
			coordinate string
		}{
			"unknown argument": {
				mutate:     func(b *plan.ContextArgument) { b.ArgumentName = "level" },
				coordinate: "Wallet.quote(level:)",
			},
			"unknown field": {
				mutate:     func(b *plan.ContextArgument) { b.FieldName = "price" },
				coordinate: "Wallet.price(tier:)",
			},
			"unknown type": {
				mutate:     func(b *plan.ContextArgument) { b.TypeName = "Purse" },
				coordinate: "Purse.quote(tier:)",
			},
		}
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				binding := ctxQuoteBinding()
				c.mutate(&binding)
				_, err := ctxConfigDataSource(t, "quotes-ds", quotesOptionalSDL, plan.FederationMetaData{
					ContextProviders: []plan.ContextProvider{ctxStaffProvider()},
					ContextArguments: []plan.ContextArgument{binding},
				})
				require.Error(t, err)
				assert.Contains(t, err.Error(), "quotes-ds")
				assert.Contains(t, err.Error(), c.coordinate)
			})
		}
	})

	t.Run("omitted, empty and unused context metadata give the same response and subgraph requests", func(t *testing.T) {
		const operation = `
			query WalletIdentity {
				employees {
					wallet {
						id
					}
				}
			}`
		type outcome struct {
			response  string
			employees []ctxRequest
			quotes    []ctxRequest
		}
		variants := []struct {
			name  string
			apply func(subgraph *ctxSubgraph)
		}{
			{"omitted", func(s *ctxSubgraph) { s.providers, s.arguments = nil, nil }},
			{"empty", func(s *ctxSubgraph) { s.providers, s.arguments = []plan.ContextProvider{}, []plan.ContextArgument{} }},
			{"unused provider", func(s *ctxSubgraph) {
				s.providers = []plan.ContextProvider{ctxStaffProvider()}
				s.arguments = nil
			}},
		}
		var outcomes []outcome
		for _, variant := range variants {
			employees := ctxEmployeesSubgraph(
				ctxEmployee("e1", "FREE", "w1"),
				ctxEmployee("e2", "PRO", "w2"),
			)
			quotes := ctxQuotesSubgraph()
			variant.apply(&employees)
			variant.apply(&quotes)
			g := newCtxGateway(t, ctxScalarDefinition, employees, quotes)
			response := g.execute(operation)
			outcomes = append(outcomes, outcome{response, g.recorded("employees"), g.recorded("quotes")})
		}
		require.NotEmpty(t, outcomes[0].employees)
		assert.Equal(t, `{"data":{"employees":[{"wallet":{"id":"w1"}},{"wallet":{"id":"w2"}}]}}`, outcomes[0].response)
		for i := 1; i < len(outcomes); i++ {
			assert.Equal(t, outcomes[0], outcomes[i], variants[i].name)
		}
	})
}
