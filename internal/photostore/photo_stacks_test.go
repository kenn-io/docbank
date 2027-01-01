package photostore_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func stackIndexes(t *testing.T, s *store.Store, ids []string) [][]int {
	t.Helper()
	groups, unavailable, _, _, err := s.PhotoStackGroups(t.Context(), ids, false, "")
	require.NoError(t, err)
	require.Empty(t, unavailable)
	result := [][]int{}
	for _, group := range groups {
		indexes := make([]int, len(group))
		for i, id := range group {
			indexes[i] = slices.Index(ids, id)
		}
		result = append(result, indexes)
	}
	return result
}

func captureRequest(t *testing.T, direction string) photostore.PhotoBrowseRequest {
	t.Helper()
	return photostore.PhotoBrowseRequest{Stacks: true, PageSize: 1, Query: storetest.SnapshotTestQuery(t, `{"sort":{"field":"capture_time","direction":"`+direction+`"}}`)}
}

// stackPages reads every page and returns each page's items and stacks.
func stackPages(t *testing.T, s *store.Store, request photostore.PhotoBrowseRequest) ([][]string, [][]string) {
	t.Helper()
	var items, stacks [][]string
	var boundary *photostore.PhotoBrowsePosition
	for {
		page := storetest.MustBrowse(t, s, request, boundary)
		items = append(items, rowIDs(page.Items))
		for _, stack := range page.Stacks {
			stacks = append(stacks, stack.AssetIDs)
		}
		if page.Next == nil {
			return items, stacks
		}
		boundary = page.Next
	}
}

func rowIDs(rows []photostore.PhotoBrowseRow) []string {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.AssetID
	}
	return ids
}

func TestPhotoStackRelevancePage(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "cli", "synthetic ranked bursts")
	first := storetest.StackPhoto(t, s, run, "/shots/frame-1.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond)
	single := storetest.StackPhoto(t, s, run, "/other/frame-2.jpg", "2024-06-10T12:00:01Z", document.SourceMetadataPrecisionSecond)
	last := storetest.StackPhoto(t, s, run, "/shots/frame-3.jpg", "2024-06-10T12:00:02Z", document.SourceMetadataPrecisionSecond)
	request := photostore.PhotoBrowseRequest{Stacks: true, PageSize: 3, Query: storetest.SnapshotTestQuery(t, `{"text":"frame","sort":{"field":"relevance","direction":"desc"}}`)}
	page := storetest.MustBrowse(t, s, request, nil)
	require.Equal(t, []string{last, first, single}, rowIDs(page.Items))
	require.Equal(t, []photostore.PhotoStack{{AssetIDs: []string{first, last}, RepresentativeID: first}}, page.Stacks)
	require.Nil(t, page.Next)

	// Relevance has a single bounded page. A sibling outside it stays out of
	// both the shown stack and the decision membership.
	request.PageSize = 2
	page = storetest.MustBrowse(t, s, request, nil)
	require.Equal(t, []string{last, single}, rowIDs(page.Items))
	require.Empty(t, page.Stacks)
	require.EqualValues(t, 3, page.Total)

	groups, unavailable, _, _, err := s.PhotoStackGroups(t.Context(), []string{last, single, first}, false, "")
	require.NoError(t, err)
	require.Empty(t, unavailable)
	require.Equal(t, [][]string{{last, first}}, groups)

	for _, id := range []string{first, single, last} {
		asset := storetest.MustAsset(t, s, id)
		storetest.PutPhotoSuggestion(t, s, asset, document.PhotoDescription{Caption: "harbor"})
	}
	for _, sort := range []string{"relevance", "capture_time"} {
		request.Query = storetest.SnapshotTestQuery(t, `{"text":"harbor","sort":{"field":"`+sort+`","direction":"desc"}}`)
		request.PageSize = 3
		page = storetest.MustBrowse(t, s, request, nil)
		require.Len(t, page.Items, 3)
		require.Equal(t, []photostore.PhotoStack{{AssetIDs: []string{first, last}, RepresentativeID: first}}, page.Stacks)
		for _, row := range page.Items {
			require.True(t, row.MatchedAISuggestion, "%s: %s", sort, row.AssetID)
		}
	}
}

func TestPhotoStackOtherKeysetSortsKeepIndividualRows(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ids := storetest.BurstPhotos(t, s, 3)
	request := photostore.PhotoBrowseRequest{Stacks: true, PageSize: 1, Query: storetest.SnapshotTestQuery(t, `{"sort":{"field":"name","direction":"asc"}}`)}
	pages, stacks := stackPages(t, s, request)
	require.Empty(t, stacks)
	require.Len(t, pages, 3)
	for _, page := range pages {
		require.Len(t, page, 1)
	}
	require.ElementsMatch(t, ids, slices.Concat(pages...))
}

func checkPhotoStackDescendingTimestampTies(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	run := storetest.MustIngestRun(t, s, "cli", "synthetic tied captures")
	var ids []string
	for i := range 5 {
		ids = append(ids, storetest.StackPhoto(t, s, run, fmt.Sprintf("/shots/tie-%d.jpg", i), "2024-06-10T12:00:02Z", document.SourceMetadataPrecisionSecond))
	}
	slices.Sort(ids)
	setCamera := func(id, stamp, model string) {
		asset := storetest.MustAsset(t, s, id)
		node := storetest.MustNode(t, s, asset.Files[0].NodeID)
		storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.BrowseHash(id+model), storetest.PhotoCanonical(t,
			storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, "")),
			storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString(model))))
	}
	for i, model := range []string{"A", "B", "C", "A", "C"} {
		setCamera(ids[i], "2024-06-10T12:00:02Z", model)
	}
	older := storetest.StackPhoto(t, s, run, "/shots/older.jpg", "2024-06-10T12:00:01Z", document.SourceMetadataPrecisionSecond,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("A")))
	request := captureRequest(t, "desc")
	first := storetest.MustBrowse(t, s, request, nil)
	require.NotNil(t, first.Next)
	t.Run("display and pages", func(t *testing.T) {
		require.Equal(t, []string{ids[0], ids[3], older}, rowIDs(first.Items))
		require.Equal(t, []string{older, ids[0], ids[3]}, first.Stacks[0].AssetIDs)
		pages, _ := stackPages(t, s, request)
		require.Equal(t, [][]string{{ids[0], ids[3], older}, {ids[1]}, {ids[2], ids[4]}}, pages)
	})
	t.Run("frontier preserves future ties", func(t *testing.T) {
		setCamera(ids[4], "2024-06-10T12:00:02Z", "D")
		next, err := s.ListPhotoAssets(t.Context(), request, first.Next)
		require.NoError(t, err, "a future-only stack change must leave the cursor valid")
		require.Equal(t, []string{ids[1]}, rowIDs(next.Items))
	})
}

func checkPhotoStackTimeRules(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	var fixtures []struct {
		Name string `json:"name"`
		Gap  int    `json:"gap"`
		Rows []struct {
			Time      string `json:"time"`
			Precision string `json:"precision"`
			Folder    string `json:"folder"`
			Make      string `json:"make"`
			Model     string `json:"model"`
		} `json:"rows"`
		Stacks [][]int `json:"stacks"`
	}
	data, err := os.ReadFile("testdata/photo-bursts.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &fixtures))
	for _, fixture := range fixtures {
		t.Run(fixture.Name, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			run := storetest.MustIngestRun(t, s, "cli", "synthetic bursts")
			ids := make([]string, len(fixture.Rows))
			for i, row := range fixture.Rows {
				var fields []document.SourceMetadataFieldV1
				for _, field := range []struct{ key, source, value string }{{"camera_make", "Make", row.Make}, {"camera_model", "Model", row.Model}} {
					if field.value != "" {
						fields = append(fields, storetest.PhotoMetadataField("image.exif."+field.key, "image.exif", field.source, storetest.PhotoString(field.value)))
					}
				}
				ids[i] = storetest.StackPhoto(t, s, run, fmt.Sprintf("/%s/frame-%d.jpg", row.Folder, i), row.Time, document.SourceMetadataTimestampPrecision(row.Precision), fields...)
			}
			mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(fixture.Gap)})
			require.Equal(t, fixture.Stacks, stackIndexes(t, s, ids))
			// Query-driven paging remains a separate PostgreSQL port.
			if s.PostgresSchema != "" {
				return
			}
			// Library pages probe neighbors in SQL; they must find the same stacks.
			_, stacks := stackPages(t, s, captureRequest(t, "asc"))
			paged := [][]int{}
			for _, stack := range stacks {
				indexes := make([]int, len(stack))
				for i, id := range stack {
					indexes[i] = slices.Index(ids, id)
				}
				slices.Sort(indexes)
				paged = append(paged, indexes)
			}
			slices.SortFunc(paged, func(a, b []int) int { return a[0] - b[0] })
			require.Equal(t, fixture.Stacks, paged)
		})
	}
}

