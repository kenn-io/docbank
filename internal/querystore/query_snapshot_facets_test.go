package querystore_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestQuerySnapshotCaptureDayMatchesPhotoScope(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.BrowsePhotoNode(t, s, "pair.raw", storetest.BrowseHash("calendar-raw"), "image/x-canon-cr2")
	storetest.DetachEnrolledImage(t, s, raw)
	jpeg := storetest.BrowsePhotoNode(t, s, "pair.jpg", storetest.BrowseHash("calendar-jpeg"), "image/jpeg")
	asset := storetest.MustAssetOf(t, s, jpeg.ID)
	_, err := s.DetachPhotoFile(ctx, asset.ID, asset.Revision, asset.Files[0].ID, photostore.PhotoDetachOptions{})
	require.NoError(t, err)
	asset, err = s.PromotePhotoNode(ctx, raw.ID, nil, photostore.PhotoRoleRAW, "")
	require.NoError(t, err)
	asset, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	require.NoError(t, err)
	sidecar := storetest.BrowsePhotoNode(t, s, "pair.xmp", storetest.BrowseHash("calendar-sidecar"), "application/octet-stream")
	rawID := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).ID
	asset, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &rawID)
	require.NoError(t, err)
	displayNodeID := storetest.FileByID(asset.Files, *asset.DisplayFileID).NodeID
	for _, item := range []struct {
		node corestore.Node
		day  string
	}{{raw, "2024-02-29"}, {jpeg, "2025-01-01"}} {
		stamp := item.day + "T00:30:00"
		fields := []document.SourceMetadataFieldV1{
			storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOmitted, "")),
		}
		if item.node.ID == displayNodeID {
			fields = append(fields, storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Camera A")))
		}
		storetest.BrowsePhotoMetadata(t, s, item.node, item.day, fields...)
	}
	_, err = s.CreateSavedQuery(ctx, "Sidecars", "", querystore.SavedQueryKindQuery, []byte(`{"filters":{"extensions":["xmp"],"capture_before":"2025-01-01"}}`))
	require.NoError(t, err)
	tag := storetest.MustTag(t, s, "Calendar")
	storetest.MustAssignTag(t, s, tag.ID, sidecar.ID, sidecar.Revision)
	album, err := s.CreatePhotoSet(ctx, "Calendar")
	require.NoError(t, err)
	_, err = s.ChangePhotoSetMembers(ctx, album.ID, album.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.NoError(t, err)
	for i := range 5 {
		storetest.BrowsePhotoNode(t, s, fmt.Sprintf("unrelated-%d.txt", i), storetest.BrowseHash(fmt.Sprintf("unrelated-%d", i)), "text/plain")
	}
	hidden := storetest.BrowsePhotoNode(t, s, "hidden.jpg", storetest.BrowseHash("calendar-hidden"), "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, hidden, "hidden-day", storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp("2023-03-03T12:00:00", "2023-03-03T12:00:00", document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOmitted, "")))
	hiddenAsset := storetest.MustAssetOf(t, s, hidden.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
	storetest.MustHideAsset(t, s, hiddenAsset.ID, hiddenAsset.Revision, true)
	_, err = s.BuildQuerySnapshot(ctx, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)}, querystore.SnapshotMaterializeOptions{MaxRows: 1})
	require.ErrorIs(t, err, querystore.ErrQuerySnapshotTooLarge)
	outside := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"saved:Sidecars AND capture_after:2025-01-01 AND capture_before:2025-01-02"}`)
	photos, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{FacetsOnly: true, Query: outside, Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Zero(t, photos.Total)
	require.Zero(t, *storetest.FacetByDimension(t, photos, "capture_day").Total)
	for _, value := range []string{`{}`, `{"filters":{"extensions":["xmp"]}}`, `{"syntax":"advanced","text":"saved:Sidecars AND capture_before:2025-01-01"}`, `{"filters":{"capture_after":"2024-02-29","capture_before":"2024-03-01"}}`, `{"filters":{"cameras":["Camera A"]}}`, `{"filters":{"collapse_duplicates":true}}`, fmt.Sprintf(`{"filters":{"tag_ids":[%q]}}`, tag.ID), fmt.Sprintf(`{"filters":{"set_ids":[%q]}}`, album.ID), `{"sort":{"field":"capture_time","direction":"desc"}}`, `{"sort":{"field":"import_time","direction":"asc"}}`, fmt.Sprintf(`{"filters":{"set_ids":[%q]},"sort":{"field":"added_time","direction":"desc"}}`, album.ID)} {
		projection, err := s.BuildQuerySnapshot(ctx, querystore.SnapshotRequest{FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, value), Facets: []string{"capture_day"}}, querystore.SnapshotMaterializeOptions{MaxRows: 1})
		require.NoError(t, err, value)
		require.Empty(t, projection.Rows)
		facet := storetest.FacetByDimension(t, projection, "capture_day")
		require.Equal(t, storetest.BrowsePhotoPage(t, s, value).Total, *facet.Total, value)
		require.Equal(t, map[string]int64{"2024-02-29": 1}, storetest.FacetCounts(facet), value)
	}
	_, err = s.SetPhotoDisplay(ctx, asset.ID, asset.Revision, new(storetest.FileByRole(asset.Files, photostore.PhotoRoleImage).ID))
	require.NoError(t, err)
	projection, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"2025-01-01": 1}, storetest.FacetCounts(storetest.FacetByDimension(t, projection, "capture_day")))
	storetest.BrowsePhotoMetadata(t, s, jpeg, "updated-jpeg", storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp("2026-01-01T12:00:00", "2026-01-01T12:00:00", document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOmitted, "")))
	projection, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"2026-01-01": 1}, storetest.FacetCounts(storetest.FacetByDimension(t, projection, "capture_day")))
	asset = storetest.MustAssetOf(t, s, jpeg.ID)
	asset, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	projection, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Zero(t, *storetest.FacetByDimension(t, projection, "capture_day").Total)
	_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, false)
	require.NoError(t, err)
	// The RAW stands in while the chosen JPEG is in the trash.
	storetest.MustTrash(t, s, jpeg.ID, jpeg.Revision)
	projection, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"2024-02-29": 1}, storetest.FacetCounts(storetest.FacetByDimension(t, projection, "capture_day")))
	storetest.MustTrash(t, s, raw.ID, corestore.UnconditionalRev)
	projection, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Zero(t, *storetest.FacetByDimension(t, projection, "capture_day").Total)
	for i := range 120 {
		day := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("2006-01-02")
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("day-%03d.jpg", i), storetest.BrowseHash(day), "image/jpeg")
		stamp := day + "T23:30:00-12:00"
		storetest.BrowsePhotoMetadata(t, s, node, day, storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "-12:00")))
	}
	storetest.BrowsePhotoNode(t, s, "undated.jpg", storetest.BrowseHash("undated-calendar"), "image/jpeg")
	storetest.BrowsePhotoNode(t, s, "ordinary.txt", storetest.BrowseHash("ordinary-calendar"), "text/plain")
	request := querystore.SnapshotRequest{FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"capture_day"}}
	projection, err = s.MaterializeQuerySnapshot(t.Context(), request)
	require.NoError(t, err)
	facet := storetest.FacetByDimension(t, projection, "capture_day")
	require.True(t, facet.Available)
	require.Len(t, facet.Values, 120)
	require.Equal(t, int64(121), *facet.Total)
	require.Equal(t, int64(1), *facet.Missing)
	require.Zero(t, *facet.Other)
	require.Equal(t, "2024-04-29", facet.Values[0].Key)
	require.Equal(t, int64(1), storetest.FacetCounts(facet)["2024-02-29"])
	page := storetest.BrowsePhotoPage(t, s, `{}`)
	require.Equal(t, page.Total, *facet.Total)
	// The member limit bounds distinct days, so 121 photos on 120 days fit a 120-day limit.
	projection, err = s.BuildQuerySnapshot(t.Context(), request, querystore.SnapshotMaterializeOptions{FacetMemberLimit: 120})
	require.NoError(t, err)
	facet = storetest.FacetByDimension(t, projection, "capture_day")
	require.True(t, facet.Available)
	require.Equal(t, int64(121), *facet.Total)
	require.Len(t, facet.Values, 120)
	for _, limit := range []int64{1, 119} {
		projection, err := s.BuildQuerySnapshot(t.Context(), request, querystore.SnapshotMaterializeOptions{FacetMemberLimit: limit})
		require.NoError(t, err)
		facet := storetest.FacetByDimension(t, projection, "capture_day")
		require.False(t, facet.Available)
		require.Equal(t, "member_budget_exceeded", facet.Reason)
		require.Nil(t, facet.Total)
		require.Empty(t, facet.Values)
	}
}

type snapshotFacetFixture struct {
	store       *store.Store
	selection   photostore.CoverageSelection
	collections []photostore.IngestRun
	tags        []vaultrecord.Tag
	nodes       map[string]corestore.Node
}

func newSnapshotFacetFixture(t *testing.T) snapshotFacetFixture {
	t.Helper()
	s := storetest.New(t)
	ctx := t.Context()
	first := storetest.MustIngestRun(t, s, "cli", "Synthetic first")
	a, err := s.IngestFileExact(ctx, first, s.RootID(), "a.PDF", storetest.TestSHA256([]byte("facet-duplicate")), 500,
		"application/pdf", "/synthetic/a.PDF", "")
	require.NoError(t, err)
	b, err := s.IngestFileExact(ctx, first, s.RootID(), "b", storetest.FakeHash("facet-b"), 2<<20,
		"text/plain", "/synthetic/b", "")
	require.NoError(t, err)
	firstLabel := "First"
	_, err = s.SetCollectionLabel(ctx, first.ID(), 1, &firstLabel)
	require.NoError(t, err)

	second := storetest.MustIngestRun(t, s, "cli", "Synthetic second")
	c, err := s.IngestFileExact(ctx, second, s.RootID(), "c.pdf", a.BlobHash, a.Size,
		a.MimeType, "/synthetic/c.pdf", "")
	require.NoError(t, err)
	storetest.AddCollectionMembership(t, s, second, a.ID, "/synthetic/also-a.PDF", nil)
	secondLabel := "Second"
	_, err = s.SetCollectionLabel(ctx, second.ID(), 1, &secondLabel)
	require.NoError(t, err)

	zip := storetest.MustFile(t, s, s.RootID(), "d.ZIP", storetest.FakeHash("facet-zip"), 20<<20, "application/zip")
	mp3 := storetest.MustFile(t, s, s.RootID(), "e.mp3", storetest.FakeHash("facet-mp3"), 200<<20, "audio/mpeg")
	bin := storetest.MustFile(t, s, s.RootID(), "f.bin", storetest.FakeHash("facet-bin"), 2<<30, "application/octet-stream")

	red := storetest.MustTag(t, s, "Red")
	blue := storetest.MustTag(t, s, "Blue")
	for _, target := range []corestore.Node{a, c} {
		change, assignErr := s.AssignTag(ctx, red.ID, target.ID, target.Revision)
		require.NoError(t, assignErr)
		if target.ID == a.ID {
			a = change.Node
		} else {
			c = change.Node
		}
	}
	change := storetest.MustAssignTag(t, s, blue.ID, a.ID, a.Revision)
	a = change.Node

	times := map[int64]string{
		a.ID: "2026-01-02T03:04:05Z", b.ID: "2026-01-20T00:00:00Z",
		c.ID: "2026-02-01T00:00:00Z", zip.ID: "2026-03-01T00:00:00Z",
		mp3.ID: "2026-04-01T00:00:00Z", bin.ID: "",
	}
	for id, modified := range times {
		storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=? WHERE id=?`, modified, id)
	}
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: a.BlobHash, Extractor: "synthetic-snapshot", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "synthetic searchable text",
	}))
	for _, node := range []corestore.Node{a, c} {
		storetest.MustExec(t, s.DB, `INSERT INTO text_searchable_versions(version_id) VALUES(?)`, node.CurrentVersionID)
	}
	return snapshotFacetFixture{
		store: s, selection: photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: storetest.TestSHA256([]byte("facet-profile"))},
		collections: []photostore.IngestRun{first, second}, tags: []vaultrecord.Tag{red, blue},
		nodes: map[string]corestore.Node{"a": a, "b": b, "c": c, "zip": zip, "mp3": mp3, "bin": bin},
	}
}

