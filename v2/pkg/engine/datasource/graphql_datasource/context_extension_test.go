package graphql_datasource

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

// The projection fixture: the employees subgraph owns the addresses of an employee. The
// quotes subgraph resolves Wallet by id. Its fields localQuote and deliveryQuotes take
// input objects that are projected from the address fields of the nearest Employee.
// Both resolvers return the received input as JSON text.

const ctxProjectionDefinition = `
	type Query {
		employees: [Employee]
	}
	type Employee {
		id: ID!
		address: Address
		addresses: [Address!]
		wallet: Wallet
	}
	type Address {
		city: String!
		geo: Geo
		postalCode: String
	}
	type Geo {
		lat: Float!
		lng: Float!
	}
	type Wallet {
		id: ID!
		localQuote: String
		deliveryQuotes: String
	}`

const ctxProjectionEmployeesSDL = `
	type Query {
		employees: [Employee]
	}
	type Employee @key(fields: "id") {
		id: ID!
		address: Address
		addresses: [Address!]
		wallet: Wallet
	}
	type Address {
		city: String!
		geo: Geo
		postalCode: String
	}
	type Geo {
		lat: Float!
		lng: Float!
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
	}`

// The split variant moves Geo.lat to another subgraph that resolves Geo by lng.
const ctxProjectionSplitEmployeesSDL = `
	type Query {
		employees: [Employee]
	}
	type Employee @key(fields: "id") {
		id: ID!
		address: Address
		addresses: [Address!]
		wallet: Wallet
	}
	type Address {
		city: String!
		geo: Geo
		postalCode: String
	}
	type Geo @key(fields: "lng", resolvable: false) {
		lng: Float!
	}
	type Wallet @key(fields: "id", resolvable: false) {
		id: ID!
	}`

const ctxProjectionGeoSDL = `
	type Geo @key(fields: "lng") {
		lng: Float!
		lat: Float!
	}`

const ctxProjectionQuotesSDL = `
	type Wallet @key(fields: "id") {
		id: ID!
		localQuote(address: AddressInput): String
		deliveryQuotes(addresses: [AddressInput!]): String
	}
	input AddressInput {
		city: String!
		geo: GeoInput
	}
	input GeoInput {
		lat: Float!
		lng: Float!
	}`

const (
	ctxLocalSelection    = "{ address { city geo { lat lng } } }"
	ctxDeliverySelection = "{ addresses { city geo { lat lng } } }"
)

func ctxLocalBinding(selection string) plan.ContextArgument {
	return plan.ContextArgument{
		ContextName: "staff", TypeName: "Wallet", FieldName: "localQuote", ArgumentName: "address", ContextSelection: selection,
	}
}

func ctxDeliveryBinding(selection string) plan.ContextArgument {
	return plan.ContextArgument{
		ContextName: "staff", TypeName: "Wallet", FieldName: "deliveryQuotes", ArgumentName: "addresses", ContextSelection: selection,
	}
}

func ctxProjectionEmployeesSubgraph(split bool, employees ...ctxObject) ctxSubgraph {
	list := make([]any, len(employees))
	for i := range employees {
		list[i] = employees[i]
	}
	sdl := ctxProjectionEmployeesSDL
	keys := plan.FederationFieldConfigurations{
		{TypeName: "Employee", SelectionSet: "id"},
		{TypeName: "Wallet", SelectionSet: "id", DisableEntityResolver: true},
	}
	geoFields := []string{"lat", "lng"}
	if split {
		sdl = ctxProjectionSplitEmployeesSDL
		geoFields = []string{"lng"}
		keys = append(keys, plan.FederationFieldConfiguration{TypeName: "Geo", SelectionSet: "lng", DisableEntityResolver: true})
	}
	return ctxSubgraph{
		name: "employees",
		sdl:  sdl,
		rootNodes: []plan.TypeField{
			{TypeName: "Query", FieldNames: []string{"employees"}},
			{TypeName: "Employee", FieldNames: []string{"id", "address", "addresses", "wallet"}},
		},
		childNodes: []plan.TypeField{
			{TypeName: "Address", FieldNames: []string{"city", "geo", "postalCode"}},
			{TypeName: "Geo", FieldNames: geoFields},
			{TypeName: "Wallet", FieldNames: []string{"id"}},
		},
		keys:    keys,
		respond: ctxExecutor{root: ctxObject{"employees": list}}.respond,
	}
}

