package resolve

import (
	"bytes"
	"context"
	"encoding/json"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests in this file pin the legacy format of @defer responses, deferSpec=20220824.
// "As in graphql-js" means that the frames match graphql-js 17.0.0-alpha.2,
// the reference implementation of this format.

func newLegacyDeferContext() *Context {
	ctx := NewContext(context.Background())
	ctx.ExecutionOptions.DeferResponseFormat = DeferResponseFormatLegacy
	return ctx
}

// itemsDeferResponse builds the response for the operation:
//
//	{ items { id ... @defer(label: "d") { name } } }
//
// The planner gives the defer the path ["items"], without the list index.
// The initial fetch returns initialJSON, and the deferred group fetches nothing.
func itemsDeferResponse(initialJSON string, group *DeferFetchGroup, itemNullable, nameNullable bool) *GraphQLDeferResponse {
	return &GraphQLDeferResponse{
		DeferDescriptors: map[int]DeferDescriptor{
			1: {ID: 1, Label: "d", Path: []string{"items"}},
		},
		DeferTree: DeferSingle(group),
		Response: &GraphQLResponse{
			Info:    deferQueryInfo(),
			Fetches: simpleFetch(initialJSON),
			Data: &Object{
				Nullable: true,
				Fields: []*Field{
					{
						Name: []byte("items"),
						Value: &Array{
							Path:     []string{"items"},
							Nullable: true,
							Item: &Object{
								Nullable: itemNullable,
								Fields: []*Field{
									{
										Name:  []byte("id"),
										Value: &String{Path: []string{"id"}},
									},
									deferredField("name", 1, &String{Path: []string{"name"}, Nullable: nameNullable}, nil),
								},
							},
						},
					},
				},
			},
		},
	}
}

// legacyRun resolves response into w.
// A panic in the calling goroutine fails the test, not the binary.
// A panic in the goroutine of a parallel group still stops the binary.
func legacyRun(t *testing.T, r *Resolver, ctx *Context, response *GraphQLDeferResponse, w DeferResponseWriter) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	_, err := r.ResolveGraphQLDeferResponse(ctx, response, w)
	require.NoError(t, err)
}

func legacyAssertFrames(t *testing.T, w *testDeferWriter, want ...string) {
	t.Helper()
	assert.Equal(t, compactJSON(t, want...), w.payloads)
	assert.True(t, w.complete, "the stream did not complete")
}

// compactJSON compacts each expected value and keeps the order of the object keys.
func compactJSON(t *testing.T, values ...string) []string {
	t.Helper()
	out := make([]string, 0, len(values))
	for i, value := range values {
		var buf bytes.Buffer
		require.NoError(t, json.Compact(&buf, []byte(value)), "expected value %d: %s", i, value)
		out = append(out, buf.String())
	}
	return out
}

// legacyItems returns every incremental item of a legacy stream as compact JSON, in the order of the stream,
// so that a test does not depend on how items are grouped into frames.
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

// countingAuthorizer counts the calls to AuthorizeObjectField.
type countingAuthorizer struct {
	deferTestAuthorizer

	calls atomic.Int32
}

func (a *countingAuthorizer) AuthorizeObjectField(ctx *Context, dataSourceID string, data json.RawMessage, coordinate GraphCoordinate) (*AuthorizationDeny, error) {
	a.calls.Add(1)
	return a.deferTestAuthorizer.AuthorizeObjectField(ctx, dataSourceID, data, coordinate)
}

// passThroughResolver keeps the message and path of subgraph errors.
func passThroughResolver(t *testing.T) *Resolver {
	return New(t.Context(), ResolverOptions{
		MaxConcurrency:               1024,
		PropagateSubgraphErrors:      true,
		SubgraphErrorPropagationMode: SubgraphErrorPropagationModePassThrough,
		AsyncErrorWriter:             &TestErrorWriter{},
	})
}

// failingGroup fetches from "ds". A rate limiter that fails "ds" makes it fail.
func failingGroup(deferID int) *DeferFetchGroup {
	return &DeferFetchGroup{
		DeferID: deferID,
		Fetches: Single(&SingleFetch{
			FetchConfiguration: FetchConfiguration{DataSource: FakeDataSource(`{}`)},
			Info:               &FetchInfo{DataSourceID: "ds", DataSourceName: "ds"},
		}),
	}
}

