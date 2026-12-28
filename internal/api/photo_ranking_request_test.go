package api

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/query"
)

func TestPhotoRankingRequestUsesNormalizedQueryOptions(t *testing.T) {
	t.Parallel()
	value, err := query.Parse([]byte(`{"mode":"semantic","text":"dog","sort":{"field":"capture_time"}}`))
	require.NoError(t, err)
	coverage := photostore.CoverageSelection{Configuration: "synthetic"}
	request := photoRankingRequest(photoRankingQuery(value), false, coverage)
	require.Equal(t, query.Sort{Field: "relevance", Direction: "desc"}, request.Query.Sort)
	require.Equal(t, processing.SourceMetadataExtractorFingerprint, request.SourceMetadataFingerprint)
	require.Equal(t, coverage, request.Coverage)
	value.Text = "  "
	require.Equal(t, query.ModeLexical, photoRankingQuery(value).Mode)
}
