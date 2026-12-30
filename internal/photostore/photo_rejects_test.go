package photostore_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func rejectOriginals(t *testing.T, s *store.Store, asset photostore.PhotoAsset) {
	t.Helper()
	var targets []photostore.PhotoAuthoredTarget
	for _, file := range asset.Files {
		if file.Role != photostore.PhotoRoleSidecar {
			targets = append(targets, rejectTarget(file))
		}
	}
	mustEditAuthored(t, s, targets)
}

func rejectSettledOriginals(t *testing.T, s *store.Store, asset photostore.PhotoAsset) photostore.PhotoAsset {
	t.Helper()
	rejectOriginals(t, s, asset)
	return syncRejectedAsset(t, s, asset.ID)
}

// rejectMoveTarget captures original revisions independently of sidecar writes.
func rejectMoveTarget(t *testing.T, s *store.Store, assetID string) photostore.PhotoRejectTarget {
	t.Helper()
	asset, err := photostore.PhotoAssetByIDQuery(t.Context(), s.DB, assetID)
	require.NoError(t, err)
	target := photostore.PhotoRejectTarget{AssetID: asset.ID, Revision: asset.Revision}
	for _, file := range asset.Files {
		target.MemberRevision += photostore.PhotoRejectRevision(file.Role, storetest.RequireNodeByID(t, s, file.NodeID).Revision)
	}
	return target
}

// syncRejectedXMP settles an original as the sync worker does, with a sidecar that agrees with its reject.
func syncRejectedXMP(t *testing.T, s *store.Store, fileID string) {
	t.Helper()
	f := mustPhotoFile(t, s, fileID)
	storetest.PublishXMPOrientation(t, s, f.NodeID, storetest.FakeHash("ee"))
	work, run, err := s.ClassifyPhotoXMP(t.Context(), fileID)
	require.NoError(t, err)
	if run {
		publishRejectedXMP(t, s, work)
	}
}

func publishRejectedXMP(t *testing.T, s *store.Store, work photostore.PhotoXMPWork) {
	t.Helper()
	plan, _ := photostore.PlanPhotoXMP(work, work.Steps(), "")
	if work.Sidecar != nil {
		packet := vaultrecord.PhotoXMPPacket{PhotoAuthored: work.Original.Authored(), Present: work.Original.Confirmed | photostore.PhotoXMPKeywordsBit, Keywords: work.Keywords}
		packet.Confirmed = 0
		packet.FlagOwner = ""
		if work.History != nil && work.History.WrittenVersion == work.Sidecar.Node.CurrentVersionID {
			packet = work.History.Settled.Packet
			if packet.LegacyReject {
				packet.Rating = 0
				packet.Ignored |= vaultrecord.PhotoConfirmedRating
			}
		}
		plan, _ = storetest.PlanXMP(work, packet, "")
	} else {
		plan.Packet = vaultrecord.PhotoXMPPacket{Flag: "reject", Present: vaultrecord.PhotoConfirmedRating | vaultrecord.PhotoConfirmedFlag, Ignored: vaultrecord.PhotoConfirmedRating, LegacyReject: true, Keywords: []string{}}
		plan.Write = true
	}
	_, err := s.PublishPhotoXMP(t.Context(), plan, storetest.BrowseHash(work.Original.ID), 8, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 8, Created: true})
	require.NoError(t, err)
}

func syncRejectedAsset(t *testing.T, s *store.Store, assetID string) photostore.PhotoAsset {
	t.Helper()
	// The second pass settles tokens changed by another original's first attachment.
	for range 2 {
		asset := storetest.MustAsset(t, s, assetID)
		for _, file := range asset.Files {
			if file.Role != photostore.PhotoRoleSidecar {
				syncRejectedXMP(t, s, file.ID)
			}
		}
	}
	asset := storetest.MustAsset(t, s, assetID)
	return asset
}

func rejectTarget(file photostore.PhotoFile) photostore.PhotoAuthoredTarget {
	return photostore.PhotoAuthoredTarget{
		FileID: file.ID, Revision: file.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("reject")},
	}
}

func rejectsRequest() photostore.PhotoRejectsRequest {
	return photostore.PhotoRejectsRequest{Query: query.Query{
		V: 1, Syntax: "advanced", Mode: "lexical", Sort: query.Sort{Field: "name", Direction: "asc"},
	}}
}

