package photostore_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func captureSeekVault(t *testing.T) *store.Store {
	t.Helper()
	s := storetest.New(t)
	for _, tc := range []struct{ name, stamp, offset string }{
		{"january-1.jpg", "2024-01-01T23:30-08:00", "-08:00"},
		{"january-2.jpg", "2024-01-02T00:30+14:00", "+14:00"},
		{"far-1.jpg", "9999-12-30T23:30-02:00", "-02:00"},
	} {
		node := storetest.BrowsePhotoNode(t, s, tc.name, storetest.BrowseHash(tc.name), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, tc.name, storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal",
			storetest.PhotoTimestamp(tc.stamp, tc.stamp, document.SourceMetadataPrecisionMinute,
				document.SourceMetadataTimezoneOffset, tc.offset)))
	}
	for name, stamp := range map[string]string{
		"year-end.jpg": "2023-12-31T12:00:00Z",
		"mid-2025.jpg": "2025-06-15T12:00:00Z",
		"far-2.jpg":    "9999-12-31T12:00:00Z",
		"old.jpg":      "2019-03-04T12:00:00Z",
	} {
		node := storetest.BrowsePhotoNode(t, s, name, storetest.BrowseHash(name), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, name, storetest.EXIFCapture(stamp))
	}
	run := storetest.MustIngestRun(t, s, "cli", "capture seek")
	storetest.IngestMtimePhoto(t, s, run, "mtime-2025.jpg", "2025-06-16T08:00:00Z")
	// A second file with january-1.jpg's content is one duplicate group in the collapsed browse.
	storetest.BrowsePhotoNode(t, s, "january-1-copy.jpg", storetest.BrowseHash("january-1.jpg"), "image/jpeg")
	return s
}

// recordPhotoStatements routes s through a connection that passes every
// statement it runs to record, until the test ends.
func recordPhotoStatements(t *testing.T, s *store.Store, record func(statement string)) {
	t.Helper()
	readDB := s.DB
	release := make(chan struct{})
	close(release)
	s.DB = sql.OpenDB(storetest.PhotoSearchBeginConnector{Db: readDB, Start: func() {}, Release: release, Query: func(_ context.Context, query string) { record(query) }})
	t.Cleanup(func() {
		require.NoError(t, s.DB.Close())
		s.DB = readDB
	})
}

func isPhotoCount(statement string) bool {
	return strings.HasPrefix(statement, "SELECT COUNT(*) FROM ") && strings.Contains(statement, "photo_assets a")
}

// recordPhotoCounts records each photo count statement s runs.
func recordPhotoCounts(t *testing.T, s *store.Store) *[]string {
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
			page := storetest.BrowsePhotoPage(t, s, `{"filters":`+tc.filters+`}`)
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
		page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, raw)}, nil)
		require.Equal(t, tc.total, page.Total, "collapse=%q", tc.collapse)

		faceted := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{
			Query: storetest.SnapshotTestQuery(t, raw), Facets: []string{"year"},
		}, nil)
		years := storetest.FacetCounts(storetest.FacetByDimension(t, querystore.SnapshotProjection{Facets: faceted.Facets}, "year"))
		require.Equal(t, map[string]int64{"2019": 1, "2023": 1, "2024": tc.year, "2025": 2, "9999": 2}, years, "collapse=%q", tc.collapse)

		timeline, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{
			FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, raw), Facets: []string{"capture_day"},
		})
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"2024-01-01": tc.january1, "2024-01-02": 1}, storetest.FacetCounts(storetest.FacetByDimension(t, timeline, "capture_day")), "collapse=%q", tc.collapse)
	}
}

// A range covering most of the library gains nothing from the sort-key seek
// and costs a second pass, so only a narrow range seeks the timeline index.
func TestPhotoBrowseCaptureSeekOnlyWhenRangeIsNarrow(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	readDB := s.DB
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
		storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{"filters":`+tc.filters+`}`)}, nil)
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
			first := storetest.MustBrowse(t, s, request, nil)
			require.NotEmpty(t, *counts)
			*counts = nil
			request.JumpMonth = "2024-01"
			jump := storetest.MustBrowse(t, s, request, nil)
			require.Equal(t, first.Total, jump.Total)
			require.Empty(t, *counts, "the jump reuses the full list's count")
			request.JumpMonth = ""
			restarted := storetest.MustBrowse(t, s, request, nil)
			require.Equal(t, first.Total, restarted.Total)
			require.Empty(t, *counts, "a restart reuses the full list's count")
			if filtered {
				request.JumpMonth = "2024-01"
				storetest.BrowsePhotoNode(t, s, "new-photo.jpg", storetest.BrowseHash("new-photo.jpg"), "image/jpeg")
				jump = storetest.MustBrowse(t, s, request, nil)
				require.Equal(t, first.Total+1, jump.Total)
				require.NotEmpty(t, *counts, "a photo change invalidates the filtered count")
			}
		})
	}
}

func TestPhotoJumpCountSnapshotRace(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"before pin", "after pin"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			s := captureSeekVault(t)
			s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
			request := captureRequest(t, "desc")
			request.Stacks = false
			first := storetest.MustBrowse(t, s, request, nil)
			add := func() {
				_, addErr := s.CreateFile(t.Context(), s.RootID(), "race-photo.jpg", storetest.BrowseHash("race-photo.jpg"), 10, "image/jpeg")
				require.NoError(t, addErr)
			}
			if order == "before pin" {
				s.PhotoSearchTest.BeforeLexicalReadHook = func() { s.PhotoSearchTest.BeforeLexicalReadHook = nil; add() }
			} else {
				s.PhotoSearchTest.AfterLexicalPinHook = func() { s.PhotoSearchTest.AfterLexicalPinHook = nil; add() }
			}
			request.JumpMonth = "2024-01"
			jump := storetest.MustBrowse(t, s, request, nil)
			want := first.Total
			if order == "before pin" {
				want++
			}
			require.Equal(t, want, jump.Total)
			jump = storetest.MustBrowse(t, s, request, nil)
			require.Equal(t, first.Total+1, jump.Total)
		})
	}
}
