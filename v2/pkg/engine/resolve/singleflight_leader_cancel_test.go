package resolve

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/httpclient"
)

// ROUTER-1010: when the leader's client goes away, requests that waited on it
// must not get its failure. They run the work again instead.

const leaderCancelBody = `{"data":{"name":"Jens"}}`

// leaderCancelDataSource blocks its first load until the caller's ctx is done.
// It reports the cancel like an HTTP subgraph (an error),
// or with grpcStyle like the gRPC data source (an error body and no error).
// Closing release ends the first load with a timeout instead,
// like a per-subgraph client timeout while the request is alive.
// Later loads return the body at once.
type leaderCancelDataSource struct {
	grpcStyle bool
	entered   chan struct{}
	release   chan struct{}
	loads     atomic.Int32
}

func newLeaderCancelDataSource(grpcStyle bool) *leaderCancelDataSource {
	return &leaderCancelDataSource{grpcStyle: grpcStyle, entered: make(chan struct{}), release: make(chan struct{})}
}

func (d *leaderCancelDataSource) Load(ctx context.Context, _ http.Header, _ []byte) ([]byte, error) {
	if d.loads.Add(1) > 1 {
		return []byte(leaderCancelBody), nil
	}
	close(d.entered)
	select {
	case <-ctx.Done():
	case <-d.release:
		return nil, context.DeadlineExceeded
	}
	if d.grpcStyle {
		return []byte(`{"errors":[{"message":"rpc error: code = Canceled desc = context canceled"}]}`), nil
	}
	return nil, ctx.Err()
}

func (d *leaderCancelDataSource) LoadWithFiles(ctx context.Context, h http.Header, in []byte, _ []*httpclient.FileUpload) ([]byte, error) {
	return d.Load(ctx, h, in)
}

// cancelledRateLimiter blocks until the request's ctx is done and returns its error,
// like the router's Redis rate limiter when the client goes away.
type cancelledRateLimiter struct {
	entered chan struct{}
}

func (l *cancelledRateLimiter) RateLimitPreFetch(ctx *Context, _ *FetchInfo, _ json.RawMessage) (*RateLimitDeny, error) {
	close(l.entered)
	<-ctx.ctx.Done()
	return nil, ctx.ctx.Err()
}

func (l *cancelledRateLimiter) RenderResponseExtension(*Context, io.Writer) error {
	return nil
}

// doneHookCtx runs onDone once, on its first Done call.
type doneHookCtx struct {
	context.Context

	once   sync.Once
	onDone func()
}

func (c *doneHookCtx) Done() <-chan struct{} {
	c.once.Do(c.onDone)
	return c.Context.Done()
}

// doneHookLoaderHooks gives each fetch a doneHookCtx.
// In loadByContext, the first Done call is a follower's wait in the subgraph single flight.
type doneHookLoaderHooks struct {
	onDone func()
}

func (h *doneHookLoaderHooks) OnLoad(ctx context.Context, _ DataSourceInfo) context.Context {
	return &doneHookCtx{Context: ctx, onDone: h.onDone}
}

func (h *doneHookLoaderHooks) OnFinished(context.Context, DataSourceInfo, *ResponseInfo) {}

func nameQueryResponse(ds DataSource) *GraphQLResponse {
	return &GraphQLResponse{
		Info: &GraphQLResponseInfo{OperationType: ast.OperationTypeQuery},
		Fetches: SingleWithPath(&SingleFetch{
			FetchConfiguration: FetchConfiguration{
				DataSource: ds,
				PostProcessing: PostProcessingConfiguration{
					SelectResponseDataPath:   []string{"data"},
					SelectResponseErrorsPath: []string{"errors"},
				},
			},
			Info: &FetchInfo{DataSourceID: "users", DataSourceName: "users", OperationType: ast.OperationTypeQuery},
		}, "query"),
		Data: &Object{Fields: []*Field{{Name: []byte("name"), Value: &String{Path: []string{"name"}}}}},
	}
}

func newLeaderCancelRequest(parent context.Context, inboundDedup bool) *Context {
	ctx := NewContext(parent)
	ctx.Request.ID = 1010
	ctx.ExecutionOptions.DisableInboundRequestDeduplication = !inboundDedup
	return ctx
}

