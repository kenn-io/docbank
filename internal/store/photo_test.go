package store

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// Image MIME types enroll as singleton images. Detach before assigning the RAW role.
func detachEnrolledImage(t *testing.T, s *Store, node Node) {
	t.Helper()
	asset := mustAssetOf(t, s, node.ID)
	mustDetach(t, s, asset.ID, asset.Revision, asset.Files[0].ID, PhotoDetachOptions{})
}

func authoredPair(t *testing.T, s *Store) PhotoAsset {
	t.Helper()

	raw := mustFile(t, s, s.RootID(), "capture.cr2", fakeHash("a1"), 4, "image/x-canon-cr2")
	detachEnrolledImage(t, s, raw)
	jpg := mustFile(t, s, s.RootID(), "capture.jpg", fakeHash("b2"), 4, "image/jpeg")
	owned := mustAssetOf(t, s, jpg.ID)
	mustDetach(t, s, owned.ID, owned.Revision, owned.Files[0].ID, PhotoDetachOptions{})
	asset := mustPromote(t, s, raw.ID, nil, PhotoRoleRAW, "")
	asset = mustAttach(t, s, asset.ID, asset.Revision, jpg.ID, PhotoRoleImage, nil)
	return asset
}

func TestClassifyPhotoMediaMatrix(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, mime, filename, kind string
		qualifies                  bool
	}{
		{name: "jpeg", mime: "image/jpeg", filename: "a.jpg", kind: PhotoKindPhoto, qualifies: true},
		{name: "video", mime: "video/mp4", filename: "a.mp4", kind: PhotoKindVideo, qualifies: true},
		{name: "audio", mime: "audio/mpeg", filename: "a.mp3", qualifies: false},
		{name: "generic raw", mime: "application/octet-stream", filename: "a.cr2", qualifies: false},
		{name: "generic text", mime: "application/octet-stream", filename: "a.txt", qualifies: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, qualifies, kind := classifyPhotoMedia(test.mime, test.filename)
			assert.Equal(t, test.qualifies, qualifies)
			if test.kind != "" {
				assert.Equal(t, test.kind, kind)
			}
		})
	}
}

func TestPhotoEnrollmentClassifiesCreatedNodes(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "image.jpg", fakeHash("a1"), 4, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	assert.Equal(t, int64(1), asset.Revision)
	assert.Equal(t, PhotoRoleImage, asset.Files[0].Role)

	video := mustFile(t, s, s.RootID(), "video.mp4", fakeHash("b2"), 4, "video/mp4")
	mustAssetOf(t, s, video.ID)
	audio := mustFile(t, s, s.RootID(), "audio.mp3", fakeHash("c3"), 4, "audio/mpeg")
	_, err := s.PhotoAssetForNode(ctx, audio.ID)
	require.ErrorIs(t, err, ErrNotFound)
	raw := mustFile(t, s, s.RootID(), "capture.cr2", fakeHash("d4"), 4, "application/octet-stream")
	_, err = s.PhotoAssetForNode(ctx, raw.ID)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestPhotoAssetGroupsRawJPEGSidecar(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)

	raw := mustFile(t, s, s.RootID(), "capture.cr2", fakeHash("a1"), 4, "application/octet-stream")
	jpeg := mustFile(t, s, s.RootID(), "capture.jpg", fakeHash("b2"), 4, "image/jpeg")
	sidecar := mustFile(t, s, s.RootID(), "capture.xmp", fakeHash("c3"), 4, "application/octet-stream")
	jpegAsset := mustAssetOf(t, s, jpeg.ID)
	mustDetach(t, s, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, PhotoDetachOptions{})
	asset := mustPromote(t, s, raw.ID, nil, PhotoRoleRAW, "")
	asset = mustAttach(t, s, asset.ID, asset.Revision, jpeg.ID, PhotoRoleImage, nil)
	rawFile := fileByRole(asset.Files, PhotoRoleRAW)
	asset = mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, PhotoRoleSidecar, &rawFile.ID)
	assert.Len(t, asset.Files, 3)
	assert.NotNil(t, asset.DisplayFileID)
	var sidecarReceipt photoReceiptRow
	for _, receipt := range photoReceiptRows(t, s, asset.ID) {
		if receipt.Operation == "attach" && strings.Contains(receipt.AfterJSON, `"node_id":`+strconv.FormatInt(sidecar.ID, 10)) {
			sidecarReceipt = receipt
			break
		}
	}
	assert.NotEmpty(t, sidecarReceipt.AfterJSON)
	asset = mustSetDisplay(t, s, asset.ID, asset.Revision, &rawFile.ID)
	assert.Equal(t, rawFile.ID, *asset.DisplayFileID)
}

func TestPhotoDisplayPrecedenceAndDetachFallback(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)

	asset := authoredPair(t, s)
	assert.Equal(t, PhotoDisplayDefault, asset.DisplaySource)
	assert.Equal(t, PhotoRoleRAW, fileByID(asset.Files, *asset.DisplayFileID).Role)
	preference := "image"
	settings := mustSetPhotoSettings(t, s, 1, PhotoSettingsUpdate{Preference: &preference})
	assert.Equal(t, int64(2), settings.Revision)
	asset = mustAsset(t, s, asset.ID)
	assert.Equal(t, PhotoDisplayVault, asset.DisplaySource)
	assert.Equal(t, PhotoRoleImage, fileByID(asset.Files, *asset.DisplayFileID).Role)
	asset = mustSetDisplay(t, s, asset.ID, asset.Revision, &asset.Files[0].ID)
	asset = mustDetach(t, s, asset.ID, asset.Revision, *asset.DisplayFileID, PhotoDetachOptions{})
	assert.NotNil(t, asset.DisplayFileID)
}

