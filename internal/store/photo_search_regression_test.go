package store

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
)

func TestPhotoFallbackSnapshotCapsMembership(t *testing.T) {
	t.Parallel()
	const capLimit = 16
	s := newTestStore(t)
	for i := range capLimit {
		name := fmt.Sprintf("sunset-%04d.jpg", i)
		browsePhotoNode(t, s, name, browseHash(name), "image/jpeg")
	}
	for _, count := range []int{capLimit, capLimit + 1} {
		if count == capLimit+1 {
			browsePhotoNode(t, s, fmt.Sprintf("sunset-%04d.jpg", capLimit), browseHash(fmt.Sprintf("sunset-%04d.jpg", capLimit)), "image/jpeg")
		}
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			request := querystore.SnapshotRequest{Photos: true, PageSize: 250, Query: snapshotTestQuery(t, `{"mode":"hybrid","text":"sunset","sort":{"field":"relevance","direction":"desc"}}`), PhotoRanking: &photostore.PhotoRanking{RequestedMode: "hybrid", ActualMode: "lexical", FallbackReason: "provider_unavailable"}}
			projection, err := s.BuildQuerySnapshot(t.Context(), request, querystore.SnapshotMaterializeOptions{PhotoLexicalFallbackCap: capLimit})
			require.NoError(t, err)
			require.EqualValues(t, capLimit, projection.Total)
			require.Equal(t, count > capLimit, projection.PhotoRanking.Truncated)
		})
	}
}
