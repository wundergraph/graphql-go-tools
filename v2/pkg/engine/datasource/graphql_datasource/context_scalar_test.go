package graphql_datasource

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestContextScalarIntegration(t *testing.T) {
	t.Run("client alias tier: id does not replace the hidden tier", func(t *testing.T) {
		g := newCtxScalarGateway(t,
			ctxEmployee("e1", "FREE", "w1"),
			ctxEmployee("e2", "PRO", "w2"),
		)
		out := g.execute(`
			query Quotes {
				staff: employees {
					tier: id
					wallet {
						id
						quote
					}
				}
			}`)
		assert.Equal(t, `{"data":{"staff":[{"tier":"e1","wallet":{"id":"w1","quote":"FREE"}},{"tier":"e2","wallet":{"id":"w2","quote":"PRO"}}]}}`, out)

		assert.Equal(t, []string{
			`tier="FREE" reps=[{"__typename":"Wallet","id":"w1"}]`,
			`tier="PRO" reps=[{"__typename":"Wallet","id":"w2"}]`,
		}, g.calls("quotes", "quote", "tier"))
		assert.Equal(t, "String", g.recorded("quotes")[0].variableType(t, "quote", "tier"))
	})
}