func TestPhotoRejectsCoverage(t *testing.T) {
	t.Parallel()
	s, _, _, profile := storetest.CollectionCoverageFixture(t, 0)
	asset, _ := storetest.PhotoTrashFixture(t, s)
	rejectSettledOriginals(t, s, asset)
	var display photostore.PhotoFile
	for _, file := range asset.Files {
		if file.ID == *asset.DisplayFileID {
			display = file
		}
	}
	node := storetest.MustNode(t, s, display.NodeID)
	storetest.CollectionCoveragePublish(t, s, node, profile, "complete")
	uncoveredNode := storetest.MustFile(t, s, s.RootID(), "uncovered.jpg", storetest.FakeHash("a3"), 1, "image/jpeg")
	uncovered := storetest.MustAssetOf(t, s, uncoveredNode.ID)
	rejectSettledOriginals(t, s, uncovered)
	request := rejectsRequest()
	request.Query.Text = "text_coverage:complete"
	request.Coverage = photostore.CoverageSelection{
		Configuration: "configured", ProfileFingerprint: profile.Fingerprint,
	}
	preview, err := s.PreflightPhotoRejects(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, preview.Targets, 1)
	assert.Equal(t, asset.ID, preview.Targets[0].AssetID)
}

func TestPhotoRejectsPreflightDoesNotBlockOnOpenWriter(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	asset, _ := storetest.PhotoTrashFixture(t, s)
	rejectSettledOriginals(t, s, asset)
	tx, err := s.WriteDB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	preview, err := s.PreflightPhotoRejects(ctx, rejectsRequest())
	require.NoError(t, err)
	assert.Len(t, preview.Targets, 1)
}

func checkPhotoRejectsMoveGuards(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	changes := []string{"flag reread", "revision", "hidden state", "duplicate target", "no live files", "hidden locked at preflight and at move"}
	for _, change := range changes {
		t.Run(change, func(t *testing.T) {
			s := open(t)
			asset, _ := storetest.PhotoTrashFixture(t, s)
			asset = rejectSettledOriginals(t, s, asset)
			ctx := t.Context()
			request := rejectsRequest()
			if change == "hidden locked at preflight and at move" {
				require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
				_, err := s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
				require.NoError(t, err)
				request.Hidden = true
				_, err = s.PreflightPhotoRejects(ctx, request)
				require.ErrorIs(t, err, photostore.ErrHiddenLocked)
				ctx = storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
			}
			preview, err := s.PreflightPhotoRejects(ctx, request)
			require.NoError(t, err)
			require.Len(t, preview.Targets, 1)
			original := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
			wantErr := corestore.ErrStaleRevision
			switch change {
			case "duplicate target":
				preview.Targets = append(preview.Targets, preview.Targets[0])
				wantErr = vaultrecord.ErrInvalidPhotoAsset
			case "hidden locked at preflight and at move":
				err = s.LockPhotoHidden(ctx)
				wantErr = photostore.ErrHiddenLocked
			case "no live files":
				trashed, trashErr := s.TrashPhotoAsset(ctx, asset.ID, preview.Targets[0].Revision)
				require.NoError(t, trashErr)
				var memberRevision int64
				for _, file := range trashed.Files {
					current, err := s.NodeByID(ctx, file.NodeID)
					require.NoError(t, err)
					if file.Role != photostore.PhotoRoleSidecar {
						memberRevision += current.Revision
					}
				}
				preview.Targets = []photostore.PhotoRejectTarget{{AssetID: trashed.ID, Revision: trashed.Revision, MemberRevision: memberRevision}}
			case "flag reread":
				_, err = storetest.EditPhotoAuthored(ctx, s, []photostore.PhotoAuthoredTarget{{FileID: original.ID, Revision: original.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("pick")}}})
			case "hidden state":
				require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
				_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
			case "revision":
				_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
			}
			require.NoError(t, err)
			roots, err := s.TrashedRoots(ctx)
			require.NoError(t, err)
			_, err = s.MovePhotoRejects(ctx, request.Hidden, preview.Targets)
			require.ErrorIs(t, err, wantErr)
			current, err := s.TrashedRoots(ctx)
			require.NoError(t, err)
			assert.Equal(t, roots, current)
		})
	}
}

