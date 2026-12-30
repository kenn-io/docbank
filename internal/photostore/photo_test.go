package photostore_test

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
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestClassifyPhotoMediaMatrix(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, mime, filename, kind string
		qualifies                  bool
	}{
		{name: "jpeg", mime: "image/jpeg", filename: "a.jpg", kind: photostore.PhotoKindPhoto, qualifies: true},
		{name: "video", mime: "video/mp4", filename: "a.mp4", kind: photostore.PhotoKindVideo, qualifies: true},
		{name: "audio", mime: "audio/mpeg", filename: "a.mp3", qualifies: false},
		{name: "generic raw", mime: "application/octet-stream", filename: "a.cr2", qualifies: false},
		{name: "generic text", mime: "application/octet-stream", filename: "a.txt", qualifies: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, qualifies, kind := photostore.ClassifyPhotoMedia(test.mime, test.filename)
			assert.Equal(t, test.qualifies, qualifies)
			if test.kind != "" {
				assert.Equal(t, test.kind, kind)
			}
		})
	}
}

func TestPhotoEnrollmentClassifiesCreatedNodes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "image.jpg", storetest.FakeHash("a1"), 4, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	assert.Equal(t, int64(1), asset.Revision)
	assert.Equal(t, photostore.PhotoRoleImage, asset.Files[0].Role)

	video := storetest.MustFile(t, s, s.RootID(), "video.mp4", storetest.FakeHash("b2"), 4, "video/mp4")
	storetest.MustAssetOf(t, s, video.ID)
	audio := storetest.MustFile(t, s, s.RootID(), "audio.mp3", storetest.FakeHash("c3"), 4, "audio/mpeg")
	_, err := s.PhotoAssetForNode(ctx, audio.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	raw := storetest.MustFile(t, s, s.RootID(), "capture.cr2", storetest.FakeHash("d4"), 4, "application/octet-stream")
	_, err = s.PhotoAssetForNode(ctx, raw.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPhotoAssetGroupsRawJPEGSidecar(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	raw := storetest.MustFile(t, s, s.RootID(), "capture.cr2", storetest.FakeHash("a1"), 4, "application/octet-stream")
	jpeg := storetest.MustFile(t, s, s.RootID(), "capture.jpg", storetest.FakeHash("b2"), 4, "image/jpeg")
	sidecar := storetest.MustFile(t, s, s.RootID(), "capture.xmp", storetest.FakeHash("c3"), 4, "application/octet-stream")
	jpegAsset := storetest.MustAssetOf(t, s, jpeg.ID)
	storetest.MustDetach(t, s, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	asset := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	rawFile := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &rawFile.ID)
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
	asset = storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &rawFile.ID)
	assert.Equal(t, rawFile.ID, *asset.DisplayFileID)
}

func TestPhotoDisplayPrecedenceAndDetachFallback(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	asset := storetest.AuthoredPair(t, s)
	assert.Equal(t, photostore.PhotoDisplayDefault, asset.DisplaySource)
	assert.Equal(t, photostore.PhotoRoleRAW, storetest.FileByID(asset.Files, *asset.DisplayFileID).Role)
	preference := "image"
	settings := mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: &preference})
	assert.Equal(t, int64(2), settings.Revision)
	asset = storetest.MustAsset(t, s, asset.ID)
	assert.Equal(t, photostore.PhotoDisplayVault, asset.DisplaySource)
	assert.Equal(t, photostore.PhotoRoleImage, storetest.FileByID(asset.Files, *asset.DisplayFileID).Role)
	asset = storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &asset.Files[0].ID)
	asset = storetest.MustDetach(t, s, asset.ID, asset.Revision, *asset.DisplayFileID, photostore.PhotoDetachOptions{})
	assert.NotNil(t, asset.DisplayFileID)
}

func checkPhotoSettingsRecomputeInheritedAssets(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	first := storetest.MustFile(t, s, s.RootID(), "a.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	second := storetest.MustFile(t, s, s.RootID(), "b.jpg", storetest.FakeHash("b2"), 1, "image/jpeg")
	firstAsset := storetest.MustAssetOf(t, s, first.ID)
	mustExclude(t, s, firstAsset.ID, firstAsset.Revision)
	secondAsset := storetest.MustAssetOf(t, s, second.ID)
	storetest.MustSetDisplay(t, s, secondAsset.ID, secondAsset.Revision, nil)
	raw := storetest.MustFile(t, s, s.RootID(), "fanout.capture", storetest.FakeHash("f1"), 1, "image/x-canon-cr2")
	storetest.DetachEnrolledImage(t, s, raw)
	group := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	secondAsset = storetest.MustAssetOf(t, s, second.ID)
	secondFileID := secondAsset.Files[0].ID
	storetest.MustDetach(t, s, secondAsset.ID, secondAsset.Revision, secondFileID, photostore.PhotoDetachOptions{})
	group = storetest.MustAttach(t, s, group.ID, group.Revision, second.ID, photostore.PhotoRoleImage, nil)
	preference := "image"
	settings := mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: &preference})
	assert.Equal(t, int64(2), settings.Revision)
	group = storetest.MustAsset(t, s, group.ID)
	assert.Equal(t, photostore.PhotoRoleImage, storetest.FileByID(group.Files, *group.DisplayFileID).Role)
	rawFileID := storetest.FileByRole(group.Files, photostore.PhotoRoleRAW).ID
	group = storetest.MustSetDisplay(t, s, group.ID, group.Revision, &rawFileID)
	settings = mustSetPhotoSettings(t, s, settings.Revision, photostore.PhotoSettingsUpdate{})
	assert.Equal(t, int64(3), settings.Revision)
	unchangedGroup := storetest.MustAsset(t, s, group.ID)
	assert.Equal(t, group.Revision, unchangedGroup.Revision)
	_, err := s.SetPhotoSettings(ctx, settings.Revision-1, photostore.PhotoSettingsUpdate{Preference: &preference})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	assert.Contains(t, receiptOperations(photoReceiptRows(t, s, group.ID)), "settings_recompute")
	storetest.CheckRetentionMetadata(t, s)
}