// The shape of the stream: the frames, the labels and the item paths.
func TestLegacyDefer_Format(t *testing.T) {
	t.Parallel()

	t.Run("defer in a list with a label", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		response := itemsDeferResponse(`{"items":[{"id":"1","name":"A"},{"id":"2","name":"B"}]}`, simpleGroup(1, `{}`), true, true)

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		legacyAssertFrames(t, w,
			`{
				"data": {"items": [{"id": "1"}, {"id": "2"}]},
				"hasNext": true
			}`,
			`{
				"incremental": [
					{"data": {"name": "A"}, "path": ["items", 0], "label": "d"},
					{"data": {"name": "B"}, "path": ["items", 1], "label": "d"}
				],
				"hasNext": false
			}`,
		)
	})

	// The label is written as a JSON string, so a control character is escaped as \u0001.
	t.Run("defer with a control character in the label", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		response := itemsDeferResponse(`{"items":[{"id":"1","name":"A"}]}`, simpleGroup(1, `{}`), true, true)
		response.DeferDescriptors[1] = DeferDescriptor{ID: 1, Label: "a\u0001b", Path: []string{"items"}}

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		legacyAssertFrames(t, w,
			`{
				"data": {"items": [{"id": "1"}]},
				"hasNext": true
			}`,
			`{
				"incremental": [
					{"data": {"name": "A"}, "path": ["items", 0], "label": "a\u0001b"}
				],
				"hasNext": false
			}`,
		)
	})

	// The second frame has no item.
	// This differs from graphql-js, which sends one plain response here, with no hasNext.
	t.Run("defer in an empty list", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		response := itemsDeferResponse(`{"items":[]}`, simpleGroup(1, `{}`), true, true)

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		legacyAssertFrames(t, w,
			`{"data":{"items":[]},"hasNext":true}`,
			`{"hasNext":false}`,
		)
	})

	t.Run("nested defer inside a list item", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())

		// Operation:
		//
		//	{ items { id ... @defer { profile { bio ... @defer(label: "inner") { avatar } } } } }
		response := &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Path: []string{"items"}},
				2: {ID: 2, ParentID: 1, Label: "inner", Path: []string{"items"}},
			},
			DeferTree: DeferSequence(
				DeferSingle(simpleGroup(1, `{}`)),
				DeferSingle(simpleGroup(2, `{}`)),
			),
			Response: &GraphQLResponse{
				Info: deferQueryInfo(),
				Fetches: simpleFetch(`
					{
						"items": [
							{"id": "1", "profile": {"bio": "b1", "avatar": "a1"}},
							{"id": "2", "profile": {"bio": "b2", "avatar": "a2"}}
						]
					}`),
				Data: &Object{
					Nullable: true,
					Fields: []*Field{
						{
							Name: []byte("items"),
							Value: &Array{
								Path:     []string{"items"},
								Nullable: true,
								Item: &Object{
									Nullable: true,
									Fields: []*Field{
										{
											Name:  []byte("id"),
											Value: &String{Path: []string{"id"}},
										},
										deferredField("profile", 1, &Object{
											Nullable: true,
											Path:     []string{"profile"},
											Fields: []*Field{
												deferredField("bio", 1, &String{Path: []string{"bio"}, Nullable: true}, nil),
												deferredField("avatar", 2, &String{Path: []string{"avatar"}, Nullable: true}, nil),
											},
										}, nil),
									},
								},
							},
						},
					},
				},
			},
		}

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		legacyAssertFrames(t, w,
			`{
				"data": {"items": [{"id": "1"}, {"id": "2"}]},
				"hasNext": true
			}`,
			`{
				"incremental": [
					{"data": {"profile": {"bio": "b1"}}, "path": ["items", 0]},
					{"data": {"profile": {"bio": "b2"}}, "path": ["items", 1]}
				],
				"hasNext": true
			}`,
			`{
				"incremental": [
					{"data": {"avatar": "a1"}, "path": ["items", 0, "profile"], "label": "inner"},
					{"data": {"avatar": "a2"}, "path": ["items", 1, "profile"], "label": "inner"}
				],
				"hasNext": false
			}`,
		)
	})

	// An object in a list of lists is an anchor like any other.
	// The object without a name fails only its own item of outer.
	// It stays in the data, so inner still sends an item for it.
	t.Run("list of lists with a failed object", func(t *testing.T) {
		t.Parallel()
		// The operation:
		//
		//	{
		//	  matrix {   # matrix: [[Item]]
		//	    id
		//	    ... @defer(label: "outer") {
		//	      name   # name: String!
		//	      ... @defer(label: "inner") { rating }
		//	    }
		//	  }
		//	}
		//
		// Element matrix[0][1] has no name.
		response := func() *GraphQLDeferResponse {
			return &GraphQLDeferResponse{
				DeferDescriptors: map[int]DeferDescriptor{
					1: {ID: 1, Label: "outer", Path: []string{"matrix"}},
					2: {ID: 2, ParentID: 1, Label: "inner", Path: []string{"matrix"}},
				},
				DeferTree: DeferSequence(DeferSingle(simpleGroup(1, `{}`)), DeferSingle(simpleGroup(2, `{}`))),
				Response: &GraphQLResponse{
					Info: deferQueryInfo(),
					Fetches: simpleFetch(`{
						"matrix": [
							[{"id": "1", "name": "N1", "rating": 1}, {"id": "2", "rating": 2}],
							[{"id": "3", "name": "N3", "rating": 3}]
						]
					}`),
					Data: &Object{Nullable: true, Fields: []*Field{{
						Name: []byte("matrix"),
						Value: &Array{Path: []string{"matrix"}, Nullable: true, Item: &Array{Nullable: true, Item: &Object{
							Nullable: true,
							Fields: []*Field{
								{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
								deferredField("name", 1, &String{Path: []string{"name"}}, nil),
								deferredField("rating", 2, &Integer{Path: []string{"rating"}, Nullable: true}, nil),
							},
						}}},
					}}},
				},
			}
		}
		t.Run("legacy", func(t *testing.T) {
			t.Parallel()
			w := &testDeferWriter{}
			legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(), response(), w)
			legacyAssertFrames(t, w,
				`{"data": {"matrix": [[{"id": "1"}, {"id": "2"}], [{"id": "3"}]]}, "hasNext": true}`,
				`{
					"incremental": [
						{"data": {"name": "N1"}, "path": ["matrix", 0, 0], "label": "outer"},
						{
							"data": null,
							"path": ["matrix", 0, 1],
							"label": "outer",
							"errors": [
								{
									"message": "Cannot return null for non-nullable field 'Query.matrix.name'.",
									"path": ["matrix", 0, 1, "name"]
								}
							]
						},
						{"data": {"name": "N3"}, "path": ["matrix", 1, 0], "label": "outer"}
					],
					"hasNext": true
				}`,
				`{
					"incremental": [
						{"data": {"rating": 1}, "path": ["matrix", 0, 0], "label": "inner"},
						{"data": {"rating": 2}, "path": ["matrix", 0, 1], "label": "inner"},
						{"data": {"rating": 3}, "path": ["matrix", 1, 0], "label": "inner"}
					],
					"hasNext": false
				}`,
			)
		})
		// v0.2 does not go through nested lists, so it writes no item.
		t.Run("v0.2 control", func(t *testing.T) {
			t.Parallel()
			w := &testDeferWriter{}
			legacyRun(t, newResolver(t.Context()), NewContext(context.Background()), response(), w)
			legacyAssertFrames(t, w,
				`{
					"data": {"matrix": [[{"id": "1"}, {"id": "2"}], [{"id": "3"}]]},
					"pending": [{"id": "1", "path": ["matrix"], "label": "outer"}],
					"hasNext": true
				}`,
				`{
					"incremental": [],
					"completed": [{"id": "1"}],
					"pending": [{"id": "2", "path": ["matrix"], "label": "inner"}],
					"hasNext": true
				}`,
				`{"incremental": [], "completed": [{"id": "2"}], "hasNext": false}`,
			)
		})
	})
}

