package graphql_datasource

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astnormalization"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astvalidation"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/postprocess"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafeparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/operationreport"
)

func executeFederatedQuery(t *testing.T, definition, operation, operationName string, cfg plan.Configuration) string {
	t.Helper()

	def := unsafeparser.ParseGraphqlDocumentString(definition)
	op := unsafeparser.ParseGraphqlDocumentString(operation)

	require.NoError(t, asttransform.MergeDefinitionWithBaseSchema(&def))

	norm := astnormalization.NewWithOpts(
		astnormalization.WithExtractVariables(),
		astnormalization.WithInlineFragmentSpreads(),
		astnormalization.WithRemoveFragmentDefinitions(),
		astnormalization.WithRemoveUnusedVariables(),
	)
	var report operationreport.Report
	norm.NormalizeOperation(&op, &def, &report)
	require.False(t, report.HasErrors(), "normalize errors: %v", report)

	valid := astvalidation.DefaultOperationValidator()
	valid.Validate(&op, &def, &report)
	require.False(t, report.HasErrors(), "validation errors: %v", report)

	p, err := plan.NewPlanner(cfg)
	require.NoError(t, err)

	planned := p.Plan(&op, &def, operationName, &report)
	require.False(t, report.HasErrors(), "plan errors: %v", report)

	postprocess.NewProcessor().Process(planned)

	syncPlan, ok := planned.(*plan.SynchronousResponsePlan)
	require.True(t, ok, "expected SynchronousResponsePlan")
	syncPlan.Response.Info = &resolve.GraphQLResponseInfo{
		OperationType: ast.OperationTypeQuery,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resolver := resolve.New(ctx, resolve.ResolverOptions{
		MaxConcurrency: 32,
	})
	resolveCtx := resolve.NewContext(ctx)

	var out bytes.Buffer
	_, err = resolver.ResolveGraphQLResponse(resolveCtx, syncPlan.Response, nil, &out)
	require.NoError(t, err)
	return out.String()
}

func TestGraphQLDataSourceFederation_NestedListEntities(t *testing.T) {
	t.Run("entities inside list of lists with nested child lists", func(t *testing.T) {
		var productsCalls atomic.Int32
		var servicesCalls atomic.Int32

		productsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			productsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"data": {
					"productSpecificationVersionByOptionalContextBatch": [
						[
							{
								"id": "psv-1",
								"version": 1,
								"items": [
									{
										"services": [
											{"specification": {"__typename": "ServiceSpecification", "id": "svc-1", "version": 10}},
											{"specification": {"__typename": "ServiceSpecification", "id": "svc-2", "version": 20}}
										]
									}
								]
							},
							{
								"id": "psv-2",
								"version": 2,
								"items": []
							}
						],
						[],
						[
							{
								"id": "psv-3",
								"version": 1,
								"items": [
									{
										"services": [
											{"specification": {"__typename": "ServiceSpecification", "id": "svc-3", "version": 30}}
										]
									}
								]
							}
						]
					]
				}
			}`))
		}))
		defer productsSrv.Close()

		servicesSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			servicesCalls.Add(1)
			var reqBody struct {
				Variables struct {
					Representations []struct {
						ID      string `json:"id"`
						Version int    `json:"version"`
					} `json:"representations"`
				} `json:"variables"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&reqBody))
			entities := make([]map[string]any, 0, len(reqBody.Variables.Representations))
			for _, rep := range reqBody.Variables.Representations {
				entities = append(entities, map[string]any{
					"__typename": "ServiceSpecification",
					"name":       "Name-" + rep.ID,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"_entities": entities},
			}))
		}))
		defer servicesSrv.Close()

		definition := `
			type Query {
				productSpecificationVersionByOptionalContextBatch: [[ProductSpecificationVersion!]!]!
			}
			type ProductSpecificationVersion {
				id: ID!
				version: Int!
				items: [ProductSpecificationItem!]!
			}
			type ProductSpecificationItem {
				services: [ServiceEntry!]!
			}
			type ServiceEntry {
				specification: ServiceSpecification!
			}
			type ServiceSpecification {
				id: ID!
				version: Int!
				name: String!
			}
		`
		productsSDL := `
			type Query {
				productSpecificationVersionByOptionalContextBatch: [[ProductSpecificationVersion!]!]!
			}
			type ProductSpecificationVersion {
				id: ID!
				version: Int!
				items: [ProductSpecificationItem!]!
			}
			type ProductSpecificationItem {
				services: [ServiceEntry!]!
			}
			type ServiceEntry {
				specification: ServiceSpecification!
			}
			type ServiceSpecification @key(fields: "id version", resolvable: false) {
				id: ID!
				version: Int!
			}
		`
		servicesSDL := `
			type ServiceSpecification @key(fields: "id version") {
				id: ID!
				version: Int!
				name: String!
			}
		`

		productsDS := mustDataSourceConfigurationWithHttpClient(t, "products", &plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"productSpecificationVersionByOptionalContextBatch"}},
			},
			ChildNodes: []plan.TypeField{
				{TypeName: "ProductSpecificationVersion", FieldNames: []string{"id", "version", "items"}},
				{TypeName: "ProductSpecificationItem", FieldNames: []string{"services"}},
				{TypeName: "ServiceEntry", FieldNames: []string{"specification"}},
				{TypeName: "ServiceSpecification", FieldNames: []string{"id", "version"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "ServiceSpecification", SelectionSet: "id version", DisableEntityResolver: true},
				},
			},
		}, mustCustomConfiguration(t, ConfigurationInput{
			Fetch: &FetchConfiguration{URL: productsSrv.URL},
			SchemaConfiguration: mustSchema(t, &FederationConfiguration{
				Enabled:    true,
				ServiceSDL: productsSDL,
			}, productsSDL),
		}))

		servicesDS := mustDataSourceConfigurationWithHttpClient(t, "services", &plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "ServiceSpecification", FieldNames: []string{"id", "version", "name"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "ServiceSpecification", SelectionSet: "id version"},
				},
			},
		}, mustCustomConfiguration(t, ConfigurationInput{
			Fetch: &FetchConfiguration{URL: servicesSrv.URL},
			SchemaConfiguration: mustSchema(t, &FederationConfiguration{
				Enabled:    true,
				ServiceSDL: servicesSDL,
			}, servicesSDL),
		}))

		got := executeFederatedQuery(t, definition, `
			query BatchServiceNames {
				productSpecificationVersionByOptionalContextBatch {
					id
					version
					items {
						services {
							specification {
								id
								version
								name
							}
						}
					}
				}
			}
		`, "BatchServiceNames", plan.Configuration{
			DataSources:                  []plan.DataSource{productsDS, servicesDS},
			DisableResolveFieldPositions: true,
		})

		require.Equal(t, int32(1), productsCalls.Load())
		require.Equal(t, int32(1), servicesCalls.Load(), "expected _entities call to resolve federated field inside nested list")
		expected := `{"data":{"productSpecificationVersionByOptionalContextBatch":[[{"id":"psv-1","version":1,"items":[{"services":[{"specification":{"id":"svc-1","version":10,"name":"Name-svc-1"}},{"specification":{"id":"svc-2","version":20,"name":"Name-svc-2"}}]}]},{"id":"psv-2","version":2,"items":[]}],[],[{"id":"psv-3","version":1,"items":[{"services":[{"specification":{"id":"svc-3","version":30,"name":"Name-svc-3"}}]}]}]]}}`
		require.JSONEq(t, expected, got)
	})

	t.Run("direct nested 3D list of nullable entities", func(t *testing.T) {
		var productsCalls atomic.Int32
		var reviewsCalls atomic.Int32

		productsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			productsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"data": {
					"matrix": [
						[[{"__typename": "Product", "id": "p1"}, null], []],
						null,
						[[{"__typename": "Product", "id": "p2"}]]
					]
				}
			}`))
		}))
		defer productsSrv.Close()

		reviewsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reviewsCalls.Add(1)
			var reqBody struct {
				Variables struct {
					Representations []struct {
						ID string `json:"id"`
					} `json:"representations"`
				} `json:"variables"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&reqBody))
			entities := make([]map[string]any, 0, len(reqBody.Variables.Representations))
			for _, rep := range reqBody.Variables.Representations {
				entities = append(entities, map[string]any{
					"__typename": "Product",
					"rating":     len(rep.ID) * 5,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"_entities": entities},
			}))
		}))
		defer reviewsSrv.Close()

		definition := `
			type Query {
				matrix: [[[Product]]]!
			}
			type Product {
				id: ID!
				rating: Int!
			}
		`
		productsSDL := `
			type Query {
				matrix: [[[Product]]]!
			}
			type Product @key(fields: "id", resolvable: false) {
				id: ID!
			}
		`
		reviewsSDL := `
			type Product @key(fields: "id") {
				id: ID!
				rating: Int!
			}
		`

		productsDS := mustDataSourceConfigurationWithHttpClient(t, "products", &plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"matrix"}},
			},
			ChildNodes: []plan.TypeField{
				{TypeName: "Product", FieldNames: []string{"id"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "Product", SelectionSet: "id", DisableEntityResolver: true},
				},
			},
		}, mustCustomConfiguration(t, ConfigurationInput{
			Fetch: &FetchConfiguration{URL: productsSrv.URL},
			SchemaConfiguration: mustSchema(t, &FederationConfiguration{
				Enabled:    true,
				ServiceSDL: productsSDL,
			}, productsSDL),
		}))

		reviewsDS := mustDataSourceConfigurationWithHttpClient(t, "reviews", &plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "Product", FieldNames: []string{"id", "rating"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "Product", SelectionSet: "id"},
				},
			},
		}, mustCustomConfiguration(t, ConfigurationInput{
			Fetch: &FetchConfiguration{URL: reviewsSrv.URL},
			SchemaConfiguration: mustSchema(t, &FederationConfiguration{
				Enabled:    true,
				ServiceSDL: reviewsSDL,
			}, reviewsSDL),
		}))

		got := executeFederatedQuery(t, definition, `
			query MatrixRatings {
				matrix {
					id
					rating
				}
			}
		`, "MatrixRatings", plan.Configuration{
			DataSources:                  []plan.DataSource{productsDS, reviewsDS},
			DisableResolveFieldPositions: true,
		})

		require.Equal(t, int32(1), productsCalls.Load())
		require.Equal(t, int32(1), reviewsCalls.Load())
		require.JSONEq(t, `{"data":{"matrix":[[[{"id":"p1","rating":10},null],[]],null,[[{"id":"p2","rating":10}]]]}}`, got)
	})

	t.Run("polymorphic entities inside list of lists", func(t *testing.T) {
		var catalogCalls atomic.Int32
		var ratingsCalls atomic.Int32

		catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			catalogCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"data": {
					"nodes": [
						[{"__typename": "Author", "id": "a1", "name": "Ada"}, {"__typename": "Book", "id": "b1"}],
						[],
						[{"__typename": "Book", "id": "b2"}]
					]
				}
			}`))
		}))
		defer catalogSrv.Close()

		ratingsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ratingsCalls.Add(1)
			var reqBody struct {
				Variables struct {
					Representations []struct {
						TypeName string `json:"__typename"`
						ID       string `json:"id"`
					} `json:"representations"`
				} `json:"variables"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&reqBody))
			entities := make([]map[string]any, 0, len(reqBody.Variables.Representations))
			for _, rep := range reqBody.Variables.Representations {
				require.Equal(t, "Book", rep.TypeName)
				entities = append(entities, map[string]any{
					"__typename": "Book",
					"rating":     5,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"_entities": entities},
			}))
		}))
		defer ratingsSrv.Close()

		definition := `
			type Query {
				nodes: [[Node!]!]!
			}
			interface Node {
				id: ID!
			}
			type Author implements Node {
				id: ID!
				name: String!
			}
			type Book implements Node {
				id: ID!
				rating: Int!
			}
		`
		catalogSDL := `
			type Query {
				nodes: [[Node!]!]!
			}
			interface Node {
				id: ID!
			}
			type Author implements Node {
				id: ID!
				name: String!
			}
			type Book implements Node @key(fields: "id", resolvable: false) {
				id: ID!
			}
		`
		ratingsSDL := `
			type Book @key(fields: "id") {
				id: ID!
				rating: Int!
			}
		`

		catalogDS := mustDataSourceConfigurationWithHttpClient(t, "catalog", &plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "Query", FieldNames: []string{"nodes"}},
			},
			ChildNodes: []plan.TypeField{
				{TypeName: "Node", FieldNames: []string{"id"}},
				{TypeName: "Author", FieldNames: []string{"id", "name"}},
				{TypeName: "Book", FieldNames: []string{"id"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "Book", SelectionSet: "id", DisableEntityResolver: true},
				},
			},
		}, mustCustomConfiguration(t, ConfigurationInput{
			Fetch: &FetchConfiguration{URL: catalogSrv.URL},
			SchemaConfiguration: mustSchema(t, &FederationConfiguration{
				Enabled:    true,
				ServiceSDL: catalogSDL,
			}, catalogSDL),
		}))

		ratingsDS := mustDataSourceConfigurationWithHttpClient(t, "ratings", &plan.DataSourceMetadata{
			RootNodes: []plan.TypeField{
				{TypeName: "Book", FieldNames: []string{"id", "rating"}},
			},
			FederationMetaData: plan.FederationMetaData{
				Keys: plan.FederationFieldConfigurations{
					{TypeName: "Book", SelectionSet: "id"},
				},
			},
		}, mustCustomConfiguration(t, ConfigurationInput{
			Fetch: &FetchConfiguration{URL: ratingsSrv.URL},
			SchemaConfiguration: mustSchema(t, &FederationConfiguration{
				Enabled:    true,
				ServiceSDL: ratingsSDL,
			}, ratingsSDL),
		}))

		got := executeFederatedQuery(t, definition, `
			query MixedNodes {
				nodes {
					id
					... on Author {
						name
					}
					... on Book {
						rating
					}
				}
			}
		`, "MixedNodes", plan.Configuration{
			DataSources:                  []plan.DataSource{catalogDS, ratingsDS},
			DisableResolveFieldPositions: true,
		})

		require.Equal(t, int32(1), catalogCalls.Load())
		require.Equal(t, int32(1), ratingsCalls.Load())
		require.JSONEq(t, `{"data":{"nodes":[[{"id":"a1","name":"Ada"},{"id":"b1","rating":5}],[],[{"id":"b2","rating":5}]]}}`, got)
	})
}
