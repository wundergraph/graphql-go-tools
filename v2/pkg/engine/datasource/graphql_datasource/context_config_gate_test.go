package graphql_datasource

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

// An engine that carries context configuration but does not execute bindings must
// reject a contextual field. An engine that executes bindings removes this file.
func TestContextConfigGate(t *testing.T) {
	t.Run("a configuration-only engine fails planning of Wallet.quote before any subgraph request", func(t *testing.T) {
		g := newCtxScalarGateway(t, ctxEmployee("e1", "FREE", "w1"))

		p, planErr := g.plan(`
			query Quotes {
				employees {
					wallet {
						id
						quote
					}
				}
			}`)
		if assert.Error(t, planErr, "planning must fail") {
			assert.Contains(t, planErr.Error(), "quote")
		} else if response, ok := p.(*plan.SynchronousResponsePlan); ok {
			// Execute the unexpected plan so that the assertions below show what reached the subgraphs.
			var out bytes.Buffer
			_, _ = g.resolver().ResolveGraphQLResponse(g.resolveContext(), response.Response, nil, &out)
		}

		assert.Empty(t, g.recorded("employees"))
		assert.Empty(t, g.recorded("quotes"))
	})

	t.Run("the same operation without quote plans and executes", func(t *testing.T) {
		g := newCtxScalarGateway(t, ctxEmployee("e1", "FREE", "w1"))
		out := g.execute(`
			query WalletIdentity {
				employees {
					wallet {
						id
					}
				}
			}`)
		assert.Equal(t, `{"data":{"employees":[{"wallet":{"id":"w1"}}]}}`, out)
	})
}