// A non-null field has no value: its item fails, and the other items do not.
func TestLegacyDefer_NullBubble(t *testing.T) {
	t.Parallel()

	t.Run("null bubble in a list fails only the item it happens in", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		response := itemsDeferResponse(`{"items":[{"id":"1"},{"id":"2","name":"B"}]}`, simpleGroup(1, `{}`), true, false)

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		legacyAssertFrames(t, w,
			`{
				"data": {"items": [{"id": "1"}, {"id": "2"}]},
				"hasNext": true
			}`,
			`{
				"incremental": [
					{
						"data": null,
						"path": ["items", 0],
						"label": "d",
						"errors": [
							{
								"message": "Cannot return null for non-nullable field 'Query.items.name'.",
								"path": ["items", 0, "name"]
							}
						]
					},
					{"data": {"name": "B"}, "path": ["items", 1], "label": "d"}
				],
				"hasNext": false
			}`,
		)
	})

	t.Run("two failed items each get their own error", func(t *testing.T) {
		t.Parallel()
		response := itemsDeferResponse(`{
			"items": [{"id": "1"}, {"id": "2"}, {"id": "3", "name": "C"}]
		}`, simpleGroup(1, `{}`), true, false)
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(), response, w)
		legacyAssertFrames(t, w,
			`{"data": {"items": [{"id": "1"}, {"id": "2"}, {"id": "3"}]}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": null,
						"path": ["items", 0],
						"label": "d",
						"errors": [
							{
								"message": "Cannot return null for non-nullable field 'Query.items.name'.",
								"path": ["items", 0, "name"]
							}
						]
					},
					{
						"data": null,
						"path": ["items", 1],
						"label": "d",
						"errors": [
							{
								"message": "Cannot return null for non-nullable field 'Query.items.name'.",
								"path": ["items", 1, "name"]
							}
						]
					},
					{"data": {"name": "C"}, "path": ["items", 2], "label": "d"}
				],
				"hasNext": false
			}`,
		)
	})

	// As in graphql-js.
	t.Run("single object: a failed item is sent with its error", func(t *testing.T) {
		t.Parallel()
		response := &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{1: {ID: 1, Path: []string{"item"}}},
			DeferTree:        DeferSingle(simpleGroup(1, `{}`)),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(`{"item": {"id": "2"}}`),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name: []byte("item"),
					Value: &Object{Path: []string{"item"}, Nullable: true, Fields: []*Field{
						{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
						deferredField("score", 1, &Integer{Path: []string{"score"}}, nil),
					}},
				}}},
			},
		}
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(), response, w)
		assert.Equal(t, compactJSON(t,
			`{
				"data": null,
				"path": ["item"],
				"errors": [
					{
						"message": "Cannot return null for non-nullable field 'Query.item.score'.",
						"path": ["item", "score"]
					}
				]
			}`,
		), legacyItems(t, w.payloads))
		assert.True(t, w.complete, "the stream did not complete")
	})

	// runSiblings runs
	//
	//	{
	//	  <field> {
	//	    id
	//	    ... @defer(label: "a") { rating }   # rating: Int
	//	    ... @defer(label: "b") { score }    # score: Int!
	//	  }
	//	}
	//
	// The groups a and b run in parallel.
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
		legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(), response, w)
		assert.True(t, w.complete, "the stream did not complete")
		return w.payloads
	}
	healthy := func() (*DeferFetchGroup, *DeferFetchGroup) { return simpleGroup(1, `{}`), simpleGroup(2, `{}`) }

	listInitial := `{
		"items": [
			{"id": "1", "rating": 1, "score": 10},
			{"id": "2", "rating": 2},
			{"id": "3", "rating": 3, "score": 30}
		]
	}`
	listFailed := `{
		"data": null,
		"path": ["items", 1],
		"label": "b",
		"errors": [
			{"message": "Cannot return null for non-nullable field 'Query.items.score'.", "path": ["items", 1, "score"]}
		]
	}`

	t.Run("list siblings, a then b: a failed item fails alone", func(t *testing.T) {
		t.Parallel()
		a, b := healthy()
		got := runSiblings(t, "items", true, listInitial, "a", a, b)
		assert.Equal(t, compactJSON(t,
			`{"data": {"rating": 1}, "path": ["items", 0], "label": "a"}`,
			`{"data": {"rating": 2}, "path": ["items", 1], "label": "a"}`,
			`{"data": {"rating": 3}, "path": ["items", 2], "label": "a"}`,
			`{"data": {"score": 10}, "path": ["items", 0], "label": "b"}`,
			listFailed,
			`{"data": {"score": 30}, "path": ["items", 2], "label": "b"}`,
		), legacyItems(t, got))
	})

	// As in graphql-js.
	t.Run("list siblings, b then a: a keeps its data", func(t *testing.T) {
		t.Parallel()
		a, b := healthy()
		got := runSiblings(t, "items", true, listInitial, "b", a, b)
		assert.Equal(t, compactJSON(t,
			`{"data": {"score": 10}, "path": ["items", 0], "label": "b"}`,
			listFailed,
			`{"data": {"score": 30}, "path": ["items", 2], "label": "b"}`,
			`{"data": {"rating": 1}, "path": ["items", 0], "label": "a"}`,
			`{"data": {"rating": 2}, "path": ["items", 1], "label": "a"}`,
			`{"data": {"rating": 3}, "path": ["items", 2], "label": "a"}`,
		), legacyItems(t, got))
	})

	objectInitial := `{"item": {"id": "2", "rating": 2}}`
	objectHealthy := `{"data": {"rating": 2}, "path": ["item"], "label": "a"}`
	objectFailed := `{
		"data": null,
		"path": ["item"],
		"label": "b",
		"errors": [
			{"message": "Cannot return null for non-nullable field 'Query.item.score'.", "path": ["item", "score"]}
		]
	}`

	t.Run("object siblings, a then b: the failed item is still sent", func(t *testing.T) {
		t.Parallel()
		a, b := healthy()
		got := runSiblings(t, "item", false, objectInitial, "a", a, b)
		assert.Equal(t, compactJSON(t, objectHealthy, objectFailed), legacyItems(t, got))
	})

	// As in graphql-js: a fragment that fails as a whole does not drop the data of other fragments.
	t.Run("object siblings, b then a: a keeps its data", func(t *testing.T) {
		t.Parallel()
		a, b := healthy()
		got := runSiblings(t, "item", false, objectInitial, "b", a, b)
		assert.Equal(t, compactJSON(t, objectFailed, objectHealthy), legacyItems(t, got))
	})

	// The siblings run in parallel, so each run must give one of the two answers above.
	t.Run("object siblings, in parallel: every run gives one of the two orders (50 runs)", func(t *testing.T) {
		t.Parallel()
		aFirst, bFirst := compactJSON(t, objectHealthy, objectFailed), compactJSON(t, objectFailed, objectHealthy)
		wrong := 0
		for range 50 {
			a, b := healthy()
			payloads := runSiblings(t, "item", false, objectInitial, "", a, b)
			if got := legacyItems(t, payloads); !slices.Equal(aFirst, got) && !slices.Equal(bFirst, got) {
				if wrong == 0 {
					t.Logf("first wrong answer: %v", payloads)
				}
				wrong++
			}
		}
		assert.Zero(t, wrong, "wrong answers out of 50")
	})

	// nestedResponse builds
	//
	//	{
	//	  items {
	//	    id
	//	    ... @defer(label: "outer") {
	//	      score   # score: Int!
	//	      ... @defer(label: "inner") { rating }
	//	    }
	//	  }
	//	}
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

	// As in graphql-js.
	t.Run("nested: inner still sends its item under a failed outer item", func(t *testing.T) {
		t.Parallel()
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(),
			nestedResponse(`{"items": [{"id": "1", "rating": 1}, {"id": "2", "score": 20, "rating": 2}]}`), w)
		assert.Equal(t, compactJSON(t,
			`{
				"data": null,
				"path": ["items", 0],
				"label": "outer",
				"errors": [
					{
						"message": "Cannot return null for non-nullable field 'Query.items.score'.",
						"path": ["items", 0, "score"]
					}
				]
			}`,
			`{"data": {"score": 20}, "path": ["items", 1], "label": "outer"}`,
			`{"data": {"rating": 1}, "path": ["items", 0], "label": "inner"}`,
			`{"data": {"rating": 2}, "path": ["items", 1], "label": "inner"}`,
		), legacyItems(t, w.payloads))
		assert.True(t, w.complete, "the stream did not complete")
	})

	// nestedObjectResponse builds the query of nestedResponse on a single object, or at the root:
	//
	//	{ item { id ... @defer(label: "outer") { score ... @defer(label: "inner") { rating } } } }
	//	{ id ... @defer(label: "outer") { score ... @defer(label: "inner") { rating } } }
	nestedObjectResponse := func(initialJSON string, atRoot bool) *GraphQLDeferResponse {
		fields := []*Field{
			{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
			deferredField("score", 1, &Integer{Path: []string{"score"}}, nil),
			deferredField("rating", 2, &Integer{Path: []string{"rating"}, Nullable: true}, nil),
		}
		var path []string
		data := &Object{Nullable: true, Fields: fields}
		if !atRoot {
			path = []string{"item"}
			data = &Object{Nullable: true, Fields: []*Field{{
				Name:  []byte("item"),
				Value: &Object{Path: path, Nullable: true, Fields: fields},
			}}}
		}
		return &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Label: "outer", Path: path},
				2: {ID: 2, ParentID: 1, Label: "inner", Path: path},
			},
			DeferTree: DeferSequence(DeferSingle(simpleGroup(1, `{}`)), DeferSingle(simpleGroup(2, `{}`))),
			Response:  &GraphQLResponse{Info: deferQueryInfo(), Fetches: simpleFetch(initialJSON), Data: data},
		}
	}

	// On a single object, a failed outer item cancels inner: the frame of outer is the last one.
	t.Run("nested, single object: a failed outer item cancels inner", func(t *testing.T) {
		t.Parallel()
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(),
			nestedObjectResponse(`{"item": {"id": "1", "rating": 1}}`, false), w)
		legacyAssertFrames(t, w,
			`{"data": {"item": {"id": "1"}}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": null,
						"path": ["item"],
						"label": "outer",
						"errors": [
							{
								"message": "Cannot return null for non-nullable field 'Query.item.score'.",
								"path": ["item", "score"]
							}
						]
					}
				],
				"hasNext": false
			}`,
		)
	})

	// Positive control: a healthy outer item keeps inner.
	t.Run("nested, single object: a healthy outer item keeps inner", func(t *testing.T) {
		t.Parallel()
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(),
			nestedObjectResponse(`{"item": {"id": "1", "score": 10, "rating": 1}}`, false), w)
		legacyAssertFrames(t, w,
			`{"data": {"item": {"id": "1"}}, "hasNext": true}`,
			`{"incremental": [{"data": {"score": 10}, "path": ["item"], "label": "outer"}], "hasNext": true}`,
			`{"incremental": [{"data": {"rating": 1}, "path": ["item"], "label": "inner"}], "hasNext": false}`,
		)
	})

	// At the root, inner still sends its item under a failed outer item, as in a list.
	t.Run("nested, at the root: inner still sends its item under a failed outer item", func(t *testing.T) {
		t.Parallel()
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(),
			nestedObjectResponse(`{"id": "1", "rating": 1}`, true), w)
		legacyAssertFrames(t, w,
			`{"data": {"id": "1"}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": null,
						"path": [],
						"label": "outer",
						"errors": [
							{"message": "Cannot return null for non-nullable field 'Query.score'.", "path": ["score"]}
						]
					}
				],
				"hasNext": true
			}`,
			`{"incremental": [{"data": {"rating": 1}, "path": [], "label": "inner"}], "hasNext": false}`,
		)
	})

	// kidsResponse builds
	//
	//	{
	//	  items {
	//	    id
	//	    ... @defer(label: "outer") {
	//	      meta { note }   # meta: Meta!
	//	      kids {          # kids: [Item], or [Item!]! when kidsNonNull
	//	        id
	//	        ... @defer(label: "inner") { rating }
	//	      }
	//	    }
	//	  }
	//	}
	kidsResponse := func(data string, kidsNonNull bool) *GraphQLDeferResponse {
		item := &Object{Nullable: true, Fields: []*Field{
			{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
			deferredField("meta", 1, &Object{Path: []string{"meta"}, Fields: []*Field{
				deferredField("note", 1, &String{Path: []string{"note"}, Nullable: true}, nil),
			}}, nil),
			deferredField("kids", 1, &Array{
				Path:     []string{"kids"},
				Nullable: !kidsNonNull,
				Item: &Object{Nullable: !kidsNonNull, Fields: []*Field{
					deferredField("id", 1, &String{Path: []string{"id"}}, nil),
					deferredField("rating", 2, &Integer{Path: []string{"rating"}, Nullable: true}, nil),
				}},
			}, nil),
		}}
		return &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Label: "outer", Path: []string{"items"}},
				// The planner ends a defer path at the first list, so this is not ["items", "kids"].
				2: {ID: 2, ParentID: 1, Label: "inner", Path: []string{"items"}},
			},
			DeferTree: DeferSequence(DeferSingle(simpleGroup(1, `{}`)), DeferSingle(simpleGroup(2, `{}`))),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(data),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name:  []byte("items"),
					Value: &Array{Path: []string{"items"}, Nullable: true, Item: item},
				}}},
			},
		}
	}

	// A null value fails an outer item.
	// In the inner frame, the walk leaves the object or the list that holds this null.
	// Kids after the null get no inner item. Kids before it keep their inner items.
	t.Run("null value below a failed item", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name, data, err string
			kidsNonNull     bool
		}{
			{
				name: "meta is null",
				data: `{
					"items": [
						{"id": "1", "meta": {"note": "m1"}, "kids": [{"id": "11", "rating": 11}]},
						{"id": "2", "meta": null, "kids": [{"id": "21", "rating": 21}, {"id": "22", "rating": 22}]}
					]
				}`,
				err: `{
					"message": "Cannot return null for non-nullable field 'Query.items.meta'.",
					"path": ["items", 1, "meta"]
				}`,
			},
			{
				name: "a kid is null",
				data: `{
					"items": [
						{"id": "1", "meta": {"note": "m1"}, "kids": [{"id": "11", "rating": 11}]},
						{"id": "2", "meta": {"note": "m2"}, "kids": [null, {"id": "22", "rating": 22}]}
					]
				}`,
				err: `{
					"message": "Cannot return null for non-nullable field 'Query.items.kids'.",
					"path": ["items", 1, "kids", 0]
				}`,
				kidsNonNull: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				w := &testDeferWriter{}
				legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(), kidsResponse(tc.data, tc.kidsNonNull), w)
				legacyAssertFrames(t, w,
					`{"data": {"items": [{"id": "1"}, {"id": "2"}]}, "hasNext": true}`,
					`{
						"incremental": [
							{
								"data": {"meta": {"note": "m1"}, "kids": [{"id": "11"}]},
								"path": ["items", 0],
								"label": "outer"
							},
							{"data": null, "path": ["items", 1], "label": "outer", "errors": [`+tc.err+`]}
						],
						"hasNext": true
					}`,
					`{
						"incremental": [{"data": {"rating": 11}, "path": ["items", 0, "kids", 0], "label": "inner"}],
						"hasNext": false
					}`,
				)
			})
		}
	})

	// twoAnchorResponse builds
	//
	//	{
	//	  user {
	//	    name
	//	    info { email }
	//	    ... @defer(label: "d") {
	//	      title            # title: String!, missing in the data
	//	      info { phone }
	//	    }
	//	  }
	//	}
	//
	// info is also selected outside the defer, so the defer has two anchors: user and user.info.
	// The deferred fetch returns an error at user.info.phone.
	twoAnchorResponse := func() *GraphQLDeferResponse {
		return &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{1: {ID: 1, Label: "d", Path: []string{"user"}}},
			DeferTree: DeferSingle(errorGroup(`{
				"data": {},
				"errors": [{"message": "bad phone", "path": ["user", "info", "phone"]}]
			}`)),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(`{"user": {"name": "Black", "info": {"email": "e"}}}`),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name: []byte("user"),
					Value: &Object{Path: []string{"user"}, Nullable: true, Fields: []*Field{
						{Name: []byte("name"), Value: &String{Path: []string{"name"}}},
						{Name: []byte("info"), Value: &Object{Path: []string{"info"}, Nullable: true, Fields: []*Field{
							{Name: []byte("email"), Value: &String{Path: []string{"email"}}},
							deferredField("phone", 1, &String{Path: []string{"phone"}, Nullable: true}, nil),
						}}},
						deferredField("title", 1, &String{Path: []string{"title"}}, nil),
					}},
				}}},
			},
		}
	}

	// The item at user.info is dropped under the failed item at user.
	// Its errors go on user, after the errors of user.
	t.Run("nested item of the same defer under a failed item", func(t *testing.T) {
		t.Parallel()
		w := &testDeferWriter{}
		legacyRun(t, passThroughResolver(t), newLegacyDeferContext(), twoAnchorResponse(), w)
		legacyAssertFrames(t, w,
			`{"data": {"user": {"name": "Black", "info": {"email": "e"}}}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": null,
						"path": ["user"],
						"label": "d",
						"errors": [
							{
								"message": "Cannot return null for non-nullable field 'Query.user.title'.",
								"path": ["user", "title"]
							},
							{"message": "bad phone", "path": ["user", "info", "phone"]}
						]
					}
				],
				"hasNext": false
			}`,
		)
	})
}

