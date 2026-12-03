package grpcdatasource

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/cache"
)

// responseHeaderNames are the response metadata keys reported as headers:
// every one cache decisions read. Others (content-type, grpc-*) are
// transport details.
var responseHeaderNames = []string{"Cache-Control", "Age", "Expires", "Date", "Last-Modified", "Vary"}

const (
	// cacheTagKey lists tags for everything one RPC returned, comma separated.
	cacheTagKey = "cache-tag"
	// cacheEntityTagsKey is JSON, one tag list per entity the RPC looked up.
	cacheEntityTagsKey = "cache-entity-tags"
)

// callMetadata is what one RPC answered besides its message. Written by the
// transport, in the goroutine that runs the call.
type callMetadata struct {
	// header holds responseHeaderNames from header metadata only.
	header http.Header
	// tags and entityTags come from header and trailer metadata.
	tags          []string
	entityTags    [][]string
	entityTagsSet bool
}

type callMetadataKey struct{}

func withCallMetadata(ctx context.Context) (context.Context, *callMetadata) {
	m := &callMetadata{}
	return context.WithValue(ctx, callMetadataKey{}, m), m
}

func callMetadataFrom(ctx context.Context) *callMetadata {
	m, _ := ctx.Value(callMetadataKey{}).(*callMetadata)
	return m
}

// recordGRPC records gRPC header and trailer metadata.
func (m *callMetadata) recordGRPC(header, trailer metadata.MD) {
	m.record(header.Get, trailer.Get)
}

// recordConnect records Connect response headers and trailers.
func (m *callMetadata) recordConnect(header, trailer http.Header) {
	m.record(header.Values, trailer.Values)
}

func (m *callMetadata) record(header, trailer func(string) []string) {
	m.header = make(http.Header)
	for _, name := range responseHeaderNames {
		for _, v := range header(name) {
			m.header.Add(name, v)
		}
	}
	for _, get := range []func(string) []string{header, trailer} {
		for _, v := range get(cacheTagKey) {
			for tag := range strings.SplitSeq(v, ",") {
				if tag = strings.TrimSpace(tag); tag != "" && !slices.Contains(m.tags, tag) {
					m.tags = append(m.tags, tag)
				}
			}
		}
		if values := get(cacheEntityTagsKey); len(values) > 0 && !m.entityTagsSet {
			// Invalid JSON costs this call its per-entity tags only.
			if err := json.Unmarshal([]byte(values[0]), &m.entityTags); err == nil {
				m.entityTagsSet = true
			} else {
				m.entityTags = nil
			}
		}
	}
}

// mergedHeaders is the headers of the whole Load: one RPC's own, or all merged.
func mergedHeaders(calls []http.Header) http.Header {
	switch len(calls) {
	case 0:
		return nil
	case 1:
		if len(calls[0]) == 0 {
			return nil
		}
		return calls[0]
	}
	return mergeResponseHeaders(calls)
}

// cacheTags is what the RPCs declared, as a GraphQL subgraph declares it in
// extensions: one flat list for a root fetch, or one list per _entities
// position, placed through each call's entity index map. Nil when nothing
// was declared.
func cacheTags(results []fetchResult, entities int, isEntityFetch bool) (flat []string, perEntity [][]string) {
	add := func(dst []string, tags ...string) []string {
		for _, tag := range tags {
			if !slices.Contains(dst, tag) {
				dst = append(dst, tag)
			}
		}
		return dst
	}

	if !isEntityFetch {
		for _, r := range results {
			if r.metadata != nil {
				flat = add(flat, r.metadata.tags...)
			}
		}
		return flat, nil
	}

	perEntity = make([][]string, entities)
	declared := false
	for _, r := range results {
		m := r.metadata
		if m == nil || (len(m.tags) == 0 && !m.entityTagsSet) {
			continue
		}
		positions := []int(r.entityIndexMap)
		if positions == nil {
			positions = make([]int, entities)
			for i := range positions {
				positions[i] = i
			}
		}
		// Positional, as for a GraphQL subgraph: a count mismatch drops them.
		perCall := m.entityTagsSet && len(m.entityTags) == len(positions)
		for j, pos := range positions {
			if pos < 0 || pos >= entities {
				continue
			}
			perEntity[pos] = add(perEntity[pos], m.tags...)
			if perCall {
				perEntity[pos] = add(perEntity[pos], m.entityTags[j]...)
			}
			declared = declared || len(perEntity[pos]) > 0
		}
	}
	if !declared {
		return nil, nil
	}
	return nil, perEntity
}

