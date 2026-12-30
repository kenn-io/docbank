package photostore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoAssetIDsForNodesKeepsDistinctMembership(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	first := storetest.MustFile(t, s, s.RootID(), "first.jpg", storetest.BrowseHash("first"), 20, "image/jpeg")
	second := storetest.MustFile(t, s, s.RootID(), "second.jpg", storetest.BrowseHash("second"), 20, "image/jpeg")
	a := storetest.MustAssetOf(t, s, first.ID)
	b := storetest.MustAssetOf(t, s, second.ID)
	ids, err := s.PhotoAssetIDsForNodes(t.Context(), []int64{second.ID, first.ID, first.ID, 999999}, false)
	require.NoError(t, err)
	require.Equal(t, map[int64]string{first.ID: a.ID, second.ID: b.ID}, ids)

	duplicate := storetest.MustFile(t, s, s.RootID(), "harbor.jpg", storetest.BrowseHash("first"), 20, "image/jpeg")
	duplicateAsset := storetest.MustAssetOf(t, s, duplicate.ID)
	ids, err = s.PhotoAssetIDsForNodes(t.Context(), []int64{duplicate.ID}, true)
	require.NoError(t, err)
	require.Equal(t, map[int64]string{duplicate.ID: duplicateAsset.ID}, ids)

	ids, err = s.PhotoAssetIDsForNodes(t.Context(), []int64{duplicate.ID, first.ID}, true)
	require.NoError(t, err)
	require.Equal(t, map[int64]string{first.ID: a.ID}, ids)
}
