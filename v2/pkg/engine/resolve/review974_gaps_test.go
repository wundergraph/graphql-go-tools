package resolve

import (
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// holdGroup makes the fetch of group wait until release is called.
func holdGroup(group *DeferFetchGroup) (release func()) {
	fetch := group.Fetches.Item.Fetch.(*SingleFetch)
	held := newBlockingDataSource(fetch.DataSource.(*_fakeDataSource).data)
	fetch.DataSource = held
	return held.Release
}

// releaseWriter is a testDeferWriter that calls release when the first deferred frame is written.
type releaseWriter struct {
	testDeferWriter

	release func()
}

func (w *releaseWriter) Flush(final bool) error {
	err := w.testDeferWriter.Flush(final)
	w.mu.Lock()
	written := len(w.payloads)
	w.mu.Unlock()
	if written == 2 {
		w.release()
	}
	return err
}

// countingRateLimiter is a deferTestRateLimiter that counts the fetches to errOnDataSourceID.
// The rate limiter is asked before every fetch, so this counts fetch attempts.
type countingRateLimiter struct {
	deferTestRateLimiter

	fetches atomic.Int32
}

func (l *countingRateLimiter) RateLimitPreFetch(ctx *Context, info *FetchInfo, input json.RawMessage) (*RateLimitDeny, error) {
	if info != nil && info.DataSourceID == l.errOnDataSourceID {
		l.fetches.Add(1)
	}
	return l.deferTestRateLimiter.RateLimitPreFetch(ctx, info, input)
}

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

// legacyItems returns every incremental item of a legacy stream as compact JSON, in the order of the stream,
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
	return items
}