func checkPhotoStackCameraSerialMatching(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, tc := range []struct {
		name, first, second string
		grouped             bool
	}{
		{"equal", "Body-001", "Body-001", true},
		{"missing", "", "", true},
		{"known and missing", "Body-001", "", false},
		{"missing and known", "", "Body-001", false},
		{"case sensitive", "Body-001", "BODY-001", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			run := storetest.MustIngestRun(t, s, "cli", "synthetic serial matching")
			var ids []string
			for i, serial := range []string{tc.first, tc.second} {
				var fields []document.SourceMetadataFieldV1
				if serial != "" {
					fields = append(fields, storetest.PhotoMetadataField("image.exif.body_serial_number", "image.exif", "BodySerialNumber", storetest.PhotoString(serial)))
				}
				ids = append(ids, storetest.StackPhoto(t, s, run, fmt.Sprintf("/shots/frame-%d.jpg", i), fmt.Sprintf("2024-06-10T12:00:0%dZ", i), document.SourceMetadataPrecisionSecond, fields...))
			}
			groups := stackIndexes(t, s, ids)
			if tc.grouped {
				require.Equal(t, [][]int{{0, 1}}, groups)
			} else {
				require.Empty(t, groups)
			}
		})
	}
}

func TestPhotoStackFoldersFollowSourceProvenance(t *testing.T) {
	t.Parallel()
	t.Run("restored caller references stay opaque", func(t *testing.T) {
		s := storetest.New(t)
		run, err := s.BeginCallerSuppliedIngest(t.Context(), "agent", "synthetic source")
		require.NoError(t, err)
		ids := []string{
			storetest.StackPhoto(t, s, run, "/shared/frame-0.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond),
			storetest.StackPhoto(t, s, run, "/shared/frame-1.jpg", "2024-06-10T12:00:01Z", document.SourceMetadataPrecisionSecond),
		}
		var exported bytes.Buffer
		require.NoError(t, s.ExportMetadata(t.Context(), &exported))
		restored := storetest.New(t)
		require.NoError(t, restored.ImportMetadata(t.Context(), strings.NewReader(exported.String())))
		require.Empty(t, stackIndexes(t, restored, ids))
		page := storetest.MustBrowse(t, restored, captureRequest(t, "asc"), nil)
		require.Empty(t, page.Stacks)
		require.Len(t, page.Items, 1)
	})
	t.Run("push and watch namespaces", func(t *testing.T) {
		s := storetest.New(t)
		var ids []string
		for i, source := range []string{"camera-a", "camera-a", "camera-b", "camera-b"} {
			name := fmt.Sprintf("frame-%d.jpg", i)
			node, outcome, err := s.AcceptPush(t.Context(), photostore.PushSource{Name: source, Ref: "DCIM/" + name}, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/" + source, Name: name, Hash: storetest.BrowseHash(source + name), Size: 20, MIMEType: "image/jpeg"})
			require.NoError(t, err)
			require.Equal(t, "added", outcome)
			storetest.BrowsePhotoMetadata(t, s, node, source+name, storetest.EXIFCapture(fmt.Sprintf("2024-06-10T12:00:0%dZ", i)))
			asset := storetest.MustAssetOf(t, s, node.ID)
			ids = append(ids, asset.ID)
		}
		for i, source := range []string{"watch-a", "watch-a", "watch-b"} {
			run := storetest.MustIngestRun(t, s, "watch", source)
			ids = append(ids, storetest.StackPhoto(t, s, run, fmt.Sprintf("DCIM/watch-%d.jpg", i), "2024-06-10T13:00:00Z", document.SourceMetadataPrecisionSecond))
		}
		require.Equal(t, [][]int{{0, 1}, {2, 3}, {4, 5}}, stackIndexes(t, s, ids))
	})
}

func TestPhotoStackLibraryPagesQueryScopedBursts(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "cli", "synthetic interleaved imports")
	// A1,B1,A2,B2 interleave by capture time; X is a lone frame between them.
	a1 := storetest.StackPhoto(t, s, run, "/A/harbor-1.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond)
	b1 := storetest.StackPhoto(t, s, run, "/B/field-1.jpg", "2024-06-10T12:00:01Z", document.SourceMetadataPrecisionSecond)
	a2 := storetest.StackPhoto(t, s, run, "/A/harbor-2.jpg", "2024-06-10T12:00:02Z", document.SourceMetadataPrecisionSecond)
	b2 := storetest.StackPhoto(t, s, run, "/B/field-2.jpg", "2024-06-10T12:00:03Z", document.SourceMetadataPrecisionSecond)
	x := storetest.StackPhoto(t, s, run, "/X/lone.jpg", "2024-06-10T12:30:00Z", document.SourceMetadataPrecisionSecond)
	undated := storetest.StackPhoto(t, s, run, "/A/undated.jpg", "", "")
	asc := captureRequest(t, "asc")
	// The file-time photo sorts by its earlier modified time and never joins a stack.
	items, stacks := stackPages(t, s, asc)
	require.Equal(t, [][]string{{undated}, {a1, a2}, {b1, b2}, {x}}, items)
	require.Equal(t, [][]string{{a1, a2}, {b1, b2}}, stacks)
	items, _ = stackPages(t, s, captureRequest(t, "desc"))
	require.Equal(t, [][]string{{x}, {b2, b1}, {a2, a1}, {undated}}, items)
	page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Stacks: true, PageSize: 2, Query: asc.Query}, nil)
	require.Equal(t, []string{undated, a1, a2}, rowIDs(page.Items), "the page finishes its last stack")
	require.Equal(t, int64(6), page.Total)
	require.Equal(t, a1, page.Stacks[0].RepresentativeID)
	// The query decides membership: excluding B leaves A's frames and no hidden siblings.
	filtered := asc
	filtered.Query = storetest.SnapshotTestQuery(t, `{"text":"harbor","sort":{"field":"capture_time","direction":"asc"}}`)
	items, stacks = stackPages(t, s, filtered)
	require.Equal(t, [][]string{{a1, a2}}, items)
	require.Equal(t, [][]string{{a1, a2}}, stacks)
	album := mustCreatePhotoSet(t, s, "Burst album")
	mustChangeMembers(t, s, album.ID, album.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{a1, a2}})
	albumQuery := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"filters":{"set_ids":[%q]},"sort":{"field":"capture_time","direction":"asc"}}`, album.ID))
	items, stacks = stackPages(t, s, photostore.PhotoBrowseRequest{Stacks: true, PageSize: 1, Query: albumQuery})
	require.Equal(t, [][]string{{a1, a2}}, items)
	require.Equal(t, [][]string{{a1, a2}}, stacks)
	// Without stacks, pages keep the plain capture-time keyset.
	plain := asc
	plain.Stacks = false
	items, stacks = stackPages(t, s, plain)
	require.Equal(t, [][]string{{undated}, {a1}, {b1}, {a2}, {b2}, {x}}, items)
	require.Empty(t, stacks)
	// A frame imported between pages joins the live result.
	first := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Stacks: true, PageSize: 3, Query: asc.Query}, nil)
	b3 := storetest.StackPhoto(t, s, run, "/B/field-3.jpg", "2024-06-10T12:00:04Z", document.SourceMetadataPrecisionSecond)
	second := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Stacks: true, PageSize: 3, Query: asc.Query}, first.Next)
	require.Equal(t, []string{b1, b2, b3}, rowIDs(second.Items))
	require.Equal(t, int64(6), second.Total)
	missing := "00000000-0000-4000-8000-000000000009"
	groups, unavailable, gap, _, err := s.PhotoStackGroups(t.Context(), []string{b2, a2, missing, b1, a1}, false, "")
	require.NoError(t, err)
	require.Equal(t, [][]string{{b2, b1}, {a2, a1}}, groups)
	require.Equal(t, []string{missing}, unavailable)
	require.Equal(t, 2, gap)
	require.NotContains(t, slices.Concat(groups...), b3)
	// Changing the gap invalidates cursors bound to the old grouping.
	mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(1)})
	_, err = s.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Stacks: true, PageSize: 3, Query: asc.Query}, first.Next)
	require.ErrorIs(t, err, corestore.ErrInvalidPhotoCursor)
	items, _ = stackPages(t, s, asc)
	require.Equal(t, [][]string{{undated}, {a1}, {b1}, {a2}, {b2, b3}, {x}}, items)
}

func TestPhotoStackGroupsRejectInvalidInputs(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	a1 := storetest.BurstPhotos(t, s, 1)[0]
	_, _, gap, incomplete, err := s.PhotoStackGroups(t.Context(), []string{a1, a1}, false, "")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	require.Zero(t, gap)
	require.False(t, incomplete)
	_, _, gap, incomplete, err = s.PhotoStackGroups(t.Context(), []string{a1}, true, "")
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	require.Zero(t, gap)
	require.False(t, incomplete)
}

func checkPhotoStackCursorMembershipFrontier(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for _, direction := range []string{"asc", "desc"} {
		t.Run(direction+"/camera edit", func(t *testing.T) {
			s := open(t)
			ids := storetest.BurstPhotos(t, s, 3)
			run := storetest.MustIngestRun(t, s, "cli", "synthetic cursor neighbors")
			for i, stamp := range []string{"2024-06-10T11:00:00Z", "2024-06-10T13:00:00Z"} {
				storetest.StackPhoto(t, s, run, fmt.Sprintf("/other/frame-%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond)
			}
			request := captureRequest(t, direction)
			request.PageSize = 2
			first := storetest.MustBrowse(t, s, request, nil)
			require.NotNil(t, first.Next)
			asset := storetest.MustAsset(t, s, ids[1])
			node := storetest.MustNode(t, s, asset.Files[0].NodeID)
			storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.BrowseHash("camera-edit"), storetest.PhotoCanonical(t,
				storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp("2024-06-10T12:00:01Z", "2024-06-10T12:00:01Z", document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, "")),
				storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("R6"))))
			_, err := s.ListPhotoAssets(t.Context(), request, first.Next)
			require.ErrorIs(t, err, corestore.ErrInvalidPhotoCursor)
		})
		for _, offset := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s/boundary-%d", direction, offset), func(t *testing.T) {
				s := open(t)
				run := storetest.MustIngestRun(t, s, "cli", "synthetic cursor frontier")
				var ids []string
				for i := range 4 {
					ids = append(ids, storetest.StackPhoto(t, s, run, fmt.Sprintf("/A/frame-%d.jpg", i), fmt.Sprintf("2024-06-10T12:00:0%dZ", i), document.SourceMetadataPrecisionSecond))
				}
				joined := ids[3]
				second := 1 + min(offset, 1)
				if direction == "desc" {
					joined = ids[0]
					second = 1 - min(offset, 1)
				}
				base := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
				stamp := base.Add(time.Duration(second)*time.Second + 500*time.Millisecond)
				other := storetest.StackPhoto(t, s, run, "/B/other.jpg", stamp.Format(time.RFC3339Nano), document.SourceMetadataPrecisionFraction)
				expected := append(slices.Clone(ids), other)
				if offset == 2 {
					step := time.Second
					if direction == "desc" {
						step = -step
					}
					expected = append(expected, storetest.StackPhoto(t, s, run, "/B/other-2.jpg", stamp.Add(step).Format(time.RFC3339Nano), document.SourceMetadataPrecisionFraction))
				}
				expected = append(expected, storetest.StackPhoto(t, s, run, "/C/end.jpg", base.Add(10*time.Minute).Format(time.RFC3339), document.SourceMetadataPrecisionSecond), storetest.StackPhoto(t, s, run, "/C/start.jpg", base.Add(-10*time.Minute).Format(time.RFC3339), document.SourceMetadataPrecisionSecond))
				storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: []string{joined}}), Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("reject")}})
				request := captureRequest(t, direction)
				request.PageSize = 4
				if offset == 2 {
					request.PageSize = 5
				}
				request.Query = storetest.SnapshotTestQuery(t, `{"filters":{"flags":[""]},"sort":{"field":"capture_time","direction":"`+direction+`"}}`)
				first := storetest.MustBrowse(t, s, request, nil)
				require.NotNil(t, first.Next)
				unchanged := storetest.MustBrowse(t, s, request, first.Next)
				if offset < 2 {
					require.Contains(t, rowIDs(unchanged.Items), other)
				} else {
					require.Len(t, unchanged.Items, 1)
				}
				storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: []string{joined}}), Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("")}})
				_, err := s.ListPhotoAssets(t.Context(), request, first.Next)
				require.ErrorIs(t, err, corestore.ErrInvalidPhotoCursor)
				pages, stacks := stackPages(t, s, request)
				require.Contains(t, stacks, ids)
				require.ElementsMatch(t, expected, slices.Concat(pages...))
			})
		}
	}
}

func TestPhotoStackPagesCapConnectedRuns(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ids := storetest.BurstPhotos(t, s, 501)
	require.Empty(t, stackIndexes(t, s, ids))
	for _, direction := range []string{"asc", "desc"} {
		page := storetest.MustBrowse(t, s, captureRequest(t, direction), nil)
		require.Len(t, page.Items, 1, "a 501-frame run stays as individual photos")
		require.Empty(t, page.Stacks)
	}
	// Continuing inside the oversized run keeps every row individual.
	request := captureRequest(t, "asc")
	request.PageSize = 250
	var cursor *photostore.PhotoBrowsePosition
	var listed []string
	for {
		page := storetest.MustBrowse(t, s, request, cursor)
		require.Empty(t, page.Stacks)
		listed = append(listed, rowIDs(page.Items)...)
		if cursor = page.Next; cursor == nil {
			break
		}
	}
	require.Equal(t, ids, listed)
	trashed := storetest.MustAsset(t, s, ids[500])
	mustTrashAsset(t, s, trashed.ID, trashed.Revision)
	for _, direction := range []string{"asc", "desc"} {
		items, stacks := stackPages(t, s, captureRequest(t, direction))
		require.Len(t, items, 1)
		require.Len(t, items[0], 500)
		require.Len(t, stacks, 1)
	}
	receipt := mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids[:500], Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids[:500], Limit: photostore.MaxPhotoStackTargets}), CurrentID: ids[0], Decision: "all"})
	require.Len(t, receipt.After, 500)
}

func TestPhotoStackFileLimit(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image")})
	ids := storetest.BurstPhotos(t, s, 334)
	for i, id := range ids {
		asset := storetest.MustAsset(t, s, id)
		for j := range 2 {
			node := storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("companion-%d-%d.cr2", i, j), storetest.BrowseHash(fmt.Sprintf("companion-%d-%d", i, j)), 4, "application/octet-stream")
			asset = storetest.MustAttach(t, s, id, asset.Revision, node.ID, photostore.PhotoRoleRAW, nil)
		}
	}
	indexes := make([]int, 334)
	for i := range indexes {
		indexes[i] = i
	}
	require.Equal(t, [][]int{indexes}, stackIndexes(t, s, ids))
	attach := func(n int) {
		t.Helper()
		asset := storetest.MustAsset(t, s, ids[n%len(ids)])
		node := storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("extra-%d.cr2", n), storetest.BrowseHash(fmt.Sprintf("extra-%d", n)), 4, "application/octet-stream")
		storetest.MustAttach(t, s, asset.ID, asset.Revision, node.ID, photostore.PhotoRoleRAW, nil)
	}
	// Reach the stack's exact bound of 2,000 files through the same import API.
	for n := 1002; n < 2000; n++ {
		attach(n)
	}
	targets := storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets})
	require.Len(t, targets, 2000)
	require.Equal(t, [][]int{indexes}, stackIndexes(t, s, ids))
	attach(2000)
	groups, _, _, incomplete, err := s.PhotoStackGroups(t.Context(), ids, false, "")
	require.NoError(t, err)
	require.False(t, incomplete)
	require.Empty(t, groups)
	_, err = s.PreparePhotoAuthored(t.Context(), photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets})
	require.ErrorIs(t, err, photostore.ErrPhotoStackFileLimit)
}

func TestPhotoStackReturnOwnership(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"replace", "rating", "selected", "membership", "undo", "undo undo", "restore", "pair", "selected barrier", "clear", "repick", "manual undo", "manual undo undo", "manual backup"} {
		t.Run(scenario, func(t *testing.T) {
			s := storetest.New(t)
			ids := storetest.BurstPhotos(t, s, 3)
			if scenario == "pair" {
				asset := storetest.MustAsset(t, s, ids[0])
				raw := storetest.MustFile(t, s, s.RootID(), "frame-0000.cr2", storetest.FakeHash("d4"), 4, "application/octet-stream")
				storetest.MustAttach(t, s, asset.ID, asset.Revision, raw.ID, photostore.PhotoRoleRAW, nil)
				mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image")})
			}
			decide := func(decision, id string) photostore.PhotoAuthoredReceipt {
				receipt := mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), Decision: decision, CurrentID: id, SelectedIDs: ids[:1]})
				return receipt
			}
			checkFlags := func(want []string) {
				flags := make([]string, len(ids))
				for i, id := range ids {
					asset := storetest.MustAsset(t, s, id)
					flags[i] = asset.Files[0].Flag
				}
				require.Equal(t, want, flags)
			}
			decide("current", ids[0])
			wantFirst := "reject"
			finalCurrent := ids[1]
			switch scenario {
			case "rating":
				storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids[:1]}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}})
			case "selected":
				decide("current", ids[1])
				decide("selected", ids[0])
				wantFirst = "pick"
			case "membership":
				ids = ids[:2]
			case "undo", "undo undo", "restore":
				second := decide("current", ids[1])
				undo := mustUndoAuthored(t, s, second.ReceiptID)
				if scenario == "undo" || scenario == "undo undo" {
					mustUndoAuthored(t, s, undo.ReceiptID)
				}
				if scenario == "undo" {
					finalCurrent = ids[2]
				}
				if scenario == "restore" {
					var backup bytes.Buffer
					require.NoError(t, s.ExportMetadata(t.Context(), &backup))
					s = storetest.New(t)
					require.NoError(t, s.ImportMetadata(t.Context(), &backup))
				}
			case "selected barrier":
				stale := storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids})
				barrier := decide("selected", ids[0])
				require.NotEmpty(t, barrier.ReceiptID)
				for i, snapshot := range barrier.After {
					require.Equal(t, barrier.Before[i].Values.Flag, snapshot.Values.Flag)
				}
				_, err := s.DecidePhotoStack(t.Context(), photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: stale, Decision: "current", CurrentID: ids[1]})
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
				var backup bytes.Buffer
				require.NoError(t, s.ExportMetadata(t.Context(), &backup))
				s = storetest.New(t)
				require.NoError(t, s.ImportMetadata(t.Context(), &backup))
				wantFirst = "pick"
			case "clear", "repick", "manual undo", "manual undo undo", "manual backup":
				if scenario == "repick" || scenario == "manual undo undo" || scenario == "manual backup" {
					wantFirst = "pick"
				}
				flags := []string{"pick"}
				if scenario == "clear" || scenario == "repick" {
					flags = []string{""}
					if scenario == "repick" {
						flags = append(flags, "pick")
					}
				}
				var receipt photostore.PhotoAuthoredReceipt
				for _, flag := range flags {
					receipt = storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids[:1]}), Patch: vaultrecord.PhotoAuthoredPatch{Flag: new(flag)}})
				}
				require.NotEmpty(t, receipt.ReceiptID)
				switch scenario {
				case "clear", "repick":
					last := decide("current", ids[1])
					if scenario == "clear" {
						wantFirst = ""
						last = decide("current", ids[2])
						checkFlags([]string{wantFirst, "reject", "pick"})
					} else {
						checkFlags([]string{"pick", "pick", "reject"})
					}
					mustUndoAuthored(t, s, last.ReceiptID)
					if scenario == "clear" {
						checkFlags([]string{wantFirst, "pick", "reject"})
					} else {
						checkFlags([]string{"pick", "reject", "reject"})
					}
				case "manual backup":
					decide("current", ids[1])
					checkFlags([]string{"pick", "pick", "reject"})
				case "manual undo", "manual undo undo":
					undo := mustUndoAuthored(t, s, receipt.ReceiptID)
					if scenario == "manual undo undo" {
						mustUndoAuthored(t, s, undo.ReceiptID)
					} else {
						wantFirst = "reject"
					}
				}
				var backup bytes.Buffer
				require.NoError(t, s.ExportMetadata(t.Context(), &backup))
				s = storetest.New(t)
				require.NoError(t, s.ImportMetadata(t.Context(), &backup))
				finalCurrent = ids[2]
			}
			decide("current", finalCurrent)
			check := make([]string, len(ids))
			for i, id := range ids {
				switch id {
				case ids[0]:
					check[i] = wantFirst
				case finalCurrent:
					check[i] = "pick"
				default:
					check[i] = "reject"
				}
			}
			checkFlags(check)
			prepared := storetest.MustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: ids})
			if scenario == "rating" {
				for _, file := range prepared.Targets {
					if file.AssetID == ids[0] {
						require.Equal(t, 4, file.Values.Rating)
					}
				}
			}
			require.NoError(t, photostore.ValidatePhotoMetadataState(t.Context(), s.DB, vaultrecord.CurrentStorageSchemaVersion, false))
		})
	}
	t.Run("receipt order across clock ticks", func(t *testing.T) {
		t.Parallel()
		for _, advance := range []bool{false, true} {
			for _, restore := range []bool{false, true} {
				t.Run(fmt.Sprintf("advance=%t/restore=%t", advance, restore), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						s := storetest.New(t)
						ids := storetest.BurstPhotos(t, s, 3)
						decide := func(decision, id string) photostore.PhotoAuthoredReceipt {
							r := mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids}), Decision: decision, CurrentID: id})
							return r
						}
						first := decide("current", ids[0])
						if advance {
							time.Sleep(time.Second)
						}
						second := decide("all", ids[0])
						// Give the earlier receipt the larger UUID, a valid outcome of random allocation.
						for i, receipt := range []photostore.PhotoAuthoredReceipt{first, second} {
							id := []string{"ffffffff-ffff-4fff-bfff-ffffffffffff", "00000000-0000-4000-8000-000000000001"}[i]
							storetest.MustExec(t, s.DB, `UPDATE photo_change_receipts SET receipt_id=?,after_json=replace(after_json,?,?) WHERE receipt_id=?`, id, receipt.ReceiptID, id, receipt.ReceiptID)
						}
						if restore {
							var backup bytes.Buffer
							require.NoError(t, s.ExportMetadata(t.Context(), &backup))
							s = storetest.New(t)
							require.NoError(t, s.ImportMetadata(t.Context(), &backup))
						}
						decide("current", ids[1])
						asset := storetest.MustAsset(t, s, ids[0])
						require.Equal(t, "pick", asset.Files[0].Flag)
					})
				})
			}
		}
	})
	t.Run("gap merge keeps a manual pick", func(t *testing.T) {
		t.Parallel()
		s := storetest.New(t)
		run := storetest.MustIngestRun(t, s, "cli", "synthetic neighboring bursts")
		var ids []string
		for i, second := range []int{0, 1, 4, 5} {
			ids = append(ids, storetest.StackPhoto(t, s, run, fmt.Sprintf("/shots/frame-%d.jpg", i), fmt.Sprintf("2024-06-10T12:00:0%dZ", second), document.SourceMetadataPrecisionSecond))
		}
		decide := func(members []string, gap int, current string) {
			mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: gap, AssetIDs: members, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: members}), Decision: "current", CurrentID: current})
		}
		decide(ids[:2], 2, ids[0])
		decide(ids[2:], 2, ids[2])
		storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids[:1]}), Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("pick")}})
		mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(3)})
		require.Equal(t, [][]int{{0, 1, 2, 3}}, stackIndexes(t, s, ids))
		decide(ids, 3, ids[1])
		flags := make([]string, len(ids))
		for i, id := range ids {
			asset := storetest.MustAsset(t, s, id)
			flags[i] = asset.Files[0].Flag
		}
		require.Equal(t, []string{"pick", "pick", "reject", "reject"}, flags)
	})
}

func checkPhotoStackDecisionAfterSidecarPublication(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	ids := storetest.BurstPhotos(t, s, 2)
	storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: ids[:1]}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(3)}})
	request := photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: ids}), Decision: "current", CurrentID: ids[0]}
	original := request.Targets[0]
	work, run, err := s.ClassifyPhotoXMP(ctx, original.FileID)
	require.NoError(t, err)
	require.True(t, run)
	plan, _ := photostore.PlanPhotoXMP(work, work.Steps(), "")
	plan.Packet = vaultrecord.PhotoXMPPacket{Rating: 3, Present: vaultrecord.PhotoConfirmedRating, Keywords: []string{}}
	plan.Write = true
	_, err = s.PublishPhotoXMP(ctx, plan, storetest.FakeHash("f6"), 8, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 8, Created: true})
	require.NoError(t, err)
	updated := storetest.MustAsset(t, s, original.AssetID)
	require.Greater(t, updated.Revision, original.AssetRevision)
	require.Len(t, updated.Files, 2)
	receipt := mustDecideStack(t, s, request)
	require.NotEmpty(t, receipt.ReceiptID)
	for i, id := range ids {
		asset := storetest.MustAsset(t, s, id)
		require.Equal(t, []string{"pick", "reject"}[i], storetest.FileByRole(asset.Files, photostore.PhotoRoleImage).Flag)
	}
}

func TestPhotoStackDecisionsAndUndo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		decision string
		seed     string
		want     []string
	}{
		{"current", "pick", []string{"pick", "pick", "reject"}},
		{"all", "reject", []string{"pick", "pick", "pick"}},
		{"selected", "pick", []string{"pick", "reject", "pick"}},
	} {
		t.Run(tc.decision, func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			ids := storetest.BurstPhotos(t, s, 3)
			storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids[:1], Limit: photostore.MaxPhotoStackTargets}), Patch: vaultrecord.PhotoAuthoredPatch{Flag: new(tc.seed)}})
			request := photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), Decision: tc.decision, CurrentID: ids[1], SelectedIDs: []string{ids[2]}}
			receipt := mustDecideStack(t, s, request)
			require.NotEmpty(t, receipt.ReceiptID)
			require.Empty(t, receipt.Representatives)
			var receipts int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM photo_change_receipts WHERE operation='authored'`).Scan(&receipts))
			require.Equal(t, 2, receipts)
			flags := func() []string {
				page := storetest.MustBrowse(t, s, captureRequest(t, "asc"), nil)
				result := make([]string, len(page.Items))
				for i, row := range page.Items {
					result[i] = row.Flag
				}
				return result
			}
			require.Equal(t, tc.want, flags())
			request.Targets = storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets})
			noop := mustDecideStack(t, s, request)
			require.Empty(t, noop.ReceiptID)
			mustUndoAuthored(t, s, receipt.ReceiptID)
			require.Equal(t, []string{tc.seed, "", ""}, flags())
			require.NoError(t, photostore.ValidatePhotoMetadataState(t.Context(), s.DB, vaultrecord.CurrentStorageSchemaVersion, false))
		})
	}
}

