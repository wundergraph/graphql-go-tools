package grpcdatasource

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/httpclient"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/grpctest"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/grpctest/productv1"
)

// The response cache only accepts root fetches with this identifier.
func TestDataSourceIdentifier(t *testing.T) {
	require.Equal(t, "*grpcdatasource.DataSource", reflect.TypeFor[*DataSource]().String())
}

// setupHeaderGRPCServer answers each method with the metadata in headers,
// keyed by method name, e.g. "QueryUsers".
func setupHeaderGRPCServer(t *testing.T, headers map[string]metadata.MD) *grpc.ClientConn {
	return setupMetadataGRPCServer(t, headers, nil)
}

// setupMetadataGRPCServer is setupHeaderGRPCServer with trailer metadata too.
func setupMetadataGRPCServer(t *testing.T, headers, trailers map[string]metadata.MD) *grpc.ClientConn {
	return setupInterceptedGRPCServer(t, func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		method := info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]
		if md, ok := headers[method]; ok {
			if err := grpc.SetHeader(ctx, md); err != nil {
				return nil, err
			}
		}
		if md, ok := trailers[method]; ok {
			if err := grpc.SetTrailer(ctx, md); err != nil {
				return nil, err
			}
		}
		return handler(ctx, req)
	})
}

// setupInterceptedGRPCServer serves the mock product service behind interceptor.
func setupInterceptedGRPCServer(t *testing.T, interceptor grpc.UnaryServerInterceptor) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer(grpc.UnaryInterceptor(interceptor))
	productv1.RegisterProductServiceServer(server, &grpctest.MockService{})
	go func() { _ = server.Serve(lis) }()

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithLocalDNSResolution(),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
		server.Stop()
		_ = lis.Close()
	})
	return conn
}

// loadResponseContext runs query with sent as the request headers and returns
// what the loader reads in place of an HTTP subgraph's response.
func loadResponseContext(t *testing.T, conn *grpc.ClientConn, query string, sent http.Header) (*httpclient.ResponseContext, string) {
	t.Helper()
	schemaDoc := grpctest.MustGraphQLSchema(t)
	queryDoc, report := astparser.ParseGraphqlDocumentString(query)
	require.False(t, report.HasErrors(), report.Error())
	compiler, err := NewProtoCompiler(grpctest.MustProtoSchema(t), testMapping())
	require.NoError(t, err)

	ds, err := NewDataSource(NewGRPCTransport(conn), DataSourceConfig{
		Operation:    &queryDoc,
		Definition:   &schemaDoc,
		SubgraphName: "Products",
		Mapping:      testMapping(),
		Compiler:     compiler,
	})
	require.NoError(t, err)

	ctx, rc := httpclient.InjectResponseContext(t.Context())
	out, err := ds.Load(ctx, sent, fmt.Appendf(nil, `{"query":%q,"body":{}}`, query))
	require.NoError(t, err)
	require.Zero(t, rc.StatusCode, "the reported status stays 0")
	require.NotNil(t, rc.Response)
	require.NotNil(t, rc.Response.Request)
	return rc, string(out)
}

