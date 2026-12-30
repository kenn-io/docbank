package photostore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestPhotoSourceClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		kind photostore.PhotoSourceKind
		role string
		mime string
	}{
		{name: "capture.ARW", kind: photostore.PhotoSourceRAW, role: photostore.PhotoRoleRAW, mime: "image/x-sony-arw"},
		{name: "capture.dNg", kind: photostore.PhotoSourceRAW, role: photostore.PhotoRoleRAW, mime: "image/x-adobe-dng"},
		{name: "capture.CR3", kind: photostore.PhotoSourceRAW, role: photostore.PhotoRoleRAW, mime: "image/x-canon-cr3"},
		{name: "capture.JPEG", kind: photostore.PhotoSourceImage, role: photostore.PhotoRoleImage, mime: "image/jpeg"},
		{name: "capture.MP4", kind: photostore.PhotoSourceVideo, role: photostore.PhotoRoleVideo, mime: "video/mp4"},
		{name: "capture.XMP", kind: photostore.PhotoSourceSidecar, role: photostore.PhotoRoleSidecar, mime: "application/rdf+xml"},
		{name: "capture.mp3", kind: photostore.PhotoSourceUnsupported},
		{name: "capture.mp2", kind: photostore.PhotoSourceUnsupported},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := photostore.ClassifyPhotoSource(test.name)
			assert.Equal(t, test.kind, source.Kind)
			assert.Equal(t, test.role, source.Role)
			assert.Equal(t, test.mime, source.MediaType)
		})
	}
}

func TestPhotoNodeFactsKeepVideoFamily(t *testing.T) {
	t.Parallel()
	video := photostore.PhotoFactsOf(corestore.Node{Name: "capture.MP4", MimeType: "video/mp4"})
	assert.Equal(t, "audio_video", video.MediaFamily)
	assert.Equal(t, photostore.PhotoKindVideo, video.AssetKind)
}

func checkOrdinaryPhotoMediaEnrollment(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	for _, test := range []struct {
		name string
		mime string
		role string
	}{
		{name: "capture.ARW", mime: "image/x-sony-arw", role: photostore.PhotoRoleImage},
		{name: "capture.JPG", mime: "image/jpeg", role: photostore.PhotoRoleImage},
		{name: "capture.WEBP", mime: "image/webp", role: photostore.PhotoRoleImage},
	} {
		file, err := s.CreateFile(ctx, s.RootID(), test.name, storetest.FakeHash(test.name), 4, test.mime)
		require.NoError(t, err)
		asset, err := s.PhotoAssetForNode(ctx, file.ID)
		require.NoError(t, err)
		require.Len(t, asset.Files, 1)
		assert.Equal(t, test.role, asset.Files[0].Role)
	}
}

func checkPhotoImportLateSidecarUpdatesLockedHiddenAsset(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "camera")
	run, err := s.BeginIngest(ctx, "photo-import", root)
	require.NoError(t, err)
	raw := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("hidden-raw"), "image/x-sony-arw")
	first, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(raw))
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	hidden, err := s.SetPhotoAssetHidden(ctx, first.Asset.ID, first.Asset.Revision, true)
	require.NoError(t, err)
	xmp := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.XMP"), photostore.PhotoRoleSidecar, storetest.FakeHash("hidden-xmp"), "application/rdf+xml")
	updated, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(raw, xmp))
	require.NoError(t, err)
	require.Equal(t, hidden.ID, updated.Asset.ID)
	require.Equal(t, hidden.HiddenAt, updated.Asset.HiddenAt)
	require.Len(t, updated.Asset.Files, 2)
	require.Equal(t, photostore.PhotoRoleSidecar, storetest.FileByRole(updated.Asset.Files, photostore.PhotoRoleSidecar).Role)
}

func checkPhotoImportAtomicGroup(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(t.TempDir(), "camera")
	group := storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("raw"), "image/x-sony-arw"),
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("jpg"), "image/jpeg"),
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.XMP"), photostore.PhotoRoleSidecar, storetest.FakeHash("xmp"), "application/rdf+xml"),
	)
	result, err := s.IngestPhotoGroup(ctx, run, group)
	require.NoError(t, err)
	assert.True(t, result.Added)
	assert.Len(t, result.Asset.Files, 3)
	assert.Equal(t, photostore.PhotoRoleRAW, storetest.FileByRole(result.Asset.Files, photostore.PhotoRoleRAW).Role)

	var nodes int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes WHERE kind='file'`).Scan(&nodes))
	bad := storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0002.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("raw2"), "image/x-sony-arw"),
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0002.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("jpg2"), "image/jpeg"),
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0002.XMP"), photostore.PhotoRoleSidecar, "", "application/rdf+xml"),
	)
	plan, err := s.PreparePhotoImportDestination(ctx, "/new/photos")
	require.NoError(t, err)
	beforePlan := plan
	bad.DestinationPlan = &plan
	_, err = s.IngestPhotoGroup(ctx, run, bad)
	require.Error(t, err)
	assert.Equal(t, beforePlan, plan)
	_, err = s.NodeByPath(ctx, "/new")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var after int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes WHERE kind='file'`).Scan(&after))
	assert.Equal(t, nodes, after)

	rerun, err := s.IngestPhotoGroup(ctx, run, group)
	require.NoError(t, err)
	assert.True(t, rerun.Skipped)
	assert.False(t, rerun.Added)
	assert.Equal(t, result.Asset.ID, rerun.Asset.ID)
}

func checkPhotoImportQualifiedSidecarTargets(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, mode := range []string{"ambiguous", "qualified RAW first", "qualified JPEG first", "unqualified RAW sidecar"} {
		t.Run(mode, func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			root := t.TempDir()
			run, err := s.BeginIngest(ctx, "photo-import", root)
			require.NoError(t, err)
			members := []photostore.PhotoImportMember{
				storetest.PhotoImportTestMember(filepath.Join(root, "capture.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("a1"), "image/x-sony-arw"),
				storetest.PhotoImportTestMember(filepath.Join(root, "capture.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("b2"), "image/jpeg"),
				storetest.PhotoImportTestMember(filepath.Join(root, "capture.ARW.xmp"), photostore.PhotoRoleSidecar, storetest.FakeHash("c3"), "application/rdf+xml"),
				storetest.PhotoImportTestMember(filepath.Join(root, "capture.JPG.xmp"), photostore.PhotoRoleSidecar, storetest.FakeHash("d4"), "application/rdf+xml"),
			}
			if mode == "ambiguous" {
				members[2] = storetest.PhotoImportTestMember(filepath.Join(root, "capture.jpg"), photostore.PhotoRoleImage, storetest.FakeHash("e5"), "image/jpeg")
			}
			if mode == "unqualified RAW sidecar" {
				members[3] = storetest.PhotoImportTestMember(filepath.Join(root, "capture.xmp"), photostore.PhotoRoleSidecar, storetest.FakeHash("d4"), "application/rdf+xml")
			}
			if mode == "qualified JPEG first" {
				members[0], members[3] = members[3], members[0]
			}
			result, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(members...))
			require.NoError(t, err)
			if mode == "ambiguous" {
				require.Len(t, result.Asset.Files, 3)
				_, err = s.PhotoAssetForNode(ctx, result.Nodes[3].ID)
				require.ErrorIs(t, err, corestore.ErrNotFound)
				return
			}
			raw, jpg := storetest.FileByRole(result.Asset.Files, photostore.PhotoRoleRAW), storetest.FileByRole(result.Asset.Files, photostore.PhotoRoleImage)
			for _, f := range result.Asset.Files {
				if f.Role != photostore.PhotoRoleSidecar {
					continue
				}
				node, err := s.NodeByID(ctx, f.NodeID)
				require.NoError(t, err)
				want := jpg.ID
				if node.Name == "capture.ARW.xmp" || mode == "unqualified RAW sidecar" && node.Name == "capture.xmp" {
					want = raw.ID
				}
				assert.Equal(t, &want, f.SidecarOfID, node.Name)
			}
		})
	}
}

func checkPhotoImportSeparatePhotosAreReported(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(t.TempDir(), "camera")
	raw := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("separate-raw"), "image/x-sony-arw")
	image := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("separate-image"), "image/jpeg")
	rawResult, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(raw))
	require.NoError(t, err)
	// The same JPEG bytes first seen elsewhere become their own photo.
	elsewhere := image
	elsewhere.OriginalPath = filepath.Join(t.TempDir(), "IMG.JPG")
	imageResult, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(elsewhere))
	require.NoError(t, err)
	require.NotEqual(t, rawResult.Asset.ID, imageResult.Asset.ID)

	rerun, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(raw, image))
	require.NoError(t, err)
	assert.True(t, rerun.Skipped)
	require.NotNil(t, rerun.Ambiguity)
	assert.Equal(t, photostore.PhotoImportSeparatePhotos, rerun.Ambiguity.Reason)
	assert.ElementsMatch(t, []string{rawResult.Asset.ID, imageResult.Asset.ID},
		[]string{rerun.Ambiguity.Files[0].AssetID, rerun.Ambiguity.Files[1].AssetID})
	for _, id := range []string{rawResult.Asset.ID, imageResult.Asset.ID} {
		asset, err := s.PhotoAssetByID(ctx, id)
		require.NoError(t, err)
		assert.Len(t, asset.Files, 1)
		assert.Equal(t, int64(1), asset.Revision)
	}
}

func checkPhotoImportMultipleRAWsImportAlone(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	root := t.TempDir()
	arw := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("arw"), "image/x-sony-arw")
	dng := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.DNG"), photostore.PhotoRoleRAW, storetest.FakeHash("dng"), "image/x-adobe-dng")
	jpeg := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("jpeg"), "image/jpeg")
	xmp := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.XMP"), photostore.PhotoRoleSidecar, storetest.FakeHash("xmp"), "application/rdf+xml")
	result, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, dng, jpeg, xmp))
	require.NoError(t, err)
	assert.True(t, result.Added)
	require.NotNil(t, result.Ambiguity)
	assert.Equal(t, photostore.PhotoImportMultipleRAW, result.Ambiguity.Reason)
	require.Len(t, result.Ambiguity.Files, 4)
	assets := make(map[string]struct{})
	for index, node := range result.Nodes[:3] {
		asset, err := s.PhotoAssetForNode(ctx, node.ID)
		require.NoError(t, err, index)
		assert.Len(t, asset.Files, 1)
		assets[asset.ID] = struct{}{}
	}
	assert.Len(t, assets, 3)
	_, err = s.PhotoAssetForNode(ctx, result.Nodes[3].ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	assert.Empty(t, result.Ambiguity.Files[3].AssetID)
	var files int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes WHERE kind='file'`).Scan(&files))
	rerun, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, dng, jpeg, xmp))
	require.NoError(t, err)
	assert.True(t, rerun.Skipped)
	require.NotNil(t, rerun.Ambiguity)
	var after int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes WHERE kind='file'`).Scan(&after))
	assert.Equal(t, files, after)

	// A second RAW arriving later leaves the established pair untouched.
	later := t.TempDir()
	raw := storetest.PhotoImportTestMember(filepath.Join(later, "PAIR.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("pair-raw"), "image/x-sony-arw")
	image := storetest.PhotoImportTestMember(filepath.Join(later, "PAIR.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("pair-jpeg"), "image/jpeg")
	paired, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(raw, image))
	require.NoError(t, err)
	require.Len(t, paired.Asset.Files, 2)
	extra := storetest.PhotoImportTestMember(filepath.Join(later, "PAIR.DNG"), photostore.PhotoRoleRAW, storetest.FakeHash("pair-dng"), "image/x-adobe-dng")
	reported, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(extra, raw, image))
	require.NoError(t, err)
	require.NotNil(t, reported.Ambiguity)
	assert.Equal(t, photostore.PhotoImportMultipleRAW, reported.Ambiguity.Reason)
	unchanged, err := s.PhotoAssetByID(ctx, paired.Asset.ID)
	require.NoError(t, err)
	assert.Len(t, unchanged.Files, 2)
	alone, err := s.PhotoAssetForNode(ctx, reported.Nodes[0].ID)
	require.NoError(t, err)
	assert.Len(t, alone.Files, 1)
}

func checkPhotoImportLoneSidecarWaitsForItsImage(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	const source = "20000000-0000-4000-8000-000000000001"
	run, err := s.BeginIngest(ctx, "photo-import", "browser: Card")
	require.NoError(t, err)
	root := "browser:" + source + "/Card"
	xmp := storetest.PhotoImportTestMember(root+"/IMG.XMP", photostore.PhotoRoleSidecar, storetest.FakeHash("lone-xmp"), "application/rdf+xml")
	alone, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(xmp))
	require.NoError(t, err)
	assert.True(t, alone.Added)
	require.Len(t, alone.Nodes, 1)
	_, err = s.PhotoAssetForNode(ctx, alone.Nodes[0].ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	again, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(xmp))
	require.NoError(t, err)
	assert.True(t, again.Skipped)

	resumedRun, err := s.BeginIngest(ctx, "photo-import", "browser: Card")
	require.NoError(t, err)
	replay := storetest.PhotoImportTestGroup(xmp)
	replay.CreateOnly = true
	replayed, err := s.IngestPhotoGroup(ctx, resumedRun, replay)
	require.NoError(t, err)
	require.True(t, replayed.Skipped)
	require.Len(t, replayed.Nodes, 1)
	require.Equal(t, alone.Nodes[0].ID, replayed.Nodes[0].ID)
	jpeg := storetest.PhotoImportTestMember(root+"/IMG.JPG", photostore.PhotoRoleImage, storetest.FakeHash("lone-jpeg"), "image/jpeg")
	paired, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(jpeg, xmp))
	require.NoError(t, err)
	require.Len(t, paired.Asset.Files, 2)
	assert.Equal(t, alone.Nodes[0].ID, storetest.FileByRole(paired.Asset.Files, photostore.PhotoRoleSidecar).NodeID)
}