// Returning a live filter population, counting memberships as documents, or
// dropping fixed zero buckets changes these literal facet counts.
func TestQuerySnapshotFacetsCoverEveryDimension(t *testing.T) {
	t.Parallel()
	fixture := newSnapshotFacetFixture(t)
	projection, err := fixture.store.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{
		Query: storetest.SnapshotTestQuery(t, `{}`), Coverage: fixture.selection,
		Facets: []string{"collections", "tags", "media_family", "extension", "modified", "size", "text_coverage", "duplicates"},
	})
	require.NoError(t, err)
	require.Len(t, projection.Facets, 8)
	for _, row := range projection.Rows {
		if row.NodeID == fixture.nodes["a"].ID {
			require.Len(t, row.CollectionIDs, 2)
			assert.True(t, sort.StringsAreSorted(row.CollectionIDs))
			assert.Equal(t, row.CollectionIDs[0], row.DisplayCollectionID)
			require.NotNil(t, row.DisplayCollectionLabel)
			expected := map[string]string{
				fixture.collections[0].ID(): "First", fixture.collections[1].ID(): "Second",
			}
			assert.Equal(t, expected[row.DisplayCollectionID], *row.DisplayCollectionLabel)
		}
	}

	collections := storetest.FacetByDimension(t, projection, "collections")
	assert.Equal(t, int64(6), *collections.Total)
	assert.Equal(t, int64(3), *collections.Missing)
	assert.Equal(t, map[string]int64{
		fixture.collections[0].ID(): 2, fixture.collections[1].ID(): 2,
	}, storetest.FacetCounts(collections), "one document belongs to both collections")
	for _, value := range collections.Values {
		assert.Equal(t, map[string]string{
			fixture.collections[0].ID(): "First", fixture.collections[1].ID(): "Second",
		}[value.Key], value.Label)
	}

	tags := storetest.FacetByDimension(t, projection, "tags")
	assert.Equal(t, int64(4), *tags.Missing)
	assert.Equal(t, map[string]int64{fixture.tags[0].ID: 2, fixture.tags[1].ID: 1}, storetest.FacetCounts(tags))
	assert.Equal(t, map[string]int64{
		"email": 0, "document": 2, "spreadsheet": 0, "presentation": 0,
		"image": 0, "audio_video": 1, "text": 1, "source_code": 0,
		"web": 0, "calendar": 0, "archive": 1, "cad": 0, "unknown": 1,
	}, storetest.FacetCounts(storetest.FacetByDimension(t, projection, "media_family")))

	extension := storetest.FacetByDimension(t, projection, "extension")
	assert.Equal(t, int64(1), *extension.Missing)
	assert.Equal(t, map[string]int64{"pdf": 2, "zip": 1, "mp3": 1, "bin": 1}, storetest.FacetCounts(extension))
	modified := storetest.FacetByDimension(t, projection, "modified")
	assert.Equal(t, int64(1), *modified.Missing)
	assert.Equal(t, map[string]int64{"2026-01": 2, "2026-02": 1, "2026-03": 1, "2026-04": 1}, storetest.FacetCounts(modified))
	assert.Equal(t, map[string]int64{
		"lt_1_mib": 2, "1_mib_to_10_mib": 1, "10_mib_to_100_mib": 1,
		"100_mib_to_1_gib": 1, "gte_1_gib": 1,
	}, storetest.FacetCounts(storetest.FacetByDimension(t, projection, "size")))
	assert.Equal(t, map[string]int64{
		"complete": 2, "partial": 0, "failed": 0, "unprocessed": 4, "none": 0, "unavailable": 0,
	}, storetest.FacetCounts(storetest.FacetByDimension(t, projection, "text_coverage")))
	duplicates := storetest.FacetByDimension(t, projection, "duplicates")
	assert.Equal(t, []photostore.SnapshotFacetValue{
		{Key: "unique", Label: "unique", Count: 4},
		{Key: "duplicate", Label: "duplicate", Count: 2},
	}, duplicates.Values)
}