func checkPhotoStackRejectsStaleMembershipAndTargetsWithoutWrites(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ids := storetest.BurstPhotos(t, s, 3)
	targets := storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets})
	request := photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids[:2], Targets: targets, Decision: "current", CurrentID: ids[0]}
	_, err := s.DecidePhotoStack(t.Context(), request)
	require.ErrorIs(t, err, photostore.ErrStalePhotoStack)
	request.AssetIDs = ids
	for _, tc := range []struct {
		name   string
		change func(*photostore.PhotoStackDecision)
		detail string
	}{
		{"empty selection", func(r *photostore.PhotoStackDecision) { r.SelectedIDs = nil }, "selected_ids must contain at least one ID"},
		{"foreign selection", func(r *photostore.PhotoStackDecision) {
			r.SelectedIDs = []string{"00000000-0000-4000-8000-000000000009"}
		}, "selected_ids must belong to asset_ids"},
		{"foreign current", func(r *photostore.PhotoStackDecision) { r.CurrentID = "00000000-0000-4000-8000-000000000009" }, "current_id must belong to asset_ids"},
		{"duplicate targets", func(r *photostore.PhotoStackDecision) { r.Targets[1] = r.Targets[0] }, "targets must contain unique file_id values"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: slices.Clone(targets), Decision: "selected", CurrentID: ids[0], SelectedIDs: ids[:1]}
			tc.change(&invalid)
			_, err := s.DecidePhotoStack(t.Context(), invalid)
			require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
			require.ErrorContains(t, err, tc.detail)
		})
	}
	request.Decision = "current"
	request.Targets = targets[:2]
	_, err = s.DecidePhotoStack(t.Context(), request)
	require.ErrorIs(t, err, photostore.ErrStalePhotoStack)
	request.Targets = targets
	request.Decision = "all"
	for _, stale := range []func(*photostore.PhotoAuthoredEditTarget){
		func(target *photostore.PhotoAuthoredEditTarget) { target.NodeRevision++ },
		func(target *photostore.PhotoAuthoredEditTarget) { target.AssetRevision++ },
		func(target *photostore.PhotoAuthoredEditTarget) {
			target.ContentVersionID = "00000000-0000-4000-8000-000000000001"
		},
	} {
		request.Targets = slices.Clone(targets)
		stale(&request.Targets[2])
		_, err = s.DecidePhotoStack(t.Context(), request)
		require.ErrorIs(t, err, corestore.ErrStaleRevision)
	}
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM photo_change_receipts`).Scan(&count))
	require.Zero(t, count)
	// A concurrent reject changes the revision the photographer saw, so Keep selected cannot overwrite it.
	storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: targets[1:2], Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("reject")}})
	staleTargets := storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets})
	staleTargets[1].Revision = targets[1].Revision
	_, err = s.DecidePhotoStack(t.Context(), photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: staleTargets, Decision: "selected", CurrentID: ids[1], SelectedIDs: ids[1:2]})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	kept := storetest.MustAsset(t, s, ids[1])
	require.Equal(t, "reject", kept.Files[0].Flag)
	// A wider gap leaves membership intact, so only the observed-gap precondition refuses it.
	request = photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), CurrentID: ids[0], Decision: "all"}
	mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(5)})
	_, err = s.DecidePhotoStack(t.Context(), request)
	require.ErrorIs(t, err, photostore.ErrStalePhotoStack)
	for i, id := range ids {
		asset := storetest.MustAsset(t, s, id)
		require.Equal(t, []string{"", "reject", ""}[i], asset.Files[0].Flag)
	}
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM photo_change_receipts WHERE operation='authored'`).Scan(&count))
	require.Equal(t, 1, count)
}

