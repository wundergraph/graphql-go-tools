package engine

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/execution/graphql"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/graphql_datasource"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

// A defer in a list of lists, from the plan to the response.
func TestExecutionEngine_Execute_LegacyDeferNestedList(t *testing.T) {
	definition := `
		type Query { matrix: [[Item]] }
		type Item {
			id:   ID!
			name: String
		}
	`
	schema, err := graphql.NewSchemaFromString(definition)
	require.NoError(t, err)

	dataSources := []plan.DataSource{
		mustGraphqlDataSourceConfiguration(t,
			"id-1",
			mustFactory(t, testConditionalNetHttpClient(t, conditionalTestCase{
				reportUnused: false,
				expectedHost: "first",
				expectedPath: "/",
				responses: map[string]sendResponse{
					`{"query":"{matrix {id}}"}`: {
						statusCode: 200,
						body:       `{"data":{"matrix":[[{"id":"1"},{"id":"2"}],[{"id":"3"}]]}}`,
					},
					`{"query":"{matrix {name}}"}`: {
						statusCode: 200,
						body:       `{"data":{"matrix":[[{"name":"N1"},{"name":"N2"}],[{"name":"N3"}]]}}`,
					},
				},
			})),
			&plan.DataSourceMetadata{
				RootNodes:  []plan.TypeField{{TypeName: "Query", FieldNames: []string{"matrix"}}},
				ChildNodes: []plan.TypeField{{TypeName: "Item", FieldNames: []string{"id", "name"}}},
			},
			mustConfiguration(t, graphql_datasource.ConfigurationInput{
				Fetch: &graphql_datasource.FetchConfiguration{URL: "https://first/", Method: "POST"},
				SchemaConfiguration: mustSchemaConfig(t,
					&graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: definition},
					definition,
				),
			}),
		),
	}
	operation := func(t *testing.T) graphql.Request {
		return graphql.Request{Query: `{ matrix { id ... @defer(label: "d") { name } } }`}
	}

	// Each object gets its own item.
	t.Run("deferSpec=20220824", runWithoutError(ExecutionEngineTestCase{
		schema:        schema,
		operation:     operation,
		dataSources:   dataSources,
		engineOptions: []ExecutionOptions{withLegacyDefer()},
		expectedResponse: `{"data":{"matrix":[[{"id":"1"},{"id":"2"}],[{"id":"3"}]]},"hasNext":true}
{"incremental":[{"data":{"name":"N1"},"path":["matrix",0,0],"label":"d"},{"data":{"name":"N2"},"path":["matrix",0,1],"label":"d"},{"data":{"name":"N3"},"path":["matrix",1,0],"label":"d"}],"hasNext":false}
`,
	}, withStreamingResponse()))

	// v0.2 does not walk into lists of lists: the defer completes with no item.
	t.Run("v0.2", runWithoutError(ExecutionEngineTestCase{
		schema:      schema,
		operation:   operation,
		dataSources: dataSources,
		expectedResponse: `{"data":{"matrix":[[{"id":"1"},{"id":"2"}],[{"id":"3"}]]},"pending":[{"id":"1","path":["matrix"],"label":"d"}],"hasNext":true}
{"incremental":[],"completed":[{"id":"1"}],"hasNext":false}
`,
	}, withStreamingResponse()))
}
