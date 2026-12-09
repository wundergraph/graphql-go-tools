package resolve

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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