func ctxProjectionGeoSubgraph() ctxSubgraph {
	lat := map[float64]float64{13.4: 52.5, 2.3: 48.9}
	return ctxSubgraph{
		name: "geo",
		sdl:  ctxProjectionGeoSDL,
		rootNodes: []plan.TypeField{
			{TypeName: "Geo", FieldNames: []string{"lng", "lat"}},
		},
		keys: plan.FederationFieldConfigurations{{TypeName: "Geo", SelectionSet: "lng"}},
		respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
			lng, _ := representation["lng"].(float64)
			return ctxObject{"__typename": "Geo", "lng": lng, "lat": lat[lng]}
		}}.respond,
	}
}

// ctxEcho returns the received argument as JSON text, or <absent> when it was not sent.
func ctxEcho(argument string) ctxResolver {
	return func(args map[string]any) any {
		value, ok := args[argument]
		if !ok {
			return "<absent>"
		}
		return ctxCompact(value)
	}
}

func ctxProjectionQuotesSubgraph(bindings ...plan.ContextArgument) ctxSubgraph {
	return ctxSubgraph{
		name: "quotes",
		sdl:  ctxProjectionQuotesSDL,
		rootNodes: []plan.TypeField{
			{TypeName: "Wallet", FieldNames: []string{"id", "localQuote", "deliveryQuotes"}},
		},
		keys:      plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
		providers: []plan.ContextProvider{ctxStaffProvider()},
		arguments: bindings,
		respond: ctxExecutor{entity: func(representation ctxObject) ctxObject {
			return ctxObject{
				"__typename":     "Wallet",
				"id":             representation["id"],
				"localQuote":     ctxEcho("address"),
				"deliveryQuotes": ctxEcho("addresses"),
			}
		}}.respond,
	}
}

func newCtxProjectionGateway(t *testing.T, split bool, bindings []plan.ContextArgument, employees ...ctxObject) *ctxGateway {
	t.Helper()
	subgraphs := []ctxSubgraph{ctxProjectionEmployeesSubgraph(split, employees...), ctxProjectionQuotesSubgraph(bindings...)}
	if split {
		subgraphs = append(subgraphs, ctxProjectionGeoSubgraph())
	}
	return newCtxGateway(t, ctxProjectionDefinition, subgraphs...)
}

func ctxProjectedBindings() []plan.ContextArgument {
	return []plan.ContextArgument{ctxLocalBinding(ctxLocalSelection), ctxDeliveryBinding(ctxDeliverySelection)}
}

func ctxGeoValue(lat, lng float64) ctxObject {
	return ctxObject{"__typename": "Geo", "lat": lat, "lng": lng}
}

func ctxAddress(city, postalCode string, geo any) ctxObject {
	return ctxObject{"city": city, "geo": geo, "postalCode": postalCode}
}

func ctxProjectedEmployee(id, walletID string, address any, addresses any) ctxObject {
	return ctxObject{
		"__typename": "Employee",
		"id":         id,
		"address":    address,
		"addresses":  addresses,
		"wallet":     ctxObject{"__typename": "Wallet", "id": walletID},
	}
}

func ctxWalletRep(id string) string {
	return `{"__typename":"Wallet","id":"` + id + `"}`
}

const (
	ctxBerlinInput = `{"city":"Berlin","geo":{"lat":52.5,"lng":13.4}}`
	ctxParisInput  = `{"city":"Paris","geo":{"lat":48.9,"lng":2.3}}`
)

