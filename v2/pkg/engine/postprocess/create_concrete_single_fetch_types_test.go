package postprocess

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

func TestCreateConcreteSingleFetchTypesKeepsDataSourceIdentifier(t *testing.T) {
	id := []byte("grpcdatasource.DataSource")
	representations := resolve.InputTemplate{Segments: []resolve.TemplateSegment{
		{SegmentType: resolve.StaticSegmentType, Data: []byte(`{"representations":[`)},
		{SegmentType: resolve.VariableSegmentType, VariableKind: resolve.ResolvableObjectVariableKind},
		{SegmentType: resolve.StaticSegmentType, Data: []byte(`]}`)},
	}}

	single := &resolve.SingleFetch{InputTemplate: representations, DataSourceIdentifier: id}
	single.RequiresEntityFetch = true
	entity, ok := (&createConcreteSingleFetchTypes{}).traverseFetch(single).(*resolve.EntityFetch)
	require.True(t, ok)
	require.Equal(t, id, entity.DataSourceIdentifier)

	batch := &resolve.SingleFetch{InputTemplate: representations, DataSourceIdentifier: id}
	batch.RequiresEntityBatchFetch = true
	batched, ok := (&createConcreteSingleFetchTypes{}).traverseFetch(batch).(*resolve.BatchEntityFetch)
	require.True(t, ok)
	require.Equal(t, id, batched.DataSourceIdentifier)
}
