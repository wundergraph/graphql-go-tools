package resolve

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
)

// panicHooks panics in OnFinished once release is closed.
type panicHooks struct {
	entered chan struct{}
	release chan struct{}
}

func (h *panicHooks) OnLoad(ctx context.Context, _ DataSourceInfo) context.Context {
	close(h.entered)
	return ctx
}

func (h *panicHooks) OnFinished(context.Context, DataSourceInfo, *ResponseInfo) {
	<-h.release
	panic("hook failed")
}

func TestInboundSingleFlight_LeaderPanicReleasesFlight(t *testing.T) {
	ctrl := gomock.NewController(t)
	ds := NewMockDataSource(ctrl)
	ds.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]byte(`{"data":{"name":"Jens"}}`), nil).AnyTimes()

	response := &GraphQLResponse{
		Info: &GraphQLResponseInfo{OperationType: ast.OperationTypeQuery},
		Fetches: SingleWithPath(&SingleFetch{
			FetchConfiguration: FetchConfiguration{
				DataSource:     ds,
				PostProcessing: PostProcessingConfiguration{SelectResponseDataPath: []string{"data"}},
			},
			Info: &FetchInfo{DataSourceID: "users", DataSourceName: "users"},
		}, "query"),
		Data: &Object{Fields: []*Field{{Name: []byte("name"), Value: &String{Path: []string{"name"}}}}},
	}

	r := newResolver(t.Context())
	newCtx := func(hooks LoaderHooks) *Context {
		ctx := NewContext(t.Context())
		ctx.Request.ID = 42
		ctx.LoaderHooks = hooks
		return ctx
	}

	hooks := &panicHooks{entered: make(chan struct{}), release: make(chan struct{})}
	leaderPanic := make(chan any, 1)
	go func() {
		defer func() { leaderPanic <- recover() }()
		_, _ = r.ArenaResolveGraphQLResponse(newCtx(hooks), response, &bytes.Buffer{})
	}()
	<-hooks.entered

	followerErr := make(chan error, 1)
	go func() {
		_, err := r.ArenaResolveGraphQLResponse(newCtx(nil), response, &bytes.Buffer{})
		followerErr <- err
	}()
	require.Eventually(t, func() bool {
		return r.inboundRequestSingleFlight.maxFollowers() > 0
	}, 3*time.Second, 5*time.Millisecond)

	close(hooks.release)
	require.Equal(t, "hook failed", <-leaderPanic)

	select {
	case err := <-followerErr:
		require.ErrorIs(t, err, errDeduplicatedLeaderPanicked)
		require.NotContains(t, err.Error(), "hook failed", "the panic value stays out of followers' errors")
	case <-time.After(3 * time.Second):
		t.Fatal("follower still waiting on the panicked leader")
	}

	// The flight is gone: the same request leads again and resolves.
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		buf := &bytes.Buffer{}
		_, err := r.ArenaResolveGraphQLResponse(newCtx(nil), response, buf)
		done <- result{out: buf.String(), err: err}
	}()
	select {
	case res := <-done:
		require.NoError(t, res.err)
		require.Equal(t, `{"data":{"name":"Jens"}}`, res.out)
	case <-time.After(3 * time.Second):
		t.Fatal("request after the panic is wedged on the stale flight")
	}
}

// blockingFailAuthorizer fails once release is closed.
type blockingFailAuthorizer struct {
	entered chan struct{}
	release chan struct{}
}

func (a *blockingFailAuthorizer) AuthorizeFields(*Context, []GraphCoordinate) ([]AuthorizationDecision, error) {
	close(a.entered)
	<-a.release
	return nil, errors.New("authorizer failed")
}

func TestInboundSingleFlight_LeaderErrorReleasesFollowers(t *testing.T) {
	// This test guards the deferred lead.abort(err) in ArenaResolveGraphQLResponse.
	response := &GraphQLResponse{
		Info: &GraphQLResponseInfo{
			OperationType: ast.OperationTypeQuery,
			AuthorizationCoordinates: []AuthorizationCoordinate{
				{DataSourceID: "users", Coordinate: GraphCoordinate{TypeName: "Query", FieldName: "name"}},
			},
		},
		Data: &Object{Fields: []*Field{{Name: []byte("name"), Value: &String{Path: []string{"name"}}}}},
	}

	r := newResolver(t.Context())
	auth := &blockingFailAuthorizer{entered: make(chan struct{}), release: make(chan struct{})}
	leaderErr := make(chan error, 1)
	go func() {
		ctx := NewContext(t.Context())
		ctx.Request.ID = 43
		ctx.SetPreFetchFieldAuthorizer(auth)
		_, err := r.ArenaResolveGraphQLResponse(ctx, response, &bytes.Buffer{})
		leaderErr <- err
	}()
	<-auth.entered

	followerErr := make(chan error, 1)
	go func() {
		ctx := NewContext(t.Context())
		ctx.Request.ID = 43
		_, err := r.ArenaResolveGraphQLResponse(ctx, response, &bytes.Buffer{})
		followerErr <- err
	}()
	require.Eventually(t, func() bool {
		return r.inboundRequestSingleFlight.maxFollowers() > 0
	}, 3*time.Second, 5*time.Millisecond)

	close(auth.release)
	require.EqualError(t, <-leaderErr, "authorizer failed")
	select {
	case err := <-followerErr:
		require.EqualError(t, err, "authorizer failed")
	case <-time.After(3 * time.Second):
		t.Fatal("follower still waiting on the failed leader")
	}
}