// The deferred fetch returns data and errors: which item gets each error.
func TestLegacyDefer_SubgraphErrors(t *testing.T) {
	t.Parallel()

	t.Run("recoverable error in the incremental item", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		group := &DeferFetchGroup{
			DeferID: 1,
			Fetches: Single(&SingleFetch{
				FetchConfiguration: FetchConfiguration{
					DataSource: FakeDataSource(`{"data":{"f1":"hello"},"errors":[{"message":"partial failure"}]}`),
					PostProcessing: PostProcessingConfiguration{
						SelectResponseDataPath:   []string{"data"},
						SelectResponseErrorsPath: []string{"errors"},
					},
				},
			}),
		}
		response := rootDeferResponse(&String{Path: []string{"f1"}, Nullable: true}, nil, group)

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		legacyAssertFrames(t, w,
			`{"data":{},"hasNext":true}`,
			`{
				"incremental": [
					{
						"data": {"f1": "hello"},
						"path": [],
						"errors": [
							{
								"message": "Failed to fetch from Subgraph.",
								"extensions": {"errors": [{"message": "partial failure"}]}
							}
						]
					}
				],
				"hasNext": false
			}`,
		)
	})

	t.Run("group error without a path goes on the first item only", func(t *testing.T) {
		t.Parallel()
		group := errorGroup(`{"data": {}, "errors": [{"message": "partial failure"}]}`)
		response := itemsDeferResponse(`{
			"items": [{"id": "1", "name": "A"}, {"id": "2", "name": "B"}, {"id": "3", "name": "C"}]
		}`, group, true, true)
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), newLegacyDeferContext(), response, w)
		legacyAssertFrames(t, w,
			`{"data": {"items": [{"id": "1"}, {"id": "2"}, {"id": "3"}]}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": {"name": "A"},
						"path": ["items", 0],
						"label": "d",
						"errors": [
							{
								"message": "Failed to fetch from Subgraph.",
								"extensions": {"errors": [{"message": "partial failure"}]}
							}
						]
					},
					{"data": {"name": "B"}, "path": ["items", 1], "label": "d"},
					{"data": {"name": "C"}, "path": ["items", 2], "label": "d"}
				],
				"hasNext": false
			}`,
		)
	})

	t.Run("an error with a path goes on its own item only", func(t *testing.T) {
		t.Parallel()
		group := errorGroup(`{"data": {}, "errors": [{"message": "bad B", "path": ["items", 1, "name"]}]}`)
		response := itemsDeferResponse(`{
			"items": [{"id": "1", "name": "A"}, {"id": "2", "name": null}]
		}`, group, true, true)
		w := &testDeferWriter{}
		legacyRun(t, passThroughResolver(t), newLegacyDeferContext(), response, w)
		legacyAssertFrames(t, w,
			`{"data": {"items": [{"id": "1"}, {"id": "2"}]}, "hasNext": true}`,
			`{
				"incremental": [
					{"data": {"name": "A"}, "path": ["items", 0], "label": "d"},
					{
						"data": {"name": null},
						"path": ["items", 1],
						"label": "d",
						"errors": [{"message": "bad B", "path": ["items", 1, "name"]}]
					}
				],
				"hasNext": false
			}`,
		)
	})
}

