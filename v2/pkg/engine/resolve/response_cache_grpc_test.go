package resolve

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/caching"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/httpclient"
)

// grpcLoader is a gRPC fetch of one call per header, all succeeded.
func grpcLoader(t *testing.T, sent http.Header, calls ...string) (*Loader, *result) {
	t.Helper()
	ctx := NewContext(context.Background())
	ctx.SetResponseCache(ResponseCacheOptions{Store: newTestCache(), DefaultTTL: 30 * time.Second, PrivateID: "u1"})
	g := &httpclient.GRPCResponse{OK: true, Sent: sent}
	for _, cc := range calls {
		h := http.Header{}
		if cc != "" {
			h.Set("Cache-Control", cc)
		}
		g.Calls = append(g.Calls, h)
	}
	rc := &httpclient.ResponseContext{GRPC: g}
	res := &result{
		out:                 []byte(`{"data":{"_entities":[{"__typename":"User","id":1}]}}`),
		httpResponseContext: rc,
		sentHeaders:         sent,
	}
	res.init(PostProcessingConfiguration{SelectResponseDataPath: []string{"data"}, SelectResponseErrorsPath: []string{"errors"}}, &FetchInfo{DataSourceName: "accounts"})
	return &Loader{ctx: ctx}, res
}

// collectGRPC runs the cache's collection of a gRPC fetch.
func collectGRPC(t *testing.T, loader *Loader, res *result) *preparedFetch {
	t.Helper()
	prepared := &preparedFetch{res: res, responseCacheKeys: []string{"k"}, responseCachePrivateKeys: []string{"pk"}}
	require.NoError(t, loader.responseCacheCollect(prepared))
	return prepared
}

func TestResponseCacheGRPC(t *testing.T) {
	t.Run("a fetch of one call is stored by that call's headers", func(t *testing.T) {
		loader, res := grpcLoader(t, http.Header{}, "max-age=60")
		prepared := collectGRPC(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, "k", prepared.responseCacheItems[0].Key)
		require.Equal(t, time.Minute, prepared.responseCacheItems[0].TTL)
	})

	t.Run("a fetch of one call with Authorization in the metadata sent is stored under the per-user key only", func(t *testing.T) {
		loader, res := grpcLoader(t, http.Header{}, "max-age=60")
		res.httpResponseContext.GRPC.Sent = http.Header{"Authorization": {"Bearer x"}}
		prepared := collectGRPC(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, "pk", prepared.responseCacheItems[0].Key)
	})

	t.Run("a fetch of several calls is not stored without a merge", func(t *testing.T) {
		loader, res := grpcLoader(t, http.Header{}, "max-age=60", "max-age=60")
		prepared := collectGRPC(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionUnmergedParts, res.responseCache.StoreDecision)
	})

	t.Run("a failed gRPC fetch is not cached", func(t *testing.T) {
		loader, res := grpcLoader(t, http.Header{}, "max-age=60")
		res.httpResponseContext.GRPC.OK = false
		prepared := collectGRPC(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionFetchFailed, res.responseCache.StoreDecision)
	})
}

func TestResponseCachePolicySent(t *testing.T) {
	wire := &http.Request{Header: http.Header{"Authorization": {"Bearer hook"}}}
	t.Run("an HTTP response is judged by the headers the loader sent, not ones a hook added on the way out", func(t *testing.T) {
		res := &result{sentHeaders: http.Header{}, httpResponseContext: &httpclient.ResponseContext{
			StatusCode: http.StatusOK,
			Response:   &http.Response{Request: wire},
		}}
		require.Empty(t, responseCachePolicySent(res).Get("Authorization"))
	})

	t.Run("a gRPC response is judged by the metadata sent", func(t *testing.T) {
		res := &result{sentHeaders: http.Header{}, httpResponseContext: &httpclient.ResponseContext{
			GRPC: &httpclient.GRPCResponse{OK: true, Sent: wire.Header},
		}}
		require.Equal(t, "Bearer hook", responseCachePolicySent(res).Get("Authorization"))
	})
}

// grpcVaryRequest is one gRPC request: its context metadata and built headers.
type grpcVaryRequest struct {
	md    []string
	built sentHeaders
}

// loader is a gRPC fetch of one call for r, sent as the datasource sends it.
func (r grpcVaryRequest) loader(t *testing.T, store caching.Cache, vary, body string) (*Loader, *preparedFetch) {
	t.Helper()
	base := context.Background()
	if len(r.md) > 0 {
		base = metadata.AppendToOutgoingContext(base, r.md...)
	}
	ctx := NewContext(base)
	ctx.SetResponseCache(ResponseCacheOptions{Store: store, DefaultTTL: 30 * time.Second})
	ctx.SubgraphHeadersBuilder = r.built
	call := http.Header{"Cache-Control": {"max-age=60"}}
	if vary != "" {
		call.Set("Vary", vary)
	}
	res := &result{
		out:         []byte(body),
		sentHeaders: http.Header(r.built),
		httpResponseContext: &httpclient.ResponseContext{GRPC: &httpclient.GRPCResponse{
			OK: true, Sent: httpclient.GRPCSentHeaders(base, http.Header(r.built)), Calls: []http.Header{call},
		}},
	}
	res.init(PostProcessingConfiguration{SelectResponseDataPath: []string{"data"}, SelectResponseErrorsPath: []string{"errors"}}, &FetchInfo{DataSourceName: "accounts"})
	prepared := &preparedFetch{
		item:              &FetchItem{Fetch: &SingleFetch{DataSourceIdentifier: grpcDataSourceIdentifier}},
		res:               res,
		responseCacheKeys: []string{"k"},
	}
	return &Loader{ctx: ctx}, prepared
}

