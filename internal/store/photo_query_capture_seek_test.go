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

func TestPhotoJumpCountTracksChanges(t *testing.T) {
	t.Parallel()
	for _, filtered := range []bool{false, true} {
		t.Run(fmt.Sprintf("filtered=%t", filtered), func(t *testing.T) {
			t.Parallel()
			s := captureSeekVault(t)
			counts := recordPhotoCounts(t, s)
			request := captureRequest(t, "desc")
			request.Stacks = false
			if filtered {
				request.Query.Filters.Kinds = []string{"photo"}
			}
			first, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.NotEmpty(t, *counts)
			*counts = nil
			request.JumpMonth = "2024-01"
			jump, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, first.Total, jump.Total)
			require.Empty(t, *counts, "the jump reuses the full list's count")
			request.JumpMonth = ""
			restarted, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, first.Total, restarted.Total)
			require.Empty(t, *counts, "a restart reuses the full list's count")
			request.JumpMonth = "2024-01"
			browsePhotoNode(t, s, "new-photo.jpg", browseHash("new-photo.jpg"), "image/jpeg")
			jump, err = s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, first.Total+1, jump.Total)
			require.NotEmpty(t, *counts, "a photo change invalidates the count")
		})
	}
}

func TestPhotoJumpCountSnapshotRace(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"before pin", "after pin"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			s := captureSeekVault(t)
			s.photoSearchTest = &photoSearchTestHooks{}
			request := captureRequest(t, "desc")
			request.Stacks = false
			first, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			add := func() {
				_, addErr := s.CreateFile(t.Context(), s.RootID(), "race-photo.jpg", browseHash("race-photo.jpg"), 10, "image/jpeg")
				require.NoError(t, addErr)
			}
			if order == "before pin" {
				s.photoSearchTest.beforeLexicalReadHook = func() { s.photoSearchTest.beforeLexicalReadHook = nil; add() }
			} else {
				s.photoSearchTest.afterLexicalPinHook = func() { s.photoSearchTest.afterLexicalPinHook = nil; add() }
			}
			request.JumpMonth = "2024-01"
			jump, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			want := first.Total
			if order == "before pin" {
				want++
			}
			require.Equal(t, want, jump.Total)
			jump, err = s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, first.Total+1, jump.Total)
		})
	}
}

func TestPhotoJumpAtLastMonthStartsAtTop(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	request := captureRequest(t, "desc")
	request.Query.Filters.CaptureBefore = "2026-01-01"
	request.PageSize = 50
	walk, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	request.JumpMonth = "2025-06"
	jump, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Equal(t, walk, jump)
}
