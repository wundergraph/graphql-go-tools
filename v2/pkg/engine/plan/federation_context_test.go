package plan

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func contextTestMetadata(providers []ContextProvider, selection string) *DataSourceMetadata {
	return &DataSourceMetadata{
		FederationMetaData: FederationMetaData{
			ContextProviders: providers,
			ContextArguments: []ContextArgument{{
				ContextName:      "userCtx",
				TypeName:         "Cart",
				FieldName:        "total",
				ArgumentName:     "currency",
				ContextSelection: selection,
			}},
		},
	}
}

var userContextProvider = []ContextProvider{{ContextName: "userCtx", Provider: ConcreteContextProvider{TypeName: "User"}}}

func TestInitContextArguments(t *testing.T) {
	t.Run("A context argument gets the field set currency and the value path currency", func(t *testing.T) {
		metadata := contextTestMetadata(userContextProvider, "{ currency }")
		require.NoError(t, metadata.Init())

		argument := metadata.FederationMetaData.ContextArguments[0]
		assert.Equal(t, "currency", argument.fieldSet)
		assert.Equal(t, []string{"currency"}, argument.valuePath)
	})

	t.Run("A context selection printed over several lines gives the same field set and value path", func(t *testing.T) {
		metadata := contextTestMetadata(userContextProvider, "{\n  currency\n}")
		require.NoError(t, metadata.Init())

		argument := metadata.FederationMetaData.ContextArguments[0]
		assert.Equal(t, "currency", argument.fieldSet)
		assert.Equal(t, []string{"currency"}, argument.valuePath)
	})

	t.Run("A nested context selection gets a nested field set and a value path with one name per level", func(t *testing.T) {
		metadata := contextTestMetadata(userContextProvider, "{ prefs { currency } }")
		require.NoError(t, metadata.Init())

		argument := metadata.FederationMetaData.ContextArguments[0]
		assert.Equal(t, "prefs { currency }", argument.fieldSet)
		assert.Equal(t, []string{"prefs", "currency"}, argument.valuePath)
	})

	t.Run("A context argument whose context name has no provider is rejected", func(t *testing.T) {
		metadata := contextTestMetadata(nil, "{ currency }")
		assert.EqualError(t, metadata.Init(), `context argument Cart.total(currency:) uses unknown context "userCtx"`)
	})

	t.Run("A context argument whose provider is an interface is rejected", func(t *testing.T) {
		providers := []ContextProvider{{ContextName: "userCtx", Provider: AbstractContextProvider{TypeName: "Account", ConcreteTypeNames: []string{"User"}}}}
		metadata := contextTestMetadata(providers, "{ currency }")
		assert.EqualError(t, metadata.Init(), "abstract context providers are not supported yet")
	})

	t.Run("A context selection with two fields on one level is rejected", func(t *testing.T) {
		metadata := contextTestMetadata(userContextProvider, "{ currency id }")
		assert.EqualError(t, metadata.Init(), `context selection "{ currency id }" must select one field per level`)
	})

	t.Run("A context selection with an inline fragment is rejected", func(t *testing.T) {
		metadata := contextTestMetadata(userContextProvider, "{ ... on User { currency } }")
		assert.EqualError(t, metadata.Init(), `context selection "{ ... on User { currency } }" must select one field per level`)
	})

	t.Run("A context selection with a field argument is rejected", func(t *testing.T) {
		metadata := contextTestMetadata(userContextProvider, `{ currency(format: "iso") }`)
		assert.EqualError(t, metadata.Init(), `context selection "{ currency(format: \"iso\") }" with arguments is not supported yet`)
	})
}

func TestContextLookups(t *testing.T) {
	metadata := contextTestMetadata(userContextProvider, "{ currency }")
	require.NoError(t, metadata.Init())

	t.Run("The context arguments of Cart.total contain the currency argument", func(t *testing.T) {
		arguments := metadata.ContextArgumentsForField("Cart", "total")
		require.Len(t, arguments, 1)
		assert.Equal(t, "currency", arguments[0].ArgumentName)
	})

	t.Run("A field without context arguments gets none", func(t *testing.T) {
		assert.Empty(t, metadata.ContextArgumentsForField("Cart", "id"))
	})

	t.Run("The context userCtx is provided by the type User", func(t *testing.T) {
		assert.Equal(t, []string{"User"}, metadata.ContextProviderTypeNames("userCtx"))
	})
}
