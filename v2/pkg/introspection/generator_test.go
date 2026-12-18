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

func TestGenerator_QueryWithoutUserFieldsHasEmptyFieldList(t *testing.T) {
	const schema = `
		type Mutation {
			doSomething: Boolean
		}
	`

	definition, report := astparser.ParseGraphqlDocumentString(schema)
	require.False(t, report.HasErrors())
	require.NoError(t, asttransform.MergeDefinitionWithBaseSchema(&definition))

	gen := NewGenerator()
	var data Data
	gen.Generate(&definition, &report, &data)
	require.False(t, report.HasErrors())

	raw, err := json.Marshal(data.Schema)
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))

	var query, stringType, mutation map[string]any
	for _, item := range decoded["types"].([]any) {
		typ := item.(map[string]any)
		switch typ["name"] {
		case "Query":
			query = typ
		case "String":
			stringType = typ
		case "Mutation":
			mutation = typ
		}
	}

	require.NotNil(t, query)
	fields, ok := query["fields"].([]any)
	require.True(t, ok, "Query.fields = %#v", query["fields"])
	require.Empty(t, fields)

	require.NotNil(t, mutation)
	mutationFields, ok := mutation["fields"].([]any)
	require.True(t, ok)
	require.Len(t, mutationFields, 1)

	require.NotNil(t, stringType)
	_, hasFields := stringType["fields"]
	require.False(t, hasFields)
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
