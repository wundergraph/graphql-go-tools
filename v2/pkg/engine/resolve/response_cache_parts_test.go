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

// partsLoader is a fetch answered by several responses, one per part, as a
// gRPC fetch of several calls is, with a 0 status and a 200 stand-in.
func partsLoader(t *testing.T, sent http.Header, parts ...string) (*Loader, *result) {
	t.Helper()
	ctx := NewContext(context.Background())
	ctx.SetResponseCache(ResponseCacheOptions{Store: newTestCache(), DefaultTTL: 30 * time.Second, PrivateID: "u1"})
	rc := &httpclient.ResponseContext{DecisionStatusCode: http.StatusOK, Response: &http.Response{Header: http.Header{}}}
	for _, cc := range parts {
		h := http.Header{}
		if cc != "" {
			h.Set("Cache-Control", cc)
		}
		rc.ResponseParts = append(rc.ResponseParts, h)
	}
	res := &result{
		out:                 []byte(`{"data":{"_entities":[{"__typename":"User","id":1}]}}`),
		httpResponseContext: rc,
		sentHeaders:         sent,
	}
	res.init(PostProcessingConfiguration{SelectResponseDataPath: []string{"data"}, SelectResponseErrorsPath: []string{"errors"}}, &FetchInfo{DataSourceName: "accounts"})
	return &Loader{ctx: ctx}, res
}

func TestResponseCacheParts(t *testing.T) {
	collect := func(t *testing.T, loader *Loader, res *result) *preparedFetch {
		t.Helper()
		prepared := &preparedFetch{res: res, responseCacheKeys: []string{"k"}, responseCachePrivateKeys: []string{"pk"}}
		require.NoError(t, loader.responseCacheCollect(prepared))
		return prepared
	}

	t.Run("without Authorization the same parts are shared", func(t *testing.T) {
		loader, res := partsLoader(t, http.Header{}, "s-maxage=20", "max-age=60")
		prepared := collect(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, "k", prepared.responseCacheItems[0].Key)
	})

	t.Run("a part with a lifetimeless directive caps the entry at the fallback", func(t *testing.T) {
		loader, res := partsLoader(t, http.Header{}, "public", "max-age=60")
		prepared := collect(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, 30*time.Second, prepared.responseCacheItems[0].TTL)
	})

	t.Run("with Authorization sent, a part that alone would be private makes the entry private", func(t *testing.T) {
		loader, res := partsLoader(t, http.Header{"Authorization": {"Bearer x"}}, "s-maxage=20", "max-age=60")
		prepared := collect(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, "pk", prepared.responseCacheItems[0].Key, "stored under the per-user key only")
		require.Equal(t, 20*time.Second, prepared.responseCacheItems[0].TTL)
	})

	t.Run("a shared-only part gives clients no lifetime", func(t *testing.T) {
		loader, res := partsLoader(t, http.Header{}, "public, s-maxage=20", "max-age=60")
		prepared := collect(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.True(t, prepared.responseCacheItems[0].SharedOnly)
		require.Zero(t, prepared.responseCacheItems[0].ClientTTL)
	})

	t.Run("a silent part keeps the entry from being stored", func(t *testing.T) {
		loader, res := partsLoader(t, http.Header{}, "", "max-age=60")
		prepared := collect(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionNoDirective, res.responseCache.StoreDecision)
	})

	t.Run("a 500 stand-in fails the fetch for the cache", func(t *testing.T) {
		loader, res := partsLoader(t, http.Header{}, "max-age=60")
		res.httpResponseContext.DecisionStatusCode = http.StatusInternalServerError
		prepared := collect(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionFetchFailed, res.responseCache.StoreDecision)
	})
}