func checkPhotoSettingsRecomputeInheritedAssets(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	first := mustFile(t, s, s.RootID(), "a.jpg", fakeHash("a1"), 1, "image/jpeg")
	second := mustFile(t, s, s.RootID(), "b.jpg", fakeHash("b2"), 1, "image/jpeg")
	firstAsset := mustAssetOf(t, s, first.ID)
	mustExclude(t, s, firstAsset.ID, firstAsset.Revision)
	secondAsset := mustAssetOf(t, s, second.ID)
	mustSetDisplay(t, s, secondAsset.ID, secondAsset.Revision, nil)
	raw := mustFile(t, s, s.RootID(), "fanout.capture", fakeHash("f1"), 1, "image/x-canon-cr2")
	detachEnrolledImage(t, s, raw)
	group := mustPromote(t, s, raw.ID, nil, PhotoRoleRAW, "")
	secondAsset = mustAssetOf(t, s, second.ID)
	secondFileID := secondAsset.Files[0].ID
	mustDetach(t, s, secondAsset.ID, secondAsset.Revision, secondFileID, PhotoDetachOptions{})
	group = mustAttach(t, s, group.ID, group.Revision, second.ID, PhotoRoleImage, nil)
	preference := "image"
	settings := mustSetPhotoSettings(t, s, 1, PhotoSettingsUpdate{Preference: &preference})
	assert.Equal(t, int64(2), settings.Revision)
	group = mustAsset(t, s, group.ID)
	assert.Equal(t, PhotoRoleImage, fileByID(group.Files, *group.DisplayFileID).Role)
	rawFileID := fileByRole(group.Files, PhotoRoleRAW).ID
	group = mustSetDisplay(t, s, group.ID, group.Revision, &rawFileID)
	settings = mustSetPhotoSettings(t, s, settings.Revision, PhotoSettingsUpdate{})
	assert.Equal(t, int64(3), settings.Revision)
	unchangedGroup := mustAsset(t, s, group.ID)
	assert.Equal(t, group.Revision, unchangedGroup.Revision)
	_, err := s.SetPhotoSettings(ctx, settings.Revision-1, PhotoSettingsUpdate{Preference: &preference})
	require.ErrorIs(t, err, ErrStaleRevision)
	assert.Contains(t, receiptOperations(photoReceiptRows(t, s, group.ID)), "settings_recompute")
	checkRetentionMetadata(t, s)
}

func TestPhotoNodeModesAndPurgeRepair(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "a.jpg", fakeHash("a1"), 1, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	mustTrash(t, s, image.ID, image.Revision)
	_, err := s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	asset = mustAsset(t, s, asset.ID)
	assert.Empty(t, asset.Files)
	assert.Nil(t, asset.DisplayFileID)
	assert.Equal(t, PhotoDisplayNone, asset.DisplaySource)
	raw := mustFile(t, s, s.RootID(), "purge.capture", fakeHash("purge-raw"), 1, "application/octet-stream")
	group := mustPromote(t, s, raw.ID, nil, PhotoRoleRAW, "")
	sidecar := mustFile(t, s, s.RootID(), "purge.xmp", fakeHash("purge-sidecar"), 1, "application/octet-stream")
	rawID := fileByRole(group.Files, PhotoRoleRAW).ID
	group = mustAttach(t, s, group.ID, group.Revision, sidecar.ID, PhotoRoleSidecar, &rawID)
	mustTrashAsset(t, s, group.ID, group.Revision)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	group = mustAsset(t, s, group.ID)
	assert.Empty(t, group.Files)
	assert.Nil(t, group.DisplayFileID)
	require.NoError(t, validatePhotoMetadataState(ctx, s.db, vaultrecord.CurrentStorageSchemaVersion, false))
}

func TestPhotoMetadataRoundTripAndInvalidReferences(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "a.jpg", fakeHash("a1"), 1, "image/jpeg")
	secondNode := mustFile(t, s, s.RootID(), "b.jpg", fakeHash("b1"), 1, "image/jpeg")
	var first bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &first))
	require.NoError(t, s.ValidateMetadata(ctx))
	assert.Contains(t, first.String(), `"type":"photo_asset"`)
	assert.Contains(t, first.String(), image.CurrentVersionID)
	target := newTestStore(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(first.Bytes())))
	var second bytes.Buffer
	require.NoError(t, target.ExportMetadata(ctx, &second))
	assert.Equal(t, first.String(), second.String())
	asset := mustAssetOf(t, s, image.ID)
	secondAsset := mustAssetOf(t, s, secondNode.ID)
	restored := mustAsset(t, target, asset.ID)
	assert.Equal(t, asset.ID, restored.ID)
	assert.Equal(t, asset.DisplayFileID, restored.DisplayFileID)
	invalidLines := strings.Split(first.String(), "\n")
	for index, line := range invalidLines {
		if strings.Contains(line, `"type":"photo_file"`) {
			invalidLines[index] = strings.Replace(line, `"role":"image"`, `"role":"sidecar"`, 1)
			break
		}
	}
	invalid := newTestStore(t)
	require.Error(t, invalid.ImportMetadata(ctx, strings.NewReader(strings.Join(invalidLines, "\n"))))

	crossAssetLines := strings.Split(first.String(), "\n")
	for index, line := range crossAssetLines {
		if strings.Contains(line, `"type":"photo_file"`) && strings.Contains(line, secondAsset.Files[0].ID) {
			crossAssetLines[index] = strings.Replace(line, `"`+secondAsset.ID+`"`, `"`+asset.ID+`"`, 1)
			break
		}
	}
	crossAsset := newTestStore(t)
	require.Error(t, crossAsset.ImportMetadata(ctx, strings.NewReader(strings.Join(crossAssetLines, "\n"))))
}

func TestPhotoMetadataRejectsUnattachedSidecar(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	raw := mustFile(t, s, s.RootID(), "restore.capture", fakeHash("bb01"), 1, "application/octet-stream")
	asset := mustPromote(t, s, raw.ID, nil, PhotoRoleRAW, "")
	sidecar := mustFile(t, s, s.RootID(), "restore.xmp", fakeHash("bb02"), 1, "application/octet-stream")
	rawFileID := fileByRole(asset.Files, PhotoRoleRAW).ID
	mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, PhotoRoleSidecar, &rawFileID)

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	lines := strings.Split(exported.String(), "\n")
	found := false
	for index, line := range lines {
		if strings.Contains(line, `"type":"photo_file"`) && strings.Contains(line, `"role":"sidecar"`) {
			lines[index] = strings.Replace(line,
				`"sidecar_of_file_id":"`+rawFileID+`"`,
				`"sidecar_of_file_id":null`, 1)
			found = true
			break
		}
	}
	require.True(t, found)
	invalid := newTestStore(t)
	require.Error(t, invalid.ImportMetadata(ctx, strings.NewReader(strings.Join(lines, "\n"))))
}

