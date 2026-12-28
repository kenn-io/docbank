package photostore_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoQualityScalarBounds(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.BrowsePhotoNode(t, s, "measured.jpg", storetest.BrowseHash("measured-bounds"), "image/jpeg")
	scores := document.PhotoQualitySignals{Focus: 0.704, Blur: 0.296, Brightness: 0.5, ColorRed: 0.4, ColorGreen: 0.5, ColorBlue: 0.6, Framing: 0.7, Aesthetics: 0.8}
	require.NoError(t, s.PublishPhotoQualitySignals(t.Context(), qualityTarget(node), scores, ""))
	require.NoError(t, s.PublishPhotoQualitySignals(t.Context(), qualityTarget(node), document.PhotoQualitySignals{Focus: 1}, ""))
	storetest.BrowsePhotoNode(t, s, "pending.jpg", storetest.BrowseHash("pending-bounds"), "image/jpeg")
	page := storetest.BrowsePhotoPage(t, s, `{"filters":{"focus_max":"0.704"}}`)
	require.Len(t, page.Items, 1)
	require.Equal(t, node.ID, page.Items[0].NodeID)
	require.NotNil(t, page.Items[0].Quality)
	require.InDelta(t, scores.Focus, page.Items[0].Quality.Focus, 1e-12)
	for _, text := range []string{"unevaluated:yes", "blur_max:NaN"} {
		_, err := s.CompileQuery(t.Context(), storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"`+text+`"}`))
		require.Error(t, err)
	}
	for _, tc := range []struct {
		name  string
		value float64
	}{{"focus", scores.Focus}, {"blur", scores.Blur}, {"brightness", scores.Brightness}, {"color_red", scores.ColorRed}, {"color_green", scores.ColorGreen}, {"color_blue", scores.ColorBlue}, {"framing", scores.Framing}, {"aesthetics", scores.Aesthetics}} {
		for _, op := range []string{"min", "max"} {
			field := tc.name + "_" + op
			for _, typed := range []bool{true, false} {
				raw := fmt.Sprintf(`{"syntax":"advanced","text":"%s:%g"}`, field, tc.value)
				if typed {
					raw = fmt.Sprintf(`{"filters":{"%s":"%g"}}`, field, tc.value)
				}
				require.Len(t, storetest.BrowsePhotoPage(t, s, raw).Items, 1, raw)
			}
			excluded := tc.value + 0.001
			if op == "max" {
				excluded = tc.value - 0.001
			}
			raw := fmt.Sprintf(`{"filters":{"%s":"%g"}}`, field, excluded)
			require.Empty(t, storetest.BrowsePhotoPage(t, s, raw).Items, raw)
		}
	}
}

func TestPhotoQualityPendingDisplayOwnership(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	jpg := storetest.BrowsePhotoNode(t, s, "ready.jpg", storetest.BrowseHash("ready-ownership"), "image/jpeg")
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(jpg), document.PhotoQualitySignals{Focus: 0.1}, ""))
	storetest.BrowsePhotoNode(t, s, "ordinary.txt", storetest.BrowseHash("quality-document"), "text/plain")
	storetest.BrowsePhotoNode(t, s, "video.mp4", storetest.BrowseHash("quality-video"), "video/mp4")
	excluded := storetest.BrowsePhotoNode(t, s, "excluded-quality.jpg", storetest.BrowseHash("excluded-quality"), "image/jpeg")
	asset := storetest.MustAssetOf(t, s, excluded.ID)
	mustExclude(t, s, asset.ID, asset.Revision)
	missing := storetest.BrowsePhotoNode(t, s, "missing-preview.jpg", storetest.BrowseHash("quality-missing-preview"), "image/jpeg")
	unsupported := storetest.BrowsePhotoNode(t, s, "unsupported-preview.jpg", storetest.BrowseHash("quality-unsupported-preview"), "image/jpeg")
	missingMIME := storetest.BrowsePhotoNode(t, s, "missing-mime.jpg", storetest.BrowseHash("quality-missing-mime"), "")
	genericMIME := storetest.BrowsePhotoNode(t, s, "generic-mime.jpg", storetest.BrowseHash("quality-generic-mime"), "application/octet-stream")
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	canonical := terminalVisualPreviewWithRecipe(t, unsupported.BlobHash, recipe, document.VisualPreviewUnsupported, "unsupported_format")
	_, err = s.PublishVisualPreview(ctx, unsupported.CurrentVersionID, canonical, nil)
	require.NoError(t, err)
	check := func(pending, ready []int64) {
		t.Helper()
		for _, tc := range []struct {
			query string
			want  []int64
		}{
			{`{"filters":{"unevaluated":true}}`, pending},
			{`{"syntax":"advanced","text":"focus_min:0"}`, ready},
		} {
			value := storetest.SnapshotTestQuery(t, tc.query)
			snapshot, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
			require.NoError(t, err)
			var documentIDs []int64
			for _, row := range snapshot.Rows {
				documentIDs = append(documentIDs, row.NodeID)
			}
			require.ElementsMatch(t, tc.want, documentIDs, tc.query)
			page := storetest.BrowsePhotoPage(t, s, tc.query)
			var photoIDs []int64
			for _, row := range page.Items {
				photoIDs = append(photoIDs, row.NodeID)
			}
			require.ElementsMatch(t, tc.want, photoIDs, tc.query)
		}
	}
	check([]int64{missing.ID, unsupported.ID, missingMIME.ID, genericMIME.ID}, []int64{jpg.ID})
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(missingMIME), document.PhotoQualitySignals{}, ""))
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(genericMIME), document.PhotoQualitySignals{}, ""))
	check([]int64{missing.ID, unsupported.ID}, []int64{jpg.ID, missingMIME.ID, genericMIME.ID})
}

func TestPhotoQualityFiltersFollowMetadataVersion(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.BrowsePhotoNode(t, s, "quality.raw", storetest.BrowseHash("quality-raw"), "image/x-canon-cr2")
	storetest.DetachEnrolledImage(t, s, raw)
	jpeg := storetest.BrowsePhotoNode(t, s, "quality.jpg", storetest.BrowseHash("quality-jpeg"), "image/jpeg")
	jpegAsset := storetest.MustAssetOf(t, s, jpeg.ID)
	storetest.MustDetach(t, s, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	asset := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(raw), document.PhotoQualitySignals{Focus: 0.8}, ""))
	storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, new(storetest.FileByRole(asset.Files, photostore.PhotoRoleImage).ID))
	snapshot, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{"filters":{"focus_min":"0.7"}}`)})
	require.NoError(t, err)
	require.Len(t, snapshot.Rows, 1)
	require.Equal(t, raw.ID, snapshot.Rows[0].NodeID)
	require.Empty(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"focus_min":"0.7"}}`).Items)
	page := storetest.BrowsePhotoPage(t, s, `{"filters":{"unevaluated":true}}`)
	require.Len(t, page.Items, 1)
	require.Equal(t, asset.ID, page.Items[0].AssetID)
	require.Equal(t, jpeg.ID, page.Items[0].NodeID)
	snapshot, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{"filters":{"unevaluated":true}}`)})
	require.NoError(t, err)
	require.Len(t, snapshot.Rows, 1)
	require.Equal(t, jpeg.ID, snapshot.Rows[0].NodeID)
}

