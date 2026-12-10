package resolve

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Probes for ROUTER-974: the open items of the handoff doc (P01-P06)
// and the bugs that tools/explore.mjs of the defer corpus found (P07-P10).
// Each probe expects the correct behavior, so a failing probe is an open bug.
// C1-C3 are controls with healthy data; they pass.
// A failing probe means the item is still open.
// Each frame is logged, so a run with -v shows the real output.

func runLegacyProbe(t *testing.T, r *Resolver, ctx *Context, response *GraphQLDeferResponse) []string {
	t.Helper()
	w := &testDeferWriter{}
	_, err := r.ResolveGraphQLDeferResponse(ctx, response, w)
	require.NoError(t, err)
	for i, p := range w.payloads {
		t.Logf("frame %d: %s", i, p)
	}
	return w.payloads
}

func errorGroup(subgraphJSON string) *DeferFetchGroup {
	return &DeferFetchGroup{
		DeferID: 1,
		Fetches: Single(&SingleFetch{
			FetchConfiguration: FetchConfiguration{
				DataSource: FakeDataSource(subgraphJSON),
				PostProcessing: PostProcessingConfiguration{
					SelectResponseDataPath:   []string{"data"},
					SelectResponseErrorsPath: []string{"errors"},
				},
			},
		}),
	}
}

// legacyItems returns every incremental item of a legacy stream as compact JSON, sorted,
// so that a probe does not depend on how items are grouped into frames.
// It also checks that only the last frame has hasNext:false.
func legacyItems(t *testing.T, payloads []string) []string {
	t.Helper()
	var items []string
	for i, p := range payloads {
		var frame struct {
			HasNext     bool              `json:"hasNext"`
			Incremental []json.RawMessage `json:"incremental"`
		}
		require.NoError(t, json.Unmarshal([]byte(p), &frame))
		require.Equal(t, i < len(payloads)-1, frame.HasNext, "frame %d: %s", i, p)
		if i == 0 {
			continue
		}
		for _, it := range frame.Incremental {
			items = append(items, string(it))
		}
	}
	slices.Sort(items)
	return items
}

func sortedCompact(t *testing.T, items ...string) []string {
	t.Helper()
	out := compactFrames(t, items...)
	slices.Sort(out)
	return out
}

