package photostore_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestPhotoPreparedSkipsTrashedMembersAndRefusesStaleSelection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		allGone bool // every picture of the photo is in the trash
		scope   string
		stale   bool
		targets int
		assets  int
	}{
		{"member/asset", false, "asset", false, 1, 1},
		{"member/assets", false, "assets", false, 2, 0},
		{"member/query", false, "query", false, 2, 0},
		{"gone/asset", true, "asset", true, 0, 0},
		{"gone/assets", true, "assets", true, 1, 0},
		{"gone/query", true, "query", false, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			asset := storetest.AuthoredPair(t, s)
			member := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
			if member.ID == *asset.DisplayFileID {
				member = storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
			}
			mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: member.ID, Revision: member.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5), Flag: new("pick")}}})
			node := storetest.MustNode(t, s, member.NodeID)
			storetest.MustTrash(t, s, node.ID, node.Revision)
			if tc.allGone {
				shown := storetest.FileByID(asset.Files, *storetest.MustAsset(t, s, asset.ID).DisplayFileID)
				storetest.MustTrash(t, s, shown.NodeID, corestore.UnconditionalRev)
			}
			other := storetest.AlbumAsset(t, s, "other.jpg")
			q, err := query.Parse([]byte(`{}`))
			require.NoError(t, err)
			selection := map[string]photostore.PhotoSetSelection{"asset": {AssetIDs: []string{asset.ID}}, "assets": {AssetIDs: []string{asset.ID, other.ID}}, "query": {Query: &q}}[tc.scope]
			prepared, err := s.PreparePhotoAuthored(ctx, selection)
			if tc.stale {
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
				require.ErrorContains(t, err, "refresh your selection")
				require.ErrorContains(t, err, asset.ID)
				selection.SkipUnavailable = true
				prepared = storetest.MustPrepareAuthored(t, s, selection)
				require.Len(t, prepared.Targets, tc.targets)
				for _, target := range prepared.Targets {
					require.Equal(t, other.ID, target.AssetID)
				}
				return
			}
			require.NoError(t, err)
			require.Len(t, prepared.Assets, tc.assets)
			require.Len(t, prepared.Targets, tc.targets)
			for _, target := range prepared.Targets {
				require.NotEqual(t, member.ID, target.FileID)
				require.Equal(t, tc.assets == 1, target.XMP != nil, "only a single photo carries XMP status")
			}
			for _, preparedAsset := range prepared.Assets {
				require.Len(t, preparedAsset.Files, 1)
				require.True(t, preparedAsset.Agreement["rating"])
				require.True(t, preparedAsset.Agreement["flag"])
				require.Zero(t, preparedAsset.Files[0].Rating)
				require.Empty(t, preparedAsset.Files[0].Flag)
			}
		})
	}
}

