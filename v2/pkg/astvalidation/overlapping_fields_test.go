package astvalidation

import (
	"bytes"
	"fmt"
	"strconv"
	"testing"
	"text/template"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astnormalization"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafeparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/operationreport"
)

// inspired by: https://tech.xing.com/graphql-overlapping-fields-can-be-merged-fast-ea6e92e0a01
func TestOverlappingFieldsCanBeMerged(t *testing.T) {
	t.Parallel()

	const stringArgumentSchema = `schema { query: Query } scalar String type Query { f(x: String): String }`

	t.Run("parsed and programmatically added string arguments", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name       string
			value      string
			wantState  ValidationState
			wantFields int
		}{
			{"tab", "a\tb", Valid, 1},
			{"literal backslash and t", `a\tb`, Invalid, 2},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				definition := unsafeparser.ParseGraphqlDocumentString(stringArgumentSchema)
				operation := unsafeparser.ParseGraphqlDocumentString("{ f(x: \"a\tb\") f }")
				operation.AddArgumentToField(1, operation.AddStringArgument("x", tc.value))

				var report operationreport.Report
				state := DefaultOperationValidator().Validate(&operation, &definition, &report)
				assert.Equal(t, tc.wantState, state, report.Error())

				report.Reset()
				astnormalization.NewWithOpts(astnormalization.WithExtractVariables()).NormalizeOperation(&operation, &definition, &report)
				require.False(t, report.HasErrors(), report.Error())
				assert.Len(t, operation.VariableDefinitions, tc.wantFields)
				root := operation.OperationDefinitions[0].SelectionSet
				assert.Len(t, operation.SelectionSets[root].SelectionRefs, tc.wantFields)
			})
		}
	})

	t.Run("equivalent regular and block strings share one variable", func(t *testing.T) {
		t.Parallel()

		cases := []struct{ escaped, literal string }{
			{`\u2028`, "\u2028"},
			{`\u2029`, "\u2029"},
			{`\b`, "\b"},
			{`\f`, "\f"},
		}
		for _, tc := range cases {
			t.Run(tc.escaped, func(t *testing.T) {
				t.Parallel()

				definition := unsafeparser.ParseGraphqlDocumentString(stringArgumentSchema)
				query := fmt.Sprintf(`{ f(x: "a%sb") f(x: """a%sb""") }`, tc.escaped, tc.literal)
				operation := unsafeparser.ParseGraphqlDocumentString(query)

				var report operationreport.Report
				astnormalization.NewWithOpts(astnormalization.WithExtractVariables()).NormalizeOperation(&operation, &definition, &report)
				require.False(t, report.HasErrors(), report.Error())
				assert.Len(t, operation.VariableDefinitions, 1)
				state := DefaultOperationValidator().Validate(&operation, &definition, &report)
				assert.Equal(t, Valid, state, report.Error())
			})
		}
	})

	t.Run("valid", func(t *testing.T) {
		definitionBytes := RenderTemplate(5, OverlappingFieldsDefinition)
		operationBytes := RenderTemplate(5, OverlappingFieldsOperationValid)

		definition := unsafeparser.ParseGraphqlDocumentBytes(definitionBytes)
		operation := unsafeparser.ParseGraphqlDocumentBytes(operationBytes)
		report := operationreport.Report{}
		normalizer := astnormalization.NewNormalizer(false, false)
		validator := DefaultOperationValidator()

		normalizer.NormalizeOperation(&operation, &definition, &report)
		if report.HasErrors() {
			panic(report.Error())
		}

		if validator.Validate(&operation, &definition, &report) != Valid {
			panic(report.Error())
		}
	})
	t.Run("invalid", func(t *testing.T) {
		definitionBytes := RenderTemplate(5, OverlappingFieldsDefinition)
		operationBytes := RenderTemplate(5, OverlappingFieldsOperationInvalid)

		fmt.Println(string(operationBytes))

		definition := unsafeparser.ParseGraphqlDocumentBytes(definitionBytes)
		operation := unsafeparser.ParseGraphqlDocumentBytes(operationBytes)
		report := operationreport.Report{}
		normalizer := astnormalization.NewNormalizer(false, false)
		validator := DefaultOperationValidator()

		normalizer.NormalizeOperation(&operation, &definition, &report)
		if report.HasErrors() {
			panic(report.Error())
		}

		if validator.Validate(&operation, &definition, &report) != Invalid {
			panic(report.Error())
		}
	})
}