func checkPhotoImportOperatorPairedRAWsAreSettled(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	root := t.TempDir()
	arw := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("paired-arw"), "image/x-sony-arw")
	dng := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.DNG"), photostore.PhotoRoleRAW, storetest.FakeHash("paired-dng"), "image/x-adobe-dng")
	first, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, dng))
	require.NoError(t, err)
	require.NotNil(t, first.Ambiguity)
	target := storetest.MustPhotoAsset(t, s, first.Nodes[0].ID)
	other := storetest.MustPhotoAsset(t, s, first.Nodes[1].ID)
	_, err = s.DetachPhotoFile(ctx, other.ID, other.Revision, other.Files[0].ID, photostore.PhotoDetachOptions{})
	require.NoError(t, err)
	_, err = s.AttachPhotoFile(ctx, target.ID, target.Revision, first.Nodes[1].ID, photostore.PhotoRoleRAW, nil)
	require.NoError(t, err)

	rerun, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, dng))
	require.NoError(t, err)
	assert.Nil(t, rerun.Ambiguity)
	assert.True(t, rerun.Skipped)
}

func checkPhotoImportDedupObservation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	hash := storetest.FakeHash("same-raw")
	firstRoot := filepath.Join(t.TempDir(), "first")
	secondRoot := filepath.Join(t.TempDir(), "second")
	_, err = s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(firstRoot, "IMG.ARW"), photostore.PhotoRoleRAW, hash, "image/x-sony-arw")))
	require.NoError(t, err)
	_, err = s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(secondRoot, "IMG.DNG"), photostore.PhotoRoleRAW, hash, "image/x-adobe-dng")))
	require.NoError(t, err)
	var nodes int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes WHERE kind='file'`).Scan(&nodes))
	assert.Equal(t, 1, nodes)
	result, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(secondRoot, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("same-jpg"), "image/jpeg"),
		storetest.PhotoImportTestMember(filepath.Join(secondRoot, "IMG.DNG"), photostore.PhotoRoleRAW, hash, "image/x-adobe-dng")))
	require.NoError(t, err)
	asset, err := s.PhotoAssetForNode(ctx, result.Nodes[0].ID)
	require.NoError(t, err)
	assert.Len(t, asset.Files, 2)
	var observations int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM provenance WHERE original_path=$1`, filepath.Join(secondRoot, "IMG.DNG")).Scan(&observations))
	assert.Equal(t, 1, observations)
}

func checkPhotoImportReusesOrdinaryRAWInAnotherFolder(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	inbox, err := s.Mkdir(ctx, s.RootID(), "Inbox")
	require.NoError(t, err)
	hash := storetest.FakeHash("ordinary-raw")
	ordinary, err := s.CreateFile(ctx, inbox.ID, "capture.ARW", hash, 4, "image/x-sony-arw")
	require.NoError(t, err)
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	result, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(t.TempDir(), "cam", "capture.ARW"), photostore.PhotoRoleRAW, hash, "image/x-sony-arw")))
	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, ordinary.ID, result.Nodes[0].ID)
	var nodes int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes WHERE kind='file'`).Scan(&nodes))
	assert.Equal(t, 1, nodes)
}

func photoImportTestHash(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func publishTestPhotoCaptureMetadata(t *testing.T, s *store.Store, blobHash, fingerprint, captureTime, makeName, modelName, serial string) photostore.PhotoCaptureIdentity {
	t.Helper()
	var fields []document.SourceMetadataFieldV1
	if captureTime != "" {
		precision := document.SourceMetadataPrecisionSecond
		timezone := document.SourceMetadataTimezoneOmitted
		offset := ""
		switch {
		case len(captureTime) == len("2006-01-02"):
			precision = document.SourceMetadataPrecisionDate
		case captureTime[len(captureTime)-1] == 'Z':
			timezone = document.SourceMetadataTimezoneUTC
		case len(captureTime) > 6 && (captureTime[len(captureTime)-6] == '+' || captureTime[len(captureTime)-6] == '-'):
			timezone = document.SourceMetadataTimezoneOffset
			offset = captureTime[len(captureTime)-6:]
		}
		if precision == document.SourceMetadataPrecisionSecond && len(captureTime) > len("2006-01-02T15:04:05") && captureTime[len("2006-01-02T15:04:05")] == '.' {
			precision = document.SourceMetadataPrecisionFraction
		}
		fields = append(fields, storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal",
			storetest.PhotoTimestamp(captureTime, captureTime, precision, timezone, offset)))
	}
	if makeName != "" {
		fields = append(fields, storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString(makeName)))
	}
	if modelName != "" {
		fields = append(fields, storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString(modelName)))
	}
	if serial != "" {
		fields = append(fields, storetest.PhotoMetadataField("image.exif.body_serial_number", "image.exif", "BodySerialNumber", storetest.PhotoString(serial)))
	}
	metadata := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1, Fields: fields, Warnings: []document.SourceMetadataWarningV1{}}
	if s != nil {
		canonical, _, err := document.MarshalSourceMetadataV1(metadata)
		require.NoError(t, err)
		_, err = s.PublishSourceMetadata(t.Context(), blobHash, fingerprint, canonical)
		require.NoError(t, err)
	}
	return photostore.PhotoCaptureIdentityFromMetadata(metadata)
}

func checkPhotoImportEditedSourceBecomesNewVersion(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(t.TempDir(), "cam")
	raw := storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.ARW"), photostore.PhotoRoleRAW, photoImportTestHash("raw"), "image/x-sony-arw")
	jpg := func(hash string) photostore.PhotoImportMember {
		return storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.JPG"), photostore.PhotoRoleImage, photoImportTestHash(hash), "image/jpeg")
	}
	xmp := func(hash string) photostore.PhotoImportMember {
		return storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.XMP"), photostore.PhotoRoleSidecar, photoImportTestHash(hash), "application/rdf+xml")
	}
	first, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(raw, jpg("jpg-v1"), xmp("xmp-v1")))
	require.NoError(t, err)
	sidecar := first.Nodes[2]
	captureID := publishTestPhotoCaptureMetadata(t, s, photoImportTestHash("jpg-v1"), photoImportTestHash("extractor"), "2025-01-10T09:00:00", "Canon", "Canon EOS R5", "BODY-1")

	edited, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(raw, jpg("jpg-v1"), xmp("xmp-v2")))
	require.NoError(t, err)
	assert.True(t, edited.Added)
	editedJPEGGroup := storetest.PhotoImportTestGroup(raw, jpg("jpg-v2"), xmp("xmp-v2"))
	editedJPEGGroup.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{photoImportTestHash("jpg-v2"): captureID}
	_, err = s.IngestPhotoGroup(ctx, run, editedJPEGGroup)
	require.NoError(t, err)

	asset := storetest.MustPhotoAsset(t, s, first.Nodes[0].ID)
	roles := make(map[string]int)
	for _, file := range asset.Files {
		roles[file.Role]++
	}
	assert.Equal(t, map[string]int{photostore.PhotoRoleRAW: 1, photostore.PhotoRoleImage: 1, photostore.PhotoRoleSidecar: 1}, roles)
	var files int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes WHERE kind='file'`).Scan(&files))
	assert.Equal(t, 3, files)
	current, err := s.NodeByID(ctx, sidecar.ID)
	require.NoError(t, err)
	assert.Equal(t, photoImportTestHash("xmp-v2"), current.BlobHash)
	currentJPEG, err := s.NodeByID(ctx, first.Nodes[1].ID)
	require.NoError(t, err)
	assert.Equal(t, photoImportTestHash("jpg-v2"), currentJPEG.BlobHash)
}

