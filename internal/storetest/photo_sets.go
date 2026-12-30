package storetest

import (
	"testing"

	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

func AlbumAsset(t *testing.T, s *store.Store, name string) photostore.PhotoAsset {
	t.Helper()
	node := BrowsePhotoNode(t, s, name, BrowseHash(name), "image/jpeg")
	asset := MustAssetOf(t, s, node.ID)
	return asset
}