func BenchmarkOverlappingFieldsCanBeMerged(b *testing.B) {
	multipliers := []int{1, 5, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100, 110, 120, 130, 140, 150, 200}
	for _, multiplier := range multipliers {
		b.Run("valid"+strconv.Itoa(multiplier), func(b *testing.B) {
			definitionBytes := RenderTemplate(multiplier, OverlappingFieldsDefinition)
			operationBytes := RenderTemplate(multiplier, OverlappingFieldsOperationValid)

			definition := unsafeparser.ParseGraphqlDocumentBytes(definitionBytes)
			operation := unsafeparser.ParseGraphqlDocumentBytes(operationBytes)
			report := operationreport.Report{}
			normalizer := astnormalization.NewNormalizer(false, false)
			validator := DefaultOperationValidator()

			b.ReportAllocs()
			b.ResetTimer()

			for i := 0; i < b.N; i++ {
				report.Reset()
				definition := definition
				normalizer.NormalizeOperation(&operation, &definition, &report)
				if report.HasErrors() {
					panic(report.Error())
				}

				if validator.Validate(&operation, &definition, &report) != Valid {
					panic(report.Error())
				}
			}
		})
		b.Run("invalid"+strconv.Itoa(multiplier), func(b *testing.B) {
			definitionBytes := RenderTemplate(multiplier, OverlappingFieldsDefinition)
			operationBytes := RenderTemplate(multiplier, OverlappingFieldsOperationInvalid)

			definition := unsafeparser.ParseGraphqlDocumentBytes(definitionBytes)
			operation := unsafeparser.ParseGraphqlDocumentBytes(operationBytes)
			report := operationreport.Report{}
			normalizer := astnormalization.NewNormalizer(false, false)
			validator := DefaultOperationValidator()

			b.ReportAllocs()
			b.ResetTimer()

			for i := 0; i < b.N; i++ {
				report.Reset()
				definition := definition
				normalizer.NormalizeOperation(&operation, &definition, &report)
				if report.HasErrors() {
					panic(report.Error())
				}

				if validator.Validate(&operation, &definition, &report) != Invalid {
					panic(report.Error())
				}
			}
		})
	}
}

func RenderTemplate(multiplier int, tmpl string) []byte {
	t := template.Must(template.New("tmpl").Parse(tmpl))
	data := make([]int, 0, multiplier)
	for i := range multiplier {
		data = append(data, i+1)
	}
	buff := bytes.Buffer{}
	err := t.Execute(&buff, data)
	if err != nil {
		panic(err)
	}
	return buff.Bytes()
}

const OverlappingFieldsOperationValid = `
{
	someBox {
		... on StringBox {
			scalar
		}{{ range $i := . }}
		... on StringBox{{ $i }} {
			scalar
		}{{ end }}
	}
}`

const OverlappingFieldsOperationInvalid = `
{
	someBox {
		... on StringBox {
			scalar
		}{{ range $i := . }}
		... on StringBox{{ $i }} {
			scalar
		}{{ end }}
		... on NonNullStringBox1 {
			scalar
		}
	}
}`

const OverlappingFieldsDefinition = `
scalar String
scalar ID
scalar Int
interface SomeBox {
	deepBox: SomeBox
	unrelatedField: String
}
type StringBox implements SomeBox {
	scalar: String
	deepBox: StringBox
	unrelatedField: String
	listStringBox: [StringBox]
	stringBox: StringBox
	intBox: IntBox
}
{{ range $i := . }}{{ if ne $i 1 }}
{{ end}}type StringBox{{ $i }} implements SomeBox {
	scalar: String
	deepBox: StringBox
	unrelatedField: String
	listStringBox: [StringBox]
	stringBox: StringBox
	intBox: IntBox
}{{ end }}
type IntBox implements SomeBox {
	scalar: Int
	deepBox: IntBox
	unrelatedField: String
	listStringBox: [StringBox]
	stringBox: StringBox
	intBox: IntBox
}
interface NonNullStringBox1 {
	scalar: String!
}
type NonNullStringBox1Impl implements SomeBox & NonNullStringBox1 {
	scalar: String!
	unrelatedField: String
	deepBox: SomeBox
}
interface NonNullStringBox2 {
	scalar: String!
}
type NonNullStringBox2Impl implements SomeBox & NonNullStringBox2 {
	scalar: String!
	unrelatedField: String
	deepBox: SomeBox
}
type Connection {
	edges: [Edge]
}
type Edge {
	node: Node
}
type Node {
	id: ID
	name: String
}
type Query {
	someBox: SomeBox
	connection: Connection
}
schema {
	query: Query
}
`
