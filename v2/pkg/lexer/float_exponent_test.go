package lexer

import (
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/lexer/keyword"
)

func TestLexerFloatExponents(t *testing.T) {
	type expectedToken struct {
		keyword keyword.Keyword
		literal string
	}
	tests := []struct {
		input string
		want  []expectedToken
	}{
		{"1e-5", []expectedToken{{keyword.FLOAT, "1e-5"}}},
		{"1E+5", []expectedToken{{keyword.FLOAT, "1E+5"}}},
		{"0e-1", []expectedToken{{keyword.FLOAT, "0e-1"}}},
		{"1e+5", []expectedToken{{keyword.FLOAT, "1e+5"}}},
		{"1E-5", []expectedToken{{keyword.FLOAT, "1E-5"}}},
		{"123e-005", []expectedToken{{keyword.FLOAT, "123e-005"}}},
		{"-2e-7", []expectedToken{{keyword.SUB, "-"}, {keyword.FLOAT, "2e-7"}}},
		{"[1e-5,2E+3]", []expectedToken{
			{keyword.LBRACK, "["},
			{keyword.FLOAT, "1e-5"},
			{keyword.FLOAT, "2E+3"},
			{keyword.RBRACK, "]"},
		}},
		{"1e5", []expectedToken{{keyword.FLOAT, "1e5"}}},
		{"4E7", []expectedToken{{keyword.FLOAT, "4E7"}}},
		{"1.5", []expectedToken{{keyword.FLOAT, "1.5"}}},
		{"1.5e-3", []expectedToken{{keyword.FLOAT, "1.5e-3"}}},
		{"1.5E+3", []expectedToken{{keyword.FLOAT, "1.5E+3"}}},
		{"1.5e3", []expectedToken{{keyword.FLOAT, "1.5e3"}}},
		{"123", []expectedToken{{keyword.INTEGER, "123"}}},
		{"1.5-3", []expectedToken{{keyword.FLOAT, "1.5"}, {keyword.SUB, "-"}, {keyword.INTEGER, "3"}}},
		{"1e-5-3", []expectedToken{{keyword.FLOAT, "1e-5"}, {keyword.SUB, "-"}, {keyword.INTEGER, "3"}}},
		{"1e--5", []expectedToken{{keyword.FLOAT, "1e-"}, {keyword.SUB, "-"}, {keyword.INTEGER, "5"}}},
		{"1e -5", []expectedToken{{keyword.FLOAT, "1e"}, {keyword.SUB, "-"}, {keyword.INTEGER, "5"}}},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			in := &ast.Input{}
			in.ResetInputBytes([]byte(tt.input))
			l := &Lexer{}
			l.SetInput(in)
			for i, want := range tt.want {
				tok := l.Read()
				got := string(in.ByteSlice(tok.Literal))
				if tok.Keyword != want.keyword || got != want.literal {
					t.Fatalf("token %d: want %s %q, got %s %q", i, want.keyword, want.literal, tok.Keyword, got)
				}
			}
			if tok := l.Read(); tok.Keyword != keyword.EOF {
				t.Fatalf("want EOF, got %s %q", tok.Keyword, string(in.ByteSlice(tok.Literal)))
			}
		})
	}
}
