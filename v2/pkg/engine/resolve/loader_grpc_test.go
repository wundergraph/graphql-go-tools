package resolve

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/httpclient"
)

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

// grpcSource answers as a gRPC source of two calls.
type grpcSource struct {
	*blockingDataSource
}

func (d *grpcSource) Load(ctx context.Context, headers http.Header, input []byte) ([]byte, error) {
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

func (d *grpcSource) LoadWithFiles(ctx context.Context, headers http.Header, input []byte, files []*httpclient.FileUpload) ([]byte, error) {
	return d.Load(ctx, headers, input)
}

func TestGRPCSingleFlightFollower(t *testing.T) {
	t.Parallel()
	ds := &grpcSource{blockingDataSource: newBlockingDataSource([]byte(`{"data":{"me":{"id":1}}}`))}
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