// The deferred fetch fails with no data.
func TestLegacyDefer_FailedFetch(t *testing.T) {
	t.Parallel()

	t.Run("failed deferred fetch at the root sets a nullable field to null", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		response := rootDeferResponse(&String{Path: []string{"f1"}, Nullable: true}, nil, failingGroup(1))

		ctx := newLegacyDeferContext()
		ctx.RateLimitOptions = RateLimitOptions{Enable: true}
		ctx.SetRateLimiter(&deferTestRateLimiter{errOnDataSourceID: "ds"})

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(ctx, response, w)
		require.NoError(t, err)
		legacyAssertFrames(t, w,
			`{"data":{},"hasNext":true}`,
			`{
				"incremental": [
					{
						"data": {"f1": null},
						"path": [],
						"errors": [{"message": "rate limiter hard error on ds"}]
					}
				],
				"hasNext": false
			}`,
		)
	})

	t.Run("failed deferred fetch at the root with a non-null field sends null data", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		response := rootDeferResponse(&String{Path: []string{"f1"}}, nil, failingGroup(1))

		ctx := newLegacyDeferContext()
		ctx.RateLimitOptions = RateLimitOptions{Enable: true}
		ctx.SetRateLimiter(&deferTestRateLimiter{errOnDataSourceID: "ds"})

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(ctx, response, w)
		require.NoError(t, err)
		legacyAssertFrames(t, w,
			`{"data":{},"hasNext":true}`,
			`{
				"incremental": [
					{
						"data": null,
						"path": [],
						"errors": [{"message": "rate limiter hard error on ds"}]
					}
				],
				"hasNext": false
			}`,
		)
	})

	t.Run("failed deferred fetch in a list", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		group := &DeferFetchGroup{
			DeferID: 1,
			Fetches: Single(&SingleFetch{
				FetchConfiguration: FetchConfiguration{
					DataSource: FakeDataSource(`{}`),
				},
				Info: &FetchInfo{DataSourceID: "ds", DataSourceName: "ds"},
			}),
		}
		response := itemsDeferResponse(`{"items":[{"id":"1"},null,{"id":"3"}]}`, group, true, true)

		ctx := newLegacyDeferContext()
		ctx.RateLimitOptions = RateLimitOptions{Enable: true}
		ctx.SetRateLimiter(&deferTestRateLimiter{errOnDataSourceID: "ds"})

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(ctx, response, w)
		require.NoError(t, err)
		legacyAssertFrames(t, w,
			`{
				"data": {"items": [{"id": "1"}, null, {"id": "3"}]},
				"hasNext": true
			}`,
			`{
				"incremental": [
					{
						"data": {"name": null},
						"path": ["items", 0],
						"label": "d",
						"errors": [{"message": "rate limiter hard error on ds", "path": ["items", 0]}]
					},
					{
						"data": {"name": null},
						"path": ["items", 2],
						"label": "d",
						"errors": [{"message": "rate limiter hard error on ds", "path": ["items", 2]}]
					}
				],
				"hasNext": false
			}`,
		)
	})

	// nestedResponse builds
	//
	//	{
	//	  items {
	//	    id
	//	    ... @defer(label: "outer") {
	//	      name
	//	      ... @defer(label: "inner") { rating }
	//	    }
	//	  }
	//	}
	//
	// The fetch of outer is from "ds", so a rate limiter on "ds" fails it.
	nestedResponse := func() *GraphQLDeferResponse {
		return &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Label: "outer", Path: []string{"items"}},
				2: {ID: 2, ParentID: 1, Label: "inner", Path: []string{"items"}},
			},
			DeferTree: DeferSequence(
				DeferSingle(failingGroup(1)),
				DeferSingle(simpleGroup(2, `{}`)),
			),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(`{"items": [{"id": "1", "rating": 1}, {"id": "2", "rating": 2}]}`),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name: []byte("items"),
					Value: &Array{Path: []string{"items"}, Nullable: true, Item: &Object{
						Nullable: true,
						Fields: []*Field{
							{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
							deferredField("name", 1, &String{Path: []string{"name"}, Nullable: true}, nil),
							deferredField("rating", 2, &Integer{Path: []string{"rating"}, Nullable: true}, nil),
						},
					}},
				}}},
			},
		}
	}

	// Each item gets a copy of the hard error at its own path and still sends its data.
	// The nested defer is cancelled.
	t.Run("hard error with a nested defer", func(t *testing.T) {
		t.Parallel()
		ctx := newLegacyDeferContext()
		ctx.RateLimitOptions = RateLimitOptions{Enable: true}
		ctx.SetRateLimiter(&deferTestRateLimiter{errOnDataSourceID: "ds"})
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), ctx, nestedResponse(), w)
		legacyAssertFrames(t, w,
			`{"data": {"items": [{"id": "1"}, {"id": "2"}]}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": {"name": null},
						"path": ["items", 0],
						"label": "outer",
						"errors": [{"message": "rate limiter hard error on ds", "path": ["items", 0]}]
					},
					{
						"data": {"name": null},
						"path": ["items", 1],
						"label": "outer",
						"errors": [{"message": "rate limiter hard error on ds", "path": ["items", 1]}]
					}
				],
				"hasNext": false
			}`,
		)
	})

	// The hard error of a frame is not kept for the next frame.
	t.Run("hard error then a healthy sibling", func(t *testing.T) {
		t.Parallel()
		response := nestedResponse()
		// The response is made flat: inner becomes a sibling of outer.
		// Its fetch waits until the frame of outer is written.
		response.DeferDescriptors[2] = DeferDescriptor{ID: 2, Label: "sibling", Path: []string{"items"}}
		sibling := simpleGroup(2, `{}`)
		w := &releaseWriter{release: holdGroup(sibling)}
		response.DeferTree = DeferParallel(DeferSingle(failingGroup(1)), DeferSingle(sibling))
		ctx := newLegacyDeferContext()
		ctx.RateLimitOptions = RateLimitOptions{Enable: true}
		ctx.SetRateLimiter(&deferTestRateLimiter{errOnDataSourceID: "ds"})
		legacyRun(t, newResolver(t.Context()), ctx, response, w)
		legacyAssertFrames(t, &w.testDeferWriter,
			`{"data": {"items": [{"id": "1"}, {"id": "2"}]}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": {"name": null},
						"path": ["items", 0],
						"label": "outer",
						"errors": [{"message": "rate limiter hard error on ds", "path": ["items", 0]}]
					},
					{
						"data": {"name": null},
						"path": ["items", 1],
						"label": "outer",
						"errors": [{"message": "rate limiter hard error on ds", "path": ["items", 1]}]
					}
				],
				"hasNext": true
			}`,
			`{
				"incremental": [
					{"data": {"rating": 1}, "path": ["items", 0], "label": "sibling"},
					{"data": {"rating": 2}, "path": ["items", 1], "label": "sibling"}
				],
				"hasNext": false
			}`,
		)
	})

	// authFieldsResponse builds
	//
	//	{
	//	  items {
	//	    id
	//	    ... @defer(label: "outer") { name code }   # name and code have an authorization rule
	//	  }
	//	}
	//
	// The fetch of outer is from "ds", so a rate limiter on "ds" fails it.
	// code is already in the data, name is not.
	authFieldsResponse := func() *GraphQLDeferResponse {
		info := func(name string) *FieldInfo {
			return &FieldInfo{
				Name:                 name,
				HasAuthorizationRule: true,
				Source:               TypeFieldSource{IDs: []string{"ds"}, Names: []string{"ds"}},
			}
		}
		return &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Label: "outer", Path: []string{"items"}},
			},
			DeferTree: DeferSingle(failingGroup(1)),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(`{"items": [{"id": "1", "code": "c1"}, {"id": "2", "code": "c2"}]}`),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name: []byte("items"),
					Value: &Array{Path: []string{"items"}, Nullable: true, Item: &Object{
						Nullable: true,
						Fields: []*Field{
							{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
							deferredField("name", 1, &String{Path: []string{"name"}, Nullable: true}, info("name")),
							deferredField("code", 1, &String{Path: []string{"code"}, Nullable: true}, info("code")),
						},
					}},
				}}},
			},
		}
	}

	// After a failed fetch, a field without a value is not authorized:
	// name has no value, so its authorizer error never happens.
	// A field with a value is still authorized: code is denied and is sent as null.
	// The decision is cached by field coordinate, so the authorizer runs once for both items.
	// The item carries only the hard error, not the error of the denial.
	t.Run("after a hard error, the fields the fetch did not load are not authorized", func(t *testing.T) {
		t.Parallel()
		auth := &countingAuthorizer{
			deferTestAuthorizer: deferTestAuthorizer{errOnField: "name", denyOnField: "code"},
		}
		ctx := newLegacyDeferContext()
		ctx.RateLimitOptions = RateLimitOptions{Enable: true}
		ctx.SetRateLimiter(&deferTestRateLimiter{errOnDataSourceID: "ds"})
		ctx.SetAuthorizer(auth)
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), ctx, authFieldsResponse(), w)
		legacyAssertFrames(t, w,
			`{"data": {"items": [{"id": "1"}, {"id": "2"}]}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": {"name": null, "code": null},
						"path": ["items", 0],
						"label": "outer",
						"errors": [{"message": "rate limiter hard error on ds", "path": ["items", 0]}]
					},
					{
						"data": {"name": null, "code": null},
						"path": ["items", 1],
						"label": "outer",
						"errors": [{"message": "rate limiter hard error on ds", "path": ["items", 1]}]
					}
				],
				"hasNext": false
			}`,
		)
		assert.Equal(t, int32(1), auth.calls.Load(), "authorizer calls")
	})

	// code has a value, so the authorizer runs on item 0 and returns an error.
	// Item 1 is not walked, and it still gets its copy of the hard error.
	t.Run("after a hard error and an authorizer error, every item keeps the hard error", func(t *testing.T) {
		t.Parallel()
		ctx := newLegacyDeferContext()
		ctx.RateLimitOptions = RateLimitOptions{Enable: true}
		ctx.SetRateLimiter(&deferTestRateLimiter{errOnDataSourceID: "ds"})
		ctx.SetAuthorizer(&deferTestAuthorizer{errOnField: "code"})
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), ctx, authFieldsResponse(), w)
		legacyAssertFrames(t, w,
			`{"data": {"items": [{"id": "1"}, {"id": "2"}]}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": null,
						"path": ["items", 0],
						"label": "outer",
						"errors": [
							{"message": "rate limiter hard error on ds", "path": ["items", 0]},
							{"message": "authorizer hard error on code"}
						]
					},
					{
						"data": null,
						"path": ["items", 1],
						"label": "outer",
						"errors": [{"message": "rate limiter hard error on ds", "path": ["items", 1]}]
					}
				],
				"hasNext": false
			}`,
		)
	})
}