func TestPhotoMetadataRejectsRoleMediaAndAssetKindMismatch(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		update string
	}{
		{name: "role and media", update: `UPDATE photo_files SET role='video'`},
		{name: "asset kind", update: `UPDATE photo_assets SET kind='video'`},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestStore(t)
			mustFile(t, s, s.RootID(), "mismatch.jpg", fakeHash(test.name), 1, "image/jpeg")
			require.NoError(t, validatePhotoMetadataState(t.Context(), s.db, vaultrecord.CurrentStorageSchemaVersion, false))
			mustExec(t, s.db, test.update)
			require.ErrorIs(t, validatePhotoMetadataState(t.Context(), s.db, vaultrecord.CurrentStorageSchemaVersion, false), vaultrecord.ErrInvalidPhotoAsset)
		})
	}
}

func TestPhotoMetadataAcceptsReceiptIndependentRevisionOneState(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	raw := mustFile(t, s, s.RootID(), "migrated.raw", fakeHash("migrated-raw"), 1, "application/octet-stream")
	image := mustFile(t, s, s.RootID(), "migrated.jpg", fakeHash("migrated-image"), 1, "image/jpeg")
	imageAsset := mustAssetOf(t, s, image.ID)
	mustDetach(t, s, imageAsset.ID, imageAsset.Revision, imageAsset.Files[0].ID, PhotoDetachOptions{})
	asset := mustPromote(t, s, raw.ID, nil, PhotoRoleRAW, PhotoKindPhoto)
	asset = mustAttach(t, s, asset.ID, asset.Revision, image.ID, PhotoRoleImage, nil)
	imageFile := fileByRole(asset.Files, PhotoRoleImage)
	asset = mustSetDisplay(t, s, asset.ID, asset.Revision, &imageFile.ID)
	mustExec(t, s.db, `DELETE FROM photo_change_receipts`)
	mustExec(t, s.db, `UPDATE photo_assets SET revision=1 WHERE asset_id=?`, asset.ID)
	require.NoError(t, validatePhotoMetadataState(ctx, s.db, vaultrecord.CurrentStorageSchemaVersion, false))
}

func TestPhotoMetadataRejectsOrphanReceipts(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "orphan.jpg", fakeHash("0a0a"), 1, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	mustExclude(t, s, asset.ID, asset.Revision)
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	lines := strings.Split(exported.String(), "\n")
	for index, line := range lines {
		if strings.Contains(line, `"type":"photo_asset"`) {
			lines[index] = ""
		}
		if strings.Contains(line, `"type":"photo_file"`) {
			lines[index] = ""
		}
	}
	target := newTestStore(t)
	err := target.ImportMetadata(ctx, strings.NewReader(strings.Join(lines, "\n")))
	require.ErrorContains(t, err, "reference missing assets")

	preference := "image"
	mustSetPhotoSettings(t, s, 1, PhotoSettingsUpdate{Preference: &preference})
	exported.Reset()
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	lines = strings.Split(exported.String(), "\n")
	for index, line := range lines {
		if strings.Contains(line, `"type":"photo_library_settings"`) {
			lines[index] = ""
		}
	}
	settingsTarget := newTestStore(t)
	err = settingsTarget.ImportMetadata(ctx, strings.NewReader(strings.Join(lines, "\n")))
	require.ErrorContains(t, err, "reference missing assets or settings")
}

func TestPhotoExplicitVideoAdmitsGenericVideo(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	clip := mustFile(t, s, s.RootID(), "clip.mp4", fakeHash("0c11"), 1, "application/octet-stream")
	_, err := s.PhotoAssetForNode(ctx, clip.ID)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.PromotePhotoNode(ctx, clip.ID, nil, "", "")
	require.ErrorIs(t, err, ErrPhotoNodeNotEligible)
	asset := mustPromote(t, s, clip.ID, nil, PhotoRoleVideo, "")
	assert.Equal(t, PhotoKindVideo, asset.Kind)

	genericAudio := mustFile(t, s, s.RootID(), "song.mp3", fakeHash("0c12"), 1, "application/octet-stream")
	_, err = s.PromotePhotoNode(ctx, genericAudio.ID, nil, PhotoRoleVideo, PhotoKindVideo)
	require.ErrorIs(t, err, ErrPhotoNodeNotEligible)
	typedAudio := mustFile(t, s, s.RootID(), "track.mp4", fakeHash("0c13"), 1, "audio/mp4")
	_, err = s.PromotePhotoNode(ctx, typedAudio.ID, nil, PhotoRoleVideo, PhotoKindVideo)
	require.ErrorIs(t, err, ErrPhotoNodeNotEligible)
}

func TestPhotoMutationsRequireRevision(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "a.jpg", fakeHash("a1"), 1, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	_, err := s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision+1, true)
	require.ErrorIs(t, err, ErrStaleRevision)
	_, err = s.SetPhotoAssetExcluded(ctx, "00000000-0000-4000-8000-000000000001", 0, true)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestPhotoSidecarTargetsAndNoDisplayableMember(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	raw := mustFile(t, s, s.RootID(), "a.cr2", fakeHash("a1"), 1, "application/octet-stream")
	asset := mustPromote(t, s, raw.ID, nil, PhotoRoleRAW, "")
	sidecar := mustFile(t, s, s.RootID(), "a.xmp", fakeHash("b2"), 1, "application/octet-stream")
	rawFileID := fileByRole(asset.Files, PhotoRoleRAW).ID
	asset = mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, PhotoRoleSidecar, &rawFileID)
	rawFile := fileByRole(asset.Files, PhotoRoleRAW)
	_, err := s.DetachPhotoFile(ctx, asset.ID, asset.Revision, rawFile.ID, PhotoDetachOptions{})
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	asset = mustDetach(t, s, asset.ID, asset.Revision, rawFile.ID, PhotoDetachOptions{ClearDependentSidecars: true})
	assert.Equal(t, PhotoDisplayNone, asset.DisplaySource)
	assert.Nil(t, asset.DisplayFileID)
}

