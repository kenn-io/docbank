package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func checkPhotoXMPBatchRenameInvalidation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	ctx := t.Context()
	s, _, raw := storetest.XMPSidecarPhoto(t, open(t))
	rating := vaultrecord.PhotoAuthored{Rating: 3, Confirmed: vaultrecord.PhotoConfirmedRating}
	want := []photostore.PhotoSidecarTarget{{FileID: raw.ID, NodeID: raw.NodeID, AssetID: raw.AssetID}}
	staging, err := s.Mkdir(ctx, s.RootID(), "staging")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, staging.ID, "capture.cr2.xmp", storetest.FakeHash("e5"), 4, "application/rdf+xml")
	require.NoError(t, err)
	storetest.ImportXMP(t, s, raw.ID, rating)
	require.Empty(t, storetest.XMPTargets(t, s))

	_, err = s.BatchMove(ctx, []store.BatchMoveRequest{{SourcePath: "/staging/capture.cr2.xmp", DestinationPath: "/capture.cr2.xmp"}})
	require.NoError(t, err)
	require.Equal(t, want, storetest.XMPTargets(t, s), "moving a loose sidecar in queues its new sibling")
	storetest.ImportXMP(t, s, raw.ID, rating)
	require.Empty(t, storetest.XMPTargets(t, s))

	_, err = s.BatchMove(ctx, []store.BatchMoveRequest{{SourcePath: "/capture.cr2.xmp", DestinationPath: "/staging/capture.cr2.xmp"}})
	require.NoError(t, err)
	require.Equal(t, want, storetest.XMPTargets(t, s), "moving a loose sidecar out queues its former sibling")
	storetest.ImportXMP(t, s, raw.ID, rating)
	require.Empty(t, storetest.XMPTargets(t, s))

	work, _, err := s.ClassifyPhotoXMP(ctx, raw.ID)
	require.NoError(t, err)
	asset, err := s.PhotoAssetByID(ctx, raw.AssetID)
	require.NoError(t, err)
	n := storetest.RequireNodeByID(t, s, storetest.FileByRole(asset.Files, photostore.PhotoRoleSidecar).NodeID)
	_, err = s.BatchMove(ctx, []store.BatchMoveRequest{{NodeID: n.ID, IfRevision: n.Revision, DestinationPath: "/capture.cr2.xmp"}})
	require.NoError(t, err)
	_, err = s.PublishPhotoXMP(ctx, photostore.PhotoXMPPlan{Work: work, Refusal: "stale worker result"}, "", 0, corestore.BlobPhysical{})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	require.Equal(t, photostore.PhotoXMPStatePending, storetest.XMPState(t, s, raw.ID).State)
	require.Equal(t, want, storetest.XMPTargets(t, s))
}