// The authorizer denies a field or returns an error.
func TestLegacyDefer_Authorization(t *testing.T) {
	t.Parallel()

	// secretResponse builds
	//
	//	{
	//	  items {
	//	    id
	//	    ... @defer(label: "outer") {
	//	      secret {   # secret: Secret!, with an authorization rule
	//	        name
	//	        ... @defer(label: "inner") { code }
	//	      }
	//	      ... @defer(label: "late") { extra }
	//	    }
	//	  }
	//	}
	//
	// items is a list, so a failed outer item does not cancel inner and late.
	// late runs after inner, to keep the order of the frames fixed.
	secretResponse := func() *GraphQLDeferResponse {
		info := &FieldInfo{
			Name:                 "secret",
			HasAuthorizationRule: true,
			Source:               TypeFieldSource{IDs: []string{"ds"}, Names: []string{"ds"}},
		}
		return &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Label: "outer", Path: []string{"items"}},
				2: {ID: 2, ParentID: 1, Label: "inner", Path: []string{"items"}},
				3: {ID: 3, ParentID: 1, Label: "late", Path: []string{"items"}},
			},
			DeferTree: DeferSequence(
				DeferSingle(simpleGroup(1, `{}`)),
				DeferSingle(simpleGroup(2, `{}`)),
				DeferSingle(simpleGroup(3, `{}`)),
			),
			Response: &GraphQLResponse{
				Info:    deferQueryInfo(),
				Fetches: simpleFetch(`{"items": [{"id": "1", "secret": {"name": "n", "code": "LEAKED"}, "extra": "x"}]}`),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name: []byte("items"),
					Value: &Array{Path: []string{"items"}, Nullable: true, Item: &Object{Nullable: true, Fields: []*Field{
						{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
						deferredField("secret", 1, &Object{Path: []string{"secret"}, Fields: []*Field{
							deferredField("name", 1, &String{Path: []string{"name"}, Nullable: true}, nil),
							deferredField("code", 2, &String{Path: []string{"code"}, Nullable: true}, nil),
						}}, info),
						deferredField("extra", 3, &String{Path: []string{"extra"}, Nullable: true}, nil),
					}}},
				}}},
			},
		}
	}

	// secret is non-null and denied, so outer fails.
	// No walk goes into the denied field, so inner sends an empty frame and code does not leak.
	// No walk nulls the list element either, so late keeps its item.
	t.Run("child defer under a denied field", func(t *testing.T) {
		t.Parallel()
		t.Run("denied", func(t *testing.T) {
			t.Parallel()
			ctx := newLegacyDeferContext()
			ctx.SetAuthorizer(&deferTestAuthorizer{denyOnField: "secret"})
			w := &testDeferWriter{}
			legacyRun(t, newResolver(t.Context()), ctx, secretResponse(), w)
			for i, p := range w.payloads {
				assert.NotContains(t, p, "LEAKED", "frame %d", i)
			}
			legacyAssertFrames(t, w,
				`{"data": {"items": [{"id": "1"}]}, "hasNext": true}`,
				`{
					"incremental": [
						{
							"data": null,
							"path": ["items", 0],
							"label": "outer",
							"errors": [
								{
									"message": "Unauthorized to load field 'Query.items.secret', Reason: missing scope.",
									"path": ["items", 0, "secret"],
									"extensions": {"code": "UNAUTHORIZED_FIELD_OR_TYPE"}
								}
							]
						}
					],
					"hasNext": true
				}`,
				`{"hasNext": true}`,
				`{"incremental": [{"data": {"extra": "x"}, "path": ["items", 0], "label": "late"}], "hasNext": false}`,
			)
		})
		// Positive control: with nothing denied, inner sends code.
		t.Run("allowed control", func(t *testing.T) {
			t.Parallel()
			ctx := newLegacyDeferContext()
			ctx.SetAuthorizer(&deferTestAuthorizer{})
			w := &testDeferWriter{}
			legacyRun(t, newResolver(t.Context()), ctx, secretResponse(), w)
			legacyAssertFrames(t, w,
				`{"data": {"items": [{"id": "1"}]}, "hasNext": true}`,
				`{
					"incremental": [{"data": {"secret": {"name": "n"}}, "path": ["items", 0], "label": "outer"}],
					"hasNext": true
				}`,
				`{
					"incremental": [{"data": {"code": "LEAKED"}, "path": ["items", 0, "secret"], "label": "inner"}],
					"hasNext": true
				}`,
				`{"incremental": [{"data": {"extra": "x"}, "path": ["items", 0], "label": "late"}], "hasNext": false}`,
			)
		})
	})

	// siblingsResponse builds
	//
	//	{
	//	  items {
	//	    id
	//	    ... @defer(label: "a") { secret }   # secret has an authorization rule
	//	    ... @defer(label: "b") { score }
	//	  }
	//	}
	//
	// items has three elements. The fetch of b waits until the frame of a is written.
	siblingsResponse := func() (*GraphQLDeferResponse, *releaseWriter) {
		info := &FieldInfo{
			Name:                 "secret",
			HasAuthorizationRule: true,
			Source:               TypeFieldSource{IDs: []string{"ds"}, Names: []string{"ds"}},
		}
		item := &Object{
			Nullable: true,
			Fields: []*Field{
				{Name: []byte("id"), Value: &String{Path: []string{"id"}}},
				deferredField("secret", 1, &String{Path: []string{"secret"}, Nullable: true}, info),
				deferredField("score", 2, &Integer{Path: []string{"score"}, Nullable: true}, nil),
			},
		}
		a, b := simpleGroup(1, `{}`), simpleGroup(2, `{}`)
		w := &releaseWriter{release: holdGroup(b)}
		return &GraphQLDeferResponse{
			DeferDescriptors: map[int]DeferDescriptor{
				1: {ID: 1, Label: "a", Path: []string{"items"}},
				2: {ID: 2, Label: "b", Path: []string{"items"}},
			},
			DeferTree: DeferParallel(DeferSingle(a), DeferSingle(b)),
			Response: &GraphQLResponse{
				Info: deferQueryInfo(),
				Fetches: simpleFetch(`{
					"items": [
						{"id": "1", "secret": "s1", "score": 1},
						{"id": "2", "secret": "s2", "score": 2},
						{"id": "3", "secret": "s3", "score": 3}
					]
				}`),
				Data: &Object{Nullable: true, Fields: []*Field{{
					Name:  []byte("items"),
					Value: &Array{Path: []string{"items"}, Nullable: true, Item: item},
				}}},
			},
		}, w
	}

	// An authorizer error fails every item of a, goes on item 0, and the authorizer runs once.
	// The anchors stay in the data, so b keeps all three items.
	t.Run("authorizer error over three items", func(t *testing.T) {
		t.Parallel()
		response, w := siblingsResponse()
		auth := &countingAuthorizer{deferTestAuthorizer: deferTestAuthorizer{errOnField: "secret"}}
		ctx := newLegacyDeferContext()
		ctx.SetAuthorizer(auth)
		legacyRun(t, newResolver(t.Context()), ctx, response, w)
		legacyAssertFrames(t, &w.testDeferWriter,
			`{"data": {"items": [{"id": "1"}, {"id": "2"}, {"id": "3"}]}, "hasNext": true}`,
			`{
				"incremental": [
					{
						"data": null,
						"path": ["items", 0],
						"label": "a",
						"errors": [{"message": "authorizer hard error on secret"}]
					},
					{"data": null, "path": ["items", 1], "label": "a"},
					{"data": null, "path": ["items", 2], "label": "a"}
				],
				"hasNext": true
			}`,
			`{
				"incremental": [
					{"data": {"score": 1}, "path": ["items", 0], "label": "b"},
					{"data": {"score": 2}, "path": ["items", 1], "label": "b"},
					{"data": {"score": 3}, "path": ["items", 2], "label": "b"}
				],
				"hasNext": false
			}`,
		)
		assert.Equal(t, int32(1), auth.calls.Load(), "authorizer calls")
	})
}

