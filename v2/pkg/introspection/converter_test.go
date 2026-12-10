package introspection

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/jensneuse/diffview"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astprinter"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/testing/goldie"
)

func TestJSONConverter_GraphQLDocument(t *testing.T) {
	starwarsSchemaBytes, err := os.ReadFile("./fixtures/starwars.golden")
	require.NoError(t, err)

	definition, report := astparser.ParseGraphqlDocumentBytes(starwarsSchemaBytes)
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
	require.NoError(t, err)

	converter := JsonConverter{}
	buf := bytes.NewBuffer(outputPretty)
	doc, err := converter.GraphQLDocument(buf)
	assert.NoError(t, err)

	outWriter := &bytes.Buffer{}
	err = astprinter.PrintIndent(doc, []byte("    "), outWriter)
	require.NoError(t, err)

	schemaOutputPretty := outWriter.Bytes()
	// fmt.Println(string(schemaOutputPretty))
	// os.WriteFile("./fixtures/starwars_generated.graphql", schemaOutputPretty, os.ModePerm)

	// Ensure that recreated sdl is valid
	definition, report = astparser.ParseGraphqlDocumentBytes(schemaOutputPretty)
	if report.HasErrors() {
		t.Fatal(report)
	}

	// Check that recreated sdl is the same as original
	goldie.Assert(t, "starwars", schemaOutputPretty)
	if t.Failed() {
		fixture, err := os.ReadFile("./fixtures/starwars.golden")
		require.NoError(t, err)

		diffview.NewGoland().DiffViewBytes("startwars", fixture, schemaOutputPretty)
	}
}

func TestJSONConverterKeepsDeprecationReasons(t *testing.T) {
	t.Parallel()

	generate := func(sdl string) Data {
		t.Helper()
		definition, report := astparser.ParseGraphqlDocumentString(sdl)
		require.False(t, report.HasErrors(), report.Error())
		var data Data
		NewGenerator().Generate(&definition, &report, &data)
		require.False(t, report.HasErrors(), report.Error())
		return data
	}

	const schema = `schema { query: Query }
	scalar String
	directive @deprecated(reason: String = "use \"new\" or \\u0041") on FIELD_DEFINITION
	type Query {
		a: String @deprecated(reason: "use \"b\" or \\ instead")
		c: String @deprecated(reason: "use\n\"\"\"d\"\"\" instead")
		block: String @deprecated(reason: """
			use
			  \"""d\""" instead
		""")
		inherited: String @deprecated
	}`
	checkReasons := func(data Data) {
		t.Helper()
		fields := data.Schema.QueryType.Fields
		want := []string{
			`use "b" or \ instead`,
			"use\n\"\"\"d\"\"\" instead",
			"use\n  \"\"\"d\"\"\" instead",
			`use "new" or \u0041`,
		}
		require.Len(t, fields, len(want))
		for i, field := range fields {
			require.NotNil(t, field.DeprecationReason, field.Name)
			assert.Equal(t, want[i], *field.DeprecationReason, field.Name)
		}
	}

	data := generate(strings.ReplaceAll(schema, "\n", "\r\n"))
	checkReasons(data)
	introspected, err := json.Marshal(data)
	require.NoError(t, err)

	converter := JsonConverter{}
	doc, err := converter.GraphQLDocument(bytes.NewReader(introspected))
	require.NoError(t, err)
	sdl := &bytes.Buffer{}
	require.NoError(t, astprinter.PrintIndent(doc, []byte("  "), sdl))

	checkReasons(generate(sdl.String()))
}

func BenchmarkJsonConverter_GraphQLDocument(b *testing.B) {
	introspectedBytes, err := os.ReadFile("./testdata/swapi_introspection_response.json")
	require.NoError(b, err)
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		buf := bytes.NewBuffer(introspectedBytes)
		converter := JsonConverter{}
		_, _ = converter.GraphQLDocument(buf)
	}
}