func ctxBerlin(postalCode string) ctxObject {
	return ctxAddress("Berlin", postalCode, ctxGeoValue(52.5, 13.4))
}

func ctxParis(postalCode string) ctxObject {
	return ctxAddress("Paris", postalCode, ctxGeoValue(48.9, 2.3))
}

// ctxQuoteOf returns a wallet field of the employee at an index of the client response.
func ctxQuoteOf(t *testing.T, out string, employee int, field string) any {
	t.Helper()
	var response struct {
		Data struct {
			Staff []struct {
				Wallet map[string]any `json:"wallet"`
			} `json:"staff"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response), out)
	require.Greater(t, len(response.Data.Staff), employee, out)
	return response.Data.Staff[employee].Wallet[field]
}

func TestContextExtensionProjectionPlanning(t *testing.T) {
	t.Run("each consumer declares an upstream variable of its input type", func(t *testing.T) {
		g := newCtxProjectionGateway(t, false, ctxProjectedBindings(),
			ctxProjectedEmployee("e1", "w1", ctxBerlin("10115"), []any{ctxBerlin("10115")}),
		)
		g.execute(`
			query ProjectedQuotes {
				staff: employees {
					addresses { postalCode }
					wallet { localQuote deliveryQuotes }
				}
			}`)
		var local, delivery []string
		for _, request := range g.recorded("quotes") {
			local = append(local, request.variableType(t, "localQuote", "address"))
			delivery = append(delivery, request.variableType(t, "deliveryQuotes", "addresses"))
		}
		assert.Contains(t, local, "AddressInput")
		assert.Contains(t, delivery, "[AddressInput!]")
	})
}

func TestContextExtensionProjectionValues(t *testing.T) {
	t.Run("one object, one nested object and two list values reach the upstream exactly", func(t *testing.T) {
		g := newCtxProjectionGateway(t, false, ctxProjectedBindings(),
			ctxProjectedEmployee("e1", "w1", ctxBerlin("10115"), []any{ctxBerlin("10115"), ctxParis("75001")}),
			ctxProjectedEmployee("e2", "w2", ctxParis("75002"), []any{ctxParis("75002")}),
		)
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					addresses { postalCode }
					wallet { localQuote deliveryQuotes }
				}
			}`)
		expected := `{"data":{"staff":[` +
			`{"addresses":[{"postalCode":"10115"},{"postalCode":"75001"}],"wallet":{"localQuote":` + ctxCompact(ctxBerlinInput) + `,"deliveryQuotes":` + ctxCompact("["+ctxBerlinInput+","+ctxParisInput+"]") + `}},` +
			`{"addresses":[{"postalCode":"75002"}],"wallet":{"localQuote":` + ctxCompact(ctxParisInput) + `,"deliveryQuotes":` + ctxCompact("["+ctxParisInput+"]") + `}}` +
			`]}}`
		assert.Equal(t, expected, out)

		assert.Equal(t, []string{
			`address=` + ctxBerlinInput + ` reps=[` + ctxWalletRep("w1") + `]`,
			`address=` + ctxParisInput + ` reps=[` + ctxWalletRep("w2") + `]`,
		}, g.calls("quotes", "localQuote", "address"))
		assert.Equal(t, []string{
			`addresses=[` + ctxBerlinInput + `,` + ctxParisInput + `] reps=[` + ctxWalletRep("w1") + `]`,
			`addresses=[` + ctxParisInput + `] reps=[` + ctxWalletRep("w2") + `]`,
		}, g.calls("quotes", "deliveryQuotes", "addresses"))
	})

	t.Run("a flat projection sends only city", func(t *testing.T) {
		g := newCtxProjectionGateway(t, false, []plan.ContextArgument{ctxLocalBinding("{ address { city } }")},
			ctxProjectedEmployee("e1", "w1", ctxBerlin("10115"), nil),
		)
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					wallet { localQuote }
				}
			}`)
		assert.Equal(t, `{"data":{"staff":[{"wallet":{"localQuote":"{\"city\":\"Berlin\"}"}}]}}`, out)
		assert.Equal(t, []string{
			`address={"city":"Berlin"} reps=[` + ctxWalletRep("w1") + `]`,
		}, g.calls("quotes", "localQuote", "address"))
	})

	t.Run("client selected fields stay in the response and outside the input", func(t *testing.T) {
		g := newCtxProjectionGateway(t, false, []plan.ContextArgument{ctxLocalBinding("{ address { city } }")},
			ctxProjectedEmployee("e1", "w1", ctxBerlin("10115"), nil),
		)
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					address { postalCode }
					wallet { localQuote }
				}
			}`)
		assert.Equal(t, `{"data":{"staff":[{"address":{"postalCode":"10115"},"wallet":{"localQuote":"{\"city\":\"Berlin\"}"}}]}}`, out)
		assert.Equal(t, []string{
			`address={"city":"Berlin"} reps=[` + ctxWalletRep("w1") + `]`,
		}, g.calls("quotes", "localQuote", "address"))
	})

	t.Run("planner added fields appear in the client data only when requested", func(t *testing.T) {
		g := newCtxProjectionGateway(t, false, ctxProjectedBindings(),
			ctxProjectedEmployee("e1", "w1", ctxBerlin("10115"), []any{ctxBerlin("10115")}),
		)
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					address { city postalCode }
					wallet { localQuote }
				}
			}`)
		assert.Equal(t, `{"data":{"staff":[{"address":{"city":"Berlin","postalCode":"10115"},"wallet":{"localQuote":`+ctxCompact(ctxBerlinInput)+`}}]}}`, out)
	})

	t.Run("a Geo.lat from another subgraph is in the input after its entity fetch", func(t *testing.T) {
		g := newCtxProjectionGateway(t, true, ctxProjectedBindings(),
			ctxProjectedEmployee("e1", "w1", ctxBerlin("10115"), []any{ctxBerlin("10115"), ctxParis("75001")}),
		)
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					addresses { postalCode }
					wallet { localQuote deliveryQuotes }
				}
			}`)
		expected := `{"data":{"staff":[{"addresses":[{"postalCode":"10115"},{"postalCode":"75001"}],"wallet":{"localQuote":` +
			ctxCompact(ctxBerlinInput) + `,"deliveryQuotes":` + ctxCompact("["+ctxBerlinInput+","+ctxParisInput+"]") + `}}]}}`
		assert.Equal(t, expected, out)
		assert.NotEmpty(t, g.recorded("geo"))
		assert.Equal(t, []string{
			`address=` + ctxBerlinInput + ` reps=[` + ctxWalletRep("w1") + `]`,
		}, g.calls("quotes", "localQuote", "address"))
		assert.Equal(t, []string{
			`addresses=[` + ctxBerlinInput + `,` + ctxParisInput + `] reps=[` + ctxWalletRep("w1") + `]`,
		}, g.calls("quotes", "deliveryQuotes", "addresses"))
	})

	t.Run("a deferred consumer and a list sibling read the cross-subgraph lat", func(t *testing.T) {
		g := newCtxProjectionGateway(t, true, ctxProjectedBindings(),
			ctxProjectedEmployee("e1", "w1", ctxBerlin("10115"), []any{ctxBerlin("10115"), ctxParis("75001")}),
		)
		payloads := g.executeDefer(`
			query ProjectedQuotes {
				staff: employees {
					... @defer {
						wallet { localQuote deliveryQuotes }
					}
				}
			}`)
		joined := strings.Join(payloads, "\n")
		assert.Contains(t, joined, ctxCompact(ctxBerlinInput))
		assert.Contains(t, joined, ctxCompact("["+ctxBerlinInput+","+ctxParisInput+"]"))
		assert.Equal(t, []string{
			`address=` + ctxBerlinInput + ` reps=[` + ctxWalletRep("w1") + `]`,
		}, g.calls("quotes", "localQuote", "address"))
		assert.Equal(t, []string{
			`addresses=[` + ctxBerlinInput + `,` + ctxParisInput + `] reps=[` + ctxWalletRep("w1") + `]`,
		}, g.calls("quotes", "deliveryQuotes", "addresses"))
	})
}