// mergeResponseHeaders is the most restrictive of several RPCs' headers:
// invalid, no-store, no-cache, then silent win outright; else the shortest
// lifetimes, private if any, public if all, and every Vary name.
func mergeResponseHeaders(calls []http.Header) http.Header {
	parsed := make([]*cache.CacheControlResponse, len(calls))
	for i, h := range calls {
		cc, err := cache.ParseCacheControlResponse(h)
		if err != nil {
			return h
		}
		parsed[i] = cc
	}
	for _, cc := range parsed {
		if cc.NoStore {
			return http.Header{"Cache-Control": {"no-store"}}
		}
	}
	for _, cc := range parsed {
		if cc.NoCache != nil && !cc.NoCache.Qualified() {
			return http.Header{"Cache-Control": {"no-cache"}}
		}
	}
	for i, cc := range parsed {
		if !cc.HasCachingDirectives() && len(calls[i].Values("Expires")) == 0 {
			return nil
		}
	}

	var (
		shared, client     *time.Duration
		private, mustReval bool
		public             = true
		vary               []string
		varyAll            bool
	)
	for i, cc := range parsed {
		h := calls[i]
		spent := ageOf(h)
		if d, ok := sharedLifetime(cc, h, spent); ok {
			shared = minDuration(shared, d)
		}
		if d, ok := clientLifetime(cc, h, spent); ok {
			client = minDuration(client, d)
		}
		private = private || cc.Private != nil
		public = public && cc.Public
		mustReval = mustReval || cc.MustRevalidate
		for _, v := range h.Values("Vary") {
			for name := range strings.SplitSeq(v, ",") {
				name = strings.ToLower(strings.TrimSpace(name))
				switch {
				case name == "":
				case name == "*":
					varyAll = true
				case !slices.Contains(vary, name):
					vary = append(vary, name)
				}
			}
		}
	}

	var directives []string
	switch {
	case private:
		directives = append(directives, "private")
	case public:
		directives = append(directives, "public")
	}
	if client != nil {
		directives = append(directives, "max-age="+seconds(*client))
	}
	if shared != nil && (client == nil || seconds(*shared) != seconds(*client)) {
		directives = append(directives, "s-maxage="+seconds(*shared))
	}
	if mustReval {
		directives = append(directives, "must-revalidate")
	}

	out := http.Header{}
	if len(directives) > 0 {
		out.Set("Cache-Control", strings.Join(directives, ", "))
	}
	switch {
	case varyAll:
		out.Set("Vary", "*")
	case len(vary) > 0:
		out.Set("Vary", strings.Join(vary, ", "))
	}
	return out
}

// sharedLifetime: s-maxage, else max-age, else Expires; net of Age.
func sharedLifetime(cc *cache.CacheControlResponse, h http.Header, spent time.Duration) (time.Duration, bool) {
	if cc.SMaxAge != nil {
		return cc.SMaxAge.AsDuration() - spent, true
	}
	return clientLifetime(cc, h, spent)
}

// clientLifetime: max-age, else Expires; net of Age.
func clientLifetime(cc *cache.CacheControlResponse, h http.Header, spent time.Duration) (time.Duration, bool) {
	if cc.MaxAge != nil {
		return cc.MaxAge.AsDuration() - spent, true
	}
	if len(h.Values("Expires")) > 0 {
		expires, err := http.ParseTime(h.Get("Expires"))
		if err != nil {
			return 0, true
		}
		date, err := http.ParseTime(h.Get("Date"))
		if err != nil {
			date = time.Now()
		}
		return min(expires.Sub(date)-spent, time.Until(expires)), true
	}
	return 0, false
}

// ageOf is the Age header's first member, zero when absent or invalid,
// past any lifetime on overflow.
func ageOf(h http.Header) time.Duration {
	first, _, _ := strings.Cut(h.Get("Age"), ",")
	s, err := strconv.ParseUint(strings.TrimSpace(first), 10, 32)
	if errors.Is(err, strconv.ErrRange) {
		return math.MaxInt64
	}
	if err != nil {
		return 0
	}
	return time.Duration(s) * time.Second
}

func minDuration(cur *time.Duration, d time.Duration) *time.Duration {
	if cur == nil || d < *cur {
		return &d
	}
	return cur
}

func seconds(d time.Duration) string {
	return strconv.FormatInt(max(int64(d/time.Second), 0), 10)
}