func checkPhotoStackAutomaticDecisionsPreserveCompanionFlags(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, decision := range []string{"current", "selected"} {
		t.Run(decision, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ids := storetest.BurstPhotos(t, s, 2)
			first := storetest.MustAsset(t, s, ids[0])
			raw := storetest.MustFile(t, s, s.RootID(), "frame-0000.cr2", storetest.FakeHash("d4"), 4, "application/octet-stream")
			pair := storetest.MustAttach(t, s, first.ID, first.Revision, raw.ID, photostore.PhotoRoleRAW, nil)
			rawFile := pair.Files[slices.IndexFunc(pair.Files, func(file photostore.PhotoFile) bool { return file.Role == photostore.PhotoRoleRAW })]
			mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image")})
			rawFlag := "pick"
			mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: rawFile.ID, Revision: rawFile.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new(rawFlag)}}})
			mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), Decision: decision, CurrentID: ids[1], SelectedIDs: ids[1:]})
			kept := mustPhotoFile(t, s, rawFile.ID)
			require.Equal(t, rawFlag, kept.Flag)
			require.Equal(t, int64(2), kept.Revision)
		})
	}
}

func TestPhotoStackRepresentativeFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		frames []photostore.PhotoStackFrame
		want   string
	}{
		{"multiple picks", []photostore.PhotoStackFrame{{AssetID: "a", Rejected: true}, {AssetID: "b", Picked: true}, {AssetID: "c", Picked: true}}, "b"},
		{"explicit choice rejected", []photostore.PhotoStackFrame{{AssetID: "a", Rank: 2, Rejected: true}, {AssetID: "b", Picked: true}}, "b"},
		{"earlier explicit choice", []photostore.PhotoStackFrame{{AssetID: "a", Rank: 1}, {AssetID: "b", Rank: 2, Rejected: true}, {AssetID: "c", Picked: true}}, "a"},
		{"first non-rejected", []photostore.PhotoStackFrame{{AssetID: "a", Rejected: true}, {AssetID: "b"}}, "b"},
		{"all rejected with choice", []photostore.PhotoStackFrame{{AssetID: "a", Rank: 1, Rejected: true}, {AssetID: "b", Rank: 2, Rejected: true}}, "b"},
		{"all rejected without choice", []photostore.PhotoStackFrame{{AssetID: "a", Rejected: true}, {AssetID: "b", Rejected: true}}, "a"},
		{"choice restored after un-reject", []photostore.PhotoStackFrame{{AssetID: "a", Rank: 2}, {AssetID: "b", Picked: true}}, "a"},
		{"picked companion keeps choice eligible", []photostore.PhotoStackFrame{{AssetID: "a", Rank: 2, Picked: true, Rejected: true}, {AssetID: "b", Picked: true}}, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, photostore.NewPhotoStack(tc.frames).RepresentativeID)
		})
	}
}

