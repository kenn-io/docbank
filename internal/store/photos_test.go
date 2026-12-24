package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPhotoAssetIDsForNodesKeepsDistinctMembership(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	first := mustFile(t, s, s.RootID(), "first.jpg", browseHash("first"), 20, "image/jpeg")
	second := mustFile(t, s, s.RootID(), "second.jpg", browseHash("second"), 20, "image/jpeg")
	a := mustAssetOf(t, s, first.ID)
	b := mustAssetOf(t, s, second.ID)
	ids, err := s.PhotoAssetIDsForNodes(t.Context(), []int64{second.ID, first.ID, first.ID, 999999}, false)
	require.NoError(t, err)
	require.Equal(t, map[int64]string{first.ID: a.ID, second.ID: b.ID}, ids)

	duplicate := mustFile(t, s, s.RootID(), "harbor.jpg", browseHash("first"), 20, "image/jpeg")
	duplicateAsset := mustAssetOf(t, s, duplicate.ID)
	ids, err = s.PhotoAssetIDsForNodes(t.Context(), []int64{duplicate.ID}, true)
	require.NoError(t, err)
	require.Equal(t, map[int64]string{duplicate.ID: duplicateAsset.ID}, ids)

	ids, err = s.PhotoAssetIDsForNodes(t.Context(), []int64{duplicate.ID, first.ID}, true)
	require.NoError(t, err)
	require.Equal(t, map[int64]string{first.ID: a.ID}, ids)
}