// An unread outside sidecar stales the preview until the worker settles it.
func checkPhotoRejectsMoveWaitsForSidecarSync(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	asset, nodes := storetest.PhotoTrashFixture(t, s)
	sidecar := storetest.FileByRole(asset.Files, photostore.PhotoRoleSidecar)
	asset = storetest.MustDetach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoDetachOptions{})
	rejectOriginals(t, s, asset)
	preview, err := s.PreflightPhotoRejects(ctx, rejectsRequest())
	require.NoError(t, err)
	preview.Targets = []photostore.PhotoRejectTarget{rejectMoveTarget(t, s, asset.ID)}
	asset = storetest.MustAsset(t, s, asset.ID)
	raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, nodes[2].ID, photostore.PhotoRoleSidecar, &raw.ID)
	node := storetest.MustNode(t, s, nodes[2].ID)
	storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("bc"), 8, node.MimeType)
	_, err = s.MovePhotoRejects(ctx, false, preview.Targets)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	syncRejectedAsset(t, s, asset.ID)
	moved, err := s.MovePhotoRejects(ctx, false, preview.Targets)
	require.NoError(t, err)
	require.Equal(t, []string{asset.ID}, moved.Moved)
}

func TestPhotoRejectsAuditRefusal(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.MustFile(t, s, s.RootID(), "live-reject.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	live := storetest.MustAssetOf(t, s, node.ID)
	rejectSettledOriginals(t, s, live)
	dir := storetest.MustDir(t, s, s.RootID(), "audited")
	for i := range 2 {
		node := storetest.MustFile(t, s, dir.ID, fmt.Sprintf("supported-%d.jpg", i), storetest.FakeHash("b2"), 1, "image/jpeg")
		asset := storetest.MustAssetOf(t, s, node.ID)
		rejectSettledOriginals(t, s, asset)
	}
	settleRejectsAuditFixture(t, s, dir.ID)
	preview, err := s.PreflightPhotoRejects(t.Context(), rejectsRequest())
	require.NoError(t, err)
	require.Len(t, preview.Targets, 3)
	var supported []photostore.PhotoRejectTarget
	var blocked photostore.PhotoRejectTarget
	for _, target := range preview.Targets {
		syncRejectedAsset(t, s, target.AssetID)
		if target.AssetID == live.ID {
			blocked = target
		} else {
			supported = append(supported, target)
		}
	}
	require.Len(t, supported, 2)
	roots, err := s.TrashedRoots(t.Context())
	require.NoError(t, err)
	var sequence, after int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT operation_sequence_high_water FROM audit_authority`).Scan(&sequence))
	_, err = s.MovePhotoRejects(t.Context(), false, append(supported, blocked))
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT operation_sequence_high_water FROM audit_authority`).Scan(&after))
	assert.Equal(t, sequence, after)
	current, err := s.TrashedRoots(t.Context())
	require.NoError(t, err)
	assert.Equal(t, roots, current)
}

func settleRejectsAuditFixture(t *testing.T, s *store.Store, dirID int64) {
	t.Helper()
	storetest.SeedInitialAuditAuthority(t, s, dirID)
	var ids []string
	require.NoError(t, corestore.QueryRows(t.Context(), s.DB, `SELECT asset_id FROM photo_assets`, nil, func(rows *sql.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}))
	for _, id := range ids {
		syncRejectedAsset(t, s, id)
	}
}

func trimRejectsBoundary(t *testing.T, s *store.Store) string {
	t.Helper()
	var ids []string
	require.NoError(t, corestore.QueryRows(t.Context(), s.DB, `SELECT asset_id FROM photo_files WHERE role='raw' ORDER BY asset_id DESC LIMIT 3`, nil, func(rows *sql.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}))
	require.Len(t, ids, 3)
	for _, i := range []int{0, 2} {
		asset := storetest.MustAsset(t, s, ids[i])
		for _, file := range asset.Files {
			if i == 0 && file.Role != photostore.PhotoRoleRAW || i == 2 && file.Role == photostore.PhotoRoleImage {
				node := storetest.RequireNodeByID(t, s, file.NodeID)
				storetest.MustTrash(t, s, node.ID, node.Revision)
			}
		}
		syncRejectedAsset(t, s, asset.ID)
	}
	return ids[0]
}