func TestPhotoNodeModesAndPurgeRepair(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "a.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	storetest.MustTrash(t, s, image.ID, image.Revision)
	_, err := s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	asset = storetest.MustAsset(t, s, asset.ID)
	assert.Empty(t, asset.Files)
	assert.Nil(t, asset.DisplayFileID)
	assert.Equal(t, photostore.PhotoDisplayNone, asset.DisplaySource)
	raw := storetest.MustFile(t, s, s.RootID(), "purge.capture", storetest.FakeHash("purge-raw"), 1, "application/octet-stream")
	group := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	sidecar := storetest.MustFile(t, s, s.RootID(), "purge.xmp", storetest.FakeHash("purge-sidecar"), 1, "application/octet-stream")
	rawID := storetest.FileByRole(group.Files, photostore.PhotoRoleRAW).ID
	group = storetest.MustAttach(t, s, group.ID, group.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &rawID)
	mustTrashAsset(t, s, group.ID, group.Revision)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	group = storetest.MustAsset(t, s, group.ID)
	assert.Empty(t, group.Files)
	assert.Nil(t, group.DisplayFileID)
	require.NoError(t, photostore.ValidatePhotoMetadataState(ctx, s.DB, vaultrecord.CurrentStorageSchemaVersion, false))
}

func TestPhotoMetadataRoundTripAndInvalidReferences(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "a.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	secondNode := storetest.MustFile(t, s, s.RootID(), "b.jpg", storetest.FakeHash("b1"), 1, "image/jpeg")
	var first bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &first))
	require.NoError(t, s.ValidateMetadata(ctx))
	assert.Contains(t, first.String(), `"type":"photo_asset"`)
	assert.Contains(t, first.String(), image.CurrentVersionID)
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(first.Bytes())))
	var second bytes.Buffer
	require.NoError(t, target.ExportMetadata(ctx, &second))
	assert.Equal(t, first.String(), second.String())
	asset := storetest.MustAssetOf(t, s, image.ID)
	secondAsset := storetest.MustAssetOf(t, s, secondNode.ID)
	restored := storetest.MustAsset(t, target, asset.ID)
	assert.Equal(t, asset.ID, restored.ID)
	assert.Equal(t, asset.DisplayFileID, restored.DisplayFileID)
	invalidLines := strings.Split(first.String(), "\n")
	for index, line := range invalidLines {
		if strings.Contains(line, `"type":"photo_file"`) {
			invalidLines[index] = strings.Replace(line, `"role":"image"`, `"role":"sidecar"`, 1)
			break
		}
	}
	invalid := storetest.New(t)
	require.Error(t, invalid.ImportMetadata(ctx, strings.NewReader(strings.Join(invalidLines, "\n"))))

	crossAssetLines := strings.Split(first.String(), "\n")
	for index, line := range crossAssetLines {
		if strings.Contains(line, `"type":"photo_file"`) && strings.Contains(line, secondAsset.Files[0].ID) {
			crossAssetLines[index] = strings.Replace(line, `"`+secondAsset.ID+`"`, `"`+asset.ID+`"`, 1)
			break
		}
	}
	crossAsset := storetest.New(t)
	require.Error(t, crossAsset.ImportMetadata(ctx, strings.NewReader(strings.Join(crossAssetLines, "\n"))))
}

func TestPhotoMetadataRejectsUnattachedSidecar(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.MustFile(t, s, s.RootID(), "restore.capture", storetest.FakeHash("bb01"), 1, "application/octet-stream")
	asset := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	sidecar := storetest.MustFile(t, s, s.RootID(), "restore.xmp", storetest.FakeHash("bb02"), 1, "application/octet-stream")
	rawFileID := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).ID
	storetest.MustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &rawFileID)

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
	invalid := storetest.New(t)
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
			s := storetest.New(t)
			storetest.MustFile(t, s, s.RootID(), "mismatch.jpg", storetest.FakeHash(test.name), 1, "image/jpeg")
			require.NoError(t, photostore.ValidatePhotoMetadataState(t.Context(), s.DB, vaultrecord.CurrentStorageSchemaVersion, false))
			storetest.MustExec(t, s.DB, test.update)
			require.ErrorIs(t, photostore.ValidatePhotoMetadataState(t.Context(), s.DB, vaultrecord.CurrentStorageSchemaVersion, false), vaultrecord.ErrInvalidPhotoAsset)
		})
	}
}

func TestPhotoMetadataAcceptsReceiptIndependentRevisionOneState(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.MustFile(t, s, s.RootID(), "migrated.raw", storetest.FakeHash("migrated-raw"), 1, "application/octet-stream")
	image := storetest.MustFile(t, s, s.RootID(), "migrated.jpg", storetest.FakeHash("migrated-image"), 1, "image/jpeg")
	imageAsset := storetest.MustAssetOf(t, s, image.ID)
	storetest.MustDetach(t, s, imageAsset.ID, imageAsset.Revision, imageAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	asset := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, photostore.PhotoKindPhoto)
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, image.ID, photostore.PhotoRoleImage, nil)
	imageFile := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
	asset = storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &imageFile.ID)
	storetest.MustExec(t, s.DB, `DELETE FROM photo_change_receipts`)
	storetest.MustExec(t, s.DB, `UPDATE photo_assets SET revision=1 WHERE asset_id=?`, asset.ID)
	require.NoError(t, photostore.ValidatePhotoMetadataState(ctx, s.DB, vaultrecord.CurrentStorageSchemaVersion, false))
}

