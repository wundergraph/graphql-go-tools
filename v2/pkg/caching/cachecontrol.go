package caching

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/cache"
)

//go:generate go tool stringer -type=StoreDecision -linecomment -output=storedecision_string.go

// StoreDecision is what became of a response on its way into the cache.
// Order matters: lower wins when merged. Insert new values in check order.
type StoreDecision uint8

const (
	// StoreDecisionNone is a response nothing was decided for: the fetch was
	// answered from the cache, or is not cached at all.
	StoreDecisionNone                StoreDecision = iota // none
	StoreDecisionStored                                   // stored
	StoreDecisionFetchFailed                              // fetch_failed
	StoreDecisionUncacheableStatus                        // uncacheable_status
	StoreDecisionResponseErrors                           // response_errors
	StoreDecisionInvalidResponse                          // invalid_response
	StoreDecisionInvalidCacheControl                      // invalid_cache_control
	StoreDecisionNoStore                                  // no_store
	StoreDecisionNoCache                                  // no_cache
	StoreDecisionNoDirective                              // no_directive
	StoreDecisionNoLifetime                               // no_lifetime
	StoreDecisionUnusableVary                             // unusable_vary
	StoreDecisionPrivateWithoutID                         // private_without_id
	StoreDecisionNoEntity                                 // no_entity
)

// CacheableStatus reports whether a response with this status may be stored:
// 200 or 203, or 0 from a data source without HTTP. A cache without Range or
// validation must not store 206 or 304 (RFC 9111 §3).
func CacheableStatus(code int) bool {
	return code == 0 || code == http.StatusOK || code == http.StatusNonAuthoritativeInfo
}

// CachePolicy is what a response allows the cache and the client. Decision
// is StoreDecisionStored, or why it is not stored; the rest is zero then.
type CachePolicy struct {
	Decision StoreDecision

	// TTL is how long the router may keep it: s-maxage, else max-age, else
	// Expires, else the fallback, net of Age.
	TTL time.Duration
	// ClientTTL is how long a client may keep it: max-age, else Expires, net
	// of Age, never over TTL. Zero when SharedOnly.
	ClientTTL time.Duration
	// SharedOnly is a shareable response with no max-age or Expires: s-maxage,
	// or public on the fallback. Clients get no lifetime from it. Without
	// public a fallback lifetime stays a max-age, as s-maxage would grant
	// sharing.
	SharedOnly bool

	// Public is the response's own public directive.
	Public bool
	// AnyPublic is whether any response said public; Public for one.
	AnyPublic bool
	// Private is stored per user only: private, or a request with
	// Authorization the response did not allow to be shared.
	Private bool
}

// CachePolicyOf reads what a response allows the cache and the client. sent
// is the request the subgraph answered: one carrying Authorization is only
// shared when the response allows it (RFC 9111 §3.5), and is otherwise
// private.
func CachePolicyOf(headers, sent http.Header, defaultTTL time.Duration) CachePolicy {
	cc, err := cache.ParseCacheControlResponse(headers)
	if err != nil {
		return CachePolicy{Decision: StoreDecisionInvalidCacheControl}
	}

	if cc.NoStore {
		return CachePolicy{Decision: StoreDecisionNoStore}
	}

	// Unqualified no-cache is not reusable in any form. no-cache="field" only
	// bars the named headers, and entries store no headers.
	if cc.NoCache != nil && !cc.NoCache.Qualified() {
		return CachePolicy{Decision: StoreDecisionNoCache}
	}

	private := cc.Private != nil
	if sent.Get("Authorization") != "" && !cc.Public && cc.SMaxAge == nil && !cc.MustRevalidate {
		private = true
	}

	// Explicit freshness takes precedence over the configured fallback.
	// Time already spent in upstream caches is gone (RFC 9111 §4.2.3).
	spent := age(headers)
	hasExpires := len(headers.Values("Expires")) > 0
	var ttl time.Duration
	switch {
	case cc.SMaxAge != nil:
		ttl = cc.SMaxAge.AsDuration() - spent
	case cc.MaxAge != nil:
		ttl = cc.MaxAge.AsDuration() - spent
	case hasExpires:
		ttl = expiresTTL(headers, spent)
	case !cc.HasCachingDirectives():
		// Only recognized cache directives opt into the configured fallback.
		return CachePolicy{Decision: StoreDecisionNoDirective}
	default:
		ttl = defaultTTL - spent
	}
	if ttl <= 0 {
		return CachePolicy{Decision: StoreDecisionNoLifetime}
	}

	p := CachePolicy{Decision: StoreDecisionStored, TTL: ttl, Public: cc.Public, AnyPublic: cc.Public, Private: private}
	// A client's lifetime is max-age, else Expires; s-maxage is for shared
	// caches only (RFC 9111 §5.2.2.10).
	switch {
	case cc.MaxAge != nil:
		p.ClientTTL = cc.MaxAge.AsDuration() - spent
	case hasExpires:
		p.ClientTTL = expiresTTL(headers, spent)
	case !private && (cc.SMaxAge != nil || cc.Public):
		p.SharedOnly = true
		return p
	default:
		p.ClientTTL = ttl
	}
	p.ClientTTL = min(max(p.ClientTTL, 0), ttl)
	return p
}