func TestPhotoExcludePromotePreservesIdentityAndReceipt(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "a.jpg", fakeHash("a1"), 1, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	beforeID := asset.ID
	updated := mustExclude(t, s, asset.ID, asset.Revision)
	assert.Equal(t, beforeID, updated.ID)
	_, err := s.PromotePhotoNode(ctx, image.ID, nil, "", "")
	require.ErrorIs(t, err, ErrStaleRevision)
	assert.NotEmpty(t, photoReceiptRows(t, s, asset.ID))
	promoted := mustPromote(t, s, image.ID, &updated.Revision, "", "")
	assert.Equal(t, beforeID, promoted.ID)
	assert.Nil(t, promoted.ExcludedAt)
	again := mustPromote(t, s, image.ID, &promoted.Revision, "", "")
	assert.Equal(t, promoted.Revision, again.Revision)
	_, err = s.PromotePhotoNode(ctx, image.ID, nil, "", "")
	require.ErrorIs(t, err, ErrStaleRevision)
	stale := promoted.Revision - 1
	_, err = s.PromotePhotoNode(ctx, image.ID, &stale, "", "")
	require.ErrorIs(t, err, ErrStaleRevision)
}

func TestPhotoPromoteExistingAssetChecksLiveNode(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "trashed-existing.jpg", fakeHash("cc01"), 1, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	excluded := mustExclude(t, s, asset.ID, asset.Revision)
	mustTrash(t, s, image.ID, image.Revision)
	_, err := s.PromotePhotoNode(ctx, image.ID, &excluded.Revision, "", "")
	require.ErrorIs(t, err, ErrPhotoNodeNotEligible)
	unchanged := mustAsset(t, s, asset.ID)
	assert.Equal(t, excluded.Revision, unchanged.Revision)
	assert.NotNil(t, unchanged.ExcludedAt)
}

func TestPhotoPromoteUnownedNodeRejectsRevisionPrecondition(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	raw := mustFile(t, s, s.RootID(), "unowned.cr2", fakeHash("unowned"), 1, "application/octet-stream")

	expectedRevision := int64(1)
	_, err := s.PromotePhotoNode(ctx, raw.ID, &expectedRevision, PhotoRoleRAW, "")
	require.ErrorIs(t, err, ErrStaleRevision)
	_, err = s.PhotoAssetForNode(ctx, raw.ID)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestPhotoVersionTransitionsKeepIdentity(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "a.jpg", fakeHash("a1"), 1, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	originalVersionID := image.CurrentVersionID
	updated, replacementVersion := mustReplace(t, s, image.ID, image.Revision, fakeHash("b2"), 1, "application/pdf")
	require.NoError(t, validatePhotoMetadataState(ctx, s.db, vaultrecord.CurrentStorageSchemaVersion, false))
	assetAfter := mustAssetOf(t, s, image.ID)
	assert.Equal(t, asset.ID, assetAfter.ID)
	assert.Equal(t, asset.Revision, assetAfter.Revision)
	assert.Equal(t, updated.ID, image.ID)
	promoted := mustPromote(t, s, image.ID, &assetAfter.Revision, PhotoRoleImage, PhotoKindPhoto)
	assert.Equal(t, assetAfter.Revision, promoted.Revision)
	reverted, _, source, err := s.RevertContent(ctx, image.ID, updated.Revision, originalVersionID)
	require.NoError(t, err)
	assert.Equal(t, originalVersionID, source.ID)
	assert.Equal(t, image.ID, reverted.ID)
	assetAfterRevert := mustAssetOf(t, s, image.ID)
	assert.Equal(t, asset.ID, assetAfterRevert.ID)
	mustPrune(t, s, image.ID, reverted.Revision,
		VersionPruneSelector{VersionIDs: []string{replacementVersion.ID}})
	assetAfterPrune := mustAssetOf(t, s, image.ID)
	assert.Equal(t, asset.ID, assetAfterPrune.ID)
}

func TestPhotoVersionPrunePreservesChangedMediaMembership(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "pruned.jpg", fakeHash("prune-media-a"), 1, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	updated, _ := mustReplace(t, s, image.ID, image.Revision, fakeHash("prune-media-b"), 1, "application/pdf")
	mustPrune(t, s, image.ID, updated.Revision,
		VersionPruneSelector{VersionIDs: []string{image.CurrentVersionID}})
	require.NoError(t, validatePhotoMetadataState(ctx, s.db, vaultrecord.CurrentStorageSchemaVersion, false))
	retained := mustAssetOf(t, s, image.ID)
	assert.Equal(t, asset.ID, retained.ID)
	assert.Equal(t, PhotoRoleImage, retained.Files[0].Role)
}

func TestPhotoRenamePreservesAdmissionClassification(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "generic.jpg", fakeHash("c001"), 1, "application/octet-stream")

	mustMove(t, s, image.ID, s.RootID(), "generic.bin", image.Revision)
	restored := restoredFromExport(t, s)
	require.NoError(t, restored.ExportMetadata(ctx, &bytes.Buffer{}))
}

func TestPhotoPolicy(t *testing.T) {
	t.Parallel()
	require.ErrorIs(t, validatePhotoAssetPointers(PhotoAsset{ID: "x", Kind: PhotoKindPhoto, Revision: 1, DisplayFileID: new("missing")}, nil), vaultrecord.ErrInvalidPhotoAsset)
	assert.False(t, photoRoleValid("primary"))
	assert.True(t, photoPreferenceValid(new("image")))
	assert.False(t, photoPreferenceValid(new("video")))
}

func TestPhotoExplicitRawAdmissionAndTargetBoundaries(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	raw := mustFile(t, s, s.RootID(), "vendor.capture", fakeHash("raw"), 1, "application/octet-stream")
	asset, err := s.CreatePhotoAsset(ctx, raw.ID, PhotoRoleRAW, "")
	require.NoError(t, err)
	assert.Equal(t, PhotoRoleRAW, asset.Files[0].Role)
	_, err = s.PromotePhotoNode(ctx, raw.ID, &asset.Revision, "", PhotoKindVideo)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)

	image := mustFile(t, s, s.RootID(), "target.jpeg", fakeHash("jpeg"), 1, "image/jpeg")
	imageAsset := mustAssetOf(t, s, image.ID)
	_, err = s.PromotePhotoNode(ctx, image.ID, &imageAsset.Revision, PhotoRoleRAW, "")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	video := mustFile(t, s, s.RootID(), "target.mp4", fakeHash("video"), 1, "video/mp4")
	videoAsset := mustAssetOf(t, s, video.ID)
	_, err = s.PromotePhotoNode(ctx, video.ID, &videoAsset.Revision, PhotoRoleRAW, "")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)

	sidecar := mustFile(t, s, s.RootID(), "target.xmp", fakeHash("sidecar"), 1, "application/octet-stream")
	imageAsset = mustAssetOf(t, s, image.ID)
	_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecar.ID, PhotoRoleSidecar, &imageAsset.Files[0].ID)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	videoAsset = mustAssetOf(t, s, video.ID)
	_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecar.ID, PhotoRoleSidecar, &videoAsset.Files[0].ID)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
}

