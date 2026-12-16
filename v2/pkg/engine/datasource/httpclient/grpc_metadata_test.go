package httpclient

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

func TestGRPCSentHeaders(t *testing.T) {
	t.Run("context metadata and headers are both sent, context first", func(t *testing.T) {
		ctx := metadata.AppendToOutgoingContext(t.Context(), "accept-language", "fr", "authorization", "Bearer x")
		got := GRPCSentHeaders(ctx, http.Header{"Accept-Language": {"en"}, "X-Tenant": {"a"}})
		require.Equal(t, http.Header{
			"Accept-Language": {"fr", "en"},
			"Authorization":   {"Bearer x"},
			"X-Tenant":        {"a"},
		}, got)
	})

	t.Run("without context metadata the headers are sent", func(t *testing.T) {
		require.Equal(t, http.Header{"X-Tenant": {"a"}}, GRPCSentHeaders(t.Context(), http.Header{"X-Tenant": {"a"}}))
	})

	t.Run("nothing to send is an empty set, not nil", func(t *testing.T) {
		require.NotNil(t, GRPCSentHeaders(t.Context(), nil))
	})

	t.Run("what was sent is read back from the call's context", func(t *testing.T) {
		ctx := metadata.AppendToOutgoingContext(t.Context(), "accept", "a")
		ctx = WithGRPCHeaders(ctx, http.Header{"X-Tenant": {"a"}})
		require.Equal(t, GRPCSentHeaders(metadata.AppendToOutgoingContext(t.Context(), "accept", "a"), http.Header{"X-Tenant": {"a"}}), GRPCOutgoingHeaders(ctx))
	})
}