// MostRestrictive is one entry's policy from several responses, each read
// by CachePolicyOf: not stored if any is not, for the earliest reason; else
// the shortest lifetime, private if any, public only if all. Clients get the
// shortest lifetime any response gave them, as across fetches.
func MostRestrictive(policies []CachePolicy) CachePolicy {
	if len(policies) == 0 {
		return CachePolicy{Decision: StoreDecisionNoDirective}
	}
	out := policies[0]
	for _, p := range policies {
		if p.Decision != StoreDecisionStored && (out.Decision == StoreDecisionStored || p.Decision < out.Decision) {
			out.Decision = p.Decision
		}
	}
	if out.Decision != StoreDecisionStored {
		return CachePolicy{Decision: out.Decision}
	}
	for _, p := range policies[1:] {
		out.TTL = min(out.TTL, p.TTL)
		out.Public = out.Public && p.Public
		out.AnyPublic = out.AnyPublic || p.AnyPublic
		out.Private = out.Private || p.Private
	}
	// A shared-only response gives clients nothing to take the minimum of.
	out.ClientTTL, out.SharedOnly = 0, true
	for _, p := range policies {
		if p.SharedOnly {
			continue
		}
		if out.SharedOnly || p.ClientTTL < out.ClientTTL {
			out.ClientTTL = p.ClientTTL
		}
		out.SharedOnly = false
	}
	if out.Private {
		out.SharedOnly = false
		out.Public = false
		out.AnyPublic = false
	}
	out.ClientTTL = min(out.ClientTTL, out.TTL)
	return out
}

// expiresTTL is what Expires leaves after spent: Expires less Date, or less
// now without a Date, and never past Expires itself, whatever Date said. An
// invalid Expires, "0" included, is already expired (RFC 9111 §5.3).
func expiresTTL(headers http.Header, spent time.Duration) time.Duration {
	expires, err := http.ParseTime(headers.Get("Expires"))
	if err != nil {
		return 0
	}
	date, err := http.ParseTime(headers.Get("Date"))
	if err != nil {
		date = time.Now()
	}
	return min(expires.Sub(date)-spent, time.Until(expires))
}

// age is the Age header, zero when absent or invalid. A list uses its first
// member (RFC 9111 §5.1). ParseUint takes digits only, as delta-seconds is;
// overflow is older than anything storable.
func age(headers http.Header) time.Duration {
	first, _, _ := strings.Cut(headers.Get("Age"), ",")
	seconds, err := strconv.ParseUint(strings.TrimSpace(first), 10, 64)
	if errors.Is(err, strconv.ErrRange) || seconds > math.MaxInt64/uint64(time.Second) {
		return math.MaxInt64
	}
	if err != nil {
		return 0
	}
	return time.Duration(seconds) * time.Second
}
