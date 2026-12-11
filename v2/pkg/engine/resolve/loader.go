package resolve

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	goerrors "errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"
	"github.com/cespare/xxhash/v2"
	"github.com/pkg/errors"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/sync/errgroup"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/caching"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/httpclient"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/errorcodes"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafebytes"
)

const (
	IntrospectionSchemaTypeDataSourceID     = "introspection__schema&__type"
	IntrospectionTypeFieldsDataSourceID     = "introspection__type__fields"
	IntrospectionTypeEnumValuesDataSourceID = "introspection__type__enumValues"
)

type LoaderHooks interface {
	// OnLoad is called before a fetch is executed.
	// The returned context is passed to OnFinished after the fetch completes.
	// OnLoad is not called when the fetch is skipped (e.g. null parent data, auth rejection).
	OnLoad(ctx context.Context, ds DataSourceInfo) context.Context
	// OnFinished is called after a fetch has been executed and the response has been processed and merged.
	// It is only called when OnLoad was called, i.e. when the fetch was not skipped.
	OnFinished(ctx context.Context, ds DataSourceInfo, info *ResponseInfo)
}

type DataSourceInfo struct {
	ID   string
	Name string
}

type ResponseInfo struct {
	StatusCode int
	Err        error
	// Request is the original request that was sent to the subgraph. This should only be used for reading purposes,
	// in order to ensure there aren't memory conflicts, and the body will be nil, as it was read already.
	Request *http.Request
	// ResponseHeaders contains a clone of the headers of the response from the subgraph.
	ResponseHeaders http.Header
	// ResponseCacheHit reports the fetch was served from the response cache rather than the subgraph.
	ResponseCacheHit bool
	// ResponseCacheTTL is the lowest lifetime left on the entries the fetch was served from. Non-negative TTLs are considered.
	// Use ResponseCacheHit to distinguish a cache hit with a zero TTL from a cache miss.
	ResponseCacheTTL time.Duration
	// ResponseCachePrivate reports that at least one entry the hit was served
	// from belongs to the requesting user, so the response is private.
	ResponseCachePrivate bool
	// ResponseCache is what the response cache did for the fetch.
	ResponseCache ResponseCacheInfo
	// RootFields are the coordinates the fetch resolves, for an entity fetch the
	// fields of the entity type. Shared with the plan, for reading only.
	RootFields []GraphCoordinate
	// This should be private as we do not want user's to access the raw responseBody directly
	responseBody []byte
}

//go:generate go tool stringer -type=ResponseCacheStatus -linecomment -output=response_cache_status_string.go

// ResponseCacheStatus is how much of a fetch the response cache answered.
type ResponseCacheStatus uint8

const (
	// ResponseCacheStatusNotCacheable is a fetch the cache was never asked about.
	ResponseCacheStatusNotCacheable ResponseCacheStatus = iota // not_cacheable
	ResponseCacheStatusMiss                                    // miss
	ResponseCacheStatusPartialHit                              // partial_hit
	ResponseCacheStatusHit                                     // hit
)

// ResponseCacheInfo is what the response cache did for a fetch.
type ResponseCacheInfo struct {
	Status ResponseCacheStatus
	// StoreDecision is what was decided for the response of a fetch that was sent.
	// The write itself happens after OnFinished, its failure is reported to OnError.
	StoreDecision caching.StoreDecision
	// StoredTTL is the lifetime the response is stored with, set when
	// StoreDecision is StoreDecisionStored.
	StoredTTL time.Duration
	// ClientTTL, Public and SharedOnly are what a client may be told of a hit:
	// the subgraph's max-age net of time cached, whether every entry said
	// public, and whether none gave a client lifetime (caching.Item.SharedOnly).
	ClientTTL  time.Duration
	Public     bool
	SharedOnly bool
	// KeysRequested and KeysFound count what the cache was asked for and answered.
	KeysRequested  int
	KeysFound      int
	LookupDuration time.Duration
}

func (r *ResponseInfo) GetResponseBody() string {
	return string(r.responseBody)
}

func newResponseInfo(res *result) *ResponseInfo {
	responseInfo := &ResponseInfo{
		StatusCode:           res.statusCode,
		Err:                  res.subgraphError,
		ResponseCacheHit:     res.responseCacheHit,
		ResponseCacheTTL:     res.responseCacheTTL,
		ResponseCachePrivate: res.responseCachePrivate,
		ResponseCache:        res.responseCache,
		RootFields:           res.rootFields,
		responseBody:         res.out,
	}
	if res.httpResponseContext != nil {
		// We're using the response.Request here, because the body will be nil (since the response was read) and won't
		// cause a memory leak.
		if res.httpResponseContext.Response != nil {
			if res.httpResponseContext.Response.Request != nil {
				responseInfo.Request = res.httpResponseContext.Response.Request
			}

			if res.httpResponseContext.Response.Header != nil {
				responseInfo.ResponseHeaders = res.httpResponseContext.Response.Header.Clone()
			}
		}

		if responseInfo.Request == nil {
			// In cases where the request errors, the response will be nil, and so we need to get the original request
			responseInfo.Request = res.httpResponseContext.Request
		}
	}

	return responseInfo
}

type result struct {
	postProcessing PostProcessingConfiguration
	// batchStats represents per-unique-batch-item merge targets.
	// Outer slice index corresponds to the unique representation index in the request batch,
	// and the inner slice contains all target values that should be merged with the response at that index.
	//
	// Example:
	// For 4 original items that deduplicate to 2 unique representations, we might have:
	// [
	//
	//	[item0, item2], // merge response[0] into item0 and item2
	//	[item1, item3], // merge response[1] into item1 and item3
	//
	// ]
	batchStats   [][]*astjson.Value
	fetchSkipped bool
	contextGroup bool

	statusCode int
	err        error
	// subgraphError is THIS fetch's own subgraph error (errors.Join of res.err and
	// the rendered SubgraphError/RateLimitError). Accumulated across the merge path
	// because a single fetch may record more than once. Read by newResponseInfo so
	// OnFinished reports only this fetch's error, not the request-wide aggregate.
	subgraphError error
	ds            DataSourceInfo

	authorizationRejected        bool
	authorizationRejectedReasons []string

	rateLimitRejected       bool
	rateLimitRejectedReason string

	// loaderHookContext is set by OnLoad during fetch execution.
	// It is nil when the fetch was skipped (e.g. null parent data, auth rejection),
	// in which case OnFinished must not be called.
	loaderHookContext context.Context

	httpResponseContext *httpclient.ResponseContext
	// sentHeaders is what the subgraph request went out with. The response
	// cache digests these for Vary, not a second call to the headers builder,
	// which need not answer the same twice.
	sentHeaders http.Header
	// sharedWireHeaders are the singleflight leader's wire headers, set on a follower.
	sharedWireHeaders http.Header
	// responseCacheHit and responseCacheTTL record that the fetch was served entirely from the cache
	// and the min lifetime left across its entries. Fetch-local, so the unlocked load phase is safe.
	responseCacheHit bool
	responseCacheTTL time.Duration
	// responseCacheFetchedAt is when the fetch's first lookup started.
	responseCacheFetchedAt time.Time
	// responseCachePrivate records that a hit was served, in whole or part,
	// from entries scoped to the requesting user.
	responseCachePrivate bool
	// responseCacheSurrogateKeys is what the fetch contributes to the cache tag
	// header, read back on a hit and computed on a miss.
	responseCacheSurrogateKeys []caching.SurrogateKey
	// responseCache is what the hooks are told the cache did for the fetch.
	responseCache ResponseCacheInfo
	rootFields    []GraphCoordinate
	// out is the subgraph response body
	out               []byte
	singleFlightStats *singleFlightStats
	tools             *batchEntityTools

	// multi is set on per-entry result views during MultiEntityFetch merging.
	multi *multiEntryMergeConfig

	parsed *astjson.Value
}

func (r *result) init(postProcessing PostProcessingConfiguration, info *FetchInfo) {
	r.postProcessing = postProcessing
	if info != nil {
		r.ds = DataSourceInfo{
			ID:   info.DataSourceID,
			Name: info.DataSourceName,
		}
		r.rootFields = info.RootFields
	}
}

// parsedResponse returns the response body as an astjson value. Multi entries
// reuse the response the parent parsed once; every other result parses its own
// res.out. The status-code fallback for a parse error stays with the caller.
func (r *result) parsedResponse(l *Loader) (*astjson.Value, error) {
	if r.multi != nil && r.multi.response != nil {
		return r.multi.response, nil
	}
	if r.parsed == nil {
		parsed, err := astjson.ParseBytesWithArena(l.jsonArena, r.out)
		if err != nil {
			return nil, err
		}
		r.parsed = parsed
	}
	return r.parsed, nil
}

// responseErrors returns the subgraph errors to merge for this result: a multi
// entry's pre-partitioned errors, otherwise the errors selected from the parsed
// response by SelectResponseErrorsPath.
func (r *result) responseErrors(response *astjson.Value) *astjson.Value {
	if r.multi != nil {
		return r.multi.errors
	}
	return response.Get(r.postProcessing.SelectResponseErrorsPath...)
}

// errorPathRoot is the leading path element the subgraph uses for this result:
// a multi entry's alias, or "_entities" for an ordinary entity fetch. It feeds
// getTaintedIndices and rewriteErrorPaths and decides alias hiding vs rewrite.
func (r *result) errorPathRoot() string {
	if r.multi != nil {
		return r.multi.alias
	}
	return "_entities"
}

// taintInfo is the FetchInfo used to compute tainted indices: a multi entry's
// own info, otherwise the fetch item's fetch info.
func (r *result) taintInfo(fetchItem *FetchItem) *FetchInfo {
	if r.multi != nil {
		return r.multi.info
	}
	return fetchItem.Fetch.FetchInfo()
}

// missingSingleEntityEntry distinguishes an omitted representation from [null].
func (r *result) missingSingleEntityEntry(responseData *astjson.Value) bool {
	return r.multi != nil && r.multi.originSingle &&
		responseData.Type() == astjson.TypeArray && len(responseData.GetArray()) == 0
}

func IsIntrospectionDataSource(dataSourceID string) bool {
	return dataSourceID == IntrospectionSchemaTypeDataSourceID || dataSourceID == IntrospectionTypeFieldsDataSourceID || dataSourceID == IntrospectionTypeEnumValuesDataSourceID
}

type Loader struct {
	// dataBuffer holds the shared response tree and its concurrency guard.
	dataBuffer *DataBuffer

	// authorization is set for the loader serving the primary response when pre-fetch field
	// authorization is enabled. It holds the up-front batch decisions that isFetchAuthorizedFromCache
	// reads to skip fetches serving only denied fields. It is nil for defer-group loaders, whose
	// denied fields are still nulled/errored during response resolution.
	authorization *FieldAuthorization

	// errors accumulates fetch-time errors for this Loader instance.
	// Each parallel defer group gets its own Loader (via NewLoader) and so its
	// own errors. All writes happen under dataBuffer.Lock() (arena not thread-safe).
	errors *astjson.Value

	// subgraphErrors accumulates this Loader's subgraph errors, keyed by subgraph
	// name, mirroring Context.subgraphErrors. Written only from mergeResult (serial
	// within a Loader) and flushed into l.ctx.subgraphErrors once after the fetch
	// tree resolves (see appendSubgraphErrorsToContext). Keeps concurrent fetch execution off
	// the shared Context map.
	subgraphErrors map[string]error

	// subgraphExtensions - accumulates extensions returned from each subgraph call
	subgraphExtensions []*astjson.Object

	// skipValueCompletion is set when a response has errors but no data
	// and apolloCompatibilityValueCompletionInExtensions is enabled.
	// Read back by the caller after ResolveFetchNode.
	skipValueCompletion bool

	// Apollo compatibility flags — copied from ResolvableOptions in NewLoader.
	// Replaces reading l.resolvable.options at fetch time.
	apolloCompatibilitySuppressFetchErrors         bool
	apolloCompatibilityValueCompletionInExtensions bool

	// ctx is the shared request Context. It is safe to read, but must not be
	// written to: fetches run concurrently and the Context is not synchronized.
	ctx  *Context
	info *GraphQLResponseInfo

	propagateSubgraphErrors           bool
	propagateSubgraphStatusCodes      bool
	subgraphErrorPropagationMode      SubgraphErrorPropagationMode
	rewriteSubgraphErrorPaths         bool
	omitSubgraphErrorLocations        bool
	omitSubgraphErrorExtensions       bool
	attachServiceNameToErrorExtension bool

	allowAllErrorExtensionFields bool
	allowedErrorExtensionFields  map[string]struct{}
	defaultErrorExtensionCode    string

	allowedSubgraphErrorFields map[string]struct{}

	apolloRouterCompatibilitySubrequestHTTPError bool

	propagateFetchReasons bool

	allowCustomExtensionProperties bool

	validateRequiredExternalFields bool

	taintedObjs taintedObjects

	erroredFetchIDs map[int]struct{}
	// Response objects left unresolved by a context group, keyed by fetch ID.
	// Deferred loaders share this map under their DataBuffer lock.
	failedContextTargets map[int]taintedObjects
	// contextFetches reports whether the request has contextual fetches.
	contextFetches bool
	// contextMarks are derived for a plan without postprocess marks. Deferred loaders share them read-only.
	contextMarks *ContextWriteMarks

	// jsonArena is the arena for JSON allocation, supplied by the Resolver.
	// Not thread safe — only use from the main goroutine.
	// Don't Reset or Release; the Resolver handles this.
	//
	// IMPORTANT: All astjson *Value nodes returned by ParseWithArena,
	// ParseBytesWithArena, StringValue, etc. live on this arena.
	// Never store heap-allocated *Value into an arena-owned container —
	// the GC cannot trace pointers inside arena (noscan) memory, so
	// a heap *Value could be collected while still referenced.
	jsonArena arena.Arena

	// singleFlight is the SubgraphRequestSingleFlight object shared across all client requests.
	// It's thread safe and can be used to de-duplicate subgraph requests.
	singleFlight *SubgraphRequestSingleFlight
}

