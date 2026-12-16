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
// what the loader reads: the gRPC response, with no HTTP response or request.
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
	require.Nil(t, rc.Response, "no HTTP response is made up")
	require.Nil(t, rc.Request)
	require.NotNil(t, rc.GRPC)
	return rc, string(out)
}

func TestLoadReportsResponse(t *testing.T) {
	t.Run("one RPC's cache metadata is its call's headers, without transport metadata", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers": metadata.Pairs("cache-control", "max-age=60", "vary", "x-tenant", "last-modified", "Wed, 01 Jan 2025 00:00:00 GMT", "x-other", "1"),
		})
		rc, _ := loadResponseContext(t, conn, `query { users { id } }`, nil)
		require.Equal(t, http.Header{
			"Cache-Control": {"max-age=60"},
			"Vary":          {"x-tenant"},
			"Last-Modified": {"Wed, 01 Jan 2025 00:00:00 GMT"},
		}, rc.GRPC.Calls[0])
		require.Len(t, rc.GRPC.Calls, 1, "one RPC is one call")
	})

	t.Run("a successful fetch is OK", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, nil)
		rc, _ := loadResponseContext(t, conn, `query { users { id } }`, nil)
		require.True(t, rc.GRPC.OK)
		require.Empty(t, rc.GRPC.Header(), "an RPC without metadata is a call without headers")
	})

	t.Run("a failed RPC is not OK and reports no headers", func(t *testing.T) {
		conn := setupInterceptedGRPCServer(t, func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			_ = grpc.SetHeader(ctx, metadata.Pairs("cache-control", "max-age=60"))
			return nil, status.Error(codes.Unavailable, "down")
		})
		rc, out := loadResponseContext(t, conn, `query { users { id } }`, nil)
		require.Contains(t, out, `"errors"`)
		require.False(t, rc.GRPC.OK)
		require.Empty(t, rc.GRPC.Calls)
	})

	t.Run("the metadata sent is reported", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, nil)
		sent := http.Header{"Authorization": {"Bearer x"}, "Cache-Control": {"no-cache"}}
		rc, _ := loadResponseContext(t, conn, `query { users { id } }`, sent)
		require.Equal(t, sent, rc.GRPC.Sent)
	})

	t.Run("the metadata sent includes what the context already had", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, nil)
		schemaDoc := grpctest.MustGraphQLSchema(t)
		query := `query { users { id } }`
		queryDoc, report := astparser.ParseGraphqlDocumentString(query)
		require.False(t, report.HasErrors(), report.Error())
		compiler, err := NewProtoCompiler(grpctest.MustProtoSchema(t), testMapping())
		require.NoError(t, err)
		ds, err := NewDataSource(NewGRPCTransport(conn), DataSourceConfig{
			Operation: &queryDoc, Definition: &schemaDoc, SubgraphName: "Products", Mapping: testMapping(), Compiler: compiler,
		})
		require.NoError(t, err)

		ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer ctx")
		ctx, rc := httpclient.InjectResponseContext(ctx)
		_, err = ds.Load(ctx, http.Header{"X-Tenant": {"a"}}, fmt.Appendf(nil, `{"query":%q,"body":{}}`, query))
		require.NoError(t, err)
		require.Equal(t, "Bearer ctx", rc.GRPC.Sent.Get("Authorization"))
		require.Equal(t, "a", rc.GRPC.Sent.Get("X-Tenant"))
	})

	t.Run("several RPCs are each reported as their own call", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers":                  metadata.Pairs("cache-control", "private, max-age=30", "vary", "x-user"),
			"QueryCategories":             metadata.Pairs("cache-control", "public, max-age=60", "vary", "x-tenant"),
			"ResolveCategoryProductCount": metadata.Pairs("cache-control", "public, max-age=90"),
		})
		rc, _ := loadResponseContext(t, conn, `query { categories { id productCount } users { id } }`, nil)
		got := make([]string, len(rc.GRPC.Calls))
		for i, part := range rc.GRPC.Calls {
			got[i] = part.Get("Cache-Control")
		}
		// Program order: the root calls in field order, then the resolver.
		require.Equal(t, []string{"public, max-age=60", "private, max-age=30", "public, max-age=90"}, got)
		require.True(t, rc.GRPC.OK)
		require.ElementsMatch(t, got, rc.GRPC.Header().Values("Cache-Control"), "the combined header holds every call's lines")
	})

	t.Run("several RPCs where one sends no metadata report a call without headers", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers": metadata.Pairs("cache-control", "max-age=30"),
		})
		rc, _ := loadResponseContext(t, conn, `query { categories { id } users { id } }`, nil)
		require.Len(t, rc.GRPC.Calls, 2)
		got := []string{rc.GRPC.Calls[0].Get("Cache-Control"), rc.GRPC.Calls[1].Get("Cache-Control")}
		require.ElementsMatch(t, []string{"max-age=30", ""}, got)
	})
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
	if rc.GRPC != nil {
		header = rc.GRPC.Header()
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

	t.Run("a root fetch folds a field resolver's cache-entity-tags into its flat tags", func(t *testing.T) {
		var contexts int
		conn := setupInterceptedGRPCServer(t, func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			if r, ok := req.(*productv1.ResolveCategoryProductCountRequest); ok {
				contexts = len(r.GetContext())
				lists := make([][]string, contexts)
				for i := range lists {
					lists[i] = []string{fmt.Sprintf("count:%s", r.GetContext()[i].GetId())}
				}
				encoded, err := json.Marshal(lists)
				if err != nil {
					return nil, err
				}
				if err := grpc.SetHeader(ctx, metadata.Pairs("cache-tag", "count", "cache-entity-tags", string(encoded))); err != nil {
					return nil, err
				}
			}
			return handler(ctx, req)
		})
		resp, _ := loadTagged(t, conn, `query { categories { id productCount } }`, `{}`, nil)
		require.Greater(t, contexts, 1)
		require.Len(t, resp.Extensions.RootTags, contexts+1)
		require.Equal(t, "count", resp.Extensions.RootTags[0])
		for _, tag := range resp.Extensions.RootTags[1:] {
			require.True(t, strings.HasPrefix(tag, "count:"), tag)
		}
		require.Nil(t, resp.Extensions.EntityTags)
	})

	t.Run("a root fetch drops a field resolver's cache-entity-tags of the wrong length and keeps cache-tag", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryCategories":             metadata.Pairs("cache-tag", "category"),
			"ResolveCategoryProductCount": metadata.Pairs("cache-tag", "count", "cache-entity-tags", `[["count:1"]]`),
		})
		resp, _ := loadTagged(t, conn, `query { categories { id productCount } }`, `{}`, nil)
		require.Equal(t, []string{"category", "count"}, resp.Extensions.RootTags)
	})

	t.Run("trailer metadata is read as header metadata is, for tags and directives alike", func(t *testing.T) {
		conn := setupMetadataGRPCServer(t,
			map[string]metadata.MD{"QueryUsers": metadata.Pairs("cache-control", "max-age=60", "cache-tag", "header-tag")},
			map[string]metadata.MD{"QueryUsers": metadata.Pairs("cache-tag", "trailer-tag", "vary", "x-late")},
		)
		resp, header := loadTagged(t, conn, `query { users { id } }`, `{}`, nil)
		require.Equal(t, []string{"header-tag", "trailer-tag"}, resp.Extensions.RootTags)
		require.Equal(t, "x-late", header.Get("Vary"))
	})

	t.Run("a root field aliased _entities still declares flat tags", func(t *testing.T) {
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers": metadata.Pairs("cache-tag", "user"),
		})
		resp, _ := loadTagged(t, conn, `query { _entities: users { id } }`, `{}`, nil)
		require.Equal(t, []string{"user"}, resp.Extensions.RootTags)
		require.Nil(t, resp.Extensions.EntityTags)
	})

	t.Run("cache-entity-tags over the per call size declares no per-item tags for that call", func(t *testing.T) {
		// One list for the one representation, so only its size can drop it.
		tags := make([]string, 0, maxCacheTagBytesPerCall/8)
		for i := range cap(tags) {
			tags = append(tags, fmt.Sprintf("tag-%05d", i))
		}
		encoded, err := json.Marshal([][]string{tags})
		require.NoError(t, err)
		require.Greater(t, len(encoded), maxCacheTagBytesPerCall)
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"LookupProductById": metadata.Pairs("cache-tag", "product", "cache-entity-tags", string(encoded)),
		})
		body := `{"variables":{"representations":[{"__typename":"Product","id":"1"}]}}`
		resp, _ := loadTagged(t, conn, `query($representations: [_Any!]!) { _entities(representations: $representations) { ...on Product { id name } } }`, body, plan.FederationFieldConfigurations{{TypeName: "Product", SelectionSet: "id"}})
		require.Equal(t, [][]string{{"product"}}, resp.Extensions.EntityTags)
	})

	t.Run("cache-tag over the per call size declares nothing for that call", func(t *testing.T) {
		long := strings.Repeat("x", 1000)
		tags := make([]string, maxCacheTagBytesPerCall/1000+1)
		for i := range tags {
			tags[i] = fmt.Sprintf("%s-%d", long, i)
		}
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers": metadata.Pairs("cache-tag", strings.Join(tags, ",")),
		})
		resp, _ := loadTagged(t, conn, `query { users { id } }`, `{}`, nil)
		require.Nil(t, resp.Extensions)
	})

	t.Run("cache-tag over the per call limit declares nothing for that call", func(t *testing.T) {
		tags := make([]string, maxCacheTagsPerCall+1)
		for i := range tags {
			tags[i] = fmt.Sprintf("t%d", i)
		}
		conn := setupHeaderGRPCServer(t, map[string]metadata.MD{
			"QueryUsers": metadata.Pairs("cache-tag", strings.Join(tags, ",")),
		})
		resp, _ := loadTagged(t, conn, `query { users { id } }`, `{}`, nil)
		require.Nil(t, resp.Extensions)
	})

	t.Run("a field resolver below an entity's nested list tags the entity each item belongs to", func(t *testing.T) {
		var contexts int
		conn := setupInterceptedGRPCServer(t, func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			if r, ok := req.(*productv1.ResolveSubcategoryItemCountRequest); ok {
				contexts = len(r.GetContext())
				lists := make([][]string, contexts)
				for i := range lists {
					lists[i] = []string{fmt.Sprintf("sub-%d", i)}
				}
				encoded, err := json.Marshal(lists)
				if err != nil {
					return nil, err
				}
				if err := grpc.SetHeader(ctx, metadata.Pairs("cache-entity-tags", string(encoded))); err != nil {
					return nil, err
				}
			}
			return handler(ctx, req)
		})
		query := `query($representations: [_Any!]!, $maxPrice: Int!) { _entities(representations: $representations) { ...on Product { id recommendedCategory(maxPrice: $maxPrice) { id subcategories { id itemCount } } } } }`
		body := `{"variables":{"maxPrice":1000,"representations":[{"__typename":"Product","id":"1"},{"__typename":"Product","id":"2"}]}}`
		resp, _ := loadTagged(t, conn, query, body, plan.FederationFieldConfigurations{{TypeName: "Product", SelectionSet: "id"}})

		var data struct {
			Entities []struct {
				RecommendedCategory *struct {
					Subcategories []json.RawMessage `json:"subcategories"`
				} `json:"recommendedCategory"`
			} `json:"_entities"`
		}
		require.NoError(t, json.Unmarshal(resp.Data, &data))
		// Items are answered in entity order, so each entity takes the next ones.
		want := make([][]string, len(data.Entities))
		next := 0
		for i, e := range data.Entities {
			want[i] = []string{}
			if e.RecommendedCategory == nil {
				continue
			}
			for range e.RecommendedCategory.Subcategories {
				want[i] = append(want[i], fmt.Sprintf("sub-%d", next))
				next++
			}
		}
		require.Equal(t, contexts, next)
		require.Greater(t, contexts, len(data.Entities), "more items than entities")
		require.Equal(t, want, resp.Extensions.EntityTags)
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

func TestSentRequestHeaders(t *testing.T) {
	t.Run("the outgoing metadata, context metadata included, is what was sent", func(t *testing.T) {
		ctx := metadata.AppendToOutgoingContext(t.Context(), "x-tenant", "a", "authorization", "Bearer x")
		got := sentRequestHeaders(ctx, http.Header{"X-Tenant": {"a"}})
		require.Equal(t, http.Header{"X-Tenant": {"a"}, "Authorization": {"Bearer x"}}, got)
	})

	t.Run("without outgoing metadata, the headers given are what was sent", func(t *testing.T) {
		got := sentRequestHeaders(t.Context(), http.Header{"X-Tenant": {"a"}})
		require.Equal(t, http.Header{"X-Tenant": {"a"}}, got)
		require.NotNil(t, sentRequestHeaders(t.Context(), nil))
	})
}

func TestCacheTags(t *testing.T) {
	t.Run("a call's cache-tag lands once on each entity its items belong to", func(t *testing.T) {
		m := &callMetadata{tags: []string{"a"}, entityTags: [][]string{{"x"}, {"y"}, {"z"}}, entityTagsSet: true}
		_, perEntity := cacheTags([]callTags{{metadata: m, positions: []int{0, 0, 1}}}, 2, true)
		require.Equal(t, [][]string{{"a", "x", "y"}, {"a", "z"}}, perEntity)
	})

	t.Run("a fetch whose tags exceed the fetch size declares none", func(t *testing.T) {
		long := strings.Repeat("x", 100_000)
		tags := []string{long + "1", long + "2"}
		m := &callMetadata{tags: tags}
		entities := maxCacheTagBytesPerFetch/(2*len(long)) + 1
		flat, perEntity := cacheTags([]callTags{{metadata: m}}, entities, true)
		require.Nil(t, flat)
		require.Nil(t, perEntity)
	})

	t.Run("a call's short tags over the fetch's tag count across its entities declare none, before they are copied", func(t *testing.T) {
		tags := make([]string, maxCacheTagsPerCall)
		for i := range tags {
			tags[i] = fmt.Sprintf("%x", i)
		}
		m := &callMetadata{tags: tags}
		entities := maxCacheTagsPerFetch/len(tags) + 1
		flat, perEntity := cacheTags([]callTags{{metadata: m}}, entities, true)
		require.Nil(t, flat)
		require.Nil(t, perEntity)
	})

	t.Run("a root fetch whose calls together exceed the per-entry tag count declares none", func(t *testing.T) {
		tags := func(prefix string) []string {
			out := make([]string, maxCacheTagsPerCall/2+1)
			for i := range out {
				out[i] = fmt.Sprintf("%s%d", prefix, i)
			}
			return out
		}
		calls := []callTags{{metadata: &callMetadata{tags: tags("a")}}, {metadata: &callMetadata{tags: tags("b")}}}
		flat, perEntity := cacheTags(calls, 0, false)
		require.Nil(t, flat)
		require.Nil(t, perEntity)
	})

	t.Run("a fetch without tags allocates no lists", func(t *testing.T) {
		flat, perEntity := cacheTags([]callTags{{metadata: &callMetadata{}}}, 1000, true)
		require.Nil(t, flat)
		require.Nil(t, perEntity)
	})
}

func TestParseCacheTags(t *testing.T) {
	t.Run("repeats of one tag over the raw size declare nothing", func(t *testing.T) {
		raw := strings.Repeat("a,", maxCacheTagRawBytesPerCall/2+1)
		require.Nil(t, parseCacheTags([]string{raw}))
	})

	t.Run("repeats within the raw size declare the tag once", func(t *testing.T) {
		require.Equal(t, []string{"a"}, parseCacheTags([]string{"a, a,a"}))
	})
}

func TestReportResponseOfFailedLoad(t *testing.T) {
	ds, err := NewDataSource(nil, DataSourceConfig{Disabled: true})
	require.NoError(t, err)
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer ctx")
	ctx, rc := httpclient.InjectResponseContext(ctx)
	_, err = ds.Load(ctx, http.Header{"X-Tenant": {"a"}}, []byte(`{}`))
	require.NoError(t, err)
	require.False(t, rc.GRPC.OK)
	require.Equal(t, "Bearer ctx", rc.GRPC.Sent.Get("Authorization"))
	require.Equal(t, "a", rc.GRPC.Sent.Get("X-Tenant"), "the forwarded headers, though nothing was sent")
}