func TestPhotoMetadataRejectsOrphanReceipts(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "orphan.jpg", storetest.FakeHash("0a0a"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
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
	target := storetest.New(t)
	err := target.ImportMetadata(ctx, strings.NewReader(strings.Join(lines, "\n")))
	require.ErrorContains(t, err, "reference missing assets")

	preference := "image"
	mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: &preference})
	exported.Reset()
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	lines = strings.Split(exported.String(), "\n")
	for index, line := range lines {
		if strings.Contains(line, `"type":"photo_library_settings"`) {
			lines[index] = ""
		}
	}
	settingsTarget := storetest.New(t)
	err = settingsTarget.ImportMetadata(ctx, strings.NewReader(strings.Join(lines, "\n")))
	require.ErrorContains(t, err, "reference missing assets or settings")
}

func TestPhotoExplicitVideoAdmitsGenericVideo(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	clip := storetest.MustFile(t, s, s.RootID(), "clip.mp4", storetest.FakeHash("0c11"), 1, "application/octet-stream")
	_, err := s.PhotoAssetForNode(ctx, clip.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.PromotePhotoNode(ctx, clip.ID, nil, "", "")
	require.ErrorIs(t, err, corestore.ErrPhotoNodeNotEligible)
	asset := storetest.MustPromote(t, s, clip.ID, nil, photostore.PhotoRoleVideo, "")
	assert.Equal(t, photostore.PhotoKindVideo, asset.Kind)

	genericAudio := storetest.MustFile(t, s, s.RootID(), "song.mp3", storetest.FakeHash("0c12"), 1, "application/octet-stream")
	_, err = s.PromotePhotoNode(ctx, genericAudio.ID, nil, photostore.PhotoRoleVideo, photostore.PhotoKindVideo)
	require.ErrorIs(t, err, corestore.ErrPhotoNodeNotEligible)
	typedAudio := storetest.MustFile(t, s, s.RootID(), "track.mp4", storetest.FakeHash("0c13"), 1, "audio/mp4")
	_, err = s.PromotePhotoNode(ctx, typedAudio.ID, nil, photostore.PhotoRoleVideo, photostore.PhotoKindVideo)
	require.ErrorIs(t, err, corestore.ErrPhotoNodeNotEligible)
}

func TestPhotoMutationsRequireRevision(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "a.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	_, err := s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision+1, true)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, err = s.SetPhotoAssetExcluded(ctx, "00000000-0000-4000-8000-000000000001", 0, true)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPhotoSidecarTargetsAndNoDisplayableMember(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.MustFile(t, s, s.RootID(), "a.cr2", storetest.FakeHash("a1"), 1, "application/octet-stream")
	asset := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	sidecar := storetest.MustFile(t, s, s.RootID(), "a.xmp", storetest.FakeHash("b2"), 1, "application/octet-stream")
	rawFileID := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).ID
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &rawFileID)
	rawFile := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
	_, err := s.DetachPhotoFile(ctx, asset.ID, asset.Revision, rawFile.ID, photostore.PhotoDetachOptions{})
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	asset = storetest.MustDetach(t, s, asset.ID, asset.Revision, rawFile.ID, photostore.PhotoDetachOptions{ClearDependentSidecars: true})
	assert.Equal(t, photostore.PhotoDisplayNone, asset.DisplaySource)
	assert.Nil(t, asset.DisplayFileID)
}

func TestPhotoExcludePromotePreservesIdentityAndReceipt(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "a.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	beforeID := asset.ID
	updated := mustExclude(t, s, asset.ID, asset.Revision)
	assert.Equal(t, beforeID, updated.ID)
	_, err := s.PromotePhotoNode(ctx, image.ID, nil, "", "")
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	assert.NotEmpty(t, photoReceiptRows(t, s, asset.ID))
	promoted := storetest.MustPromote(t, s, image.ID, &updated.Revision, "", "")
	assert.Equal(t, beforeID, promoted.ID)
	assert.Nil(t, promoted.ExcludedAt)
	again := storetest.MustPromote(t, s, image.ID, &promoted.Revision, "", "")
	assert.Equal(t, promoted.Revision, again.Revision)
	_, err = s.PromotePhotoNode(ctx, image.ID, nil, "", "")
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	stale := promoted.Revision - 1
	_, err = s.PromotePhotoNode(ctx, image.ID, &stale, "", "")
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}

