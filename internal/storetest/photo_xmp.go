package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func PublishXMPOrientation(t *testing.T, s *store.Store, nodeID int64, fingerprint string) {
	t.Helper()
	n, err := s.NodeByID(t.Context(), nodeID)
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(t.Context(), n.BlobHash, fingerprint, PhotoCanonical(t, PhotoMetadataField("image.exif.orientation", "image.exif", "Orientation", PhotoInteger(1))))
	require.NoError(t, err)
}

// XMPSidecarPhoto is a RAW+JPEG photo whose extracted RAW has a sidecar.
func XMPSidecarPhoto(t *testing.T, s *store.Store) (*store.Store, photostore.PhotoAsset, photostore.PhotoFile) {
	t.Helper()
	s, asset, raw, _ := AuthoredSidecar(t, s)
	PublishXMPOrientation(t, s, raw.NodeID, FakeHash("ee"))
	return s, asset, raw
}

// ImportXMP syncs sidecar values through publication and returns the undoable import.
func ImportXMP(t *testing.T, s *store.Store, fileID string, values vaultrecord.PhotoAuthored, keywords ...string) photostore.PhotoAuthoredReceipt {
	t.Helper()
	f, err := photostore.PhotoFileByIDQuery(t.Context(), s.DB, fileID)
	require.NoError(t, err)
	PublishXMPOrientation(t, s, f.NodeID, FakeHash("ee"))
	work, run, err := s.ClassifyPhotoXMP(t.Context(), fileID)
	require.NoError(t, err)
	require.True(t, run)
	packet := vaultrecord.PhotoXMPPacket{PhotoAuthored: values, Present: values.Confirmed | photostore.PhotoXMPKeywordsBit, Keywords: vaultrecord.PhotoXMPKeywords(keywords)}
	packet.Confirmed = 0
	packet.FlagOwner = ""
	plan, mask := PlanXMP(work, packet, "")
	require.Zero(t, plan.Conflicts)
	require.Zero(t, mask)
	_, err = s.PublishPhotoXMP(t.Context(), plan, "", 0, corestore.BlobPhysical{})
	require.NoError(t, err)
	state := XMPState(t, s, fileID)
	require.Equal(t, photostore.PhotoXMPStateSynced, state.State)
	require.NotEmpty(t, state.ImportReceiptID)
	receipt, err := photostore.LoadPhotoAuthoredReceipt(t.Context(), s.DB, state.ImportReceiptID)
	require.NoError(t, err)
	return receipt
}

// PlanXMP compares packet as the sidecar's current version.
func PlanXMP(work photostore.PhotoXMPWork, packet vaultrecord.PhotoXMPPacket, choice string) (photostore.PhotoXMPPlan, vaultrecord.PhotoAuthoredFields) {
	steps := work.Steps()
	steps[len(steps)-1].Packet = packet
	return photostore.PlanPhotoXMP(work, steps, choice)
}

func XMPState(t *testing.T, s *store.Store, fileID string) photostore.PhotoXMPState {
	t.Helper()
	f, err := photostore.PhotoFileByIDQuery(t.Context(), s.DB, fileID)
	require.NoError(t, err)
	prepared, err := s.PreparePhotoAuthored(t.Context(), photostore.PhotoSetSelection{AssetIDs: []string{f.AssetID}})
	require.NoError(t, err)
	for _, target := range prepared.Targets {
		if target.FileID == fileID {
			return *target.XMP
		}
	}
	t.Fatal("original missing from authored preparation")
	return photostore.PhotoXMPState{}
}

func XMPTargets(t *testing.T, s *store.Store) []photostore.PhotoSidecarTarget {
	t.Helper()
	targets, err := s.PhotoXMPTargetsAfter(t.Context(), "", 10)
	require.NoError(t, err)
	return targets
}
