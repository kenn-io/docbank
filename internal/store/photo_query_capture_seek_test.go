package store

import (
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
	browsePhotoNode(t, s, "undated.jpg", browseHash("undated.jpg"), "image/jpeg")
	return s
}

func TestPhotoBrowseCaptureRangeMatchesExpectedPhotos(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	for _, tc := range []struct {
		name, filters string
		want          []string
	}{
		{"whole year", `{"capture_after":"2024-01-01","capture_before":"2025-01-01"}`, []string{"january-1.jpg", "january-2.jpg"}},
		{"after only", `{"capture_after":"2025-01-01"}`, []string{"far-1.jpg", "far-2.jpg", "mid-2025.jpg", "mtime-2025.jpg"}},
		{"before only", `{"capture_before":"2024-01-01"}`, []string{"old.jpg", "year-end.jpg"}},
		{"one day", `{"capture_after":"2025-06-15","capture_before":"2025-06-16"}`, []string{"mid-2025.jpg"}},
		{"padding keeps local day", `{"capture_after":"2024-01-02","capture_before":"2024-01-03"}`, []string{"january-2.jpg"}},
		{"year boundary", `{"capture_after":"2023-12-31","capture_before":"2024-01-01"}`, []string{"year-end.jpg"}},
		{"before last day", `{"capture_before":"9999-12-31"}`, []string{"far-1.jpg", "january-1.jpg", "january-2.jpg", "mid-2025.jpg", "mtime-2025.jpg", "old.jpg", "year-end.jpg"}},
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

// The real browse count statement, built by the scope ListPhotoAssets uses,
// must seek the timeline index for a year, with or without duplicates collapsed.
func TestPhotoBrowseCaptureSeekReadsTimelineIndex(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	for _, collapse := range []string{"", `,"collapse_duplicates":true`} {
		request, err := normalizePhotoBrowseRequest(PhotoBrowseRequest{
			Query: snapshotTestQuery(t, `{"filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"`+collapse+`}}`),
		})
		require.NoError(t, err)
		var plan []string
		err = s.withLexicalGenerationRead(t.Context(), func(q metadataQuerier, generation LexicalGeneration) error {
			compiled, err := (queryCompiler{photoDisplayMetadata: true}).compile(t.Context(), request.Query, queryResolver{q: q})
			if err != nil {
				return err
			}
			scope, err := newPhotoBrowseScope(t.Context(), q, compiled, generation.ID, request.Coverage, false)
			if err != nil {
				return err
			}
			statement, args, err := scope.bind(`SELECT COUNT(*) FROM ` + photoBrowseScopeFrom + ` WHERE ` + scope.where())
			if err != nil {
				return err
			}
			rows, err := q.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+statement, args...)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					return err
				}
				plan = append(plan, detail)
			}
			return rows.Err()
		})
		require.NoError(t, err)
		require.Contains(t, strings.Join(plan, "\n"), "photo_timeline_sort_key", "collapse=%q", collapse)
	}
}

// Picking a year keeps every photo in it, in the page, the timeline, and the
// facets, and drops the year filter from the Year group only.
func TestPhotoBrowseYearPickKeepsPageTimelineAndFacets(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	for _, collapse := range []string{"", `,"collapse_duplicates":true`} {
		raw := `{"filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"` + collapse + `}}`
		page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{
			Query: snapshotTestQuery(t, raw), Facets: []string{"year", "camera"},
		}, nil)
		require.NoError(t, err)
		require.Equal(t, int64(2), page.Total, "collapse=%q", collapse)
		years := facetCounts(facetByDimension(t, SnapshotProjection{Facets: page.Facets}, "year"))
		require.Equal(t, map[string]int64{"2019": 1, "2023": 1, "2024": 2, "2025": 2, "9999": 2}, years, "collapse=%q", collapse)

		timeline, err := s.MaterializeQuerySnapshot(t.Context(), SnapshotRequest{
			FacetsOnly: true, Query: snapshotTestQuery(t, raw), Facets: []string{"capture_day"},
		})
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"2024-01-01": 1, "2024-01-02": 1}, facetCounts(facetByDimension(t, timeline, "capture_day")), "collapse=%q", collapse)
	}
}

func TestCaptureKeyBounds(t *testing.T) {
	t.Parallel()
	lower, upper := captureKeyBounds("2024-01-01", "2025-01-01")
	require.Equal(t, "2023-12-31", lower)
	require.Equal(t, "2025-01-02", upper)
	lower, upper = captureKeyBounds("", "9999-12-31")
	require.Empty(t, lower)
	require.Empty(t, upper, "no key sorts above the last day")
	lower, upper = captureKeyBounds("0001-01-01", "")
	require.Empty(t, lower)
	require.Empty(t, upper)
}

// Collapsing duplicates inside a year keeps one representative of each
// duplicate group dated in the year, and none from a group dated outside it.
func TestPhotoBrowseYearPickCollapsesDuplicates(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, tc := range []struct{ name, hash, stamp string }{
		{"twin-a.jpg", "twin-in", "2024-05-05T12:00:00Z"},
		{"twin-b.jpg", "twin-in", "2024-05-05T12:00:00Z"},
		{"out-a.jpg", "twin-out", "2022-05-05T12:00:00Z"},
		{"out-b.jpg", "twin-out", "2022-05-05T12:00:00Z"},
	} {
		node := browsePhotoNode(t, s, tc.name, browseHash(tc.hash), "image/jpeg")
		browsePhotoMetadata(t, s, node, tc.hash, exifCapture(tc.stamp))
	}
	year := `"capture_after":"2024-01-01","capture_before":"2025-01-01"`
	require.Equal(t, int64(2), browsePhotoPage(t, s, `{"filters":{`+year+`}}`).Total)
	collapsed := browsePhotoPage(t, s, `{"filters":{`+year+`,"collapse_duplicates":true}}`)
	require.Equal(t, int64(1), collapsed.Total)
	require.Contains(t, []string{"twin-a.jpg", "twin-b.jpg"}, collapsed.Items[0].Name)
}