func TestContextExtensionProjectionShapes(t *testing.T) {
	t.Run("valid nulls, empty lists and list order are kept", func(t *testing.T) {
		g := newCtxProjectionGateway(t, false, ctxProjectedBindings(),
			ctxProjectedEmployee("e1", "w1", nil, []any{}),
			ctxProjectedEmployee("e2", "w2", ctxAddress("Berlin", "10115", nil), []any{ctxParis("75001"), ctxBerlin("10115")}),
			ctxProjectedEmployee("e3", "w3", ctxParis("75002"), nil),
		)
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					wallet { localQuote deliveryQuotes }
				}
			}`)
		assert.Equal(t, "null", ctxQuoteOf(t, out, 0, "localQuote"))
		assert.Equal(t, "[]", ctxQuoteOf(t, out, 0, "deliveryQuotes"))
		assert.Equal(t, `{"city":"Berlin","geo":null}`, ctxQuoteOf(t, out, 1, "localQuote"))
		assert.Equal(t, "["+ctxParisInput+","+ctxBerlinInput+"]", ctxQuoteOf(t, out, 1, "deliveryQuotes"))
		assert.Equal(t, "null", ctxQuoteOf(t, out, 2, "deliveryQuotes"))

		assert.Equal(t, []string{
			`address=null reps=[` + ctxWalletRep("w1") + `]`,
			`address={"city":"Berlin","geo":null} reps=[` + ctxWalletRep("w2") + `]`,
			`address=` + ctxParisInput + ` reps=[` + ctxWalletRep("w3") + `]`,
		}, g.calls("quotes", "localQuote", "address"))
		assert.Equal(t, []string{
			`addresses=[] reps=[` + ctxWalletRep("w1") + `]`,
			`addresses=[` + ctxParisInput + `,` + ctxBerlinInput + `] reps=[` + ctxWalletRep("w2") + `]`,
			`addresses=null reps=[` + ctxWalletRep("w3") + `]`,
		}, g.calls("quotes", "deliveryQuotes", "addresses"))
	})

	t.Run("equal projections group despite other response field order and unselected values", func(t *testing.T) {
		employees := ctxProjectionEmployeesSubgraph(false,
			ctxProjectedEmployee("e1", "w1", ctxBerlin("10115"), nil),
			ctxProjectedEmployee("e2", "w2", ctxBerlin("10117"), nil),
			ctxProjectedEmployee("e3", "w3", ctxParis("75001"), nil),
		)
		respond := employees.respond
		employees.respond = func(t *testing.T, request ctxRequest) string {
			return ctxReverseSecondElement(t, respond(t, request))
		}
		g := newCtxGateway(t, ctxProjectionDefinition, employees,
			ctxProjectionQuotesSubgraph(ctxLocalBinding(ctxLocalSelection)))
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					address { postalCode }
					wallet { localQuote }
				}
			}`)
		assert.Equal(t, ctxBerlinInput, ctxQuoteOf(t, out, 1, "localQuote"))
		assert.Equal(t, []string{
			`address=` + ctxBerlinInput + ` reps=[` + ctxWalletRep("w1") + `,` + ctxWalletRep("w2") + `]`,
			`address=` + ctxParisInput + ` reps=[` + ctxWalletRep("w3") + `]`,
		}, g.calls("quotes", "localQuote", "address"))
	})
}