func TestQuerySnapshotFacetsRetainNestedFiltersAndGlobalDuplicates(t *testing.T) {
	t.Parallel()
	fixture := newSnapshotFacetFixture(t)
	_, err := fixture.store.CreateSavedQuery(t.Context(), "PDFs", "", querystore.SavedQueryKindQuery,
		[]byte(`{"filters":{"extensions":["pdf"]}}`))
	require.NoError(t, err)
	projection, err := fixture.store.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{
		Query:  storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"saved:PDFs"}`),
		Facets: []string{"extension"},
	})
	require.NoError(t, err)
	extension := storetest.FacetByDimension(t, projection, "extension")
	require.True(t, extension.Available)
	assert.Equal(t, map[string]int64{"pdf": 2}, storetest.FacetCounts(extension))
	assert.Equal(t, int64(2), *extension.Total)

	projection, err = fixture.store.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{
		Query:  storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"name:a.PDF"}`),
		Facets: []string{"duplicates"},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), projection.Total)
	assert.Equal(t, map[string]int64{"duplicate": 1, "unique": 0},
		storetest.FacetCounts(storetest.FacetByDimension(t, projection, "duplicates")), "the duplicate peer is outside the query result")
}

// Omitting the selected outer dimension must keep the other constraint and
// append a selected zero rather than presenting an empty facet.
func TestQuerySnapshotFacetsSelfExcludeAndRetainSelectedZero(t *testing.T) {
	t.Parallel()
	fixture := newSnapshotFacetFixture(t)
	value := storetest.SnapshotTestQuery(t, `{"filters":{"extensions":["pdf"],"media_families":["text"]}}`)
	projection, err := fixture.store.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{
		Query: value, Coverage: fixture.selection, Facets: []string{"extension", "media_family"},
	})
	require.NoError(t, err)
	assert.Zero(t, projection.Total)

	extension := storetest.FacetByDimension(t, projection, "extension")
	assert.Equal(t, int64(1), *extension.Total)
	assert.Equal(t, int64(1), *extension.Missing)
	require.Len(t, extension.Values, 1)
	assert.Equal(t, photostore.SnapshotFacetValue{Key: "pdf", Label: "pdf", Count: 0, Selected: true}, extension.Values[0])

	media := storetest.FacetByDimension(t, projection, "media_family")
	assert.Equal(t, int64(2), *media.Total)
	for _, value := range media.Values {
		if value.Key == "text" {
			assert.True(t, value.Selected)
			assert.Zero(t, value.Count)
		}
	}
}

