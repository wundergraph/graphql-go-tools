package resolve

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/caching"
)

// partsMerge records the parts it merges and returns merged.
type partsMerge struct {
	parts  []caching.CachePolicy
	merged caching.CachePolicy
}

func (m *partsMerge) merge(parts []caching.CachePolicy) caching.CachePolicy {
	m.parts = parts
	return m.merged
}

// partsLoader is grpcLoader with a merge: stored parts merge to a fixed
// policy of 15s, 10s for clients.
func partsLoader(t *testing.T, sent http.Header, parts ...string) (*Loader, *result, *partsMerge) {
	t.Helper()
	m := &partsMerge{merged: caching.CachePolicy{TTL: 15 * time.Second, ClientTTL: 10 * time.Second}}
	loader, res := grpcLoader(t, sent, parts...)
	loader.ctx.responseCache.mergePolicies = m.merge
	return loader, res, m
}

func TestResponseCacheParts(t *testing.T) {
	t.Run("without Authorization the same parts are shared", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "s-maxage=20", "max-age=60")
		prepared := collectGRPC(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, "k", prepared.responseCacheItems[0].Key)
	})

	t.Run("the merge gets each part read alone, a lifetimeless directive at the fallback", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "public", "max-age=60")
		collectGRPC(t, loader, res)
		require.Len(t, m.parts, 2)
		require.Equal(t, 30*time.Second, m.parts[0].TTL)
		require.True(t, m.parts[0].Public)
		require.Equal(t, time.Minute, m.parts[1].TTL)
	})

	t.Run("with Authorization sent, the merge gets as private only the part that alone would be private", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{"Authorization": {"Bearer x"}}, "s-maxage=20", "max-age=60")
		collectGRPC(t, loader, res)
		require.False(t, m.parts[0].Private)
		require.True(t, m.parts[1].Private)
	})

	t.Run("an entry the merge made private is stored under the per-user key only", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "max-age=20", "max-age=60")
		m.merged.Private = true
		prepared := collectGRPC(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, "pk", prepared.responseCacheItems[0].Key)
	})

	t.Run("the entry stores the lifetimes and public flags the merge gave", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "public, max-age=60", "max-age=60")
		m.merged.AnyPublic = true
		prepared := collectGRPC(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		item := prepared.responseCacheItems[0]
		require.Equal(t, 15*time.Second, item.TTL)
		require.Equal(t, 10*time.Second, item.ClientTTL)
		require.False(t, item.Public)
		require.True(t, item.AnyPublic)
		require.False(t, item.SharedOnly)
		require.Equal(t, caching.StoreDecisionStored, res.responseCache.StoreDecision)
	})

	t.Run("of several parts not stored, the earliest reason in check order is kept and the merge is not asked", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "", "no-store", "max-age=60")
		prepared := collectGRPC(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionNoStore, res.responseCache.StoreDecision)
		require.Nil(t, m.parts)
	})

	t.Run("each part's own outcome is kept", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "public", "max-age=60", "no-store")
		collectGRPC(t, loader, res)
		require.Equal(t, []ResponseCachePart{
			{StoreDecision: caching.StoreDecisionStored, StoredTTL: 30 * time.Second},
			{StoreDecision: caching.StoreDecisionStored, StoredTTL: time.Minute},
			{StoreDecision: caching.StoreDecisionNoStore},
		}, res.responseCache.Parts)
	})

	t.Run("an early part is aged by the wait for later ones", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "max-age=10", "max-age=60")
		now := time.Now()
		res.httpResponseContext.GRPC.Received = []time.Time{now.Add(-4 * time.Second), now}
		collectGRPC(t, loader, res)
		require.Len(t, m.parts, 2)
		require.InDelta(t, 6*time.Second, m.parts[0].TTL, float64(time.Second))
		require.InDelta(t, 6*time.Second, m.parts[0].ClientTTL, float64(time.Second))
		require.InDelta(t, time.Minute, m.parts[1].TTL, float64(time.Second))
	})

	t.Run("a part expired while later ones ran is not stored", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "max-age=1", "max-age=60")
		now := time.Now()
		res.httpResponseContext.GRPC.Received = []time.Time{now.Add(-1250 * time.Millisecond), now}
		prepared := collectGRPC(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionNoLifetime, res.responseCache.StoreDecision)
		require.Equal(t, caching.StoreDecisionNoLifetime, res.responseCache.Parts[0].StoreDecision)
		require.Nil(t, m.parts)
	})

	t.Run("a part varying on everything is not stored on its own", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "public", "max-age=60")
		res.httpResponseContext.GRPC.Calls[1].Set("Vary", "*")
		collectGRPC(t, loader, res)
		require.Equal(t, caching.StoreDecisionStored, res.responseCache.Parts[0].StoreDecision)
		require.Equal(t, caching.StoreDecisionUnusableVary, res.responseCache.Parts[1].StoreDecision)
	})

	t.Run("a response that does not match its keys stores no part", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "public", "max-age=60")
		res.out = []byte(`{"data":{"_entities":[{"__typename":"User","id":1},{"__typename":"User","id":2}]}}`)
		prepared := &preparedFetch{res: res, responseCacheKeys: []string{"k"}, responseCachePrivateKeys: []string{"pk"}}
		require.Error(t, loader.responseCacheCollect(prepared))
		require.Equal(t, []ResponseCachePart{
			{StoreDecision: caching.StoreDecisionInvalidResponse},
			{StoreDecision: caching.StoreDecisionInvalidResponse},
		}, res.responseCache.Parts)
	})

	t.Run("a response with no entity to store stores no part", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "public", "max-age=60")
		res.out = []byte(`{"data":{"_entities":[null]}}`)
		collectGRPC(t, loader, res)
		require.Equal(t, caching.StoreDecisionNoEntity, res.responseCache.StoreDecision)
		require.Equal(t, []ResponseCachePart{
			{StoreDecision: caching.StoreDecisionNoEntity},
			{StoreDecision: caching.StoreDecisionNoEntity},
		}, res.responseCache.Parts)
	})

	t.Run("Authorization in the gRPC metadata sent makes a part private, though the loader did not send it", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "s-maxage=20", "max-age=60")
		res.httpResponseContext.GRPC.Sent = http.Header{"Authorization": {"Bearer x"}}
		collectGRPC(t, loader, res)
		require.True(t, m.parts[1].Private)
	})

	t.Run("a part both varying on everything and private without a per-user key reports the Vary first, as a whole response does", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "private, max-age=30", "max-age=60")
		res.httpResponseContext.GRPC.Calls[0].Set("Vary", "*")
		prepared := &preparedFetch{res: res, responseCacheKeys: []string{"k"}}
		require.NoError(t, loader.responseCacheCollect(prepared))
		require.Equal(t, caching.StoreDecisionUnusableVary, res.responseCache.Parts[0].StoreDecision)
	})

	t.Run("a private part without a per-user key is not stored on its own", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "private, max-age=30", "max-age=60")
		prepared := &preparedFetch{res: res, responseCacheKeys: []string{"k"}}
		require.NoError(t, loader.responseCacheCollect(prepared))
		require.Equal(t, caching.StoreDecisionPrivateWithoutID, res.responseCache.Parts[0].StoreDecision)
		require.Equal(t, caching.StoreDecisionStored, res.responseCache.Parts[1].StoreDecision)
	})

	t.Run("a silent part keeps the entry from being stored", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "", "max-age=60")
		prepared := collectGRPC(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionNoDirective, res.responseCache.StoreDecision)
		require.Nil(t, m.parts)
	})

}

func TestHitLifetimesAnyPublic(t *testing.T) {
	require.True(t, hitLifetimesOf([]caching.Item{{Public: true}}).anyPublic, "a store that keeps only Public still says any public")
	require.True(t, hitLifetimesOf([]caching.Item{{AnyPublic: true}}).anyPublic)
	require.False(t, hitLifetimesOf([]caching.Item{{AnyPublic: true}, {}}).anyPublic, "every entry must have had a public response")

	res := &result{}
	hitLifetimesOf([]caching.Item{{AnyPublic: true, TTL: time.Minute}}).report(res)
	require.True(t, res.responseCache.AnyPublic)
	require.False(t, res.responseCache.Public)
}