func TestPhotoRejectsFileBound(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	var targets []photostore.PhotoAuthoredTarget
	for i := range 252 {
		dir := storetest.MustDir(t, s, s.RootID(), fmt.Sprintf("group-%03d", i))
		asset, nodes := storetest.PhotoTrashFixture(t, s)
		for _, node := range nodes {
			storetest.MustMove(t, s, *node.ParentID, dir.ID, node.Name+"-folder", corestore.UnconditionalRev)
		}
		for _, file := range asset.Files {
			if file.Role != photostore.PhotoRoleSidecar {
				targets = append(targets, rejectTarget(file))
			}
		}
	}
	mustEditAuthored(t, s, targets)
	for _, target := range targets {
		if file, err := photostore.PhotoFileByIDQuery(t.Context(), s.DB, target.FileID); err == nil && file.Role == photostore.PhotoRoleRAW {
			syncRejectedAsset(t, s, file.AssetID)
		}
	}
	lastID := trimRejectsBoundary(t, s)
	value, err := query.Parse([]byte(`{}`))
	require.NoError(t, err)
	preview, err := s.PreflightPhotoRejects(t.Context(), photostore.PhotoRejectsRequest{Query: value})
	require.NoError(t, err)
	assert.Equal(t, 252, preview.Photos)
	assert.Equal(t, 1004, preview.Files)
	// After 999 files, a four-file photo waits while the last photo's one file still fits.
	var extraID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT MAX(asset_id) FROM photo_files WHERE asset_id<>?`, lastID).Scan(&extraID))
	require.Len(t, preview.Targets, 251)
	assert.Equal(t, lastID, preview.Targets[250].AssetID)
	extra := storetest.MustAsset(t, s, extraID)
	var memberRevision int64
	for _, file := range extra.Files {
		node := storetest.MustNode(t, s, file.NodeID)
		if file.Role != photostore.PhotoRoleSidecar {
			memberRevision += node.Revision
		}
	}
	oversized := append([]photostore.PhotoRejectTarget{}, preview.Targets...)
	oversized = append(oversized, photostore.PhotoRejectTarget{
		AssetID: extra.ID, Revision: extra.Revision, MemberRevision: memberRevision,
	})
	_, err = s.MovePhotoRejects(t.Context(), false, oversized)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	require.ErrorContains(t, err, "at most 1000 live files")
	unchanged, err := s.TrashedRoots(t.Context())
	require.NoError(t, err)
	assert.Len(t, unchanged, 4)
	_, err = s.MovePhotoRejects(t.Context(), false, preview.Targets)
	require.NoError(t, err)
	preview, err = s.PreflightPhotoRejects(t.Context(), photostore.PhotoRejectsRequest{Query: value})
	require.NoError(t, err)
	assert.Equal(t, 1, preview.Photos)
	require.Len(t, preview.Targets, 1)
	assert.Equal(t, extraID, preview.Targets[0].AssetID)
	assert.Equal(t, 4, preview.Files)
	_, err = s.MovePhotoRejects(t.Context(), false, preview.Targets)
	require.NoError(t, err)
	roots, err := s.TrashedRoots(t.Context())
	require.NoError(t, err)
	assert.Len(t, roots, 1008)
}

func checkPhotoRejectsMixedAndUnchanged(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	expectedMembers := make(map[string][]photostore.PhotoRejectMember)
	for i := range 21 {
		dir := storetest.MustDir(t, s, s.RootID(), fmt.Sprintf("mixed-%d", i))
		asset, nodes := storetest.PhotoTrashFixture(t, s)
		for _, node := range nodes {
			storetest.MustMove(t, s, *node.ParentID, dir.ID, node.Name+"-folder", corestore.UnconditionalRev)
		}
		raw, image := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW), storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: raw.ID, Revision: raw.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("reject")}}})
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: image.ID, Revision: image.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("pick")}}})
		node := storetest.MustNode(t, s, image.NodeID)
		storetest.MustTrash(t, s, node.ID, node.Revision)
		rawNode := storetest.MustNode(t, s, raw.NodeID)
		expectedMembers[asset.ID] = []photostore.PhotoRejectMember{
			{FileID: raw.ID, Name: rawNode.Name, Flag: "reject", InTrash: false},
			{FileID: image.ID, Name: node.Name, Flag: "pick", InTrash: true},
		}
	}
	node := storetest.MustFile(t, s, s.RootID(), "rejected.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, node.ID)
	rejectOriginals(t, s, asset)
	storetest.MustFile(t, s, s.RootID(), "ordinary.jpg", storetest.FakeHash("c3"), 1, "image/jpeg")
	value, err := query.Parse([]byte(`{}`))
	require.NoError(t, err)
	request := photostore.PhotoRejectsRequest{Query: value}
	preview, err := s.PreflightPhotoRejects(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, query.MaxIDValues, preview.SelectionLimit)
	assert.Equal(t, 1, preview.Photos)
	assert.Equal(t, 22, preview.Unchanged)
	assert.Equal(t, 21, preview.MixedCount)
	require.Len(t, preview.Mixed, 20)
	for _, pair := range preview.Mixed {
		assert.ElementsMatch(t, expectedMembers[pair.AssetID], pair.Members)
	}
}