func TestPhotoPromoteExistingAssetChecksLiveNode(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "trashed-existing.jpg", storetest.FakeHash("cc01"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	excluded := mustExclude(t, s, asset.ID, asset.Revision)
	storetest.MustTrash(t, s, image.ID, image.Revision)
	_, err := s.PromotePhotoNode(ctx, image.ID, &excluded.Revision, "", "")
	require.ErrorIs(t, err, corestore.ErrPhotoNodeNotEligible)
	unchanged := storetest.MustAsset(t, s, asset.ID)
	assert.Equal(t, excluded.Revision, unchanged.Revision)
	assert.NotNil(t, unchanged.ExcludedAt)
}

func TestPhotoPromoteUnownedNodeRejectsRevisionPrecondition(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.MustFile(t, s, s.RootID(), "unowned.cr2", storetest.FakeHash("unowned"), 1, "application/octet-stream")

	expectedRevision := int64(1)
	_, err := s.PromotePhotoNode(ctx, raw.ID, &expectedRevision, photostore.PhotoRoleRAW, "")
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, err = s.PhotoAssetForNode(ctx, raw.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPhotoVersionTransitionsKeepIdentity(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "a.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	originalVersionID := image.CurrentVersionID
	updated, replacementVersion := storetest.MustReplace(t, s, image.ID, image.Revision, storetest.FakeHash("b2"), 1, "application/pdf")
	require.NoError(t, photostore.ValidatePhotoMetadataState(ctx, s.DB, vaultrecord.CurrentStorageSchemaVersion, false))
	assetAfter := storetest.MustAssetOf(t, s, image.ID)
	assert.Equal(t, asset.ID, assetAfter.ID)
	assert.Equal(t, asset.Revision, assetAfter.Revision)
	assert.Equal(t, updated.ID, image.ID)
	promoted := storetest.MustPromote(t, s, image.ID, &assetAfter.Revision, photostore.PhotoRoleImage, photostore.PhotoKindPhoto)
	assert.Equal(t, assetAfter.Revision, promoted.Revision)
	reverted, _, source, err := s.RevertContent(ctx, image.ID, updated.Revision, originalVersionID)
	require.NoError(t, err)
	assert.Equal(t, originalVersionID, source.ID)
	assert.Equal(t, image.ID, reverted.ID)
	assetAfterRevert := storetest.MustAssetOf(t, s, image.ID)
	assert.Equal(t, asset.ID, assetAfterRevert.ID)
	storetest.MustPrune(t, s, image.ID, reverted.Revision,
		store.VersionPruneSelector{VersionIDs: []string{replacementVersion.ID}})
	assetAfterPrune := storetest.MustAssetOf(t, s, image.ID)
	assert.Equal(t, asset.ID, assetAfterPrune.ID)
}

func TestPhotoVersionPrunePreservesChangedMediaMembership(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "pruned.jpg", storetest.FakeHash("prune-media-a"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	updated, _ := storetest.MustReplace(t, s, image.ID, image.Revision, storetest.FakeHash("prune-media-b"), 1, "application/pdf")
	storetest.MustPrune(t, s, image.ID, updated.Revision,
		store.VersionPruneSelector{VersionIDs: []string{image.CurrentVersionID}})
	require.NoError(t, photostore.ValidatePhotoMetadataState(ctx, s.DB, vaultrecord.CurrentStorageSchemaVersion, false))
	retained := storetest.MustAssetOf(t, s, image.ID)
	assert.Equal(t, asset.ID, retained.ID)
	assert.Equal(t, photostore.PhotoRoleImage, retained.Files[0].Role)
}

func TestPhotoRenamePreservesAdmissionClassification(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "generic.jpg", storetest.FakeHash("c001"), 1, "application/octet-stream")

	storetest.MustMove(t, s, image.ID, s.RootID(), "generic.bin", image.Revision)
	restored := restoredFromExport(t, s)
	require.NoError(t, restored.ExportMetadata(ctx, &bytes.Buffer{}))
}

func TestPhotoPolicy(t *testing.T) {
	t.Parallel()
	require.ErrorIs(t, photostore.ValidatePhotoAssetPointers(photostore.PhotoAsset{ID: "x", Kind: photostore.PhotoKindPhoto, Revision: 1, DisplayFileID: new("missing")}, nil), vaultrecord.ErrInvalidPhotoAsset)
	assert.False(t, photostore.PhotoRoleValid("primary"))
	assert.True(t, photostore.PhotoPreferenceValid(new("image")))
	assert.False(t, photostore.PhotoPreferenceValid(new("video")))
}

func TestPhotoExplicitRawAdmissionAndTargetBoundaries(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.MustFile(t, s, s.RootID(), "vendor.capture", storetest.FakeHash("raw"), 1, "application/octet-stream")
	asset, err := s.CreatePhotoAsset(ctx, raw.ID, photostore.PhotoRoleRAW, "")
	require.NoError(t, err)
	assert.Equal(t, photostore.PhotoRoleRAW, asset.Files[0].Role)
	_, err = s.PromotePhotoNode(ctx, raw.ID, &asset.Revision, "", photostore.PhotoKindVideo)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)

	image := storetest.MustFile(t, s, s.RootID(), "target.jpeg", storetest.FakeHash("jpeg"), 1, "image/jpeg")
	imageAsset := storetest.MustAssetOf(t, s, image.ID)
	_, err = s.PromotePhotoNode(ctx, image.ID, &imageAsset.Revision, photostore.PhotoRoleRAW, "")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	video := storetest.MustFile(t, s, s.RootID(), "target.mp4", storetest.FakeHash("video"), 1, "video/mp4")
	videoAsset := storetest.MustAssetOf(t, s, video.ID)
	_, err = s.PromotePhotoNode(ctx, video.ID, &videoAsset.Revision, photostore.PhotoRoleRAW, "")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)

	sidecar := storetest.MustFile(t, s, s.RootID(), "target.xmp", storetest.FakeHash("sidecar"), 1, "application/octet-stream")
	imageAsset = storetest.MustAssetOf(t, s, image.ID)
	_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &imageAsset.Files[0].ID)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	videoAsset = storetest.MustAssetOf(t, s, video.ID)
	_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &videoAsset.Files[0].ID)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
}