func (l *Loader) Free() {
	l.info = nil
	l.ctx = nil
	l.taintedObjs = nil
	l.erroredFetchIDs = nil
	l.failedContextTargets = nil
	l.contextMarks = nil
	l.subgraphErrors = nil
}

func (l *Loader) LoadGraphQLResponseData(ctx *Context, response *GraphQLResponse) (err error) {
	l.Init(ctx, response.Info)
	l.initContextMarks(response.Fetches)
	defer l.appendSubgraphErrorsToContext()
	// Start with fresh request-owned traces. Fetches append to them under the DataBuffer lock.
	ctx.fetchTraces = nil
	ctx.initFetchTraces()

	return l.ResolveFetchNode(response.Fetches)
}

func (l *Loader) Init(ctx *Context, responseInfo *GraphQLResponseInfo) {
	l.errors = nil
	l.skipValueCompletion = false
	l.subgraphErrors = nil
	l.ctx = ctx
	l.info = responseInfo
	l.taintedObjs = make(taintedObjects)
	l.erroredFetchIDs = nil
	l.failedContextTargets = nil
	l.contextFetches = responseInfo != nil && responseInfo.HasContextFetches
	l.contextMarks = nil
}

func (l *Loader) ensureErrorsInitialized() {
	if l.errors == nil {
		l.errors = astjson.ArrayValue(l.jsonArena)
	}
}

func (l *Loader) ResolveFetchNode(node *FetchTreeNode) error {
	return l.resolveFetchNodeWithCtx(l.ctx.ctx, node)
}

func (l *Loader) resolveFetchNodeWithCtx(ctx context.Context, node *FetchTreeNode) error {
	if node == nil {
		return nil
	}
	switch node.Kind {
	case FetchTreeNodeKindSingle:
		return l.resolveSingle(ctx, node.Item)
	case FetchTreeNodeKindSequence:
		return l.resolveSerial(ctx, node.ChildNodes)
	case FetchTreeNodeKindParallel:
		return l.resolveParallel(ctx, node.ChildNodes)
	default:
		return nil
	}
}

