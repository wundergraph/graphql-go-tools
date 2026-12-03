package grpcdatasource

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"google.golang.org/grpc/metadata"
)

// responseHeaderNames are the response metadata keys reported as headers:
// every one cache decisions read. Others (content-type, grpc-*) are
// transport details.
var responseHeaderNames = []string{"Cache-Control", "Age", "Expires", "Date", "Last-Modified", "Vary"}

const (
	// cacheTagKey lists tags for everything one call returned, comma separated.
	cacheTagKey = "cache-tag"
	// cacheEntityTagsKey is JSON, one tag list per item the call answered.
	cacheEntityTagsKey = "cache-entity-tags"

	// Per call, as the cache's per-entry limits: more is dropped, not truncated.
	maxCacheTagsPerCall     = 10_000
	maxCacheTagBytesPerCall = 256 * 1024
	// maxCacheTagBytesPerFetch bounds the tags one fetch declares; beyond it
	// the fetch declares none. cache-entity-tags JSON is bounded per call.
	maxCacheTagBytesPerFetch = 4 << 20
)

// callMetadata is what one call answered besides its message. Written by the
// transport, in the goroutine that runs the call.
type callMetadata struct {
	// header holds responseHeaderNames from header, then trailer, metadata.
	header        http.Header
	tags          []string
	entityTags    [][]string
	entityTagsSet bool
}

type callMetadataKey struct{}

func withCallMetadata(ctx context.Context) (context.Context, *callMetadata) {
	// Headers even if a transport records none.
	m := &callMetadata{header: make(http.Header)}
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
	sources := []func(string) []string{header, trailer}
	for _, get := range sources {
		for _, name := range responseHeaderNames {
			for _, v := range get(name) {
				m.header.Add(name, v)
			}
		}
	}
	m.tags = parseCacheTags(header(cacheTagKey), trailer(cacheTagKey))
	for _, get := range sources {
		values := get(cacheEntityTagsKey)
		if len(values) == 0 {
			continue
		}
		// The first of header, then trailer. Invalid or oversized JSON costs
		// this call its per-item tags only.
		if len(values[0]) <= maxCacheTagBytesPerCall && json.Unmarshal([]byte(values[0]), &m.entityTags) == nil {
			m.entityTagsSet = true
		} else {
			m.entityTags = nil
		}
		return
	}
}

// parseCacheTags reads comma separated cache-tag values, nil past the per call limits.
func parseCacheTags(lists ...[]string) []string {
	var set tagSet
	for _, values := range lists {
		for _, v := range values {
			for tag := range strings.SplitSeq(v, ",") {
				set.add(strings.TrimSpace(tag))
				if len(set.list) > maxCacheTagsPerCall || set.bytes > maxCacheTagBytesPerCall {
					return nil
				}
			}
		}
	}
	return set.list
}

// tagSet keeps tags in first-seen order without duplicates.
type tagSet struct {
	list  []string
	seen  map[string]struct{}
	bytes int
}

func (s *tagSet) add(tags ...string) {
	for _, tag := range tags {
		if tag == "" {
			continue
		}
		if s.seen == nil {
			s.seen = make(map[string]struct{})
		}
		if _, ok := s.seen[tag]; ok {
			continue
		}
		s.seen[tag] = struct{}{}
		s.list = append(s.list, tag)
		s.bytes += len(tag)
	}
}

// callTags is what one call declared, and the _entities position of each item
// it answered: nil when it answered for every entity or the fetch has none.
type callTags struct {
	metadata  *callMetadata
	positions []int
}

// cacheTags is what the calls declared, as a GraphQL subgraph declares it in
// extensions: one flat list for a root fetch, or one list per _entities
// position. Nil when nothing was declared or the fetch's tags are over budget.
func cacheTags(calls []callTags, entities int, isEntityFetch bool) (flat []string, perEntity [][]string) {
	if !isEntityFetch {
		var set tagSet
		for _, c := range calls {
			set.add(c.metadata.tags...)
		}
		if set.bytes > maxCacheTagBytesPerFetch {
			return nil, nil
		}
		return set.list, nil
	}

	var sets []tagSet
	total := 0
	declared := false
	for _, c := range calls {
		m := c.metadata
		if len(m.tags) == 0 && !m.entityTagsSet {
			continue
		}
		if sets == nil {
			sets = make([]tagSet, entities)
		}
		positions := c.positions
		if positions == nil {
			positions = make([]int, entities)
			for i := range positions {
				positions[i] = i
			}
		}
		// Positional, as for a GraphQL subgraph: a count mismatch drops them.
		perItem := m.entityTagsSet && len(m.entityTags) == len(positions)
		// A resolver answers several items per entity: its cache-tag once each.
		tagged := make([]bool, entities)
		for j, pos := range positions {
			if pos < 0 || pos >= entities {
				continue
			}
			before := sets[pos].bytes
			if !tagged[pos] {
				tagged[pos] = true
				sets[pos].add(m.tags...)
			}
			if perItem {
				sets[pos].add(m.entityTags[j]...)
			}
			total += sets[pos].bytes - before
			if total > maxCacheTagBytesPerFetch {
				return nil, nil
			}
			declared = declared || len(sets[pos].list) > 0
		}
	}
	if !declared {
		return nil, nil
	}
	perEntity = make([][]string, entities)
	for i := range sets {
		perEntity[i] = sets[i].list
	}
	return nil, perEntity
}

// combinedHeaders is every call's headers in one set, as an HTTP response
// with repeated lines. Cache decisions read the calls' own headers.
func combinedHeaders(calls []http.Header) http.Header {
	out := make(http.Header)
	for _, h := range calls {
		for name, values := range h {
			out[name] = append(out[name], values...)
		}
	}
	return out
}