func TestPhotoCameraRawMIMEsAllowExplicitRaw(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)

	mediaTypes := []string{
		"image/x-sony-arw",
		"image/x-fuji-raf",
		"image/x-adobe-dng",
		"image/x-canon-cr2",
		"image/x-nikon-nef",
	}
	for index, mediaType := range mediaTypes {
		t.Run(mediaType, func(t *testing.T) {
			node := mustFile(t, s, s.RootID(), "camera-"+strconv.Itoa(index)+".raw", fakeHash("ca"+strconv.Itoa(index)), 1, mediaType)
			automatic := mustAssetOf(t, s, node.ID)
			require.Equal(t, PhotoRoleImage, automatic.Files[0].Role)
			mustDetach(t, s, automatic.ID, automatic.Revision, automatic.Files[0].ID, PhotoDetachOptions{})
			explicit := mustPromote(t, s, node.ID, nil, PhotoRoleRAW, "")
			assert.Equal(t, PhotoRoleRAW, explicit.Files[0].Role)
		})
	}
}

func TestPhotoAttachRequiresExplicitRawForNonqualifyingNodes(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	raw := mustFile(t, s, s.RootID(), "attach.capture", fakeHash("aa01"), 1, "application/octet-stream")
	asset, err := s.CreatePhotoAsset(ctx, raw.ID, PhotoRoleRAW, "")
	require.NoError(t, err)
	textNode := mustFile(t, s, s.RootID(), "attach.txt", fakeHash("aa02"), 1, "text/plain")
	audioNode := mustFile(t, s, s.RootID(), "attach.mp3", fakeHash("aa03"), 1, "audio/mpeg")
	_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, textNode.ID, "", nil)
	require.ErrorIs(t, err, ErrPhotoNodeNotEligible)
	_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, audioNode.ID, "", nil)
	require.ErrorIs(t, err, ErrPhotoNodeNotEligible)
	asset = mustAttach(t, s, asset.ID, asset.Revision, textNode.ID, PhotoRoleRAW, nil)
	mustAttach(t, s, asset.ID, asset.Revision, audioNode.ID, PhotoRoleRAW, nil)
}

func TestPhotoNodeModesRefuseDirectoryAndTrashedPromotion(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	directory, _, err := s.MkdirPath(ctx, "/photos")
	require.NoError(t, err)
	_, err = s.PromotePhotoNode(ctx, directory.ID, nil, PhotoRoleRAW, "")
	require.ErrorIs(t, err, ErrPhotoNodeNotEligible)

	file := mustFile(t, s, s.RootID(), "trashed.capture", fakeHash("trash"), 1, "application/octet-stream")
	mustTrash(t, s, file.ID, file.Revision)
	_, err = s.PromotePhotoNode(ctx, file.ID, nil, PhotoRoleRAW, "")
	require.ErrorIs(t, err, ErrPhotoNodeNotEligible)
}

func TestPhotoEnrollmentSkipsEmailChildAndKeepsProcessedSource(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	const raw = "Content-Type: multipart/mixed; boundary=photos\r\n\r\n--photos\r\nContent-Type: image/jpeg\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=child.jpg\r\n\r\nAAECAw==\r\n--photos--\r\n"
	f := newEmailSourceFixture(t, s, "source.eml", raw)
	view, err := s.PublishEmailGeneration(ctx, f.publication)
	require.NoError(t, err)
	receipt, err := s.PublishEmailDocuments(ctx, attachmentRequest(t, s, view, "photo-child"))
	require.NoError(t, err)
	require.Len(t, receipt.Relations, 1)
	child := receipt.Relations[0].Child
	require.NotNil(t, child)
	_, err = s.PhotoAssetForNode(ctx, child.NodeID)
	require.ErrorIs(t, err, ErrNotFound)
	promoted := mustPromote(t, s, child.NodeID, nil, "", "")
	assert.Equal(t, child.NodeID, promoted.Files[0].NodeID)

	image := mustFile(t, s, s.RootID(), "embedded:source.jpg", fakeHash("a1"), 1, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	assert.Equal(t, image.ID, asset.Files[0].NodeID)
	processed := mustFile(t, s, s.RootID(), "ocr-source.jpg", catalogSourceHash, 20, "image/jpeg")
	require.NoError(t, s.withStorageTx(ctx, func(tx *sql.Tx) error {
		for hash, contents := range catalogBlobContents {
			if err := s.EnsureBlobTx(t.Context(), tx, hash, int64(len(contents))); err != nil {
				return err
			}
		}
		return nil
	}))
	profile := catalogProcessingProfile(t, false)
	build := catalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	require.NoError(t, publishAttachmentForTest(t, s, RenditionAttachmentRecord{
		ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: processed.CurrentVersionID,
		BuildID: build.ID, Profile: profile, AttachedAt: nowRFC3339(),
	}))
	mustAssetOf(t, s, processed.ID)
	assert.NoError(t, s.ValidateMetadata(ctx))
}

func TestPhotoAuditModePreservesCreationAndGraph(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	image := mustFile(t, s, s.RootID(), "before-audit.jpg", fakeHash("a1"), 1, "image/jpeg")
	asset := mustAssetOf(t, s, image.ID)
	seedInitialAuditAuthority(t, s, s.RootID())

	_, err := s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
	require.ErrorIs(t, err, ErrAuditMutationUnsupported)
	after := mustFile(t, s, s.RootID(), "after-audit.jpg", fakeHash("b2"), 1, "image/jpeg")
	_, err = s.PhotoAssetForNode(ctx, after.ID)
	require.ErrorIs(t, err, ErrNotFound)
	unchanged := mustAsset(t, s, asset.ID)
	assert.Equal(t, asset.ID, unchanged.ID)
	assert.Equal(t, asset.Revision, unchanged.Revision)
	require.NoError(t, s.ValidateMetadata(ctx))
}

func fileByID(files []PhotoFile, id string) PhotoFile {
	for _, file := range files {
		if file.ID == id {
			return file
		}
	}
	return PhotoFile{}
}

func fileByRole(files []PhotoFile, role string) PhotoFile {
	for _, file := range files {
		if file.Role == role {
			return file
		}
	}
	return PhotoFile{}
}

type photoReceiptRow struct {
	Operation string
	AfterJSON string
}

func photoReceiptRows(t *testing.T, s *Store, assetID string) []photoReceiptRow {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(),
		`SELECT operation, after_json FROM photo_change_receipts WHERE asset_id=$1 ORDER BY created_at`, assetID)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var receipts []photoReceiptRow
	for rows.Next() {
		var receipt photoReceiptRow
		require.NoError(t, rows.Scan(&receipt.Operation, &receipt.AfterJSON))
		receipts = append(receipts, receipt)
	}
	require.NoError(t, rows.Err())
	return receipts
}

