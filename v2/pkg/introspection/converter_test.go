package introspection

import (
	"bytes"
	"encoding/json"
	"os"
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

	reasons := func(sdl []byte) []string {
		definition, report := astparser.ParseGraphqlDocumentBytes(sdl)
		require.False(t, report.HasErrors(), report.Error())
		var data Data
		NewGenerator().Generate(&definition, &report, &data)
		require.False(t, report.HasErrors(), report.Error())

		var reasons []string
		for _, fullType := range data.Schema.Types {
			for _, field := range fullType.Fields {
				if field.DeprecationReason != nil {
					reasons = append(reasons, *field.DeprecationReason)
				}
			}
		}
		return reasons
	}

	data := Data{Schema: Schema{
		QueryType: FullType{Name: "Query"},
		Types: []*FullType{{
			Kind: OBJECT,
			Name: "Query",
			Fields: []Field{
				{Name: "a", Type: TypeRef{Kind: SCALAR, Name: new("String")}, IsDeprecated: true, DeprecationReason: new(`use "b" or \ instead`)},
				{Name: "c", Type: TypeRef{Kind: SCALAR, Name: new("String")}, IsDeprecated: true, DeprecationReason: new("use\n\"\"\"d\"\"\" instead")},
			},
		}, {
			Kind: SCALAR,
			Name: "String",
		}},
	}}
	introspected, err := json.Marshal(data)
	require.NoError(t, err)

	converter := JsonConverter{}
	doc, err := converter.GraphQLDocument(bytes.NewReader(introspected))
	require.NoError(t, err)
	sdl := &bytes.Buffer{}
	require.NoError(t, astprinter.PrintIndent(doc, []byte("  "), sdl))

	assert.Equal(t, []string{`use "b" or \ instead`, "use\n\"\"\"d\"\"\" instead"}, reasons(sdl.Bytes()), sdl.String())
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
