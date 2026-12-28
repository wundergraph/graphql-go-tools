package astparser_test

import (
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
)

func TestParseFloatExponents(t *testing.T) {
	valid := []string{
		"1e-5", "1E+5", "0e-1", "-2e-7", "1e+5", "1E-5",
		"1e5", "4E7", "1.5", "1.5e-3", "1.5E+3", "1.5e3",
	}
	for _, value := range valid {
		t.Run("valid/"+value, func(t *testing.T) {
			doc, report := astparser.ParseGraphqlDocumentString("{ f(x: " + value + ") }")
			if report.HasErrors() {
				t.Fatalf("unexpected parse error: %s", report.Error())
			}
			if len(doc.FloatValues) != 1 {
				t.Fatalf("want one float value, got %d", len(doc.FloatValues))
			}
			want := value
			negative := value[0] == '-'
			if negative {
				want = value[1:]
			}
			got := doc.FloatValues[0]
			if raw := string(doc.Input.ByteSlice(got.Raw)); raw != want || got.Negative != negative {
				t.Fatalf("want %q (negative=%v), got %q (negative=%v)", want, negative, raw, got.Negative)
			}
		})
	}

	invalid := []string{
		"1e", "1e-", "1e+", "1E", "1E-", "1E+",
		"1.5e", "1.5e-", "1.5e+",
		"-1e", "-1e-", "-1e+",
		"1e--5", "1e+-5", "1e -5", "1e- 5", "1e+5e2",
		"1.5-3", "1.5+3",
	}
	for _, value := range invalid {
		t.Run("invalid/"+value, func(t *testing.T) {
			_, report := astparser.ParseGraphqlDocumentString("{ f(x: " + value + ") }")
			if !report.HasErrors() {
				t.Fatal("want parse error for invalid float, got none")
			}
		})
	}
}
