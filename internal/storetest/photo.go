package storetest

import (
	"testing"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

// DetachEnrolledImage: Image MIME types enroll as singleton images. Detach before assigning the RAW role.
func DetachEnrolledImage(t *testing.T, s *store.Store, node corestore.Node) {
	t.Helper()
	asset := MustAssetOf(t, s, node.ID)
	MustDetach(t, s, asset.ID, asset.Revision, asset.Files[0].ID, photostore.PhotoDetachOptions{})
}

func AuthoredPair(t *testing.T, s *store.Store) photostore.PhotoAsset {
	t.Helper()

	raw := MustFile(t, s, s.RootID(), "capture.cr2", FakeHash("a1"), 4, "image/x-canon-cr2")
	DetachEnrolledImage(t, s, raw)
	jpg := MustFile(t, s, s.RootID(), "capture.jpg", FakeHash("b2"), 4, "image/jpeg")
	owned := MustAssetOf(t, s, jpg.ID)
	MustDetach(t, s, owned.ID, owned.Revision, owned.Files[0].ID, photostore.PhotoDetachOptions{})
	asset := MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	asset = MustAttach(t, s, asset.ID, asset.Revision, jpg.ID, photostore.PhotoRoleImage, nil)
	return asset
}

func FileByID(files []photostore.PhotoFile, id string) photostore.PhotoFile {
	for _, file := range files {
		if file.ID == id {
			return file
		}
	}
	return photostore.PhotoFile{}
}

func FileByRole(files []photostore.PhotoFile, role string) photostore.PhotoFile {
	for _, file := range files {
		if file.Role == role {
			return file
		}
	}
	return photostore.PhotoFile{}
}