func checkPhotoImportReusedMemoryCardPreservesDistinctPhotos(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	extractor := photoImportTestHash("extractor-current")
	staleExtractor := photoImportTestHash("extractor-stale")

	t.Run("single_jpeg_reuse_and_edit", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		card := filepath.Join(t.TempDir(), "card", "DCIM", "100CANON")
		path := filepath.Join(card, "IMG_0001.JPG")
		run, err := s.BeginIngest(ctx, "photo-import", card)
		require.NoError(t, err)

		card1 := storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, photoImportTestHash("card-1-jpg"), "image/jpeg")
		first, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(card1))
		require.NoError(t, err)
		require.True(t, first.Added)
		publishTestPhotoCaptureMetadata(t, s, card1.BlobHash, extractor, "2025-01-10T09:00:00", "Canon", "Canon EOS R5", "BODY-1")

		// Different capture time from the same camera on a reused memory card creates a new photo.
		card2 := storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, photoImportTestHash("card-2-jpg"), "image/jpeg")
		card2ID := publishTestPhotoCaptureMetadata(t, nil, card2.BlobHash, extractor, "2025-02-15T14:30:00", "Canon", "Canon EOS R5", "BODY-1")
		card2Group := storetest.PhotoImportTestGroup(card2)
		card2Group.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{card2.BlobHash: card2ID}
		second, err := s.IngestPhotoGroup(ctx, run, card2Group)
		require.NoError(t, err)
		require.True(t, second.Added)
		require.NotEqual(t, first.Nodes[0].ID, second.Nodes[0].ID)
		require.NotEqual(t, first.Asset.ID, second.Asset.ID)
		assert.Equal(t, "IMG_0001 (2).JPG", second.Nodes[0].Name)
		publishTestPhotoCaptureMetadata(t, s, card2.BlobHash, staleExtractor, "2025-02-15T14:30:00", "Canon", "Canon EOS R5", "BODY-1")

		// Card 1 remains intact with its original content and single version.
		keptFirst, err := s.NodeByID(ctx, first.Nodes[0].ID)
		require.NoError(t, err)
		assert.Equal(t, card1.BlobHash, keptFirst.BlobHash)
		_, firstVersions, err := s.ContentVersions(ctx, first.Nodes[0].ID, 10, 0)
		require.NoError(t, err)
		assert.Equal(t, 1, firstVersions)

		// Re-importing card 2 with identical bytes skips without creating another photo.
		rerunCard2, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(card2))
		require.NoError(t, err)
		assert.True(t, rerunCard2.Skipped)
		assert.False(t, rerunCard2.Added)
		assert.Equal(t, second.Nodes[0].ID, rerunCard2.Nodes[0].ID)

		// Editing card 2's photo in place (same capture time and camera) updates card 2 and leaves card 1 untouched.
		card2Edited := storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, photoImportTestHash("card-2-jpg-edited"), "image/jpeg")
		candidates, err := s.PhotoImportChangedSourceCandidates(ctx, []photostore.PhotoImportMember{card2Edited}, extractor)
		require.NoError(t, err)
		assert.Equal(t, []int{0}, candidates.Incoming)
		require.Len(t, candidates.Prior, 1, "only stale-extractor prior blob needs on-demand extraction")
		assert.Equal(t, card2.BlobHash, candidates.Prior[0].SourceSHA256)

		card2EditGroup := storetest.PhotoImportTestGroup(card2Edited)
		card2EditGroup.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{card2Edited.BlobHash: card2ID}
		editedSecond, err := s.IngestPhotoGroup(ctx, run, card2EditGroup)
		require.NoError(t, err)
		assert.True(t, editedSecond.Added)
		assert.Equal(t, second.Nodes[0].ID, editedSecond.Nodes[0].ID)
		assert.Equal(t, second.Asset.ID, editedSecond.Asset.ID)
		assert.Equal(t, card2Edited.BlobHash, editedSecond.Nodes[0].BlobHash)
		keptFirst, err = s.NodeByID(ctx, first.Nodes[0].ID)
		require.NoError(t, err)
		assert.Equal(t, card1.BlobHash, keptFirst.BlobHash)
	})

	t.Run("identity_mismatches_and_subseconds", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		card := filepath.Join(t.TempDir(), "card")
		path := filepath.Join(card, "IMG_0001.JPG")
		run, err := s.BeginIngest(ctx, "photo-import", card)
		require.NoError(t, err)

		card1 := storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, photoImportTestHash("subsec-1"), "image/jpeg")
		first, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(card1))
		require.NoError(t, err)
		publishTestPhotoCaptureMetadata(t, s, card1.BlobHash, extractor, "2025-01-10T09:00:00.25", "Canon", "Canon EOS R5", "BODY-1")

		// Equivalent subsecond precision (.25 vs .250) with the same camera is treated as an edit.
		sameSubsec := storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, photoImportTestHash("subsec-1-edit"), "image/jpeg")
		sameSubsecID := publishTestPhotoCaptureMetadata(t, nil, sameSubsec.BlobHash, extractor, "2025-01-10T09:00:00.250", "CANON", "canon eos r5", "BODY-1")
		sameSubsecGroup := storetest.PhotoImportTestGroup(sameSubsec)
		sameSubsecGroup.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{sameSubsec.BlobHash: sameSubsecID}
		edited, err := s.IngestPhotoGroup(ctx, run, sameSubsecGroup)
		require.NoError(t, err)
		assert.Equal(t, first.Nodes[0].ID, edited.Nodes[0].ID)
		publishTestPhotoCaptureMetadata(t, s, sameSubsec.BlobHash, extractor, "2025-01-10T09:00:00.250", "Canon", "Canon EOS R5", "BODY-1")

		for _, tc := range []struct {
			name string
			hash string
			id   photostore.PhotoCaptureIdentity
		}{
			{
				name: "different subseconds",
				hash: "diff-subsec",
				id:   publishTestPhotoCaptureMetadata(t, nil, photoImportTestHash("diff-subsec"), extractor, "2025-01-10T09:00:00.50", "Canon", "Canon EOS R5", "BODY-1"),
			},
			{
				name: "different camera model",
				hash: "diff-model",
				id:   publishTestPhotoCaptureMetadata(t, nil, photoImportTestHash("diff-model"), extractor, "2025-01-10T09:00:00.25", "Nikon", "NIKON Z 8", "BODY-1"),
			},
			{
				name: "different body serial",
				hash: "diff-serial",
				id:   publishTestPhotoCaptureMetadata(t, nil, photoImportTestHash("diff-serial"), extractor, "2025-01-10T09:00:00.25", "Canon", "Canon EOS R5", "BODY-2"),
			},
			{
				name: "explicit timezone differs from omitted timezone at same UTC sort key",
				hash: "diff-zone",
				id:   publishTestPhotoCaptureMetadata(t, nil, photoImportTestHash("diff-zone"), extractor, "2025-01-10T11:00:00.25+02:00", "Canon", "Canon EOS R5", "BODY-1"),
			},
			{
				name: "date-only capture timestamp",
				hash: "date-only",
				id:   publishTestPhotoCaptureMetadata(t, nil, photoImportTestHash("date-only"), extractor, "2025-01-10", "Canon", "Canon EOS R5", "BODY-1"),
			},
			{
				name: "missing camera metadata",
				hash: "no-camera",
				id:   publishTestPhotoCaptureMetadata(t, nil, photoImportTestHash("no-camera"), extractor, "2025-01-10T09:00:00.25", "", "", ""),
			},
			{
				name: "missing capture time",
				hash: "no-time",
				id:   publishTestPhotoCaptureMetadata(t, nil, photoImportTestHash("no-time"), extractor, "", "Canon", "Canon EOS R5", "BODY-1"),
			},
		} {
			member := storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, photoImportTestHash(tc.hash), "image/jpeg")
			group := storetest.PhotoImportTestGroup(member)
			group.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{member.BlobHash: tc.id}
			res, err := s.IngestPhotoGroup(ctx, run, group)
			require.NoError(t, err, tc.name)
			assert.True(t, res.Added, tc.name)
			assert.NotEqual(t, first.Nodes[0].ID, res.Nodes[0].ID, tc.name)
			assert.NotEqual(t, first.Asset.ID, res.Asset.ID, tc.name)
		}
	})

	t.Run("docbank_edit_survives_another_card", func(t *testing.T) {
		s := open(t)
		path := filepath.Join(t.TempDir(), "IMG_0001.JPG")
		card := func(hash string) photostore.PhotoImportGroup {
			group := storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, storetest.FakeHash(hash), "image/jpeg"))
			group.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{
				storetest.FakeHash("a"): {CaptureSortKey: "2025-01-10", CameraModel: "synthetic"}, storetest.FakeHash("crop"): {CaptureSortKey: "2025-01-10", CameraModel: "synthetic"},
				storetest.FakeHash("b"): {CaptureSortKey: "2025-02-15", CameraModel: "synthetic"},
			}
			return group
		}
		first := importPhotoJob(t, s, card("a"))
		editImportedNode(t, s, first.Nodes[0].ID, "crop")
		second := importPhotoJob(t, s, card("b"))
		require.NotEqual(t, first.Nodes[0].ID, second.Nodes[0].ID)
		assertImportKeeps(t, s, card("a"), first.Nodes, "crop")
		assertImportKeeps(t, s, card("b"), second.Nodes, "b")
	})

	t.Run("maker_alone_is_not_a_camera", func(t *testing.T) {
		assert.False(t, photostore.PhotoCaptureIdentity{CaptureSortKey: "2025-01-10T09:00:00", CameraMake: "canon"}.Complete())
	})

	t.Run("paired_raw_jpeg_xmp_reuse", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		pairedDir := filepath.Join(t.TempDir(), "paired")
		run, err := s.BeginIngest(ctx, "photo-import", pairedDir)
		require.NoError(t, err)
		rawPath := filepath.Join(pairedDir, "DSC_0001.ARW")
		jpgPath := filepath.Join(pairedDir, "DSC_0001.JPG")
		xmpPath := filepath.Join(pairedDir, "DSC_0001.XMP")

		shot1RAW := storetest.PhotoImportTestMember(rawPath, photostore.PhotoRoleRAW, photoImportTestHash("shot1-raw"), "image/x-sony-arw")
		shot1JPG := storetest.PhotoImportTestMember(jpgPath, photostore.PhotoRoleImage, photoImportTestHash("shot1-jpg"), "image/jpeg")
		shot1XMP := storetest.PhotoImportTestMember(xmpPath, photostore.PhotoRoleSidecar, photoImportTestHash("shot1-xmp"), "application/rdf+xml")
		shot1, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(shot1RAW, shot1JPG, shot1XMP))
		require.NoError(t, err)
		require.Len(t, shot1.Asset.Files, 3)
		publishTestPhotoCaptureMetadata(t, s, shot1RAW.BlobHash, extractor, "2025-03-01T10:00:00", "SONY", "ILCE-7M4", "")
		publishTestPhotoCaptureMetadata(t, s, shot1JPG.BlobHash, extractor, "2025-03-01T10:00:00", "SONY", "ILCE-7M4", "")

		shot2ID := publishTestPhotoCaptureMetadata(t, nil, photoImportTestHash("shot2"), extractor, "2025-04-01T10:00:00", "SONY", "ILCE-7M4", "")
		shot2RAW := storetest.PhotoImportTestMember(rawPath, photostore.PhotoRoleRAW, photoImportTestHash("shot2-raw"), "image/x-sony-arw")
		shot2JPG := storetest.PhotoImportTestMember(jpgPath, photostore.PhotoRoleImage, photoImportTestHash("shot2-jpg"), "image/jpeg")
		shot2XMP := storetest.PhotoImportTestMember(xmpPath, photostore.PhotoRoleSidecar, photoImportTestHash("shot2-xmp"), "application/rdf+xml")
		shot2Group := storetest.PhotoImportTestGroup(shot2RAW, shot2JPG, shot2XMP)
		shot2Group.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{shot2RAW.BlobHash: shot2ID, shot2JPG.BlobHash: shot2ID}
		shot2, err := s.IngestPhotoGroup(ctx, run, shot2Group)
		require.NoError(t, err)
		assert.True(t, shot2.Added)
		assert.Nil(t, shot2.Ambiguity)
		assert.NotEqual(t, shot1.Asset.ID, shot2.Asset.ID)
		assert.Len(t, shot2.Asset.Files, 3)
		for i := range 3 {
			assert.NotEqual(t, shot1.Nodes[i].ID, shot2.Nodes[i].ID)
		}
		shot1Sidecar, err := s.NodeByID(ctx, shot1.Nodes[2].ID)
		require.NoError(t, err)
		assert.Equal(t, shot1XMP.BlobHash, shot1Sidecar.BlobHash, "reused card must not overwrite older photo's sidecar")

		// Even an identical-bytes XMP on a 3rd card stays attached to the 3rd photo rather than stealing shot 1's sidecar.
		shot3ID := publishTestPhotoCaptureMetadata(t, nil, photoImportTestHash("shot3"), extractor, "2025-05-01T10:00:00", "SONY", "ILCE-7M4", "")
		shot3RAW := storetest.PhotoImportTestMember(rawPath, photostore.PhotoRoleRAW, photoImportTestHash("shot3-raw"), "image/x-sony-arw")
		shot3XMP := storetest.PhotoImportTestMember(xmpPath, photostore.PhotoRoleSidecar, shot1XMP.BlobHash, "application/rdf+xml")
		shot3Group := storetest.PhotoImportTestGroup(shot3RAW, shot3XMP)
		shot3Group.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{shot3RAW.BlobHash: shot3ID}
		shot3, err := s.IngestPhotoGroup(ctx, run, shot3Group)
		require.NoError(t, err)
		assert.True(t, shot3.Added)
		assert.Nil(t, shot3.Ambiguity)
		assert.NotEqual(t, shot1.Asset.ID, shot3.Asset.ID)
		assert.NotEqual(t, shot1.Nodes[2].ID, shot3.Nodes[1].ID)
		assert.Len(t, shot3.Asset.Files, 2)
		again, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(shot3RAW, shot3XMP))
		require.NoError(t, err)
		assert.True(t, again.Skipped)
		assert.Nil(t, again.Ambiguity)
		assert.Equal(t, shot3.Nodes[1].ID, again.Nodes[1].ID)

		// Editing shot 2's XMP while re-importing shot 2 updates shot 2's sidecar and leaves shot 1's sidecar untouched.
		shot2XMPEdited := storetest.PhotoImportTestMember(xmpPath, photostore.PhotoRoleSidecar, photoImportTestHash("shot2-xmp-v2"), "application/rdf+xml")
		updatedShot2, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(shot2RAW, shot2JPG, shot2XMPEdited))
		require.NoError(t, err)
		assert.True(t, updatedShot2.Added)
		assert.Equal(t, shot2.Asset.ID, updatedShot2.Asset.ID)
		assert.Equal(t, shot2.Nodes[2].ID, updatedShot2.Nodes[2].ID)
		assert.Equal(t, shot2XMPEdited.BlobHash, updatedShot2.Nodes[2].BlobHash)
		shot1Sidecar, err = s.NodeByID(ctx, shot1.Nodes[2].ID)
		require.NoError(t, err)
		assert.Equal(t, shot1XMP.BlobHash, shot1Sidecar.BlobHash)

		// So does an edit that gives shot 2's XMP the same bytes as shot 1's.
		equal, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(shot2RAW, shot2JPG, shot1XMP))
		require.NoError(t, err)
		assert.Nil(t, equal.Ambiguity)
		assert.Equal(t, shot2.Nodes[2].ID, equal.Nodes[2].ID)
		assert.Equal(t, shot1XMP.BlobHash, equal.Nodes[2].BlobHash)
	})

	t.Run("multi_photo_group_keeps_sidecar", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		dir := filepath.Join(t.TempDir(), "multi")
		run, err := s.BeginIngest(ctx, "photo-import", dir)
		require.NoError(t, err)
		arw := storetest.PhotoImportTestMember(filepath.Join(dir, "IMG_0001.ARW"), photostore.PhotoRoleRAW, photoImportTestHash("multi-arw"), "image/x-sony-arw")
		dng := storetest.PhotoImportTestMember(filepath.Join(dir, "IMG_0001.DNG"), photostore.PhotoRoleRAW, photoImportTestHash("multi-dng"), "image/x-adobe-dng")
		xmp := storetest.PhotoImportTestMember(filepath.Join(dir, "IMG_0001.XMP"), photostore.PhotoRoleSidecar, photoImportTestHash("multi-xmp-v1"), "application/rdf+xml")

		first, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, xmp))
		require.NoError(t, err)
		require.Len(t, first.Asset.Files, 2)
		sidecarID := first.Nodes[1].ID

		second, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, dng, xmp))
		require.NoError(t, err)
		require.NotNil(t, second.Ambiguity)
		assert.Equal(t, photostore.PhotoImportMultipleRAW, second.Ambiguity.Reason)

		// Repeating the ambiguous group with unchanged files skips and keeps the existing sidecar.
		third, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, dng, xmp))
		require.NoError(t, err)
		assert.True(t, third.Skipped)
		assert.False(t, third.Added)
		assert.Equal(t, sidecarID, third.Nodes[2].ID)

		// Browser CreateOnly repeat also skips without creating a duplicate sidecar.
		createOnly := storetest.PhotoImportTestGroup(arw, dng, xmp)
		createOnly.CreateOnly = true
		thirdCreateOnly, err := s.IngestPhotoGroup(ctx, run, createOnly)
		require.NoError(t, err)
		assert.True(t, thirdCreateOnly.Skipped)
		assert.Equal(t, sidecarID, thirdCreateOnly.Nodes[2].ID)

		// Editing the XMP updates the photo's existing sidecar rather than creating an unattached copy.
		xmpEdited := storetest.PhotoImportTestMember(filepath.Join(dir, "IMG_0001.XMP"), photostore.PhotoRoleSidecar, photoImportTestHash("multi-xmp-v2"), "application/rdf+xml")
		edited, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, dng, xmpEdited))
		require.NoError(t, err)
		assert.True(t, edited.Added)
		assert.Equal(t, sidecarID, edited.Nodes[2].ID)
		updatedSidecar, err := s.NodeByID(ctx, sidecarID)
		require.NoError(t, err)
		assert.Equal(t, xmpEdited.BlobHash, updatedSidecar.BlobHash)
	})

	t.Run("reused_card_preserves_unattached_sidecar", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		dir := filepath.Join(t.TempDir(), "unattached")
		run, err := s.BeginIngest(ctx, "photo-import", dir)
		require.NoError(t, err)
		arwPath := filepath.Join(dir, "IMG_0001.ARW")
		dngPath := filepath.Join(dir, "IMG_0001.DNG")
		xmpPath := filepath.Join(dir, "IMG_0001.XMP")

		// Card 1 is ambiguous (ARW+DNG+XMP), leaving its XMP unattached.
		c1ARW := storetest.PhotoImportTestMember(arwPath, photostore.PhotoRoleRAW, photoImportTestHash("u1-arw"), "image/x-sony-arw")
		c1DNG := storetest.PhotoImportTestMember(dngPath, photostore.PhotoRoleRAW, photoImportTestHash("u1-dng"), "image/x-adobe-dng")
		c1XMP := storetest.PhotoImportTestMember(xmpPath, photostore.PhotoRoleSidecar, photoImportTestHash("u1-xmp"), "application/rdf+xml")
		c1, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(c1ARW, c1DNG, c1XMP))
		require.NoError(t, err)
		require.NotNil(t, c1.Ambiguity)
		unattachedXMPID := c1.Nodes[2].ID
		_, err = s.PhotoAssetForNode(ctx, unattachedXMPID)
		require.ErrorIs(t, err, corestore.ErrNotFound)
		publishTestPhotoCaptureMetadata(t, s, c1ARW.BlobHash, extractor, "2025-06-01T10:00:00", "SONY", "ILCE-7M4", "")

		// Editing the unattached XMP while rescanning Card 1 updates the single unattached file in place.
		c1XMPEdited := storetest.PhotoImportTestMember(xmpPath, photostore.PhotoRoleSidecar, photoImportTestHash("u1-xmp-v2"), "application/rdf+xml")
		c1Edit, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(c1ARW, c1DNG, c1XMPEdited))
		require.NoError(t, err)
		assert.True(t, c1Edit.Added)
		assert.Equal(t, unattachedXMPID, c1Edit.Nodes[2].ID)
		updatedUnattached, err := s.NodeByID(ctx, unattachedXMPID)
		require.NoError(t, err)
		assert.Equal(t, c1XMPEdited.BlobHash, updatedUnattached.BlobHash)

		// Card 2 has a different RAW and different XMP at the same paths.
		c2ARW := storetest.PhotoImportTestMember(arwPath, photostore.PhotoRoleRAW, photoImportTestHash("u2-arw"), "image/x-sony-arw")
		c2XMP := storetest.PhotoImportTestMember(xmpPath, photostore.PhotoRoleSidecar, photoImportTestHash("u2-xmp"), "application/rdf+xml")
		c2ID := publishTestPhotoCaptureMetadata(t, nil, c2ARW.BlobHash, extractor, "2025-07-01T10:00:00", "SONY", "ILCE-7M4", "")
		c2Group := storetest.PhotoImportTestGroup(c2ARW, c2XMP)
		c2Group.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{c2ARW.BlobHash: c2ID}
		c2, err := s.IngestPhotoGroup(ctx, run, c2Group)
		require.NoError(t, err)
		assert.True(t, c2.Added)
		assert.Nil(t, c2.Ambiguity)
		assert.Len(t, c2.Asset.Files, 2)
		assert.NotEqual(t, unattachedXMPID, c2.Nodes[1].ID)

		// Card 1's unattached XMP stays untouched and unattached.
		keptXMP, err := s.NodeByID(ctx, unattachedXMPID)
		require.NoError(t, err)
		assert.Equal(t, c1XMPEdited.BlobHash, keptXMP.BlobHash)
		_, err = s.PhotoAssetForNode(ctx, unattachedXMPID)
		require.ErrorIs(t, err, corestore.ErrNotFound)
	})

	t.Run("reattached_sidecar_unchanged_rescan_reports_ambiguity", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		dir := filepath.Join(t.TempDir(), "reattached")
		run, err := s.BeginIngest(ctx, "photo-import", dir)
		require.NoError(t, err)
		arw := storetest.PhotoImportTestMember(filepath.Join(dir, "IMG_0001.ARW"), photostore.PhotoRoleRAW, photoImportTestHash("re-arw"), "image/x-sony-arw")
		xmp := storetest.PhotoImportTestMember(filepath.Join(dir, "IMG_0001.XMP"), photostore.PhotoRoleSidecar, photoImportTestHash("re-xmp"), "application/rdf+xml")
		other := storetest.PhotoImportTestMember(filepath.Join(dir, "IMG_0002.JPG"), photostore.PhotoRoleImage, photoImportTestHash("re-other"), "image/jpeg")

		first, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, xmp))
		require.NoError(t, err)
		otherRes, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(other))
		require.NoError(t, err)
		sidecarFile := storetest.FileByRole(first.Asset.Files, photostore.PhotoRoleSidecar)
		_, err = s.DetachPhotoFile(ctx, first.Asset.ID, first.Asset.Revision, sidecarFile.ID, photostore.PhotoDetachOptions{})
		require.NoError(t, err)
		otherImage := storetest.FileByRole(otherRes.Asset.Files, photostore.PhotoRoleImage)
		_, err = s.AttachPhotoFile(ctx, otherRes.Asset.ID, otherRes.Asset.Revision, first.Nodes[1].ID, photostore.PhotoRoleSidecar, &otherImage.ID)
		require.NoError(t, err)

		rescan, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(arw, xmp))
		require.NoError(t, err)
		assert.True(t, rescan.Skipped)
		require.NotNil(t, rescan.Ambiguity)
		assert.Equal(t, photostore.PhotoImportSeparatePhotos, rescan.Ambiguity.Reason)
		assert.Equal(t, first.Nodes[1].ID, rescan.Nodes[1].ID)
	})

	for _, unreadable := range []bool{false, true} {
		t.Run(fmt.Sprintf("preexisting_swapped_history_does_not_overwrite/unreadable=%t", unreadable), func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "swapped")
			path := filepath.Join(dir, "IMG_0001.JPG")

			// Simulate a vault already hit by the old bug: one node with versions [A, B]
			// where A and B have complete, different capture identities and B is current.
			photoA := storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, photoImportTestHash("swap-a"), "image/jpeg")
			first := importPhotoJob(t, s, storetest.PhotoImportTestGroup(photoA))
			photoBHash := photoImportTestHash("swap-b")
			swapped := importPhotoJob(t, s, storetest.SameCapture(storetest.PhotoImportTestGroup(
				storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, photoBHash, "image/jpeg")), photoA.BlobHash, photoBHash))
			replaced := swapped.Nodes[0]
			require.Equal(t, first.Nodes[0].ID, replaced.ID)
			photoAID := publishTestPhotoCaptureMetadata(t, s, photoA.BlobHash, extractor, "2025-01-10T09:00:00", "Canon", "Canon EOS R5", "BODY-1")
			publishTestPhotoCaptureMetadata(t, s, photoBHash, extractor, "2025-02-15T14:30:00", "Canon", "Canon EOS R5", "BODY-1")

			// Candidate lookup must still include A and B so complete identities can be compared.
			candidates, err := s.PhotoImportChangedSourceCandidates(ctx, []photostore.PhotoImportMember{photoA}, staleExtractor)
			require.NoError(t, err)
			assert.Equal(t, []int{0}, candidates.Incoming)
			require.Len(t, candidates.Prior, 1)
			assert.Equal(t, photoBHash, candidates.Prior[0].SourceSHA256)

			// Mounting card A again must add A as a new photo instead of replacing current photo B.
			remount := storetest.PhotoImportTestGroup(photoA)
			remount.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{photoA.BlobHash: photoAID}
			if unreadable {
				// The drive that holds B is away, so B can't be compared.
				remount.CaptureIdentities[photoBHash] = photostore.PhotoCaptureIdentity{Unreadable: true}
			}
			res := importPhotoJob(t, s, remount)
			assert.True(t, res.Added)
			assert.NotEqual(t, first.Nodes[0].ID, res.Nodes[0].ID)
			assert.NotEqual(t, first.Asset.ID, res.Asset.ID)
			keptB, err := s.NodeByID(ctx, first.Nodes[0].ID)
			require.NoError(t, err)
			assert.Equal(t, replaced.BlobHash, keptB.BlobHash)
		})
	}
}

