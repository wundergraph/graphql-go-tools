package resolve

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/caching"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/httpclient"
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

// partsLoader is a gRPC fetch of several calls, one per part, all succeeded.
// Stored parts merge to a fixed policy of 15s, 10s for clients.
func partsLoader(t *testing.T, sent http.Header, parts ...string) (*Loader, *result, *partsMerge) {
	t.Helper()
	m := &partsMerge{merged: caching.CachePolicy{TTL: 15 * time.Second, ClientTTL: 10 * time.Second}}
	ctx := NewContext(context.Background())
	ctx.SetResponseCache(ResponseCacheOptions{Store: newTestCache(), DefaultTTL: 30 * time.Second, PrivateID: "u1", MergePolicies: m.merge})
	g := &httpclient.GRPCResponse{OK: true, Sent: sent}
	for _, cc := range parts {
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
	return &Loader{ctx: ctx}, res, m
}

func TestResponseCacheParts(t *testing.T) {
	collect := func(t *testing.T, loader *Loader, res *result) *preparedFetch {
		t.Helper()
		prepared := &preparedFetch{res: res, responseCacheKeys: []string{"k"}, responseCachePrivateKeys: []string{"pk"}}
		require.NoError(t, loader.responseCacheCollect(prepared))
		return prepared
	}

	t.Run("without Authorization the same parts are shared", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "s-maxage=20", "max-age=60")
		prepared := collect(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, "k", prepared.responseCacheItems[0].Key)
	})

	t.Run("the merge gets each part read alone, a lifetimeless directive at the fallback", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "public", "max-age=60")
		collect(t, loader, res)
		require.Len(t, m.parts, 2)
		require.Equal(t, 30*time.Second, m.parts[0].TTL)
		require.True(t, m.parts[0].Public)
		require.Equal(t, time.Minute, m.parts[1].TTL)
	})

	t.Run("with Authorization sent, the merge gets as private only the part that alone would be private", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{"Authorization": {"Bearer x"}}, "s-maxage=20", "max-age=60")
		collect(t, loader, res)
		require.False(t, m.parts[0].Private)
		require.True(t, m.parts[1].Private)
	})

	t.Run("an entry the merge made private is stored under the per-user key only", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "max-age=20", "max-age=60")
		m.merged.Private = true
		prepared := collect(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, "pk", prepared.responseCacheItems[0].Key)
	})

	t.Run("the entry stores the lifetimes and public flags the merge gave", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "public, max-age=60", "max-age=60")
		m.merged.AnyPublic = true
		prepared := collect(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		item := prepared.responseCacheItems[0]
		require.Equal(t, 15*time.Second, item.TTL)
		require.Equal(t, 10*time.Second, item.ClientTTL)
		require.False(t, item.Public)
		require.True(t, item.AnyPublic)
		require.False(t, item.SharedOnly)
		require.Equal(t, caching.StoreDecisionStored, res.responseCache.StoreDecision)
	})

	t.Run("a fetch of several parts is not stored without a merge", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "max-age=60", "max-age=60")
		loader.ctx.responseCache.mergePolicies = nil
		prepared := collect(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionUnmergedParts, res.responseCache.StoreDecision)
	})

	t.Run("a fetch of one call is stored without a merge", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "max-age=60")
		loader.ctx.responseCache.mergePolicies = nil
		prepared := collect(t, loader, res)
		require.Len(t, prepared.responseCacheItems, 1)
		require.Equal(t, time.Minute, prepared.responseCacheItems[0].TTL)
	})

	t.Run("of several parts not stored, the earliest reason in check order is kept and the merge is not asked", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "", "no-store", "max-age=60")
		prepared := collect(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionNoStore, res.responseCache.StoreDecision)
		require.Nil(t, m.parts)
	})

	t.Run("each part's own outcome is kept", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "public", "max-age=60", "no-store")
		collect(t, loader, res)
		require.Equal(t, []ResponseCachePart{
			{StoreDecision: caching.StoreDecisionStored, StoredTTL: 30 * time.Second},
			{StoreDecision: caching.StoreDecisionStored, StoredTTL: time.Minute},
			{StoreDecision: caching.StoreDecisionNoStore},
		}, res.responseCache.Parts)
	})

	t.Run("a part varying on everything is not stored on its own", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "public", "max-age=60")
		res.httpResponseContext.GRPC.Calls[1].Set("Vary", "*")
		collect(t, loader, res)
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
		collect(t, loader, res)
		require.Equal(t, caching.StoreDecisionNoEntity, res.responseCache.StoreDecision)
		require.Equal(t, []ResponseCachePart{
			{StoreDecision: caching.StoreDecisionNoEntity},
			{StoreDecision: caching.StoreDecisionNoEntity},
		}, res.responseCache.Parts)
	})

	t.Run("Authorization in the gRPC metadata sent makes a part private, though the loader did not send it", func(t *testing.T) {
		loader, res, m := partsLoader(t, http.Header{}, "s-maxage=20", "max-age=60")
		res.httpResponseContext.GRPC.Sent = http.Header{"Authorization": {"Bearer x"}}
		collect(t, loader, res)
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
		prepared := collect(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionNoDirective, res.responseCache.StoreDecision)
		require.Nil(t, m.parts)
	})

	t.Run("a failed gRPC fetch is not cached", func(t *testing.T) {
		loader, res, _ := partsLoader(t, http.Header{}, "max-age=60")
		res.httpResponseContext.GRPC.OK = false
		prepared := collect(t, loader, res)
		require.Empty(t, prepared.responseCacheItems)
		require.Equal(t, caching.StoreDecisionFetchFailed, res.responseCache.StoreDecision)
	})
}