func receiptOperations(receipts []photoReceiptRow) []string {
	operations := make([]string, 0, len(receipts))
	for _, receipt := range receipts {
		operations = append(operations, receipt.Operation)
	}
	return operations
}

func TestPhotoMetadataSourceProvenanceRoundTrip(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	ingestRun := mustIngestRun(t, s, "photo-import", t.TempDir())
	camera := filepath.Join(t.TempDir(), "camera")
	jpeg := mustIngestGroup(t, s, ingestRun, photoImportTestGroup(
		photoImportTestMember(filepath.Join(camera, "IMG.JPG"), PhotoRoleImage, fakeHash("a1"), "image/jpeg")))
	paired := mustIngestGroup(t, s, ingestRun, photoImportTestGroup(
		photoImportTestMember(filepath.Join(camera, "IMG.ARW"), PhotoRoleRAW, fakeHash("b2"), "image/x-sony-arw"),
		photoImportTestMember(filepath.Join(camera, "IMG.JPG"), PhotoRoleImage, fakeHash("a1"), "image/jpeg"),
		photoImportTestMember(filepath.Join(camera, "IMG.ARW.XMP"), PhotoRoleSidecar, browseHash("xmp"), "application/rdf+xml")))
	assert.Equal(t, jpeg.Asset.ID, paired.Asset.ID)
	laterRun := mustIngestRun(t, s, "photo-import", "renamed duplicate")
	mustIngestGroup(t, s, laterRun, photoImportTestGroup(
		photoImportTestMember(filepath.Join(camera, "AAA.ARW"), PhotoRoleRAW, fakeHash("b2"), "image/x-sony-arw")))
	raw := fileByRole(paired.Asset.Files, PhotoRoleRAW)
	asset := paired.Asset
	imageFileID := fileByRole(asset.Files, PhotoRoleImage).ID
	sidecar := mustIngestExact(t, s, ingestRun, s.RootID(), "two.xmp", browseHash("two.xmp"), 1, "application/rdf+xml", filepath.Join(camera, "two.xmp"), "")
	asset = mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, PhotoRoleSidecar, &imageFileID)
	otherSidecar := mustIngestExact(t, s, ingestRun, s.RootID(), "three.xmp", browseHash("three.xmp"), 1, "application/rdf+xml", filepath.Join(camera, "three.xmp"), "")
	asset = mustAttach(t, s, asset.ID, asset.Revision, otherSidecar.ID, PhotoRoleSidecar, &imageFileID)
	var first bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &first))
	t.Run("source provenance", func(t *testing.T) {
		sources := make(map[string]string)
		for _, file := range asset.Files {
			var selectedSource string
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT source_provenance_identity FROM photo_files WHERE file_id=?`, file.ID).Scan(&selectedSource))
			sources[file.ID] = selectedSource
		}
		rawSource := sources[raw.ID]
		var recordedPath string
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT original_path FROM provenance WHERE identity=?`, rawSource).Scan(&recordedPath))
		require.Equal(t, filepath.Join(camera, "IMG.ARW"), recordedPath)
		var alternateSource string
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT identity FROM provenance WHERE node_id=? AND original_path LIKE '%AAA.ARW'`, raw.NodeID).Scan(&alternateSource))
		require.NotEqual(t, rawSource, alternateSource)
		for _, variant := range []string{"alternate source", "missing source_provenance_identity", "another node"} {
			t.Run(variant, func(t *testing.T) {
				expectedSource := rawSource
				if variant == "alternate source" {
					expectedSource = alternateSource
				}
				lines := bytes.Split(first.Bytes(), []byte{'\n'})
				for i, line := range lines {
					if !bytes.Contains(line, []byte(`"type":"photo_file"`)) {
						continue
					}
					var file metadataPhotoFile
					require.NoError(t, json.Unmarshal(line, &file))
					if variant == "missing source_provenance_identity" {
						file.SourceProvenanceIdentity = nil
					} else if variant == "alternate source" && file.FileID == raw.ID {
						file.SourceProvenanceIdentity = &alternateSource
					} else if variant == "another node" && file.Role == PhotoRoleImage {
						file.SourceProvenanceIdentity = &rawSource
					}
					var err error
					lines[i], err = json.Marshal(file)
					require.NoError(t, err)
				}
				restored := newTestStore(t)
				err := restored.ImportMetadata(ctx, bytes.NewReader(bytes.Join(lines, []byte{'\n'})))
				if variant == "another node" {
					require.ErrorContains(t, err, "invalid photo source provenance reference")
					return
				}
				require.NoError(t, err)
				if variant == "alternate source" {
					var reexported bytes.Buffer
					require.NoError(t, restored.ExportMetadata(ctx, &reexported))
					var exportedRAW *metadataPhotoFile
					for line := range bytes.SplitSeq(reexported.Bytes(), []byte{'\n'}) {
						if !bytes.Contains(line, []byte(`"type":"photo_file"`)) {
							continue
						}
						var file metadataPhotoFile
						require.NoError(t, json.Unmarshal(line, &file))
						if file.FileID == raw.ID {
							exportedRAW = &file
							break
						}
					}
					require.NotNil(t, exportedRAW)
					require.Equal(t, &alternateSource, exportedRAW.SourceProvenanceIdentity)
				}
				for _, file := range asset.Files {
					if variant != "missing source_provenance_identity" && file.ID != raw.ID {
						continue
					}
					want := expectedSource
					if variant == "missing source_provenance_identity" {
						want = sources[file.ID]
					}
					var storedSource string
					require.NoError(t, restored.db.QueryRowContext(ctx, `SELECT source_provenance_identity FROM photo_files WHERE file_id=?`, file.ID).Scan(&storedSource))
					require.Equal(t, want, storedSource, "%s: %s", variant, file.ID)
				}
			})
		}
	})
}

func TestPhotoPreviewDisplayReopen(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			open := photoBackendOpener(t, backend, OpenOptions{DeferBackgroundMaintenance: true})
			s, err := open()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			asset := importDisplayPhoto(t, s, "auto", ".CR3", ".jpg")
			partial := importDisplayPhoto(t, s, "partial", ".CR3", ".jpg")
			jpeg := fileByRole(partial.Files, PhotoRoleImage)
			trashed := mustTrash(t, s, jpeg.NodeID, UnconditionalRev)
			live := mustAsset(t, s, partial.ID)
			mustTrash(t, s, fileByRole(asset.Files, PhotoRoleRAW).NodeID, UnconditionalRev)
			picked := importDisplayPhoto(t, s, "picked", ".CR3", ".jpg")
			raw := fileByRole(picked.Files, PhotoRoleRAW)
			picked = mustSetDisplay(t, s, picked.ID, picked.Revision, &raw.ID)
			images := importDisplayPhoto(t, s, "image", ".heic")
			other := importDisplayPhoto(t, s, "other", ".jpg")
			mustDetach(t, s, other.ID, other.Revision, other.Files[0].ID, PhotoDetachOptions{})
			mustAttach(t, s, images.ID, images.Revision, other.Files[0].NodeID, PhotoRoleImage, nil)
			arw := importDisplayPhoto(t, s, "arw", ".ARW", ".jpg")
			mustTrash(t, s, fileByRole(arw.Files, PhotoRoleRAW).NodeID, UnconditionalRev)
			arwAfterTrash := mustAsset(t, s, arw.ID)
			_, err = s.writeDB.ExecContext(ctx, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, fileByRole(arw.Files, PhotoRoleRAW).ID, arw.ID)
			require.NoError(t, err)
			_, err = s.writeDB.ExecContext(ctx, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, images.Files[0].ID, images.ID)
			require.NoError(t, err)
			_, err = s.writeDB.ExecContext(ctx, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, fileByRole(asset.Files, PhotoRoleRAW).ID, asset.ID)
			require.NoError(t, err)
			closeAsOlderVault(t, s)
			reopened, err := open()
			require.NoError(t, err)
			s = reopened
			require.Equal(t, other.Files[0].ID, *mustAsset(t, s, images.ID).DisplayFileID)
			require.Equal(t, live.DisplayFileID, mustAsset(t, s, partial.ID).DisplayFileID)
			repairedARW := mustAsset(t, s, arw.ID)
			require.Equal(t, arwAfterTrash.Revision, repairedARW.Revision)
			require.Equal(t, fileByRole(arw.Files, PhotoRoleImage).ID, *repairedARW.DisplayFileID)
			require.NoError(t, validatePhotoAssetGraph(ctx, s.db, arw.ID))
			_, _, err = s.Restore(ctx, trashed.ID, trashed.Revision)
			require.NoError(t, err)
			restored := mustAsset(t, s, partial.ID)
			require.Equal(t, live.Revision+1, restored.Revision)
			require.Equal(t, jpeg.ID, *restored.DisplayFileID)
			require.NoError(t, validatePhotoAssetGraph(ctx, s.db, partial.ID))
			got := mustAsset(t, s, asset.ID)
			require.Equal(t, asset.Revision, got.Revision)
			require.Equal(t, fileByRole(asset.Files, PhotoRoleImage).ID, *got.DisplayFileID)
			require.Equal(t, raw.ID, *mustAsset(t, s, picked.ID).DisplayFileID)
		})
	}
}

// Repairing display pointers reads every multi-file photo, so only the first
// open after an upgrade may do it.
func TestPhotoPreviewDisplayRepairsOnce(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			open := photoBackendOpener(t, backend, OpenOptions{})
			s, err := open()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			asset := importDisplayPhoto(t, s, "pair", ".CR3", ".jpg")
			raw := fileByRole(asset.Files, PhotoRoleRAW)
			pointAtRAW := func() {
				mustExec(t, s.writeDB, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, raw.ID, asset.ID)
			}
			pointAtRAW()
			closeAsOlderVault(t, s)
			reopened, err := open()
			require.NoError(t, err)
			s = reopened
			require.Equal(t, asset.DisplayFileID, mustAsset(t, s, asset.ID).DisplayFileID)

			pointAtRAW()
			require.NoError(t, s.Close())
			reopened, err = open()
			require.NoError(t, err)
			s = reopened
			var display string
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT display_file_id FROM photo_assets WHERE asset_id=$1`, asset.ID).Scan(&display))
			require.Equal(t, raw.ID, display, "a repaired vault must not be rescanned")
		})
	}
}

