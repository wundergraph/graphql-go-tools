package resolve

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// The tests in this file render @defer responses in the deferSpec=20220824 format.
// Each test asserts every flushed frame in the order of the stream.

func newLegacyDeferContext() *Context {
	ctx := NewContext(context.Background())
	ctx.ExecutionOptions.DeferResponseFormat = DeferResponseFormatLegacy
	return ctx
}

// compactFrames compacts each expected frame and keeps the order of the object keys.
func compactFrames(t *testing.T, frames ...string) []string {
	t.Helper()
	out := make([]string, 0, len(frames))
	for _, frame := range frames {
		var buf bytes.Buffer
		require.NoError(t, json.Compact(&buf, []byte(frame)))
		out = append(out, buf.String())
	}
	return out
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

func TestLegacyDefer(t *testing.T) {
	t.Parallel()

	t.Run("defer in a list with a label", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		response := itemsDeferResponse(`{"items":[{"id":"1","name":"A"},{"id":"2","name":"B"}]}`, simpleGroup(1, `{}`), true, true)

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		require.Equal(t, compactFrames(t,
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
		), w.payloads)
		require.True(t, w.complete)
	})

	// graphql-js sends one plain response here, with no hasNext and no second frame.
	t.Run("defer in an empty list", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		response := itemsDeferResponse(`{"items":[]}`, simpleGroup(1, `{}`), true, true)

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		require.Equal(t, []string{
			`{"data":{"items":[]},"hasNext":true}`,
			`{"hasNext":false}`,
		}, w.payloads)
		require.True(t, w.complete)
	})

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
		require.Equal(t, compactFrames(t,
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
		), w.payloads)
		require.True(t, w.complete)
	})

	t.Run("null bubble in a list fails only the item it happens in", func(t *testing.T) {
		t.Parallel()
		r := newResolver(t.Context())
		response := itemsDeferResponse(`{"items":[{"id":"1"},{"id":"2","name":"B"}]}`, simpleGroup(1, `{}`), true, false)

		w := &testDeferWriter{}
		_, err := r.ResolveGraphQLDeferResponse(newLegacyDeferContext(), response, w)
		require.NoError(t, err)
		require.Equal(t, compactFrames(t,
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
		), w.payloads)
		require.True(t, w.complete)
	})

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
		require.Equal(t, compactFrames(t,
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
		), w.payloads)
		require.True(t, w.complete)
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
		require.Equal(t, compactFrames(t,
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
		), w.payloads)
		require.True(t, w.complete)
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
		require.Equal(t, compactFrames(t,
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
		), w.payloads)
		require.True(t, w.complete)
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
		require.Equal(t, compactFrames(t,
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
		), w.payloads)
		require.True(t, w.complete)
	})
}