func checkPhotoImportCreateOnlyPreservesGroupContent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name         string
		changedRoles []string
		wantRoles    map[string]int
		sameAsset    bool
		video        bool
	}{
		{
			name:         "all members changed",
			changedRoles: []string{photostore.PhotoRoleRAW, photostore.PhotoRoleImage, photostore.PhotoRoleSidecar},
			wantRoles:    map[string]int{photostore.PhotoRoleRAW: 1, photostore.PhotoRoleImage: 1, photostore.PhotoRoleSidecar: 1},
		},
		{
			name:         "sidecar changed",
			changedRoles: []string{photostore.PhotoRoleSidecar},
			wantRoles:    map[string]int{photostore.PhotoRoleRAW: 1, photostore.PhotoRoleImage: 1, photostore.PhotoRoleSidecar: 2},
			sameAsset:    true,
		},
		{
			name:         "video changed",
			changedRoles: []string{photostore.PhotoRoleVideo},
			wantRoles:    map[string]int{photostore.PhotoRoleVideo: 1},
			video:        true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			root := filepath.Join(t.TempDir(), "camera")
			run, err := s.BeginIngest(ctx, "photo-import", root)
			require.NoError(t, err)
			group := storetest.PhotoImportTestGroup(
				storetest.PhotoImportTestMember(filepath.Join(root, "IMG.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("raw-v1"), "image/x-sony-arw"),
				storetest.PhotoImportTestMember(filepath.Join(root, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("jpg-v1"), "image/jpeg"),
				storetest.PhotoImportTestMember(filepath.Join(root, "IMG.XMP"), photostore.PhotoRoleSidecar, storetest.FakeHash("xmp-v1"), "application/rdf+xml"),
			)
			if test.video {
				group = storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember(filepath.Join(root, "IMG.MOV"), photostore.PhotoRoleVideo, storetest.FakeHash("mov-v1"), "video/quicktime"))
			}
			group.CreateOnly = true
			first, err := s.IngestPhotoGroup(ctx, run, group)
			require.NoError(t, err)
			require.Len(t, first.Nodes, len(group.Members))
			originals := make([]corestore.Node, len(first.Nodes))
			for i, node := range first.Nodes {
				originals[i], err = s.NodeByID(ctx, node.ID)
				require.NoError(t, err)
			}
			for i, member := range group.Members {
				for _, role := range test.changedRoles {
					if member.Role == role {
						group.Members[i].BlobHash = storetest.FakeHash(role + "-v2")
					}
				}
			}
			edited, err := s.IngestPhotoGroup(ctx, run, group)
			require.NoError(t, err)
			require.Len(t, edited.Nodes, len(group.Members))
			assert.True(t, edited.Added)
			assert.Nil(t, edited.Ambiguity)
			assert.Equal(t, test.sameAsset, first.Asset.ID == edited.Asset.ID)
			for i, original := range originals {
				current, err := s.NodeByID(ctx, original.ID)
				require.NoError(t, err)
				assert.Equal(t, original.BlobHash, current.BlobHash)
				assert.Equal(t, original.Revision, current.Revision)
				assert.Equal(t, original.CurrentVersionID, current.CurrentVersionID)
				assert.Equal(t, group.Members[i].BlobHash, edited.Nodes[i].BlobHash)
				if group.Members[i].BlobHash != original.BlobHash {
					assert.NotEqual(t, original.ID, edited.Nodes[i].ID)
				}
			}
			asset := storetest.MustPhotoAsset(t, s, edited.Nodes[0].ID)
			if test.video {
				assert.Equal(t, photostore.PhotoKindVideo, asset.Kind)
			}
			roles := make(map[string]int)
			raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
			for _, file := range asset.Files {
				roles[file.Role]++
				if file.Role == photostore.PhotoRoleSidecar {
					require.NotNil(t, file.SidecarOfID)
					assert.Equal(t, raw.ID, *file.SidecarOfID)
				}
			}
			assert.Equal(t, test.wantRoles, roles)
		})
	}
}

func checkPhotoImportEditedSourceLeavesSharedNodeAlone(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	first := storetest.PhotoImportTestMember(filepath.Join(t.TempDir(), "a", "IMG.ARW"), photostore.PhotoRoleRAW, photoImportTestHash("raw-v1"), "image/x-sony-arw")
	second := storetest.PhotoImportTestMember(filepath.Join(t.TempDir(), "b", "IMG.ARW"), photostore.PhotoRoleRAW, photoImportTestHash("raw-v1"), "image/x-sony-arw")
	original, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(first))
	require.NoError(t, err)
	shared, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(second))
	require.NoError(t, err)
	require.Equal(t, original.Nodes[0].ID, shared.Nodes[0].ID)

	first.BlobHash = photoImportTestHash("raw-v2")
	captureID := publishTestPhotoCaptureMetadata(t, s, photoImportTestHash("raw-v1"), photoImportTestHash("extractor"), "2025-01-10T09:00:00", "SONY", "ILCE-7M4", "SER-1")
	editedGroup := storetest.PhotoImportTestGroup(first)
	editedGroup.CaptureIdentities = map[string]photostore.PhotoCaptureIdentity{first.BlobHash: captureID}
	edited, err := s.IngestPhotoGroup(ctx, run, editedGroup)
	require.NoError(t, err)
	assert.NotEqual(t, original.Nodes[0].ID, edited.Nodes[0].ID)
	kept, err := s.NodeByID(ctx, original.Nodes[0].ID)
	require.NoError(t, err)
	assert.Equal(t, photoImportTestHash("raw-v1"), kept.BlobHash)
}

// editImportedNode saves a Docbank edit over an imported file.
func editImportedNode(t *testing.T, s *store.Store, nodeID int64, hash string) {
	t.Helper()
	node, err := s.NodeByID(t.Context(), nodeID)
	require.NoError(t, err)
	_, _, err = s.ReplaceContent(t.Context(), node.ID, node.Revision, storetest.FakeHash(hash), 4, node.MimeType)
	require.NoError(t, err)
}

// importPhotoJob imports group as its own import job, as every real import is.
func importPhotoJob(t *testing.T, s *store.Store, group photostore.PhotoImportGroup) photostore.PhotoImportResult {
	t.Helper()
	run, err := s.BeginIngest(t.Context(), "photo-import", t.TempDir())
	require.NoError(t, err)
	result, err := s.IngestPhotoGroup(t.Context(), run, group)
	require.NoError(t, err)
	return result
}

// assertImportKeeps imports group again and requires it to report every file
// as already there, leaving each node on the given bytes and adding no file.
func assertImportKeeps(t *testing.T, s *store.Store, group photostore.PhotoImportGroup, nodes []corestore.Node, hashes ...string) {
	t.Helper()
	count := func() (files, photos int) {
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes WHERE kind='file'`).Scan(&files))
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_assets`).Scan(&photos))
		return files, photos
	}
	files, photos := count()
	result := importPhotoJob(t, s, group)
	assert.True(t, result.Skipped)
	require.Len(t, result.Nodes, len(nodes))
	var want, got []string
	for _, hash := range hashes {
		want = append(want, storetest.FakeHash(hash))
	}
	for i, node := range nodes {
		assert.Equal(t, node.ID, result.Nodes[i].ID)
		current, err := s.NodeByID(t.Context(), node.ID)
		require.NoError(t, err)
		got = append(got, current.BlobHash)
	}
	assert.Equal(t, want, got)
	filesAfter, photosAfter := count()
	assert.Equal(t, files, filesAfter)
	assert.Equal(t, photos, photosAfter)
}