func TestQuerySnapshotFacetsRetainSelectedModifiedMonth(t *testing.T) {
	t.Parallel()
	fixture := newSnapshotFacetFixture(t)
	for _, tc := range []struct {
		name, after, before string
		want                []photostore.SnapshotFacetValue
	}{
		{"unobserved month", "2025-07-01T00:00:00Z", "2025-08-01T00:00:00Z", []photostore.SnapshotFacetValue{{Key: "2025-07", Label: "2025-07", Selected: true}}},
		{"december", "2025-12-01T00:00:00Z", "2026-01-01T00:00:00Z", []photostore.SnapshotFacetValue{{Key: "2025-12", Label: "2025-12", Selected: true}}},
		{"partial month", "2025-07-01T00:00:00Z", "2025-07-15T00:00:00Z", []photostore.SnapshotFacetValue{}},
		{"mid-month start", "2025-07-02T00:00:00Z", "2025-08-02T00:00:00Z", []photostore.SnapshotFacetValue{}},
		{"offset", "2025-07-01T00:00:00+02:00", "2025-08-01T00:00:00+02:00", []photostore.SnapshotFacetValue{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := storetest.SnapshotTestQuery(t, `{"text":"no such document anywhere"}`)
			value.Filters.ModifiedAfter, value.Filters.ModifiedBefore = tc.after, tc.before
			projection, err := fixture.store.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{
				Query: value, Coverage: fixture.selection, Facets: []string{"modified"},
			})
			require.NoError(t, err)
			modified := storetest.FacetByDimension(t, projection, "modified")
			assert.Zero(t, *modified.Total)
			assert.Equal(t, tc.want, modified.Values)
		})
	}
}

