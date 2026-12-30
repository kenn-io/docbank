package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

func PhotoTrashFixture(t *testing.T, s *store.Store) (photostore.PhotoAsset, []corestore.Node) {
	t.Helper()
	var nodes []corestore.Node
	for _, name := range []string{"capture.raw", "capture.jpg", "capture.xmp"} {
		dir, err := s.Mkdir(t.Context(), s.RootID(), name+"-folder")
		require.NoError(t, err)
		mime := "application/octet-stream"
		if name == "capture.raw" {
			mime = "image/x-canon-cr2"
		}
		n, err := s.CreateFile(t.Context(), dir.ID, name, FakeHash("a1"), 1, mime)
		require.NoError(t, err)
		nodes = append(nodes, n)
	}
	DetachEnrolledImage(t, s, nodes[0])
	jpegAsset, err := s.PhotoAssetForNode(t.Context(), nodes[1].ID)
	require.NoError(t, err)
	_, err = s.DetachPhotoFile(t.Context(), jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	require.NoError(t, err)
	asset, err := s.CreatePhotoAsset(t.Context(), nodes[0].ID, photostore.PhotoRoleRAW, photostore.PhotoKindPhoto)
	require.NoError(t, err)
	asset, err = s.AttachPhotoFile(t.Context(), asset.ID, asset.Revision, nodes[1].ID, photostore.PhotoRoleImage, nil)
	require.NoError(t, err)
	raw := FileByRole(asset.Files, photostore.PhotoRoleRAW)
	asset, err = s.AttachPhotoFile(t.Context(), asset.ID, asset.Revision, nodes[2].ID, photostore.PhotoRoleSidecar, &raw.ID)
	require.NoError(t, err)
	return asset, nodes
}
