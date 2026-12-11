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

func TestPhotoBrowseCaptureSeekReadsTimelineIndex(t *testing.T) {
	t.Parallel()
	s := captureSeekVault(t)
	compiled := CompiledQuery{Query: snapshotTestQuery(t, `{"filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"}}`)}
	match := withPhotoCaptureSeek(compiledQueryFragment{sql: "TRUE"}, compiled)
	require.True(t, strings.HasPrefix(match.sql, "a.display_file_id IN"))
	require.Equal(t, []any{"2023-12-31", "2025-01-02"}, match.args)
	rows, err := s.db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN SELECT a.asset_id FROM photo_assets a WHERE `+match.sql, match.args...)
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
	require.Contains(t, strings.Join(plan, "\n"), "photo_timeline_sort_key")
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
