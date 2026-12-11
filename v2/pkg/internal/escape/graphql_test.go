package escape

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnescapeGraphQLStringPreservesMalformedEscapes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		input string
		want  string
	}{
		{`end\`, `end\`},
		{`\q\n`, "\\q\n"},
		{`\u{41\u{42}`, `\u{41B`},
		{`\u{D800}`, `\u{D800}`},
		{`\uD800\u0041`, `\uD800A`},
	}

	for _, tc := range cases {
		assert.Equal(t, tc.want, UnescapeGraphQLString(tc.input), "%q", tc.input)
	}
}