func TestContextExtensionProjectionErrors(t *testing.T) {
	t.Run("an error on a field that nulls its object skips only that consumer", func(t *testing.T) {
		broken := ctxAddress("", "10115", ctxGeoValue(52.5, 13.4))
		broken["city"] = ctxFieldError("city failed")
		g := newCtxProjectionGateway(t, false, ctxProjectedBindings(),
			ctxProjectedEmployee("e1", "w1", broken, []any{ctxBerlin("10115")}),
			ctxProjectedEmployee("e2", "w2", ctxParis("75001"), []any{ctxParis("75001")}),
		)
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					wallet { localQuote deliveryQuotes }
				}
			}`)
		assert.Nil(t, ctxQuoteOf(t, out, 0, "localQuote"))
		assert.Equal(t, "["+ctxBerlinInput+"]", ctxQuoteOf(t, out, 0, "deliveryQuotes"))
		assert.Equal(t, ctxParisInput, ctxQuoteOf(t, out, 1, "localQuote"))
		assert.Equal(t, []string{
			`address=` + ctxParisInput + ` reps=[` + ctxWalletRep("w2") + `]`,
		}, g.calls("quotes", "localQuote", "address"))
	})

	t.Run("an error on a nested field skips only that consumer", func(t *testing.T) {
		broken := ctxAddress("Berlin", "10115", ctxObject{"__typename": "Geo", "lat": ctxFieldError("lat failed"), "lng": 13.4})
		g := newCtxProjectionGateway(t, false, ctxProjectedBindings(),
			ctxProjectedEmployee("e1", "w1", broken, nil),
			ctxProjectedEmployee("e2", "w2", ctxParis("75001"), nil),
		)
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					wallet { localQuote }
				}
			}`)
		assert.Nil(t, ctxQuoteOf(t, out, 0, "localQuote"))
		assert.Equal(t, ctxParisInput, ctxQuoteOf(t, out, 1, "localQuote"))
		assert.Equal(t, []string{
			`address=` + ctxParisInput + ` reps=[` + ctxWalletRep("w2") + `]`,
		}, g.calls("quotes", "localQuote", "address"))
	})

	t.Run("an error in one list element skips only the list consumer", func(t *testing.T) {
		broken := ctxAddress("", "75001", ctxGeoValue(48.9, 2.3))
		broken["city"] = ctxFieldError("city failed")
		g := newCtxProjectionGateway(t, false, ctxProjectedBindings(),
			ctxProjectedEmployee("e1", "w1", ctxBerlin("10115"), []any{ctxBerlin("10115"), broken}),
			ctxProjectedEmployee("e2", "w2", ctxParis("75002"), []any{ctxParis("75002")}),
		)
		out := g.execute(`
			query ProjectedQuotes {
				staff: employees {
					wallet { localQuote deliveryQuotes }
				}
			}`)
		assert.Equal(t, ctxBerlinInput, ctxQuoteOf(t, out, 0, "localQuote"))
		assert.Nil(t, ctxQuoteOf(t, out, 0, "deliveryQuotes"))
		assert.Equal(t, "["+ctxParisInput+"]", ctxQuoteOf(t, out, 1, "deliveryQuotes"))
		assert.Equal(t, []string{
			`addresses=[` + ctxParisInput + `] reps=[` + ctxWalletRep("w2") + `]`,
		}, g.calls("quotes", "deliveryQuotes", "addresses"))
		assert.Len(t, g.calls("quotes", "localQuote", "address"), 2)
	})
}

