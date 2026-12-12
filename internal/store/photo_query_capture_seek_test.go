package store

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

func captureSeekVault(t *testing.T) *Store {
	t.Helper()
	s := newTestStore(t)
	for _, tc := range []struct{ name, stamp, offset string }{
		{"january-1.jpg", "2024-01-01T23:30-08:00", "-08:00"},
		{"january-2.jpg", "2024-01-02T00:30+14:00", "+14:00"},
		{"far-1.jpg", "9999-12-30T23:30-02:00", "-02:00"},
	} {
		node := browsePhotoNode(t, s, tc.name, browseHash(tc.name), "image/jpeg")
		browsePhotoMetadata(t, s, node, tc.name, photoMetadataField("created", "image.exif", "DateTimeOriginal",
			photoTimestamp(tc.stamp, tc.stamp, document.SourceMetadataPrecisionMinute,
				document.SourceMetadataTimezoneOffset, tc.offset)))
	}
	for name, stamp := range map[string]string{
		"year-end.jpg": "2023-12-31T12:00:00Z",
		"mid-2025.jpg": "2025-06-15T12:00:00Z",
		"far-2.jpg":    "9999-12-31T12:00:00Z",
		"old.jpg":      "2019-03-04T12:00:00Z",
	} {
		node := browsePhotoNode(t, s, name, browseHash(name), "image/jpeg")
		browsePhotoMetadata(t, s, node, name, exifCapture(stamp))
	}
	run, err := s.BeginIngest(t.Context(), "cli", "capture seek")
	require.NoError(t, err)
	ingestMtimePhoto(t, s, run, "mtime-2025.jpg", "2025-06-16T08:00:00Z")
	// A second file with january-1.jpg's content is one duplicate group in the collapsed browse.
	browsePhotoNode(t, s, "january-1-copy.jpg", browseHash("january-1.jpg"), "image/jpeg")
	return s
}

// recordPhotoStatements routes s through a connection that passes every
// statement it runs to record, until the test ends.
func recordPhotoStatements(t *testing.T, s *Store, record func(statement string)) {
	t.Helper()
	readDB := s.db
	release := make(chan struct{})
	close(release)
	s.db = sql.OpenDB(photoSearchBeginConnector{db: readDB, start: func() {}, release: release, query: record})
	t.Cleanup(func() {
		require.NoError(t, s.db.Close())
		s.db = readDB
	})
}

func isPhotoCount(statement string) bool {
	return strings.HasPrefix(statement, "SELECT COUNT(*) FROM ") && strings.Contains(statement, "photo_assets a")
}

// recordPhotoCounts records each photo count statement s runs.
func recordPhotoCounts(t *testing.T, s *Store) *[]string {
	t.Helper()
	var counts []string
	recordPhotoStatements(t, s, func(statement string) {
		if isPhotoCount(statement) {
			counts = append(counts, statement)
		}
	})
	return &counts
}

func explainPlan(t *testing.T, db *sql.DB, statement string) string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+statement, make([]any, strings.Count(statement, "?"))...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(plan, "\n")
}

func TestPhotoBrowseCaptureRangeMatchesExpectedPhotos(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	for _, tc := range []struct {
		name, filters string
		want          []string
	}{
		{"whole year", `{"capture_after":"2024-01-01","capture_before":"2025-01-01"}`, []string{"january-1-copy.jpg", "january-1.jpg", "january-2.jpg"}},
		{"after only", `{"capture_after":"2025-01-01"}`, []string{"far-1.jpg", "far-2.jpg", "mid-2025.jpg", "mtime-2025.jpg"}},
		{"before only", `{"capture_before":"2024-01-01"}`, []string{"old.jpg", "year-end.jpg"}},
		{"one day", `{"capture_after":"2025-06-15","capture_before":"2025-06-16"}`, []string{"mid-2025.jpg"}},
		{"january 2 by local day", `{"capture_after":"2024-01-02","capture_before":"2024-01-03"}`, []string{"january-2.jpg"}},
		{"january 1 by local day", `{"capture_after":"2024-01-01","capture_before":"2024-01-02"}`, []string{"january-1-copy.jpg", "january-1.jpg"}},
		{"year boundary", `{"capture_after":"2023-12-31","capture_before":"2024-01-01"}`, []string{"year-end.jpg"}},
		{"before last day", `{"capture_before":"9999-12-31"}`, []string{"far-1.jpg", "january-1-copy.jpg", "january-1.jpg", "january-2.jpg", "mid-2025.jpg", "mtime-2025.jpg", "old.jpg", "year-end.jpg"}},
		{"after last day", `{"capture_after":"9999-12-31"}`, []string{"far-2.jpg"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := browsePhotoPage(t, s, `{"filters":`+tc.filters+`}`)
			var names []string
			for _, item := range page.Items {
				names = append(names, item.Name)
			}
			require.ElementsMatch(t, tc.want, names)
			require.Equal(t, int64(len(tc.want)), page.Total)
		})
	}
}