// photoBackendOpener returns a function that reopens one vault on the backend.
func photoBackendOpener(t *testing.T, backend string, opts OpenOptions) func() (*Store, error) {
	t.Helper()
	dir := t.TempDir()
	if backend == "postgres" {
		_, cfg, login := pgstoretest.NewDatabase(t)
		return func() (*Store, error) { return OpenPostgres(t.Context(), login, cfg, dir) }
	}
	return func() (*Store, error) {
		return OpenWithOptions(t.Context(), filepath.Join(dir, "docbank.db"), opts)
	}
}

// closeAsOlderVault closes s as a vault last written by an earlier release.
func closeAsOlderVault(t *testing.T, s *Store) {
	t.Helper()
	mustExec(t, s.writeDB, `INSERT INTO photo_technical_metadata_state(singleton,projection_recipe)
		VALUES(1,'photo-technical/v3') ON CONFLICT(singleton) DO UPDATE SET projection_recipe=excluded.projection_recipe`)
	require.NoError(t, s.Close())
}

func TestPhotoPreviewDisplayTrash(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	for _, ext := range []string{".ARW", ".CR3"} {
		asset := importDisplayPhoto(t, s, ext[1:], ext, ".jpg")
		raw := fileByRole(asset.Files, PhotoRoleRAW)
		jpeg := fileByRole(asset.Files, PhotoRoleImage)
		if ext == ".CR3" {
			mustTrash(t, s, jpeg.NodeID, UnconditionalRev)
			live := mustAsset(t, s, asset.ID)
			require.Equal(t, asset.Revision+1, live.Revision)
			require.Equal(t, raw.ID, *live.DisplayFileID)
			require.NoError(t, validatePhotoAssetGraph(ctx, s.db, asset.ID))
			mustTrash(t, s, raw.NodeID, UnconditionalRev)
			require.Equal(t, asset.DisplayFileID, mustAsset(t, s, asset.ID).DisplayFileID)
			require.NoError(t, validatePhotoAssetGraph(ctx, s.db, asset.ID))
			continue
		}
		trashedRaw := mustTrash(t, s, raw.NodeID, UnconditionalRev)
		after := mustAsset(t, s, asset.ID)
		require.Equal(t, asset.Revision+1, after.Revision)
		require.Equal(t, jpeg.ID, *after.DisplayFileID)
		require.NoError(t, validatePhotoAssetGraph(ctx, s.db, asset.ID))
		page := browsePhotoPage(t, s, `{}`)
		require.Len(t, page.Items, 1)
		require.Equal(t, asset.ID, page.Items[0].AssetID)
		require.Equal(t, jpeg.ID, page.Items[0].DisplayFileID)
		_, _, err := s.Restore(ctx, trashedRaw.ID, trashedRaw.Revision)
		require.NoError(t, err)
		restored := mustAsset(t, s, asset.ID)
		require.Equal(t, after.Revision+1, restored.Revision)
		require.Equal(t, raw.ID, *restored.DisplayFileID)
		require.NoError(t, validatePhotoAssetGraph(ctx, s.db, asset.ID))
	}
}