type resolveOutcome struct {
	body string
	err  error
}

func resolveAsync(r *Resolver, ctx *Context, response *GraphQLResponse) <-chan resolveOutcome {
	out := make(chan resolveOutcome, 1)
	go func() {
		buf := &bytes.Buffer{}
		_, err := r.ArenaResolveGraphQLResponse(ctx, response, buf)
		out <- resolveOutcome{body: buf.String(), err: err}
	}()
	return out
}

func waitOutcome(t *testing.T, out <-chan resolveOutcome) resolveOutcome {
	t.Helper()
	select {
	case got := <-out:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("request did not finish")
		return resolveOutcome{}
	}
}

// cancelInboundLeader starts a leader and waits until it blocks in entered.
// Then it adds one follower, cancels the leader and returns the follower's outcome.
func cancelInboundLeader(t *testing.T, r *Resolver, response *GraphQLResponse, entered <-chan struct{}, setupLeader func(*Context)) resolveOutcome {
	t.Helper()
	leaderParent, cancelLeader := context.WithCancel(t.Context())
	defer cancelLeader()
	leaderCtx := newLeaderCancelRequest(leaderParent, true)
	if setupLeader != nil {
		setupLeader(leaderCtx)
	}
	leaderOut := resolveAsync(r, leaderCtx, response)
	<-entered

	followerOut := resolveAsync(r, newLeaderCancelRequest(t.Context(), true), response)
	require.Eventually(t, func() bool {
		return r.inboundRequestSingleFlight.maxFollowers() > 0
	}, 3*time.Second, time.Millisecond)

	cancelLeader()
	waitOutcome(t, leaderOut)
	return waitOutcome(t, followerOut)
}

func TestInboundSingleFlight_LeaderCancelDuringFetch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		grpcStyle bool
	}{
		{name: "fetch returns an error"},
		{name: "fetch returns an error body", grpcStyle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := newLeaderCancelDataSource(tc.grpcStyle)
			got := cancelInboundLeader(t, newResolver(t.Context()), nameQueryResponse(ds), ds.entered, nil)

			require.NoError(t, got.err)
			require.Equal(t, leaderCancelBody, got.body)
			require.EqualValues(t, 2, ds.loads.Load(), "the follower runs the operation itself")
		})
	}
}

func TestInboundSingleFlight_LeaderCancelInRateLimiter(t *testing.T) {
	ds := &countingDataSource{}
	limiter := &cancelledRateLimiter{entered: make(chan struct{})}
	got := cancelInboundLeader(t, newResolver(t.Context()), nameQueryResponse(ds), limiter.entered, func(ctx *Context) {
		ctx.RateLimitOptions.Enable = true
		ctx.SetRateLimiter(limiter)
	})

	require.NoError(t, got.err)
	require.Equal(t, leaderCancelBody, got.body)
	require.EqualValues(t, 1, ds.loads.Load(), "the follower runs the operation itself")
}

// A follower whose own ctx is done does not join again when its leader is cancelled.
// join's select picks at random when both channels are ready, so the test repeats.
func TestInboundSingleFlight_CancelledFollowerDoesNotRejoin(t *testing.T) {
	response := &GraphQLResponse{Info: &GraphQLResponseInfo{OperationType: ast.OperationTypeQuery}}
	for range 64 {
		sf := NewRequestSingleFlight(1)
		lead, _, err := sf.join(newLeaderCancelRequest(t.Context(), true), response)
		require.NoError(t, err)
		require.NotNil(t, lead)

		followerParent, cancelFollower := context.WithCancel(t.Context())
		// join calls Done first in its wait, after the follower is counted.
		follower := &doneHookCtx{Context: followerParent, onDone: func() {
			cancelFollower()
			lead.abort(errDeduplicatedLeaderCancelled)
		}}
		gotLead, shared, err := sf.join(newLeaderCancelRequest(follower, true), response)

		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, gotLead, "a cancelled follower must not lead a new flight")
		require.Nil(t, shared)
	}
}

