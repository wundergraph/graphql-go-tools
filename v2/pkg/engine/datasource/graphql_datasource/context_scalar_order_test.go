package graphql_datasource

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

func TestContextScalarOrder(t *testing.T) {
	t.Run("the producer completes before the consumer starts", func(t *testing.T) {
		g := newCtxScalarGateway(t, ctxEmployee("e1", "FREE", "w1"), ctxEmployee("e2", "PRO", "w2"))
		out := g.execute(`{ employees { wallet { quote } } }`)
		assert.Equal(t, `{"data":{"employees":[{"wallet":{"quote":"FREE"}},{"wallet":{"quote":"PRO"}}]}}`, out)

		timeline := g.timeline()
		producerEnd := slices.Index(timeline, "end employees")
		consumerStart := slices.Index(timeline, "start quotes")
		assert.NotEqual(t, -1, producerEnd, "timeline: %v", timeline)
		assert.Greater(t, consumerStart, producerEnd, "timeline: %v", timeline)
	})

	// The quotes subgraph holds its response until the independent sibling request arrives.
	// A sibling that waits for the consumer would therefore time out.
	t.Run("an independent sibling runs while the consumer is in flight", func(t *testing.T) {
		siblingStarted := make(chan struct{})
		var once sync.Once
		released := make(chan bool, 8)

		quotes := ctxQuotesSubgraph(ctxQuoteBinding())
		respondQuotes := quotes.respond
		quotes.respond = func(t *testing.T, request ctxRequest) string {
			select {
			case <-siblingStarted:
				released <- true
			case <-time.After(5 * time.Second):
				released <- false
			}
			return respondQuotes(t, request)
		}
		profiles := ctxSubgraph{
			name: "profiles",
			sdl: `
				type Employee @key(fields: "id") {
					id: ID!
					nickname: String
				}`,
			rootNodes: []plan.TypeField{{TypeName: "Employee", FieldNames: []string{"id", "nickname"}}},
			keys:      plan.FederationFieldConfigurations{{TypeName: "Employee", SelectionSet: "id"}},
		}
		profiles.respond = func(t *testing.T, request ctxRequest) string {
			once.Do(func() { close(siblingStarted) })
			return ctxExecutor{entity: func(representation ctxObject) ctxObject {
				return ctxObject{"__typename": "Employee", "id": representation["id"], "nickname": "n-" + representation["id"].(string)}
			}}.respond(t, request)
		}

		definition := `
			type Query {
				employees: [Employee]
			}
			type Employee {
				id: ID!
				tier: String
				nickname: String
				wallet: Wallet
				manager: Employee
			}
			type Wallet {
				id: ID!
				quote: String
			}`
		g := newCtxGateway(t, definition,
			ctxEmployeesSubgraph(ctxEmployee("e1", "FREE", "w1"), ctxEmployee("e2", "PRO", "w2")),
			quotes,
			profiles,
		)
		out := g.execute(`{ employees { nickname wallet { quote } } }`)
		assert.Equal(t, `{"data":{"employees":[{"nickname":"n-e1","wallet":{"quote":"FREE"}},{"nickname":"n-e2","wallet":{"quote":"PRO"}}]}}`, out)

		close(released)
		for ok := range released {
			assert.True(t, ok, "a quotes request waited for the independent sibling until the timeout; timeline: %v", g.timeline())
		}
	})
}