func TestPhotoQualityUnavailableIsTerminal(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.BrowsePhotoNode(t, s, "undecodable.jpg", storetest.BrowseHash("undecodable-quality"), "image/jpeg")
	require.NoError(t, s.PublishPhotoQualityUnavailable(t.Context(), qualityTarget(node), ""))
	require.NoError(t, s.PublishPhotoQualitySignals(t.Context(), qualityTarget(node), document.PhotoQualitySignals{Focus: 1}, ""))
	page := storetest.BrowsePhotoPage(t, s, `{}`)
	require.Len(t, page.Items, 1)
	require.Nil(t, page.Items[0].Quality)
	require.True(t, page.Items[0].QualityUnavailable)
	require.Len(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"unevaluated":true}}`).Items, 1)
	require.Empty(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"focus_min":"0"}}`).Items)
	require.Empty(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"focus_max":"1"}}`).Items)
}

func TestPhotoQualityRejectsInvalidStoredRows(t *testing.T) {
	t.Parallel()
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	require.NoError(t, err)
	for name, row := range map[string]string{
		"unknown state":         `'stale',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL`,
		"ready missing a score": `'ready',0,1,0,0,0,0,NULL,0`,
		"unavailable with data": `'unavailable',0,NULL,NULL,NULL,NULL,NULL,NULL,NULL`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			node := storetest.BrowsePhotoNode(t, s, "stored.jpg", storetest.BrowseHash("stored-quality"), "image/jpeg")
			storetest.MustExec(t, s.DB, `INSERT INTO photo_quality_signals(content_version_id,evaluator_fingerprint,state,`+
				photostore.PhotoQualityColumns+`) VALUES(?,?,`+row+`)`, node.CurrentVersionID, fingerprints.Evaluator)
			_, err = s.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`)}, nil)
			require.ErrorContains(t, err, "invalid photo quality state")
		})
	}
}