func TestQuerySnapshotFacetUnavailableStatesAreExplicit(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("facet-unavailable-a"), 1, "text/plain")
	storetest.MustFile(t, s, s.RootID(), "b.txt", storetest.FakeHash("facet-unavailable-b"), 1, "text/plain")
	value := storetest.SnapshotTestQuery(t, `{}`)

	withoutFacets, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	projection, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: value, Facets: []string{"text_coverage"}})
	require.NoError(t, err)
	assert.Greater(t, projection.SerializedBytes, withoutFacets.SerializedBytes,
		"unavailable facet metadata still consumes cache admission bytes")
	unavailable := storetest.FacetByDimension(t, projection, "text_coverage")
	assert.False(t, unavailable.Available)
	assert.Equal(t, "coverage_unconfigured", unavailable.Reason)
	assert.Nil(t, unavailable.Total)
	assert.Nil(t, unavailable.Missing)
	assert.Nil(t, unavailable.Other)
	assert.Nil(t, unavailable.Values)

	projection, err = s.BuildQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: value, Facets: []string{"tags"}},
		querystore.SnapshotMaterializeOptions{FacetMemberLimit: 1})
	require.NoError(t, err)
	unavailable = storetest.FacetByDimension(t, projection, "tags")
	assert.False(t, unavailable.Available)
	assert.Equal(t, "member_budget_exceeded", unavailable.Reason)
}