func TestPhotoPreparedReadDoesNotTakeWriter(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	asset := storetest.AuthoredPair(t, s)
	tx, err := s.WriteDB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	prepared, err := s.PreparePhotoAuthored(ctx, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.NoError(t, err)
	require.Len(t, prepared.Targets, 2)
}

func TestPhotoPreparedTargetsAtLimitAndScopeLimits(t *testing.T) {
	t.Parallel()
	const (
		chunkSize   = 8
		targetLimit = 24
	)
	s := storetest.New(t)
	s.MaxPhotoAuthoredTargets = targetLimit
	s.PhotoSelectChunkSize = chunkSize
	ctx := t.Context()
	tag := storetest.MustTag(t, s, "Portfolio")
	ids := make([]string, 0, targetLimit)
	tagged := map[string]bool{}
	for i := range targetLimit {
		asset := storetest.AlbumAsset(t, s, fmt.Sprintf("prepared-%04d.jpg", i))
		ids = append(ids, asset.ID)
		if i%chunkSize == 0 || i == targetLimit-1 {
			file := asset.Files[0]
			node := storetest.MustNode(t, s, file.NodeID)
			storetest.MustAssignTag(t, s, tag.ID, file.NodeID, node.Revision)
			tagged[file.ID] = true
		}
	}
	q, err := query.Parse([]byte(`{}`))
	require.NoError(t, err)
	for _, selection := range []photostore.PhotoSetSelection{{AssetIDs: ids}, {Query: &q}} {
		prepared := storetest.MustPrepareAuthored(t, s, selection)
		require.Empty(t, prepared.Assets)
		require.Len(t, prepared.Targets, targetLimit)
		for i, target := range prepared.Targets {
			asset := storetest.MustAsset(t, s, target.AssetID)
			if selection.Query == nil {
				require.Equal(t, ids[i], asset.ID)
			}
			require.Equal(t, asset.ID, target.AssetID)
			require.Equal(t, asset.Revision, target.AssetRevision)
			require.Equal(t, asset.Files[0].ID, target.FileID)
			require.Equal(t, asset.Files[0].Revision, target.Revision)
			require.Equal(t, asset.Files[0].Authored(), target.Values)
			node := storetest.MustNode(t, s, target.NodeID)
			require.Equal(t, node.Name, target.FileName)
			require.Equal(t, node.Revision, target.NodeRevision)
			if tagged[target.FileID] {
				require.Equal(t, []string{tag.ID}, target.Tags)
			} else {
				require.Empty(t, target.Tags)
			}
		}
	}
	_, err = s.PreparePhotoAuthored(ctx, photostore.PhotoSetSelection{Query: &q, SkipUnavailable: true})
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	require.ErrorContains(t, err, "provide either asset_ids or query")
	_, err = s.PreparePhotoAuthored(ctx, photostore.PhotoSetSelection{AssetIDs: append(ids, ids[0]), SkipUnavailable: true})
	require.ErrorIs(t, err, photostore.ErrPhotoEditFileLimit)
	storetest.AlbumAsset(t, s, "over-limit.jpg")
	_, err = s.PreparePhotoAuthored(ctx, photostore.PhotoSetSelection{Query: &q})
	require.ErrorIs(t, err, photostore.ErrPhotoEditFileLimit)
}

func TestPhotoAuthoredBatchKeywordsUndoAndRestore(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	asset := storetest.AuthoredPair(t, s)
	tag := storetest.MustTag(t, s, "Portfolio")
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	request := photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}, Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: true}}}
	receipt := storetest.MustEditBatch(t, s, request)
	require.Len(t, receipt.After, 2)
	require.Len(t, receipt.Keywords, 2)
	require.Len(t, receipt.KeywordNodes, 2)
	require.NoError(t, s.ValidateMetadata(ctx))
	restored := restoredFromExport(t, s)
	undo := mustUndoAuthored(t, restored, receipt.ReceiptID)
	require.Len(t, undo.Keywords, 2)
	for _, before := range receipt.Before {
		file := mustPhotoFile(t, restored, before.FileID)
		require.Equal(t, before.Values, file.Authored())
	}
	for _, change := range receipt.Keywords {
		var count int
		require.NoError(t, restored.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_tags WHERE node_id=? AND tag_id=?`, change.NodeID, change.TagID).Scan(&count))
		require.Equal(t, change.Before, count == 1)
	}
	fence := receipt.KeywordNodes[0]
	_, err := s.UnassignTag(ctx, tag.ID, fence.NodeID, fence.AfterRevision)
	require.NoError(t, err)
	_, err = s.UndoPhotoAuthored(ctx, receipt.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	for _, file := range receipt.After {
		current := mustPhotoFile(t, s, file.FileID)
		require.Equal(t, file.Revision, current.Revision)
	}
}

func checkPhotoAuthoredBatchRotationDeltaPreservesMemberDifferencesAndUndo(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := storetest.AuthoredPair(t, s)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	raw, image := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW), storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
	setRotation := func(fileID string, rotation int) {
		targets := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
		targets = slices.DeleteFunc(targets, func(target photostore.PhotoAuthoredEditTarget) bool { return target.FileID != fileID })
		storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: targets, Patch: vaultrecord.PhotoAuthoredPatch{Rotation: &rotation}})
	}
	setRotation(raw.ID, 90)
	setRotation(image.ID, 180)

	rotationDelta := 90
	receipt := storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), RotationDelta: &rotationDelta})
	rotations := map[string]int{}
	for _, file := range receipt.After {
		rotations[file.FileID] = file.Values.Rotation
	}
	require.Equal(t, 180, rotations[raw.ID])
	require.Equal(t, 270, rotations[image.ID])

	undo := mustUndoAuthored(t, s, receipt.ReceiptID)
	rotations = map[string]int{}
	for _, file := range undo.After {
		rotations[file.FileID] = file.Values.Rotation
	}
	require.Equal(t, 90, rotations[raw.ID])
	require.Equal(t, 180, rotations[image.ID])
}

func checkPhotoAuthoredBatchConflictsAndAtomicFailure(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	t.Run("member and atomic rollback", func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		asset := storetest.AuthoredPair(t, s)
		file := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
		request := photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("River")}}
		request.Targets = slices.DeleteFunc(request.Targets, func(target photostore.PhotoAuthoredEditTarget) bool { return target.FileID != file.ID })
		r := storetest.MustEditBatch(t, s, request)
		require.Len(t, r.After, 1)
		_, err := s.EditPhotoAuthoredBatch(ctx, request)
		require.ErrorIs(t, err, corestore.ErrStaleRevision)
		request.Targets = storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
		request.Keywords = []photostore.PhotoKeywordEdit{{TagID: "40000000-0000-4000-8000-000000000099", Assign: false}}
		_, err = s.EditPhotoAuthoredBatch(ctx, request)
		require.ErrorIs(t, err, corestore.ErrNotFound)
		current := storetest.MustAsset(t, s, asset.ID)
		require.Empty(t, storetest.FileByRole(current.Files, photostore.PhotoRoleImage).Caption)
		require.False(t, current.Agreement["caption"])
	})
	t.Run("node and asset revision conflicts", func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		asset := storetest.AuthoredPair(t, s)
		targets := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
		tag := storetest.MustTag(t, s, "Portfolio")
		storetest.MustAssignTag(t, s, tag.ID, storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).NodeID, targets[0].NodeRevision)
		_, err := s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: targets, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}, Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: false}}})
		require.ErrorIs(t, err, corestore.ErrStaleRevision)
		for _, target := range targets {
			current := mustPhotoFile(t, s, target.FileID)
			require.Zero(t, current.Rating)
		}
		targets = storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
		display := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage).ID
		storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &display)
		_, err = s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: targets, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}})
		require.ErrorIs(t, err, corestore.ErrStaleRevision)
	})
}

func checkPhotoAuthoredBatchViewedContent(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, tc := range []struct {
		name      string
		replace   bool
		swap      bool
		bind      bool
		bindOther bool
		stale     bool
	}{
		{name: "matching", bind: true},
		{name: "replaced", replace: true, bind: true, stale: true},
		{name: "non-display matching", bindOther: true},
		{name: "non-display replaced", replace: true, bindOther: true, stale: true},
		{name: "swapped display", swap: true, bind: true, stale: true},
		{name: "omitted after replacement", replace: true},
		{name: "omitted after display swap", swap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			asset := storetest.AuthoredPair(t, s)
			var display, other photostore.PhotoFile
			for _, file := range asset.Files {
				if file.ID == *asset.DisplayFileID {
					display = file
				} else {
					other = file
				}
			}
			node := storetest.MustNode(t, s, display.NodeID)
			if s.PostgresSchema == "" {
				page := storetest.BrowsePhotoPage(t, s, `{}`)
				require.Len(t, page.Items, 1)
				require.Equal(t, node.CurrentVersionID, page.Items[0].ContentVersionID)
			}
			if tc.replace {
				storetest.MustReplace(t, s, node.ID, node.Revision, storetest.BrowseHash("viewed-replacement"), 20, "image/jpeg")
			}
			if tc.swap {
				storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &other.ID)
			}
			// Fresh preparation must still refuse a decision about the old display.
			targets := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
			for i := range targets {
				if (tc.bind && targets[i].FileID == display.ID) || (tc.bindOther && targets[i].FileID == other.ID) {
					targets[i].ContentVersionID = node.CurrentVersionID
				}
			}
			receipt, err := s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: targets, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("pick")}})
			if tc.stale {
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
				require.Empty(t, receipt.ReceiptID)
			} else {
				require.NoError(t, err)
				require.Len(t, receipt.After, 2)
			}
			current := storetest.MustAsset(t, s, asset.ID)
			for _, file := range current.Files {
				if tc.stale {
					require.Empty(t, file.Flag)
				} else {
					require.Equal(t, "pick", file.Flag)
				}
			}
		})
	}
}

func TestPhotoAuthoredBatchRequestValidation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	asset := storetest.AuthoredPair(t, s)
	targets := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	for name, patch := range map[string]vaultrecord.PhotoAuthoredPatch{
		"rating": {Rating: new(6)}, "flag": {Flag: new("invalid")}, "label": {Label: new("invalid")}, "rotation": {Rotation: new(45)},
	} {
		t.Run(name, func(t *testing.T) {
			before := storetest.MustAsset(t, s, asset.ID)
			_, err := s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: targets, Patch: patch})
			require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
			after := storetest.MustAsset(t, s, asset.ID)
			require.Equal(t, before.Files, after.Files)
		})
	}
	_, err := s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}})
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	_, err = s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: targets, RotationDelta: new(0)})
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	_, err = s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: targets, Patch: vaultrecord.PhotoAuthoredPatch{Rotation: new(90)}, RotationDelta: new(90)})
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	_, err = s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: append(slices.Clone(targets), targets[0]), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}})
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	tag := storetest.MustTag(t, s, "Keyword")
	_, err = s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: targets, Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: true}, {TagID: tag.ID, Assign: true}}})
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	var keywords []photostore.PhotoKeywordEdit
	for i := range 100 {
		tag := storetest.MustTag(t, s, fmt.Sprintf("Keyword %03d", i))
		keywords = append(keywords, photostore.PhotoKeywordEdit{TagID: tag.ID, Assign: true})
	}
	request := photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Keywords: keywords}
	storetest.MustEditBatch(t, s, request)
	extra := storetest.MustTag(t, s, "Keyword 100")
	request.Targets = make([]photostore.PhotoAuthoredEditTarget, corestore.MaxBatchTagTargets+1)
	_, err = s.EditPhotoAuthoredBatch(ctx, request)
	require.ErrorIs(t, err, photostore.ErrPhotoEditFileLimit)
	request.Targets = storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	request.Keywords = append(request.Keywords, photostore.PhotoKeywordEdit{TagID: extra.ID, Assign: true})
	_, err = s.EditPhotoAuthoredBatch(ctx, request)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
}

func checkPhotoAuthoredBatchRevisionGroups(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	makeAsset := func(name string) photostore.PhotoAsset {
		image := storetest.AlbumAsset(t, s, name)
		storetest.MustDetach(t, s, image.ID, image.Revision, image.Files[0].ID, photostore.PhotoDetachOptions{})
		raw := storetest.MustFile(t, s, s.RootID(), name+".cr2", storetest.FakeHash("a1"), 4, "application/octet-stream")
		asset := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
		asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, image.Files[0].NodeID, photostore.PhotoRoleImage, nil)
		return asset
	}
	changed, unchanged := makeAsset("changed.jpg"), makeAsset("unchanged.jpg")
	for _, asset := range []photostore.PhotoAsset{changed, unchanged} {
		targets := []photostore.PhotoAuthoredTarget{}
		for _, file := range asset.Files {
			targets = append(targets, photostore.PhotoAuthoredTarget{FileID: file.ID, Revision: file.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}})
		}
		mustEditAuthored(t, s, targets)
	}
	current := mustPhotoFile(t, s, changed.Files[0].ID)
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: current.ID, Revision: current.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(2)}}})
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	targets := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{changed.ID, unchanged.ID}})
	histories := map[string]auditstore.AuditEventPage{}
	before := map[string]corestore.Node{}
	originals := map[string]photostore.PhotoFile{}
	changedIDs := []string{}
	for _, target := range targets {
		file := mustPhotoFile(t, s, target.FileID)
		node := storetest.MustNode(t, s, file.NodeID)
		before[target.FileID] = node
		originals[target.FileID] = file
		if target.AssetID == changed.ID {
			changedIDs = append(changedIDs, target.FileID)
		}
		var err error
		histories[target.FileID], err = s.AuditHistory(ctx, node.ID, 100, "")
		require.NoError(t, err)
	}
	receipt := storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: targets, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}})
	afterIDs := make([]string, len(receipt.After))
	for i, file := range receipt.After {
		afterIDs[i] = file.FileID
	}
	require.ElementsMatch(t, changedIDs, afterIDs)
	check := func() {
		for _, target := range targets {
			if target.AssetID != unchanged.ID {
				continue
			}
			file := mustPhotoFile(t, s, target.FileID)
			require.Equal(t, target.Revision, file.Revision)
			node := storetest.MustNode(t, s, file.NodeID)
			require.Equal(t, before[target.FileID], node)
			history, err := s.AuditHistory(ctx, node.ID, 100, "")
			require.NoError(t, err)
			require.Equal(t, histories[target.FileID], history)
		}
	}
	check()
	for _, after := range receipt.After {
		file := mustPhotoFile(t, s, after.FileID)
		expected := originals[after.FileID].Authored()
		expected.Rating = 4
		require.Equal(t, expected, file.Authored())
		require.Equal(t, after.Revision, file.Revision)
		require.Equal(t, originals[after.FileID].Revision+1, file.Revision)
	}
	undo := mustUndoAuthored(t, s, receipt.ReceiptID)
	require.Equal(t, receipt.ReceiptID, undo.UndoOf)
	afterIDs = make([]string, len(undo.After))
	for i, file := range undo.After {
		afterIDs[i] = file.FileID
	}
	require.ElementsMatch(t, changedIDs, afterIDs)
	for _, after := range undo.After {
		file := mustPhotoFile(t, s, after.FileID)
		require.Equal(t, originals[after.FileID].Authored(), file.Authored())
		require.Equal(t, after.Revision, file.Revision)
		require.Equal(t, originals[after.FileID].Revision+2, file.Revision)
	}
	check()
	_, err := s.UndoPhotoAuthored(ctx, receipt.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}

func checkPhotoKeywordEditNoop(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "keyword-noop.jpg")
	tag := storetest.MustTag(t, s, "Portfolio")
	request := photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: true}}}
	storetest.MustEditBatch(t, s, request)
	before := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	beforeTag, err := s.TagByID(ctx, tag.ID)
	require.NoError(t, err)
	request.Targets = before
	noOp := storetest.MustEditBatch(t, s, request)
	require.Empty(t, noOp.ReceiptID)
	require.Empty(t, noOp.After)
	require.Equal(t, before, storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}))
	currentTag, err := s.TagByID(ctx, tag.ID)
	require.NoError(t, err)
	require.Equal(t, beforeTag.Revision, currentTag.Revision)
}

func checkPhotoKeywordUndo(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	t.Run("deleted keyword", func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		asset := storetest.AlbumAsset(t, s, "keyword.jpg")
		tag := storetest.MustTag(t, s, "Portfolio")
		file := asset.Files[0]
		node := storetest.MustNode(t, s, file.NodeID)
		storetest.MustAssignTag(t, s, tag.ID, node.ID, node.Revision)
		receipt := storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: false}}})
		currentTag, err := s.TagByID(ctx, tag.ID)
		require.NoError(t, err)
		_, err = s.DeleteTag(ctx, tag.ID, currentTag.Revision)
		require.NoError(t, err)
		_, err = s.UndoPhotoAuthored(ctx, receipt.ReceiptID)
		require.ErrorIs(t, err, corestore.ErrStaleRevision)
		require.ErrorContains(t, err, "keyword no longer exists")
	})
	t.Run("unchanged targets", func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		changed, unchanged := storetest.AlbumAsset(t, s, "changed-keyword.jpg"), storetest.AlbumAsset(t, s, "existing-keyword.jpg")
		tag := storetest.MustTag(t, s, "Portfolio")
		node := storetest.MustNode(t, s, unchanged.Files[0].NodeID)
		storetest.MustAssignTag(t, s, tag.ID, node.ID, node.Revision)
		receipt := storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{changed.ID, unchanged.ID}}), Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: true}}})
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: unchanged.Files[0].ID, Revision: unchanged.Files[0].Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Later caption")}}})
		undo := mustUndoAuthored(t, s, receipt.ReceiptID)
		require.Len(t, undo.Keywords, 1)
		require.False(t, undo.Keywords[0].After)
		current := storetest.MustAsset(t, s, unchanged.ID)
		require.Equal(t, "Later caption", current.Files[0].Caption)
		_, err := s.UndoPhotoAuthored(ctx, receipt.ReceiptID)
		require.ErrorIs(t, err, corestore.ErrStaleRevision)
		mustUndoAuthored(t, s, undo.ReceiptID)
	})
	t.Run("value-only edit after keyword changes", func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		asset := storetest.AuthoredPair(t, s)
		tag := storetest.MustTag(t, s, "Portfolio")
		storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}})
		node := storetest.MustNode(t, s, storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).NodeID)
		storetest.MustAssignTag(t, s, tag.ID, node.ID, node.Revision)
		receipt := storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}})
		require.Empty(t, receipt.KeywordNodes)
		for _, after := range receipt.After {
			require.Equal(t, 5, after.Values.Rating)
		}
		node = storetest.MustNode(t, s, storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).NodeID)
		_, err := s.UnassignTag(ctx, tag.ID, node.ID, node.Revision)
		require.NoError(t, err)
		undo := mustUndoAuthored(t, s, receipt.ReceiptID)
		for _, after := range undo.After {
			require.Equal(t, 4, after.Values.Rating)
		}
	})
}

func checkPhotoAuthoredInitialDecisionUndoRestoresConfirmation(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "initial-decision.jpg")
	receipt := storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(0)}})
	require.NotEmpty(t, receipt.ReceiptID)
	undo := mustUndoAuthored(t, s, receipt.ReceiptID)
	require.NotEmpty(t, undo.ReceiptID)
	require.Len(t, undo.After, 1)
	require.Equal(t, vaultrecord.PhotoConfirmedRating, undo.Before[0].Values.Confirmed)
	require.Equal(t, vaultrecord.PhotoAuthored{}, undo.After[0].Values)
}

func checkPhotoAuthoredBatchTargetChecksFollowRequestOrder(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "first.jpg")
	other := storetest.AlbumAsset(t, s, "second.jpg")
	valid := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})[0]
	otherValid := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{other.ID}})[0]
	const missing = "40000000-0000-4000-8000-000000000001"
	edit := func(change func(*photostore.PhotoAuthoredEditTarget)) photostore.PhotoAuthoredEditTarget {
		target := valid
		change(&target)
		return target
	}
	missingAsset := edit(func(target *photostore.PhotoAuthoredEditTarget) { target.AssetID = missing })
	missingFile := edit(func(target *photostore.PhotoAuthoredEditTarget) { target.FileID = missing })
	otherFile := edit(func(target *photostore.PhotoAuthoredEditTarget) { target.FileID = otherValid.FileID })
	staleAsset := edit(func(target *photostore.PhotoAuthoredEditTarget) { target.AssetRevision++ })
	invalidAsset := edit(func(target *photostore.PhotoAuthoredEditTarget) { target.AssetID = "not-a-uuid" })
	for _, tc := range []struct {
		name    string
		targets []photostore.PhotoAuthoredEditTarget
		want    error
	}{
		{"invalid asset", []photostore.PhotoAuthoredEditTarget{invalidAsset}, vaultrecord.ErrInvalidPhotoAsset},
		{"missing asset", []photostore.PhotoAuthoredEditTarget{missingAsset}, corestore.ErrNotFound},
		{"missing file", []photostore.PhotoAuthoredEditTarget{missingFile}, corestore.ErrNotFound},
		{"file of another asset", []photostore.PhotoAuthoredEditTarget{otherFile}, corestore.ErrStaleRevision},
		{"stale asset", []photostore.PhotoAuthoredEditTarget{staleAsset}, corestore.ErrStaleRevision},
		{"stale before missing", []photostore.PhotoAuthoredEditTarget{otherValid, staleAsset, missingFile}, corestore.ErrStaleRevision},
		{"missing before stale", []photostore.PhotoAuthoredEditTarget{otherValid, missingFile, staleAsset}, corestore.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: tc.targets, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(3)}})
			require.ErrorIs(t, err, tc.want)
			for _, id := range []string{valid.FileID, otherValid.FileID} {
				current := mustPhotoFile(t, s, id)
				require.Zero(t, current.Rating)
			}
		})
	}
}

func checkPhotoAuthoredBatchEditsTargetsAcrossLoadChunks(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	ids := make([]string, 0, processingstore.PhotoSelectionChunkSize+1)
	for i := range processingstore.PhotoSelectionChunkSize + 1 {
		ids = append(ids, storetest.AlbumAsset(t, s, fmt.Sprintf("chunk-%04d.jpg", i)).ID)
	}
	targets := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: ids})
	require.Len(t, targets, processingstore.PhotoSelectionChunkSize+1)
	receipt := storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: targets, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(2)}})
	require.Len(t, receipt.After, len(targets))
	for _, target := range targets {
		current := mustPhotoFile(t, s, target.FileID)
		require.Equal(t, 2, current.Rating)
		require.Equal(t, target.Revision+1, current.Revision)
	}
}