func checkPhotoImportUnchangedSourceKeepsEdit(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	type again struct {
		folder     string
		createOnly bool
	}
	for _, test := range []struct {
		name        string
		files       []string
		createOnly  bool
		trashedCopy bool
		again       []again
	}{
		{name: "JPEG", files: []string{"IMG.JPG"}, again: []again{{folder: "first"}, {folder: "second"}}},
		{name: "web JPEG", files: []string{"IMG.JPG"}, createOnly: true,
			again: []again{{folder: "first", createOnly: true}, {folder: "second", createOnly: true}}},
		{name: "RAW", files: []string{"IMG.ARW"}, again: []again{{folder: "first"}, {folder: "second"}}},
		{name: "JPEG and XMP", files: []string{"IMG.JPG", "IMG.XMP"},
			again: []again{{folder: "second"}, {folder: "third", createOnly: true}}},
		{name: "lone XMP", files: []string{"IMG.XMP"}, again: []again{{folder: "first"}}},
		{name: "trashed copy", files: []string{"IMG.JPG"}, trashedCopy: true, again: []again{{folder: "first"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			source := func(folder string, createOnly bool) photostore.PhotoImportGroup {
				group := storetest.PhotoImportTestGroup()
				group.CreateOnly = createOnly
				for _, file := range test.files {
					kind := photostore.ClassifyPhotoSource(file)
					group.Members = append(group.Members,
						storetest.PhotoImportTestMember("browser:"+folder+"/"+file, kind.Role, storetest.FakeHash(file), kind.MediaType))
				}
				return group
			}
			first := importPhotoJob(t, s, source("first", test.createOnly))
			var edits []string
			for _, node := range first.Nodes {
				edits = append(edits, "edit-"+node.Name)
				editImportedNode(t, s, node.ID, "edit-"+node.Name)
			}
			if test.trashedCopy {
				run, err := s.BeginIngest(t.Context(), "cli", t.TempDir())
				require.NoError(t, err)
				duplicate, _, err := s.IngestFile(t.Context(), run, s.RootID(), "added.JPG",
					storetest.FakeHash("IMG.JPG"), 4, "image/jpeg", "browser:first/IMG.JPG", "")
				require.NoError(t, err)
				require.NotEqual(t, first.Nodes[0].ID, duplicate.ID)
				_, _, err = s.Trash(t.Context(), duplicate.ID, duplicate.Revision)
				require.NoError(t, err)
			}

			for _, next := range test.again {
				assertImportKeeps(t, s, source(next.folder, next.createOnly), first.Nodes, edits...)
			}
		})
	}
	t.Run("edited JPEG sidecar after RAW joins", func(t *testing.T) {
		s := open(t)
		root := t.TempDir()
		jpg := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("sidecar-jpg"), "image/jpeg")
		xmp := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.XMP"), photostore.PhotoRoleSidecar, storetest.FakeHash("sidecar-xmp"), "application/rdf+xml")
		raw := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("sidecar-raw"), "image/x-sony-arw")
		first := importPhotoJob(t, s, storetest.PhotoImportTestGroup(jpg, xmp))
		joined := importPhotoJob(t, s, storetest.PhotoImportTestGroup(jpg, raw))
		require.Equal(t, first.Asset.ID, joined.Asset.ID)
		jpegFile := storetest.FileByRole(joined.Asset.Files, photostore.PhotoRoleImage)
		editImportedNode(t, s, first.Nodes[1].ID, "sidecar-xmp-edit")

		browser := storetest.PhotoImportTestGroup(
			storetest.PhotoImportTestMember("browser:card/IMG.ARW", photostore.PhotoRoleRAW, storetest.FakeHash("sidecar-raw"), "image/x-sony-arw"),
			storetest.PhotoImportTestMember("browser:card/IMG.JPG", photostore.PhotoRoleImage, storetest.FakeHash("sidecar-jpg"), "image/jpeg"),
			storetest.PhotoImportTestMember("browser:card/IMG.XMP", photostore.PhotoRoleSidecar, storetest.FakeHash("sidecar-xmp"), "application/rdf+xml"),
		)
		browser.CreateOnly = true
		assertImportKeeps(t, s, browser, []corestore.Node{joined.Nodes[1], first.Nodes[0], first.Nodes[1]}, "sidecar-raw", "sidecar-jpg", "sidecar-xmp-edit")
		asset := storetest.MustPhotoAsset(t, s, first.Nodes[0].ID)
		sidecar := storetest.FileByRole(asset.Files, photostore.PhotoRoleSidecar)
		require.NotNil(t, sidecar.SidecarOfID)
		assert.Equal(t, jpegFile.ID, *sidecar.SidecarOfID)
	})
	t.Run("pruned imported version retained", func(t *testing.T) {
		s := open(t)
		root := t.TempDir()
		cliMember := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("prune-img"), "image/jpeg")
		first := importPhotoJob(t, s, storetest.PhotoImportTestGroup(cliMember))
		editImportedNode(t, s, first.Nodes[0].ID, "prune-img-edit")
		current, err := s.NodeByID(t.Context(), first.Nodes[0].ID)
		require.NoError(t, err)
		pruned, err := s.PruneContentVersions(t.Context(), current.ID, current.Revision, store.VersionPruneSelector{KeepNewest: 1}, true)
		require.NoError(t, err)
		require.Empty(t, pruned.Candidates)
		require.Len(t, pruned.DependencyRetained, 1)
		require.Equal(t, first.Nodes[0].CurrentVersionID, pruned.DependencyRetained[0].ID)

		assertImportKeeps(t, s, storetest.PhotoImportTestGroup(cliMember), first.Nodes, "prune-img-edit")
		browser := storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember("browser:card/IMG.JPG", photostore.PhotoRoleImage, storetest.FakeHash("prune-img"), "image/jpeg"))
		browser.CreateOnly = true
		assertImportKeeps(t, s, browser, first.Nodes, "prune-img-edit")
	})
}

func checkPhotoImportSourceChangedBackInstalls(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	root := t.TempDir()
	source := func(folder, hash string) photostore.PhotoImportGroup {
		return storetest.SameCapture(storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember(filepath.Join(root, folder, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash(hash), "image/jpeg")),
			storetest.FakeHash("a"), storetest.FakeHash("b"), storetest.FakeHash("crop"), storetest.FakeHash("pruned-a"), storetest.FakeHash("pruned-b"), storetest.FakeHash("pruned-c"))
	}
	first := importPhotoJob(t, s, source("one", "a"))
	importPhotoJob(t, s, source("two", "a"))
	editImportedNode(t, s, first.Nodes[0].ID, "crop")

	var changed corestore.Node
	for _, hash := range []string{"b", "a"} {
		result := importPhotoJob(t, s, source("one", hash))
		assert.True(t, result.Added)
		if changed.ID != 0 {
			assert.Equal(t, changed.ID, result.Nodes[0].ID)
		}
		changed = result.Nodes[0]
		assert.Equal(t, storetest.FakeHash(hash), changed.BlobHash)
	}
	assertImportKeeps(t, s, source("two", "a"), first.Nodes, "crop")

	// Pruning keeps the latest version read from an outside path, so an older
	// read cannot be promoted back to latest when the file changes back.
	pruned := importPhotoJob(t, s, source("three", "pruned-a"))
	updated := importPhotoJob(t, s, source("three", "pruned-b"))
	require.Equal(t, pruned.Nodes[0].ID, updated.Nodes[0].ID)
	editImportedNode(t, s, pruned.Nodes[0].ID, "pruned-c")
	current, err := s.NodeByID(t.Context(), pruned.Nodes[0].ID)
	require.NoError(t, err)
	receipt, err := s.PruneContentVersions(t.Context(), current.ID, current.Revision,
		store.VersionPruneSelector{VersionIDs: []string{updated.Nodes[0].CurrentVersionID}}, true)
	require.NoError(t, err)
	require.False(t, receipt.Changed)
	require.Len(t, receipt.DependencyRetained, 1)
	require.Equal(t, updated.Nodes[0].CurrentVersionID, receipt.DependencyRetained[0].ID)
	reverted := importPhotoJob(t, s, source("three", "pruned-a"))
	assert.True(t, reverted.Added)
	assert.False(t, reverted.Skipped)
	assert.Equal(t, current.ID, reverted.Nodes[0].ID)
	assert.Equal(t, storetest.FakeHash("pruned-a"), reverted.Nodes[0].BlobHash)
}

func checkPhotoImportDuplicateRawNextToSeparateJPEGIsReported(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "second")
	raw := storetest.PhotoImportTestMember(filepath.Join(first, "IMG.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("same-raw"), "image/x-sony-arw")
	jpeg := storetest.PhotoImportTestMember(filepath.Join(second, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("same-jpg"), "image/jpeg")
	_, err = s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(raw))
	require.NoError(t, err)
	jpegResult, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(jpeg))
	require.NoError(t, err)
	duplicate := storetest.PhotoImportTestMember(filepath.Join(second, "IMG.ARW"), photostore.PhotoRoleRAW, raw.BlobHash, raw.MediaType)
	reported, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(duplicate, jpeg))
	require.NoError(t, err)
	assert.True(t, reported.Skipped)
	require.NotNil(t, reported.Ambiguity)
	assert.Equal(t, photostore.PhotoImportSeparatePhotos, reported.Ambiguity.Reason)
	jpegAsset, err := s.PhotoAssetByID(ctx, jpegResult.Asset.ID)
	require.NoError(t, err)
	assert.Len(t, jpegAsset.Files, 1)
}

func checkPhotoImportVideoWithSameNameJPEG(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	root := t.TempDir()
	jpeg := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("jpg"), "image/jpeg")
	image, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(jpeg))
	require.NoError(t, err)
	video := storetest.PhotoImportTestMember(filepath.Join(root, "IMG.MOV"), photostore.PhotoRoleVideo, storetest.FakeHash("mov"), "video/quicktime")
	clip, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(video))
	require.NoError(t, err)
	assert.NotEqual(t, image.Asset.ID, clip.Asset.ID)
	assert.Equal(t, photostore.PhotoKindVideo, clip.Asset.Kind)
	assert.Len(t, clip.Asset.Files, 1)
}

func checkPhotoImportSidecarDedupStaysWithinSourceGroup(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(t.TempDir(), "camera")
	sidecarHash := storetest.FakeHash("shared-sidecar")
	first, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("raw-one"), "image/x-sony-arw"),
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.XMP"), photostore.PhotoRoleSidecar, sidecarHash, "application/rdf+xml"),
	))
	require.NoError(t, err)
	second, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0002.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("raw-two"), "image/x-sony-arw"),
		storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0002.XMP"), photostore.PhotoRoleSidecar, sidecarHash, "application/rdf+xml"),
	))
	require.NoError(t, err)
	assert.NotEqual(t, first.Asset.ID, second.Asset.ID)
	assert.Len(t, first.Asset.Files, 2)
	assert.Len(t, second.Asset.Files, 2)
}

func checkPhotoSidecarImageTarget(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	image, err := s.CreateFile(ctx, s.RootID(), "IMG.JPG", storetest.FakeHash("image"), 4, "image/jpeg")
	require.NoError(t, err)
	asset, err := s.PhotoAssetForNode(ctx, image.ID)
	require.NoError(t, err)
	_, err = s.DetachPhotoFile(ctx, asset.ID, asset.Revision, asset.Files[0].ID, photostore.PhotoDetachOptions{})
	require.NoError(t, err)
	asset, err = s.PromotePhotoNode(ctx, image.ID, nil, photostore.PhotoRoleImage, photostore.PhotoKindPhoto)
	require.NoError(t, err)
	sidecar, err := s.CreateFile(ctx, s.RootID(), "IMG.XMP", storetest.FakeHash("sidecar"), 4, "application/rdf+xml")
	require.NoError(t, err)
	imageFile := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
	asset, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &imageFile.ID)
	require.NoError(t, err)
	_, err = s.DetachPhotoFile(ctx, asset.ID, asset.Revision, imageFile.ID, photostore.PhotoDetachOptions{})
	require.Error(t, err)
	asset, err = s.DetachPhotoFile(ctx, asset.ID, asset.Revision, imageFile.ID, photostore.PhotoDetachOptions{ClearDependentSidecars: true})
	require.NoError(t, err)
	assert.Empty(t, asset.Files)
}

