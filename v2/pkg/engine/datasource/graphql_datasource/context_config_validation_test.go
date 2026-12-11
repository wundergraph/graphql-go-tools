package graphql_datasource

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafeparser"
)

// ctxValidate runs the optional context metadata validation against the API definition.
func ctxValidate(t *testing.T, g *ctxGateway) error {
	t.Helper()
	dataSources, err := g.dataSources()
	require.NoError(t, err, "construction must accept metadata that only optional validation rejects")
	return plan.ValidateContextMetadata(ctxAPIDefinition(t, g.definition), dataSources)
}

func ctxAPIDefinition(t *testing.T, sdl string) *ast.Document {
	t.Helper()
	definition := unsafeparser.ParseGraphqlDocumentString(sdl)
	require.NoError(t, asttransform.MergeDefinitionWithBaseSchema(&definition))
	return &definition
}

func TestContextConfigValidation(t *testing.T) {
	t.Run("the scalar fixture passes", func(t *testing.T) {
		g := newCtxScalarGateway(t)
		assert.NoError(t, ctxValidate(t, g))
	})

	t.Run("a binding to a context that no provider declares is rejected", func(t *testing.T) {
		binding := ctxQuoteBinding()
		binding.ContextName = "crew"
		g := newCtxGateway(t, ctxScalarDefinition, ctxEmployeesSubgraph(), ctxQuotesSubgraph(binding))
		err := ctxValidate(t, g)
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "unknown")
			assert.Contains(t, err.Error(), "crew")
			assert.Contains(t, err.Error(), "Wallet.quote(tier:)")
		}
	})

	// Composition can scope a context name with the subgraph that declares it.
	t.Run("a scoped context name must match exactly", func(t *testing.T) {
		scoped := func(bindingName string) *ctxGateway {
			binding := ctxQuoteBinding()
			binding.ContextName = bindingName
			quotes := ctxQuotesSubgraph(binding)
			quotes.providers = []plan.ContextProvider{{ContextName: "employees__staff", Provider: plan.ConcreteContextProvider{TypeName: "Employee"}}}
			return newCtxGateway(t, ctxScalarDefinition, ctxEmployeesSubgraph(), quotes)
		}
		assert.NoError(t, ctxValidate(t, scoped("employees__staff")))
		for _, name := range []string{"staff", "quotes__staff", "employees__staf"} {
			err := ctxValidate(t, scoped(name))
			if assert.Error(t, err, name) {
				assert.Contains(t, err.Error(), "unknown")
				assert.Contains(t, err.Error(), name)
				assert.Contains(t, err.Error(), "Wallet.quote(tier:)")
			}
		}
	})

	// The argument record stays on its receiving data source. The provider record can be on
	// another data source of the same graph variant.
	t.Run("a provider record on another data source of the graph satisfies the binding", func(t *testing.T) {
		employees := ctxEmployeesSubgraph()
		employees.providers = []plan.ContextProvider{ctxStaffProvider()}
		quotes := ctxQuotesSubgraph(ctxQuoteBinding())
		quotes.providers = nil
		g := newCtxGateway(t, ctxScalarDefinition, employees, quotes)
		assert.NoError(t, ctxValidate(t, g))
	})

	t.Run("a provider record on a data source without the provider type satisfies the binding", func(t *testing.T) {
		g := ctxLabelsProviderGateway(t, "staff", "staff")
		assert.NoError(t, ctxValidate(t, g))
	})

	t.Run("a provider record of a different scoped context on another data source does not satisfy the binding", func(t *testing.T) {
		g := ctxLabelsProviderGateway(t, "labels__staff", "employees__staff")
		err := ctxValidate(t, g)
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "unknown")
			assert.Contains(t, err.Error(), "employees__staff")
			assert.Contains(t, err.Error(), "Wallet.quote(tier:)")
		}
	})

	t.Run("a selection of a field that the provider type does not define is rejected", func(t *testing.T) {
		binding := ctxQuoteBinding()
		binding.ContextSelection = "{ rank }"
		g := newCtxGateway(t, ctxScalarDefinition, ctxEmployeesSubgraph(), ctxQuotesSubgraph(binding))
		err := ctxValidate(t, g)
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "rank")
			assert.Contains(t, err.Error(), "Wallet.quote(tier:)")
		}
	})

	t.Run("a provider field defined in another subgraph is accepted when its schema is part of the input", func(t *testing.T) {
		const definition = `
			type Query {
				employees: [Employee]
			}
			type Employee {
				id: ID!
				tier: String
				level: String
				wallet: Wallet
				manager: Employee
			}
			type Wallet {
				id: ID!
				quote: String
			}`
		binding := ctxQuoteBinding()
		binding.ContextSelection = "{ level }"
		levels := ctxSubgraph{
			name: "levels",
			sdl: `
				type Employee @key(fields: "id") {
					id: ID!
					level: String
				}`,
			rootNodes: []plan.TypeField{{TypeName: "Employee", FieldNames: []string{"id", "level"}}},
			keys:      plan.FederationFieldConfigurations{{TypeName: "Employee", SelectionSet: "id"}},
		}
		g := newCtxGateway(t, definition, ctxEmployeesSubgraph(), levels, ctxQuotesSubgraph(binding))
		assert.NoError(t, ctxValidate(t, g))
	})
}

// ctxLabelsProviderGateway puts the only provider record of the graph on a labels data source
// that does not define Employee. The quotes data source binds Wallet.quote(tier:) to bindingName.
func ctxLabelsProviderGateway(t *testing.T, providerName, bindingName string) *ctxGateway {
	const definition = `
		type Query {
			employees: [Employee]
			labels: [Label]
		}
		type Employee {
			id: ID!
			tier: String
			wallet: Wallet
			manager: Employee
		}
		type Wallet {
			id: ID!
			quote: String
		}
		type Label {
			id: ID!
		}`
	labels := ctxSubgraph{
		name: "labels",
		sdl: `
			type Query {
				labels: [Label]
			}
			type Label {
				id: ID!
			}`,
		rootNodes: []plan.TypeField{
			{TypeName: "Query", FieldNames: []string{"labels"}},
			{TypeName: "Label", FieldNames: []string{"id"}},
		},
		providers: []plan.ContextProvider{{ContextName: providerName, Provider: plan.ConcreteContextProvider{TypeName: "Employee"}}},
	}
	binding := ctxQuoteBinding()
	binding.ContextName = bindingName
	quotes := ctxQuotesSubgraph(binding)
	quotes.providers = nil
	return newCtxGateway(t, definition, ctxEmployeesSubgraph(), labels, quotes)
}