// Picking a year keeps every photo in it, in the page, the timeline, and the
// facets, and drops the year filter from the Year group only.
func TestPhotoBrowseYearPickKeepsPageTimelineAndFacets(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	for _, tc := range []struct {
		collapse string
		total    int64
		year     int64
		january1 int64
	}{
		{"", 3, 3, 2},
		{`,"collapse_duplicates":true`, 2, 2, 1},
	} {
		raw := `{"filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"` + tc.collapse + `}}`
		page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: snapshotTestQuery(t, raw)}, nil)
		require.NoError(t, err)
		require.Equal(t, tc.total, page.Total, "collapse=%q", tc.collapse)

		faceted, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{
			Query: snapshotTestQuery(t, raw), Facets: []string{"year"},
		}, nil)
		require.NoError(t, err)
		years := facetCounts(facetByDimension(t, SnapshotProjection{Facets: faceted.Facets}, "year"))
		require.Equal(t, map[string]int64{"2019": 1, "2023": 1, "2024": tc.year, "2025": 2, "9999": 2}, years, "collapse=%q", tc.collapse)

		timeline, err := s.MaterializeQuerySnapshot(t.Context(), SnapshotRequest{
			FacetsOnly: true, Query: snapshotTestQuery(t, raw), Facets: []string{"capture_day"},
		})
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"2024-01-01": tc.january1, "2024-01-02": 1}, facetCounts(facetByDimension(t, timeline, "capture_day")), "collapse=%q", tc.collapse)
	}
}

