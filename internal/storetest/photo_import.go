package storetest

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

func PhotoImportTestMember(path, role, hash, mediaType string) photostore.PhotoImportMember {
	return photostore.PhotoImportMember{Name: filepath.Base(path), Role: role, BlobHash: hash,
		Size: 4, MediaType: mediaType, OriginalPath: path}
}

func PhotoImportTestGroup(members ...photostore.PhotoImportMember) photostore.PhotoImportGroup {
	return photostore.PhotoImportGroup{Members: members, DestinationID: 1}
}

// SameCapture says that all these bytes show the same exposure, as edits do.
func SameCapture(group photostore.PhotoImportGroup, hashes ...string) photostore.PhotoImportGroup {
	group.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{}
	for _, hash := range hashes {
		group.CaptureIdentities[hash] = photostore.PhotoCaptureIdentity{CaptureSortKey: "2025-01-10T09:00:00", CameraModel: "synthetic"}
	}
	return group
}

func MustPhotoAsset(t *testing.T, s *store.Store, nodeID int64) photostore.PhotoAsset {
	t.Helper()
	asset, err := s.PhotoAssetForNode(t.Context(), nodeID)
	require.NoError(t, err)
	return asset
}