func TestPhotoPreviewDisplayTrashedChoice(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			open := photoBackendOpener(t, backend, OpenOptions{})
			s, err := open()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			asset := importDisplayPhoto(t, s, "choice", ".heic", ".jpg")
			heic := asset.Files[slices.IndexFunc(asset.Files, func(f PhotoFile) bool {
				return f.ID != *asset.DisplayFileID
			})]
			jpeg := asset.Files[slices.IndexFunc(asset.Files, func(f PhotoFile) bool { return f.ID != heic.ID })]
			asset = mustSetDisplay(t, s, asset.ID, asset.Revision, &heic.ID)

			trashed := mustTrash(t, s, heic.NodeID, UnconditionalRev)
			shown := mustAsset(t, s, asset.ID)
			require.Equal(t, jpeg.ID, *shown.DisplayFileID)
			require.Equal(t, heic.ID, *shown.DisplayOverrideFileID)
			page := browsePhotoPage(t, s, `{}`)
			require.Len(t, page.Items, 1)
			require.Equal(t, jpeg.ID, page.Items[0].DisplayFileID)

			// An earlier release kept the trashed choice as the stored display.
			mustExec(t, s.writeDB, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, heic.ID, asset.ID)
			closeAsOlderVault(t, s)
			s, err = open()
			require.NoError(t, err)
			require.Equal(t, jpeg.ID, *mustAsset(t, s, asset.ID).DisplayFileID)

			_, _, err = s.Restore(ctx, trashed.ID, trashed.Revision)
			require.NoError(t, err)
			require.Equal(t, heic.ID, *mustAsset(t, s, asset.ID).DisplayFileID)

			// A trashed clip gives way to the other one, and returns.
			first := mustFile(t, s, s.RootID(), "first.mp4", fakeHash("first clip"), 10, "video/mp4")
			second := mustFile(t, s, s.RootID(), "second.mp4", fakeHash("second clip"), 11, "application/octet-stream")
			clips, err := s.PhotoAssetForNode(ctx, first.ID)
			require.NoError(t, err)
			clips, err = s.AttachPhotoFile(ctx, clips.ID, clips.Revision, second.ID, PhotoRoleVideo, nil)
			require.NoError(t, err)
			clip := fileByID(clips.Files, *clips.DisplayFileID)
			trashed = mustTrash(t, s, clip.NodeID, UnconditionalRev)
			require.NotEqual(t, clip.ID, *mustAsset(t, s, clips.ID).DisplayFileID)
			require.Len(t, browsePhotoPage(t, s, `{}`).Items, 2)
			_, _, err = s.Restore(ctx, trashed.ID, trashed.Revision)
			require.NoError(t, err)
			require.Equal(t, clip.ID, *mustAsset(t, s, clips.ID).DisplayFileID)
		})
	}
}

func TestPhotoPreviewDisplayRestore(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	asset := importDisplayPhoto(t, s, "capture", ".CR3", ".jpg")
	var data bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &data))
	raw := fileByRole(asset.Files, PhotoRoleRAW)
	old := strings.Replace(data.String(), `"display_file_id":"`+*asset.DisplayFileID+`"`, `"display_file_id":"`+raw.ID+`"`, 1)
	require.NotEqual(t, data.String(), old)
	target := newTestStore(t)
	require.NoError(t, target.ImportMetadata(t.Context(), strings.NewReader(old)))
	require.Equal(t, asset.DisplayFileID, mustAsset(t, target, asset.ID).DisplayFileID)
}

func TestPhotoPreviewDisplayVersion(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	asset := importDisplayPhoto(t, s, "capture", ".ARW", ".jpg")
	raw := fileByRole(asset.Files, PhotoRoleRAW)
	n, err := s.NodeByID(t.Context(), raw.NodeID)
	require.NoError(t, err)
	mustReplace(t, s, n.ID, n.Revision, fakeHash("cr3"), 4, "image/x-canon-cr3")
	changed := mustAsset(t, s, asset.ID)
	require.Equal(t, asset.Revision+1, changed.Revision)
	require.Equal(t, fileByRole(asset.Files, PhotoRoleImage).ID, *changed.DisplayFileID)
	revertTo(t, s, n.ID, n.CurrentVersionID)
	reverted := mustAsset(t, s, asset.ID)
	require.Equal(t, changed.Revision+1, reverted.Revision)
	require.Equal(t, raw.ID, *reverted.DisplayFileID)
}