func TestPhotoSidecarImageLifecycle(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image, err := s.CreateFile(ctx, s.RootID(), "lifecycle.JPG", storetest.FakeHash("a1"), 4, "image/jpeg")
	require.NoError(t, err)
	asset, err := s.PhotoAssetForNode(ctx, image.ID)
	require.NoError(t, err)
	imageFile := asset.Files[0]
	sidecarOne, err := s.CreateFile(ctx, s.RootID(), "lifecycle-one.XMP", storetest.FakeHash("a2"), 4, "application/rdf+xml")
	require.NoError(t, err)
	sidecarTwo, err := s.CreateFile(ctx, s.RootID(), "lifecycle-two.XMP", storetest.FakeHash("a3"), 4, "application/rdf+xml")
	require.NoError(t, err)
	asset, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecarOne.ID, photostore.PhotoRoleSidecar, &imageFile.ID)
	require.NoError(t, err)
	asset, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecarTwo.ID, photostore.PhotoRoleSidecar, &imageFile.ID)
	require.NoError(t, err)
	require.Len(t, asset.Files, 3)

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	restoredAsset, err := restored.PhotoAssetByID(ctx, asset.ID)
	require.NoError(t, err)
	require.Len(t, restoredAsset.Files, 3)

	_, err = s.DetachPhotoFile(ctx, asset.ID, asset.Revision, imageFile.ID, photostore.PhotoDetachOptions{})
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	asset, err = s.DetachPhotoFile(ctx, asset.ID, asset.Revision, imageFile.ID, photostore.PhotoDetachOptions{ClearDependentSidecars: true})
	require.NoError(t, err)
	assert.Empty(t, asset.Files)

	purgeImage, err := s.CreateFile(ctx, s.RootID(), "purge.JPG", storetest.FakeHash("b1"), 4, "image/jpeg")
	require.NoError(t, err)
	purgeAsset, err := s.PhotoAssetForNode(ctx, purgeImage.ID)
	require.NoError(t, err)
	purgeFile := purgeAsset.Files[0]
	purgeSidecar, err := s.CreateFile(ctx, s.RootID(), "purge.XMP", storetest.FakeHash("b2"), 4, "application/rdf+xml")
	require.NoError(t, err)
	purgeAsset, err = s.AttachPhotoFile(ctx, purgeAsset.ID, purgeAsset.Revision, purgeSidecar.ID, photostore.PhotoRoleSidecar, &purgeFile.ID)
	require.NoError(t, err)
	_, err = s.TrashPhotoAsset(ctx, purgeAsset.ID, purgeAsset.Revision)
	require.NoError(t, err)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	purgedAsset, err := s.PhotoAssetByID(ctx, purgeAsset.ID)
	require.NoError(t, err)
	assert.Empty(t, purgedAsset.Files)
	_, err = s.NodeByID(ctx, purgeSidecar.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkPhotoImportNodeStates(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	directory, _, err := s.MkdirPath(ctx, "/state-dir")
	require.NoError(t, err)
	file, err := s.CreateFile(ctx, directory.ID, "state.txt", storetest.FakeHash("state-file"), 4, "text/plain")
	require.NoError(t, err)
	assert.Equal(t, "dir", directory.Kind)
	assert.Equal(t, "file", file.Kind)
	directory, err = s.NodeByID(ctx, directory.ID)
	require.NoError(t, err)
	trashedDir, _, err := s.Trash(ctx, directory.ID, directory.Revision)
	require.NoError(t, err)
	assert.Equal(t, "dir", trashedDir.Kind)
	trashedFile, err := s.NodeByID(ctx, file.ID)
	require.NoError(t, err)
	assert.Equal(t, "file", trashedFile.Kind)
	require.NotNil(t, trashedFile.TrashedAt)

	group := storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember(
		filepath.Join(t.TempDir(), "state.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("state-import"), "image/jpeg"))
	group.DestinationID = s.RootID()
	result, err := s.IngestPhotoGroup(ctx, run, group)
	require.NoError(t, err)
	require.Len(t, result.Nodes, 1)
	assert.NotEqual(t, file.ID, result.Nodes[0].ID)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	_, err = s.NodeByID(ctx, directory.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.NodeByID(ctx, file.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkPhotoImportVersionStates(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	image, err := s.CreateFile(ctx, s.RootID(), "versions.JPG", storetest.FakeHash("version-current"), 4, "image/jpeg")
	require.NoError(t, err)
	asset, err := s.PhotoAssetForNode(ctx, image.ID)
	require.NoError(t, err)
	original := image.CurrentVersionID
	updated, replacement, err := s.ReplaceContent(ctx, image.ID, image.Revision, storetest.FakeHash("version-replacement"), 4, "image/jpeg")
	require.NoError(t, err)
	assert.Equal(t, asset.ID, storetest.MustPhotoAsset(t, s, image.ID).ID)
	_, revert, source, err := s.RevertContent(ctx, image.ID, updated.Revision, original)
	require.NoError(t, err)
	assert.Equal(t, original, source.ID)
	versions, total, err := s.ContentVersions(ctx, image.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	assert.Len(t, versions, 3)
	assert.Equal(t, revert.ID, versions[0].ID)
	assert.Equal(t, replacement.ID, versions[1].ID)
	preview, err := s.PruneContentVersions(ctx, image.ID, updated.Revision+1, store.VersionPruneSelector{VersionIDs: []string{replacement.ID}}, false)
	require.NoError(t, err)
	assert.False(t, preview.Changed)
	receipt, err := s.PruneContentVersions(ctx, image.ID, updated.Revision+1, store.VersionPruneSelector{VersionIDs: []string{replacement.ID}}, true)
	require.NoError(t, err)
	assert.True(t, receipt.Changed)
	_, err = s.ContentVersionByID(ctx, replacement.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPhotoImportMembershipStates(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	image, err := s.CreateFile(ctx, s.RootID(), "membership.JPG", storetest.FakeHash("membership-image"), 4, "image/jpeg")
	require.NoError(t, err)
	automatic, err := s.PhotoAssetForNode(ctx, image.ID)
	require.NoError(t, err)
	assert.Equal(t, photostore.PhotoRoleImage, automatic.Files[0].Role)
	excluded, err := s.SetPhotoAssetExcluded(ctx, automatic.ID, automatic.Revision, true)
	require.NoError(t, err)
	assert.NotNil(t, excluded.ExcludedAt)
	explicit, err := s.PromotePhotoNode(ctx, image.ID, &excluded.Revision, photostore.PhotoRoleImage, photostore.PhotoKindPhoto)
	require.NoError(t, err)
	assert.Nil(t, explicit.ExcludedAt)

	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(t.TempDir(), "camera")
	group := storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(root, "MEM.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("membership-raw"), "image/x-sony-arw"),
		storetest.PhotoImportTestMember(filepath.Join(root, "MEM.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("membership-jpg"), "image/jpeg"),
	)
	group.DestinationID = s.RootID()
	groupResult, err := s.IngestPhotoGroup(ctx, run, group)
	require.NoError(t, err)
	groupAsset, err := s.PhotoAssetByID(ctx, groupResult.Asset.ID)
	require.NoError(t, err)
	imageFile := storetest.FileByRole(groupAsset.Files, photostore.PhotoRoleImage)
	groupAsset, err = s.SetPhotoDisplay(ctx, groupAsset.ID, groupAsset.Revision, &imageFile.ID)
	require.NoError(t, err)
	preference := "raw"
	_, err = s.SetPhotoSettings(ctx, 1, photostore.PhotoSettingsUpdate{Preference: &preference})
	require.NoError(t, err)
	groupAsset, err = s.PhotoAssetByID(ctx, groupAsset.ID)
	require.NoError(t, err)
	assert.Equal(t, imageFile.ID, *groupAsset.DisplayFileID)
	assert.Equal(t, photostore.PhotoRoleRAW, storetest.FileByRole(groupAsset.Files, photostore.PhotoRoleRAW).Role)
}

func TestPhotoImportMetadata(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	ingestRun, err := source.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	camera := filepath.Join(t.TempDir(), "camera")
	jpeg, err := source.IngestPhotoGroup(ctx, ingestRun, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(camera, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("a1"), "image/jpeg")))
	require.NoError(t, err)
	paired, err := source.IngestPhotoGroup(ctx, ingestRun, storetest.PhotoImportTestGroup(
		storetest.PhotoImportTestMember(filepath.Join(camera, "IMG.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("b2"), "image/x-sony-arw"),
		storetest.PhotoImportTestMember(filepath.Join(camera, "IMG.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("a1"), "image/jpeg")))
	require.NoError(t, err)
	assert.Equal(t, jpeg.Asset.ID, paired.Asset.ID)
	var exported bytes.Buffer
	require.NoError(t, source.ExportMetadata(ctx, &exported))
	assert.Contains(t, exported.String(), `"operation":"import"`)
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	restoredAsset, err := target.PhotoAssetByID(ctx, paired.Asset.ID)
	require.NoError(t, err)
	assert.Len(t, restoredAsset.Files, 2)
}

func checkPhotoImportOperationLifecycle(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	operation, err := s.CreateLocalOperation(ctx, processingstore.StorageOperationKindPhotoImport, `{"source_root":"/camera","destination":"/photos"}`)
	require.NoError(t, err)
	assert.Equal(t, photostore.StorageOperationQueued, operation.State)
	require.Error(t, s.SetStorageOperationTotal(ctx, operation.ID, 3))
	_, err = s.ClaimStorageOperation(ctx, operation.ID)
	require.NoError(t, err)
	require.NoError(t, s.SetStorageOperationTotal(ctx, operation.ID, 3))
	require.NoError(t, s.DeferStorageOperation(ctx, operation.ID, nil))
	require.NoError(t, s.NoteQueuedStorageOperation(ctx, operation.ID, "Waiting for import input"))
	queued, err := s.StorageOperation(ctx, operation.ID)
	require.NoError(t, err)
	require.Equal(t, photostore.StorageOperationQueued, queued.State)
	require.Equal(t, "Waiting for import input", queued.Error)
	resumed, err := s.ClaimStorageOperation(ctx, operation.ID)
	require.NoError(t, err)
	require.Equal(t, photostore.StorageOperationRunning, resumed.State)
	require.Empty(t, resumed.Error)
	require.NoError(t, s.AdvanceStorageOperation(ctx, operation.ID, "", 1, 0, 0, `{"added":1}`))
	require.NoError(t, s.RequestStorageOperationCancel(ctx, operation.ID))
	resumable, err := s.ResumableStorageOperations(ctx)
	require.NoError(t, err)
	require.Len(t, resumable, 1)
	current := resumable[0]
	assert.Equal(t, int64(3), current.TotalObjects)
	assert.Equal(t, int64(1), current.CompletedObjects)
	assert.True(t, current.CancelRequested)
	require.NoError(t, s.FinishStorageOperation(ctx, operation.ID, store.StorageOperationCancelled, current.ReceiptJSON, "", time.Time{}))
	finished, err := s.StorageOperation(ctx, operation.ID)
	require.NoError(t, err)
	assert.Equal(t, `{"added":1}`, finished.ReceiptJSON)
	_, err = s.CreateLocalOperation(ctx, "unknown", `{}`)
	require.ErrorContains(t, err, `unsupported storage operation kind "unknown"`)
}

func checkFinalizeLocalOperationSettlesCancelRace(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	start := func() string {
		operation, err := s.CreateLocalOperation(ctx, processingstore.StorageOperationKindPhotoImport, `{"source_root":"/camera","destination":"/photos"}`)
		require.NoError(t, err)
		_, err = s.ClaimStorageOperation(ctx, operation.ID)
		require.NoError(t, err)
		return operation.ID
	}
	finalized := start()
	cancelled, err := s.FinalizeLocalOperation(ctx, finalized)
	require.NoError(t, err)
	assert.False(t, cancelled)
	require.ErrorIs(t, s.RequestStorageOperationCancel(ctx, finalized), corestore.ErrStorageOperationTerminal)

	requested := start()
	require.NoError(t, s.RequestStorageOperationCancel(ctx, requested))
	cancelled, err = s.FinalizeLocalOperation(ctx, requested)
	require.NoError(t, err)
	assert.True(t, cancelled)
}

func checkPhotoImportRefusesAuditedVault(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	destination, _, err := s.MkdirPath(ctx, "/audited")
	require.NoError(t, err)
	storetest.SeedInitialAuditAuthority(t, s, destination.ID)
	run, err := s.BeginIngest(ctx, "photo-import", t.TempDir())
	require.NoError(t, err)
	group := storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember(filepath.Join(t.TempDir(), "capture.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("audited"), "image/jpeg"))
	group.DestinationID = destination.ID
	_, err = s.IngestPhotoGroup(ctx, run, group)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
}

func checkPhotoImportDestinationCreatesAndReusesPath(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()

	created, err := s.EnsurePhotoImportDestination(ctx, "/photos/2027")
	require.NoError(t, err)
	assert.True(t, created.IsDir())

	reused, err := s.EnsurePhotoImportDestination(ctx, "/photos/2027/")
	require.NoError(t, err)
	assert.Equal(t, created.ID, reused.ID)

	root, err := s.EnsurePhotoImportDestination(ctx, "/")
	require.NoError(t, err)
	assert.Equal(t, s.RootID(), root.ID)

	_, err = s.CreateFile(ctx, s.RootID(), "file", storetest.FakeHash("photo-import-destination-file"), 4, "text/plain")
	require.NoError(t, err)
	_, err = s.EnsurePhotoImportDestination(ctx, "/file/child")
	require.ErrorIs(t, err, corestore.ErrNotDir)
}

func checkPhotoImportDestinationRollsBackOnInvalidComponent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	before, err := s.NodeByID(ctx, s.RootID())
	require.NoError(t, err)

	_, err = s.EnsurePhotoImportDestination(ctx, "/rollback/.")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidName)

	_, err = s.NodeByPath(ctx, "/rollback")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	after, err := s.NodeByID(ctx, s.RootID())
	require.NoError(t, err)
	assert.Equal(t, before.Revision, after.Revision)
}

func checkPhotoImportDestinationRejectsAuditedVault(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	parent, err := s.Mkdir(ctx, s.RootID(), "audited")
	require.NoError(t, err)
	before, err := s.NodeByID(ctx, parent.ID)
	require.NoError(t, err)
	plan, err := s.PreviewInitialAudit(ctx, parent.ID, "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(ctx, plan)
	require.NoError(t, err)

	_, err = s.PreparePhotoImportDestination(ctx, "/audited/new/nested")
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = s.EnsurePhotoImportDestination(ctx, "/audited/new/nested")
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = s.NodeByPath(ctx, "/audited/new")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.NodeByPath(ctx, "/audited/new/nested")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	after, err := s.NodeByID(ctx, parent.ID)
	require.NoError(t, err)
	assert.Equal(t, before.Revision, after.Revision)
}

func checkPreparePhotoImportDestination(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	_, err := s.PreparePhotoImportDestination(ctx, "/")
	require.NoError(t, err)
	// Enter the real writer path so both engines hold their writer lock.
	require.NoError(t, s.WithStorageTx(ctx, func(*sql.Tx) error {
		// A hang guard: preparation must finish while the writer remains held.
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := s.PreparePhotoImportDestination(readCtx, "/missing/nested")
		return err
	}))
	_, err = s.NodeByPath(ctx, "/missing")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.EnsurePhotoImportDestination(ctx, "/photos/existing")
	require.NoError(t, err)
	_, err = s.PreparePhotoImportDestination(ctx, "/photos/existing/new")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "file", storetest.FakeHash("destination-check"), 4, "text/plain")
	require.NoError(t, err)
	_, err = s.PreparePhotoImportDestination(ctx, "/file/child")
	require.ErrorIs(t, err, corestore.ErrNotDir)
	_, err = s.PreparePhotoImportDestination(ctx, "/missing/.")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidName)
}

func checkBrowserPhotoDirectoryContinuation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	for _, source := range []string{"first", "second"} {
		run, err := s.BeginIngest(ctx, "photo-import", "browser: selection")
		require.NoError(t, err)
		member := storetest.PhotoImportTestMember("browser:"+source+"/preview.JPG", photostore.PhotoRoleImage, storetest.FakeHash(source), "image/jpeg")
		_, err = s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(member))
		require.NoError(t, err)
	}
	members := []photostore.PhotoImportMember{
		{OriginalPath: "browser:new/Card/renamed.JPG", BlobHash: storetest.FakeHash("first")},
		{OriginalPath: "browser:new/Card/sibling.JPG", BlobHash: storetest.FakeHash("new")},
		{OriginalPath: "browser:new/Other/independent.JPG", BlobHash: storetest.FakeHash("unmatched")},
		{OriginalPath: "browser:new/Card/unhashed.JPG"},
	}
	resolved, err := s.ResolveBrowserPhotoPaths(ctx, members)
	require.NoError(t, err)
	require.Equal(t, []string{"browser:first/renamed.JPG", "browser:first/sibling.JPG", "browser:new/Other/independent.JPG", "browser:first/unhashed.JPG"}, resolved)
	members = append(members,
		photostore.PhotoImportMember{OriginalPath: "browser:new/Card/another.JPG", BlobHash: storetest.FakeHash("second")},
		photostore.PhotoImportMember{OriginalPath: "browser:new/Separate/preview.JPG", BlobHash: storetest.FakeHash("first")})
	resolved, err = s.ResolveBrowserPhotoPaths(ctx, members)
	require.NoError(t, err)
	require.Equal(t, []string{"browser:new/Card/renamed.JPG", "browser:new/Card/sibling.JPG", "browser:new/Other/independent.JPG", "browser:new/Card/unhashed.JPG", "browser:new/Card/another.JPG", "browser:first/preview.JPG"}, resolved)
	// A photo edited in Docbank still lends its folder to new pictures.
	run, err := s.BeginIngest(ctx, "photo-import", "browser: selection")
	require.NoError(t, err)
	edited, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember("browser:third/preview.JPG", photostore.PhotoRoleImage, storetest.FakeHash("third"), "image/jpeg")))
	require.NoError(t, err)
	editImportedNode(t, s, edited.Nodes[0].ID, "third-edit")
	resolved, err = s.ResolveBrowserPhotoPaths(ctx, []photostore.PhotoImportMember{
		{OriginalPath: "browser:new/Edited/preview.JPG", BlobHash: storetest.FakeHash("third")},
		{OriginalPath: "browser:new/Edited/sibling.JPG", BlobHash: storetest.FakeHash("new")},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"browser:third/preview.JPG", "browser:third/sibling.JPG"}, resolved)
	// A photo edited through a photo checkout still lends its browser folder to new pictures.
	run, err = s.BeginIngest(ctx, "photo-import", "browser: selection")
	require.NoError(t, err)
	checkedOut, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember("browser:checkout/preview.JPG", photostore.PhotoRoleImage, storetest.FakeHash("checkout"), "image/jpeg")))
	require.NoError(t, err)
	checkoutEditAsset(t, s, checkedOut.Asset.ID, "checkout-edit")
	resolved, err = s.ResolveBrowserPhotoPaths(ctx, []photostore.PhotoImportMember{
		{OriginalPath: "browser:new/Checkout/preview.JPG", BlobHash: storetest.FakeHash("checkout")},
		{OriginalPath: "browser:new/Checkout/sibling.JPG", BlobHash: storetest.FakeHash("new")},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"browser:checkout/preview.JPG", "browser:checkout/sibling.JPG"}, resolved)
	// A genuine filesystem claim on the current version still takes priority over earlier browser history.
	run, err = s.BeginIngest(ctx, "photo-import", "browser: selection")
	require.NoError(t, err)
	takenOver, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember("browser:taken-over/preview.JPG", photostore.PhotoRoleImage, storetest.FakeHash("taken-over-v1"), "image/jpeg")))
	require.NoError(t, err)
	editImportedNode(t, s, takenOver.Nodes[0].ID, "taken-over-v2")
	fsRun, err := s.BeginIngest(ctx, "photo-import", "/card")
	require.NoError(t, err)
	fsMatch, err := s.IngestPhotoGroup(ctx, fsRun, storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember("/card/taken-over.JPG", photostore.PhotoRoleImage, storetest.FakeHash("taken-over-v2"), "image/jpeg")))
	require.NoError(t, err)
	require.Equal(t, takenOver.Nodes[0].ID, fsMatch.Nodes[0].ID)
	resolved, err = s.ResolveBrowserPhotoPaths(ctx, []photostore.PhotoImportMember{
		{OriginalPath: "browser:new/FS/preview.JPG", BlobHash: storetest.FakeHash("taken-over-v1")},
		{OriginalPath: "browser:new/FS/sibling.JPG", BlobHash: storetest.FakeHash("new")},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"browser:new/FS/preview.JPG", "browser:new/FS/sibling.JPG"}, resolved)
	// An earlier URL origin must not hide the browser folder after a Docbank edit.
	urlRun, err := s.BeginIngest(ctx, "url", "https://example.com/photo.jpg")
	require.NoError(t, err)
	urlNode, _, err := s.IngestFile(ctx, urlRun, s.RootID(), "from-url.JPG", storetest.FakeHash("from-url"), 4, "image/jpeg", "https://example.com/photo.jpg", "")
	require.NoError(t, err)
	browserRun, err := s.BeginIngest(ctx, "photo-import", "browser: selection")
	require.NoError(t, err)
	matched, err := s.IngestPhotoGroup(ctx, browserRun, storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember("browser:from-url/preview.JPG", photostore.PhotoRoleImage, storetest.FakeHash("from-url"), "image/jpeg")))
	require.NoError(t, err)
	require.Equal(t, urlNode.ID, matched.Nodes[0].ID)
	editImportedNode(t, s, urlNode.ID, "from-url-edit")
	resolved, err = s.ResolveBrowserPhotoPaths(ctx, []photostore.PhotoImportMember{
		{OriginalPath: "browser:new/URL/preview.JPG", BlobHash: storetest.FakeHash("from-url")},
		{OriginalPath: "browser:new/URL/sibling.JPG", BlobHash: storetest.FakeHash("new")},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"browser:from-url/preview.JPG", "browser:from-url/sibling.JPG"}, resolved)
	// Hidden and excluded photos never lend their source to a continuation.
	for _, state := range []string{"hidden", "excluded"} {
		run, err := s.BeginIngest(ctx, "photo-import", "browser: "+state)
		require.NoError(t, err)
		result, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(storetest.PhotoImportTestMember("browser:"+state+"/preview.JPG", photostore.PhotoRoleImage, storetest.FakeHash(state), "image/jpeg")))
		require.NoError(t, err)
		if state == "hidden" {
			require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
			_, err = s.SetPhotoAssetHidden(ctx, result.Asset.ID, result.Asset.Revision, true)
		} else {
			_, err = s.SetPhotoAssetExcluded(ctx, result.Asset.ID, result.Asset.Revision, true)
		}
		require.NoError(t, err)
		resolved, err = s.ResolveBrowserPhotoPaths(ctx, []photostore.PhotoImportMember{
			{OriginalPath: "browser:new/" + state + "/preview.JPG", BlobHash: storetest.FakeHash(state)},
			{OriginalPath: "browser:new/" + state + "/sibling.JPG", BlobHash: storetest.FakeHash("new")},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"browser:new/" + state + "/preview.JPG", "browser:new/" + state + "/sibling.JPG"}, resolved)
	}
}

func checkBrowserPhotoSizeCandidates(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	ingest := func(source, name string, size int64) photostore.PhotoImportResult {
		run, err := s.BeginIngest(ctx, "photo-import", "browser: selection")
		require.NoError(t, err)
		member := storetest.PhotoImportTestMember(source+"/"+name, photostore.PhotoRoleImage, storetest.FakeHash(name), "image/jpeg")
		member.Size = size
		result, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(member))
		require.NoError(t, err)
		return result
	}
	eligible := ingest("browser:prior", "eligible.JPG", 11)
	editImportedNode(t, s, eligible.Nodes[0].ID, "eligible-edit")
	checkedOut := ingest("browser:prior", "checkout.JPG", 19)
	checkoutEditAsset(t, s, checkedOut.Asset.ID, "checkout-size-edit")
	hidden := ingest("browser:prior", "hidden.JPG", 12)
	_, err := s.SetPhotoAssetHidden(ctx, hidden.Asset.ID, hidden.Asset.Revision, true)
	require.NoError(t, err)
	excluded := ingest("browser:prior", "excluded.JPG", 13)
	_, err = s.SetPhotoAssetExcluded(ctx, excluded.Asset.ID, excluded.Asset.Revision, true)
	require.NoError(t, err)
	ingest("/card", "local.JPG", 14)
	trashed := ingest("browser:prior", "trashed.JPG", 15)
	_, _, err = s.Trash(ctx, trashed.Nodes[0].ID, trashed.Nodes[0].Revision)
	require.NoError(t, err)
	run, err := s.BeginIngest(ctx, "photo-import", "browser: selection")
	require.NoError(t, err)
	image := storetest.PhotoImportTestMember("browser:prior/paired.JPG", photostore.PhotoRoleImage, storetest.FakeHash("paired"), "image/jpeg")
	image.Size = 16
	sidecar := storetest.PhotoImportTestMember("browser:prior/paired.JPG.xmp", photostore.PhotoRoleSidecar, storetest.FakeHash("paired-xmp"), "application/rdf+xml")
	sidecar.Size = 17
	_, err = s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(image, sidecar))
	require.NoError(t, err)

	candidates, err := s.BrowserPhotoSizeCandidates(ctx, []int64{11, 12, 13, 14, 15, 16, 17, 18, 19})
	require.NoError(t, err)
	require.Equal(t, map[int64]bool{11: true, 16: true, 19: true}, candidates)
	candidates, err = s.BrowserPhotoSizeCandidates(ctx, []int64{18})
	require.NoError(t, err)
	require.Empty(t, candidates)
}

func checkoutEditAsset(t *testing.T, s *store.Store, assetID, hash string) {
	t.Helper()
	ctx := t.Context()
	c, op, _, err := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{assetID}}, t.TempDir(), "directory-identity", 0)
	require.NoError(t, err)
	require.NoError(t, s.ClaimPhotoCheckout(ctx, c.ID, op.ID))
	entries := mustCheckoutEntries(t, s, c.ID)
	require.Len(t, entries, 1)
	require.NoError(t, s.PublishPhotoCheckoutEntry(ctx, entries[0], func() (bool, error) { return true, nil }))
	require.NoError(t, s.FinishPhotoCheckout(ctx, c.ID, op.ID, store.StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour)))
	c, op, err = s.PreparePhotoCheckoutOperation(ctx, photostore.PhotoCheckoutInspection{CheckoutID: c.ID}, processingstore.StorageOperationKindPhotoCheckoutCommit)
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(ctx, op.ID)
	require.NoError(t, err)
	require.NoError(t, s.CommitPhotoCheckoutEntry(ctx, c, entries[0], storetest.FakeHash(hash), 23, "image/jpeg", corestore.BlobPhysical{Encoding: "raw", StoredBytes: 23}))
	require.NoError(t, s.FinishPhotoCheckoutOperation(ctx, c, store.StorageOperationCompleted, `{"files":1}`, ""))
}