func TestQuerySnapshotFacetMembershipBudgetBoundsOneMultivalueDocument(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.MustFile(t, s, s.RootID(), "tagged.txt", storetest.FakeHash("facet-membership-budget"), 1, "text/plain")
	for _, name := range []string{"one", "two"} {
		tag, createErr := s.CreateTag(t.Context(), name)
		require.NoError(t, createErr)
		change, assignErr := s.AssignTag(t.Context(), tag.ID, node.ID, node.Revision)
		require.NoError(t, assignErr)
		node = change.Node
	}
	projection, err := s.BuildQuerySnapshot(t.Context(), querystore.SnapshotRequest{
		Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"tags"},
	}, querystore.SnapshotMaterializeOptions{FacetMemberLimit: 1})
	require.NoError(t, err)
	facet := storetest.FacetByDimension(t, projection, "tags")
	assert.False(t, facet.Available)
	assert.Equal(t, "member_budget_exceeded", facet.Reason)
}

func TestQuerySnapshotFacetValidationAndParentCancellation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	value := storetest.SnapshotTestQuery(t, `{}`)
	for _, facets := range [][]string{{"future"}, {"tags", "tags"}, {"camera"}} {
		_, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: value, Facets: facets})
		require.Error(t, err)
	}
	_, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Photos: true, Query: value, Facets: []string{"tags"}})
	require.ErrorIs(t, err, querystore.ErrInvalidSnapshotRequest)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.MaterializeQuerySnapshot(canceled, querystore.SnapshotRequest{Query: value, Facets: []string{"tags"}})
	require.ErrorIs(t, err, context.Canceled)
}

func TestQuerySnapshotCaptureDayHonorsFacetDeadline(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "cli", "photos")
	storetest.IngestMtimePhoto(t, s, run, "a.jpg", "2024-03-31T01:30:00Z")

	request := querystore.SnapshotRequest{
		FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"capture_day"},
	}
	for name, options := range map[string]querystore.SnapshotMaterializeOptions{
		"build budget leaves no time for counts": {BuildTimeout: 5 * time.Second},
		"explicit facet deadline":                {FacetTimeout: -time.Nanosecond},
	} {
		t.Run(name, func(t *testing.T) {
			projection, err := s.BuildQuerySnapshot(t.Context(), request, options)
			require.NoError(t, err)
			facet := storetest.FacetByDimension(t, projection, "capture_day")
			require.False(t, facet.Available)
			require.Equal(t, "time_budget_exceeded", facet.Reason)
			require.Empty(t, facet.Values)
		})
	}
}

func TestQuerySnapshotFacetDeadlineKeepsCompletedRows(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("facet-timeout"), 1, "text/plain")
	projection, err := s.BuildQuerySnapshot(t.Context(), querystore.SnapshotRequest{
		Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"tags", "size"},
	}, querystore.SnapshotMaterializeOptions{FacetTimeout: -time.Nanosecond})
	require.NoError(t, err)
	assert.Equal(t, int64(1), projection.Total)
	require.Len(t, projection.Facets, 2)
	for _, facet := range projection.Facets {
		assert.False(t, facet.Available)
		assert.Equal(t, "time_budget_exceeded", facet.Reason)
	}
	storetest.BrowsePhotoNode(t, s, "camera.jpg", storetest.BrowseHash("facet-timeout"), "image/jpeg")
	compiled := storetest.MustPhotoCompiled(t, s, storetest.SnapshotTestQuery(t, `{}`))
	options := querystore.DefaultSnapshotMaterializeOptions()
	options.BuildTimeout = -time.Nanosecond
	dimensions := []string{"camera", "lens", "year", "location", "set"}
	facets, err := querystore.MaterializePhotoFacets(t.Context(), s.DB, compiled, "", photostore.CoverageSelection{}, dimensions, options, new(int64))
	require.NoError(t, err)
	require.Len(t, facets, len(dimensions))
	for _, facet := range facets {
		require.False(t, facet.Available)
		require.Equal(t, "time_budget_exceeded", facet.Reason)
	}
}

