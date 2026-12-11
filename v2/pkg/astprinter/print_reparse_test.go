package astprinter

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gqlast "github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafeparser"
)

func stringContents(doc *ast.Document) []string {
	contents := make([]string, 0, len(doc.StringValues))
	for ref := range doc.StringValues {
		if doc.StringValueIsBlockString(ref) {
			contents = append(contents, doc.BlockStringValueContentString(ref))
			continue
		}
		contents = append(contents, doc.StringValueContentString(ref))
	}
	return contents
}

func TestBlockStringContents(t *testing.T) {
	doc, report := astparser.ParseGraphqlDocumentString(`{ f(a: """x""") f(a: """
	  x
	""") f(a: """  x""") f(a: """   """) }`)
	require.False(t, report.HasErrors())
	require.Equal(t, "x", doc.StringValueContentString(1))
	require.True(t, doc.StringValuesAreEquals(0, 1))
	require.False(t, doc.StringValuesAreEquals(0, 2))
	require.Nil(t, doc.BlockStringValueContentBytes(3))
}

func TestBlockDescriptionRoundTrip(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{`  \x`, `  \x`},
		{"  \\x\ny", "  \\x\ny"},
		{"\rfirst\r  code", "first\n  code"},
	} {
		src := `type Query { """` + tc.source + `""" f: String }`
		for range 2 {
			doc, report := astparser.ParseGraphqlDocumentString(src)
			require.False(t, report.HasErrors())
			require.Equal(t, tc.want, strings.ReplaceAll(doc.FieldDefinitionDescriptionString(0), "\r", "\n"))
			var err error
			src, err = PrintString(&doc)
			require.NoError(t, err)
		}
	}
}

// A printed document must parse back with the same strings and print as the
// same text. The seeds run as regular tests.
func FuzzPrintedDocumentParsesAsTheSameDocument(f *testing.F) {
	seeds := []string{
		`{ a(b: "c \" d \\") }`,
		`{ field(arg: """  \x""") }`,
		"{ a(b: \"\"\"\n    indented\n  less indented\n\"\"\") }",
		"{ a(b: \"\"\"\n  two\n  lines\n\"\"\") }",
		`{ a(b: """c "d" \ e \""" f""") }`,
		`{ a(b: """c\ """) }`,
		`{ a(b: """c" """) }`,
		`{ a(b: """ " """) }`,
		`{ a(b: """\""" c""") }`,
		`{ a(b: """c " """) }`,
		`{ a(b: """c\"""" """) }`,
		"{ a(b: \"c\x00d\") }",
		`"""a""" query { b }`,
		"\"\"\"a\n  \r b\"\"\" type C",
		"\"a\\\n  b\" type C",
		"\"\"\"\n  one\n    two\\ \n\"\"\" query A(\"b \\\" c\" $d: Int) { e }",
		"type A { \"\"\"  b\"\"\" c(\"\"\"\n d \\\"\"\" e \n\n\"\"\" f: Int): Int }",
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		first, report := astparser.ParseGraphqlDocumentString(input)
		if report.HasErrors() {
			return
		}
		printed, err := PrintString(&first)
		if err != nil {
			return
		}
		second, report := astparser.ParseGraphqlDocumentString(printed)
		require.False(t, report.HasErrors(), "%q printed as %q: %s", input, printed, report.Error())
		require.Equal(t, stringContents(&first), stringContents(&second), "%q printed as %q", input, printed)

		printedAgain, err := PrintString(&second)
		require.NoError(t, err)
		require.Equal(t, printed, printedAgain, "%q", input)
	})
}

func TestAddedStringArgumentRoundTrip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		value string
	}{
		{"plain"},
		{`a "quoted" word`},
		{`a \ backslash`},
		{`trailing \`},
		{"two\nlines\r\n"},
		{"controls\b\f\x00\x1f"},
		{`literal \n`},
	}

	for _, tc := range cases {
		doc := unsafeparser.ParseGraphqlDocumentString(`{ a }`)
		doc.AddArgumentToField(0, doc.AddStringArgument("b", tc.value))
		printed, err := PrintString(&doc)
		require.NoError(t, err)
		_, err = parser.ParseQuery(&gqlast.Source{Input: printed})
		assert.NoError(t, err, "%q", printed)

		reparsed, report := astparser.ParseGraphqlDocumentString(printed)
		require.False(t, report.HasErrors(), "%q: %s", printed, report.Error())
		args := reparsed.FieldArguments(0)
		require.Len(t, args, 1, printed)
		arg := reparsed.ArgumentValue(args[0])
		require.Equal(t, ast.ValueKindString, arg.Kind, printed)
		assert.Equal(t, tc.value, reparsed.StringValueAsString(arg.Ref), printed)
	}
}

func TestStringValueAsString(t *testing.T) {
	t.Parallel()

	cases := []struct {
		literal string
		want    string
	}{
		{`"a \"b\" \\ \/ \t\n"`, "a \"b\" \\ / \t\n"},
		{`"a\\nb"`, `a\nb`},
		{`"\u0041\uD83D\uDE00\u{1F600}"`, "A😀😀"},
		{`"\\u0041\\u{1F600}"`, `\u0041\u{1F600}`},
		{`"\u{22}\n\u005C\u0031"`, "\"\n\\1"},
		{`"\uDF00\u{110000}\u12"`, `\uDF00\u{110000}\u12`},
		{`"""a\nb"""`, `a\nb`},
		{"\"\"\"\n    a\n      b\n    \"\"\"", "a\n  b"},
	}

	for _, tc := range cases {
		doc := unsafeparser.ParseGraphqlDocumentString(`{ a(b: ` + tc.literal + `) }`)
		assert.Equal(t, tc.want, doc.StringValueAsString(0), "%s", tc.literal)
	}
}