func importDisplayPhoto(t *testing.T, s *store.Store, stem string, extensions ...string) photostore.PhotoAsset {
	t.Helper()
	root := t.TempDir()
	run := storetest.MustIngestRun(t, s, "photo-import", root)
	var members []photostore.PhotoImportMember
	for _, ext := range extensions {
		name := stem + ext
		source := photostore.ClassifyPhotoSource(name)
		members = append(members, storetest.PhotoImportTestMember(filepath.Join(root, name), source.Role, storetest.BrowseHash(name), source.MediaType))
	}
	return storetest.MustIngestGroup(t, s, run, storetest.PhotoImportTestGroup(members...)).Asset
}

func TestPhotoImportPreviewDisplay(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	cr3 := importDisplayPhoto(t, s, "canon", ".CR3", ".jpg")
	require.Equal(t, storetest.FileByRole(cr3.Files, photostore.PhotoRoleImage).ID, *cr3.DisplayFileID)
	arw := importDisplayPhoto(t, s, "sony", ".ARW", ".jpg")
	require.Equal(t, storetest.FileByRole(arw.Files, photostore.PhotoRoleRAW).ID, *arw.DisplayFileID)
	lone := importDisplayPhoto(t, s, "single", ".CR3")
	require.Equal(t, lone.Files[0].ID, *lone.DisplayFileID)
}

