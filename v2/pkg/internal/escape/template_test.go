package escape

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTemplateDelimiters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "nothing to escape", in: `query($a: Int!){a(b: $a){c {d}}}`, want: `query($a: Int!){a(b: $a){c {d}}}`},
		{name: "template", in: `{{ name }}`, want: `{\u007b name }}`},
		{name: "variable placeholder", in: `$$0$$`, want: `$\u00240$\u0024`},
		{name: "runs of delimiters", in: `{{{ $$$ {{{{`, want: `{\u007b{ $\u0024$ {\u007b{\u007b`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := TemplateDelimiters([]byte(tt.in))
			assert.Equal(t, tt.want, string(got))
			assert.NotContains(t, string(got), "{{")
			assert.NotContains(t, string(got), "$$")

			var decoded string
			assert.NoError(t, json.Unmarshal([]byte(`"`+string(got)+`"`), &decoded))
			assert.Equal(t, tt.in, decoded)
		})
	}
}
