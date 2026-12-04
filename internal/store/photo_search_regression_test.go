package store

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPhotoFallbackSnapshotCapsMembership(t *testing.T) {
	t.Parallel()
	const capLimit = 16
	s := newTestStore(t)
	s.photoLexicalFallbackCap = capLimit
	for i := range capLimit {
		name := fmt.Sprintf("sunset-%04d.jpg", i)
		browsePhotoNode(t, s, name, browseHash(name), "image/jpeg")
	}
	service := NewQuerySnapshotService(s)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	for _, count := range []int{capLimit, capLimit + 1} {
		if count == capLimit+1 {
			browsePhotoNode(t, s, fmt.Sprintf("sunset-%04d.jpg", capLimit), browseHash(fmt.Sprintf("sunset-%04d.jpg", capLimit)), "image/jpeg")
		}
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			request := SnapshotRequest{Photos: true, PageSize: 250, Query: snapshotTestQuery(t, `{"mode":"hybrid","text":"sunset","sort":{"field":"relevance","direction":"desc"}}`), PhotoRanking: &PhotoRanking{RequestedMode: "hybrid", ActualMode: "lexical", FallbackReason: "provider_unavailable"}}
			page, err := service.Create(t.Context(), "owner", request)
			require.NoError(t, err)
			require.EqualValues(t, capLimit, page.Total)
			require.Equal(t, count > capLimit, page.PhotoRanking.Truncated)
		})
	}
}