func TestReview974Gaps(t *testing.T) {
	t.Parallel()

	// Control: same setup as the probe below, but both items are healthy.
	t.Run("C1 control: two healthy items", func(t *testing.T) {
		t.Parallel()
		response := itemsDeferResponse(`{"items":[{"id":"1","name":"A"},{"id":"2","name":"B"}]}`, simpleGroup(1, `{}`), true, false)
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), response)
		assert.Equal(t, compactFrames(t,
			`{"data":{"items":[{"id":"1"},{"id":"2"}]},"hasNext":true}`,
			`{"incremental":[
				{"data":{"name":"A"},"path":["items",0],"label":"d"},
				{"data":{"name":"B"},"path":["items",1],"label":"d"}
			],"hasNext":false}`,
		), got)
	})

	// Doc: "The required correction preserves the second item's deferred data."
	t.Run("P01 per-item: one failed item keeps the healthy item", func(t *testing.T) {
		t.Parallel()
		response := itemsDeferResponse(`{"items":[{"id":"1"},{"id":"2","name":"B"}]}`, simpleGroup(1, `{}`), true, false)
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), response)
		assert.Equal(t, compactFrames(t,
			`{"data":{"items":[{"id":"1"},{"id":"2"}]},"hasNext":true}`,
			`{"incremental":[
				{"data":null,"path":["items",0],"label":"d","errors":[
					{"message":"Cannot return null for non-nullable field 'Query.items.name'.","path":["items",0,"name"]}
				]},
				{"data":{"name":"B"},"path":["items",1],"label":"d"}
			],"hasNext":false}`,
		), got)
	})

	// Doc: "the first failed item receives all group errors".
	// Contract: "each item errors under its own path".
	t.Run("P06 errors: two failed items each get their own error", func(t *testing.T) {
		t.Parallel()
		response := itemsDeferResponse(`{"items":[{"id":"1"},{"id":"2"},{"id":"3","name":"C"}]}`, simpleGroup(1, `{}`), true, false)
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), response)
		assert.Equal(t, compactFrames(t,
			`{"data":{"items":[{"id":"1"},{"id":"2"},{"id":"3"}]},"hasNext":true}`,
			`{"incremental":[
				{"data":null,"path":["items",0],"label":"d","errors":[
					{"message":"Cannot return null for non-nullable field 'Query.items.name'.","path":["items",0,"name"]}
				]},
				{"data":null,"path":["items",1],"label":"d","errors":[
					{"message":"Cannot return null for non-nullable field 'Query.items.name'.","path":["items",1,"name"]}
				]},
				{"data":{"name":"C"},"path":["items",2],"label":"d"}
			],"hasNext":false}`,
		), got)
	})

	// Control: one item, one group error without a path. The error goes on the item.
	t.Run("C2 control: group error on a single item", func(t *testing.T) {
		t.Parallel()
		group := errorGroup(`{"data":{},"errors":[{"message":"partial failure"}]}`)
		response := itemsDeferResponse(`{"items":[{"id":"1","name":"A"}]}`, group, true, true)
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), response)
		assert.Equal(t, compactFrames(t,
			`{"data":{"items":[{"id":"1"}]},"hasNext":true}`,
			`{"incremental":[
				{"data":{"name":"A"},"path":["items",0],"label":"d","errors":[
					{"message":"Failed to fetch from Subgraph.","extensions":{"errors":[{"message":"partial failure"}]}}
				]}
			],"hasNext":false}`,
		), got)
	})

	// Doc: "An error without a path belongs to the first item."
	t.Run("P02 errors: group error without a path goes on the first item only", func(t *testing.T) {
		t.Parallel()
		group := errorGroup(`{"data":{},"errors":[{"message":"partial failure"}]}`)
		response := itemsDeferResponse(`{"items":[{"id":"1","name":"A"},{"id":"2","name":"B"},{"id":"3","name":"C"}]}`, group, true, true)
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), response)
		assert.Equal(t, compactFrames(t,
			`{"data":{"items":[{"id":"1"},{"id":"2"},{"id":"3"}]},"hasNext":true}`,
			`{"incremental":[
				{"data":{"name":"A"},"path":["items",0],"label":"d","errors":[
					{"message":"Failed to fetch from Subgraph.","extensions":{"errors":[{"message":"partial failure"}]}}
				]},
				{"data":{"name":"B"},"path":["items",1],"label":"d"},
				{"data":{"name":"C"},"path":["items",2],"label":"d"}
			],"hasNext":false}`,
		), got)
	})

	// Doc: "The required contract gives each item errors under its own path."
	t.Run("P03 errors: an error with a path goes on its own item only", func(t *testing.T) {
		t.Parallel()
		r := New(t.Context(), ResolverOptions{
			MaxConcurrency:               1024,
			PropagateSubgraphErrors:      true,
			SubgraphErrorPropagationMode: SubgraphErrorPropagationModePassThrough,
			AsyncErrorWriter:             &TestErrorWriter{},
		})
		group := errorGroup(`{"data":{},"errors":[{"message":"bad B","path":["items",1,"name"]}]}`)
		response := itemsDeferResponse(`{"items":[{"id":"1","name":"A"},{"id":"2","name":null}]}`, group, true, true)
		got := runLegacyProbe(t, r, newLegacyDeferContext(), response)
		assert.Equal(t, compactFrames(t,
			`{"data":{"items":[{"id":"1"},{"id":"2"}]},"hasNext":true}`,
			`{"incremental":[
				{"data":{"name":"A"},"path":["items",0],"label":"d"},
				{"data":{"name":null},"path":["items",1],"label":"d","errors":[
					{"message":"bad B","path":["items",1,"name"]}
				]}
			],"hasNext":false}`,
		), got)
	})

	// Doc: decision open. This probe expects the alternative from the doc:
	// "writes those nullable fields as null and preserves the parent object".
	t.Run("P04 open decision: hard fetch error on nullable fields in a list", func(t *testing.T) {
		t.Parallel()
		group := &DeferFetchGroup{
			DeferID: 1,
			Fetches: Single(&SingleFetch{
				FetchConfiguration: FetchConfiguration{DataSource: FakeDataSource(`{}`)},
				Info:               &FetchInfo{DataSourceID: "ds", DataSourceName: "ds"},
			}),
		}
		response := itemsDeferResponse(`{"items":[{"id":"1"},{"id":"2"}]}`, group, true, true)
		ctx := newLegacyDeferContext()
		ctx.RateLimitOptions = RateLimitOptions{Enable: true}
		ctx.SetRateLimiter(&deferTestRateLimiter{errOnDataSourceID: "ds"})
		got := runLegacyProbe(t, newResolver(t.Context()), ctx, response)
		assert.Equal(t, compactFrames(t,
			`{"data":{"items":[{"id":"1"},{"id":"2"}]},"hasNext":true}`,
			`{"incremental":[
				{"data":{"name":null},"path":["items",0],"label":"d","errors":[{"message":"rate limiter hard error on ds"}]},
				{"data":{"name":null},"path":["items",1],"label":"d"}
			],"hasNext":false}`,
		), got)
	})

	// Not in the doc. A failed fragment with no anchor gets no item, so its errors are dropped.
	// v0.2 reports them in "completed". This probe expects the errors to reach the client.
	t.Run("P05 no anchor: hard fetch error in an empty list keeps its errors", func(t *testing.T) {
		t.Parallel()
		group := &DeferFetchGroup{
			DeferID: 1,
			Fetches: Single(&SingleFetch{
				FetchConfiguration: FetchConfiguration{DataSource: FakeDataSource(`{}`)},
				Info:               &FetchInfo{DataSourceID: "ds", DataSourceName: "ds"},
			}),
		}
		for _, format := range []DeferResponseFormat{DeferResponseFormatV02, DeferResponseFormatLegacy} {
			response := itemsDeferResponse(`{"items":[]}`, group, true, true)
			ctx := newLegacyDeferContext()
			ctx.ExecutionOptions.DeferResponseFormat = format
			ctx.RateLimitOptions = RateLimitOptions{Enable: true}
			ctx.SetRateLimiter(&deferTestRateLimiter{errOnDataSourceID: "ds"})
			got := runLegacyProbe(t, newResolver(t.Context()), ctx, response)
			require.Len(t, got, 2)
			assert.Contains(t, got[1], "rate limiter hard error on ds", "format %d", format)
		}
	})

	// Explore: { matrix { id ... @defer { name } } } sends no deferred data at all.
	t.Run("P07 nested list: every item of the inner lists gets its deferred data", func(t *testing.T) {
		t.Parallel()
		response := &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{1: {ID: 1, Path: []string{"matrix"}}},
			DeferTree:        DeferSingle(simpleGroup(1, `{}`)),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(`{"matrix":[[{"id":"1","name":"N1"},{"id":"2","name":"N2"}],[{"id":"3","name":"N3"}]]}`),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name: []byte("matrix"),
					Value: &Array{Path: []string{"matrix"}, Nullable: true, Item: &Array{Nullable: true, Item: &Object{
						Nullable: true,
						Fields: []*Field{
							{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
							deferredField("name", 1, &String{Path: []string{"name"}, Nullable: true}, nil),
						},
					}}},
				}}},
			},
		}
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), response)
		assert.Equal(t, sortedCompact(t,
			`{"data":{"name":"N1"},"path":["matrix",0,0]}`,
			`{"data":{"name":"N2"},"path":["matrix",0,1]}`,
			`{"data":{"name":"N3"},"path":["matrix",1,0]}`,
		), legacyItems(t, got))
	})

	// siblingsResponse builds { <field> { id ... @defer(label: "a") { rating } ... @defer(label: "b") { score } } }
	// with nullable rating and non-null score.
	siblingsResponse := func(field string, list bool, initialJSON string) *GraphQLDeferResponse {
		item := &Object{
			Nullable: true,
			Fields: []*Field{
				{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
				deferredField("rating", 1, &Integer{Path: []string{"rating"}, Nullable: true}, nil),
				deferredField("score", 2, &Integer{Path: []string{"score"}}, nil),
			},
		}
		var value Node = item
		if list {
			value = &Array{Path: []string{field}, Nullable: true, Item: item}
		} else {
			item.Path = []string{field}
		}
		return &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Label: "a", Path: []string{field}},
				2: {ID: 2, Label: "b", Path: []string{field}},
			},
			DeferTree: DeferParallel(DeferSingle(simpleGroup(1, `{}`)), DeferSingle(simpleGroup(2, `{}`))),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(initialJSON),
				Data:    &Object{Nullable: true, Fields: []*Field{{Name: []byte(field), Value: value}}},
			},
		}
	}

	// Control: the sibling setup and legacyItems with healthy data, in a list and on one object.
	t.Run("C3 control: siblings with healthy data", func(t *testing.T) {
		t.Parallel()
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), siblingsResponse("items", true,
			`{"items":[{"id":"1","rating":1,"score":10},{"id":"2","rating":2,"score":20}]}`))
		assert.Equal(t, sortedCompact(t,
			`{"data":{"rating":1},"path":["items",0],"label":"a"}`,
			`{"data":{"rating":2},"path":["items",1],"label":"a"}`,
			`{"data":{"score":10},"path":["items",0],"label":"b"}`,
			`{"data":{"score":20},"path":["items",1],"label":"b"}`,
		), legacyItems(t, got))
		got = runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), siblingsResponse("item", false,
			`{"item":{"id":"2","rating":2,"score":20}}`))
		assert.Equal(t, sortedCompact(t,
			`{"data":{"rating":2},"path":["item"],"label":"a"}`,
			`{"data":{"score":20},"path":["item"],"label":"b"}`,
		), legacyItems(t, got))
	})

	// Explore: Apollo Client 3 ends with [{rating:1}, null, {rating:3}], without id and score.
	t.Run("P08 siblings: one failed item fails only its own item of its own fragment", func(t *testing.T) {
		t.Parallel()
		response := siblingsResponse("items", true,
			`{"items":[{"id":"1","rating":1,"score":10},{"id":"2","rating":2},{"id":"3","rating":3,"score":30}]}`)
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), response)
		assert.Equal(t, sortedCompact(t,
			`{"data":{"rating":1},"path":["items",0],"label":"a"}`,
			`{"data":{"rating":2},"path":["items",1],"label":"a"}`,
			`{"data":{"rating":3},"path":["items",2],"label":"a"}`,
			`{"data":{"score":10},"path":["items",0],"label":"b"}`,
			`{"data":null,"path":["items",1],"label":"b","errors":[
				{"message":"Cannot return null for non-nullable field 'Query.items.score'.","path":["items",1,"score"]}
			]}`,
			`{"data":{"score":30},"path":["items",2],"label":"b"}`,
		), legacyItems(t, got))
	})

	// Explore: the healthy sibling "a" was lost in 18 of 20 legacy runs, and 20 of 20 v0.2 runs.
	t.Run("P09 siblings on one object: a failed fragment never drops the healthy sibling (50 runs)", func(t *testing.T) {
		t.Parallel()
		want := sortedCompact(t,
			`{"data":{"rating":2},"path":["item"],"label":"a"}`,
			`{"data":null,"path":["item"],"label":"b","errors":[
				{"message":"Cannot return null for non-nullable field 'Query.item.score'.","path":["item","score"]}
			]}`,
		)
		wrong := 0
		for range 50 {
			w := &testDeferWriter{}
			_, err := newResolver(t.Context()).ResolveGraphQLDeferResponse(newLegacyDeferContext(),
				siblingsResponse("item", false, `{"item":{"id":"2","rating":2}}`), w)
			require.NoError(t, err)
			if got := legacyItems(t, w.payloads); !slices.Equal(want, got) {
				if wrong == 0 {
					t.Logf("first wrong answer: %v", w.payloads)
				}
				wrong++
			}
		}
		assert.Zero(t, wrong, "wrong answers out of 50")
	})

	// Explore: { item { id ... @defer { score } } } with score null sends no item and no error.
	// The references send data:null at ["item"] with the error.
	t.Run("P10 single object: a failed fragment keeps its error", func(t *testing.T) {
		t.Parallel()
		response := &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{1: {ID: 1, Path: []string{"item"}}},
			DeferTree:        DeferSingle(simpleGroup(1, `{}`)),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(`{"item":{"id":"2"}}`),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name: []byte("item"),
					Value: &Object{Path: []string{"item"}, Nullable: true, Fields: []*Field{
						{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
						deferredField("score", 1, &Integer{Path: []string{"score"}}, nil),
					}},
				}}},
			},
		}
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(), response)
		assert.Equal(t, sortedCompact(t,
			`{"data":null,"path":["item"],"errors":[
				{"message":"Cannot return null for non-nullable field 'Query.item.score'.","path":["item","score"]}
			]}`,
		), legacyItems(t, got))
	})
}