func TestPhotoStackRejectedRepresentativeEligibility(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ids := storetest.BurstPhotos(t, s, 2)
	reject := func(ids []string) {
		storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("reject")}})
	}
	choose := func() (photostore.PhotoAuthoredReceipt, error) {
		return s.DecidePhotoStack(t.Context(), photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), Decision: "representative", CurrentID: ids[1]})
	}
	reject(ids[1:])
	before := metadataExport(t, s)
	_, err := choose()
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	require.Equal(t, before, metadataExport(t, s), "a refused choice must leave metadata unchanged")
	reject(ids[:1])
	receipt, err := choose()
	require.NoError(t, err)
	require.Len(t, receipt.Representatives, 1)
	page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Stacks: true, Query: captureRequest(t, "asc").Query}, nil)
	require.Equal(t, ids[1], page.Stacks[0].RepresentativeID)
	for _, row := range page.Items {
		require.Equal(t, "reject", row.Flag)
	}
}

func TestPhotoStackRepresentativePreservesFlagsAcrossUndoAndRestore(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ids := storetest.BurstPhotos(t, s, 4)
	// Two picks use the first picked frame until someone chooses.
	storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids[1:3], Limit: photostore.MaxPhotoStackTargets}), Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("pick")}})
	storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids[3:], Limit: photostore.MaxPhotoStackTargets}), Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("reject")}})
	representative := func(s *store.Store) (string, []string) {
		page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Stacks: true, Query: captureRequest(t, "asc").Query}, nil)
		require.Len(t, page.Stacks, 1)
		flags := make([]string, len(page.Items))
		for i, row := range page.Items {
			flags[i] = row.Flag
		}
		return page.Stacks[0].RepresentativeID, flags
	}
	_, flags := representative(s)
	choose := func(s *store.Store, id string) photostore.PhotoAuthoredReceipt {
		receipt := mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), Decision: "representative", CurrentID: id})
		return receipt
	}
	receipt := choose(s, ids[0])
	require.Empty(t, receipt.After)
	require.Len(t, receipt.Representatives, 1)
	require.Equal(t, int64(1), *receipt.Representatives[0].After)
	require.Equal(t, int64(1), receipt.Representatives[0].BeforeRevision)
	chosen, after := representative(s)
	require.Equal(t, ids[0], chosen)
	require.Equal(t, flags, after)
	require.Equal(t, []string{"", "pick", "pick", "reject"}, after)
	rechosen := choose(s, ids[0])
	require.NotEmpty(t, rechosen.ReceiptID)
	require.Equal(t, int64(2), *rechosen.Representatives[0].After)
	receipt = rechosen
	later := choose(s, ids[1])
	require.Equal(t, int64(3), *later.Representatives[0].After)
	chosen, _ = representative(s)
	require.Equal(t, ids[1], chosen)
	// Undo restores the earlier choice only while the asset keeps the receipt's revision.
	undo := mustUndoAuthored(t, s, later.ReceiptID)
	require.Len(t, undo.Representatives, 1)
	chosen, _ = representative(s)
	require.Equal(t, ids[0], chosen)
	mustUndoAuthored(t, s, receipt.ReceiptID)
	chosen, _ = representative(s)
	require.Equal(t, ids[0], chosen)
	latest := choose(s, ids[2])
	require.Equal(t, int64(4), *latest.Representatives[0].After)
	mustUndoAuthored(t, s, undo.ReceiptID)
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	require.Contains(t, exported.String(), `"representative_sequence":4`)
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported.Bytes())))
	chosen, after = representative(restored)
	require.Equal(t, ids[2], chosen)
	require.Equal(t, flags, after)
	// The greatest issued rank remains in receipts after its choice is undone.
	mustUndoAuthored(t, restored, latest.ReceiptID)
	exported.Reset()
	require.NoError(t, restored.ExportMetadata(t.Context(), &exported))
	restoredAgain := storetest.New(t)
	require.NoError(t, restoredAgain.ImportMetadata(t.Context(), bytes.NewReader(exported.Bytes())))
	next := choose(restoredAgain, ids[0])
	require.Equal(t, int64(5), *next.Representatives[0].After)
	stale := choose(restoredAgain, ids[2])
	mustExclude(t, restoredAgain, ids[2], stale.Representatives[0].AfterRevision)
	_, err := restoredAgain.UndoPhotoAuthored(t.Context(), stale.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}

