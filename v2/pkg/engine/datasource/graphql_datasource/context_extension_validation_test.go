package graphql_datasource

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

// Output types of the source subgraph. The receiver does not declare them.
const ctxValidationTypes = `
	type Address {
		city: String!
		geo: Geo
		postalCode: String
	}
	type Geo {
		lat: Float!
		lng: Float!
	}`

// Input types of the receiving subgraph. The federated definition does not contain them,
// because only the hidden argument uses them.
const ctxValidationDefaultInputs = `
	input AddressInput {
		city: String!
		geo: GeoInput
	}
	input GeoInput {
		lat: Float!
		lng: Float!
	}`

type ctxProjectionCase struct {
	// sourceFields are the Employee fields of the source subgraph, for example "address: Address".
	sourceFields string
	// inputs are the receiver input types; empty selects ctxValidationDefaultInputs.
	inputs       string
	field        string
	argument     string
	argumentType string
	selection    string
	// providerOnSource puts the provider declaration on the source data source instead of the receiver.
	providerOnSource bool
}

// ctxProjectionValidationGateway builds a federated definition without the hidden argument and
// without receiver-only inputs, an employees subgraph that owns the source types, and a quotes
// subgraph that declares the argument and its input types.
func ctxProjectionValidationGateway(t *testing.T, c ctxProjectionCase) *ctxGateway {
	t.Helper()
	inputs := c.inputs
	if inputs == "" {
		inputs = ctxValidationDefaultInputs
	}
	definition := `
		type Query { employees: [Employee] }
		type Employee { id: ID! ` + c.sourceFields + ` wallet: Wallet }
		` + ctxValidationTypes + `
		type Wallet { id: ID! ` + c.field + `: String }`
	employees := ctxSubgraph{
		name: "employees",
		sdl: `
			type Query { employees: [Employee] }
			type Employee @key(fields: "id") { id: ID! ` + c.sourceFields + ` wallet: Wallet }
			` + ctxValidationTypes + `
			type Wallet @key(fields: "id", resolvable: false) { id: ID! }`,
		rootNodes: []plan.TypeField{
			{TypeName: "Query", FieldNames: []string{"employees"}},
			{TypeName: "Employee", FieldNames: []string{"id", "address", "addresses", "wallet"}},
		},
		childNodes: []plan.TypeField{
			{TypeName: "Address", FieldNames: []string{"city", "geo", "postalCode"}},
			{TypeName: "Geo", FieldNames: []string{"lat", "lng"}},
			{TypeName: "Wallet", FieldNames: []string{"id"}},
		},
		keys: plan.FederationFieldConfigurations{
			{TypeName: "Employee", SelectionSet: "id"},
			{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
		},
	}
	quotes := ctxSubgraph{
		name: "quotes",
		sdl: `
			type Wallet @key(fields: "id") { id: ID! ` + c.field + `(` + c.argument + `: ` + c.argumentType + `): String }
			` + inputs,
		rootNodes: []plan.TypeField{
			{TypeName: "Wallet", FieldNames: []string{"id", c.field}},
		},
		keys: plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
		arguments: []plan.ContextArgument{{
			ContextName: "staff", TypeName: "Wallet", FieldName: c.field, ArgumentName: c.argument, ContextSelection: c.selection,
		}},
	}
	if c.providerOnSource {
		employees.providers = []plan.ContextProvider{ctxStaffProvider()}
	} else {
		quotes.providers = []plan.ContextProvider{ctxStaffProvider()}
	}
	return newCtxGateway(t, definition, employees, quotes)
}

// Each case needs the source schema to decide. Construction must succeed, and graph validation
// must fail with the binding coordinate and, for a nested mismatch, the nested field.
func TestContextExtensionValidation(t *testing.T) {
	t.Run("only the source list wrapper decides [AddressInput!]", func(t *testing.T) {
		base := ctxProjectionCase{
			field: "deliveryQuotes", argument: "addresses", argumentType: "[AddressInput!]", selection: ctxDeliverySelection,
		}

		nullableElements := base
		nullableElements.sourceFields = "addresses: [Address]"
		err := ctxValidate(t, ctxProjectionValidationGateway(t, nullableElements))
		if assert.Error(t, err, "[Address] can yield a null element") {
			assert.Contains(t, err.Error(), "Wallet.deliveryQuotes")
		}

		strictElements := base
		strictElements.sourceFields = "addresses: [Address!]"
		assert.NoError(t, ctxValidate(t, ctxProjectionValidationGateway(t, strictElements)))
	})

	for _, tc := range []struct {
		name string
		ctxProjectionCase
		want []string
	}{
		{
			name: "an outer nullability mismatch is rejected: Address for AddressInput!",
			ctxProjectionCase: ctxProjectionCase{
				sourceFields: "address: Address", field: "localQuote", argument: "address", argumentType: "AddressInput!", selection: ctxLocalSelection,
			},
			want: []string{"Wallet.localQuote"},
		},
		{
			name: "a nested nullability mismatch is rejected and names the nested field",
			ctxProjectionCase: ctxProjectionCase{
				sourceFields: "address: Address",
				inputs: `
					input AddressInput { city: String! geo: GeoInput! }
					input GeoInput { lat: Float! lng: Float! }`,
				field: "localQuote", argument: "address", argumentType: "AddressInput", selection: ctxLocalSelection,
			},
			want: []string{"Wallet.localQuote", "geo"},
		},
		{
			name: "a list rank mismatch is rejected: [Address] for AddressInput",
			ctxProjectionCase: ctxProjectionCase{
				sourceFields: "addresses: [Address]", field: "localQuote", argument: "address", argumentType: "AddressInput",
				selection: "{ addresses { city geo { lat lng } } }",
			},
			want: []string{"Wallet.localQuote"},
		},
		{
			name: "a mismatch is rejected when the provider declaration is on the source data source",
			ctxProjectionCase: ctxProjectionCase{
				sourceFields: "address: Address", field: "localQuote", argument: "address", argumentType: "AddressInput!", selection: ctxLocalSelection,
				providerOnSource: true,
			},
			want: []string{"Wallet.localQuote"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ctxValidate(t, ctxProjectionValidationGateway(t, tc.ctxProjectionCase))
			if assert.Error(t, err) {
				// The provider name is valid in every case, so the projection must cause the error.
				assert.NotContains(t, err.Error(), "unknown context")
				for _, name := range tc.want {
					assert.Contains(t, err.Error(), name)
				}
			}
		})
	}

	t.Run("a valid projection passes with the provider declaration on the source data source", func(t *testing.T) {
		g := ctxProjectionValidationGateway(t, ctxProjectionCase{
			sourceFields: "address: Address", field: "localQuote", argument: "address", argumentType: "AddressInput", selection: ctxLocalSelection,
			providerOnSource: true,
		})
		assert.NoError(t, ctxValidate(t, g))
	})

	t.Run("the valid projected quotes fixture passes", func(t *testing.T) {
		g := newCtxProjectionGateway(t, false, ctxProjectedBindings())
		dataSources, err := g.dataSources()
		require.NoError(t, err)
		require.NoError(t, plan.ValidateContextMetadata(ctxAPIDefinition(t, ctxProjectionDefinition), dataSources))
	})
}

// The receiving schema and the selection alone decide these cases, so construction rejects them.
func TestContextExtensionLocalProjectionErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		selection string
		want      string
	}{
		{name: "a selection that omits a required input field", selection: "{ address { geo { lat lng } } }", want: "city"},
		{name: "a selection of a key that the input type does not define", selection: "{ address { city postalCode } }", want: "postalCode"},
		{name: "a selection that writes one key twice", selection: "{ address { city city geo { lat lng } } }", want: "city"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := ctxProjectionValidationGateway(t, ctxProjectionCase{
				sourceFields: "address: Address", field: "localQuote", argument: "address", argumentType: "AddressInput", selection: tc.selection,
			})
			_, err := g.dataSources()
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), "quotes")
				assert.Contains(t, err.Error(), "Wallet.localQuote(address:)")
				assert.Contains(t, err.Error(), tc.want)
			}
		})
	}
}
