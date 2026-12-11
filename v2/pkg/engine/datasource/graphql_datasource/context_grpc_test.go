package graphql_datasource

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astnormalization"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/grpc_datasource"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafeparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/operationreport"
)

// ctxGRPCDataSources returns the employees data source and a gRPC data source for the quotes
// schema. The employees data source can serve the context, so only the gRPC execution path
// can be the reason for a rejection.
func ctxGRPCDataSources(t *testing.T, metadata plan.FederationMetaData) ([]plan.DataSource, error) {
	t.Helper()
	employees := ctxEmployeesSubgraph()
	employeesConfig, err := NewConfiguration(ConfigurationInput{
		Fetch: &FetchConfiguration{URL: "http://localhost/unused"},
		SchemaConfiguration: mustSchema(t, &FederationConfiguration{
			Enabled:    true,
			ServiceSDL: employees.sdl,
		}, employees.sdl),
	})
	require.NoError(t, err)
	employeesDS, err := plan.NewDataSourceConfiguration[Configuration]("employees", &Factory[Configuration]{
		executionContext: context.Background(),
		httpClient:       http.DefaultClient,
	}, &plan.DataSourceMetadata{
		RootNodes:  employees.rootNodes,
		ChildNodes: employees.childNodes,
		FederationMetaData: plan.FederationMetaData{
			Keys: employees.keys,
		},
	}, employeesConfig)
	require.NoError(t, err)

	grpcConfig, err := NewConfiguration(ConfigurationInput{
		SchemaConfiguration: mustSchema(t, &FederationConfiguration{
			Enabled:    true,
			ServiceSDL: ctxQuotesSDL,
		}, ctxQuotesSDL),
		GRPC: &grpcdatasource.GRPCConfiguration{},
	})
	require.NoError(t, err)
	require.True(t, grpcConfig.IsGRPC())
	factory, err := NewFactoryRPCTransport(context.Background(), &stubRPCTransport{})
	require.NoError(t, err)
	metadata.Keys = plan.FederationFieldConfigurations{{TypeName: "Wallet", SelectionSet: "id"}}
	grpcDS, err := plan.NewDataSourceConfiguration[Configuration]("quotes-grpc", factory, &plan.DataSourceMetadata{
		RootNodes:          []plan.TypeField{{TypeName: "Wallet", FieldNames: []string{"id", "quote"}}},
		FederationMetaData: metadata,
	}, grpcConfig)
	if err != nil {
		return nil, err
	}
	return []plan.DataSource{employeesDS, grpcDS}, nil
}

func ctxGRPCPlan(t *testing.T, dataSources []plan.DataSource) *operationreport.Report {
	t.Helper()
	definition := unsafeparser.ParseGraphqlDocumentString(ctxScalarDefinition)
	require.NoError(t, asttransform.MergeDefinitionWithBaseSchema(&definition))
	document := unsafeparser.ParseGraphqlDocumentString(`query Q { employees { wallet { id quote } } }`)
	var report operationreport.Report
	astnormalization.NewWithOpts(astnormalization.WithExtractVariables()).NormalizeOperation(&document, &definition, &report)
	require.False(t, report.HasErrors(), report.Error())
	planner, err := plan.NewPlanner(plan.Configuration{DataSources: dataSources, DisableResolveFieldPositions: true})
	require.NoError(t, err)
	planner.Plan(&document, &definition, "", &report)
	return &report
}

func TestContextGRPC(t *testing.T) {
	t.Run("a gRPC data source without context metadata constructs", func(t *testing.T) {
		dataSources, err := ctxGRPCDataSources(t, plan.FederationMetaData{})
		require.NoError(t, err)
		require.Len(t, dataSources, 2)
	})

	t.Run("a contextual binding on a gRPC data source is rejected before any request", func(t *testing.T) {
		dataSources, err := ctxGRPCDataSources(t, plan.FederationMetaData{
			ContextProviders: []plan.ContextProvider{ctxStaffProvider()},
			ContextArguments: []plan.ContextArgument{ctxQuoteBinding()},
		})
		if err == nil {
			// Construction accepted the binding, so planning must reject it.
			report := ctxGRPCPlan(t, dataSources)
			require.True(t, report.HasErrors(), "neither construction nor planning rejected the gRPC binding")
			err = report
		}
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quotes-grpc")
		assert.Contains(t, err.Error(), "Wallet.quote(tier:)")
	})
}