func TestPhotoCameraRawMIMEsAllowExplicitRaw(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	mediaTypes := []string{
		"image/x-sony-arw",
		"image/x-fuji-raf",
		"image/x-adobe-dng",
		"image/x-canon-cr2",
		"image/x-nikon-nef",
	}
	for index, mediaType := range mediaTypes {
		t.Run(mediaType, func(t *testing.T) {
			node := storetest.MustFile(t, s, s.RootID(), "camera-"+strconv.Itoa(index)+".raw", storetest.FakeHash("ca"+strconv.Itoa(index)), 1, mediaType)
			automatic := storetest.MustAssetOf(t, s, node.ID)
			require.Equal(t, photostore.PhotoRoleImage, automatic.Files[0].Role)
			storetest.MustDetach(t, s, automatic.ID, automatic.Revision, automatic.Files[0].ID, photostore.PhotoDetachOptions{})
			explicit := storetest.MustPromote(t, s, node.ID, nil, photostore.PhotoRoleRAW, "")
			assert.Equal(t, photostore.PhotoRoleRAW, explicit.Files[0].Role)
		})
	}
}

func TestPhotoAttachRequiresExplicitRawForNonqualifyingNodes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.MustFile(t, s, s.RootID(), "attach.capture", storetest.FakeHash("aa01"), 1, "application/octet-stream")
	asset, err := s.CreatePhotoAsset(ctx, raw.ID, photostore.PhotoRoleRAW, "")
	require.NoError(t, err)
	textNode := storetest.MustFile(t, s, s.RootID(), "attach.txt", storetest.FakeHash("aa02"), 1, "text/plain")
	audioNode := storetest.MustFile(t, s, s.RootID(), "attach.mp3", storetest.FakeHash("aa03"), 1, "audio/mpeg")
	_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, textNode.ID, "", nil)
	require.ErrorIs(t, err, corestore.ErrPhotoNodeNotEligible)
	_, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, audioNode.ID, "", nil)
	require.ErrorIs(t, err, corestore.ErrPhotoNodeNotEligible)
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, textNode.ID, photostore.PhotoRoleRAW, nil)
	storetest.MustAttach(t, s, asset.ID, asset.Revision, audioNode.ID, photostore.PhotoRoleRAW, nil)
}

func TestPhotoNodeModesRefuseDirectoryAndTrashedPromotion(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	directory, _, err := s.MkdirPath(ctx, "/photos")
	require.NoError(t, err)
	_, err = s.PromotePhotoNode(ctx, directory.ID, nil, photostore.PhotoRoleRAW, "")
	require.ErrorIs(t, err, corestore.ErrPhotoNodeNotEligible)

	file := storetest.MustFile(t, s, s.RootID(), "trashed.capture", storetest.FakeHash("trash"), 1, "application/octet-stream")
	storetest.MustTrash(t, s, file.ID, file.Revision)
	_, err = s.PromotePhotoNode(ctx, file.ID, nil, photostore.PhotoRoleRAW, "")
	require.ErrorIs(t, err, corestore.ErrPhotoNodeNotEligible)
}

func TestPhotoEnrollmentSkipsEmailChildAndKeepsProcessedSource(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	const raw = "Content-Type: multipart/mixed; boundary=photos\r\n\r\n--photos\r\nContent-Type: image/jpeg\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=child.jpg\r\n\r\nAAECAw==\r\n--photos--\r\n"
	f := storetest.NewEmailSourceFixture(t, s, "source.eml", raw)
	view, err := s.PublishEmailGeneration(ctx, f.Publication)
	require.NoError(t, err)
	receipt, err := s.PublishEmailDocuments(ctx, storetest.AttachmentRequest(t, s, view, "photo-child"))
	require.NoError(t, err)
	require.Len(t, receipt.Relations, 1)
	child := receipt.Relations[0].Child
	require.NotNil(t, child)
	_, err = s.PhotoAssetForNode(ctx, child.NodeID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	promoted := storetest.MustPromote(t, s, child.NodeID, nil, "", "")
	assert.Equal(t, child.NodeID, promoted.Files[0].NodeID)

	image := storetest.MustFile(t, s, s.RootID(), "embedded:source.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	assert.Equal(t, image.ID, asset.Files[0].NodeID)
	processed := storetest.MustFile(t, s, s.RootID(), "ocr-source.jpg", storetest.CatalogSourceHash, 20, "image/jpeg")
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for hash, contents := range storetest.CatalogBlobContents {
			if err := s.EnsureBlobTx(t.Context(), tx, hash, int64(len(contents))); err != nil {
				return err
			}
		}
		return nil
	}))
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: processed.CurrentVersionID,
		BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
	}))
	storetest.MustAssetOf(t, s, processed.ID)
	assert.NoError(t, s.ValidateMetadata(ctx))
}