func (l *Loader) resolveParallel(ctx context.Context, nodes []*FetchTreeNode) error {
	// Plain errgroup.Group (NOT errgroup.WithContext)
	// as parallel fetches runs independently
	var g errgroup.Group
	for i := range nodes {
		node := nodes[i]
		g.Go(func() error {
			// Propagate genuine processing errors (e.g. result merge failures,
			// pre-fetch validation errors) so they surface as a top-level error,
			// matching the serial execution path. Recoverable subgraph fetch
			// errors are recorded into the response during the merge phase and
			// return nil, so they never reach here. A plain errgroup.Group (no
			// context) does not cancel siblings on error, so returning here does
			// not interrupt the rest of the parallel group; they run to completion.
			return l.resolveFetchNodeWithCtx(ctx, node)
		})
	}
	if err := g.Wait(); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

func (l *Loader) resolveSerial(ctx context.Context, nodes []*FetchTreeNode) error {
	for i := range nodes {
		err := l.resolveFetchNodeWithCtx(ctx, nodes[i])
		if err != nil {
			return errors.WithStack(err)
		}
	}
	return nil
}

func (l *Loader) preparePhase(item *FetchItem) (*preparedFetch, error) {
	l.dataBuffer.Lock()
	defer l.dataBuffer.Unlock()

	blocked, skip := l.failedDependencyTargetsLocked(item)
	if skip {
		return nil, nil
	}
	// Each entry of a merged fetch selects its own targets. Its parent has no response path.
	if _, multi := item.Fetch.(*MultiEntityFetch); multi {
		return l.prepareItems(item, nil, nil)
	}
	items := l.selectItemsForPath(item.FetchPath, blocked)
	if len(blocked) > 0 && len(items) == 0 {
		return nil, nil
	}
	return l.prepareItems(item, items, nil)
}

func (l *Loader) prepareItems(item *FetchItem, items []*astjson.Value, vars *astjson.Value) (*preparedFetch, error) {
	res := &result{contextGroup: vars != nil}
	prepared := &preparedFetch{
		contextVariables: vars,
		item:             item,
		items:            items,
		res:              res,
	}
	switch fetch := item.Fetch.(type) {
	case *SingleFetch:
		err := l.prepareSingleFetch(item, fetch, items, res, prepared)
		return prepared, err
	case *EntityFetch:
		err := l.prepareEntityFetch(item, fetch, items, res, prepared)
		return prepared, err
	case *BatchEntityFetch:
		prepared.batchFetch = true
		err := l.prepareBatchEntityFetch(item, fetch, items, res, prepared)
		return prepared, err
	case *MultiEntityFetch:
		err := l.prepareMultiEntityFetch(item, fetch, res, prepared)
		return prepared, err
	default:
		return nil, nil
	}
}

func (l *Loader) loadPhase(ctx context.Context, prepared *preparedFetch) error {
	if prepared.skipLoad {
		return nil
	}
	// A merged fetch resolves its cache per entry, and that reshapes the request,
	// so it happens here rather than on the whole-fetch path below.
	if prepared.multiAssembly != nil {
		if served, err := l.applyMultiEntityResponseCache(ctx, prepared); served || err != nil {
			// If either every entry was warm or there was an error, we can return early.
			return errors.WithStack(err)
		}
	}

	if l.responseCacheLookup(prepared) {
		// OnLoad is called before a fetch is executed.
		// When we hit the response cache, we don't execute the fetch but we still want to call the hooks.
		if l.ctx.LoaderHooks != nil {
			// The loaderHookContext must be set to allow the logic to call OnFinished.
			prepared.res.loaderHookContext = l.ctx.LoaderHooks.OnLoad(ctx, prepared.res.ds)
		}

		prepared.responseCacheHit = true
		if prepared.trace != nil {
			prepared.trace.LoadSkipped = true
		}
		return nil
	}

	if l.responseCacheRefuse(prepared.res) {
		l.recordFailedFetch(prepared)
		return nil
	}

	l.executeSourceLoad(ctx, prepared.item, prepared.source, prepared.input, prepared.res, prepared.trace)
	if prepared.res.err != nil {
		// TODO: for a MultiEntityFetch this marks all entries as failed,
		//   including the ones served from the response cache.
		//   Their dependents are then skipped and their fields stay null without an error.
		//   Mark only the entries that were sent.
		l.recordFailedFetch(prepared)
	}

	// The response is not read here: this phase runs unlocked and concurrently
	// across parallel fetches, and parsing it would allocate on the arena
	// without holding the data lock. The response cache collects its entities in
	// the merge phase instead, off the parse the merge already pays for.
	return nil
}

func (l *Loader) mergePhase(prepared *preparedFetch) error {
	l.dataBuffer.Lock()
	defer l.dataBuffer.Unlock()

	if prepared.multiEntries != nil {
		return l.mergeMultiEntityResult(prepared)
	}

	if err := l.responseCacheCollect(prepared); err != nil {
		l.reportResponseCacheError(ResponseCacheOperationCollect, prepared.res.ds.Name, fmt.Errorf("response cache collect error: %w", err))
	}
	l.responseCacheMergeSurrogateKeys(prepared.res)

	err := l.mergeResult(prepared.item, prepared.res, prepared.items, prepared.item.Fetch.Dependencies().FetchID)
	l.callOnFinished(prepared.res)
	return err
}

func (l *Loader) resolveSingle(ctx context.Context, item *FetchItem) error {
	if item == nil {
		return nil
	}
	if bindings := fetchContextBindings(item.Fetch); len(bindings) > 0 {
		return l.resolveContextGroups(ctx, item, bindings)
	}
	prepared, err := l.preparePhase(item)
	return l.executePrepared(ctx, prepared, err)
}
func (l *Loader) executePrepared(ctx context.Context, prepared *preparedFetch, err error) error {
	if prepared != nil {
		defer func() {
			batchEntityToolPool.Put(prepared.res.tools)
		}()
	}
	if err != nil {
		return errors.WithStack(err)
	}
	if prepared == nil {
		return nil
	}
	if err := l.loadPhase(ctx, prepared); err != nil {
		return errors.WithStack(err)
	}
	err = l.mergePhase(prepared)
	// After mergePhase released the data lock: the cache round trip must not
	// hold up the fetches waiting on it. Runs regardless of the merge outcome,
	// matching the store that used to sit in the load phase.
	written, writeErr := l.responseCacheFlush(prepared)
	l.setResponseCacheTrace(prepared, written, writeErr)
	return err
}

type preparedFetch struct {
	contextVariables *astjson.Value
	item             *FetchItem
	items            []*astjson.Value
	res              *result
	source           DataSource
	input            []byte
	trace            *DataSourceLoadTrace
	skipLoad         bool
	batchFetch       bool

	responseCacheKeys []string

	responseCachePrivateKeys []string

	// responseCacheFound is round one of the lookup, so a write after a miss
	// keeps the sets its records held.
	responseCacheFound map[string]caching.Item

	// responseCacheVariantServed is the variant body each record was served
	// from, by record key; kept for the trace only.
	responseCacheVariantServed map[string]caching.Item

	isRootFetchCache bool

	// responseCacheHit is set when the fetch was answered entirely from the cache.
	responseCacheHit bool

	responseCacheItems []caching.Item
	// responseCacheCollectedAt is when the items' TTLs were taken.
	responseCacheCollectedAt time.Time

	multiEntries []preparedMultiEntry

	// multiAssembly is set for a MultiEntityFetch whose request will be sent: the
	// material the load phase needs to rebuild it once the response-cache lookup
	// has switched the warm entries off.
	multiAssembly *multiAssembly
}

// Carry failed targets through the dependency chain. An independent fetch at
// the same response path can still use all of its targets.
func (l *Loader) failedDependencyTargetsLocked(item *FetchItem) (blocked taintedObjects, skip bool) {
	if len(l.erroredFetchIDs) == 0 && len(l.failedContextTargets) == 0 {
		return nil, false
	}
	deps := item.Fetch.Dependencies()
	if deps == nil {
		return nil, false
	}
	for _, id := range deps.DependsOnFetchIDs {
		if _, failed := l.erroredFetchIDs[id]; failed {
			l.erroredFetchIDs[deps.FetchID] = struct{}{}
			return nil, true
		}
		targets := l.failedContextTargets[id]
		if len(targets) == 0 {
			continue
		}
		if blocked == nil {
			blocked = make(taintedObjects)
		}
		maps.Copy(blocked, targets)
	}
	if blocked != nil {
		l.failedContextTargets[deps.FetchID] = blocked
	}
	return blocked, false
}

func (l *Loader) recordFailedFetch(prepared *preparedFetch) {
	l.dataBuffer.Lock()
	defer l.dataBuffer.Unlock()
	deps := prepared.item.Fetch.Dependencies()
	if deps == nil {
		return
	}
	id := deps.FetchID
	if prepared.contextVariables == nil {
		if l.erroredFetchIDs == nil {
			l.erroredFetchIDs = make(map[int]struct{})
		}
		l.erroredFetchIDs[id] = struct{}{}
		return
	}
	l.recordContextTargetsLocked(id, prepared.items)
}

func (l *Loader) recordContextTargetsLocked(id int, items []*astjson.Value) {
	if l.failedContextTargets == nil {
		l.failedContextTargets = make(map[int]taintedObjects)
	}
	targets := l.failedContextTargets[id]
	if targets == nil {
		targets = make(taintedObjects)
		l.failedContextTargets[id] = targets
	}
	for _, obj := range items {
		targets.add(obj)
	}
}

func (l *Loader) callOnFinished(res *result) {
	if l.ctx.LoaderHooks != nil && res.loaderHookContext != nil {
		l.ctx.LoaderHooks.OnFinished(res.loaderHookContext, res.ds, newResponseInfo(res))
	}
}

// recordSubgraphError is the Loader-local analog of Context.appendSubgraphErrors: it keeps
// the error on res (for OnFinished) and in l.subgraphErrors, which appendSubgraphErrorsToContext later
// merges into the Context.
func (l *Loader) recordSubgraphError(res *result, errs ...error) {
	joined := goerrors.Join(errs...)
	res.subgraphError = goerrors.Join(res.subgraphError, joined)
	if l.subgraphErrors == nil {
		l.subgraphErrors = make(map[string]error)
	}
	l.subgraphErrors[res.ds.Name] = goerrors.Join(l.subgraphErrors[res.ds.Name], joined)
}

// appendSubgraphErrorsToContext merges this Loader's accumulated subgraph errors into the
// shared Context, preserving Context.appendSubgraphErrors' per-name errors.Join
// semantics. Call once after the fetch tree has resolved, on a single goroutine
// (or under the DataBuffer lock for concurrent defer groups).
func (l *Loader) appendSubgraphErrorsToContext() {
	for name, err := range l.subgraphErrors {
		l.ctx.appendSubgraphErrors(DataSourceInfo{Name: name}, err)
	}
}

func (l *Loader) selectItemsForPath(path []FetchItemPathElement, blocked taintedObjects) []*astjson.Value {
	// Preserve the zero-copy list path for an ordinary entity batch.
	root := l.dataBuffer.Get()
	if len(blocked) == 0 {
		if len(path) == 0 {
			return l.taintedObjs.filterOutTainted([]*astjson.Value{root})
		}
		if len(path) == 1 && isItemAllowedByTypename(root, path[0].TypeNames) {
			if field := root.Get(path[0].Path...); field != nil && field.Type() == astjson.TypeArray {
				items := field.GetArray()
				if !slices.ContainsFunc(items, func(item *astjson.Value) bool { return item.Type() == astjson.TypeArray }) {
					return l.taintedObjs.filterOutTainted(items)
				}
			}
		}
	}
	if len(blocked) == 0 {
		if items, flat := l.selectFlatItems(root, path); flat {
			return l.taintedObjs.filterOutTainted(items)
		}
	}
	var items []*astjson.Value
	l.walkFetchPath(path, blocked, false, func(obj *astjson.Value, _ []*astjson.Value) {
		items = arena.SliceAppend(l.jsonArena, items, obj)
	})
	return items
}

// selectFlatItems selects the merge targets level by level. It reports false for a
// nested list, because only walkFetchPath descends into list elements that are lists.
func (l *Loader) selectFlatItems(root *astjson.Value, path []FetchItemPathElement) ([]*astjson.Value, bool) {
	items := arena.AllocateSlice[*astjson.Value](l.jsonArena, 1, 1)
	items[0] = root
	for i := range path {
		if len(items) == 0 {
			break
		}
		items = selectItems(l.jsonArena, items, path[i])
		if slices.ContainsFunc(items, func(item *astjson.Value) bool { return item.Type() == astjson.TypeArray }) {
			return nil, false
		}
	}
	return items, true
}

func selectItems(a arena.Arena, items []*astjson.Value, element FetchItemPathElement) []*astjson.Value {
	if len(items) == 0 {
		return nil
	}
	if len(element.Path) == 0 {
		return items
	}

	if len(items) == 1 {
		if !isItemAllowedByTypename(items[0], element.TypeNames) {
			return nil
		}

		field := items[0].Get(element.Path...)
		if field == nil {
			return nil
		}
		if field.Type() == astjson.TypeArray {
			return field.GetArray()
		}
		return []*astjson.Value{field}
	}
	selected := arena.AllocateSlice[*astjson.Value](a, 0, len(items))
	for _, item := range items {
		if !isItemAllowedByTypename(item, element.TypeNames) {
			continue
		}
		field := item.Get(element.Path...)
		if field == nil {
			continue
		}
		if field.Type() == astjson.TypeArray {
			selected = arena.SliceAppend(a, selected, field.GetArray()...)
			continue
		}
		selected = arena.SliceAppend(a, selected, field)
	}
	return selected
}

// A field contributes one ancestor, regardless of how many list wrappers it
// has. Both ordinary fetches and context groups visit the same merge targets.
func (l *Loader) walkFetchPath(path []FetchItemPathElement, blocked taintedObjects, keepAncestors bool, visit func(*astjson.Value, []*astjson.Value)) {
	var ancestors []*astjson.Value
	if keepAncestors {
		depth := 1
		for _, el := range path {
			depth += len(el.Path)
		}
		ancestors = make([]*astjson.Value, 0, depth)
	}
	var walk func(*astjson.Value, []FetchItemPathElement, int, []*astjson.Value)
	walk = func(obj *astjson.Value, path []FetchItemPathElement, field int, ancestors []*astjson.Value) {
		if _, failed := blocked[obj]; failed {
			return
		}
		if obj != nil && obj.Type() == astjson.TypeArray {
			for _, child := range obj.GetArray() {
				walk(child, path, field, ancestors)
			}
			return
		}
		if keepAncestors {
			ancestors = append(ancestors, obj)
		}
		for len(path) > 0 {
			el := path[0]
			if field == 0 && !isItemAllowedByTypename(obj, el.TypeNames) {
				return
			}
			if field < len(el.Path) {
				if child := obj.Get(el.Path[field]); child != nil {
					walk(child, path, field+1, ancestors)
				}
				return
			}
			path = path[1:]
			field = 0
		}
		if obj != nil && len(blocked) > 0 && blocked.isTainted(obj, 0) {
			// A fetch on a parent may require data from the failed child. Its
			// own dependents must skip that parent as well.
			blocked.add(obj)
			return
		}
		if obj != nil && len(l.taintedObjs) > 0 && l.taintedObjs.isTainted(obj, 0) {
			return
		}
		visit(obj, ancestors)
	}
	walk(l.dataBuffer.Get(), path, 0, ancestors)
}

func isItemAllowedByTypename(obj *astjson.Value, typeNames []string) bool {
	if len(typeNames) == 0 {
		return true
	}
	if obj == nil || obj.Type() != astjson.TypeObject {
		return true
	}
	__typeName := obj.GetStringBytes("__typename")
	if __typeName == nil {
		return true
	}

	__typeNameStr := string(__typeName)
	return slices.Contains(typeNames, __typeNameStr)
}

func (l *Loader) itemsData(items []*astjson.Value) *astjson.Value {
	if len(items) == 0 {
		return astjson.NullValue
	}
	if len(items) == 1 {
		return items[0]
	}
	// previously, we used: l.resolvable.astjsonArena.NewArray()
	// however, itemsData can be called concurrently, so this might result in a race
	arr := astjson.MustParseBytes([]byte(`[]`))
	for i, item := range items {
		arr.SetArrayItem(nil, i, item)
	}
	return arr
}

type ErrMergeResult struct {
	Subgraph string
	Reason   error
	Path     string
}

func (e ErrMergeResult) Error() string {
	if errors.Is(e.Reason, astjson.ErrMergeDifferingArrayLengths) {
		if e.Path == "" {
			return fmt.Sprintf("unable to merge results from subgraph %s: differing array lengths", e.Subgraph)
		}
		return fmt.Sprintf("unable to merge results from subgraph '%s' at path '%s': differing array lengths", e.Subgraph, e.Path)
	}
	if errors.Is(e.Reason, astjson.ErrMergeDifferentTypes) {
		if e.Path == "" {
			return fmt.Sprintf("unable to merge results from subgraph %s: differing types", e.Subgraph)
		}
		return fmt.Sprintf("unable to merge results from subgraph '%s' at path '%s': differing types", e.Subgraph, e.Path)
	}
	return "unable to merge results from subgraph " + e.Subgraph
}

func (l *Loader) setSkipErrors(res *result, items []*astjson.Value) {
	trueValue := astjson.TrueValue(l.jsonArena)
	skipErrorsPath := make([]string, len(res.postProcessing.MergePath)+1)
	copy(skipErrorsPath, res.postProcessing.MergePath)
	skipErrorsPath[len(skipErrorsPath)-1] = "__skipErrors"
	for _, item := range items {
		astjson.SetValue(l.jsonArena, item, trueValue, skipErrorsPath...)
	}
}

func (l *Loader) mergeResult(fetchItem *FetchItem, res *result, items []*astjson.Value, fetchID int) error {
	contextFetches := l.contextFetches
	// A failed request or unusable response supplies no context values. Keep its
	// targets scoped to this producer's dependents, including subsequent patches.
	unavailable := func(rendered error) error {
		if contextFetches {
			l.recordContextTargetsLocked(fetchID, items)
		}
		return rendered
	}
	if res.err != nil {
		reason := failedToFetchNoReason
		if goerrors.Is(res.err, ErrResponseCacheOnlyIfCached) {
			reason = ErrResponseCacheOnlyIfCached.Error()
		}
		return unavailable(l.renderErrorsFailedToFetch(fetchItem, res, reason))
	}
	if res.authorizationRejected {
		err := l.renderAuthorizationRejectedErrors(fetchItem, res)
		if err != nil {
			return err
		}
		l.setSkipErrors(res, items)
		return unavailable(nil)
	}
	if res.rateLimitRejected {
		err := l.renderRateLimitRejectedErrors(fetchItem, res)
		if err != nil {
			return err
		}
		l.setSkipErrors(res, items)
		return unavailable(nil)
	}
	if res.fetchSkipped {
		return nil
	}
	// A multi entry served from the response cache has no bytes of its own: its
	// entities are already in the document the parent handed it.
	if len(res.out) == 0 && (res.multi == nil || res.multi.response == nil) {
		return unavailable(l.renderErrorsFailedToFetch(fetchItem, res, emptyGraphQLResponse))
	}
	// astjson.ParseBytesWithArena copies bytes onto the arena internally,
	// tying the byte lifecycle to the arena and preventing GC-related segfaults.
	// Multi entries share a response parsed once by the parent.
	response, err := res.parsedResponse(l)
	if err != nil {
		// Fall back to status code if parsing fails and non-2XX
		if (res.statusCode > 0 && res.statusCode < 200) || res.statusCode >= 300 {
			return unavailable(l.renderErrorsStatusFallback(fetchItem, res, res.statusCode))
		}
		return unavailable(l.renderErrorsFailedToFetch(fetchItem, res, invalidGraphQLResponse))
	}

	// Multi entries skip this: their parent multi fetch collects the extensions
	// once from the shared response.
	if l.allowCustomExtensionProperties && res.multi == nil {
		extensions := response.Get("extensions")

		if astjson.ValueIsNonNull(extensions) && extensions.Type() == astjson.TypeObject {
			l.subgraphExtensions = append(l.subgraphExtensions, extensions.GetObject())
		}
	}

	var responseData *astjson.Value
	if res.postProcessing.SelectResponseDataPath != nil {
		responseData = response.Get(res.postProcessing.SelectResponseDataPath...)
	} else {
		responseData = response
	}

	hasErrors := false

	var taintedIndices []int
	// Check if the subgraph response has errors.
	if res.postProcessing.SelectResponseErrorsPath != nil {
		responseErrors := res.responseErrors(response)
		if astjson.ValueIsNonNull(responseErrors) {
			hasErrors = len(responseErrors.GetArray()) > 0
			// If the response has the "errors" key, and its value is empty,
			// we don't consider it as an error. Note: it is not compliant with graphql spec.
			if hasErrors {
				if contextFetches {
					if astjson.ValueIsNull(responseData) {
						// With no data, the error need not identify an individual field.
						l.recordContextTargetsLocked(fetchID, items)
					} else if res.postProcessing.RecordContextFieldErrors {
						if errs := contextResponseErrors(fetchItem, res, responseData, responseErrors); len(errs) != 0 {
							// Capture subgraph paths before rewriting. Bind them after the merge.
							defer l.recordContextFieldErrors(fetchID, res, items, errs)
						}
					}
				}
				if l.validateRequiredExternalFields && res.postProcessing.SelectResponseDataPath != nil {
					taintData := responseData
					if res.multi == nil && fetchItem.Fetch.FetchKind() == FetchKindEntity && res.contextGroup {
						// A single-entity fetch selects the first object for merging;
						// GraphQL errors still address it by its index in _entities.
						taintData = response.Get("data", "_entities")
					}
					taintedIndices = getTaintedIndices(res.taintInfo(fetchItem), res.errorPathRoot(), taintData, responseErrors)
				}
				if len(taintedIndices) > 0 {
					// Override errors with generic error about missing deps.
					err = l.renderErrorsFailedDeps(fetchItem, res)
					if err != nil {
						return errors.WithStack(err)
					}
				}
				if res.contextGroup {
					// Keep real @requires failures local to the group and its dependents.
					for _, i := range taintedIndices {
						if res.batchStats == nil {
							l.recordContextTargetsLocked(fetchID, items)
						} else if i < len(res.batchStats) {
							l.recordContextTargetsLocked(fetchID, res.batchStats[i])
						}
					}
					taintedIndices = nil
				}
				// Look for errors in the response and merge them into the "errors" array.
				err = l.mergeErrors(res, fetchItem, responseErrors)
				if err != nil {
					return errors.WithStack(err)
				}
			}
		}
	}

	// Check if data needs processing.
	if res.postProcessing.SelectResponseDataPath != nil && astjson.ValueIsNull(responseData) {
		// First check if this is actually an entity null fetch, instead of a data null fetch.
		// In this case we return early to avoid adding subgraph errors or merging this into items.
		// Multi-entity entry items carry no Fetch (nil) and have no trailing index in their
		// data path, so the check does not apply to them.
		if res.multi == nil && isEmptyEntityFetch(fetchItem, response) {
			// [null] supplies a nullable entity. An empty array omitted the representation.
			if len(response.GetArray("data", "_entities")) == 0 {
				return unavailable(nil)
			}
			return nil
		}

		// When:
		// - No errors or data are present
		// - Status code is not within the 2XX range
		// We can fall back to a status code based error
		if !hasErrors && ((res.statusCode > 0 && res.statusCode < 200) || res.statusCode >= 300) {
			return unavailable(l.renderErrorsStatusFallback(fetchItem, res, res.statusCode))
		}

		// Missing data and errors make the source unusable even when the
		// compatibility setting suppresses the client-visible fetch error.
		if !hasErrors {
			if l.apolloCompatibilitySuppressFetchErrors {
				return unavailable(nil)
			}
			return unavailable(l.renderErrorsFailedToFetch(fetchItem, res, invalidGraphQLResponseShape))
		}

		// we have no data but only errors
		// skip value completion
		if l.apolloCompatibilityValueCompletionInExtensions {
			l.skipValueCompletion = true
		}

		// no data
		return nil
	}

	if len(items) == 0 {
		// If the data is set, it must be an object according to GraphQL over HTTP spec
		if responseData.Type() != astjson.TypeObject {
			return unavailable(l.renderErrorsFailedToFetch(fetchItem, res, invalidGraphQLResponseShape))
		}
		// TODO: unclear why we doing this
		l.dataBuffer.Set(responseData)
		return nil
	}
	if len(items) == 1 && res.batchStats == nil {
		items[0], _, err = astjson.MergeValuesWithPath(l.jsonArena, items[0], responseData, res.postProcessing.MergePath...)
		if err != nil {
			return errors.WithStack(ErrMergeResult{
				Subgraph: res.ds.Name,
				Reason:   err,
				Path:     fetchItem.ResponsePath,
			})
		}
		if slices.Contains(taintedIndices, 0) {
			l.taintedObjs.add(items[0])
		}
		return nil
	}
	// An empty single-origin alias has no representation for dependent context.
	if res.missingSingleEntityEntry(responseData) {
		return unavailable(nil)
	}
	batch := responseData.GetArray()
	if batch == nil {
		return unavailable(l.renderErrorsFailedToFetch(fetchItem, res, invalidGraphQLResponseShape))
	}

	if res.batchStats != nil {
		if len(res.batchStats) != len(batch) {
			return unavailable(l.renderErrorsFailedToFetch(fetchItem, res, fmt.Sprintf(invalidBatchItemCount, len(res.batchStats), len(batch))))
		}

		for batchIndex, targets := range res.batchStats {
			src := batch[batchIndex]
			for i, target := range targets {
				entity := src
				if i > 0 && res.postProcessing.IsolateDuplicateTargets {
					// MergeValuesWithPath installs nested objects and arrays by reference.
					// Separate the branches before downstream fetches can mutate them.
					entity = copyEntityContainers(l.jsonArena, src)
				}
				_, _, mErr := astjson.MergeValuesWithPath(l.jsonArena, target, entity, res.postProcessing.MergePath...)
				if mErr != nil {
					return errors.WithStack(ErrMergeResult{
						Subgraph: res.ds.Name,
						Reason:   mErr,
						Path:     fetchItem.ResponsePath,
					})
				}
				if slices.Contains(taintedIndices, batchIndex) {
					l.taintedObjs.add(target)
				}
			}
		}
		return nil
	}

	if batchCount, itemCount := len(batch), len(items); batchCount != itemCount {
		return unavailable(l.renderErrorsFailedToFetch(fetchItem, res, fmt.Sprintf(invalidBatchItemCount, itemCount, batchCount)))
	}

	for i := range items {
		items[i], _, err = astjson.MergeValuesWithPath(l.jsonArena, items[i], batch[i], res.postProcessing.MergePath...)
		if err != nil {
			return errors.WithStack(ErrMergeResult{
				Subgraph: res.ds.Name,
				Reason:   err,
				Path:     fetchItem.ResponsePath,
			})
		}
		if slices.Contains(taintedIndices, i) {
			l.taintedObjs.add(items[i])
		}
	}
	return nil
}

// isEmptyEntityFetch returns true if fetchItem resembles an sucessful entity fetch
// where no entity has been returned, else false.
func isEmptyEntityFetch(fetchItem *FetchItem, response *astjson.Value) bool {
	kind := fetchItem.Fetch.FetchKind()

	if kind == FetchKindEntity || kind == FetchKindEntityBatch {
		entitiesData := response.Get("data", "_entities")
		if astjson.ValueIsNonNull(entitiesData) && entitiesData.Type() == astjson.TypeArray {
			return true
		}
	}

	return false
}

var (
	errorsInvalidInputHeader = []byte(`{"errors":[{"message":"Failed to render Fetch Input","path":[`)
	errorsInvalidInputFooter = []byte(`]}]}`)
)

func (l *Loader) renderErrorsInvalidInput(fetchItem *FetchItem) []byte {
	out := bytes.NewBuffer(nil)
	elements := fetchItem.ResponsePathElements
	if len(elements) > 0 && elements[len(elements)-1] == "@" {
		elements = elements[:len(elements)-1]
	}
	if len(elements) > 0 {
		elements = elements[1:]
	}
	_, _ = out.Write(errorsInvalidInputHeader)
	for i := range elements {
		if i != 0 {
			_, _ = out.Write(comma)
		}
		_, _ = out.Write(quote)
		_, _ = out.WriteString(elements[i])
		_, _ = out.Write(quote)
	}
	_, _ = out.Write(errorsInvalidInputFooter)
	return out.Bytes()
}

func (l *Loader) appendSubgraphError(res *result, fetchItem *FetchItem, value *astjson.Value, values []*astjson.Value) error {
	// print them into the buffer to be able to parse them
	errorsJSON := value.MarshalTo(nil)
	graphqlErrors := make([]GraphQLError, 0, len(values))
	err := json.Unmarshal(errorsJSON, &graphqlErrors)
	if err != nil {
		return errors.WithStack(err)
	}

	subgraphError := NewSubgraphError(res.ds, fetchItem.ResponsePath, failedToFetchNoReason, res.statusCode)

	for _, gqlError := range graphqlErrors {
		gErr := gqlError
		subgraphError.AppendDownstreamError(&gErr)
	}

	l.recordSubgraphError(res, res.err, subgraphError)

	return nil
}

func (l *Loader) mergeErrors(res *result, fetchItem *FetchItem, value *astjson.Value) error {
	values := value.GetArray()
	l.optionallyOmitErrorLocations(values)
	// Multi entries prefix error paths with their internal alias. When rewriting
	// is enabled, rewrite the root (the entry's alias, or "_entities" for an
	// ordinary entity fetch) to the fetch's response path. When it is disabled, a
	// multi entry still hides its alias as "_entities" so pass-through propagation
	// never leaks the internal alias.
	if l.rewriteSubgraphErrorPaths {
		rewriteErrorPaths(l.jsonArena, fetchItem, values, res.errorPathRoot())
	} else if res.multi != nil {
		hideAliasInErrorPaths(l.jsonArena, res.multi.alias, values)
	}
	truncatePlannerAliasesInErrorPaths(l.jsonArena, values)
	l.optionallyEnsureExtensionErrorCode(values)

	if !l.allowAllErrorExtensionFields {
		l.optionallyAllowCustomExtensionProperties(values)
	}

	if l.subgraphErrorPropagationMode == SubgraphErrorPropagationModePassThrough {
		// Attach datasource information to all errors when we don't wrap them
		l.optionallyAttachServiceNameToErrorExtension(values, res.ds.Name)
		l.setSubgraphStatusCode(values, res.statusCode)

		// Allow to delete extensions entirely
		l.optionallyOmitErrorExtensions(values)

		l.optionallyOmitErrorFields(values)

		// If enabled, add the extra http status error for Apollo Router compat
		if err := l.addApolloRouterCompatibilityError(res); err != nil {
			return err
		}

		if len(values) > 0 {
			// Append the subgraph errors to the response payload
			if err := l.appendSubgraphError(res, fetchItem, value, values); err != nil {
				return err
			}
		}
		// for efficiency purposes, resolvable.errors is not initialized
		// don't change this, it's measurable
		// downside: we have to verify it's initialized before appending to it
		l.ensureErrorsInitialized()
		// If the error propagation mode is pass-through, we append the errors to the root array
		l.errors.AppendArrayItems(l.jsonArena, value)
		return nil
	}

	if len(values) > 0 {
		// Append the subgraph errors to the response payload
		if err := l.appendSubgraphError(res, fetchItem, value, values); err != nil {
			return err
		}
	}

	// Wrap mode (default)
	errorObject, err := astjson.ParseWithArena(l.jsonArena, l.renderSubgraphBaseError(res.ds, fetchItem.ResponsePath, failedToFetchNoReason))
	if err != nil {
		return err
	}

	if l.propagateSubgraphErrors {
		// Attach all errors to the root array in the "errors" extension field
		astjson.SetValue(l.jsonArena, errorObject, value, "extensions", "errors")
	}

	v := []*astjson.Value{errorObject}

	// Only datasource information are attached to the root error in wrap mode
	l.optionallyAttachServiceNameToErrorExtension(v, res.ds.Name)
	l.setSubgraphStatusCode(v, res.statusCode)

	// Allow to delete extensions entirely
	l.optionallyOmitErrorExtensions(v)

	// If enabled, add the extra http status error for Apollo Router compat
	if err := l.addApolloRouterCompatibilityError(res); err != nil {
		return err
	}
	// for efficiency purposes, resolvable.errors is not initialized
	// don't change this, it's measurable
	// downside: we have to verify it's initialized before appending to it
	l.ensureErrorsInitialized()
	astjson.AppendToArray(l.jsonArena, l.errors, errorObject)

	return nil
}

// optionallyAllowCustomExtensionProperties removes all properties from the "extensions" object
// that are not in the allowedProperties map.
// If no properties are left, the "extensions" object is removed.
func (l *Loader) optionallyAllowCustomExtensionProperties(values []*astjson.Value) {
	for _, value := range values {
		if value.Exists("extensions") {
			extensions := value.Get("extensions")
			if extensions.Type() != astjson.TypeObject {
				continue
			}
			if len(l.allowedErrorExtensionFields) == 0 {
				value.Del("extensions")
				continue
			}

			newExt := astjson.ObjectValue(l.jsonArena)
			extensions.GetObject().Visit(func(key []byte, v *astjson.Value) {
				if _, ok := l.allowedErrorExtensionFields[unsafebytes.BytesToString(key)]; ok {
					newExt.Set(l.jsonArena, string(key), v)
				}
			})

			if newExt.GetObject().Len() == 0 {
				value.Del("extensions")
				continue
			}
			value.Set(l.jsonArena, "extensions", newExt)
		}
	}
}

// optionallyEnsureExtensionErrorCode ensures that all values have an error code in the "extensions" object.
func (l *Loader) optionallyEnsureExtensionErrorCode(values []*astjson.Value) {
	if l.defaultErrorExtensionCode == "" {
		return
	}

	for _, value := range values {
		if value.Exists("extensions") {
			extensions := value.Get("extensions")
			switch extensions.Type() {
			case astjson.TypeObject:
				if !extensions.Exists("code") {
					extensions.Set(l.jsonArena, "code", astjson.StringValue(l.jsonArena, l.defaultErrorExtensionCode))
				}
			case astjson.TypeNull:
				extensionsObj := astjson.ObjectValue(l.jsonArena)
				extensionsObj.Set(l.jsonArena, "code", astjson.StringValue(l.jsonArena, l.defaultErrorExtensionCode))
				value.Set(l.jsonArena, "extensions", extensionsObj)
			}
		} else {
			extensionsObj := astjson.ObjectValue(l.jsonArena)
			extensionsObj.Set(l.jsonArena, "code", astjson.StringValue(l.jsonArena, l.defaultErrorExtensionCode))
			value.Set(l.jsonArena, "extensions", extensionsObj)
		}
	}
}

// optionallyAttachServiceNameToErrorExtension for all values attaches the service name
// to the "extensions" object.
func (l *Loader) optionallyAttachServiceNameToErrorExtension(values []*astjson.Value, serviceName string) {
	if !l.attachServiceNameToErrorExtension {
		return
	}

	for _, value := range values {
		if value.Exists("extensions") {
			extensions := value.Get("extensions")
			switch extensions.Type() {
			case astjson.TypeObject:
				extensions.Set(l.jsonArena, "serviceName", astjson.StringValue(l.jsonArena, serviceName))
			case astjson.TypeNull:
				extensionsObj := astjson.ObjectValue(l.jsonArena)
				extensionsObj.Set(l.jsonArena, "serviceName", astjson.StringValue(l.jsonArena, serviceName))
				value.Set(l.jsonArena, "extensions", extensionsObj)
			}
		} else {
			extensionsObj := astjson.ObjectValue(l.jsonArena)
			extensionsObj.Set(l.jsonArena, "serviceName", astjson.StringValue(l.jsonArena, serviceName))
			value.Set(l.jsonArena, "extensions", extensionsObj)
		}
	}
}

// optionallyOmitErrorExtensions removes the "extensions" object from all values
func (l *Loader) optionallyOmitErrorExtensions(values []*astjson.Value) {
	if !l.omitSubgraphErrorExtensions {
		return
	}
	for _, value := range values {
		value.Del("extensions")
	}
}

// optionallyOmitErrorFields removes all fields from the subgraph error that are not allowlisted.
// It does not remove the message.
func (l *Loader) optionallyOmitErrorFields(values []*astjson.Value) {
	for _, value := range values {
		if value.Type() == astjson.TypeObject {
			obj := value.GetObject()
			var keysToDelete []string
			obj.Visit(func(k []byte, v *astjson.Value) {
				key := unsafebytes.BytesToString(k)
				if _, ok := l.allowedSubgraphErrorFields[key]; !ok {
					keysToDelete = append(keysToDelete, key)
				}
			})
			for _, key := range keysToDelete {
				obj.Del(key)
			}
		}
	}
}

// optionallyOmitErrorLocations removes the "locations" object from all values.
func (l *Loader) optionallyOmitErrorLocations(values []*astjson.Value) {
	for _, value := range values {
		// If the flag is set, delete all locations
		if !value.Exists(locationsField) || l.omitSubgraphErrorLocations {
			value.Del(locationsField)
			continue
		}

		// Create a new array via astjson we can append to the valid types
		validLocations := astjson.ArrayValue(l.jsonArena)
		validIndex := 0

		// GetArray will return nil if not an array which will not be ranged over
		allLocations := value.Get(locationsField)
		for _, loc := range allLocations.GetArray() {
			line := loc.Get("line")
			column := loc.Get("column")

			// Keep location only if both line and column are > 0 (spec says 0 is invalid)
			// In case it is not an int, 0 will be returned which is invalid anyway
			if line.GetInt() > 0 && column.GetInt() > 0 {
				validLocations.SetArrayItem(l.jsonArena, validIndex, loc)
				validIndex++
			}
		}

		// If all locations were invalid, delete the locations field
		if len(validLocations.GetArray()) > 0 {
			value.Set(l.jsonArena, locationsField, validLocations)
		} else {
			value.Del(locationsField)
		}
	}
}

// rewriteErrorPaths rewrites GraphQL error "path" arrays for subgraph errors
// routed via the root field named rootName ("_entities", or a MultiEntityFetch
// alias):
//   - Prefixes with fetchItem.ResponsePathElements (trailing "@" removed).
//   - Drops the numeric index immediately following rootName.
//   - Converts all subsequent numeric segments to strings (e.g., 1 -> "1").
//   - Skips non-string/non-number segments.
func rewriteErrorPaths(a arena.Arena, fetchItem *FetchItem, values []*astjson.Value, rootName string) {
	pathPrefix := make([]string, len(fetchItem.ResponsePathElements))
	copy(pathPrefix, fetchItem.ResponsePathElements)
	// remove the trailing @ in case we're in an array as it looks weird in the path
	// errors, like fetches, are attached to objects, not arrays
	if len(fetchItem.ResponsePathElements) != 0 && fetchItem.ResponsePathElements[len(fetchItem.ResponsePathElements)-1] == "@" {
		pathPrefix = pathPrefix[:len(pathPrefix)-1]
	}
	for _, value := range values {
		errorPath := value.Get("path")
		if astjson.ValueIsNull(errorPath) {
			continue
		}
		if errorPath.Type() != astjson.TypeArray {
			continue
		}
		pathItems := errorPath.GetArray()
		if len(pathItems) == 0 {
			continue
		}
		for i, item := range pathItems {
			if item.Type() != astjson.TypeString ||
				unsafebytes.BytesToString(item.GetStringBytes()) != rootName {
				continue
			}
			arr := astjson.ArrayValue(a)
			for j := range pathPrefix {
				astjson.AppendToArray(a, arr, astjson.StringValue(a, pathPrefix[j]))
			}
			for j := i + 1; j < len(pathItems); j++ {
				// If the item after _entities is an index (number), we should ignore it.
				if j == i+1 && pathItems[j].Type() == astjson.TypeNumber {
					continue
				}
				switch pathItems[j].Type() {
				case astjson.TypeString, astjson.TypeNumber:
					astjson.AppendToArray(a, arr, pathItems[j])
				}
			}
			value.Set(a, "path", arr)
			break
		}
	}
}

// plannerAliasPrefix starts the response names of fields that the planner adds.
// The client did not select these names, so an error path must not contain them.
const plannerAliasPrefix = "__internal_"

// truncatePlannerAliasesInErrorPaths cuts each error path before its first
// planner alias, so the path ends at the closest position that the client selected.
func truncatePlannerAliasesInErrorPaths(a arena.Arena, values []*astjson.Value) {
	for _, value := range values {
		pathItems := value.GetArray("path")
		for i, item := range pathItems {
			if item.Type() != astjson.TypeString || !strings.HasPrefix(unsafebytes.BytesToString(item.GetStringBytes()), plannerAliasPrefix) {
				continue
			}
			arr := astjson.ArrayValue(a)
			for _, kept := range pathItems[:i] {
				astjson.AppendToArray(a, arr, kept)
			}
			value.Set(a, "path", arr)
			break
		}
	}
}

// hideAliasInErrorPaths replaces a leading path element equal to alias with
// "_entities", so pass-through error propagation never exposes the internal
// MultiEntityFetch alias.
func hideAliasInErrorPaths(a arena.Arena, alias string, values []*astjson.Value) {
	for _, value := range values {
		errorPath := value.Get("path")
		if astjson.ValueIsNull(errorPath) || errorPath.Type() != astjson.TypeArray {
			continue
		}
		pathItems := errorPath.GetArray()
		if len(pathItems) == 0 {
			continue
		}
		if pathItems[0].Type() != astjson.TypeString ||
			unsafebytes.BytesToString(pathItems[0].GetStringBytes()) != alias {
			continue
		}
		arr := astjson.ArrayValue(a)
		astjson.AppendToArray(a, arr, astjson.StringValue(a, "_entities"))
		for j := 1; j < len(pathItems); j++ {
			astjson.AppendToArray(a, arr, pathItems[j])
		}
		value.Set(a, "path", arr)
	}
}

func (l *Loader) setSubgraphStatusCode(values []*astjson.Value, statusCode int) {
	if !l.propagateSubgraphStatusCodes {
		return
	}

	if statusCode == 0 {
		return
	}

	for _, value := range values {
		if value.Exists("extensions") {
			extensions := value.Get("extensions")
			if extensions.Type() != astjson.TypeObject {
				continue
			}
			v, err := astjson.ParseWithArena(l.jsonArena, strconv.Itoa(statusCode))
			if err != nil {
				continue
			}
			extensions.Set(l.jsonArena, "statusCode", v)
		} else {
			v, err := astjson.ParseWithArena(l.jsonArena, `{"statusCode":`+strconv.Itoa(statusCode)+`}`)
			if err != nil {
				continue
			}
			value.Set(l.jsonArena, "extensions", v)
		}
	}
}

const (
	failedToFetchNoReason       = ""
	emptyGraphQLResponse        = "empty response"
	invalidGraphQLResponse      = "invalid JSON"
	invalidGraphQLResponseShape = "no data or errors in response"
	invalidBatchItemCount       = "returned entities count does not match the count of representation variables in the entities request. Expected %d, got %d"
)

func (l *Loader) renderAtPathErrorPart(path string) string {
	if path == "" {
		return ""
	}
	return fmt.Sprintf(` at Path '%s'`, path)
}

func (l *Loader) addApolloRouterCompatibilityError(res *result) error {
	if !l.apolloRouterCompatibilitySubrequestHTTPError || (res.statusCode < 400) {
		return nil
	}

	apolloRouterStatusErrorJSON := fmt.Sprintf(`{
			"message": "HTTP fetch failed from '%[1]s': %[3]d: %[2]s",
			"path": [],
			"extensions": {
				"code": "SUBREQUEST_HTTP_ERROR",
				"service": "%[1]s",
				"reason": "%[3]d: %[2]s",
				"http": {
					"status": %[3]d
				}
			}
		}`, res.ds.Name, http.StatusText(res.statusCode), res.statusCode)
	apolloRouterStatusError, err := astjson.ParseWithArena(l.jsonArena, apolloRouterStatusErrorJSON)
	if err != nil {
		return err
	}
	// for efficiency purposes, resolvable.errors is not initialized
	// don't change this, it's measurable
	// downside: we have to verify it's initialized before appending to it
	l.ensureErrorsInitialized()
	astjson.AppendToArray(l.jsonArena, l.errors, apolloRouterStatusError)

	return nil
}

func (l *Loader) renderErrorsFailedDeps(fetchItem *FetchItem, res *result) error {
	path := l.renderAtPathErrorPart(fetchItem.ResponsePath)
	msg := fmt.Sprintf(`{"message":"Failed to obtain field dependencies from Subgraph '%s'%s."}`, res.ds.Name, path)
	errorObject, err := astjson.ParseWithArena(l.jsonArena, msg)
	if err != nil {
		return err
	}
	l.setSubgraphStatusCode([]*astjson.Value{errorObject}, res.statusCode)
	// for efficiency purposes, resolvable.errors is not initialized
	// don't change this, it's measurable
	// downside: we have to verify it's initialized before appending to it
	l.ensureErrorsInitialized()
	astjson.AppendToArray(l.jsonArena, l.errors, errorObject)
	return nil
}

func (l *Loader) renderErrorsFailedToFetch(fetchItem *FetchItem, res *result, reason string) error {
	l.recordSubgraphError(res, res.err, NewSubgraphError(res.ds, fetchItem.ResponsePath, reason, res.statusCode))
	errorObject, err := astjson.ParseWithArena(l.jsonArena, l.renderSubgraphBaseError(res.ds, fetchItem.ResponsePath, reason))
	if err != nil {
		return err
	}
	l.setSubgraphStatusCode([]*astjson.Value{errorObject}, res.statusCode)
	// for efficiency purposes, resolvable.errors is not initialized
	// don't change this, it's measurable
	// downside: we have to verify it's initialized before appending to it
	l.ensureErrorsInitialized()
	astjson.AppendToArray(l.jsonArena, l.errors, errorObject)
	return nil
}

func (l *Loader) renderErrorsStatusFallback(fetchItem *FetchItem, res *result, statusCode int) error {
	reason := strconv.Itoa(statusCode)
	if statusText := http.StatusText(statusCode); statusText != "" {
		reason += ": " + statusText
	}

	l.recordSubgraphError(res, res.err, NewSubgraphError(res.ds, fetchItem.ResponsePath, reason, res.statusCode))

	errorObject, err := astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"message":"%s"}`, reason))
	if err != nil {
		return err
	}

	l.setSubgraphStatusCode([]*astjson.Value{errorObject}, res.statusCode)
	// for efficiency purposes, resolvable.errors is not initialized
	// don't change this, it's measurable
	// downside: we have to verify it's initialized before appending to it
	l.ensureErrorsInitialized()
	astjson.AppendToArray(l.jsonArena, l.errors, errorObject)
	return nil
}

func (l *Loader) renderSubgraphBaseError(ds DataSourceInfo, path, reason string) string {
	pathPart := l.renderAtPathErrorPart(path)
	if ds.Name == "" {
		if reason == "" {
			return fmt.Sprintf(`{"message":"Failed to fetch from Subgraph%s."}`, pathPart)
		}
		return fmt.Sprintf(`{"message":"Failed to fetch from Subgraph%s, Reason: %s."}`, pathPart, reason)
	}
	if reason == "" {
		return fmt.Sprintf(`{"message":"Failed to fetch from Subgraph '%s'%s."}`, ds.Name, pathPart)
	}
	return fmt.Sprintf(`{"message":"Failed to fetch from Subgraph '%s'%s, Reason: %s."}`, ds.Name, pathPart, reason)
}

func (l *Loader) renderAuthorizationRejectedErrors(fetchItem *FetchItem, res *result) error {
	for i := range res.authorizationRejectedReasons {
		l.recordSubgraphError(res, res.err, NewSubgraphError(res.ds, fetchItem.ResponsePath, res.authorizationRejectedReasons[i], res.statusCode))
	}
	pathPart := l.renderAtPathErrorPart(fetchItem.ResponsePath)
	extensionErrorCode := fmt.Sprintf(`"extensions":{"code":"%s"}`, errorcodes.UnauthorizedFieldOrType)
	// for efficiency purposes, resolvable.errors is not initialized
	// don't change this, it's measurable
	// downside: we have to verify it's initialized before appending to it
	l.ensureErrorsInitialized()
	if res.ds.Name == "" {
		for _, reason := range res.authorizationRejectedReasons {
			if reason == "" {
				errorObject, err := astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"message":"Unauthorized Subgraph request%s.",%s}`, pathPart, extensionErrorCode))
				if err != nil {
					continue
				}
				astjson.AppendToArray(l.jsonArena, l.errors, errorObject)
			} else {
				errorObject, err := astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"message":"Unauthorized Subgraph request%s, Reason: %s.",%s}`, pathPart, reason, extensionErrorCode))
				if err != nil {
					continue
				}
				astjson.AppendToArray(l.jsonArena, l.errors, errorObject)
			}
		}
	} else {
		for _, reason := range res.authorizationRejectedReasons {
			if reason == "" {
				errorObject, err := astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"message":"Unauthorized request to Subgraph '%s'%s.",%s}`, res.ds.Name, pathPart, extensionErrorCode))
				if err != nil {
					continue
				}
				astjson.AppendToArray(l.jsonArena, l.errors, errorObject)
			} else {
				errorObject, err := astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"message":"Unauthorized request to Subgraph '%s'%s, Reason: %s.",%s}`, res.ds.Name, pathPart, reason, extensionErrorCode))
				if err != nil {
					continue
				}
				astjson.AppendToArray(l.jsonArena, l.errors, errorObject)
			}
		}
	}
	return nil
}

func (l *Loader) renderRateLimitRejectedErrors(fetchItem *FetchItem, res *result) error {
	l.recordSubgraphError(res, res.err, NewRateLimitError(res.ds.Name, fetchItem.ResponsePath, res.rateLimitRejectedReason))
	pathPart := l.renderAtPathErrorPart(fetchItem.ResponsePath)
	var (
		err         error
		errorObject *astjson.Value
	)
	if res.ds.Name == "" {
		if res.rateLimitRejectedReason == "" {
			errorObject, err = astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"message":"Rate limit exceeded for Subgraph request%s."}`, pathPart))
			if err != nil {
				return err
			}
		} else {
			errorObject, err = astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"message":"Rate limit exceeded for Subgraph request%s, Reason: %s."}`, pathPart, res.rateLimitRejectedReason))
			if err != nil {
				return err
			}
		}
	} else {
		if res.rateLimitRejectedReason == "" {
			errorObject, err = astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"message":"Rate limit exceeded for Subgraph '%s'%s."}`, res.ds.Name, pathPart))
			if err != nil {
				return err
			}
		} else {
			errorObject, err = astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"message":"Rate limit exceeded for Subgraph '%s'%s, Reason: %s."}`, res.ds.Name, pathPart, res.rateLimitRejectedReason))
			if err != nil {
				return err
			}
		}
	}
	if l.ctx.RateLimitOptions.ErrorExtensionCode.Enabled {
		extension, err := astjson.ParseWithArena(l.jsonArena, fmt.Sprintf(`{"code":"%s"}`, l.ctx.RateLimitOptions.ErrorExtensionCode.Code))
		if err != nil {
			return err
		}
		errorObject, _, err = astjson.MergeValuesWithPath(l.jsonArena, errorObject, extension, "extensions")
		if err != nil {
			return err
		}
	}
	// for efficiency purposes, resolvable.errors is not initialized
	// don't change this, it's measurable
	// downside: we have to verify it's initialized before appending to it
	l.ensureErrorsInitialized()
	astjson.AppendToArray(l.jsonArena, l.errors, errorObject)
	return nil
}

func (l *Loader) isFetchAuthorized(input []byte, info *FetchInfo, res *result) (authorized bool, err error) {
	if l.ctx.preFetchFieldAuthorizer != nil {
		operationType := l.fetchOperationType(info)
		return l.isFetchAuthorizedFromCache(info, operationType, res), nil
	}
	if info.OperationType == ast.OperationTypeQuery {
		// we only want to authorize Mutations and Subscriptions at the load level
		// Mutations can have side effects, so we don't want to send them to a subgraph if the user is not authorized
		// Subscriptions only have one single root field, so it's safe to deny the whole request if unauthorized
		// Queries can have multiple root fields, but have no side effects
		// So we don't need to deny the request if one of the root fields is unauthorized
		// Instead, we send the request to the subgraph and filter out the unauthorized fields later
		// This is done in the resolvable during the response resolution phase
		return true, nil
	}
	if l.ctx.authorizer == nil {
		return true, nil
	}
	authorized = true
	for i := range info.RootFields {
		if !info.RootFields[i].HasAuthorizationRule {
			continue
		}
		reject, err := l.ctx.authorizer.AuthorizePreFetch(l.ctx, info.DataSourceID, input, info.RootFields[i])
		if err != nil {
			return false, err
		}
		if reject != nil {
			authorized = false
			res.fetchSkipped = true
			res.authorizationRejected = true
			res.authorizationRejectedReasons = append(res.authorizationRejectedReasons, reject.Reason)
		}
	}
	return authorized, nil
}

func (l *Loader) fetchOperationType(info *FetchInfo) ast.OperationType {
	if info != nil && info.OperationType != ast.OperationTypeUnknown {
		return info.OperationType
	}
	if l.info != nil {
		return l.info.OperationType
	}
	return ast.OperationTypeUnknown
}

func (l *Loader) isFetchAuthorizedFromCache(info *FetchInfo, operationType ast.OperationType, res *result) bool {
	if l.authorization == nil || info == nil || len(info.RootFields) == 0 {
		return true
	}
	deniedRootFields := 0
	for i := range info.RootFields {
		if !info.RootFields[i].HasAuthorizationRule {
			continue
		}
		_, denied := l.authorization.denyReason(info.DataSourceID, info.RootFields[i])
		if !denied {
			continue
		}
		deniedRootFields++
		if operationType != ast.OperationTypeQuery {
			// Mutations and subscriptions must not partially execute: skip the origin request
			// entirely when any root field is denied. The single field-level
			// UNAUTHORIZED_FIELD_OR_TYPE error is emitted during response resolution from the
			// seeded decision (identical in shape to the query field errors); we intentionally do
			// not set authorizationRejected here, which would add a second, subgraph-level error.
			res.fetchSkipped = true
			return false
		}
	}
	if operationType == ast.OperationTypeQuery && deniedRootFields == len(info.RootFields) {
		res.fetchSkipped = true
		return false
	}
	return true
}

func (l *Loader) rateLimitFetch(input []byte, info *FetchInfo, res *result) (allowed bool, err error) {
	if !l.ctx.RateLimitOptions.Enable {
		return true, nil
	}
	if l.ctx.rateLimiter == nil {
		return true, nil
	}
	result, err := l.ctx.rateLimiter.RateLimitPreFetch(l.ctx, info, input)
	if err != nil {
		return false, err
	}
	if result != nil {
		res.rateLimitRejected = true
		res.fetchSkipped = true
		res.rateLimitRejectedReason = result.Reason
		return false, nil
	}
	return true, nil
}

func (l *Loader) validatePreFetch(input []byte, info *FetchInfo, res *result) (allowed bool, err error) {
	if info == nil {
		return true, nil
	}
	allowed, err = l.isFetchAuthorized(input, info, res)
	if err != nil || !allowed {
		return
	}
	return l.rateLimitFetch(input, info, res)
}

func (l *Loader) prepareSingleFetch(fetchItem *FetchItem, fetch *SingleFetch, items []*astjson.Value, res *result, prepared *preparedFetch) error {
	res.init(l.contextPostProcessing(fetch.FetchID, fetch.PostProcessing), fetch.Info)
	buf := bytes.NewBuffer(nil)

	inputData := l.itemsData(items)
	if l.ctx.TracingOptions.Enable {
		prepared.trace = l.ctx.startFetchTrace(fetchItem)
		if !l.ctx.TracingOptions.ExcludeRawInputData && inputData != nil {
			prepared.trace.RawInputData, _ = l.compactJSON(inputData.MarshalTo(nil))
		}
	}

	// When we don't have parent data it makes no sense to proceed with next fetches in a sequence
	// Right now, it is the case only for the introspection - because introspection uses
	// only single fetches.
	// Having null means that the previous fetch returned null as data
	if len(items) == 1 && items[0].Type() == astjson.TypeNull {
		res.fetchSkipped = true
		prepared.skipLoad = true
		if l.ctx.TracingOptions.Enable {
			prepared.trace.LoadSkipped = true
		}
		return nil
	}

	err := fetch.InputTemplate.RenderWithArena(l.ctx, l.jsonArena, inputData, buf)
	if err != nil {
		res.out = l.renderErrorsInvalidInput(fetchItem)
		prepared.skipLoad = true
		return nil //nolint:nilerr // The render error is represented in the GraphQL response.
	}
	fetchInput := buf.Bytes()
	allowed, err := l.validatePreFetch(fetchInput, fetch.Info, res)
	if err != nil {
		return err
	}
	if !allowed {
		prepared.skipLoad = true
		return nil
	}
	if l.responseCacheEnabledFor(res.ds.Name) && rootFetchCacheable(fetchItem, fetch) {
		l.responseCacheSetKeys(prepared, caching.DigestString(fetch.Info.DataSourceID), []caching.Digest{caching.DigestBytes(fetchInput)})
		prepared.isRootFetchCache = true
	}

	prepared.source = fetch.DataSource
	prepared.input = fetchInput
	return nil
}

func (l *Loader) prepareEntityFetch(fetchItem *FetchItem, fetch *EntityFetch, items []*astjson.Value, res *result, prepared *preparedFetch) error {
	res.init(l.contextPostProcessing(fetch.FetchID, fetch.PostProcessing), fetch.Info)
	input := l.itemsData(items)
	if l.ctx.TracingOptions.Enable {
		prepared.trace = l.ctx.startFetchTrace(fetchItem)
		if !l.ctx.TracingOptions.ExcludeRawInputData && input != nil {
			prepared.trace.RawInputData, _ = l.compactJSON(input.MarshalTo(nil))
		}
	}

	preparedInput := bytes.NewBuffer(nil)
	item := bytes.NewBuffer(nil)

	var undefinedVariables []string

	err := fetch.Input.Header.RenderAndCollectUndefinedVariables(l.ctx, prepared.contextVariables, preparedInput, &undefinedVariables)
	if err != nil {
		return errors.WithStack(err)
	}
	responseCacheHeaderEnd := preparedInput.Len()

	err = fetch.Input.Item.RenderWithArena(l.ctx, l.jsonArena, input, item)
	if err != nil {
		if fetch.Input.SkipErrItem {
			// skip fetch on render item error
			if l.ctx.TracingOptions.Enable {
				prepared.trace.LoadSkipped = true
			}
			res.fetchSkipped = true
			prepared.skipLoad = true
			return nil
		}
		return errors.WithStack(err)
	}
	renderedItem := item.Bytes()
	if bytes.Equal(renderedItem, null) {
		// skip fetch if item is null
		res.fetchSkipped = true
		if l.ctx.TracingOptions.Enable {
			prepared.trace.LoadSkipped = true
		} else {
			prepared.skipLoad = true
			return nil
		}
	}
	if bytes.Equal(renderedItem, emptyObject) {
		// skip fetch if item is empty
		res.fetchSkipped = true
		if l.ctx.TracingOptions.Enable {
			prepared.trace.LoadSkipped = true
		} else {
			prepared.skipLoad = true
			return nil
		}
	}

	_, _ = item.WriteTo(preparedInput)

	responseCacheFooterStart := preparedInput.Len()

	err = fetch.Input.Footer.RenderAndCollectUndefinedVariables(l.ctx, prepared.contextVariables, preparedInput, &undefinedVariables)
	if err != nil {
		return errors.WithStack(err)
	}

	// Built before SetInputUndefinedVariables rewrites the buffer in place, so
	// the offsets above still point at what they were taken from.
	if l.responseCacheEnabledFor(res.ds.Name) {
		rendered := preparedInput.Bytes()
		selection := responseCacheSelection(rendered[:responseCacheHeaderEnd], rendered[responseCacheFooterStart:], undefinedVariables)
		l.responseCacheSetKeys(prepared, selection, []caching.Digest{caching.DigestBytes(renderedItem)})
	}

	err = SetInputUndefinedVariables(preparedInput, undefinedVariables)
	if err != nil {
		return errors.WithStack(err)
	}
	fetchInput := preparedInput.Bytes()

	if l.ctx.TracingOptions.Enable && res.fetchSkipped {
		l.setTracingInput(fetchItem, fetchInput, prepared.trace)
		prepared.skipLoad = true
		return nil
	}

	allowed, err := l.validatePreFetch(fetchInput, fetch.Info, res)
	if err != nil {
		return err
	}
	if !allowed {
		prepared.skipLoad = true
		return nil
	}
	prepared.source = fetch.DataSource
	prepared.input = fetchInput
	return nil
}

type batchItemRef struct {
	index      int
	start, end int
}

type batchEntityTools struct {
	keyGen           *xxhash.Digest
	batchHashToIndex map[uint64]batchItemRef
	a                arena.Arena
}

func (b *batchEntityTools) reset() {
	b.keyGen.Reset()
	b.a.Reset()
	for i := range b.batchHashToIndex {
		delete(b.batchHashToIndex, i)
	}
}

// clearDedupState resets the per-entry dedup scope without touching the
// arena, whose buffers must survive until final input assembly.
func (b *batchEntityTools) clearDedupState() {
	b.keyGen.Reset()
	clear(b.batchHashToIndex)
}

type _batchEntityToolPool struct {
	pool sync.Pool
}

func (p *_batchEntityToolPool) Get(items int) *batchEntityTools {
	item := p.pool.Get()
	if item == nil {
		return &batchEntityTools{
			keyGen:           xxhash.New(),
			batchHashToIndex: make(map[uint64]batchItemRef, items),
			a:                arena.NewMonotonicArena(arena.WithMinBufferSize(1024)),
		}
	}
	return item.(*batchEntityTools)
}

func (p *_batchEntityToolPool) Put(item *batchEntityTools) {
	if item == nil {
		return
	}
	item.reset()
	p.pool.Put(item)
}

var (
	batchEntityToolPool = _batchEntityToolPool{}
)

func (l *Loader) prepareBatchEntityFetch(fetchItem *FetchItem, fetch *BatchEntityFetch, items []*astjson.Value, res *result, prepared *preparedFetch) error {
	res.init(l.contextPostProcessing(fetch.FetchID, fetch.PostProcessing), fetch.Info)

	if l.ctx.TracingOptions.Enable {
		prepared.trace = l.ctx.startFetchTrace(fetchItem)
		if !l.ctx.TracingOptions.ExcludeRawInputData && len(items) != 0 {
			data := l.itemsData(items)
			if data != nil {
				prepared.trace.RawInputData, _ = l.compactJSON(data.MarshalTo(nil))
			}
		}
	}

	res.tools = batchEntityToolPool.Get(len(items))
	preparedInput := arena.NewArenaBuffer(res.tools.a)
	itemInput := arena.NewArenaBuffer(res.tools.a)
	batchStats := arena.AllocateSlice[[]*astjson.Value](res.tools.a, 0, len(items))
	defer func() {
		// we need to clear the batchStats slice to avoid memory corruption
		// once the outer func returns, we must not keep pointers to items on the arena
		for i := range batchStats {
			batchStats[i] = nil
		}
		batchStats = nil
	}()

	// I tried using arena here, but it only worsened the situation
	var undefinedVariables []string

	err := fetch.Input.Header.RenderAndCollectUndefinedVariables(l.ctx, prepared.contextVariables, preparedInput, &undefinedVariables)
	if err != nil {
		return errors.WithStack(err)
	}
	responseCacheHeaderEnd := preparedInput.Len()
	var responseCacheItems []caching.Digest

	batchItemIndex := 0
	addSeparator := false

WithNextItem:
	for i, item := range items {
		for j := range fetch.Input.Items {
			itemInput.Reset()
			err = fetch.Input.Items[j].RenderWithArena(l.ctx, l.jsonArena, item, itemInput)
			if err != nil {
				if fetch.Input.SkipErrItems {
					continue
				}
				if l.ctx.TracingOptions.Enable {
					prepared.trace.LoadSkipped = true
				}
				return errors.WithStack(err)
			}
			if fetch.Input.SkipNullItems && itemInput.Len() == 4 && bytes.Equal(itemInput.Bytes(), null) {
				continue
			}
			if fetch.Input.SkipEmptyObjectItems && itemInput.Len() == 2 && bytes.Equal(itemInput.Bytes(), emptyObject) {
				continue
			}

			res.tools.keyGen.Reset()
			_, _ = res.tools.keyGen.Write(itemInput.Bytes())
			itemHash := res.tools.keyGen.Sum64()
			// The hash narrows, the bytes decide: a collision is a new representation.
			if ref, ok := res.tools.batchHashToIndex[itemHash]; ok &&
				bytes.Equal(preparedInput.Bytes()[ref.start:ref.end], itemInput.Bytes()) {
				batchStats[ref.index] = arena.SliceAppend(res.tools.a, batchStats[ref.index], items[i])
				continue WithNextItem
			}
			if addSeparator {
				err = fetch.Input.Separator.Render(l.ctx, nil, preparedInput)
				if err != nil {
					return errors.WithStack(err)
				}
			}
			// Digested before WriteTo drains the buffer.
			if l.responseCacheEnabledFor(res.ds.Name) {
				responseCacheItems = append(responseCacheItems, caching.DigestBytes(itemInput.Bytes()))
			}
			start := preparedInput.Len()
			_, _ = itemInput.WriteTo(preparedInput)
			// new unique representation
			res.tools.batchHashToIndex[itemHash] = batchItemRef{index: batchItemIndex, start: start, end: preparedInput.Len()}
			// A new targets bucket for the unique index must be allocated on the arena:
			// a heap-allocated bucket would only be referenced from arena memory,
			// so the GC could collect its backing array while it is still in use.
			bucket := arena.AllocateSlice[*astjson.Value](res.tools.a, 1, 1)
			bucket[0] = items[i]
			batchStats = arena.SliceAppend(res.tools.a, batchStats, bucket)
			batchItemIndex++
			addSeparator = true
		}
	}

	if len(batchStats) == 0 {
		// all items were skipped - discard fetch
		res.fetchSkipped = true
		if l.ctx.TracingOptions.Enable {
			prepared.trace.LoadSkipped = true
		} else {
			prepared.skipLoad = true
			return nil
		}
	}

	responseCacheFooterStart := preparedInput.Len()

	err = fetch.Input.Footer.RenderAndCollectUndefinedVariables(l.ctx, prepared.contextVariables, preparedInput, &undefinedVariables)
	if err != nil {
		return errors.WithStack(err)
	}

	if len(responseCacheItems) > 0 {
		rendered := preparedInput.Bytes()
		selection := responseCacheSelection(rendered[:responseCacheHeaderEnd], rendered[responseCacheFooterStart:], undefinedVariables)
		l.responseCacheSetKeys(prepared, selection, responseCacheItems)
	}

	err = SetInputUndefinedVariables(preparedInput, undefinedVariables)
	if err != nil {
		return errors.WithStack(err)
	}

	fetchInput := preparedInput.Bytes()
	// it's important to copy the *astjson.Value's off the arena to avoid memory corruption
	res.batchStats = make([][]*astjson.Value, len(batchStats))
	for i := range batchStats {
		res.batchStats[i] = make([]*astjson.Value, len(batchStats[i]))
		copy(res.batchStats[i], batchStats[i])
	}

	if l.ctx.TracingOptions.Enable && res.fetchSkipped {
		l.setTracingInput(fetchItem, fetchInput, prepared.trace)
		prepared.skipLoad = true
		return nil
	}

	allowed, err := l.validatePreFetch(fetchInput, fetch.Info, res)
	if err != nil {
		return err
	}
	if !allowed {
		prepared.skipLoad = true
		return nil
	}

	prepared.source = fetch.DataSource
	prepared.input = fetchInput
	return nil
}

func redactHeaders(rawJSON json.RawMessage) (json.RawMessage, error) {
	var obj map[string]any

	sensitiveHeaders := []string{
		"authorization",
		"www-authenticate",
		"proxy-authenticate",
		"proxy-authorization",
		"cookie",
		"set-cookie",
	}

	err := json.Unmarshal(rawJSON, &obj)
	if err != nil {
		return nil, err
	}

	if headers, ok := obj["header"]; ok {
		if headerMap, isMap := headers.(map[string]any); isMap {
			for key, values := range headerMap {
				if slices.Contains(sensitiveHeaders, strings.ToLower(key)) {
					headerMap[key] = []string{"****"}
				} else {
					headerMap[key] = values
				}
			}
		}
	}

	redactedJSON, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}

	return redactedJSON, nil
}

type singleFlightStats struct {
	used, shared bool
}

func (l *Loader) setTracingInput(fetchItem *FetchItem, input []byte, trace *DataSourceLoadTrace) {
	trace.Path = fetchItem.ResponsePath
	if !l.ctx.TracingOptions.ExcludeInput {
		trace.Input = make([]byte, len(input))
		copy(trace.Input, input) // copy input explicitly, omit __trace__ field
		redactedInput, err := redactHeaders(trace.Input)
		if err != nil {
			return
		}
		trace.Input = redactedInput
	}
}

type loaderContextKey string

const (
	operationTypeContextKey loaderContextKey = "operationType"
)

// GetOperationTypeFromContext can be used, e.g. by the transport, to check if the operation is a Mutation
func GetOperationTypeFromContext(ctx context.Context) ast.OperationType {
	if ctx == nil {
		return ast.OperationTypeQuery
	}
	if v := ctx.Value(operationTypeContextKey); v != nil {
		if opType, ok := v.(ast.OperationType); ok {
			return opType
		}
	}
	return ast.OperationTypeQuery
}

func (l *Loader) headersForSubgraphRequest(fetchItem *FetchItem) (http.Header, uint64) {
	if fetchItem == nil || fetchItem.Fetch == nil {
		return nil, 0
	}
	info := fetchItem.Fetch.FetchInfo()
	if info == nil {
		return nil, 0
	}
	return l.ctx.HeadersForSubgraphRequest(info.DataSourceName)
}

// singleFlightAllowed returns true if the specific GraphQL Operation is a Query
// even if the root operation type is a Mutation or Subscription
// sub-operations can still be of type Query
// even in such cases we allow request de-duplication because such requests are idempotent
func (l *Loader) singleFlightAllowed(fetchItem *FetchItem) bool {
	if l.ctx.ExecutionOptions.DisableSubgraphRequestDeduplication {
		return false
	}
	if fetchItem == nil {
		return false
	}
	if fetchItem.Fetch == nil {
		return false
	}
	info := fetchItem.Fetch.FetchInfo()
	if info == nil {
		return false
	}
	if info.OperationType == ast.OperationTypeQuery {
		return true
	}
	return false
}

func (l *Loader) loadByContext(ctx context.Context, source DataSource, fetchItem *FetchItem, input []byte, res *result) error {

	if l.info != nil {
		ctx = context.WithValue(ctx, operationTypeContextKey, l.info.OperationType)
	}

	headers, extraKey := l.headersForSubgraphRequest(fetchItem)
	res.sentHeaders = headers

	if !l.singleFlightAllowed(fetchItem) {
		// Disable single flight for mutations
		return l.loadByContextDirect(ctx, source, headers, input, res)
	}

	item, shared := l.singleFlight.GetOrCreateItem(fetchItem, input, extraKey)
	if res.singleFlightStats != nil {
		res.singleFlightStats.used = true
		res.singleFlightStats.shared = shared
	}

	if shared {
		select {
		case <-item.loaded:
		case <-ctx.Done():
			return ctx.Err()
		}

		if item.err != nil {
			return item.err
		}

		res.out = item.response
		// Populate the ResponseContext that was injected by executeSourceLoad.
		// This is the same pointer that executeSourceLoad reads when it assigns
		// res.statusCode and res.httpResponseContext, so the follower's result
		// fields will be set correctly even though no HTTP call was made.
		if rc := httpclient.GetResponseContext(ctx); rc != nil {
			rc.StatusCode = item.statusCode
			if item.responseHeaders != nil {
				// Minimal synthetic http.Response carrying only status and headers.
				// Clone headers so each concurrent follower gets an independent copy.
				rc.Response = &http.Response{
					StatusCode: item.statusCode,
					Header:     item.responseHeaders.Clone(),
				}
			}
		}
		res.sharedWireHeaders = item.requestHeaders
		return nil
	}

	// helps the http client to create buffers at the right size
	ctx = httpclient.WithHTTPClientSizeHint(ctx, item.sizeHint)

	defer l.singleFlight.Finish(item)

	// Perform the actual load
	err := l.loadByContextDirect(ctx, source, headers, input, res)
	if err != nil {
		item.err = err
		return err
	}

	item.response = res.out
	// Capture the leader's HTTP response metadata so followers can reuse it.
	// The ResponseContext was populated by the HTTP client during loadByContextDirect.
	if rc := httpclient.GetResponseContext(ctx); rc != nil {
		item.statusCode = rc.StatusCode
		if rc.Response != nil && rc.Response.Header != nil {
			item.responseHeaders = rc.Response.Header.Clone()
		}
		if rc.Response != nil && rc.Response.Request != nil {
			item.requestHeaders = rc.Response.Request.Header.Clone()
		}
	}
	return nil
}

func (l *Loader) loadByContextDirect(ctx context.Context, source DataSource, headers http.Header, input []byte, res *result) error {
	if l.ctx.Files != nil {
		res.out, res.err = source.LoadWithFiles(ctx, headers, input, l.ctx.Files)
	} else {
		res.out, res.err = source.Load(ctx, headers, input)
	}
	if res.err != nil {
		return errors.WithStack(res.err)
	}
	return nil
}

func (l *Loader) executeSourceLoad(ctx context.Context, fetchItem *FetchItem, source DataSource, input []byte, res *result, trace *DataSourceLoadTrace) {
	if l.ctx.Extensions != nil {
		input, res.err = jsonparser.Set(input, l.ctx.Extensions, "body", "extensions")
		if res.err != nil {
			res.err = errors.WithStack(res.err)
			return
		}
	}
	if l.propagateFetchReasons && !IsIntrospectionDataSource(res.ds.ID) {
		info := fetchItem.Fetch.FetchInfo()
		if info != nil && len(info.PropagatedFetchReasons) > 0 {
			var encoded []byte
			encoded, res.err = json.Marshal(info.PropagatedFetchReasons)
			if res.err != nil {
				res.err = errors.WithStack(res.err)
				return
			}
			// We expect that body.extensions is an object
			input, res.err = jsonparser.Set(input, encoded, "body", "extensions", "fetch_reasons")
			if res.err != nil {
				res.err = errors.WithStack(res.err)
				return
			}
		}
	}
	if l.ctx.TracingOptions.Enable {
		res.singleFlightStats = &singleFlightStats{}
		trace.Path = fetchItem.ResponsePath
		if !l.ctx.TracingOptions.ExcludeInput {
			trace.Input = make([]byte, len(input))
			copy(trace.Input, input) // copy input explicitly, omit __trace__ field
			redactedInput, err := redactHeaders(trace.Input)
			if err != nil {
				res.err = errors.WithStack(err)
				return
			}
			trace.Input = redactedInput
		}
		if gjson.ValidBytes(input) {
			inputCopy := make([]byte, len(input))
			copy(inputCopy, input)
			input, _ = jsonparser.Set(inputCopy, []byte("true"), "__trace__")
		}
		if !l.ctx.TracingOptions.ExcludeLoadStats {
			trace.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
			trace.DurationSinceStartPretty = time.Duration(trace.DurationSinceStartNano).String()
			trace.LoadStats = &LoadStats{}
			clientTrace := &httptrace.ClientTrace{
				GetConn: func(hostPort string) {
					trace.LoadStats.GetConn.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.GetConn.DurationSinceStartPretty = time.Duration(trace.LoadStats.GetConn.DurationSinceStartNano).String()
					if !l.ctx.TracingOptions.EnablePredictableDebugTimings {
						trace.LoadStats.GetConn.HostPort = hostPort
					}
				},
				GotConn: func(info httptrace.GotConnInfo) {
					trace.LoadStats.GotConn.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.GotConn.DurationSinceStartPretty = time.Duration(trace.LoadStats.GotConn.DurationSinceStartNano).String()
					if !l.ctx.TracingOptions.EnablePredictableDebugTimings {
						trace.LoadStats.GotConn.Reused = info.Reused
						trace.LoadStats.GotConn.WasIdle = info.WasIdle
						trace.LoadStats.GotConn.IdleTimeNano = info.IdleTime.Nanoseconds()
						trace.LoadStats.GotConn.IdleTimePretty = info.IdleTime.String()
					}
				},
				PutIdleConn: nil,
				GotFirstResponseByte: func() {
					trace.LoadStats.GotFirstResponseByte.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.GotFirstResponseByte.DurationSinceStartPretty = time.Duration(trace.LoadStats.GotFirstResponseByte.DurationSinceStartNano).String()
				},
				Got100Continue: nil,
				Got1xxResponse: nil,
				DNSStart: func(info httptrace.DNSStartInfo) {
					trace.LoadStats.DNSStart.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.DNSStart.DurationSinceStartPretty = time.Duration(trace.LoadStats.DNSStart.DurationSinceStartNano).String()
					if !l.ctx.TracingOptions.EnablePredictableDebugTimings {
						trace.LoadStats.DNSStart.Host = info.Host
					}
				},
				DNSDone: func(info httptrace.DNSDoneInfo) {
					trace.LoadStats.DNSDone.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.DNSDone.DurationSinceStartPretty = time.Duration(trace.LoadStats.DNSDone.DurationSinceStartNano).String()
				},
				ConnectStart: func(network, addr string) {
					trace.LoadStats.ConnectStart.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.ConnectStart.DurationSinceStartPretty = time.Duration(trace.LoadStats.ConnectStart.DurationSinceStartNano).String()
					if !l.ctx.TracingOptions.EnablePredictableDebugTimings {
						trace.LoadStats.ConnectStart.Network = network
						trace.LoadStats.ConnectStart.Addr = addr
					}
				},
				ConnectDone: func(network, addr string, err error) {
					trace.LoadStats.ConnectDone.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.ConnectDone.DurationSinceStartPretty = time.Duration(trace.LoadStats.ConnectDone.DurationSinceStartNano).String()
					if !l.ctx.TracingOptions.EnablePredictableDebugTimings {
						trace.LoadStats.ConnectDone.Network = network
						trace.LoadStats.ConnectDone.Addr = addr
					}
					if err != nil {
						trace.LoadStats.ConnectDone.Err = err.Error()
					}
				},
				TLSHandshakeStart: func() {
					trace.LoadStats.TLSHandshakeStart.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.TLSHandshakeStart.DurationSinceStartPretty = time.Duration(trace.LoadStats.TLSHandshakeStart.DurationSinceStartNano).String()
				},
				TLSHandshakeDone: func(state tls.ConnectionState, err error) {
					trace.LoadStats.TLSHandshakeDone.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.TLSHandshakeDone.DurationSinceStartPretty = time.Duration(trace.LoadStats.TLSHandshakeDone.DurationSinceStartNano).String()
					if err != nil {
						trace.LoadStats.TLSHandshakeDone.Err = err.Error()
					}
				},
				WroteHeaderField: nil,
				WroteHeaders: func() {
					trace.LoadStats.WroteHeaders.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.WroteHeaders.DurationSinceStartPretty = time.Duration(trace.LoadStats.WroteHeaders.DurationSinceStartNano).String()
				},
				Wait100Continue: nil,
				WroteRequest: func(info httptrace.WroteRequestInfo) {
					trace.LoadStats.WroteRequest.DurationSinceStartNano = GetDurationNanoSinceTraceStart(ctx)
					trace.LoadStats.WroteRequest.DurationSinceStartPretty = time.Duration(trace.LoadStats.WroteRequest.DurationSinceStartNano).String()
					if info.Err != nil {
						trace.LoadStats.WroteRequest.Err = info.Err.Error()
					}
				},
			}
			ctx = httptrace.WithClientTrace(ctx, clientTrace)
		}
	}
	var responseContext *httpclient.ResponseContext
	ctx, responseContext = httpclient.InjectResponseContext(ctx)

	if l.ctx.LoaderHooks != nil {
		res.loaderHookContext = l.ctx.LoaderHooks.OnLoad(ctx, res.ds)

		// Prevent that the context is destroyed when the loader hook return an empty context
		if res.loaderHookContext != nil {
			res.err = l.loadByContext(res.loaderHookContext, source, fetchItem, input, res)
		} else {
			res.err = l.loadByContext(ctx, source, fetchItem, input, res)
			res.loaderHookContext = ctx // Set the context to the original context to ensure that OnFinished hook gets valid context
		}

	} else {
		res.err = l.loadByContext(ctx, source, fetchItem, input, res)
	}

	res.statusCode = responseContext.StatusCode
	res.httpResponseContext = responseContext

	if l.ctx.TracingOptions.Enable {
		if res.singleFlightStats != nil {
			trace.SingleFlightUsed = res.singleFlightStats.used
			trace.SingleFlightSharedResponse = res.singleFlightStats.shared
		}
		if !l.ctx.TracingOptions.ExcludeOutput && len(res.out) > 0 {
			trace.Output, _ = l.compactJSON(res.out)
			if l.ctx.TracingOptions.EnablePredictableDebugTimings {
				trace.Output, _ = sjson.DeleteBytes(trace.Output, "extensions.trace.response.headers.Date")
			}
		}
		if !l.ctx.TracingOptions.ExcludeLoadStats {
			if l.ctx.TracingOptions.EnablePredictableDebugTimings {
				trace.DurationLoadNano = 1
			} else {
				trace.DurationLoadNano = GetDurationNanoSinceTraceStart(ctx) - trace.DurationSinceStartNano
			}
			trace.DurationLoadPretty = time.Duration(trace.DurationLoadNano).String()
		}
	}
	if res.err != nil {
		if l.ctx.TracingOptions.Enable {
			trace.LoadError = res.err.Error()
			res.err = errors.WithStack(res.err)
		}
	}
}

func (l *Loader) compactJSON(data []byte) ([]byte, error) {
	dst := bytes.NewBuffer(make([]byte, len(data))[:0])
	err := json.Compact(dst, data)
	if err != nil {
		return nil, err
	}
	out := dst.Bytes()
	// Don't use arena here to avoid segfaults.
	// If we're not keeping the result long-term on the arena,
	// we just parse and re-marshal it to deduplicate object keys.
	// This is not a hot path so it's fine.
	// it's also not a hot path and not important to optimize
	// arena requires the parsed content to be on the arena as well
	v, err := astjson.ParseBytes(out)
	if err != nil {
		return nil, err
	}
	astjson.DeduplicateObjectKeysRecursively(v)
	return v.MarshalTo(nil), nil
}