func TestPhotoStackLatestChoiceWinsWhenGapMergesStacks(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "cli", "synthetic bursts")
	var ids []string
	for i, offset := range []int{0, 1, 4, 5} {
		ids = append(ids, storetest.StackPhoto(t, s, run, fmt.Sprintf("/A/frame-%d.jpg", i), fmt.Sprintf("2024-06-10T12:00:0%dZ", offset), document.SourceMetadataPrecisionSecond))
	}
	for _, choice := range []struct{ members []string }{{ids[:2]}, {ids[2:]}} {
		mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: choice.members, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: choice.members, Limit: photostore.MaxPhotoStackTargets}), Decision: "representative", CurrentID: choice.members[1]})
	}
	mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(3)})
	page := storetest.MustBrowse(t, s, captureRequest(t, "asc"), nil)
	require.Equal(t, ids, page.Stacks[0].AssetIDs)
	require.Equal(t, ids[3], page.Stacks[0].RepresentativeID)
}

func TestPhotoSettingsUpdates(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	unchanged := mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(2)})
	require.Equal(t, int64(1), unchanged.Revision)
	for _, invalid := range []photostore.PhotoSettingsUpdate{
		{Preference: new("image"), BurstGapSeconds: new(31)},
		{Preference: new("jpeg"), BurstGapSeconds: new(5)},
		{ResetPreference: true, Preference: new("image")},
		{BurstGapSeconds: new(0)},
		{BackupIntervalSeconds: new(int64(9223372037))},
	} {
		_, err := s.SetPhotoSettings(t.Context(), 1, invalid)
		require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	}
	both := mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image"), BurstGapSeconds: new(30)})
	require.Equal(t, photostore.PhotoSettings{BurstGapSeconds: 30, Preference: new("image"), Revision: 2, UpdatedAt: both.UpdatedAt}, both)
	gap := mustSetPhotoSettings(t, s, 2, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(4)})
	require.Equal(t, new("image"), gap.Preference)
	var receipts int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM photo_change_receipts WHERE operation='settings'`).Scan(&receipts))
	require.Equal(t, 2, receipts)
	reset := mustSetPhotoSettings(t, s, gap.Revision, photostore.PhotoSettingsUpdate{ResetPreference: true, BurstGapSeconds: new(5)})
	require.Nil(t, reset.Preference)
	require.Equal(t, 5, reset.BurstGapSeconds)
}

func TestPhotoSettingsBackupCompatibility(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.BurstPhotos(t, s, 1)
	mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image"), BurstGapSeconds: new(4), BackupIntervalSeconds: new(int64(3600)), BackupKeepLast: new(5), HiddenUnlockLifetimeSeconds: new(int64(900))})
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	require.Contains(t, exported.String(), `"burst_gap_seconds":4`)
	require.Contains(t, exported.String(), `,"representative_sequence":null`)
	restoredOverrides := storetest.New(t)
	require.NoError(t, restoredOverrides.ImportMetadata(t.Context(), strings.NewReader(exported.String())))
	overrides, err := restoredOverrides.PhotoSettings(t.Context())
	require.NoError(t, err)
	require.Equal(t, new(int64(3600)), overrides.BackupIntervalSeconds)
	require.Equal(t, new(5), overrides.BackupKeepLast)
	require.Equal(t, new(int64(900)), overrides.HiddenUnlockLifetimeSeconds)
	largest := storetest.New(t)
	require.NoError(t, largest.ImportMetadata(t.Context(), strings.NewReader(strings.ReplaceAll(exported.String(), `"backup_interval_seconds":3600`, `"backup_interval_seconds":9223372036`))))
	largestSettings, err := largest.PhotoSettings(t.Context())
	require.NoError(t, err)
	require.Equal(t, new(int64(9223372036)), largestSettings.BackupIntervalSeconds)
	for _, bad := range []string{
		strings.ReplaceAll(exported.String(), `"backup_interval_seconds":3600`, `"backup_interval_seconds":-1`),
		strings.ReplaceAll(exported.String(), `"backup_keep_last":5`, `"backup_keep_last":0`),
		strings.ReplaceAll(exported.String(), `"hidden_unlock_lifetime_seconds":900`, `"hidden_unlock_lifetime_seconds":86401`),
	} {
		require.ErrorContains(t, storetest.New(t).ImportMetadata(t.Context(), strings.NewReader(bad)), "invalid photo settings metadata")
	}
	missingSequence := strings.ReplaceAll(exported.String(), `,"representative_sequence":null`, "")
	require.NotContains(t, missingSequence, `"representative_sequence"`)
	require.ErrorContains(t, storetest.New(t).ImportMetadata(t.Context(), strings.NewReader(missingSequence)), "representative_sequence")
	legacySettings := strings.ReplaceAll(exported.String(), `,"burst_gap_seconds":4`, "")
	v1 := strings.ReplaceAll(strings.ReplaceAll(legacySettings, `,"representative_sequence":null`, ""), `"version":2`, `"version":1`)
	v1 = strings.ReplaceAll(v1, `"flag_owner":"",`, "")
	v1 = strings.NewReplacer(`"backup_interval_seconds":3600,`, "", `"backup_keep_last":5,`, "", `"hidden_unlock_lifetime_seconds":900,`, "").Replace(v1)
	require.Contains(t, strings.SplitN(v1, "\n", 2)[0], `"version":1`)
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), strings.NewReader(v1)))
	var sequence int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT representative_sequence FROM photo_library_settings`).Scan(&sequence))
	require.Zero(t, sequence)
	settings, err := restored.PhotoSettings(t.Context())
	require.NoError(t, err)
	require.Equal(t, new("image"), settings.Preference)
	require.Equal(t, 2, settings.BurstGapSeconds)
	require.Nil(t, settings.BackupIntervalSeconds)
	require.Nil(t, settings.BackupKeepLast)
	require.Nil(t, settings.HiddenUnlockLifetimeSeconds)
	for _, sequence := range []struct {
		name string
		wire string
		want *int64
	}{
		{name: "null", wire: "null"},
		{name: "issued", wire: "7", want: new(int64(7))},
	} {
		t.Run("v2/"+sequence.name, func(t *testing.T) {
			stream := strings.ReplaceAll(legacySettings, `"representative_sequence":null`, `"representative_sequence":`+sequence.wire)
			restored := storetest.New(t)
			require.NoError(t, restored.ImportMetadata(t.Context(), strings.NewReader(stream)))
			var actual *int64
			require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT representative_sequence FROM photo_library_settings`).Scan(&actual))
			require.Equal(t, sequence.want, actual)
			settings, err := restored.PhotoSettings(t.Context())
			require.NoError(t, err)
			require.Equal(t, new("image"), settings.Preference)
			require.Equal(t, 2, settings.BurstGapSeconds)
		})
	}
}

func TestPhotoStackHiddenScopeAndUndo(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ids := storetest.BurstPhotos(t, s, 2)
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	for _, id := range ids {
		asset, err := s.PhotoAssetByID(ctx, id)
		require.NoError(t, err)
		_, err = s.SetPhotoAssetHidden(ctx, id, asset.Revision, true)
		require.NoError(t, err)
	}
	unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	prepared, err := s.PreparePhotoAuthored(unlocked, photostore.PhotoSetSelection{AssetIDs: ids, Hidden: true})
	require.NoError(t, err)
	request := photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, CurrentID: ids[0], Decision: "representative", Hidden: true}
	for _, target := range prepared.Targets {
		request.Targets = append(request.Targets, photostore.PhotoAuthoredEditTarget{PhotoAuthoredTargetRevision: target.PhotoAuthoredTargetRevision})
	}
	_, err = s.DecidePhotoStack(ctx, request)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	ctx = unlocked
	request.Hidden = false
	_, err = s.DecidePhotoStack(ctx, request)
	require.ErrorIs(t, err, photostore.ErrStalePhotoStack)
	request.Hidden = true
	receipt, err := s.DecidePhotoStack(ctx, request)
	require.NoError(t, err)
	_, err = s.UndoPhotoAuthored(t.Context(), receipt.ReceiptID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, err = s.UndoPhotoAuthored(ctx, receipt.ReceiptID)
	require.NoError(t, err)
	page, err := s.ListPhotoAssets(ctx, photostore.PhotoBrowseRequest{Hidden: true, Stacks: true, Query: captureRequest(t, "asc").Query}, nil)
	require.NoError(t, err)
	require.Equal(t, ids, page.Stacks[0].AssetIDs)
}

func TestPhotoRepresentativeImportRejectsInconsistentBackup(t *testing.T) {
	t.Parallel()
	for _, receiptOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("receipt-only=%t", receiptOnly), func(t *testing.T) {
			s := storetest.New(t)
			ids := storetest.BurstPhotos(t, s, 2)
			// A retained high-water mark can outlive all current choices.
			receipt := mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), CurrentID: ids[1], Decision: "representative"})
			require.Equal(t, int64(1), *receipt.Representatives[0].After)
			if receiptOnly {
				mustUndoAuthored(t, s, receipt.ReceiptID)
				var choices int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_assets WHERE representative_rank IS NOT NULL`).Scan(&choices))
				require.Zero(t, choices)
			}
			var backup bytes.Buffer
			require.NoError(t, s.ExportMetadata(t.Context(), &backup))
			require.Contains(t, backup.String(), `"representative_sequence":1}`)
			for _, sequence := range []string{"0", "null"} {
				corrupt := bytes.ReplaceAll(backup.Bytes(), []byte(`"representative_sequence":1}`), []byte(`"representative_sequence":`+sequence+`}`))
				restored := storetest.New(t)
				require.ErrorContains(t, restored.ImportMetadata(t.Context(), bytes.NewReader(corrupt)), "photo representative sequence is below retained ranks")
			}
			// Receipts hold the asset ID escaped inside their JSON; asset rows hold it plain.
			corrupt := bytes.ReplaceAll(backup.Bytes(), []byte(`\"asset_id\":\"`+ids[1]+`\"`), []byte(`\"asset_id\":\"00000000-0000-4000-8000-000000000001\"`))
			require.NotEqual(t, backup.Bytes(), corrupt)
			require.ErrorContains(t, storetest.New(t).ImportMetadata(t.Context(), bytes.NewReader(corrupt)), "representative receipts reference missing photo assets")
		})
	}
}

