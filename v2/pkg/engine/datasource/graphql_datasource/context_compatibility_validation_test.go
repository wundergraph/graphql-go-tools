package graphql_datasource

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

func TestContextCompatibilityValidation(t *testing.T) {
	t.Run("a flat argument for a [[String!]!]! source is rejected and names the binding", func(t *testing.T) {
		g := newCtxListGateway(t, ctxObject{})
		const flat = "flat(tiers: [String]): String\n\t\tquotes(tiers: [String]): String"
		g.definition = strings.Replace(g.definition, "quotes(tiers: [String]): String", flat, 1)
		wallets := &g.subgraphs[1]
		wallets.sdl = strings.Replace(wallets.sdl, "quotes(tiers: [String]): String", flat, 1)
		wallets.rootNodes = []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id", "flat", "quotes"}}}
		wallets.arguments = []plan.ContextArgument{{
			ContextName: "lists", TypeName: "Wallet", FieldName: "flat", ArgumentName: "tiers", ContextSelection: "{ rows }",
		}}
		err := ctxValidate(t, g)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Wallet.flat")
		assert.Contains(t, err.Error(), "tiers")
	})

	t.Run("matching list wrappers pass", func(t *testing.T) {
		// grid takes [[String]] from the [[String!]!]! source rows, and nullable and strict
		// take [String] and [String!] from the same [String!] source.
		assert.NoError(t, ctxValidate(t, newCtxListGateway(t, ctxObject{})))
	})

	t.Run("a selection fragment on a type outside the abstract provider is rejected", func(t *testing.T) {
		g := newCtxInterfaceGateway(t)
		g.subgraphs[1].arguments[0].ContextSelection = "{ ... on Team { teamTiers } ... on Wallet { id } }"
		err := ctxValidate(t, g)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Wallet.quotes")
	})

	t.Run("the interface provider fixture passes", func(t *testing.T) {
		assert.NoError(t, ctxValidate(t, newCtxInterfaceGateway(t)))
	})

	t.Run("the AbstractQuotes fixture passes", func(t *testing.T) {
		assert.NoError(t, ctxValidate(t, newCtxAbstractGateway(t)))
	})
}