// A range covering most of the library gains nothing from the sort-key seek
// and costs a second pass, so only a narrow range seeks the timeline index.
func TestPhotoBrowseCaptureSeekOnlyWhenRangeIsNarrow(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	readDB := s.db
	counts := recordPhotoCounts(t, s)
	for _, tc := range []struct {
		name, filters string
		seeks         bool
	}{
		{"year", `{"capture_after":"2024-01-01","capture_before":"2025-01-01"}`, true},
		{"wide", `{"capture_after":"2000-01-01"}`, false},
		{"wide collapsed", `{"capture_after":"2000-01-01","collapse_duplicates":true}`, false},
		{"year collapsed", `{"capture_after":"2024-01-01","capture_before":"2025-01-01","collapse_duplicates":true}`, true},
	} {
		*counts = nil
		_, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"filters":`+tc.filters+`}`)}, nil)
		require.NoError(t, err)
		require.Len(t, *counts, 1, tc.name)
		require.Equal(t, tc.seeks, strings.Contains((*counts)[0], "FROM photo_timeline pl"), tc.name)
		if tc.seeks {
			plan := explainPlan(t, readDB, (*counts)[0])
			require.Contains(t, plan, "photo_timeline_sort_key", tc.name)
		}
	}
}

func TestPhotoRankedYearMatchesUnfilteredOrder(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	photos := browsePhotoPage(t, s, `{}`)
	for _, item := range photos.Items {
		asset, err := s.PhotoAssetForNode(t.Context(), item.NodeID)
		require.NoError(t, err)
		file := fileByRole(asset.Files, PhotoRoleImage)
		_, err = editPhotoAuthored(t.Context(), s, []PhotoAuthoredTarget{{FileID: file.ID, Revision: file.Revision, Patch: PhotoAuthoredPatch{Caption: new("harbor")}}})
		require.NoError(t, err)
	}
	raw, err := s.CreateFile(t.Context(), s.RootID(), "harbor.cr2", fakeHash("a1"), 4, "application/octet-stream")
	require.NoError(t, err)
	jpg, err := s.CreateFile(t.Context(), s.RootID(), "display.jpg", fakeHash("b2"), 4, "image/jpeg")
	require.NoError(t, err)
	owned, err := s.PhotoAssetForNode(t.Context(), jpg.ID)
	require.NoError(t, err)
	_, err = s.DetachPhotoFile(t.Context(), owned.ID, owned.Revision, owned.Files[0].ID, PhotoDetachOptions{})
	require.NoError(t, err)
	asset, err := s.PromotePhotoNode(t.Context(), raw.ID, nil, PhotoRoleRAW, "")
	require.NoError(t, err)
	asset, err = s.AttachPhotoFile(t.Context(), asset.ID, asset.Revision, jpg.ID, PhotoRoleImage, nil)
	require.NoError(t, err)
	_, err = s.SetPhotoSettings(t.Context(), 1, PhotoSettingsUpdate{Preference: new("image")})
	require.NoError(t, err)
	display := fileByRole(asset.Files, PhotoRoleImage)
	node, err := s.NodeByID(t.Context(), display.NodeID)
	require.NoError(t, err)
	browsePhotoMetadata(t, s, node, "pair-date", exifCapture("2024-06-01T12:00:00Z"))
	all := browsePhotoPage(t, s, `{"text":"harbor","sort":{"field":"relevance","direction":"desc"}}`)
	filtered := browsePhotoPage(t, s, `{"text":"harbor","sort":{"field":"relevance","direction":"desc"},"filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"}}`)
	var want, got []string
	for _, item := range all.Items {
		if item.AssetID == asset.ID || strings.HasPrefix(item.Name, "january-") {
			want = append(want, item.AssetID)
		}
	}
	for _, item := range filtered.Items {
		got = append(got, item.AssetID)
	}
	require.Len(t, all.Items, 10)
	require.Len(t, want, 4)
	require.Contains(t, got, asset.ID)
	require.Equal(t, int64(len(want)), filtered.Total)
	require.Equal(t, want, got)

	value := snapshotTestQuery(t, `{"text":"harbor","sort":{"field":"relevance","direction":"desc"},"filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"}}`)
	err = s.withLexicalGenerationRead(t.Context(), func(q metadataQuerier, gen LexicalGeneration) error {
		compiled, err := (queryCompiler{photoDisplayMetadata: true}).compile(t.Context(), value, queryResolver{q: q})
		if err != nil {
			return err
		}
		compiled.captureSeek = false
		statement, args, err := rankedPhotoStatement(compiled, gen.ID, CoverageSelection{Configuration: "unconfigured"}, 250, true, false)
		if err != nil {
			return err
		}
		rows, err := q.QueryContext(t.Context(), statement, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var withoutSeek []string
		for rows.Next() {
			var nodeID, position int64
			var versionID, assetID string
			if err := rows.Scan(&nodeID, &versionID, &assetID, &position); err != nil {
				return err
			}
			withoutSeek = append(withoutSeek, assetID)
		}
		require.Equal(t, got, withoutSeek)
		return rows.Err()
	})
	require.NoError(t, err)
	// A matching RAW file's date must not override its display file's date.
	browsePhotoMetadata(t, s, raw, "raw-date", exifCapture("2024-06-01T12:00:00Z"))
	browsePhotoMetadata(t, s, node, "display-outside", exifCapture("2023-06-01T12:00:00Z"))
	filtered = browsePhotoPage(t, s, `{"text":"harbor","sort":{"field":"relevance","direction":"desc"},"filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"}}`)
	for _, item := range filtered.Items {
		require.NotEqual(t, asset.ID, item.AssetID)
	}
}

func TestPhotoRankedYearKeepsCandidateIndex(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	readDB := s.db
	var statements []string
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "candidates AS MATERIALIZED") {
			statements = append(statements, statement)
		}
	})
	for _, tc := range []struct {
		filters string
		seek    bool
	}{
		{`{"capture_after":"2024-01-01","capture_before":"2025-01-01"}`, true},
		{`{"capture_after":"2000-01-01"}`, false},
	} {
		statements = nil
		browsePhotoPage(t, s, `{"text":"january","sort":{"field":"relevance","direction":"desc"},"filters":`+tc.filters+`}`)
		require.Len(t, statements, 1)
		require.Equal(t, tc.seek, strings.Contains(statements[0], "+n.id IN (SELECT member.node_id FROM photo_timeline pl"))
		if tc.seek {
			plan := explainPlan(t, readDB, statements[0])
			require.Contains(t, plan, "SEARCH candidates USING AUTOMATIC COVERING INDEX")
			require.NotContains(t, plan, "SCAN candidates")
		}
	}
}

func TestPhotoRankedYearSuggestionAndCollapsedSeek(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	asset := albumAsset(t, s, "suggested.jpg")
	authored := albumAsset(t, s, "authored.jpg")
	for _, photo := range []PhotoAsset{asset, authored} {
		node, err := s.NodeByID(t.Context(), photo.Files[0].NodeID)
		require.NoError(t, err)
		browsePhotoMetadata(t, s, node, node.Name, exifCapture("2024-06-01T12:00:00Z"))
	}
	for _, name := range []string{"outside-a.jpg", "outside-b.jpg", "outside-c.jpg"} {
		node := browsePhotoNode(t, s, name, browseHash(name), "image/jpeg")
		browsePhotoMetadata(t, s, node, name, exifCapture("2023-06-01T12:00:00Z"))
	}
	_, err := s.EditPhotoAuthoredBatch(t.Context(), PhotoAuthoredBatch{Targets: preparedPhotoTargets(t.Context(), t, s, PhotoSetSelection{AssetIDs: []string{authored.ID}}), Patch: PhotoAuthoredPatch{Caption: new("harbor")}})
	require.NoError(t, err)
	putPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "harbor"})
	var statement string
	recordPhotoStatements(t, s, func(sql string) {
		if strings.Contains(sql, "candidates AS MATERIALIZED") {
			statement = sql
		}
	})
	for _, filters := range []string{
		`{"capture_after":"2024-01-01","capture_before":"2025-01-01"}`,
		`{"capture_after":"2024-01-01","capture_before":"2025-01-01","collapse_duplicates":true}`,
	} {
		statement = ""
		page := browsePhotoPage(t, s, `{"text":"harbor","sort":{"field":"relevance","direction":"desc"},"filters":`+filters+`}`)
		require.Len(t, page.Items, 2)
		require.Equal(t, int64(2), page.Total)
		require.Equal(t, authored.ID, page.Items[0].AssetID)
		require.False(t, page.Items[0].MatchedAISuggestion)
		require.Equal(t, asset.ID, page.Items[1].AssetID)
		require.True(t, page.Items[1].MatchedAISuggestion)
		require.Equal(t, 2, strings.Count(statement, "+n.id IN (SELECT member.node_id FROM photo_timeline pl"))
		plan := explainPlan(t, s.db, statement)
		require.NotContains(t, plan, "SCAN candidates")
	}
}

func TestPhotoRankedYearAndCamera(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, tc := range []struct{ name, date, camera string }{
		{"harbor-a.jpg", "2024-01-02T12:00:00Z", "Camera A"},
		{"harbor-b.jpg", "2024-02-03T12:00:00Z", "Camera A"},
		{"harbor-c.jpg", "2024-03-04T12:00:00Z", "Camera B"},
		{"harbor-d.jpg", "2023-04-05T12:00:00Z", "Camera A"},
		{"harbor-e.jpg", "2025-05-06T12:00:00Z", "Camera B"},
	} {
		node := browsePhotoNode(t, s, tc.name, browseHash(tc.name), "image/jpeg")
		browsePhotoMetadata(t, s, node, tc.name, exifCapture(tc.date), photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString(tc.camera)))
	}
	base := `{"text":"harbor","sort":{"field":"relevance","direction":"desc"}`
	all := browsePhotoPage(t, s, base+`}`)
	raw := base + `,"filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01","cameras":["Camera A"]}}`
	page := browsePhotoPage(t, s, raw)
	var want, got []string
	for _, item := range all.Items {
		if item.Name == "harbor-a.jpg" || item.Name == "harbor-b.jpg" {
			want = append(want, item.AssetID)
		}
	}
	for _, item := range page.Items {
		got = append(got, item.AssetID)
	}
	require.Len(t, want, 2)
	require.Equal(t, want, got)
	require.Equal(t, int64(2), page.Total)
	faceted, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: snapshotTestQuery(t, raw), Facets: []string{"year"}}, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"2023": 1, "2024": 2}, facetCounts(facetByDimension(t, SnapshotProjection{Facets: faceted.Facets}, "year")))
	timeline, err := s.MaterializeQuerySnapshot(t.Context(), SnapshotRequest{FacetsOnly: true, Query: snapshotTestQuery(t, raw), Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"2024-01-02": 1, "2024-02-03": 1}, facetCounts(facetByDimension(t, timeline, "capture_day")))
	cleared := browsePhotoPage(t, s, base+`}`)
	require.Equal(t, all, cleared)
}