// Rendering does not watch ctx, so the body is complete once loading is done.
// A cancel after loading still shares it, and the follower does not run the operation.
func TestInboundSingleFlight_LeaderCancelAfterLoadingShares(t *testing.T) {
	ds := &countingDataSource{}
	r := newResolver(t.Context())
	response := nameQueryResponse(ds)

	leaderParent, cancelLeader := context.WithCancel(t.Context())
	defer cancelLeader()
	writer := newBlockingWriter()
	leaderErr := make(chan error, 1)
	go func() {
		_, err := r.ArenaResolveGraphQLResponse(newLeaderCancelRequest(leaderParent, true), response, writer)
		leaderErr <- err
	}()
	<-writer.Ready()

	followerOut := resolveAsync(r, newLeaderCancelRequest(t.Context(), true), response)
	require.Eventually(t, func() bool {
		return r.inboundRequestSingleFlight.maxFollowers() > 0
	}, 3*time.Second, time.Millisecond)

	cancelLeader()
	writer.Release()
	require.NoError(t, <-leaderErr)
	got := waitOutcome(t, followerOut)

	require.NoError(t, got.err)
	require.Equal(t, leaderCancelBody, got.body)
	require.EqualValues(t, 1, ds.loads.Load(), "the follower gets the leader's body")
}

// Inbound dedup is off here, so only the subgraph single flight joins the two requests.
func TestSubgraphSingleFlight_LeaderCancel(t *testing.T) {
	for _, tc := range []struct {
		name      string
		grpcStyle bool
		timeout   bool // the fetch times out while the leader's request is alive
		wantBody  string
		wantLoads int32
	}{
		{name: "fetch returns an error", wantBody: leaderCancelBody, wantLoads: 2},
		{name: "fetch returns an error body", grpcStyle: true, wantBody: leaderCancelBody, wantLoads: 2},
		{
			// A real failure is still shared, even one that looks like a leader's own deadline.
			name:      "fetch times out while the leader is alive",
			timeout:   true,
			wantBody:  `{"errors":[{"message":"Failed to fetch from Subgraph 'users' at Path 'query'."}],"data":null}`,
			wantLoads: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := newLeaderCancelDataSource(tc.grpcStyle)
			r := newResolver(t.Context())
			response := nameQueryResponse(ds)

			leaderParent, cancelLeader := context.WithCancel(t.Context())
			defer cancelLeader()
			leaderOut := resolveAsync(r, newLeaderCancelRequest(leaderParent, false), response)
			<-ds.entered

			waiting := make(chan struct{})
			followerCtx := newLeaderCancelRequest(t.Context(), false)
			followerCtx.LoaderHooks = &doneHookLoaderHooks{onDone: func() { close(waiting) }}
			followerOut := resolveAsync(r, followerCtx, response)
			<-waiting

			if tc.timeout {
				close(ds.release)
			} else {
				cancelLeader()
			}
			waitOutcome(t, leaderOut)
			got := waitOutcome(t, followerOut)

			require.NoError(t, got.err)
			require.Equal(t, tc.wantBody, got.body)
			require.EqualValues(t, tc.wantLoads, ds.loads.Load())
		})
	}
}

// A follower whose own ctx is done does not fetch again when its leader is cancelled.
// Its wait picks at random when both channels are ready, so the test repeats.
func TestSubgraphSingleFlight_CancelledFollowerDoesNotRefetch(t *testing.T) {
	for range 32 {
		ds := newLeaderCancelDataSource(false)
		r := newResolver(t.Context())
		response := nameQueryResponse(ds)

		leaderParent, cancelLeader := context.WithCancel(t.Context())
		leaderOut := resolveAsync(r, newLeaderCancelRequest(leaderParent, false), response)
		<-ds.entered

		followerParent, cancelFollower := context.WithCancel(t.Context())
		followerCtx := newLeaderCancelRequest(followerParent, false)
		// When the follower starts to wait, end both requests and let the leader finish,
		// so the wait sees both its own cancel and the leader's result.
		followerCtx.LoaderHooks = &doneHookLoaderHooks{onDone: func() {
			cancelFollower()
			cancelLeader()
			<-leaderOut
		}}
		waitOutcome(t, resolveAsync(r, followerCtx, response))

		require.EqualValues(t, 1, ds.loads.Load(), "a cancelled follower must not fetch again")
	}
}