// Rendering an item fails.
func TestLegacyDefer_RenderError(t *testing.T) {
	t.Parallel()

	// A render error fails only its own item, and the error goes on that item at the item path.
	t.Run("render error", func(t *testing.T) {
		t.Parallel()
		response := itemsDeferResponse(`{
			"items": [{"id": "1", "name": "A"}, {"id": "2", "name": "B"}, {"id": "3", "name": "C"}]
		}`, simpleGroup(1, `{}`), true, true)
		// The field renderer needs the name of every rendered field.
		fields := response.Response.Data.Fields[0].Value.(*Array).Item.(*Object).Fields
		fields[0].Info, fields[1].Info = &FieldInfo{Name: "id"}, &FieldInfo{Name: "name"}
		ctx := newLegacyDeferContext()
		ctx.SetFieldValueRenderer(&deferTestFieldRenderer{errOnField: "name", errOnValue: `"B"`})
		w := &testDeferWriter{}
		legacyRun(t, newResolver(t.Context()), ctx, response, w)
		legacyAssertFrames(t, w,
			`{"data": {"items": [{"id": "1"}, {"id": "2"}, {"id": "3"}]}, "hasNext": true}`,
			`{
				"incremental": [
					{"data": {"name": "A"}, "path": ["items", 0], "label": "d"},
					{
						"data": null,
						"path": ["items", 1],
						"label": "d",
						"errors": [{"message": "field renderer error on name", "path": ["items", 1]}]
					},
					{"data": {"name": "C"}, "path": ["items", 2], "label": "d"}
				],
				"hasNext": false
			}`,
		)
	})
}