func TestContextExtensionProjectionConfiguration(t *testing.T) {
	const sources = `
		type Address { city: String! geo: Geo postalCode: String }
		type Geo { lat: Float! lng: Float! }`

	for _, tc := range []struct {
		name         string
		employee     string
		inputs       string
		field        string
		argument     string
		argumentType string
		selection    string
		wantError    string
	}{
		{
			name:         "an unknown input field is rejected",
			employee:     ``,
			field:        "localQuote",
			argument:     "address",
			argumentType: "AddressInput",
			selection:    "{ address { city postalCode } }",
			wantError:    "postalCode",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := tc.inputs
			if inputs == "" {
				inputs = `input AddressInput { city: String! geo: GeoInput }
					input GeoInput { lat: Float! lng: Float! }`
			}
			sdl := sources + tc.employee + inputs + `
				type Wallet @key(fields: "id") {
					id: ID!
					` + tc.field + `(` + tc.argument + `: ` + tc.argumentType + `): String
				}`
			subgraph := ctxSubgraph{
				name: "quotes",
				sdl:  sdl,
				rootNodes: []plan.TypeField{
					{TypeName: "Wallet", FieldNames: []string{"id", tc.field}},
				},
				keys:      plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}},
				providers: []plan.ContextProvider{ctxStaffProvider()},
				arguments: []plan.ContextArgument{{
					ContextName: "staff", TypeName: "Wallet", FieldName: tc.field, ArgumentName: tc.argument, ContextSelection: tc.selection,
				}},
			}
			g := newCtxGateway(t, ctxProjectionDefinition, subgraph)
			_, err := g.dataSources()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantError)
		})
	}

	t.Run("matching nullability is accepted", func(t *testing.T) {
		g := newCtxProjectionGateway(t, false, ctxProjectedBindings())
		_, err := g.dataSources()
		require.NoError(t, err)
	})
}