func checkPhotoRepresentativeDecisionKeepsDefaultSettings(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ids := storetest.BurstPhotos(t, s, 2)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_library_settings`).Scan(&count))
	require.Zero(t, count)
	mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), CurrentID: ids[0], Decision: "representative"})
	settings, err := s.PhotoSettings(t.Context())
	require.NoError(t, err)
	require.Empty(t, settings.UpdatedAt)
	require.Equal(t, int64(1), settings.Revision)
}

func TestPhotoStackIncompleteMetadataScope(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ids := storetest.BurstPhotos(t, s, 3)
	fingerprint := storetest.BrowseHash("current-extractor")
	request := captureRequest(t, "asc")
	request.PageSize = 10
	request.SourceMetadataFingerprint = fingerprint
	publish := func(id string) {
		t.Helper()
		asset := storetest.MustAsset(t, s, id)
		node := storetest.MustNode(t, s, asset.Files[0].NodeID)
		generation, _, err := s.ActiveSourceMetadata(t.Context(), node.BlobHash)
		require.NoError(t, err)
		storetest.MustPublishMetadata(t, s, node.BlobHash, fingerprint, generation.CanonicalJSON)
	}
	publish(ids[0])
	publish(ids[1])
	page := storetest.MustBrowse(t, s, request, nil)
	require.True(t, page.GroupingIncomplete)
	require.Len(t, page.Items, 3)
	require.Len(t, page.Stacks, 1)
	groups, _, _, incomplete, err := s.PhotoStackGroups(t.Context(), ids, false, fingerprint)
	require.NoError(t, err)
	require.True(t, incomplete)
	require.Equal(t, [][]string{ids}, groups)
	groups, _, _, incomplete, err = s.PhotoStackGroups(t.Context(), ids[:2], false, fingerprint)
	require.NoError(t, err)
	require.False(t, incomplete)
	require.Len(t, groups, 1)
	request.AssetIDs = ids[:2]
	page = storetest.MustBrowse(t, s, request, nil)
	require.False(t, page.GroupingIncomplete)
	require.Len(t, page.Stacks, 1)
	request.AssetIDs = nil
	publish(ids[2])
	page = storetest.MustBrowse(t, s, request, nil)
	require.False(t, page.GroupingIncomplete)
	require.Len(t, page.Stacks, 1)
}

// After an extractor upgrade every stored generation is stale. A burst from
// one body still stacks, and browsing, Cull grouping, and decisions agree.
func TestPhotoStackAfterExtractorUpgrade(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "cli", "synthetic upgraded library")
	var ids []string
	for i := range 4 {
		stamp := time.Date(2024, 6, 10, 12, 0, i, 0, time.UTC).Format(time.RFC3339)
		ids = append(ids, storetest.StackPhoto(t, s, run, fmt.Sprintf("/shots/frame-%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond,
			storetest.PhotoMetadataField("image.exif.body_serial_number", "image.exif", "BodySerialNumber", storetest.PhotoString("body-a"))))
	}
	fingerprint := storetest.BrowseHash("upgraded-extractor")
	groups, _, _, incomplete, err := s.PhotoStackGroups(t.Context(), ids, false, fingerprint)
	require.NoError(t, err)
	require.True(t, incomplete)
	require.Equal(t, [][]string{ids}, groups)
	for _, request := range []photostore.PhotoBrowseRequest{
		captureRequest(t, "asc"),
		{Stacks: true, PageSize: 10, Query: storetest.SnapshotTestQuery(t, `{"text":"frame","sort":{"field":"relevance","direction":"asc"}}`)},
	} {
		request.SourceMetadataFingerprint = fingerprint
		var found [][]string
		var cursor *photostore.PhotoBrowsePosition
		for {
			page := storetest.MustBrowse(t, s, request, cursor)
			for _, stack := range page.Stacks {
				found = append(found, stack.AssetIDs)
			}
			if cursor = page.Next; cursor == nil {
				break
			}
		}
		require.Equal(t, [][]string{ids}, found)
	}
	mustDecideStack(t, s, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), CurrentID: ids[1], Decision: "representative", SourceMetadataFingerprint: fingerprint})
}

// Until backfill reads the serials, frames from two bodies of one model look
// like one stack, so a flag change would pick or reject the other body's frames.
func checkPhotoStackDecisionsRefuseStaleMetadata(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run := storetest.MustIngestRun(t, s, "cli", "synthetic mixed bodies")
	var ids []string
	for i, serial := range []string{"body-a", "body-b", "body-a", "body-b"} {
		stamp := time.Date(2024, 6, 10, 12, 0, i, 0, time.UTC).Format(time.RFC3339)
		ids = append(ids, storetest.StackPhoto(t, s, run, fmt.Sprintf("/shots/frame-%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond,
			storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Canon")),
			storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("R5")),
			storetest.PhotoMetadataField("image.exif.body_serial_number", "image.exif", "BodySerialNumber", storetest.PhotoString(serial))))
	}
	fingerprint := storetest.BrowseHash("upgraded-extractor")
	targets := storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets})
	for _, decision := range []string{"current", "all", "selected"} {
		_, err := s.DecidePhotoStack(t.Context(), photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: slices.Clone(targets), Decision: decision, CurrentID: ids[0], SelectedIDs: ids[:1], SourceMetadataFingerprint: fingerprint})
		require.ErrorIs(t, err, photostore.ErrStalePhotoStack, decision)
	}
	var receipts int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM photo_change_receipts`).Scan(&receipts))
	require.Zero(t, receipts)
	for _, id := range ids {
		asset := storetest.MustAsset(t, s, id)
		require.Empty(t, asset.Files[0].Flag)
	}
}

func TestPhotoStackPartialMetadataCandidates(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, staleStamp, serial string
		candidate                bool
	}{
		{"unknown serial bridge", "2024-06-10T12:00:02Z", "", true},
		{"stale serial becomes unknown", "2024-06-10T12:00:02Z", "old-body", true},
		{"known body stays separate", "2024-06-10T12:00:02Z", "known-body", false},
		{"missing EXIF", "", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			run := storetest.MustIngestRun(t, s, "cli", "synthetic partial bursts")
			fingerprint := storetest.BrowseHash("current-extractor")
			var ids []string
			for i, stamp := range []string{"2024-06-10T12:00:00Z", "2024-06-10T12:00:04Z", "2024-06-10T12:00:20Z", "2024-06-10T12:00:21Z", test.staleStamp} {
				var fields []document.SourceMetadataFieldV1
				if i < 2 && test.serial == "known-body" || i == 4 && test.serial != "" {
					fields = append(fields, storetest.PhotoMetadataField("image.exif.body_serial_number", "image.exif", "BodySerialNumber", storetest.PhotoString(test.serial)))
				}
				if i == 1 && !test.candidate {
					stamp = "2024-06-10T12:00:01Z"
				}
				id := storetest.StackPhoto(t, s, run, fmt.Sprintf("/shots/frame-%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond, fields...)
				ids = append(ids, id)
				if i < 4 {
					asset := storetest.MustAsset(t, s, id)
					node := storetest.MustNode(t, s, asset.Files[0].NodeID)
					generation, _, err := s.ActiveSourceMetadata(t.Context(), node.BlobHash)
					require.NoError(t, err)
					storetest.MustPublishMetadata(t, s, node.BlobHash, fingerprint, generation.CanonicalJSON)
				}
			}
			// A frame read by an outdated extractor groups as one without a
			// serial, so it bridges only frames that have none.
			expected, byRequest := [][]string{ids[2:4]}, [][]string{ids[2:4]}
			if test.candidate {
				expected = append([][]string{{ids[0], ids[4], ids[1]}}, expected...)
				byRequest = append([][]string{{ids[0], ids[1], ids[4]}}, byRequest...)
			} else {
				expected = append([][]string{ids[:2]}, expected...)
				byRequest = append([][]string{ids[:2]}, byRequest...)
			}
			groups, unavailable, _, incomplete, err := s.PhotoStackGroups(t.Context(), ids, false, fingerprint)
			require.NoError(t, err)
			require.Empty(t, unavailable)
			require.True(t, incomplete)
			require.Equal(t, byRequest, groups)
			for _, sort := range []string{"capture_time", "relevance"} {
				request := photostore.PhotoBrowseRequest{Stacks: true, PageSize: 10, SourceMetadataFingerprint: fingerprint, Query: storetest.SnapshotTestQuery(t, `{"text":"frame","sort":{"field":"`+sort+`","direction":"asc"}}`)}
				page := storetest.MustBrowse(t, s, request, nil)
				require.True(t, page.GroupingIncomplete)
				var got [][]string
				for _, stack := range page.Stacks {
					got = append(got, stack.AssetIDs)
				}
				require.ElementsMatch(t, expected, got)
			}
			request := captureRequest(t, "asc")
			request.SourceMetadataFingerprint = fingerprint
			var cursor *photostore.PhotoBrowsePosition
			var found [][]string
			for {
				page := storetest.MustBrowse(t, s, request, cursor)
				for _, stack := range page.Stacks {
					found = append(found, stack.AssetIDs)
				}
				if slices.Contains(rowIDs(page.Items), ids[2]) {
					require.False(t, page.GroupingIncomplete, "stale metadata outside this page leaves the healthy burst ready")
				}
				cursor = page.Next
				if cursor == nil {
					break
				}
			}
			require.ElementsMatch(t, expected, found)
		})
	}
}

