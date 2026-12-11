package graphql_datasource

import (
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

// The scalar fixture: the employees subgraph owns Query.employees, Employee.wallet
// and Employee.manager. The quotes subgraph resolves Wallet by id. Its field
// quote(tier: String) takes the tier of the nearest Employee from the context "staff".

const ctxScalarDefinition = `
	type Query {
		employees: [Employee]
	}
	type Employee {
		id: ID!
		tier: String
		wallet: Wallet
		manager: Employee
	}
	type Wallet {
		id: ID!
		quote: String
	}`

const ctxEmployeesSDL = `
	type Query {
		employees: [Employee]
	}
	type Employee @key(fields: "id") {
		id: ID!
		tier: String
		wallet: Wallet
		manager: Employee
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
	}`

const ctxQuotesSDL = `
	type Wallet @key(fields: "id") {
		id: ID!
		quote(tier: String): String
	}`

// ctxQuoteBinding is the binding of Wallet.quote(tier:) to Employee.tier through "staff".
func ctxQuoteBinding() plan.ContextArgument {
	return plan.ContextArgument{
		ContextName: "staff", TypeName: "Wallet", FieldName: "quote", ArgumentName: "tier", ContextSelection: "{ tier }",
	}
}

func ctxStaffProvider() plan.ContextProvider {
	return plan.ContextProvider{ContextName: "staff", Provider: plan.ConcreteContextProvider{TypeName: "Employee"}}
}

func ctxEmployeesSubgraph(employees ...ctxObject) ctxSubgraph {
	list := make([]any, len(employees))
	for i := range employees {
		list[i] = employees[i]
	}
	return ctxSubgraph{
		name: "employees",
		sdl:  ctxEmployeesSDL,
		rootNodes: []plan.TypeField{
			{TypeName: "Query", FieldNames: []string{"employees"}},
			{TypeName: "Employee", FieldNames: []string{"id", "tier", "wallet", "manager"}},
		},
		childNodes: []plan.TypeField{
			{TypeName: "Wallet", FieldNames: []string{"id"}},
		},
		keys: plan.FederationFieldConfigurations{
			{TypeName: "Employee", SelectionSet: "id"},
			{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
		},
		respond: ctxExecutor{root: ctxObject{"employees": list}}.respond,
	}
}

// ctxQuotesSubgraph returns the received tier as the quote, or UNSET for null.
func ctxQuotesSubgraph(arguments ...plan.ContextArgument) ctxSubgraph {
	providers := []plan.ContextProvider(nil)
	if len(arguments) > 0 {
		providers = []plan.ContextProvider{ctxStaffProvider()}
	}
	return ctxSubgraph{
		name: "quotes",
		sdl:  ctxQuotesSDL,
		rootNodes: []plan.TypeField{
			{TypeName: "Wallet", FieldNames: []string{"id", "quote"}},
		},
		keys: plan.FederationFieldConfigurations{
			{TypeName: "Wallet", SelectionSet: "id"},
		},
		providers: providers,
		arguments: arguments,
		respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
			return ctxObject{
				"__typename": "Wallet",
				"id":         representation["id"],
				"quote": ctxResolver(func(args map[string]any) any {
					if tier, ok := args["tier"].(string); ok {
						return tier
					}
					return "UNSET"
				}),
			}
		}}.respond,
	}
}

// ctxEmployee builds an employee with a wallet.
func ctxEmployee(id string, tier any, walletID string) ctxObject {
	return ctxObject{
		"__typename": "Employee",
		"id":         id,
		"tier":       tier,
		"wallet":     ctxObject{"__typename": "Wallet", "id": walletID},
	}
}

func newCtxScalarGateway(t *testing.T, employees ...ctxObject) *ctxGateway {
	return newCtxGateway(t, ctxScalarDefinition,
		ctxEmployeesSubgraph(employees...),
		ctxQuotesSubgraph(ctxQuoteBinding()),
	)
}