func TestPhotoAuditModePreservesCreationAndGraph(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image := storetest.MustFile(t, s, s.RootID(), "before-audit.jpg", storetest.FakeHash("a1"), 1, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())

	_, err := s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	after := storetest.MustFile(t, s, s.RootID(), "after-audit.jpg", storetest.FakeHash("b2"), 1, "image/jpeg")
	_, err = s.PhotoAssetForNode(ctx, after.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	unchanged := storetest.MustAsset(t, s, asset.ID)
	assert.Equal(t, asset.ID, unchanged.ID)
	assert.Equal(t, asset.Revision, unchanged.Revision)
	require.NoError(t, s.ValidateMetadata(ctx))
}

type photoReceiptRow struct {
	Operation string
	AfterJSON string
}

func photoReceiptRows(t *testing.T, s *store.Store, assetID string) []photoReceiptRow {
	t.Helper()
	rows, err := s.DB.QueryContext(t.Context(),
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
	s := storetest.New(t)
	ctx := t.Context()
	ingestRun := storetest.MustIngestRun(t, s, "photo-import", t.TempDir())
	camera := filepath.Join(t.TempDir(), "camera")
	jpeg := storetest.MustIngestGroup(t, s, ingestRun, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(camera, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("a1"), "image/jpeg")))
	paired := storetest.MustIngestGroup(t, s, ingestRun, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(camera, "IMG.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("b2"), "image/x-sony-arw"),
		storetest.PhotoImportTestMember(filepath.Join(camera, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("a1"), "image/jpeg"),
		storetest.PhotoImportTestMember(filepath.Join(camera, "IMG.ARW.XMP"), photostore.PhotoRoleSidecar, storetest.BrowseHash("xmp"), "application/rdf+xml")))
	assert.Equal(t, jpeg.Asset.ID, paired.Asset.ID)
	laterRun := storetest.MustIngestRun(t, s, "photo-import", "renamed duplicate")
	storetest.MustIngestGroup(t, s, laterRun, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(camera, "AAA.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("b2"), "image/x-sony-arw")))
	raw := storetest.FileByRole(paired.Asset.Files, photostore.PhotoRoleRAW)
	asset := paired.Asset
	imageFileID := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage).ID
	sidecar := storetest.MustIngestExact(t, s, ingestRun, s.RootID(), "two.xmp", storetest.BrowseHash("two.xmp"), 1, "application/rdf+xml", filepath.Join(camera, "two.xmp"), "")
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &imageFileID)
	otherSidecar := storetest.MustIngestExact(t, s, ingestRun, s.RootID(), "three.xmp", storetest.BrowseHash("three.xmp"), 1, "application/rdf+xml", filepath.Join(camera, "three.xmp"), "")
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, otherSidecar.ID, photostore.PhotoRoleSidecar, &imageFileID)
	var first bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &first))
	t.Run("source provenance", func(t *testing.T) {
		sources := make(map[string]string)
		for _, file := range asset.Files {
			var selectedSource string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT source_provenance_identity FROM photo_files WHERE file_id=?`, file.ID).Scan(&selectedSource))
			sources[file.ID] = selectedSource
		}
		rawSource := sources[raw.ID]
		var recordedPath string
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT original_path FROM provenance WHERE identity=?`, rawSource).Scan(&recordedPath))
		require.Equal(t, filepath.Join(camera, "IMG.ARW"), recordedPath)
		var alternateSource string
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT identity FROM provenance WHERE node_id=? AND original_path LIKE '%AAA.ARW'`, raw.NodeID).Scan(&alternateSource))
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
					var file photostore.MetadataPhotoFile
					require.NoError(t, json.Unmarshal(line, &file))
					if variant == "missing source_provenance_identity" {
						file.SourceProvenanceIdentity = nil
					} else if variant == "alternate source" && file.FileID == raw.ID {
						file.SourceProvenanceIdentity = &alternateSource
					} else if variant == "another node" && file.Role == photostore.PhotoRoleImage {
						file.SourceProvenanceIdentity = &rawSource
					}
					var err error
					lines[i], err = json.Marshal(file)
					require.NoError(t, err)
				}
				restored := storetest.New(t)
				err := restored.ImportMetadata(ctx, bytes.NewReader(bytes.Join(lines, []byte{'\n'})))
				if variant == "another node" {
					require.ErrorContains(t, err, "invalid photo source provenance reference")
					return
				}
				require.NoError(t, err)
				if variant == "alternate source" {
					var reexported bytes.Buffer
					require.NoError(t, restored.ExportMetadata(ctx, &reexported))
					var exportedRAW *photostore.MetadataPhotoFile
					for line := range bytes.SplitSeq(reexported.Bytes(), []byte{'\n'}) {
						if !bytes.Contains(line, []byte(`"type":"photo_file"`)) {
							continue
						}
						var file photostore.MetadataPhotoFile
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
					require.NoError(t, restored.DB.QueryRowContext(ctx, `SELECT source_provenance_identity FROM photo_files WHERE file_id=?`, file.ID).Scan(&storedSource))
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
			open := photoBackendOpener(t, backend, store.OpenOptions{DeferBackgroundMaintenance: true})
			s, err := open()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			asset := importDisplayPhoto(t, s, "auto", ".CR3", ".jpg")
			partial := importDisplayPhoto(t, s, "partial", ".CR3", ".jpg")
			jpeg := storetest.FileByRole(partial.Files, photostore.PhotoRoleImage)
			trashed := storetest.MustTrash(t, s, jpeg.NodeID, corestore.UnconditionalRev)
			live := storetest.MustAsset(t, s, partial.ID)
			storetest.MustTrash(t, s, storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).NodeID, corestore.UnconditionalRev)
			picked := importDisplayPhoto(t, s, "picked", ".CR3", ".jpg")
			raw := storetest.FileByRole(picked.Files, photostore.PhotoRoleRAW)
			picked = storetest.MustSetDisplay(t, s, picked.ID, picked.Revision, &raw.ID)
			images := importDisplayPhoto(t, s, "image", ".heic")
			other := importDisplayPhoto(t, s, "other", ".jpg")
			storetest.MustDetach(t, s, other.ID, other.Revision, other.Files[0].ID, photostore.PhotoDetachOptions{})
			storetest.MustAttach(t, s, images.ID, images.Revision, other.Files[0].NodeID, photostore.PhotoRoleImage, nil)
			arw := importDisplayPhoto(t, s, "arw", ".ARW", ".jpg")
			storetest.MustTrash(t, s, storetest.FileByRole(arw.Files, photostore.PhotoRoleRAW).NodeID, corestore.UnconditionalRev)
			arwAfterTrash := storetest.MustAsset(t, s, arw.ID)
			_, err = s.WriteDB.ExecContext(ctx, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, storetest.FileByRole(arw.Files, photostore.PhotoRoleRAW).ID, arw.ID)
			require.NoError(t, err)
			_, err = s.WriteDB.ExecContext(ctx, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, images.Files[0].ID, images.ID)
			require.NoError(t, err)
			_, err = s.WriteDB.ExecContext(ctx, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).ID, asset.ID)
			require.NoError(t, err)
			closeAsOlderVault(t, s)
			reopened, err := open()
			require.NoError(t, err)
			s = reopened
			require.Equal(t, other.Files[0].ID, *storetest.MustAsset(t, s, images.ID).DisplayFileID)
			require.Equal(t, live.DisplayFileID, storetest.MustAsset(t, s, partial.ID).DisplayFileID)
			repairedARW := storetest.MustAsset(t, s, arw.ID)
			require.Equal(t, arwAfterTrash.Revision, repairedARW.Revision)
			require.Equal(t, storetest.FileByRole(arw.Files, photostore.PhotoRoleImage).ID, *repairedARW.DisplayFileID)
			require.NoError(t, photostore.ValidatePhotoAssetGraph(ctx, s.DB, arw.ID))
			_, _, err = s.Restore(ctx, trashed.ID, trashed.Revision)
			require.NoError(t, err)
			restored := storetest.MustAsset(t, s, partial.ID)
			require.Equal(t, live.Revision+1, restored.Revision)
			require.Equal(t, jpeg.ID, *restored.DisplayFileID)
			require.NoError(t, photostore.ValidatePhotoAssetGraph(ctx, s.DB, partial.ID))
			got := storetest.MustAsset(t, s, asset.ID)
			require.Equal(t, asset.Revision, got.Revision)
			require.Equal(t, storetest.FileByRole(asset.Files, photostore.PhotoRoleImage).ID, *got.DisplayFileID)
			require.Equal(t, raw.ID, *storetest.MustAsset(t, s, picked.ID).DisplayFileID)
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
			open := photoBackendOpener(t, backend, store.OpenOptions{})
			s, err := open()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			asset := importDisplayPhoto(t, s, "pair", ".CR3", ".jpg")
			raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
			pointAtRAW := func() {
				storetest.MustExec(t, s.WriteDB, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, raw.ID, asset.ID)
			}
			pointAtRAW()
			closeAsOlderVault(t, s)
			reopened, err := open()
			require.NoError(t, err)
			s = reopened
			require.Equal(t, asset.DisplayFileID, storetest.MustAsset(t, s, asset.ID).DisplayFileID)

			pointAtRAW()
			require.NoError(t, s.Close())
			reopened, err = open()
			require.NoError(t, err)
			s = reopened
			var display string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT display_file_id FROM photo_assets WHERE asset_id=$1`, asset.ID).Scan(&display))
			require.Equal(t, raw.ID, display, "a repaired vault must not be rescanned")
		})
	}
}