// ctxReverseSecondElement reverses the key order of every object in the second element of
// each top-level list of a response, so that equal values arrive in another field order.
func ctxReverseSecondElement(t *testing.T, response string) string {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(response))
	decoder.UseNumber()
	root, ok := ctxParseOrdered(t, decoder).(*ctxOrderedObject)
	require.True(t, ok)
	for i, key := range root.keys {
		if key != "data" {
			continue
		}
		data, ok := root.values[i].(*ctxOrderedObject)
		if !ok {
			continue
		}
		for _, value := range data.values {
			if list, ok := value.([]any); ok && len(list) > 1 {
				ctxReverseKeys(list[1])
			}
		}
	}
	var out bytes.Buffer
	ctxEmitOrdered(&out, root)
	return out.String()
}

type ctxOrderedObject struct {
	keys   []string
	values []any
}

func ctxParseOrdered(t *testing.T, decoder *json.Decoder) any {
	t.Helper()
	token, err := decoder.Token()
	require.NoError(t, err)
	delim, ok := token.(json.Delim)
	if !ok {
		return token
	}
	if delim == '{' {
		object := &ctxOrderedObject{}
		for decoder.More() {
			key, err := decoder.Token()
			require.NoError(t, err)
			object.keys = append(object.keys, key.(string))
			object.values = append(object.values, ctxParseOrdered(t, decoder))
		}
		_, err = decoder.Token()
		require.NoError(t, err)
		return object
	}
	list := []any{}
	for decoder.More() {
		list = append(list, ctxParseOrdered(t, decoder))
	}
	_, err = decoder.Token()
	require.NoError(t, err)
	return list
}

func ctxReverseKeys(value any) {
	switch v := value.(type) {
	case *ctxOrderedObject:
		for i, j := 0, len(v.keys)-1; i < j; i, j = i+1, j-1 {
			v.keys[i], v.keys[j] = v.keys[j], v.keys[i]
			v.values[i], v.values[j] = v.values[j], v.values[i]
		}
		for _, child := range v.values {
			ctxReverseKeys(child)
		}
	case []any:
		for _, child := range v {
			ctxReverseKeys(child)
		}
	}
}

func ctxEmitOrdered(out *bytes.Buffer, value any) {
	switch v := value.(type) {
	case *ctxOrderedObject:
		out.WriteByte('{')
		for i := range v.keys {
			if i > 0 {
				out.WriteByte(',')
			}
			key, _ := json.Marshal(v.keys[i])
			out.Write(key)
			out.WriteByte(':')
			ctxEmitOrdered(out, v.values[i])
		}
		out.WriteByte('}')
	case []any:
		out.WriteByte('[')
		for i := range v {
			if i > 0 {
				out.WriteByte(',')
			}
			ctxEmitOrdered(out, v[i])
		}
		out.WriteByte(']')
	default:
		encoded, _ := json.Marshal(v)
		out.Write(encoded)
	}
}
