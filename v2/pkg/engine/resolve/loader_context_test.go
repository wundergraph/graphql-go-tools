package resolve

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"
)

func contextTestLoader(t *testing.T, data string) *Loader {
	t.Helper()
	a := arena.NewMonotonicArena()
	value, err := astjson.ParseWithArena(a, data)
	require.NoError(t, err)
	return &Loader{ctx: NewContext(t.Context()), jsonArena: a, dataBuffer: &DataBuffer{data: value}}
}

// marshalAll prints each value as JSON, so a test can compare objects by their text.
func marshalAll(values []*astjson.Value) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, string(value.MarshalTo(nil)))
	}
	return out
}

var currencyArgument = []ContextArgumentFetch{{ProviderDepth: 1, ValuePath: []string{"currency"}}}

func TestSelectItemsWithProvider(t *testing.T) {
	t.Run("Each user under users is both the item and its own provider when the provider depth is 1", func(t *testing.T) {
		loader := contextTestLoader(t, `{"users":[{"id":"1","currency":"EUR"},{"id":"2","currency":"USD"}]}`)

		pairs, err := loader.selectItemsWithProvider([]FetchItemPathElement{ArrayPath("users")}, 1)
		require.NoError(t, err)
		require.Len(t, pairs, 2)
		for _, pair := range pairs {
			assert.Same(t, pair.item, pair.provider)
		}
	})

	t.Run("Each cart under users keeps the user above it as its provider", func(t *testing.T) {
		loader := contextTestLoader(t, `{"users":[{"currency":"EUR","cart":{"id":"c1"}},{"currency":"USD","cart":{"id":"c2"}}]}`)

		pairs, err := loader.selectItemsWithProvider([]FetchItemPathElement{ArrayPath("users"), ObjectPath("cart")}, 1)
		require.NoError(t, err)
		require.Len(t, pairs, 2)
		assert.Equal(t, `{"id":"c1"}`, string(pairs[0].item.MarshalTo(nil)))
		assert.Equal(t, `"EUR"`, string(pairs[0].provider.Get("currency").MarshalTo(nil)))
		assert.Equal(t, `{"id":"c2"}`, string(pairs[1].item.MarshalTo(nil)))
		assert.Equal(t, `"USD"`, string(pairs[1].provider.Get("currency").MarshalTo(nil)))
	})

	t.Run("A provider below the fetch path is rejected, because one item would hold several providers", func(t *testing.T) {
		loader := contextTestLoader(t, `{"users":[{"currency":"EUR"}]}`)

		_, err := loader.selectItemsWithProvider([]FetchItemPathElement{ArrayPath("users")}, 2)
		assert.EqualError(t, err, "context provider at depth 2 is below the fetch path, which has 1 fields")
	})
}

func TestGroupItemsByContextValue(t *testing.T) {
	t.Run("Users with the same currency are grouped together, in the order each currency is first seen", func(t *testing.T) {
		loader := contextTestLoader(t, `{"users":[{"id":"1","currency":"EUR"},{"id":"2","currency":"USD"},{"id":"3","currency":"EUR"}]}`)
		pairs, err := loader.selectItemsWithProvider([]FetchItemPathElement{ArrayPath("users")}, 1)
		require.NoError(t, err)

		groups := groupItemsByContextValue(pairs, currencyArgument)
		require.Len(t, groups, 2)
		assert.Equal(t, []string{`{"id":"1","currency":"EUR"}`, `{"id":"3","currency":"EUR"}`}, marshalAll(groups[0].items))
		assert.Equal(t, []string{`{"id":"2","currency":"USD"}`}, marshalAll(groups[1].items))
	})

	t.Run("A user without a currency and a user with a null currency share the null group", func(t *testing.T) {
		loader := contextTestLoader(t, `{"users":[{"id":"1"},{"id":"2","currency":null}]}`)
		pairs, err := loader.selectItemsWithProvider([]FetchItemPathElement{ArrayPath("users")}, 1)
		require.NoError(t, err)

		groups := groupItemsByContextValue(pairs, currencyArgument)
		require.Len(t, groups, 1)
		assert.Len(t, groups[0].items, 2)
	})

	t.Run("The string 1 and the number 1 are different context values", func(t *testing.T) {
		loader := contextTestLoader(t, `{"users":[{"id":"1","currency":"1"},{"id":"2","currency":1}]}`)
		pairs, err := loader.selectItemsWithProvider([]FetchItemPathElement{ArrayPath("users")}, 1)
		require.NoError(t, err)

		assert.Len(t, groupItemsByContextValue(pairs, currencyArgument), 2)
	})
}

func TestPrepareItemsRendersTheHeaderFromTheContextProvider(t *testing.T) {
	header := InputTemplate{Segments: []TemplateSegment{
		{SegmentType: StaticSegmentType, Data: []byte(`{"variables":{"contextArg_currency":`)},
		{
			SegmentType:        VariableSegmentType,
			VariableKind:       ObjectVariableKind,
			VariableSourcePath: []string{"currency"},
			Renderer:           NewJSONVariableRenderer(),
		},
		{SegmentType: StaticSegmentType, Data: []byte(`,"representations":[`)},
	}}
	item := InputTemplate{Segments: []TemplateSegment{
		{SegmentType: StaticSegmentType, Data: []byte(`{}`)},
	}}
	footer := InputTemplate{Segments: []TemplateSegment{
		{SegmentType: StaticSegmentType, Data: []byte(`]}}`)},
	}}
	fetch := Single(&BatchEntityFetch{
		Input:            BatchInput{Header: header, Items: []InputTemplate{item}, Footer: footer},
		ContextArguments: currencyArgument,
	})

	t.Run("The context variable is rendered from the provider passed in", func(t *testing.T) {
		loader := contextTestLoader(t, `{"user":{"currency":"EUR"}}`)
		provider := loader.dataBuffer.Get().Get("user")

		prepared, err := loader.prepareItems(fetch.Item, []*astjson.Value{provider}, provider)
		require.NoError(t, err)
		assert.Equal(t, `{"variables":{"contextArg_currency":"EUR","representations":[{}]}}`, string(prepared.input))
	})

	t.Run("A provider without a currency sends null for the context variable", func(t *testing.T) {
		loader := contextTestLoader(t, `{"user":{"id":"1"}}`)
		provider := loader.dataBuffer.Get().Get("user")

		prepared, err := loader.prepareItems(fetch.Item, []*astjson.Value{provider}, provider)
		require.NoError(t, err)
		assert.Equal(t, `{"variables":{"contextArg_currency":null,"representations":[{}]}}`, string(prepared.input))
	})

	t.Run("A fetch without a provider renders the context variable as null, as every fetch did before", func(t *testing.T) {
		loader := contextTestLoader(t, `{"user":{"currency":"EUR"}}`)
		provider := loader.dataBuffer.Get().Get("user")

		prepared, err := loader.prepareItems(fetch.Item, []*astjson.Value{provider}, nil)
		require.NoError(t, err)
		assert.Equal(t, `{"variables":{"contextArg_currency":null,"representations":[{}]}}`, string(prepared.input))
	})
}