// photoBackendOpener returns a function that reopens one vault on the backend.
func photoBackendOpener(t *testing.T, backend string, opts store.OpenOptions) func() (*store.Store, error) {
	t.Helper()
	dir := t.TempDir()
	if backend == "postgres" {
		_, cfg, login := pgstoretest.NewDatabase(t)
		return func() (*store.Store, error) { return store.OpenPostgres(t.Context(), login, cfg, dir) }
	}
	return func() (*store.Store, error) {
		return store.OpenWithOptions(t.Context(), filepath.Join(dir, "docbank.db"), opts)
	}
}

// closeAsOlderVault closes s as a vault last written by an earlier release.
func closeAsOlderVault(t *testing.T, s *store.Store) {
	t.Helper()
	storetest.MustExec(t, s.WriteDB, `INSERT INTO photo_technical_metadata_state(singleton,projection_recipe)
		VALUES(1,'photo-technical/v3') ON CONFLICT(singleton) DO UPDATE SET projection_recipe=excluded.projection_recipe`)
	require.NoError(t, s.Close())
}

func TestPhotoPreviewDisplayTrash(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	for _, ext := range []string{".ARW", ".CR3"} {
		asset := importDisplayPhoto(t, s, ext[1:], ext, ".jpg")
		raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
		jpeg := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
		if ext == ".CR3" {
			storetest.MustTrash(t, s, jpeg.NodeID, corestore.UnconditionalRev)
			live := storetest.MustAsset(t, s, asset.ID)
			require.Equal(t, asset.Revision+1, live.Revision)
			require.Equal(t, raw.ID, *live.DisplayFileID)
			require.NoError(t, photostore.ValidatePhotoAssetGraph(ctx, s.DB, asset.ID))
			storetest.MustTrash(t, s, raw.NodeID, corestore.UnconditionalRev)
			require.Equal(t, asset.DisplayFileID, storetest.MustAsset(t, s, asset.ID).DisplayFileID)
			require.NoError(t, photostore.ValidatePhotoAssetGraph(ctx, s.DB, asset.ID))
			continue
		}
		trashedRaw := storetest.MustTrash(t, s, raw.NodeID, corestore.UnconditionalRev)
		after := storetest.MustAsset(t, s, asset.ID)
		require.Equal(t, asset.Revision+1, after.Revision)
		require.Equal(t, jpeg.ID, *after.DisplayFileID)
		require.NoError(t, photostore.ValidatePhotoAssetGraph(ctx, s.DB, asset.ID))
		page := storetest.BrowsePhotoPage(t, s, `{}`)
		require.Len(t, page.Items, 1)
		require.Equal(t, asset.ID, page.Items[0].AssetID)
		require.Equal(t, jpeg.ID, page.Items[0].DisplayFileID)
		_, _, err := s.Restore(ctx, trashedRaw.ID, trashedRaw.Revision)
		require.NoError(t, err)
		restored := storetest.MustAsset(t, s, asset.ID)
		require.Equal(t, after.Revision+1, restored.Revision)
		require.Equal(t, raw.ID, *restored.DisplayFileID)
		require.NoError(t, photostore.ValidatePhotoAssetGraph(ctx, s.DB, asset.ID))
	}
}

