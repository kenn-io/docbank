package photostore_test

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkVisualPreviewGenerationByRecipe(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	node := storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("41"), 12, "image/jpeg")
	for _, edge := range []int{512, 2560} {
		recipe := storetest.VisualPreviewRecipe()
		recipe.MaxEdgePixels = edge
		canonical := storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.FakeHash("42"), 9, recipe)
		generation, err := s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, canonical, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
		require.NoError(t, err)
		view, err := s.ContentVersionVisualPreviewByRecipe(t.Context(), node.CurrentVersionID, generation.RecipeFingerprint)
		require.NoError(t, err)
		require.Equal(t, generation, view.Generation)
		require.Equal(t, node.CurrentVersionID, view.Version.ID)
		require.Equal(t, generation.CreatedAt, view.PublishedAt)
	}
	_, err := s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkVisualPreviewNonActiveRecipesKeepLargeHead(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	node := storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("51"), 12, "image/jpeg")
	recipe := storetest.VisualPreviewRecipe()
	large, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.FakeHash("52"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	for _, edge := range []int{512, 2560} {
		recipe.MaxEdgePixels = edge
		_, err = s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.FakeHash("52"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
		require.NoError(t, err)
		active, err := s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
		require.NoError(t, err)
		require.Equal(t, large.GenerationID, active.Generation.GenerationID)
	}
}

func TestVisualPreviewRecipeStates(t *testing.T) {
	t.Parallel()
	for _, state := range []document.VisualPreviewState{document.VisualPreviewReady, document.VisualPreviewUnsupported, document.VisualPreviewFailed} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			node := storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("61"), 12, "image/jpeg")
			recipe := storetest.VisualPreviewRecipe()
			recipe.MaxEdgePixels = 512
			var canonical []byte
			if state != document.VisualPreviewReady {
				canonical = terminalVisualPreviewWithRecipe(t, node.BlobHash, recipe, state, "decode_failed")
			}
			var physical *corestore.BlobPhysical
			if state == document.VisualPreviewReady {
				canonical = storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.FakeHash("62"), 9, recipe)
				physical = &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9}
			}
			generation, err := s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, canonical, physical)
			require.NoError(t, err)
			var storedState string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT state FROM visual_preview_generations WHERE generation_id=?`, generation.GenerationID).Scan(&storedState))
			require.Equal(t, string(state), storedState)
			view, err := s.ContentVersionVisualPreviewByRecipe(t.Context(), node.CurrentVersionID, generation.RecipeFingerprint)
			require.NoError(t, err)
			require.Equal(t, state, view.Generation.Preview.State)
			_, err = s.DB.ExecContext(t.Context(), `UPDATE visual_preview_generations SET state='invalid' WHERE generation_id=?`, generation.GenerationID)
			require.ErrorContains(t, err, "immutable")
		})
	}
}

func checkMissingPhotoVisualPreviewTargetsAfter(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	recipe := storetest.VisualPreviewRecipe()
	recipe.MaxEdgePixels = 512
	_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(recipe)
	require.NoError(t, err)
	var versions []string
	var readyNode corestore.Node
	for index, state := range []string{"missing", "ready", "unsupported", "failed", "excluded", "trashed", "video"} {
		name, mediaType := state+".jpg", "image/jpeg"
		if state == "video" {
			name, mediaType = state+".mp4", "video/mp4"
		}
		node := storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash(fmt.Sprintf("%02d", 90+index)), 12, mediaType)
		var assetID, kind string
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT a.asset_id,a.kind FROM photo_assets a JOIN photo_files f ON f.asset_id=a.asset_id WHERE f.node_id=$1`, node.ID).Scan(&assetID, &kind))
		if state == "video" {
			require.Equal(t, string(photostore.PhotoKindVideo), kind)
			continue
		}
		if state == "excluded" {
			storetest.MustExec(t, s.DB, `UPDATE photo_assets SET excluded_at='2026-01-01T00:00:00Z' WHERE asset_id=$1`, assetID)
			continue
		}
		if state == "trashed" {
			storetest.MustTrash(t, s, node.ID, node.Revision)
			continue
		}
		if state == "missing" {
			versions = append(versions, node.CurrentVersionID)
			continue
		}
		var canonical []byte
		if state != "ready" {
			canonical = terminalVisualPreviewWithRecipe(t, node.BlobHash, recipe, document.VisualPreviewState(state), "decode_failed")
		}
		var physical *corestore.BlobPhysical
		if state == "ready" {
			canonical = storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.FakeHash("76"), 9, recipe)
			physical = &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9}
		}
		if state == "ready" {
			readyNode = node
		}
		_, err = s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, canonical, physical)
		require.NoError(t, err)
	}
	targets, err := s.MissingPhotoVisualPreviewTargetsAfter(t.Context(), fingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, versions[0], targets[0].VersionID)
	eligible, err := s.PhotoVisualPreviewTargetEligible(t.Context(), targets[0], fingerprint)
	require.NoError(t, err)
	require.True(t, eligible)
	stale := targets[0]
	stale.SourceSHA256 = storetest.FakeHash("ab")
	eligible, err = s.PhotoVisualPreviewTargetEligible(t.Context(), stale, fingerprint)
	require.NoError(t, err)
	require.False(t, eligible)
	targets, err = s.MissingPhotoVisualPreviewTargetsAfter(t.Context(), fingerprint, versions[0], 100)
	require.NoError(t, err)
	require.Empty(t, targets)
	_, replaced := storetest.MustReplace(t, s, readyNode.ID, readyNode.Revision, storetest.FakeHash("79"), 12, "image/jpeg")
	targets, err = s.MissingPhotoVisualPreviewTargetsAfter(t.Context(), fingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	require.Less(t, targets[0].VersionID, targets[1].VersionID)
	require.ElementsMatch(t, []string{versions[0], replaced.ID}, []string{targets[0].VersionID, targets[1].VersionID})
	page, err := s.MissingPhotoVisualPreviewTargetsAfter(t.Context(), fingerprint, targets[0].VersionID, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, targets[1], page[0])
}