func TestReview974Gaps(t *testing.T) {
	t.Parallel()

	// Control for P01: both items are healthy.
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

	// Doc: each failed item gets its own error, not the first failed item all of them.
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

	// Control for P02 with one item.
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

	// Doc rule, kept on purpose: an error without a path goes on the first item.
	// Apollo Router puts it on every item, each with the item path.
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

	// The deferred fetch fails with no data.
	// Each item gets {"name":null} and one error with the item path, as in Apollo Router.
	// graphql-js does the same, but with the field path.
	t.Run("P04 fetch error on nullable fields in a list: each item keeps its object and gets its error", func(t *testing.T) {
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
				{"data":{"name":null},"path":["items",0],"label":"d","errors":[{"message":"rate limiter hard error on ds","path":["items",0]}]},
				{"data":{"name":null},"path":["items",1],"label":"d","errors":[{"message":"rate limiter hard error on ds","path":["items",1]}]}
			],"hasNext":false}`,
		), got)
	})

	// A fragment in an empty list has nothing to fetch.
	// graphql-js and Apollo Router make no deferred fetch and send no error.
	// The rate limiter fails and counts every fetch to ds; legacy drops that error, so the count catches it.
	t.Run("P05 no anchor: a fragment in an empty list runs no deferred fetch", func(t *testing.T) {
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
			limiter := &countingRateLimiter{deferTestRateLimiter: deferTestRateLimiter{errOnDataSourceID: "ds"}}
			ctx.SetRateLimiter(limiter)
			got := runLegacyProbe(t, newResolver(t.Context()), ctx, response)
			require.Len(t, got, 2)
			assert.NotContains(t, got[1], `"errors"`, "format %d", format)
			assert.Zero(t, limiter.fetches.Load(), "fetches to ds, format %d", format)
		}
	})

	// As in Apollo Router: one item per inner list, with an array as data.
	// graphql-js sends one item per object.
	t.Run("P07 nested list: each inner list gets one item with the deferred data of its objects", func(t *testing.T) {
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
		assert.Equal(t, compactFrames(t,
			`{"data":[{"name":"N1"},{"name":"N2"}],"path":["matrix",0]}`,
			`{"data":[{"name":"N3"}],"path":["matrix",1]}`,
		), legacyItems(t, got))
	})

	// runSiblings runs { <field> { id ... @defer(label: "a") { rating } ... @defer(label: "b") { score } } }
	// with nullable rating and non-null score; the groups a and b run in parallel.
	// first names the defer whose frame comes first: the other fetch waits for that frame.
	// An empty first leaves the order to the scheduler.
	runSiblings := func(t *testing.T, field string, list bool, initialJSON, first string, a, b *DeferFetchGroup) []string {
		t.Helper()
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
		w := &releaseWriter{release: func() {}}
		switch first {
		case "a":
			w.release = holdGroup(b)
		case "b":
			w.release = holdGroup(a)
		}
		response := &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Label: "a", Path: []string{field}},
				2: {ID: 2, Label: "b", Path: []string{field}},
			},
			DeferTree: DeferParallel(DeferSingle(a), DeferSingle(b)),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(initialJSON),
				Data:    &Object{Nullable: true, Fields: []*Field{{Name: []byte(field), Value: value}}},
			},
		}
		_, err := newResolver(t.Context()).ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		if first != "" {
			for i, p := range w.payloads {
				t.Logf("frame %d: %s", i, p)
			}
		}
		return w.payloads
	}
	healthy := func() (*DeferFetchGroup, *DeferFetchGroup) { return simpleGroup(1, `{}`), simpleGroup(2, `{}`) }

	// Control for P08 and P09: healthy data, in a list and on one object.
	t.Run("C3 control: siblings with healthy data", func(t *testing.T) {
		t.Parallel()
		a, b := healthy()
		got := runSiblings(t, "items", true, `{"items":[{"id":"1","rating":1,"score":10},{"id":"2","rating":2,"score":20}]}`, "a", a, b)
		assert.Equal(t, compactFrames(t,
			`{"data":{"rating":1},"path":["items",0],"label":"a"}`,
			`{"data":{"rating":2},"path":["items",1],"label":"a"}`,
			`{"data":{"score":10},"path":["items",0],"label":"b"}`,
			`{"data":{"score":20},"path":["items",1],"label":"b"}`,
		), legacyItems(t, got))
		a, b = healthy()
		got = runSiblings(t, "item", false, `{"item":{"id":"2","rating":2,"score":20}}`, "a", a, b)
		assert.Equal(t, compactFrames(t,
			`{"data":{"rating":2},"path":["item"],"label":"a"}`,
			`{"data":{"score":20},"path":["item"],"label":"b"}`,
		), legacyItems(t, got))
	})

	// Explore: Apollo Client 3 ends with [{rating:1}, null, {rating:3}], without id and score.
	p08Initial := `{"items":[{"id":"1","rating":1,"score":10},{"id":"2","rating":2},{"id":"3","rating":3,"score":30}]}`
	p08Failed := `{"data":null,"path":["items",1],"label":"b","errors":[
		{"message":"Cannot return null for non-nullable field 'Query.items.score'.","path":["items",1,"score"]}
	]}`

	t.Run("P08 siblings, a then b: one failed item fails only its own item of its own fragment", func(t *testing.T) {
		t.Parallel()
		a, b := healthy()
		got := runSiblings(t, "items", true, p08Initial, "a", a, b)
		assert.Equal(t, compactFrames(t,
			`{"data":{"rating":1},"path":["items",0],"label":"a"}`,
			`{"data":{"rating":2},"path":["items",1],"label":"a"}`,
			`{"data":{"rating":3},"path":["items",2],"label":"a"}`,
			`{"data":{"score":10},"path":["items",0],"label":"b"}`,
			p08Failed,
			`{"data":{"score":30},"path":["items",2],"label":"b"}`,
		), legacyItems(t, got))
	})

	// As in graphql-js and Apollo Router.
	t.Run("P08 siblings, b then a: a keeps its data for the item that got data:null from b", func(t *testing.T) {
		t.Parallel()
		a, b := healthy()
		got := runSiblings(t, "items", true, p08Initial, "b", a, b)
		assert.Equal(t, compactFrames(t,
			`{"data":{"score":10},"path":["items",0],"label":"b"}`,
			p08Failed,
			`{"data":{"score":30},"path":["items",2],"label":"b"}`,
			`{"data":{"rating":1},"path":["items",0],"label":"a"}`,
			`{"data":{"rating":2},"path":["items",1],"label":"a"}`,
			`{"data":{"rating":3},"path":["items",2],"label":"a"}`,
		), legacyItems(t, got))
	})

	p09Initial := `{"item":{"id":"2","rating":2}}`
	p09Healthy := `{"data":{"rating":2},"path":["item"],"label":"a"}`
	p09Failed := `{"data":null,"path":["item"],"label":"b","errors":[
		{"message":"Cannot return null for non-nullable field 'Query.item.score'.","path":["item","score"]}
	]}`

	t.Run("P09 siblings on one object, a then b: a failed fragment does not drop the healthy sibling", func(t *testing.T) {
		t.Parallel()
		a, b := healthy()
		got := runSiblings(t, "item", false, p09Initial, "a", a, b)
		assert.Equal(t, compactFrames(t, p09Healthy, p09Failed), legacyItems(t, got))
	})

	// Correct: matches graphql-js 17.0.0-alpha.2, the reference implementation of this format.
	// A fragment that fails as a whole does not drop the data of other fragments.
	// Apollo Router drops it here, but not in a list (P08) or at the root.
	t.Run("P09 siblings on one object, b then a: a keeps its data after b got data:null", func(t *testing.T) {
		t.Parallel()
		a, b := healthy()
		got := runSiblings(t, "item", false, p09Initial, "b", a, b)
		assert.Equal(t, compactFrames(t, p09Failed, p09Healthy), legacyItems(t, got))
	})

	// The siblings run in parallel, so each run must give one of the two answers above.
	t.Run("P09 siblings on one object, in parallel: every run gives one of the two orders (50 runs)", func(t *testing.T) {
		t.Parallel()
		aFirst, bFirst := compactFrames(t, p09Healthy, p09Failed), compactFrames(t, p09Failed, p09Healthy)
		wrong := 0
		for range 50 {
			a, b := healthy()
			payloads := runSiblings(t, "item", false, p09Initial, "", a, b)
			if got := legacyItems(t, payloads); !slices.Equal(aFirst, got) && !slices.Equal(bFirst, got) {
				if wrong == 0 {
					t.Logf("first wrong answer: %v", payloads)
				}
				wrong++
			}
		}
		assert.Zero(t, wrong, "wrong answers out of 50")
	})

	// nestedResponse builds { items { id ... @defer(label: "outer") { score ... @defer(label: "inner") { rating } } } }
	// with non-null score and nullable rating.
	nestedResponse := func(initialJSON string) *GraphQLDeferResponse {
		return &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Label: "outer", Path: []string{"items"}},
				2: {ID: 2, ParentID: 1, Label: "inner", Path: []string{"items"}},
			},
			DeferTree: DeferSequence(DeferSingle(simpleGroup(1, `{}`)), DeferSingle(simpleGroup(2, `{}`))),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(initialJSON),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name: []byte("items"),
					Value: &Array{Path: []string{"items"}, Nullable: true, Item: &Object{
						Nullable: true,
						Fields: []*Field{
							{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
							deferredField("score", 1, &Integer{Path: []string{"score"}}, nil),
							deferredField("rating", 2, &Integer{Path: []string{"rating"}, Nullable: true}, nil),
						},
					}},
				}}},
			},
		}
	}

	// Control for P12: healthy data.
	t.Run("C4 control: nested defers with healthy data", func(t *testing.T) {
		t.Parallel()
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(),
			nestedResponse(`{"items":[{"id":"1","score":10,"rating":1},{"id":"2","score":20,"rating":2}]}`))
		assert.Equal(t, compactFrames(t,
			`{"data":{"score":10},"path":["items",0],"label":"outer"}`,
			`{"data":{"score":20},"path":["items",1],"label":"outer"}`,
			`{"data":{"rating":1},"path":["items",0],"label":"inner"}`,
			`{"data":{"rating":2},"path":["items",1],"label":"inner"}`,
		), legacyItems(t, got))
	})

	// As in graphql-js and Apollo Router.
	t.Run("P12 nested: an item that got data:null from the outer fragment keeps its inner data", func(t *testing.T) {
		t.Parallel()
		got := runLegacyProbe(t, newResolver(t.Context()), newLegacyDeferContext(),
			nestedResponse(`{"items":[{"id":"1","rating":1},{"id":"2","score":20,"rating":2}]}`))
		assert.Equal(t, compactFrames(t,
			`{"data":null,"path":["items",0],"label":"outer","errors":[
				{"message":"Cannot return null for non-nullable field 'Query.items.score'.","path":["items",0,"score"]}
			]}`,
			`{"data":{"score":20},"path":["items",1],"label":"outer"}`,
			`{"data":{"rating":1},"path":["items",0],"label":"inner"}`,
			`{"data":{"rating":2},"path":["items",1],"label":"inner"}`,
		), legacyItems(t, got))
	})

	// As in graphql-js and Apollo Router.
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
		assert.Equal(t, compactFrames(t,
			`{"data":null,"path":["item"],"errors":[
				{"message":"Cannot return null for non-nullable field 'Query.item.score'.","path":["item","score"]}
			]}`,
		), legacyItems(t, got))
	})
}