func TestResponseInfoFromGRPC(t *testing.T) {
	part := http.Header{"Cache-Control": {"max-age=60"}}
	res := &result{httpResponseContext: &httpclient.ResponseContext{GRPC: &httpclient.GRPCResponse{
		OK:    true,
		Sent:  http.Header{"Authorization": {"Bearer x"}},
		Calls: []http.Header{part, {"Cache-Control": {"public"}}},
	}}}
	info := newResponseInfo(res)
	require.Zero(t, info.StatusCode)
	require.Nil(t, info.Request, "gRPC has no HTTP request")
	require.Equal(t, http.StatusOK, info.GRPC.DecisionStatus())
	require.Equal(t, []string{"max-age=60", "public"}, info.ResponseHeaders.Values("Cache-Control"), "every call's lines")
	info.GRPC.Calls[0].Set("Cache-Control", "no-store")
	require.Equal(t, "max-age=60", part.Get("Cache-Control"), "a reader gets its own copy")
}

// partsDataSource answers as a gRPC source of two calls.
type partsDataSource struct {
	*blockingDataSource
}

func (d *partsDataSource) Load(ctx context.Context, headers http.Header, input []byte) ([]byte, error) {
	d.waitForRelease()
	if rc := httpclient.GetResponseContext(ctx); rc != nil {
		rc.GRPC = &httpclient.GRPCResponse{
			OK:    true,
			Sent:  http.Header{"Authorization": {"Bearer ctx"}},
			Calls: []http.Header{{"Cache-Control": {"max-age=60"}}, {"Cache-Control": {"public"}}},
		}
	}
	return d.data, nil
}

func (d *partsDataSource) LoadWithFiles(ctx context.Context, headers http.Header, input []byte, files []*httpclient.FileUpload) ([]byte, error) {
	return d.Load(ctx, headers, input)
}

func TestResponseCachePartsSingleFlightFollower(t *testing.T) {
	t.Parallel()
	ds := &partsDataSource{blockingDataSource: newBlockingDataSource([]byte(`{"data":{"me":{"id":1}}}`))}
	fetchItem := newFetchItem(&FetchInfo{DataSourceName: "accounts", OperationType: ast.OperationTypeQuery})
	flight := NewSingleFlight(1)

	load := func(ctx context.Context) (*result, error) {
		loader := &Loader{ctx: NewContext(context.Background()), singleFlight: flight}
		ctx, rc := httpclient.InjectResponseContext(ctx)
		res := &result{}
		err := loader.loadByContext(ctx, ds, fetchItem, []byte(`{}`), res)
		res.httpResponseContext = rc
		return res, err
	}

	leaderDone := make(chan *result, 1)
	go func() {
		res, err := load(context.Background())
		require.NoError(t, err)
		leaderDone <- res
	}()
	<-ds.ready

	joined := &joinedCtx{Context: context.Background(), joined: make(chan struct{})}
	followerDone := make(chan *result, 1)
	go func() {
		res, err := load(joined)
		require.NoError(t, err)
		followerDone <- res
	}()
	<-joined.joined
	close(ds.release)

	leaderRes, followerRes := <-leaderDone, <-followerDone
	leader, follower := leaderRes.httpResponseContext, followerRes.httpResponseContext
	require.Equal(t, "Bearer ctx", responseCachePolicySent(leaderRes).Get("Authorization"))
	require.Equal(t, "Bearer ctx", responseCachePolicySent(followerRes).Get("Authorization"),
		"a follower judges privacy by the leader's request, as the leader does")
	require.Equal(t, leader.GRPC, follower.GRPC)
	follower.GRPC.Calls[0].Set("Cache-Control", "no-store")
	require.Equal(t, "max-age=60", leader.GRPC.Calls[0].Get("Cache-Control"), "a follower gets its own copy")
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

func TestGRPCResponseDecisionStatus(t *testing.T) {
	require.Equal(t, http.StatusOK, (&httpclient.GRPCResponse{OK: true}).DecisionStatus())
	require.Equal(t, http.StatusInternalServerError, (&httpclient.GRPCResponse{}).DecisionStatus())
	require.Nil(t, (*httpclient.GRPCResponse)(nil).Clone())
}

func TestOnFinishedOperationTypeOnlyForGRPC(t *testing.T) {
	run := func(rc *httpclient.ResponseContext) ast.OperationType {
		var got ast.OperationType
		ctx := NewContext(context.Background())
		ctx.LoaderHooks = &spyLoaderHooks{onFinished: func(ctx context.Context, _ DataSourceInfo, _ *ResponseInfo) {
			got = GetOperationTypeFromContext(ctx)
		}}
		l := &Loader{ctx: ctx, info: &GraphQLResponseInfo{OperationType: ast.OperationTypeMutation}}
		l.callOnFinished(&result{loaderHookContext: context.Background(), httpResponseContext: rc})
		return got
	}
	require.Equal(t, ast.OperationTypeMutation, run(&httpclient.ResponseContext{GRPC: &httpclient.GRPCResponse{OK: true}}))
	require.Equal(t, ast.OperationTypeQuery, run(&httpclient.ResponseContext{}), "non-gRPC unchanged")
	require.Equal(t, ast.OperationTypeQuery, run(nil), "non-gRPC unchanged")
}
