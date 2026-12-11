package escape

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnescapeGraphQLStringPreservesMalformedEscapes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, input, want string
	}{
		{"trailing backslash", `end\`, `end\`},
		{"unknown escape", `\q\n`, "\\q\n"},
		{"unterminated braced escape", `\u{41\u{42}`, `\u{41B`},
		{"surrogate in braces", `\u{D800}`, `\u{D800}`},
		{"unpaired surrogate before a valid escape", `\uD800\u0041`, `\uD800A`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, UnescapeGraphQLString(tt.input))
		})
	}
}
