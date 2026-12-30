package photostore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoSetMembershipSurvivesEmptyAssets(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	live := storetest.AlbumAsset(t, s, "live.jpg")
	first := storetest.AlbumAsset(t, s, "first.jpg")
	second := storetest.AlbumAsset(t, s, "second.jpg")
	raw := storetest.BrowsePhotoNode(t, s, "capture.raw", storetest.BrowseHash("capture-raw"), "application/octet-stream")
	jpeg := storetest.BrowsePhotoNode(t, s, "capture.jpg", storetest.BrowseHash("capture-jpeg"), "image/jpeg")
	jpegAsset := storetest.MustAssetOf(t, s, jpeg.ID)
	storetest.MustDetach(t, s, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	pair := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	pair = storetest.MustAttach(t, s, pair.ID, pair.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	var recipe string
	for _, asset := range []photostore.PhotoAsset{live, first} {
		node := storetest.MustNode(t, s, asset.Files[0].NodeID)
		grid := storetest.VisualPreviewRecipe()
		grid.MaxEdgePixels = 512
		generation, err := s.PublishVisualPreviewGeneration(ctx, node.CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.BrowseHash("preview-"+asset.ID), 9, grid), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
		require.NoError(t, err)
		recipe = generation.RecipeFingerprint
	}
	set := mustCreatePhotoSet(t, s, "Shared")
	members := []string{live.ID, first.ID, second.ID, pair.ID}
	set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: members})
	cover := &first.ID
	set, err := s.UpdatePhotoSet(ctx, set.ID, set.Revision, nil, new(true), &cover)
	require.NoError(t, err)
	var firstAdded, secondAdded string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT added_at FROM photo_set_members WHERE set_id=? AND asset_id=?`, set.ID, first.ID).Scan(&firstAdded))
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT added_at FROM photo_set_members WHERE set_id=? AND asset_id=?`, set.ID, second.ID).Scan(&secondAdded))
	var receiptsBefore int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts WHERE set_id=?`, set.ID).Scan(&receiptsBefore))
	detached := storetest.MustDetach(t, s, first.ID, first.Revision, first.Files[0].ID, photostore.PhotoDetachOptions{})
	summary := mustPhotoSet(t, s, set.ID, recipe)
	require.Equal(t, int64(3), summary.MemberCount)
	require.Equal(t, int64(3), summary.IncludedCount)
	require.Equal(t, live.ID, *summary.EffectiveCoverAssetID)
	require.Equal(t, set, summary.PhotoSet)
	for _, nodeID := range []int64{second.Files[0].NodeID} {
		node := storetest.MustNode(t, s, nodeID)
		storetest.MustTrash(t, s, node.ID, node.Revision)
	}
	storetest.MustDetach(t, s, pair.ID, pair.Revision, storetest.FileByRole(pair.Files, photostore.PhotoRoleRAW).ID, photostore.PhotoDetachOptions{})
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	summary = mustPhotoSet(t, s, set.ID, recipe)
	require.Equal(t, int64(2), summary.MemberCount)
	require.Equal(t, int64(2), summary.IncludedCount)
	require.Equal(t, live.ID, *summary.EffectiveCoverAssetID)
	require.Equal(t, set, summary.PhotoSet)
	ids, err := photostore.PhotoSetMemberIDs(ctx, s.DB, set.ID)
	require.NoError(t, err)
	require.ElementsMatch(t, members, ids)
	paired := storetest.MustAsset(t, s, pair.ID)
	require.Len(t, paired.Files, 1)
	require.Equal(t, jpeg.ID, paired.Files[0].NodeID)
	value := storetest.SnapshotTestQuery(t, sprintfPhotoSort("added_time", "asc"))
	value.Filters.SetIDs = []string{set.ID}
	page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value}, nil)
	require.Equal(t, int64(2), page.Total)
	noop := mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{second.ID}})
	require.Equal(t, set, noop)
	storetest.MustAttach(t, s, first.ID, detached.Revision, first.Files[0].NodeID, photostore.PhotoRoleImage, nil)
	replacement := storetest.AlbumAsset(t, s, "replacement.jpg")
	storetest.MustDetach(t, s, replacement.ID, replacement.Revision, replacement.Files[0].ID, photostore.PhotoDetachOptions{})
	emptied := storetest.MustAsset(t, s, second.ID)
	storetest.MustAttach(t, s, second.ID, emptied.Revision, replacement.Files[0].NodeID, photostore.PhotoRoleImage, nil)
	summary = mustPhotoSet(t, s, set.ID, recipe)
	require.Equal(t, int64(4), summary.MemberCount)
	require.Equal(t, int64(4), summary.IncludedCount)
	require.Equal(t, first.ID, *summary.EffectiveCoverAssetID)
	require.Equal(t, set, summary.PhotoSet)
	var firstAfter, secondAfter string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT added_at FROM photo_set_members WHERE set_id=? AND asset_id=?`, set.ID, first.ID).Scan(&firstAfter))
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT added_at FROM photo_set_members WHERE set_id=? AND asset_id=?`, set.ID, second.ID).Scan(&secondAfter))
	require.Equal(t, firstAdded, firstAfter)
	require.Equal(t, secondAdded, secondAfter)
	var receiptsAfter int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts WHERE set_id=?`, set.ID).Scan(&receiptsAfter))
	require.Equal(t, receiptsBefore, receiptsAfter)
}

func TestPhotoSetQueryRemovalKeepsHiddenMembers(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	visible := storetest.AlbumAsset(t, s, "visible.jpg")
	hidden := storetest.AlbumAsset(t, s, "hidden.jpg")
	set := mustCreatePhotoSet(t, s, "Hidden")
	set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{visible.ID, hidden.ID}})
	mustExclude(t, s, hidden.ID, hidden.Revision)
	value := storetest.SnapshotTestQuery(t, `{"filters":{"set_ids":["`+set.ID+`"]}}`)
	set = mustChangeMembers(t, s, set.ID, set.Revision, false, photostore.PhotoSetSelection{Query: &value})
	ids, err := photostore.PhotoSetMemberIDs(ctx, s.DB, set.ID)
	require.NoError(t, err)
	require.Equal(t, []string{hidden.ID}, ids)
	set = mustChangeMembers(t, s, set.ID, set.Revision, false, photostore.PhotoSetSelection{AssetIDs: []string{hidden.ID}})
	ids, err = photostore.PhotoSetMemberIDs(ctx, s.DB, set.ID)
	require.NoError(t, err)
	require.Empty(t, ids)
}

func TestPhotoSetWritesRefusedWhileAuditActive(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "audited.jpg")
	set := mustCreatePhotoSet(t, s, "Audited")
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	_, err := s.CreatePhotoSet(ctx, "Refused")
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = s.UpdatePhotoSet(ctx, set.ID, set.Revision, new("Renamed"), nil, nil)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = s.ChangePhotoSetMembers(ctx, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = s.DuplicatePhotoSet(ctx, set.ID, set.Revision, "Copy")
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = s.DeletePhotoSet(ctx, set.ID, set.Revision)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	current := mustPhotoSet(t, s, set.ID, "")
	require.Equal(t, set, current.PhotoSet)
	require.Zero(t, current.MemberCount)
}
