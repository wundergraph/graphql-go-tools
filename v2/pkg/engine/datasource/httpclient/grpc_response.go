package httpclient

import (
	"net/http"
	"slices"
	"time"
)

// GRPCResponse is what a gRPC fetch reports in place of an HTTP response.
type GRPCResponse struct {
	// OK is whether every call succeeded.
	OK bool
	// Sent is the outgoing metadata every call went out with.
	Sent http.Header
	// Calls are each call's response headers, in call order.
	Calls []http.Header
	// Received is when each call's response arrived; zero if unknown.
	Received []time.Time
}

// DecisionStatus is a stand-in status for decisions that read one: 200 or 500.
func (g *GRPCResponse) DecisionStatus() int {
	if g.OK {
		return http.StatusOK
	}
	return http.StatusInternalServerError
}

// Header is every call's headers in one set, as repeated lines.
func (g *GRPCResponse) Header() http.Header {
	out := make(http.Header)
	for _, h := range g.Calls {
		for name, values := range h {
			out[name] = append(out[name], values...)
		}
	}
	return out
}

// Clone is a deep copy; nil for nil.
func (g *GRPCResponse) Clone() *GRPCResponse {
	if g == nil {
		return nil
	}
	out := &GRPCResponse{OK: g.OK, Sent: g.Sent.Clone(), Received: slices.Clone(g.Received)}
	if g.Calls != nil {
		out.Calls = make([]http.Header, len(g.Calls))
		for i, h := range g.Calls {
			out.Calls[i] = h.Clone()
		}
	}
	return out
}
