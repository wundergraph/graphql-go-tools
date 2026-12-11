package resolve

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
)

const (
	ctxHandBuiltRootInput   = `{"method":"POST","url":"http://employees","body":{"query":"{employees {id tier wallet {__typename id}}}"}}`
	ctxHandBuiltWalletQuery = `query($representations: [_Any!]!){_entities(representations: $representations){... on Wallet {__typename offers {__typename id}}}}`
	ctxHandBuiltQuoteQuery  = `query($representations: [_Any!]!, $tier: String){_entities(representations: $representations){... on Offer {__typename quote(tier: $tier)}}}`
)

// ctxHandBuiltUpstream answers by exact input and records every request it receives.
type ctxHandBuiltUpstream struct {
	mu        sync.Mutex
	responses map[string]string
	inputs    []string
}

func (u *ctxHandBuiltUpstream) dataSource(ctrl *gomock.Controller) *MockDataSource {
	service := NewMockDataSource(ctrl)
	service.EXPECT().
		Load(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ http.Header, input []byte) ([]byte, error) {
			u.mu.Lock()
			defer u.mu.Unlock()
			u.inputs = append(u.inputs, string(input))
			response, ok := u.responses[string(input)]
			if !ok {
				return []byte(`{"data":null,"errors":[{"message":"unexpected request"}]}`), nil
			}
			return []byte(response), nil
		}).AnyTimes()
	return service
}

func (u *ctxHandBuiltUpstream) received() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := slices.Clone(u.inputs)
	slices.Sort(out)
	return out
}

func ctxHandBuiltRepresentation(typeName string) InputTemplate {
	return InputTemplate{
		Segments: []TemplateSegment{
			{
				SegmentType:  VariableSegmentType,
				VariableKind: ResolvableObjectVariableKind,
				Renderer: NewGraphQLVariableResolveRenderer(&Object{
					Fields: []*Field{
						{
							Name:        []byte("__typename"),
							Value:       &String{Path: []string{"__typename"}},
							OnTypeNames: [][]byte{[]byte(typeName)},
						},
						{
							Name:        []byte("id"),
							Value:       &String{Path: []string{"id"}},
							OnTypeNames: [][]byte{[]byte(typeName)},
						},
					},
				}),
			},
		},
	}
}

func ctxHandBuiltStatic(data string) InputTemplate {
	return InputTemplate{Segments: []TemplateSegment{{Data: []byte(data), SegmentType: StaticSegmentType}}}
}

