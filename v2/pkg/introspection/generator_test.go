package introspection

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/jensneuse/diffview"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/testing/goldie"
)

func TestGenerator_Generate(t *testing.T) {
	starwarsSchemaBytes, err := os.ReadFile("./testdata/starwars.schema.graphql")
	require.NoError(t, err)

	definition, report := astparser.ParseGraphqlDocumentBytes(starwarsSchemaBytes)
	if report.HasErrors() {
		t.Fatal(report)
	}

	require.NoError(t, asttransform.MergeDefinitionWithBaseSchema(&definition))

	gen := NewGenerator()
	var data Data
	gen.Generate(&definition, &report, &data)
	if report.HasErrors() {
		t.Fatal(report)
	}

	outputPretty, err := json.MarshalIndent(data, "", "  ")
	require.NoError(t, err)

	goldie.Assert(t, "starwars_introspected", outputPretty)
	if t.Failed() {
		fixture, err := os.ReadFile("./fixtures/starwars_introspected.golden")
		require.NoError(t, err)

		diffview.NewGoland().DiffViewBytes("startwars_introspected", fixture, outputPretty)
	}
}

func TestGenerator_Generate_Interfaces_Implementing_Interfaces(t *testing.T) {
	interfacesSchemaBytes, err := os.ReadFile("./testdata/interfaces_implementing_interfaces.graphql")
	if err != nil {
		panic(err)
	}

	definition, report := astparser.ParseGraphqlDocumentBytes(interfacesSchemaBytes)
	if report.HasErrors() {
		t.Fatal(report)
	}

	gen := NewGenerator()
	var data Data
	gen.Generate(&definition, &report, &data)
	if report.HasErrors() {
		t.Fatal(report)
	}

	outputPretty, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	goldie.Assert(t, "interfaces_implementing_interfaces", outputPretty)
	if t.Failed() {
		fixture, err := os.ReadFile("./fixtures/interfaces_implementing_interfaces.golden")
		if err != nil {
			t.Fatal(err)
		}

		diffview.NewGoland().DiffViewBytes("interfaces_implements_interfaces", fixture, outputPretty)
	}
}

func TestGenerator_Generate_IsOneOf(t *testing.T) {
	definition, report := astparser.ParseGraphqlDocumentString(`
		schema { query: Query }
		type Query { search(by: SearchBy!, filter: Filter): String }
		input SearchBy @oneOf { id: ID name: String }
		input Filter { limit: Int }
		directive @searchable(by: [SearchBy!], filter: Filter, limit: Int) on FIELD_DEFINITION
	`)
	require.False(t, report.HasErrors(), report.Error())
	require.NoError(t, asttransform.MergeDefinitionWithBaseSchema(&definition))

	var data Data
	NewGenerator().Generate(&definition, &report, &data)
	require.False(t, report.HasErrors(), report.Error())

	isOneOfByName := make(map[string]*bool, len(data.Schema.Types))
	for _, fullType := range data.Schema.Types {
		isOneOfByName[fullType.Name] = fullType.IsOneOf
	}

	require.NotNil(t, isOneOfByName["SearchBy"])
	require.True(t, *isOneOfByName["SearchBy"])
	require.NotNil(t, isOneOfByName["Filter"])
	require.False(t, *isOneOfByName["Filter"])
	require.Contains(t, isOneOfByName, "Query")
	require.Nil(t, isOneOfByName["Query"])

	t.Run("type references", func(t *testing.T) {
		var args []InputValue
		for _, directive := range data.Schema.Directives {
			if directive.Name == "searchable" {
				args = directive.Args
			}
		}
		require.Len(t, args, 3)

		// [SearchBy!]: the wrappers are null, the named input object is true
		list := args[0].Type
		require.Equal(t, LIST, list.Kind)
		require.Nil(t, list.IsOneOf)
		nonNull := list.OfType
		require.Equal(t, NONNULL, nonNull.Kind)
		require.Nil(t, nonNull.IsOneOf)
		require.NotNil(t, nonNull.OfType.IsOneOf)
		require.True(t, *nonNull.OfType.IsOneOf)

		// Filter: an input object without @oneOf is false
		require.NotNil(t, args[1].Type.IsOneOf)
		require.False(t, *args[1].Type.IsOneOf)

		// Int: not an input object
		require.Nil(t, args[2].Type.IsOneOf)
	})
}