func TestPhotoPreviewDisplayTrashedChoice(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			open := photoBackendOpener(t, backend, store.OpenOptions{})
			s, err := open()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			asset := importDisplayPhoto(t, s, "choice", ".heic", ".jpg")
			heic := asset.Files[slices.IndexFunc(asset.Files, func(f photostore.PhotoFile) bool {
				return f.ID != *asset.DisplayFileID
			})]
			jpeg := asset.Files[slices.IndexFunc(asset.Files, func(f photostore.PhotoFile) bool { return f.ID != heic.ID })]
			asset = storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &heic.ID)

			trashed := storetest.MustTrash(t, s, heic.NodeID, corestore.UnconditionalRev)
			shown := storetest.MustAsset(t, s, asset.ID)
			require.Equal(t, jpeg.ID, *shown.DisplayFileID)
			require.Equal(t, heic.ID, *shown.DisplayOverrideFileID)
			page := storetest.BrowsePhotoPage(t, s, `{}`)
			require.Len(t, page.Items, 1)
			require.Equal(t, jpeg.ID, page.Items[0].DisplayFileID)

			// An earlier release kept the trashed choice as the stored display.
			storetest.MustExec(t, s.WriteDB, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, heic.ID, asset.ID)
			closeAsOlderVault(t, s)
			s, err = open()
			require.NoError(t, err)
			require.Equal(t, jpeg.ID, *storetest.MustAsset(t, s, asset.ID).DisplayFileID)

			_, _, err = s.Restore(ctx, trashed.ID, trashed.Revision)
			require.NoError(t, err)
			require.Equal(t, heic.ID, *storetest.MustAsset(t, s, asset.ID).DisplayFileID)

			// A trashed clip gives way to the other one, and returns.
			first := storetest.MustFile(t, s, s.RootID(), "first.mp4", storetest.FakeHash("first clip"), 10, "video/mp4")
			second := storetest.MustFile(t, s, s.RootID(), "second.mp4", storetest.FakeHash("second clip"), 11, "application/octet-stream")
			clips, err := s.PhotoAssetForNode(ctx, first.ID)
			require.NoError(t, err)
			clips, err = s.AttachPhotoFile(ctx, clips.ID, clips.Revision, second.ID, photostore.PhotoRoleVideo, nil)
			require.NoError(t, err)
			clip := storetest.FileByID(clips.Files, *clips.DisplayFileID)
			trashed = storetest.MustTrash(t, s, clip.NodeID, corestore.UnconditionalRev)
			require.NotEqual(t, clip.ID, *storetest.MustAsset(t, s, clips.ID).DisplayFileID)
			require.Len(t, storetest.BrowsePhotoPage(t, s, `{}`).Items, 2)
			_, _, err = s.Restore(ctx, trashed.ID, trashed.Revision)
			require.NoError(t, err)
			require.Equal(t, clip.ID, *storetest.MustAsset(t, s, clips.ID).DisplayFileID)
		})
	}
}

func TestPhotoPreviewDisplayRestore(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	asset := importDisplayPhoto(t, s, "capture", ".CR3", ".jpg")
	var data bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &data))
	raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
	old := strings.Replace(data.String(), `"display_file_id":"`+*asset.DisplayFileID+`"`, `"display_file_id":"`+raw.ID+`"`, 1)
	require.NotEqual(t, data.String(), old)
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(t.Context(), strings.NewReader(old)))
	require.Equal(t, asset.DisplayFileID, storetest.MustAsset(t, target, asset.ID).DisplayFileID)
}

func TestPhotoPreviewDisplayVersion(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	asset := importDisplayPhoto(t, s, "capture", ".ARW", ".jpg")
	raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
	n, err := s.NodeByID(t.Context(), raw.NodeID)
	require.NoError(t, err)
	storetest.MustReplace(t, s, n.ID, n.Revision, storetest.FakeHash("cr3"), 4, "image/x-canon-cr3")
	changed := storetest.MustAsset(t, s, asset.ID)
	require.Equal(t, asset.Revision+1, changed.Revision)
	require.Equal(t, storetest.FileByRole(asset.Files, photostore.PhotoRoleImage).ID, *changed.DisplayFileID)
	revertTo(t, s, n.ID, n.CurrentVersionID)
	reverted := storetest.MustAsset(t, s, asset.ID)
	require.Equal(t, changed.Revision+1, reverted.Revision)
	require.Equal(t, raw.ID, *reverted.DisplayFileID)
}