// lookup is r's cache lookup: the body served, or "" on a miss.
func (r grpcVaryRequest) lookup(t *testing.T, store caching.Cache) string {
	t.Helper()
	loader, prepared := r.loader(t, store, "", "")
	if !loader.responseCacheLookup(prepared) {
		return ""
	}
	return string(prepared.res.out)
}

// store is r's miss: the subgraph answers body, varying on vary, and it is written.
func (r grpcVaryRequest) store(t *testing.T, store caching.Cache, vary, body string) caching.StoreDecision {
	t.Helper()
	loader, prepared := r.loader(t, store, vary, body)
	require.NoError(t, loader.responseCacheCollect(prepared))
	if len(prepared.responseCacheItems) > 0 {
		require.NoError(t, store.SetMany(context.Background(), prepared.responseCacheItems))
	}
	return prepared.res.responseCache.StoreDecision
}

func TestResponseCacheGRPCVaryMetadata(t *testing.T) {
	const en = `{"data":{"_entities":[{"__typename":"User","id":1,"lang":"en"}]}}`
	const fr = `{"data":{"_entities":[{"__typename":"User","id":1,"lang":"fr"}]}}`

	t.Run("context metadata a response varies on picks its variant", func(t *testing.T) {
		store := newTestCache()
		none := grpcVaryRequest{}
		french := grpcVaryRequest{md: []string{"accept-language", "fr"}}

		require.Equal(t, caching.StoreDecisionStored, none.store(t, store, "Accept-Language", en))
		require.Empty(t, french.lookup(t, store), "English is not served to fr")

		require.Equal(t, caching.StoreDecisionStored, french.store(t, store, "Accept-Language", fr))
		require.JSONEq(t, en, none.lookup(t, store))
		require.JSONEq(t, fr, french.lookup(t, store))
	})

	t.Run("context metadata and built headers digest as one merge", func(t *testing.T) {
		store := newTestCache()
		both := grpcVaryRequest{md: []string{"accept-language", "fr"}, built: sentHeaders{"Accept-Language": {"en"}}}
		built := grpcVaryRequest{built: sentHeaders{"Accept-Language": {"en"}}}

		require.Equal(t, caching.StoreDecisionStored, both.store(t, store, "Accept-Language", fr))
		require.Empty(t, built.lookup(t, store), "fr,en is not en")
		require.JSONEq(t, fr, both.lookup(t, store))
	})

	t.Run("repeated metadata values are not one comma-joined value", func(t *testing.T) {
		store := newTestCache()
		split := grpcVaryRequest{md: []string{"x-variant-bin", "a", "x-variant-bin", "b"}}
		joined := grpcVaryRequest{md: []string{"x-variant-bin", "a,b"}}

		require.Equal(t, caching.StoreDecisionStored, split.store(t, store, "X-Variant-Bin", en))
		require.Empty(t, joined.lookup(t, store), "[a,b] is not [a b]")
		require.Equal(t, caching.StoreDecisionStored, joined.store(t, store, "X-Variant-Bin", fr))
		require.JSONEq(t, en, split.lookup(t, store))
		require.JSONEq(t, fr, joined.lookup(t, store))
	})

	t.Run("absent metadata is not an empty value", func(t *testing.T) {
		store := newTestCache()
		absent := grpcVaryRequest{}
		empty := grpcVaryRequest{md: []string{"x-mode", ""}}

		require.Equal(t, caching.StoreDecisionStored, absent.store(t, store, "X-Mode", en))
		require.Empty(t, empty.lookup(t, store), "x-mode: \"\" is not absent")
		require.Equal(t, caching.StoreDecisionStored, empty.store(t, store, "X-Mode", fr))
		require.JSONEq(t, en, absent.lookup(t, store))
		require.JSONEq(t, fr, empty.lookup(t, store))
	})

	t.Run("Accept in context metadata is varied on, not exempt", func(t *testing.T) {
		store := newTestCache()
		a := grpcVaryRequest{md: []string{"accept", "a"}}
		b := grpcVaryRequest{md: []string{"accept", "b"}}

		require.Equal(t, caching.StoreDecisionStored, a.store(t, store, "Accept", en))
		require.JSONEq(t, en, a.lookup(t, store), "matching metadata still caches")
		require.Empty(t, b.lookup(t, store))
	})

	t.Run("metadata changed after lookup is not stored, Accept included", func(t *testing.T) {
		for _, name := range []string{"Accept", "Accept-Language"} {
			loader, prepared := grpcVaryRequest{}.loader(t, newTestCache(), name, en)
			// As an OnLoad hook or interceptor would: sent differs from what lookup saw.
			prepared.res.httpResponseContext.GRPC.Sent = http.Header{name: {"x"}}
			require.NoError(t, loader.responseCacheCollect(prepared))
			require.Empty(t, prepared.responseCacheItems, name)
			require.Equal(t, caching.StoreDecisionUnusableVary, prepared.res.responseCache.StoreDecision, name)
		}
	})

	t.Run("an HTTP fetch ignores context metadata", func(t *testing.T) {
		loader, prepared := grpcVaryRequest{md: []string{"accept-language", "fr"}}.loader(t, newTestCache(), "", "")
		prepared.item = &FetchItem{Fetch: &SingleFetch{DataSourceIdentifier: graphqlDataSourceIdentifier}}
		require.Equal(t, http.Header{}, loader.responseCacheLookupHeaders(fetchIsGRPC(prepared.item), http.Header{}))
	})
}