func TestLoadReportsResponse(t *testing.T) {
	t.Run("one RPC's cache metadata is the response's headers, without transport metadata", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers": metadata.Pairs("cache-control", "max-age=60", "vary", "x-tenant", "last-modified", "Wed, 01 Jan 2025 00:00:00 GMT", "x-other", "1"),
		})
		rc, _ := loadResponseContext(t, conn, `query { users { id } }`, nil)
		require.Equal(t, http.Header{
			"Cache-Control": {"max-age=60"},
			"Vary":          {"x-tenant"},
			"Last-Modified": {"Wed, 01 Jan 2025 00:00:00 GMT"},
		}, rc.Response.Header)
		require.Nil(t, rc.ResponseParts, "one RPC is one response")
	})

	t.Run("a successful fetch counts as 200 for cache decisions", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, nil)
		rc, _ := loadResponseContext(t, conn, `query { users { id } }`, nil)
		require.Equal(t, http.StatusOK, rc.DecisionStatusCode)
		require.Empty(t, rc.Response.Header, "an RPC without metadata is a response without headers")
	})

	t.Run("a failed RPC counts as 500 for cache decisions", func(t *testing.T) {
		conn := setupInterceptedGRPCServer(t, func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			_ = grpc.SetHeader(ctx, metadata.Pairs("cache-control", "max-age=60"))
			return nil, status.Error(codes.Unavailable, "down")
		})
		rc, out := loadResponseContext(t, conn, `query { users { id } }`, nil)
		require.Contains(t, out, `"errors"`)
		require.Equal(t, http.StatusInternalServerError, rc.DecisionStatusCode)
		require.Empty(t, rc.Response.Header)
	})

	t.Run("the request the response answers carries the headers sent", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, nil)
		sent := http.Header{"Authorization": {"Bearer x"}, "Cache-Control": {"no-cache"}}
		rc, _ := loadResponseContext(t, conn, `query { users { id } }`, sent)
		require.Equal(t, sent, rc.Response.Request.Header)
		require.Equal(t, http.MethodPost, rc.Response.Request.Method)
	})

	t.Run("several RPCs are each reported as their own response", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers":                  metadata.Pairs("cache-control", "private, max-age=30", "vary", "x-user"),
			"QueryCategories":             metadata.Pairs("cache-control", "public, max-age=60", "vary", "x-tenant"),
			"ResolveCategoryProductCount": metadata.Pairs("cache-control", "public, max-age=90"),
		})
		rc, _ := loadResponseContext(t, conn, `query { categories { id productCount } users { id } }`, nil)
		got := make([]string, len(rc.ResponseParts))
		for i, part := range rc.ResponseParts {
			got[i] = part.Get("Cache-Control")
		}
		require.ElementsMatch(t, []string{"private, max-age=30", "public, max-age=60", "public, max-age=90"}, got)
		require.Equal(t, http.StatusOK, rc.DecisionStatusCode)
	})

	t.Run("several RPCs where one sends no metadata report a part without headers", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers": metadata.Pairs("cache-control", "max-age=30"),
		})
		rc, _ := loadResponseContext(t, conn, `query { categories { id } users { id } }`, nil)
		require.Len(t, rc.ResponseParts, 2)
		got := []string{rc.ResponseParts[0].Get("Cache-Control"), rc.ResponseParts[1].Get("Cache-Control")}
		require.ElementsMatch(t, []string{"max-age=30", ""}, got)
	})
}

func TestMergeResponseHeaders(t *testing.T) {
	h := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			out.Add(kv[i], kv[i+1])
		}
		return out
	}

	tests := []struct {
		name  string
		calls []http.Header
		want  http.Header
	}{
		{
			name:  "no-store in any RPC makes the whole response no-store",
			calls: []http.Header{h("Cache-Control", "max-age=60"), h("Cache-Control", "no-store")},
			want:  h("Cache-Control", "no-store"),
		},
		{
			name:  "unqualified no-cache in any RPC makes the whole response no-cache",
			calls: []http.Header{h("Cache-Control", "max-age=60"), h("Cache-Control", "no-cache")},
			want:  h("Cache-Control", "no-cache"),
		},
		{
			name:  "an invalid Cache-Control in any RPC is reported as it came",
			calls: []http.Header{h("Cache-Control", "max-age=60"), h("Cache-Control", "max-age=abc")},
			want:  h("Cache-Control", "max-age=abc"),
		},
		{
			name:  "an RPC without directives leaves the whole response without directives",
			calls: []http.Header{h("Cache-Control", "max-age=60"), h()},
			want:  nil,
		},
		{
			name:  "public only when every RPC is public",
			calls: []http.Header{h("Cache-Control", "public, max-age=60"), h("Cache-Control", "max-age=30")},
			want:  h("Cache-Control", "max-age=30"),
		},
		{
			name:  "public when every RPC is public",
			calls: []http.Header{h("Cache-Control", "public, max-age=60"), h("Cache-Control", "public, max-age=30")},
			want:  h("Cache-Control", "public, max-age=30"),
		},
		{
			name:  "s-maxage is the shortest shared lifetime and max-age the shortest client lifetime",
			calls: []http.Header{h("Cache-Control", "max-age=60, s-maxage=20"), h("Cache-Control", "max-age=30")},
			want:  h("Cache-Control", "max-age=30, s-maxage=20"),
		},
		{
			name:  "Age is subtracted from each RPC's lifetime",
			calls: []http.Header{h("Cache-Control", "max-age=60", "Age", "50"), h("Cache-Control", "max-age=30")},
			want:  h("Cache-Control", "max-age=10"),
		},
		{
			name:  "an RPC with only a lifetimeless directive leaves the lifetime to the others",
			calls: []http.Header{h("Cache-Control", "public"), h("Cache-Control", "max-age=30")},
			want:  h("Cache-Control", "max-age=30"),
		},
		{
			name:  "Expires counts as a lifetime",
			calls: []http.Header{h("Expires", time.Now().Add(20*time.Second).UTC().Format(http.TimeFormat)), h("Cache-Control", "max-age=30")},
			want:  h("Cache-Control", "max-age=19"),
		},
		{
			name:  "must-revalidate in any RPC is kept",
			calls: []http.Header{h("Cache-Control", "max-age=60, must-revalidate"), h("Cache-Control", "max-age=30")},
			want:  h("Cache-Control", "max-age=30, must-revalidate"),
		},
		{
			name:  "Vary * in any RPC makes the whole response vary on everything",
			calls: []http.Header{h("Cache-Control", "max-age=60", "Vary", "x-a"), h("Cache-Control", "max-age=30", "Vary", "*")},
			want:  h("Cache-Control", "max-age=30", "Vary", "*"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeResponseHeaders(tt.calls)
			if tt.want != nil && tt.want.Get("Expires") == "" && strings.Contains(tt.name, "Expires") {
				// Expires is read against now; allow one second of drift.
				require.Contains(t, []string{"max-age=19", "max-age=20"}, got.Get("Cache-Control"))
				return
			}
			require.Equal(t, tt.want, got)
		})
	}
}

