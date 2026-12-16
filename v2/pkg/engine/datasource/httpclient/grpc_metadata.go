package httpclient

import (
	"context"
	"net/http"
	"strings"

	"google.golang.org/grpc/metadata"
)

// WithGRPCHeaders appends headers to ctx's outgoing gRPC metadata, names
// lowercased, after what ctx already carries.
func WithGRPCHeaders(ctx context.Context, headers http.Header) context.Context {
	if len(headers) == 0 {
		return ctx
	}
	pairs := make([]string, 0, len(headers)*2)
	for name, values := range headers {
		name = strings.ToLower(name)
		for _, v := range values {
			pairs = append(pairs, name, v)
		}
	}
	return metadata.AppendToOutgoingContext(ctx, pairs...)
}

// GRPCOutgoingHeaders is ctx's outgoing gRPC metadata as headers, never nil.
// Interceptors' later changes are not seen.
func GRPCOutgoingHeaders(ctx context.Context) http.Header {
	// FromOutgoingContext returns a copy: its values are ours to keep.
	md, ok := metadata.FromOutgoingContext(ctx)
	out := make(http.Header, len(md))
	if !ok {
		return out
	}
	for name, values := range md {
		out[http.CanonicalHeaderKey(name)] = values
	}
	return out
}

// GRPCSentHeaders is what a gRPC call made with ctx and headers sends.
func GRPCSentHeaders(ctx context.Context, headers http.Header) http.Header {
	return GRPCOutgoingHeaders(WithGRPCHeaders(ctx, headers))
}