// Only the hydrate query is sent through this reader, so the plan assertion
// follows executed SQL without recognizing a query by its text.
type photoStackPlanQuerier struct {
	*sql.DB

	t *testing.T
}

func (q photoStackPlanQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := q.DB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(q.t, err)
	defer func() { require.NoError(q.t, rows.Close()) }()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(q.t, rows.Scan(&id, &parent, &unused, &detail))
		require.NotContains(q.t, detail, "AUTOMATIC", "hydrate must use existing indexes")
	}
	require.NoError(q.t, rows.Err())
	require.NoError(q.t, rows.Close())
	return q.DB.QueryContext(ctx, query, args...) //nolint:sqlclosecheck // The hydrate reader owns and closes the returned rows.
}

func TestPhotoStackVectorHydrationUsesActiveGenerationAndAvoidsAutomaticQueryIndex(t *testing.T) {
	t.Parallel()
	f := storetest.NewImageEmbeddingCatalogFixture(t)
	s := f.S
	asset := storetest.MustAssetOf(t, s, f.Node.ID)
	frames := map[string]photostore.PhotoStackFrame{asset.ID: {}}
	record, vector := f.Publish(t)
	index := storetest.NewCursorIndexFixture(f)
	index.Add(record, vector)
	index.Generation(t, "photo-vector-generation")
	reader, err := s.NewPhotoStackVectorReader(t.Context(), s.DB)
	require.NoError(t, err)
	require.NoError(t, reader.Hydrate(t.Context(), photoStackPlanQuerier{DB: s.DB, t: t}, frames))
	require.Equal(t, []float32{1, 2, 3, 4, 5, 6, 7, 8}, frames[asset.ID].ImageVectors[index.Space])
	// A head published after the generation was built is not in the active index.
	run := storetest.MustIngestRun(t, s, "cli", "synthetic later image")
	later := storetest.StackPhoto(t, s, run, "/synthetic/later.jpg", "", document.SourceMetadataPrecisionSecond)
	laterAsset := storetest.MustAsset(t, s, later)
	laterNode := storetest.MustNode(t, s, laterAsset.Files[0].NodeID)
	f.ForNode(t, laterNode).Publish(t, []float64{8, 7, 6, 5, 4, 3, 2, 1})
	frames = map[string]photostore.PhotoStackFrame{asset.ID: {}, later: {}}
	reader, err = s.NewPhotoStackVectorReader(t.Context(), s.DB)
	require.NoError(t, err)
	require.NoError(t, reader.Hydrate(t.Context(), s.DB, frames))
	require.Equal(t, []float32{1, 2, 3, 4, 5, 6, 7, 8}, frames[asset.ID].ImageVectors[index.Space])
	require.Empty(t, frames[later].ImageVectors)
}

func TestPhotoStackConflictingImageBindingsKeepGroupingStable(t *testing.T) {
	t.Parallel()
	f := storetest.NewImageEmbeddingCatalogFixture(t)
	s := f.S
	run := storetest.MustIngestRun(t, s, "cli", "synthetic conflicting image bindings")
	var ids []string
	index := storetest.NewCursorIndexFixture(f)
	for i := range 3 {
		stamp := time.Date(2026, 1, 1, 12, 0, i*30, 0, time.UTC).Format(time.RFC3339)
		id := storetest.StackPhoto(t, s, run, fmt.Sprintf("/synthetic-conflict/frame-%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond)
		ids = append(ids, id)
		values := []float64{1, 0, 0, 0, 0, 0, 0, 0}
		if i == 2 {
			values = []float64{0, 1, 0, 0, 0, 0, 0, 0}
		}
		index.Publish(t, id, values)
		if i == 1 {
			asset := storetest.MustAsset(t, s, id)
			node := storetest.MustNode(t, s, asset.Files[0].NodeID)
			other := f
			other.Binding.Name, other.Request.BindingID = "other-image", "other-image"
			record, vector := other.ForNode(t, node).Publish(t, []float64{0, 1, 0, 0, 0, 0, 0, 0})
			index.Add(record, vector)
		}
	}
	index.Generation(t, "conflicting-binding-generation")
	groups, _, _, incomplete, err := s.PhotoStackGroups(t.Context(), ids, false, "")
	require.NoError(t, err)
	require.False(t, incomplete)
	require.Len(t, groups, 1)
	require.Len(t, groups[0], 2, "the middle frame matches only one of its orthogonal neighbours")
	for range 64 {
		again, _, _, incomplete, err := s.PhotoStackGroups(t.Context(), ids, false, "")
		require.NoError(t, err)
		require.False(t, incomplete)
		require.Equal(t, groups, again, "unchanged bindings must retain the same groups")
	}
	targets := storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: groups[0], Limit: photostore.MaxPhotoStackTargets})
	_, err = s.DecidePhotoStack(t.Context(), photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: groups[0], Targets: targets, Decision: "all", CurrentID: groups[0][0]})
	require.NoError(t, err, "the group presented to Cull must remain valid for its decision")
}

func TestPhotoStackUnrelatedImageSpaceKeepsStacks(t *testing.T) {
	t.Parallel()
	f := storetest.NewImageEmbeddingCatalogFixture(t)
	s := f.S
	run := storetest.MustIngestRun(t, s, "cli", "synthetic multiple image spaces")
	ids := []string{
		storetest.StackPhoto(t, s, run, "/A/one.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond),
		storetest.StackPhoto(t, s, run, "/A/two.jpg", "2024-06-10T12:00:30Z", document.SourceMetadataPrecisionSecond),
	}
	index := storetest.NewCursorIndexFixture(f)
	for _, id := range ids {
		index.Publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
	}
	index.Generation(t, "shared-image-space")
	groups, _, _, incomplete, err := s.PhotoStackGroups(t.Context(), ids, false, "")
	require.NoError(t, err)
	require.False(t, incomplete)
	require.Equal(t, [][]string{ids}, groups)

	// A different model publishes only an unrelated photo. Choose a
	// lower space ID so this catches selecting just the first active space.
	other := f
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(f.Request.Profile.CanonicalProfile, &portable))
	for i := 0; ; i++ {
		other.Request.Descriptor.Model = fmt.Sprintf("synthetic-model-%d", i)
		other.Request.Descriptor, err = document.NewEmbeddingDescriptor(other.Request.Descriptor)
		require.NoError(t, err)
		portable.Embeddings = []document.EmbeddingBindingV1{f.Binding}
		portable.Embeddings[0].Model = other.Request.Descriptor.Model
		portable.Embeddings[0].Descriptor.Fingerprint = other.Request.Descriptor.Fingerprint
		fingerprints := storetest.RefingerprintImageEmbeddingProfile(t, &other, portable)
		if fingerprints.VectorSpace[f.Binding.Name] >= index.Space {
			continue
		}
		break
	}
	_, err = s.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{Principal: other.Request.Authorization.Principal, Scope: other.Request.Authorization.Scope, ProfileFingerprint: other.Request.Profile.Fingerprint, DisclosureFingerprint: other.Binding.DisclosureFingerprint, InputClasses: other.Request.Authorization.InputClasses, RetainedArtifactClasses: other.Request.Authorization.RetainedArtifactClasses})
	require.NoError(t, err)
	otherIndex := storetest.NewCursorIndexFixture(other)
	unrelated := storetest.StackPhoto(t, s, run, "/B/unrelated.jpg", "2024-06-10T18:00:00Z", document.SourceMetadataPrecisionSecond)
	otherIndex.Publish(t, unrelated, []float64{0, 1, 0, 0, 0, 0, 0, 0})
	otherIndex.Generation(t, "unrelated-lower-image-space")
	groups, _, _, incomplete, err = s.PhotoStackGroups(t.Context(), ids, false, "")
	require.NoError(t, err)
	require.False(t, incomplete)
	require.Equal(t, [][]string{ids}, groups)
}