type loadedResponse struct {
	Data       json.RawMessage `json:"data"`
	Errors     json.RawMessage `json:"errors"`
	Extensions *struct {
		RootTags   []string   `json:"apolloCacheTags"`
		EntityTags [][]string `json:"apolloEntityCacheTags"`
	} `json:"extensions"`
}

// loadTagged runs an operation and returns the parsed output and the response headers.
func loadTagged(t *testing.T, conn *grpc.ClientConn, query, body string, federation plan.FederationFieldConfigurations) (loadedResponse, http.Header) {
	t.Helper()
	schemaDoc := grpctest.MustGraphQLSchema(t)
	queryDoc, report := astparser.ParseGraphqlDocumentString(query)
	require.False(t, report.HasErrors(), report.Error())
	compiler, err := NewProtoCompiler(grpctest.MustProtoSchema(t), testMapping())
	require.NoError(t, err)
	ds, err := NewDataSource(NewGRPCTransport(conn), DataSourceConfig{
		Operation:         &queryDoc,
		Definition:        &schemaDoc,
		SubgraphName:      "Products",
		Mapping:           testMapping(),
		Compiler:          compiler,
		FederationConfigs: federation,
	})
	require.NoError(t, err)

	ctx, rc := httpclient.InjectResponseContext(t.Context())
	out, err := ds.Load(ctx, nil, fmt.Appendf(nil, `{"query":%q,"body":%s}`, query, body))
	require.NoError(t, err)
	var resp loadedResponse
	require.NoError(t, json.Unmarshal(out, &resp), string(out))
	require.Empty(t, resp.Errors, string(out))
	var header http.Header
	if rc.Response != nil {
		header = rc.Response.Header
	}
	return resp, header
}

