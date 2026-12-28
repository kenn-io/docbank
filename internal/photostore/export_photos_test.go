package photostore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkStructuredPhotoExportMembers(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	a := storetest.BrowsePhotoNode(t, s, "chosen.jpg", storetest.BrowseHash("chosen"), "image/jpeg")
	b := storetest.BrowsePhotoNode(t, s, "second.jpg", storetest.BrowseHash("second"), "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, a, "export-camera", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Canon")))
	selectPhotos := bundle.PhotoExportSelection{Query: storetest.SnapshotTestQuery(t, `{"filters":{"cameras":["canon"]}}`)}
	members, identity, err := s.ResolvePhotoExportMembers(ctx, selectPhotos)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.Equal(t, a.CurrentVersionID, members[0].VersionID)
	require.Equal(t, a.BlobHash, members[0].SHA256)
	require.Contains(t, identity, "sha256:")
	excluded := storetest.MustAssetOf(t, s, b.ID)
	selectPhotos.AssetIDs = []string{excluded.ID}
	_, _, err = s.ResolvePhotoExportMembers(ctx, selectPhotos)
	require.ErrorIs(t, err, bundle.ErrConflict)
}