// A selected value beyond the top fifty must be appended, while Other still
// accounts for the omitted membership instead of silently losing it.
func TestQuerySnapshotFacetTopFiftyAppendsSelectedValues(t *testing.T) {
	t.Parallel()
	counts := make(map[string]int64)
	labels := make(map[string]string)
	for i := range 52 {
		key := string(rune('A' + i))
		counts[key] = 1
		labels[key] = key
	}
	selected := map[string]bool{"t": true}
	values, other := querystore.FinalizeSnapshotFacetValues(counts, labels, selected, false)
	require.Len(t, values, 51)
	assert.Equal(t, int64(1), other)
	assert.True(t, values[len(values)-1].Selected)
	assert.Equal(t, "t", values[len(values)-1].Key)
	assert.True(t, sort.SliceIsSorted(values[:50], func(i, j int) bool { return values[i].Key < values[j].Key }))
}

func TestQuerySnapshotRejectsProductionRowOver64KiB(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.MustFile(t, s, s.RootID(), "bounded.txt", storetest.FakeHash("bounded-row"), 1, "text/plain")
	tag := storetest.MustTag(t, s, strings.Repeat("x", 66<<10))
	storetest.MustAssignTag(t, s, tag.ID, node.ID, node.Revision)
	_, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
	require.ErrorIs(t, err, querystore.ErrQuerySnapshotTooLarge)
}

func TestCaptureDayFacetCountsFileModifiedTimeDays(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "cli", "wallpapers")
	storetest.IngestMtimePhoto(t, s, run, "a.jpg", "2024-03-31T01:30:00Z")
	storetest.IngestMtimePhoto(t, s, run, "b.jpg", "2024-03-31T23:59:59Z")
	dated := storetest.IngestMtimePhoto(t, s, run, "c.jpg", "2020-01-01T00:00:00Z")
	storetest.BrowsePhotoMetadata(t, s, dated, "c", storetest.EXIFCapture("2025-02-03T04:05:06Z"))
	storetest.IngestMtimePhoto(t, s, run, "none.jpg", "")
	projection, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{
		FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"capture_day"},
	})
	require.NoError(t, err)
	facet := storetest.FacetByDimension(t, projection, "capture_day")
	require.Equal(t, map[string]int64{"2024-03-31": 2, "2025-02-03": 1}, storetest.FacetCounts(facet))
	require.Equal(t, int64(1), *facet.Missing)
}

func TestYearFacetCountsFileModifiedTimeYears(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "cli", "wallpapers")
	storetest.IngestMtimePhoto(t, s, run, "a.jpg", "2023-03-31T01:30:00Z")
	storetest.IngestMtimePhoto(t, s, run, "b.jpg", "2023-06-01T23:59:59Z")
	dated := storetest.IngestMtimePhoto(t, s, run, "c.jpg", "2020-01-01T00:00:00Z")
	storetest.BrowsePhotoMetadata(t, s, dated, "c", storetest.EXIFCapture("2025-02-03T04:05:06Z"))
	page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"year"}}, nil)
	require.Len(t, page.Facets, 1)
	require.Equal(t, map[string]int64{"2023": 2, "2025": 1}, storetest.FacetCounts(page.Facets[0]))
}

func TestRaisePhotoScanPageCacheRestoresConnection(t *testing.T) {
	t.Parallel()
	for _, driverCase := range storetest.WalkTestDrivers() {
		t.Run(driverCase.Name, func(t *testing.T) {
			t.Parallel()
			s := storetest.NewTestStoreWithDriver(t, driverCase.Driver)
			conn, err := s.DB.Conn(t.Context())
			require.NoError(t, err)
			defer func() { require.NoError(t, conn.Close()) }()
			cacheSize := func() int64 {
				var size int64
				require.NoError(t, conn.QueryRowContext(t.Context(), `PRAGMA cache_size`).Scan(&size))
				return size
			}
			before := cacheSize()
			restore := querystore.RaisePhotoScanPageCache(t.Context(), conn, false)
			require.EqualValues(t, -querystore.PhotoScanPageCacheKiB, cacheSize())
			restore()
			require.Equal(t, before, cacheSize())
		})
	}
}