func TestLoadDeclaresCacheTags(t *testing.T) {
	const productLookup = `query($representations: [_Any!]!) { _entities(representations: $representations) { ...on Product { id name } ...on Storage { id name } } }`
	productFederation := plan.FederationFieldConfigurations{
		{TypeName: "Product", SelectionSet: "id"},
		{TypeName: "Storage", SelectionSet: "id"},
	}

	t.Run("a root RPC's cache-tag metadata becomes apolloCacheTags", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers": metadata.Pairs("cache-tag", "user, list", "cache-tag", "all"),
		})
		resp, _ := loadTagged(t, conn, `query { users { id } }`, `{}`, nil)
		require.NotNil(t, resp.Extensions)
		require.Equal(t, []string{"user", "list", "all"}, resp.Extensions.RootTags)
		require.Nil(t, resp.Extensions.EntityTags)
	})

	t.Run("a root fetch of several RPCs declares the union of their tags, field resolvers included", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers":                  metadata.Pairs("cache-tag", "user"),
			"QueryCategories":             metadata.Pairs("cache-tag", "category"),
			"ResolveCategoryProductCount": metadata.Pairs("cache-tag", "count,category"),
		})
		resp, _ := loadTagged(t, conn, `query { categories { id productCount } users { id } }`, `{}`, nil)
		require.ElementsMatch(t, []string{"user", "category", "count"}, resp.Extensions.RootTags)
	})

	t.Run("cache-tag in trailer metadata is declared, and vary in trailer metadata is ignored", func(t *testing.T) {
		conn := setupMetadataGRPCServer(t,
			map[string]metadata.MD{"QueryUsers": metadata.Pairs("cache-control", "max-age=60", "cache-tag", "header-tag")},
			map[string]metadata.MD{"QueryUsers": metadata.Pairs("cache-tag", "trailer-tag", "vary", "x-late")},
		)
		resp, header := loadTagged(t, conn, `query { users { id } }`, `{}`, nil)
		require.Equal(t, []string{"header-tag", "trailer-tag"}, resp.Extensions.RootTags)
		require.Empty(t, header.Get("Vary"))
	})

	t.Run("cache-entity-tags lands at each entity's _entities position across entity types", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"LookupProductById": metadata.Pairs("cache-tag", "product", "cache-entity-tags", `[["product:1"],["product:2"]]`),
			"LookupStorageById": metadata.Pairs("cache-entity-tags", `[["storage:3"],["storage:4"]]`),
		})
		body := `{"variables":{"representations":[
			{"__typename":"Product","id":"1"},
			{"__typename":"Storage","id":"3"},
			{"__typename":"Product","id":"2"},
			{"__typename":"Storage","id":"4"}
		]}}`
		resp, _ := loadTagged(t, conn, productLookup, body, productFederation)
		require.Equal(t, [][]string{
			{"product", "product:1"},
			{"storage:3"},
			{"product", "product:2"},
			{"storage:4"},
		}, resp.Extensions.EntityTags)
		require.Nil(t, resp.Extensions.RootTags)
	})

	t.Run("an entity with no declared tags keeps an empty list so positions stay aligned", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"LookupProductById": metadata.Pairs("cache-entity-tags", `[["product:1"]]`),
		})
		body := `{"variables":{"representations":[{"__typename":"Storage","id":"3"},{"__typename":"Product","id":"1"}]}}`
		resp, _ := loadTagged(t, conn, productLookup, body, productFederation)
		require.Equal(t, [][]string{{}, {"product:1"}}, resp.Extensions.EntityTags)
	})

	t.Run("cache-entity-tags of the wrong length is dropped and cache-tag kept", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"LookupProductById": metadata.Pairs("cache-tag", "product", "cache-entity-tags", `[["product:1"]]`),
		})
		body := `{"variables":{"representations":[{"__typename":"Product","id":"1"},{"__typename":"Product","id":"2"}]}}`
		resp, _ := loadTagged(t, conn, productLookup, body, productFederation)
		require.Equal(t, [][]string{{"product"}, {"product"}}, resp.Extensions.EntityTags)
	})

	t.Run("cache-entity-tags that is not JSON is dropped and cache-tag kept", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"LookupProductById": metadata.Pairs("cache-tag", "product", "cache-entity-tags", `product:1`),
		})
		body := `{"variables":{"representations":[{"__typename":"Product","id":"1"}]}}`
		resp, _ := loadTagged(t, conn, productLookup, body, productFederation)
		require.Equal(t, [][]string{{"product"}}, resp.Extensions.EntityTags)
	})

	t.Run("a field resolver below _entities tags the entities it resolved", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"ResolveProductShippingEstimate": metadata.Pairs("cache-entity-tags", `[["ship:1"],["ship:2"]]`),
		})
		query := `query($representations: [_Any!]!, $input: ShippingEstimateInput!) { _entities(representations: $representations) { ...on Product { id shippingEstimate(input: $input) } } }`
		body := `{"variables":{"representations":[{"__typename":"Product","id":"1"},{"__typename":"Product","id":"2"}],"input":{"destination":"INTERNATIONAL","weight":10.0,"expedited":true}}}`
		resp, _ := loadTagged(t, conn, query, body, plan.FederationFieldConfigurations{{TypeName: "Product", SelectionSet: "id"}})
		require.Equal(t, [][]string{{"ship:1"}, {"ship:2"}}, resp.Extensions.EntityTags)
	})

	t.Run("without tag metadata the output carries no extensions", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers": metadata.Pairs("cache-control", "max-age=60"),
		})
		resp, _ := loadTagged(t, conn, `query { users { id } }`, `{}`, nil)
		require.Nil(t, resp.Extensions)
	})
}