// ctxHandBuiltPlan is the plan of `{ employees { id wallet { offers { id quote } } } }` as a
// caller writes it without the planner: Wallet is an entity of the wallets subgraph and
// Offer.quote takes its tier from the Employee. With deferQuote the quote fetch is a defer group.
func ctxHandBuiltPlan(rootDS, walletDS, quoteDS DataSource, deferQuote bool) (*GraphQLResponse, *GraphQLDeferResponse) {
	tier := ContextBinding{
		Variable: "tier",
		Sources:  []ContextSource{{Depth: 1, Selection: []ContextSelection{{Field: "tier"}}}},
	}
	root := SingleWithPath(&SingleFetch{
		InputTemplate: ctxHandBuiltStatic(ctxHandBuiltRootInput),
		FetchConfiguration: FetchConfiguration{
			DataSource: rootDS,
			PostProcessing: PostProcessingConfiguration{
				SelectResponseDataPath:   []string{"data"},
				SelectResponseErrorsPath: []string{"errors"},
			},
		},
		Info: &FetchInfo{DataSourceID: "employees", DataSourceName: "employees", OperationType: ast.OperationTypeQuery},
	}, "query")
	wallet := SingleWithPath(&BatchEntityFetch{
		FetchDependencies: FetchDependencies{FetchID: 1, DependsOnFetchIDs: []int{0}},
		Input: BatchInput{
			Header:               ctxHandBuiltStatic(`{"method":"POST","url":"http://wallets","body":{"query":"` + ctxHandBuiltWalletQuery + `","variables":{"representations":[`),
			Items:                []InputTemplate{ctxHandBuiltRepresentation("Wallet")},
			Separator:            ctxHandBuiltStatic(`,`),
			Footer:               ctxHandBuiltStatic(`]}}}`),
			SkipNullItems:        true,
			SkipEmptyObjectItems: true,
			SkipErrItems:         true,
		},
		DataSource:     walletDS,
		PostProcessing: PostProcessingConfiguration{SelectResponseDataPath: []string{"data", "_entities"}},
		Info:           &FetchInfo{DataSourceID: "wallets", DataSourceName: "wallets", OperationType: ast.OperationTypeQuery},
	}, "employees.@.wallet", ArrayPath("employees"), ObjectPath("wallet"))
	quote := SingleWithPath(&BatchEntityFetch{
		FetchDependencies: FetchDependencies{FetchID: 2, DependsOnFetchIDs: []int{0, 1}},
		Input: BatchInput{
			Header: InputTemplate{Segments: []TemplateSegment{
				{
					Data:        []byte(`{"method":"POST","url":"http://quotes","body":{"query":"` + ctxHandBuiltQuoteQuery + `","variables":{"tier":`),
					SegmentType: StaticSegmentType,
				},
				tier.TemplateSegment(),
				{Data: []byte(`,"representations":[`), SegmentType: StaticSegmentType},
			}},
			Items:                []InputTemplate{ctxHandBuiltRepresentation("Offer")},
			Separator:            ctxHandBuiltStatic(`,`),
			Footer:               ctxHandBuiltStatic(`]}}}`),
			SkipNullItems:        true,
			SkipEmptyObjectItems: true,
			SkipErrItems:         true,
		},
		DataSource:     quoteDS,
		PostProcessing: PostProcessingConfiguration{SelectResponseDataPath: []string{"data", "_entities"}},
		Info:           &FetchInfo{DataSourceID: "quotes", DataSourceName: "quotes", OperationType: ast.OperationTypeQuery},
	}, "employees.@.wallet.offers.@", ArrayPath("employees"), ObjectPath("wallet"), ArrayPath("offers"))

	quoteField := &Field{Name: []byte("quote"), Value: &String{Path: []string{"quote"}, Nullable: true}}
	if deferQuote {
		quoteField.Defer = &DeferField{DeferID: 1}
	}
	data := &Object{
		Fields: []*Field{
			{
				Name: []byte("employees"),
				Value: &Array{
					Path: []string{"employees"},
					Item: &Object{
						Fields: []*Field{
							{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
							{
								Name: []byte("wallet"),
								Value: &Object{
									Path: []string{"wallet"},
									Fields: []*Field{
										{
											Name: []byte("offers"),
											Value: &Array{
												Path: []string{"offers"},
												Item: &Object{
													Fields: []*Field{
														{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
														quoteField,
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	info := &GraphQLResponseInfo{OperationType: ast.OperationTypeQuery}
	if !deferQuote {
		return &GraphQLResponse{Info: info, Fetches: Sequence(root, wallet, quote), Data: data}, nil
	}
	group := &DeferFetchGroup{DeferID: 1, Fetches: quote}
	return nil, &GraphQLDeferResponse{
		Response:         &GraphQLResponse{Info: info, Fetches: Sequence(root, wallet), Data: data},
		Defers:           []*DeferFetchGroup{group},
		DeferDescriptors: map[int]DeferDescriptor{1: {ID: 1, Path: []string{"employees", "0", "wallet", "offers", "0"}}},
		DeferTree:        DeferSingle(group),
	}
}

func ctxHandBuiltQuoteInput(tier string) string {
	return `{"method":"POST","url":"http://quotes","body":{"query":"` + ctxHandBuiltQuoteQuery + `","variables":{"tier":"` + tier + `","representations":[{"__typename":"Offer","id":"7"}]}}}`
}

type ctxHandBuiltScenario struct {
	rootResponse string
	quotes       map[string]string
	wantQuotes   []string
}

// ctxHandBuiltRun resolves the plan through one entry point and returns the client output.
type ctxHandBuiltRun func(t *testing.T, r *Resolver, scenario ctxHandBuiltScenario) (output string, quotes []string)

func ctxHandBuiltUpstreams(t *testing.T, scenario ctxHandBuiltScenario) (root, wallet, quote *ctxHandBuiltUpstream, ctrl *gomock.Controller) {
	t.Helper()
	ctrl = gomock.NewController(t)
	root = &ctxHandBuiltUpstream{responses: map[string]string{ctxHandBuiltRootInput: compactJSONForAssert(t, scenario.rootResponse)}}
	walletInput := `{"method":"POST","url":"http://wallets","body":{"query":"` + ctxHandBuiltWalletQuery + `","variables":{"representations":[{"__typename":"Wallet","id":"1"}]}}}`
	wallet = &ctxHandBuiltUpstream{responses: map[string]string{
		walletInput: `{"data":{"_entities":[{"__typename":"Wallet","offers":[{"__typename":"Offer","id":"7"}]}]}}`,
	}}
	quote = &ctxHandBuiltUpstream{responses: scenario.quotes}
	return root, wallet, quote, ctrl
}

func ctxHandBuiltResolveGraphQLResponse(t *testing.T, r *Resolver, scenario ctxHandBuiltScenario) (string, []string) {
	root, wallet, quote, ctrl := ctxHandBuiltUpstreams(t, scenario)
	response, _ := ctxHandBuiltPlan(root.dataSource(ctrl), wallet.dataSource(ctrl), quote.dataSource(ctrl), false)
	buf := &bytes.Buffer{}
	_, err := r.ResolveGraphQLResponse(NewContext(t.Context()), response, nil, buf)
	require.NoError(t, err)
	return buf.String(), quote.received()
}

func ctxHandBuiltArenaResolveGraphQLResponse(t *testing.T, r *Resolver, scenario ctxHandBuiltScenario) (string, []string) {
	root, wallet, quote, ctrl := ctxHandBuiltUpstreams(t, scenario)
	response, _ := ctxHandBuiltPlan(root.dataSource(ctrl), wallet.dataSource(ctrl), quote.dataSource(ctrl), false)
	buf := &bytes.Buffer{}
	_, err := r.ArenaResolveGraphQLResponse(NewContext(t.Context()), response, buf)
	require.NoError(t, err)
	return buf.String(), quote.received()
}

func ctxHandBuiltResolveGraphQLDeferResponse(t *testing.T, r *Resolver, scenario ctxHandBuiltScenario) (string, []string) {
	root, wallet, quote, ctrl := ctxHandBuiltUpstreams(t, scenario)
	_, response := ctxHandBuiltPlan(root.dataSource(ctrl), wallet.dataSource(ctrl), quote.dataSource(ctrl), true)
	writer := &testDeferWriter{}
	_, err := r.ResolveGraphQLDeferResponse(NewContext(t.Context()), response, writer)
	require.NoError(t, err)
	out := ""
	for _, payload := range writer.payloads {
		out += payload + "\n"
	}
	return out, quote.received()
}

func TestContextHandBuilt(t *testing.T) {
	entryPoints := []struct {
		name string
		run  ctxHandBuiltRun
	}{
		{name: "ResolveGraphQLResponse", run: ctxHandBuiltResolveGraphQLResponse},
		{name: "ArenaResolveGraphQLResponse", run: ctxHandBuiltArenaResolveGraphQLResponse},
		{name: "ResolveGraphQLDeferResponse", run: ctxHandBuiltResolveGraphQLDeferResponse},
	}

	healthy := ctxHandBuiltScenario{
		rootResponse: `
			{"data":{"employees":[
				{"id":"e1","tier":"FREE","wallet":{"__typename":"Wallet","id":"1"}},
				{"id":"e2","tier":"PRO","wallet":{"__typename":"Wallet","id":"1"}}
			]}}`,
		quotes: map[string]string{
			ctxHandBuiltQuoteInput("FREE"): `{"data":{"_entities":[{"__typename":"Offer","quote":"FREE-7"}]}}`,
			ctxHandBuiltQuoteInput("PRO"):  `{"data":{"_entities":[{"__typename":"Offer","quote":"PRO-7"}]}}`,
		},
	}
	failedFree := ctxHandBuiltScenario{
		rootResponse: `
			{"data":{"employees":[
				{"id":"e1","tier":null,"wallet":{"__typename":"Wallet","id":"1"}},
				{"id":"e2","tier":"PRO","wallet":{"__typename":"Wallet","id":"1"}}
			]},"errors":[{"message":"tier unavailable","path":["employees",0,"tier"]}]}`,
		quotes: healthy.quotes,
	}

	const rootErrors = `{"message":"Failed to fetch from Subgraph 'employees' at Path 'query'.","extensions":{"errors":[{"message":"tier unavailable","path":["employees",0,"tier"]}]}}`
	const deferPending = `"pending":[{"id":"1","path":["employees","0","wallet","offers","0"]}],"hasNext":true}` + "\n"
	const deferNoQuotes = `"data":{"employees":[{"id":"e1","wallet":{"offers":[{"id":"7"}]}},{"id":"e2","wallet":{"offers":[{"id":"7"}]}}]},`
	const deferDone = `],"completed":[{"id":"1"}],"hasNext":false}` + "\n"
	wantHealthy := map[string]string{
		"ResolveGraphQLResponse":      `{"data":{"employees":[{"id":"e1","wallet":{"offers":[{"id":"7","quote":"FREE-7"}]}},{"id":"e2","wallet":{"offers":[{"id":"7","quote":"PRO-7"}]}}]}}`,
		"ArenaResolveGraphQLResponse": `{"data":{"employees":[{"id":"e1","wallet":{"offers":[{"id":"7","quote":"FREE-7"}]}},{"id":"e2","wallet":{"offers":[{"id":"7","quote":"PRO-7"}]}}]}}`,
		"ResolveGraphQLDeferResponse": `{` + deferNoQuotes + deferPending +
			`{"incremental":[{"data":{"quote":"FREE-7"},"id":"1","subPath":[0,"wallet","offers",0]},{"data":{"quote":"PRO-7"},"id":"1","subPath":[1,"wallet","offers",0]}` + deferDone,
	}
	wantFailed := map[string]string{
		"ResolveGraphQLResponse":      `{"errors":[` + rootErrors + `],"data":{"employees":[{"id":"e1","wallet":{"offers":[{"id":"7","quote":null}]}},{"id":"e2","wallet":{"offers":[{"id":"7","quote":"PRO-7"}]}}]}}`,
		"ArenaResolveGraphQLResponse": `{"errors":[` + rootErrors + `],"data":{"employees":[{"id":"e1","wallet":{"offers":[{"id":"7","quote":null}]}},{"id":"e2","wallet":{"offers":[{"id":"7","quote":"PRO-7"}]}}]}}`,
		"ResolveGraphQLDeferResponse": `{"errors":[` + rootErrors + `],` + deferNoQuotes + deferPending +
			`{"incremental":[{"data":{"quote":null},"id":"1","subPath":[0,"wallet","offers",0]},{"data":{"quote":"PRO-7"},"id":"1","subPath":[1,"wallet","offers",0]}` + deferDone,
	}

	for _, entry := range entryPoints {
		t.Run(entry.name, func(t *testing.T) {
			t.Run("shared wallet keeps each position's context value", func(t *testing.T) {
				output, quotes := entry.run(t, newResolver(t.Context()), healthy)
				assert.Equal(t, wantHealthy[entry.name], output)
				assert.Equal(t, []string{ctxHandBuiltQuoteInput("FREE"), ctxHandBuiltQuoteInput("PRO")}, quotes)
			})

			t.Run("a failed tier source skips only its own position", func(t *testing.T) {
				output, quotes := entry.run(t, newResolver(t.Context()), failedFree)
				assert.Equal(t, wantFailed[entry.name], output)
				assert.Equal(t, []string{ctxHandBuiltQuoteInput("PRO")}, quotes)
			})
		})
	}
}
