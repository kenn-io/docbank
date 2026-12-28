package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
)

func FacetByDimension(t *testing.T, projection querystore.SnapshotProjection, dimension string) photostore.SnapshotFacet {
	t.Helper()
	for _, facet := range projection.Facets {
		if facet.Dimension == dimension {
			return facet
		}
	}
	require.FailNow(t, "missing facet", dimension)
	return photostore.SnapshotFacet{}
}

func FacetCounts(facet photostore.SnapshotFacet) map[string]int64 {
	result := make(map[string]int64, len(facet.Values))
	for _, value := range facet.Values {
		result[value.Key] = value.Count
	}
	return result
}