func TestPhotoVisualPreviewTargetEligibilityRechecksListedTargets(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"trash", "exclude", "replace", "publish"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			node := storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("89"), 12, "image/jpeg")
			asset := storetest.MustAssetOf(t, s, node.ID)
			recipe := storetest.VisualPreviewRecipe()
			recipe.MaxEdgePixels = 512
			_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(recipe)
			require.NoError(t, err)
			targets, err := s.MissingPhotoVisualPreviewTargetsAfter(t.Context(), fingerprint, "", 10)
			require.NoError(t, err)
			require.Len(t, targets, 1)
			switch change {
			case "trash":
				_, _, err = s.Trash(t.Context(), node.ID, node.Revision)
			case "exclude":
				_, err = s.SetPhotoAssetExcluded(t.Context(), asset.ID, asset.Revision, true)
			case "replace":
				_, _, err = s.ReplaceContent(t.Context(), node.ID, node.Revision, storetest.FakeHash("8c"), 12, "image/jpeg")
			case "publish":
				canonical := terminalVisualPreviewWithRecipe(t, node.BlobHash, recipe,
					document.VisualPreviewUnsupported, "unsupported_media_type")
				_, err = s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, canonical, nil)
			}
			require.NoError(t, err)
			eligible, err := s.PhotoVisualPreviewTargetEligible(t.Context(), targets[0], fingerprint)
			require.NoError(t, err)
			require.False(t, eligible)
		})
	}
}

