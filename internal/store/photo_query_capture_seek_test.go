package store

import (
	"database/sql"
	"fmt"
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
// facets, and drops the year filter from the Year group only. The real count
// statement ListPhotoAssets runs must seek the timeline index, with or without
// duplicates collapsed.
func TestPhotoBrowseYearPickKeepsPageTimelineAndFacets(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	readDB := s.db
	release := make(chan struct{})
	close(release)
	var counts []string
	s.db = sql.OpenDB(photoSearchBeginConnector{db: readDB, start: func() {}, release: release, query: func(statement string) {
		if strings.HasPrefix(statement, "SELECT COUNT(*) FROM ") && strings.Contains(statement, "photo_assets a") {
			counts = append(counts, statement)
		}
	}})
	defer func() {
		require.NoError(t, s.db.Close())
		s.db = readDB
	}()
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
		counts = nil
		page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: snapshotTestQuery(t, raw)}, nil)
		require.NoError(t, err)
		require.Equal(t, tc.total, page.Total, "collapse=%q", tc.collapse)
		require.Len(t, counts, 1, "collapse=%q", tc.collapse)
		var plan []string
		rows, err := readDB.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+counts[0], make([]any, strings.Count(counts[0], "?"))...)
		require.NoError(t, err)
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			plan = append(plan, detail)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.Contains(t, strings.Join(plan, "\n"), "photo_timeline_sort_key", "collapse=%q", tc.collapse)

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
	for i := range 20 {
		name := fmt.Sprintf("filler-%d.jpg", i)
		node := browsePhotoNode(t, s, name, browseHash(name), "image/jpeg")
		browsePhotoMetadata(t, s, node, name, exifCapture("2019-03-04T12:00:00Z"))
	}
	readDB := s.db
	release := make(chan struct{})
	close(release)
	var counts []string
	s.db = sql.OpenDB(photoSearchBeginConnector{db: readDB, start: func() {}, release: release, query: func(statement string) {
		if strings.HasPrefix(statement, "SELECT COUNT(*) FROM ") && strings.Contains(statement, "photo_assets a") {
			counts = append(counts, statement)
		}
	}})
	defer func() {
		require.NoError(t, s.db.Close())
		s.db = readDB
	}()
	for _, tc := range []struct {
		name, filters string
		seeks         bool
	}{
		{"year", `{"capture_after":"2024-01-01","capture_before":"2025-01-01"}`, true},
		{"wide", `{"capture_after":"2000-01-01"}`, false},
		{"wide collapsed", `{"capture_after":"2000-01-01","collapse_duplicates":true}`, false},
		{"year collapsed", `{"capture_after":"2024-01-01","capture_before":"2025-01-01","collapse_duplicates":true}`, true},
	} {
		counts = nil
		_, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"filters":`+tc.filters+`}`)}, nil)
		require.NoError(t, err)
		require.Len(t, counts, 1, tc.name)
		require.Equal(t, tc.seeks, strings.Contains(counts[0], "FROM photo_timeline pl"), tc.name)
	}
}