func TestPhotoPreviewDisplayOrder(t *testing.T) {
	t.Parallel()
	files := []photostore.PhotoFile{
		{ID: "1", Role: photostore.PhotoRoleRAW},
		{ID: "2", Role: photostore.PhotoRoleImage, Previewable: photostore.PhotoPreviewable("image/tiff")},
		{ID: "3", Role: photostore.PhotoRoleImage, Previewable: photostore.PhotoPreviewable("image/jpeg")},
	}
	require.Equal(t, "3", *photostore.SelectPhotoDisplay(files, nil, nil).FileID)
	require.Equal(t, "3", *photostore.SelectPhotoDisplay(files[1:], nil, nil).FileID)
	require.Equal(t, "3", *photostore.SelectPhotoDisplay(files, new("image"), nil).FileID)
	require.Equal(t, "3", *photostore.SelectPhotoDisplay(files, new("raw"), nil).FileID)
	require.Equal(t, "1", *photostore.SelectPhotoDisplay(files[:2], nil, nil).FileID)
	files = append(files, photostore.PhotoFile{ID: "4", Role: photostore.PhotoRoleRAW, Previewable: true})
	require.Equal(t, "4", *photostore.SelectPhotoDisplay(files, nil, nil).FileID)
	trashedRAW := []photostore.PhotoFile{
		{ID: "1", Role: photostore.PhotoRoleRAW, Previewable: true, Trashed: true},
		{ID: "2", Role: photostore.PhotoRoleImage, Previewable: photostore.PhotoPreviewable("image/tiff")},
	}
	require.Equal(t, "2", *photostore.SelectPhotoDisplay(trashedRAW, nil, nil).FileID)
	trashedClip := []photostore.PhotoFile{{ID: "1", Role: photostore.PhotoRoleVideo, Trashed: true}, {ID: "2", Role: photostore.PhotoRoleVideo}}
	require.Equal(t, "2", *photostore.SelectPhotoDisplay(trashedClip, nil, nil).FileID)
	require.Equal(t, "2", *photostore.SelectPhotoDisplay(trashedClip, nil, new("1")).FileID)
}

// checkPhotoJoiningFileFillsOnlyMissingDecisions joins a RAW to a rated JPEG by
// import, by hand, and into a locked hidden photo.
func checkPhotoJoiningFileFillsOnlyMissingDecisions(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "camera")
	run, err := s.BeginIngest(ctx, "photo-import", root)
	require.NoError(t, err)
	edit := func(assetID, role string, patch vaultrecord.PhotoAuthoredPatch) {
		t.Helper()
		file := storetest.FileByRole(storetest.MustAsset(t, s, assetID).Files, role)
		_, err := storetest.EditPhotoAuthored(ctx, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: file.Revision, Patch: patch}})
		require.NoError(t, err)
	}
	importJPEG := func(name string) (photostore.PhotoImportMember, string) {
		t.Helper()
		member := storetest.PhotoImportTestMember(filepath.Join(root, name+".JPG"), photostore.PhotoRoleImage, storetest.FakeHash(name+"-jpg"), "image/jpeg")
		result, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(member))
		require.NoError(t, err)
		return member, result.Asset.ID
	}
	importWithRAW := func(name string, jpg photostore.PhotoImportMember) photostore.PhotoAsset {
		t.Helper()
		raw := storetest.PhotoImportTestMember(filepath.Join(root, name+".DNG"), photostore.PhotoRoleRAW, storetest.FakeHash(name+"-raw"), "image/x-adobe-dng")
		result, err := s.IngestPhotoGroup(ctx, run, storetest.PhotoImportTestGroup(jpg, raw))
		require.NoError(t, err)
		return result.Asset
	}

	// Importing the card folder shows the RAW with every decision.
	jpg, id := importJPEG("IMG_0001")
	edit(id, photostore.PhotoRoleImage, vaultrecord.PhotoAuthoredPatch{Rating: new(5), Flag: new("pick"), Label: new("red"),
		Caption: new("Harbor"), Creator: new("Ada"), Copyright: new("2026 Ada"), Rotation: new(90)})
	rated := storetest.FileByRole(storetest.MustAsset(t, s, id).Files, photostore.PhotoRoleImage).Authored()
	joined := importWithRAW("IMG_0001", jpg)
	shown := storetest.FileByRole(joined.Files, photostore.PhotoRoleRAW)
	require.Equal(t, shown.ID, *joined.DisplayFileID)
	require.Equal(t, rated, shown.Authored())
	for _, filter := range []string{`{"filters":{"rating_min":5}}`, `{"filters":{"flags":["pick"]}}`, `{"filters":{"labels":["red"]}}`} {
		require.Len(t, storetest.BrowsePhotoPage(t, s, filter).Items, 1, filter)
	}

	_, id = importJPEG("IMG_0002")
	edit(id, photostore.PhotoRoleImage, vaultrecord.PhotoAuthoredPatch{Rating: new(5)})
	raw := storetest.MustFile(t, s, s.RootID(), "attached.cr2", storetest.FakeHash("fill-raw"), 4, "image/x-canon-cr2")
	storetest.DetachEnrolledImage(t, s, raw)
	attached := storetest.MustAttach(t, s, id, storetest.MustAsset(t, s, id).Revision, raw.ID, photostore.PhotoRoleRAW, nil)
	assert.Equal(t, 5, storetest.FileByRole(attached.Files, photostore.PhotoRoleRAW).Rating)

	// A reattached file keeps its confirmed zero and gains the label it lacks.
	edit(id, photostore.PhotoRoleRAW, vaultrecord.PhotoAuthoredPatch{Rating: new(0)})
	current := storetest.MustAsset(t, s, id)
	storetest.MustDetach(t, s, id, current.Revision, storetest.FileByRole(current.Files, photostore.PhotoRoleRAW).ID, photostore.PhotoDetachOptions{})
	edit(id, photostore.PhotoRoleImage, vaultrecord.PhotoAuthoredPatch{Label: new("red")})
	attached = storetest.MustAttach(t, s, id, storetest.MustAsset(t, s, id).Revision, raw.ID, photostore.PhotoRoleRAW, nil)
	reattached := storetest.FileByRole(attached.Files, photostore.PhotoRoleRAW)
	assert.Zero(t, reattached.Rating)
	assert.Equal(t, "red", reattached.Label)

	// An import reaches a locked hidden photo.
	jpg, id = importJPEG("IMG_0003")
	edit(id, photostore.PhotoRoleImage, vaultrecord.PhotoAuthoredPatch{Rating: new(4)})
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, id, storetest.MustAsset(t, s, id).Revision, true)
	assert.Equal(t, 4, storetest.FileByRole(importWithRAW("IMG_0003", jpg).Files, photostore.PhotoRoleRAW).Rating)
	storetest.CheckRetentionMetadata(t, s)
}

func TestPhotoImportCaptureTime(t *testing.T) {
	t.Parallel()
	checkPhotoImportCaptureTime(t, storetest.New)
}

func checkPhotoImportCaptureTime(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	run, err := s.BeginIngest(t.Context(), "photo-import", "takeout")
	require.NoError(t, err)
	member := func(path, hash, captured string) photostore.PhotoImportMember {
		m := storetest.PhotoImportTestMember(path, photostore.PhotoRoleImage, storetest.BrowseHash(hash), "image/jpeg")
		m.OriginalMtime, m.CaptureTime = "2026-12-20T12:00:00Z", captured
		return m
	}
	item := func(s *store.Store, name string) photostore.PhotoBrowseRow {
		t.Helper()
		for _, row := range storetest.BrowsePhotoPage(t, s, `{}`).Items {
			if row.Name == name {
				return row
			}
		}
		require.Fail(t, "photo not listed", name)
		return photostore.PhotoBrowseRow{}
	}
	requireCaptured := func(s *store.Store, name, day string) {
		t.Helper()
		row := item(s, name)
		require.Nil(t, row.FileModifiedTime)
		require.NotNil(t, row.Fields.CaptureTime)
		require.Equal(t, day, (*row.Fields.CaptureTime)[:len(day)])
	}
	// A .json date shows as the local day of its instant.
	july4 := time.Date(2015, 7, 4, 12, 0, 0, 0, time.UTC).Local().Format(time.DateOnly)
	exif := storetest.MustIngestGroup(t, s, run, storetest.PhotoImportTestGroup(member("/a/exif.jpg", "exif", "2015-07-04T12:00:00Z")))
	storetest.MustIngestGroup(t, s, run, storetest.PhotoImportTestGroup(member("/a/chat.jpg", "chat", "2015-07-04T12:00:00Z")))
	requireCaptured(s, "exif.jpg", july4)
	requireCaptured(s, "chat.jpg", july4)

	// A date inside the file wins, even when indexed later.
	storetest.BrowsePhotoMetadata(t, s, exif.Nodes[0], "exif", storetest.EXIFCapture("2010-01-02T12:00:00Z"))
	requireCaptured(s, "exif.jpg", "2010-01-02")
	requireCaptured(restoredFromExport(t, s), "chat.jpg", july4)

	// An identical picture elsewhere shares the photo and keeps the first date.
	storetest.MustIngestGroup(t, s, run, storetest.PhotoImportTestGroup(member("/b/chat.jpg", "chat", "2016-08-05T12:00:00Z")))
	require.Len(t, storetest.BrowsePhotoPage(t, s, `{}`).Items, 2)
	requireCaptured(s, "chat.jpg", july4)

	// New bytes at the path take only their own date.
	scan := storetest.MustIngestGroup(t, s, run, storetest.PhotoImportTestGroup(member("/a/scan.jpg", "scan", "2015-07-04T12:00:00Z")))
	requireCaptured(s, "scan.jpg", july4)
	edited := member("/a/scan.jpg", "edited scan", "")
	edited.OriginalMtime = "2026-12-21T12:00:00Z"
	scans := []string{storetest.BrowseHash("scan"), storetest.BrowseHash("edited scan"), storetest.BrowseHash("later scan")}
	storetest.MustIngestGroup(t, s, run, storetest.SameCapture(storetest.PhotoImportTestGroup(edited), scans...))
	require.Len(t, storetest.BrowsePhotoPage(t, s, `{}`).Items, 3)
	row := item(s, "scan.jpg")
	require.Nil(t, row.Fields.CaptureTime)
	require.NotNil(t, row.FileModifiedTime)

	// Each version of a file shows the date of its own bytes.
	july2020 := time.Date(2020, 7, 4, 12, 0, 0, 0, time.UTC).Local().Format(time.DateOnly)
	later := member("/a/scan.jpg", "later scan", "2020-07-04T12:00:00Z")
	later.OriginalMtime = "2026-12-22T12:00:00Z"
	storetest.MustIngestGroup(t, s, run, storetest.SameCapture(storetest.PhotoImportTestGroup(later), scans...))
	requireCaptured(s, "scan.jpg", july2020)
	current, err := s.NodeByID(t.Context(), scan.Nodes[0].ID)
	require.NoError(t, err)
	reverted, _, _, err := s.RevertContent(t.Context(), current.ID, current.Revision, scan.Nodes[0].CurrentVersionID)
	require.NoError(t, err)
	require.Equal(t, current.ID, reverted.ID)
	requireCaptured(s, "scan.jpg", july4)
}

func TestPhotoImportDescription(t *testing.T) {
	t.Parallel()
	s := checkPhotoImportDescription(t, storetest.New)
	// Word search in Photos needs SQLite.
	require.Len(t, storetest.BrowsePhotoPage(t, s, `{"text":"steps"}`).Items, 1)
}

func checkPhotoImportDescription(t *testing.T, open func(*testing.T) *store.Store) *store.Store {
	t.Helper()
	s := open(t)
	run := storetest.MustIngestRun(t, s, "photo-import", "takeout")
	ingest := func(name, role, mediaType, description string) photostore.PhotoFile {
		t.Helper()
		member := storetest.PhotoImportTestMember("/a/"+name, role, storetest.BrowseHash(name), mediaType)
		member.Description = description
		result := storetest.MustIngestGroup(t, s, run, storetest.PhotoImportTestGroup(member))
		return storetest.FileByRole(storetest.MustAsset(t, s, result.Asset.ID).Files, role)
	}
	image := func(description string) photostore.PhotoFile {
		t.Helper()
		return ingest("beach.jpg", photostore.PhotoRoleImage, "image/jpeg", description)
	}
	caption := func(file photostore.PhotoFile, text string) {
		t.Helper()
		_, err := storetest.EditPhotoAuthored(t.Context(), s, []photostore.PhotoAuthoredTarget{{
			FileID: file.ID, Revision: file.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: &text},
		}})
		require.NoError(t, err)
	}

	// Importing again fills a photo that was imported without its description.
	require.Empty(t, image("").Caption)
	require.Equal(t, "Harbor at dusk", image("Harbor at dusk").Caption)

	// A caption that someone wrote or cleared stays.
	caption(image(""), "Mine")
	require.Equal(t, "Mine", image("Harbor at dusk").Caption)
	caption(image(""), "")
	require.Empty(t, image("Harbor at dusk").Caption)

	require.Equal(t, "First steps", ingest("clip.mp4", photostore.PhotoRoleVideo, "video/mp4", "First steps").Caption)
	storetest.CheckRetentionMetadata(t, s)
	return s
}

func TestPhotoImportCaptureTimeLocalDay(t *testing.T) { //nolint:paralleltest // sets time.Local
	original := time.Local
	t.Cleanup(func() { time.Local = original })
	location, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	time.Local = location
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "photo-import", "takeout")
	member := storetest.PhotoImportTestMember("/a/evening.jpg", photostore.PhotoRoleImage, storetest.BrowseHash("evening"), "image/jpeg")
	member.CaptureTime = "2015-07-05T01:30:00Z"
	storetest.MustIngestGroup(t, s, run, storetest.PhotoImportTestGroup(member))
	page := storetest.BrowsePhotoPage(t, s, `{"filters":{"capture_after":"2015-07-04","capture_before":"2015-07-05"}}`)
	require.Len(t, page.Items, 1)
	require.Equal(t, "2015-07-04T21:30:00-04:00", *page.Items[0].Fields.CaptureTime)
}