func TestPhotoVisualPreviewTargetWithoutMediaType(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	untagged := storetest.MustFile(t, s, s.RootID(), "untagged.jpg", storetest.FakeHash("8a"), 12, "")
	storetest.MustAssetOf(t, s, untagged.ID)
	tagged := storetest.MustFile(t, s, s.RootID(), "tagged.jpg", storetest.FakeHash("8b"), 12, "image/jpeg")
	storetest.MustAssetOf(t, s, tagged.ID)
	var stored sql.NullString
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT mime_type FROM content_versions WHERE version_id=?`, untagged.CurrentVersionID).Scan(&stored))
	require.False(t, stored.Valid)
	recipe := storetest.VisualPreviewRecipe()
	recipe.MaxEdgePixels = 512
	_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(recipe)
	require.NoError(t, err)
	targets, err := s.MissingPhotoVisualPreviewTargetsAfter(t.Context(), fingerprint, "", 10)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	byVersion := map[string]photostore.PhotoVisualPreviewTarget{}
	for _, target := range targets {
		byVersion[target.VersionID] = target
	}
	require.Empty(t, byVersion[untagged.CurrentVersionID].MediaType)
	require.Equal(t, "image/jpeg", byVersion[tagged.CurrentVersionID].MediaType)
	for _, target := range targets {
		eligible, err := s.PhotoVisualPreviewTargetEligible(t.Context(), target, fingerprint)
		require.NoError(t, err)
		require.True(t, eligible)
	}
}

func TestPhotoVisualPreviewTargetsFollowDisplaySelection(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.MustFile(t, s, s.RootID(), "photo.cr2", storetest.FakeHash("8d"), 12, "application/octet-stream")
	jpeg := storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("8e"), 12, "image/jpeg")
	jpegAsset := storetest.MustAssetOf(t, s, jpeg.ID)
	_, err := s.DetachPhotoFile(ctx, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	require.NoError(t, err)
	asset, err := s.PromotePhotoNode(ctx, raw.ID, nil, photostore.PhotoRoleRAW, "")
	require.NoError(t, err)
	asset, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	require.NoError(t, err)
	jpegFile := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
	asset, err = s.SetPhotoDisplay(ctx, asset.ID, asset.Revision, &jpegFile.ID)
	require.NoError(t, err)
	_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(storetest.VisualPreviewRecipe())
	require.NoError(t, err)
	targets, err := s.MissingPhotoVisualPreviewTargetsAfter(ctx, fingerprint, "", 10)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, jpeg.CurrentVersionID, targets[0].VersionID)

	rawFile := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
	_, err = s.SetPhotoDisplay(ctx, asset.ID, asset.Revision, &rawFile.ID)
	require.NoError(t, err)
	eligible, err := s.PhotoVisualPreviewTargetEligible(ctx, targets[0], fingerprint)
	require.NoError(t, err)
	require.False(t, eligible)
	targets, err = s.MissingPhotoVisualPreviewTargetsAfter(ctx, fingerprint, "", 10)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, raw.CurrentVersionID, targets[0].VersionID)
	eligible, err = s.PhotoVisualPreviewTargetEligible(ctx, targets[0], fingerprint)
	require.NoError(t, err)
	require.True(t, eligible)
}

func TestRestoreRetainsVisualPreviewRecipes(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	node := storetest.MustFile(t, source, source.RootID(), "photo.jpg", storetest.FakeHash("81"), 12, "image/jpeg")
	var outputs []string
	for index, edge := range []int{512, 2560} {
		recipe := storetest.VisualPreviewRecipe()
		recipe.MaxEdgePixels = edge
		output := storetest.FakeHash(fmt.Sprintf("%02d", 82+index))
		outputs = append(outputs, output)
		_, err := source.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, output, 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
		require.NoError(t, err)
	}
	var exported bytes.Buffer
	snapshot, err := source.BeginMetadataSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, snapshot.ExportBackup(t.Context(), &exported))
	require.NoError(t, snapshot.Close())
	target := storetest.RestoreMetadata(t, exported.Bytes())
	for _, edge := range []int{512, 2560} {
		recipe := storetest.VisualPreviewRecipe()
		recipe.MaxEdgePixels = edge
		_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(recipe)
		require.NoError(t, err)
		_, err = target.ContentVersionVisualPreviewByRecipe(t.Context(), node.CurrentVersionID, fingerprint)
		require.NoError(t, err)
	}
	unreachable, err := target.UnreachableBlobs(t.Context())
	require.NoError(t, err)
	for _, candidate := range unreachable {
		require.NotContains(t, outputs, candidate.Hash)
	}
}

func faceMemberPreviewFixture(t *testing.T, s *store.Store) (corestore.Node, corestore.Node, photostore.PhotoAsset, string) {
	t.Helper()
	ctx := t.Context()
	raw := storetest.MustFile(t, s, s.RootID(), "pair.dng", storetest.FakeHash("d1"), 12, "image/x-adobe-dng")
	image := storetest.MustFile(t, s, s.RootID(), "pair.jpg", storetest.FakeHash("d2"), 12, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, image.ID)
	singleton := storetest.MustAssetOf(t, s, raw.ID)
	_, err := s.DetachPhotoFile(ctx, singleton.ID, singleton.Revision, singleton.Files[0].ID, photostore.PhotoDetachOptions{})
	require.NoError(t, err)
	asset, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, raw.ID, photostore.PhotoRoleRAW, nil)
	require.NoError(t, err)
	imageFile := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
	asset, err = s.SetPhotoDisplay(ctx, asset.ID, asset.Revision, &imageFile.ID)
	require.NoError(t, err)
	faceID := "00000000-0000-4000-8000-000000000001"
	_, _, err = s.CreatePhotoFace(ctx, raw.CurrentVersionID, faceID, document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)
	return raw, image, asset, faceID
}

func checkFaceMemberGridPreviews(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	raw, image, asset, faceID := faceMemberPreviewFixture(t, s)
	grid, err := document.CurrentPhotoQualityFingerprints()
	require.NoError(t, err)
	targets, err := s.MissingPhotoVisualPreviewTargetsAfter(ctx, grid.GridRecipe, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	var source photostore.PhotoVisualPreviewTarget
	for _, target := range targets {
		if target.VersionID == raw.CurrentVersionID {
			source = target
		}
	}
	require.Equal(t, raw.CurrentVersionID, source.VersionID)
	eligible, err := s.PhotoVisualPreviewTargetEligible(ctx, source, grid.GridRecipe)
	require.NoError(t, err)
	require.True(t, eligible)
	_, fit, err := document.MarshalVisualPreviewRecipeV1(storetest.VisualPreviewRecipe())
	require.NoError(t, err)
	targets, err = s.MissingPhotoVisualPreviewTargetsAfter(ctx, fit, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, image.CurrentVersionID, targets[0].VersionID)
	eligible, err = s.PhotoVisualPreviewTargetEligible(ctx, source, fit)
	require.NoError(t, err)
	require.False(t, eligible)
	require.ErrorIs(t, s.FacePhotoPreviewSource(ctx, asset.ID, image.CurrentVersionID, faceID), corestore.ErrNotFound)
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	generation, err := s.PublishVisualPreviewGeneration(ctx, raw.CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, raw.BlobHash, storetest.FakeHash("d3"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	require.NoError(t, s.FacePhotoPreviewSource(ctx, asset.ID, raw.CurrentVersionID, faceID))
	view, err := s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", faceID)
	require.NoError(t, err)
	require.Equal(t, raw.CurrentVersionID, view.Version.ID)
	for _, change := range []string{"excluded", "trashed"} {
		asset = storetest.MustAsset(t, s, asset.ID)
		if change == "excluded" {
			_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
		} else {
			_, _, err = s.Trash(ctx, raw.ID, corestore.UnconditionalRev)
		}
		require.NoError(t, err)
		require.ErrorIs(t, s.FacePhotoPreviewSource(ctx, asset.ID, raw.CurrentVersionID, faceID), corestore.ErrNotFound, change)
		_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", faceID)
		require.ErrorIs(t, err, corestore.ErrNotFound, change)
		if change == "excluded" {
			asset = storetest.MustAsset(t, s, asset.ID)
			_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, false)
		} else {
			_, _, err = s.Restore(ctx, raw.ID, corestore.UnconditionalRev)
		}
		require.NoError(t, err)
		require.NoError(t, s.FacePhotoPreviewSource(ctx, asset.ID, raw.CurrentVersionID, faceID))
		_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", faceID)
		require.NoError(t, err)
	}
	raw = storetest.MustNode(t, s, raw.ID)
	storetest.MustReplace(t, s, raw.ID, raw.Revision, storetest.FakeHash("d4"), 12, "image/x-adobe-dng")
	require.ErrorIs(t, s.FacePhotoPreviewSource(ctx, asset.ID, raw.CurrentVersionID, faceID), corestore.ErrNotFound)
	_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", faceID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func seedPreviewSize(t *testing.T, s *store.Store, node corestore.Node, size string, width, height int) processingstore.VisualPreviewGeneration {
	t.Helper()
	recipe, err := document.BuiltInVisualPreviewRecipe(size)
	require.NoError(t, err)
	canonical, _, err := document.MarshalVisualPreviewV1(document.VisualPreviewV1{
		ContractVersion: document.VisualPreviewContractV1, SourceSHA256: node.BlobHash,
		Recipe: recipe, State: document.VisualPreviewReady,
		Output: &document.VisualPreviewOutputV1{BlobSHA256: storetest.BrowseHash(node.Name + size), Size: 9,
			MediaType: "image/jpeg", Width: width, Height: height},
	})
	require.NoError(t, err)
	generation, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, canonical, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	return generation
}

func checkRefreshCR2Previews(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	if s.PostgresSchema == "" {
		require.NoError(t, os.Remove(filepath.Join(s.VaultDir, photostore.Cr2RefreshFile)))
	}
	old := storetest.BrowsePhotoNode(t, s, "old.cr2", storetest.BrowseHash("old"), "image/x-canon-cr2")
	jpeg := storetest.BrowsePhotoNode(t, s, "small.jpg", storetest.BrowseHash("small"), "image/jpeg")
	grid := seedPreviewSize(t, s, old, "grid", 160, 120)
	large := seedPreviewSize(t, s, old, "large", 320, 240)
	keep := seedPreviewSize(t, s, jpeg, "grid", 160, 120)
	for _, node := range []corestore.Node{old, jpeg} {
		require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(node), document.PhotoQualitySignals{Focus: .7, FaceReports: []document.PhotoFaceReport{}}, ""))
	}
	_, err := s.WriteDB.ExecContext(ctx, `INSERT INTO photo_face_scans(content_version_id,detector_fingerprint) VALUES($1,'detector'),($2,'detector')`, old.CurrentVersionID, jpeg.CurrentVersionID)
	require.NoError(t, err)
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	unsupported := storetest.BrowsePhotoNode(t, s, "unsupported.cr2", storetest.BrowseHash("unsupported"), "image/x-canon-cr2")
	canonical := terminalVisualPreviewWithRecipe(t, unsupported.BlobHash, recipe, document.VisualPreviewUnsupported, "decode_failed")
	_, err = s.PublishVisualPreview(ctx, unsupported.CurrentVersionID, canonical, nil)
	require.NoError(t, err)
	require.NoError(t, s.RefreshCR2Previews(ctx))
	var scanned string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT MIN(content_version_id) FROM photo_face_scans HAVING COUNT(*)=1`).Scan(&scanned))
	require.Equal(t, jpeg.CurrentVersionID, scanned)
	for _, g := range []processingstore.VisualPreviewGeneration{grid, large} {
		_, err := s.VisualPreviewGenerationByRecipe(ctx, g.ContentVersionID, g.RecipeFingerprint)
		require.ErrorIs(t, err, corestore.ErrNotFound)
	}
	got, err := s.VisualPreviewGenerationByRecipe(ctx, keep.ContentVersionID, keep.RecipeFingerprint)
	require.NoError(t, err)
	require.Equal(t, keep.GenerationID, got.GenerationID)
	scores, err := s.PhotoQualityForVersions(ctx, s.DB, []string{old.CurrentVersionID, jpeg.CurrentVersionID})
	require.NoError(t, err)
	require.NotContains(t, scores.Signals, old.CurrentVersionID)
	require.Contains(t, scores.Signals, jpeg.CurrentVersionID)
	targets, err := s.MissingPhotoVisualPreviewTargetsAfter(ctx, grid.RecipeFingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 2)
}

func TestRefreshCR2PreviewsOnDeferredOpen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "docbank.db")
	s, err := store.OpenForRestore(ctx, path, corestore.DefaultSQLiteDriver())
	require.NoError(t, err)
	node := storetest.BrowsePhotoNode(t, s, "portrait.cr2", storetest.BrowseHash("portrait"), "image/x-canon-cr2")
	grid := seedPreviewSize(t, s, node, "grid", 120, 160)
	require.NoError(t, s.Close())
	reopened, err := store.OpenWithOptions(ctx, path, store.OpenOptions{DeferBackgroundMaintenance: true})
	require.NoError(t, err)
	_, err = reopened.VisualPreviewGenerationByRecipe(ctx, node.CurrentVersionID, grid.RecipeFingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	rebuilt := seedPreviewSize(t, reopened, node, "grid", 120, 160)
	require.NoError(t, reopened.Close())
	again, err := store.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, again.Close()) })
	got, err := again.VisualPreviewGenerationByRecipe(ctx, node.CurrentVersionID, grid.RecipeFingerprint)
	require.NoError(t, err)
	require.Equal(t, rebuilt.GenerationID, got.GenerationID)
}
