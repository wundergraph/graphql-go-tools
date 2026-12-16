package grpcdatasource

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"
)

// responseHeaderNames are the response metadata keys reported as headers:
// every one cache decisions read. Others (content-type, grpc-*) are
// transport details.
var responseHeaderNames = [...]metadataName{
	{"Cache-Control", "cache-control"},
	{"Age", "age"},
	{"Expires", "expires"},
	{"Date", "date"},
	{"Last-Modified", "last-modified"},
	{"Vary", "vary"},
}

// metadataName is a header name and the lowercase key gRPC metadata uses.
type metadataName struct {
	canonical, lower string
}

var (
	cacheTagName        = metadataName{"Cache-Tag", cacheTagKey}
	cacheEntityTagsName = metadataName{"Cache-Entity-Tags", cacheEntityTagsKey}
)

const (
	// cacheTagKey lists tags for everything one call returned, comma separated.
	cacheTagKey = "cache-tag"
	// cacheEntityTagsKey is JSON, one tag list per item the call answered.
	cacheEntityTagsKey = "cache-entity-tags"

	// Per call, as the cache's per-entry limits: more is dropped, not truncated.
	// A root fetch is one entry, so its calls together are held to them too.
	maxCacheTagsPerCall     = 10_000
	maxCacheTagBytesPerCall = 256 * 1024
	// maxCacheTagRawBytesPerCall bounds the cache-tag values read, repeats included.
	maxCacheTagRawBytesPerCall = 4 * maxCacheTagBytesPerCall
	// maxCacheTagBytesPerFetch and maxCacheTagsPerFetch bound the tags one
	// fetch declares, counting a call's tags once per entity; beyond either
	// the fetch declares none. cache-entity-tags JSON is bounded per call.
	maxCacheTagBytesPerFetch = 4 << 20
	maxCacheTagsPerFetch     = 100_000
)

// callMetadata is what one call answered besides its message. Written by the
// transport, in the goroutine that runs the call.
type callMetadata struct {
	// header holds responseHeaderNames from header, then trailer, metadata.
	header http.Header
	// receivedAt is when the response arrived.
	receivedAt    time.Time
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

// recordGRPC records gRPC header and trailer metadata, whose keys are lowercase.
func (m *callMetadata) recordGRPC(header, trailer metadata.MD) {
	m.record(func(n metadataName) []string { return header[n.lower] }, func(n metadataName) []string { return trailer[n.lower] })
}

// recordConnect records Connect response headers and trailers, whose keys are canonical.
func (m *callMetadata) recordConnect(header, trailer http.Header) {
	m.record(func(n metadataName) []string { return header[n.canonical] }, func(n metadataName) []string { return trailer[n.canonical] })
}

func (m *callMetadata) record(header, trailer func(metadataName) []string) {
	m.receivedAt = time.Now()
	if m.header == nil {
		m.header = make(http.Header)
	}
	sources := [2]func(metadataName) []string{header, trailer}
	for _, get := range sources {
		for _, name := range responseHeaderNames {
			if values := get(name); len(values) > 0 {
				m.header[name.canonical] = append(m.header[name.canonical], values...)
			}
		}
	}
	m.tags = parseCacheTags(header(cacheTagName), trailer(cacheTagName))
	for _, get := range sources {
		values := get(cacheEntityTagsName)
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

// declaresTags reports whether the call sent any cache tags.
func (m *callMetadata) declaresTags() bool {
	return m != nil && (len(m.tags) > 0 || m.entityTagsSet)
}

// parseCacheTags reads comma separated cache-tag values, nil past the per call limits.
func parseCacheTags(lists ...[]string) []string {
	raw := 0
	for _, values := range lists {
		for _, v := range values {
			raw += len(v)
		}
	}
	if raw > maxCacheTagRawBytesPerCall {
		return nil
	}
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
	// items is the number of results a resolver call answered.
	items int
}

// cacheTags is what the calls declared, as a GraphQL subgraph declares it in
// extensions: one flat list for a root fetch, or one list per _entities
// position. Nil when nothing was declared or the fetch's tags are over budget.
func cacheTags(calls []callTags, entities int, isEntityFetch bool) (flat []string, perEntity [][]string) {
	if !isEntityFetch {
		var set tagSet
		for _, c := range calls {
			m := c.metadata
			set.add(m.tags...)
			// One entry: a resolver's per-item tags all apply. Count mismatch drops them.
			if m.entityTagsSet && len(m.entityTags) == c.items {
				for _, tags := range m.entityTags {
					set.add(tags...)
				}
			}
			if len(set.list) > maxCacheTagsPerCall || set.bytes > maxCacheTagBytesPerCall {
				return nil, nil
			}
		}
		return set.list, nil
	}

	var sets []tagSet
	totalBytes, totalTags := 0, 0
	declared := false
	for _, c := range calls {
		m := c.metadata
		if len(m.tags) == 0 && !m.entityTagsSet {
			continue
		}
		positions := c.positions
		if positions == nil {
			positions = make([]int, entities)
			for i := range positions {
				positions[i] = i
			}
		}
		// A resolver answers several items per entity: its cache-tag once each.
		tagged := make([]bool, entities)
		distinct := 0
		for _, pos := range positions {
			if pos >= 0 && pos < entities && !tagged[pos] {
				tagged[pos] = true
				distinct++
			}
		}
		// Budget the call's cache-tag across its entities before copying it.
		tagBytes := 0
		for _, tag := range m.tags {
			tagBytes += len(tag)
		}
		totalBytes += tagBytes * distinct
		totalTags += len(m.tags) * distinct
		if totalBytes > maxCacheTagBytesPerFetch || totalTags > maxCacheTagsPerFetch {
			return nil, nil
		}
		if sets == nil {
			sets = make([]tagSet, entities)
		}
		// Positional, as for a GraphQL subgraph: a count mismatch drops them.
		perItem := m.entityTagsSet && len(m.entityTags) == len(positions)
		for j, pos := range positions {
			if pos < 0 || pos >= entities {
				continue
			}
			if tagged[pos] {
				tagged[pos] = false
				sets[pos].add(m.tags...)
			}
			if perItem {
				before, beforeCount := sets[pos].bytes, len(sets[pos].list)
				sets[pos].add(m.entityTags[j]...)
				totalBytes += sets[pos].bytes - before
				totalTags += len(sets[pos].list) - beforeCount
				if totalBytes > maxCacheTagBytesPerFetch || totalTags > maxCacheTagsPerFetch {
					return nil, nil
				}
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
