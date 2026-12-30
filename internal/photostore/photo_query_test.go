package photostore_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestPhotoBrowseReusesExactFacetTotal(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	var ids []string
	for _, camera := range []string{"Camera A", "Camera B"} {
		node := storetest.BrowsePhotoNode(t, s, camera+".jpg", storetest.BrowseHash(camera), "image/jpeg")
		fields := []document.SourceMetadataFieldV1{storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString(camera))}
		if camera == "Camera A" {
			fields = append(fields, storetest.EXIFCapture("2024-01-01T12:00:00Z"))
		}
		storetest.BrowsePhotoMetadata(t, s, node, camera, fields...)
		asset := storetest.MustAssetOf(t, s, node.ID)
		ids = append(ids, asset.ID)
	}
	set := mustCreatePhotoSet(t, s, "Live")
	mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: ids[:1]})
	counts, matches, rechecked := 0, 0, 0
	recordPhotoStatements(t, s, func(statement string) {
		if isPhotoCount(statement) {
			counts++
		}
		// Each statement that evaluates the text search reads the name index.
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			matches++
		}
		// A statement that reads the listed search matches has no reason to
		// test the kind again.
		if strings.Contains(statement, "json_each(?)") && strings.Contains(statement, "pa.kind=?") {
			rechecked++
		}
	})
	for _, tc := range []struct {
		name, raw string
		facets    []string
		total     int64
		counts    int
	}{
		{"matching facet", `{}`, []string{"camera"}, 2, 0},
		{"zero matches", `{"text":"absent"}`, []string{"camera"}, 0, 0},
		{"filtered facet", `{"filters":{"cameras":["Camera A"]}}`, []string{"camera"}, 1, 1},
		{"another facet matches", `{"filters":{"cameras":["Camera A"]}}`, []string{"camera", "lens"}, 1, 0},
		{"no facets", `{}`, nil, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.PhotoSearchMemo = corestore.PhotoSearchMemo{}
			counts = 0
			page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, tc.raw), Facets: tc.facets}, nil)
			require.Equal(t, tc.total, page.Total)
			require.Equal(t, tc.counts, counts)
		})
	}
	// A second Camera A photo, outside the album.
	shot := storetest.BrowsePhotoNode(t, s, "shot.jpg", storetest.BrowseHash("shot"), "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, shot, "shot", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Camera A")))
	// Two identical files, only the second in an album: with duplicates
	// collapsed, the album filter changes which copy represents them.
	storetest.BrowsePhotoNode(t, s, "twin one.jpg", storetest.BrowseHash("twin"), "image/jpeg")
	second := storetest.BrowsePhotoNode(t, s, "twin two.jpg", storetest.BrowseHash("twin"), "image/jpeg")
	twin := storetest.MustAssetOf(t, s, second.ID)
	twins := mustCreatePhotoSet(t, s, "Twins")
	mustChangeMembers(t, s, twins.ID, twins.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{twin.ID}})
	all := []string{"camera", "lens", "year", "location", "set"}
	for _, tc := range []struct {
		name, raw string
		matches   int
	}{
		{"unselected facets", `{"text":"Camera"}`, 1},
		{"selected year", `{"text":"Camera","filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"}}`, 1},
		{"selected camera and album", `{"text":"Camera","filters":{"cameras":["Camera A"],"set_ids":["` + set.ID + `"]}}`, 1},
		{"kinds and camera", `{"text":"Camera","filters":{"kinds":["photo"],"cameras":["Camera A"]}}`, 1},
		{"selected album, duplicates collapsed", `{"text":"twin","filters":{"set_ids":["` + twins.ID + `"],"collapse_duplicates":true}}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.PhotoSearchMemo = corestore.PhotoSearchMemo{}
			request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, tc.raw), Facets: all, PageSize: 1}
			matches, rechecked = 0, 0
			together := storetest.MustBrowse(t, s, request, nil)
			require.Equal(t, tc.matches, matches)
			if strings.Contains(tc.raw, `"kinds"`) {
				require.Zero(t, rechecked)
			}
			require.Len(t, together.Facets, len(all))
			// The page read from the facets' match equals the page matched alone.
			request.Facets = nil
			plain := storetest.MustBrowse(t, s, request, nil)
			require.Equal(t, plain.Total, together.Total)
			ids := func(page photostore.PhotoBrowsePage) (ids []string) {
				for _, item := range page.Items {
					ids = append(ids, item.AssetID)
				}
				return ids
			}
			require.Equal(t, ids(plain), ids(together))
			require.Equal(t, plain.Next != nil, together.Next != nil)
			for i, dimension := range all {
				request.Facets = []string{dimension}
				alone := storetest.MustBrowse(t, s, request, nil)
				require.Equal(t, together.Facets[i], alone.Facets[0], dimension)
				require.True(t, alone.Facets[0].Available, dimension)
			}
		})
	}
}

// expiredPhotoMatch lets the facet deadline pass while the read that lists the
// matched photos is open.
type expiredPhotoMatch struct{ corestore.MetadataQuerier }

func (q expiredPhotoMatch) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	rows, err := q.MetadataQuerier.QueryContext(ctx, statement, args...)
	if strings.Contains(statement, "json_group_array(m.arowid)") {
		<-ctx.Done()
		synctest.Wait() // database/sql closes the open rows
	}
	return rows, err
}

// stalledPhotoSets holds the set count until its deadline passes.
type stalledPhotoSets struct{ corestore.MetadataQuerier }

func (q stalledPhotoSets) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	if strings.Contains(statement, "photo_set_members") {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return q.MetadataQuerier.QueryContext(ctx, statement, args...)
}

func TestPhotoSetTimeoutKeepsOtherFacets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		stall      func(corestore.MetadataQuerier) corestore.MetadataQuerier
		dimensions []string
		check      func(*testing.T, []photostore.SnapshotFacet, photostore.CompiledQueryFragment)
	}{
		// A read cut off by the deadline must not pass as the complete match.
		{"match read", func(q corestore.MetadataQuerier) corestore.MetadataQuerier { return expiredPhotoMatch{q} }, []string{"camera"}, func(t *testing.T, facets []photostore.SnapshotFacet, matched photostore.CompiledQueryFragment) {
			t.Helper()
			require.Equal(t, "time_budget_exceeded", facets[0].Reason)
			require.Empty(t, matched.SQL)
		}},
		{"set count", func(q corestore.MetadataQuerier) corestore.MetadataQuerier { return stalledPhotoSets{q} }, []string{"camera", "lens", "year", "location", "set"}, func(t *testing.T, facets []photostore.SnapshotFacet, _ photostore.CompiledQueryFragment) {
			t.Helper()
			for _, facet := range facets[:4] {
				require.True(t, facet.Available, facet.Dimension)
			}
			require.Equal(t, "time_budget_exceeded", facets[4].Reason)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s := storetest.New(t)
				storetest.BrowsePhotoNode(t, s, "shared.jpg", storetest.BrowseHash("shared"), "image/jpeg")
				compiled := storetest.MustPhotoCompiled(t, s, storetest.SnapshotTestQuery(t, `{"text":"shared"}`))
				require.NoError(t, s.WithLexicalGenerationRead(t.Context(), func(q corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error {
					var matched photostore.CompiledQueryFragment
					options := querystore.DefaultSnapshotMaterializeOptions()
					options.PageMatch = &matched
					facets, err := querystore.MaterializePhotoFacets(t.Context(), tc.stall(q), compiled, generation.ID, photostore.CoverageSelection{}, tc.dimensions, options, new(int64))
					require.NoError(t, err)
					require.Len(t, facets, len(tc.dimensions))
					tc.check(t, facets, matched)
					return nil
				}))
			})
		})
	}
}

func TestPhotoBrowseReportsCompilerRelevanceAvailability(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"name:harbor", true},
		{"rating:5", false},
		{"NOT harbor", false},
	} {
		page := storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"`+tc.text+`"}`)
		require.Equal(t, tc.want, page.RelevanceAvailable, tc.text)
	}
}

func TestCompilePhotoPredicates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ typed, expression string }{
		{`{"rating_min":3}`, `rating_min:3`}, {`{"rating_max":3}`, `rating_max:3`}, {`{"flags":["pick"]}`, `flag:pick`}, {`{"labels":["red"]}`, `label:red`}, {`{"flags":[""]}`, `flag:""`}, {`{"labels":[""]}`, `label:""`},
		{`{"kinds":["photo"]}`, `kind:photo`}, {`{"cameras":["Camera A"]}`, `camera:"Camera A"`}, {`{"lenses":["Lens B"]}`, `lens:"Lens B"`}, {`{"locations":["Paris"]}`, `location:Paris`}, {`{"iso_min":0}`, `iso_min:0`}, {`{"iso_max":400}`, `iso_max:400`}, {`{"capture_after":"2024-01-01"}`, `capture_after:2024-01-01`}, {`{"capture_before":"2025-01-01"}`, `capture_before:2025-01-01`}, {`{"gps_bounds":{"south":"-1","west":"170","north":"1","east":"-170"}}`, `gps:"-1,170,1,-170"`}, {`{"asset_ids":["00000000-0000-4000-8000-000000000001"]}`, `asset:00000000-0000-4000-8000-000000000001`},
	} {
		typed, err := querystore.CompileQuery(t.Context(), storetest.SnapshotTestQuery(t, `{"filters":`+tc.typed+`}`), nil)
		require.NoError(t, err)
		expression, err := querystore.CompileQuery(t.Context(), query.Query{V: 1, Syntax: "advanced", Mode: "lexical", Text: tc.expression, Sort: query.Sort{Field: "name", Direction: "asc"}}, nil)
		require.NoError(t, err)
		require.Equal(t, typed.Predicate.Args, expression.Predicate.Args)
		require.Contains(t, typed.Predicate.SQL, strings.Trim(expression.Predicate.SQL, "()"))
		require.Contains(t, typed.Predicate.SQL, "?")
	}
	for _, text := range []string{`rating:5*`, `camera:A*`, `kind:image`, `iso:1.0`, `capture_after:2023-02-29`, `gps:"0,0,91,0"`, `asset:bad`, `camera:foo NEAR/2 lens:bar`, `name:""`, `camera:""`, `rating:""`, `flag:`, `label:`, `flag:""*`, `label:""*`} {
		_, err := querystore.CompileQuery(t.Context(), query.Query{V: 1, Syntax: "advanced", Mode: "lexical", Text: text, Sort: query.Sort{Field: "name", Direction: "asc"}}, nil)
		require.Error(t, err)
	}
}

func TestCompilePhotoPredicatesReuseDocumentVersion(t *testing.T) {
	t.Parallel()
	for _, text := range []string{`camera:A`, `lens:B`, `iso:100`, `capture_after:2024-01-01`, `gps:"-1,-1,1,1"`, `focus_min:0.5`, `unevaluated:true`} {
		for _, photos := range []bool{false, true} {
			compiled, err := (querystore.QueryCompiler{PhotoDisplayMetadata: photos}).Compile(t.Context(), storetest.CompilerQuery(t, text), nil)
			require.NoError(t, err, text)
			if photos {
				require.Contains(t, compiled.Predicate.SQL, "JOIN content_versions v ON v.version_id=display_node.current_version_id", text)
			} else {
				require.NotContains(t, compiled.Predicate.SQL, "FROM content_versions", text)
				require.Contains(t, compiled.Predicate.SQL, "cv.", text)
			}
		}
	}
}

func TestPhotoBrowseMetadataMatch(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	first := storetest.BrowsePhotoNode(t, s, "first.jpg", storetest.BrowseHash("shared"), "image/jpeg")
	second := storetest.BrowsePhotoNode(t, s, "second.jpg", first.BlobHash, "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, first, "shared-fields",
		storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Camera A")),
		storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens A")),
		storetest.PhotoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", storetest.PhotoString("41.9028")),
		storetest.PhotoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", storetest.PhotoString("12.4964")),
		storetest.EXIFCapture("2024-01-01T12:00:00Z"))
	replaced := storetest.BrowsePhotoNode(t, s, "replaced.jpg", storetest.BrowseHash("old"), "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, replaced, "old-fields", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Camera A")))
	replaced, _ = storetest.MustReplace(t, s, replaced.ID, replaced.Revision, storetest.BrowseHash("new"), 20, "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, replaced, "new-fields",
		storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Camera B")),
		storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens B")))
	hidden := storetest.BrowsePhotoNode(t, s, "hidden.jpg", storetest.BrowseHash("hidden"), "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, hidden, "hidden-fields",
		storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Camera A")),
		storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens Hidden")))
	require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
	hiddenAsset := storetest.MustAssetOf(t, s, hidden.ID)
	storetest.MustHideAsset(t, s, hiddenAsset.ID, hiddenAsset.Revision, true)
	hiddenToken, _, err := s.UnlockPhotoHidden(t.Context(), "synthetic-passcode")
	require.NoError(t, err)
	for _, set := range []bool{false, true} {
		compiled, err := (querystore.QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: set}).Compile(t.Context(), storetest.SnapshotTestQuery(t, `{"filters":{"cameras":["Camera A"]}}`), querystore.QueryResolver{Q: s.DB})
		require.NoError(t, err)
		require.Equal(t, []int64{first.ID, second.ID, hidden.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	}
	for _, tc := range []struct {
		raw         string
		names       []string
		lens        string
		cameraTotal int64
		hidden      bool
	}{
		{`{"filters":{"cameras":["Camera A"]}}`, []string{"first.jpg", "second.jpg"}, "Lens A", 3, false},
		{`{"filters":{"cameras":["Camera A"],"collapse_duplicates":true}}`, []string{"first.jpg"}, "Lens A", 2, false},
		{`{"filters":{"cameras":["Camera B"]}}`, []string{"replaced.jpg"}, "Lens B", 3, false},
		{`{"syntax":"advanced","text":"NOT camera:\"Camera A\""}`, []string{"replaced.jpg"}, "Lens B", 1, false},
		{`{"filters":{"locations":["Rome, Roma, Italy"]}}`, []string{"first.jpg", "second.jpg"}, "Lens A", 2, false},
		{`{"text":"first","filters":{"cameras":["Camera A"]}}`, []string{"first.jpg"}, "Lens A", 1, false},
		{`{"filters":{"cameras":["Camera A"]}}`, []string{"hidden.jpg"}, "Lens Hidden", 1, true},
	} {
		ctx := t.Context()
		if tc.hidden {
			ctx = photostore.WithPhotoHiddenToken(ctx, hiddenToken)
		}
		page, err := s.ListPhotoAssets(ctx, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, tc.raw), Hidden: tc.hidden, Facets: []string{"camera", "lens"}}, nil)
		require.NoError(t, err, tc.raw)
		require.Equal(t, int64(len(tc.names)), page.Total, tc.raw)
		names := make([]string, 0, len(page.Items))
		for _, item := range page.Items {
			names = append(names, item.Name)
		}
		require.ElementsMatch(t, tc.names, names, tc.raw)
		for _, facet := range page.Facets {
			require.True(t, facet.Available, tc.raw)
			if facet.Dimension == "lens" {
				require.Equal(t, page.Total, *facet.Total, tc.raw)
				require.Equal(t, tc.lens, facet.Values[0].Key, tc.raw)
			} else {
				require.Equal(t, tc.cameraTotal, *facet.Total, tc.raw)
			}
		}
	}
}

func checkPhotoBrowseISOAndAssetPredicates(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	for _, item := range []struct {
		name string
		iso  int64
	}{{"low.jpg", 200}, {"boundary.jpg", 400}, {"high.jpg", 800}} {
		node := storetest.BrowsePhotoNode(t, s, item.name, storetest.BrowseHash(item.name), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, item.name, storetest.PhotoMetadataField("image.exif.iso", "image.exif", "ISO", storetest.PhotoInteger(item.iso)))
	}
	boundary := storetest.BrowsePhotoPage(t, s, `{"filters":{"iso_min":400,"iso_max":400}}`)
	require.Equal(t, int64(1), boundary.Total)
	require.Equal(t, "boundary.jpg", boundary.Items[0].Name)
	for _, raw := range []string{`{"filters":{"iso_max":400}}`, `{"syntax":"advanced","text":"iso_max:400"}`} {
		page := storetest.BrowsePhotoPage(t, s, raw)
		require.Equal(t, int64(2), page.Total, raw)
		require.ElementsMatch(t, []string{"low.jpg", "boundary.jpg"}, []string{page.Items[0].Name, page.Items[1].Name}, raw)
	}
	id := boundary.Items[0].AssetID
	for _, raw := range []string{`{"filters":{"asset_ids":["` + id + `"]}}`, `{"syntax":"advanced","text":"asset:` + id + `"}`} {
		page := storetest.BrowsePhotoPage(t, s, raw)
		require.Equal(t, int64(1), page.Total, raw)
		require.Equal(t, id, page.Items[0].AssetID, raw)
	}
}

func checkPhotoBrowseMissingDisplayMediaType(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	jpeg := storetest.BrowsePhotoNode(t, s, "untagged.jpg", storetest.BrowseHash("untagged-jpeg"), "")
	storetest.MustAssetOf(t, s, jpeg.ID)
	raw := storetest.BrowsePhotoNode(t, s, "untagged.raw", storetest.BrowseHash("untagged-raw"), "")
	promoted := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, photostore.PhotoKindPhoto)
	for _, field := range []string{"name", "media_type"} {
		page := storetest.BrowsePhotoPage(t, s, fmt.Sprintf(`{"sort":{"field":%q,"direction":"asc"}}`, field))
		require.Equal(t, int64(2), page.Total)
		require.Len(t, page.Items, 2)
		for _, row := range page.Items {
			require.Empty(t, row.MediaType)
		}
		require.Contains(t, []string{page.Items[0].AssetID, page.Items[1].AssetID}, promoted.ID)
	}
	images := storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"media_family:image AND extension:jpg"}`)
	require.EqualValues(t, 1, images.Total)
	require.Len(t, images.Items, 1)
	require.Equal(t, "untagged.jpg", images.Items[0].Name)
	documents := storetest.BrowsePhotoPage(t, s, `{"filters":{"media_families":["document"]}}`)
	require.Zero(t, documents.Total)

	sidecar := storetest.BrowsePhotoNode(t, s, "metadata.xmp", storetest.BrowseHash("untagged-sidecar"), "application/rdf+xml")
	asset := storetest.MustAssetOf(t, s, jpeg.ID)
	require.Len(t, asset.Files, 1)
	storetest.MustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &asset.Files[0].ID)
	unknown := storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"media_family:unknown AND extension:xmp"}`)
	require.EqualValues(t, 1, unknown.Total)
	require.Len(t, unknown.Items, 1)
	require.Equal(t, "untagged.jpg", unknown.Items[0].Name)
}

func checkPhotoBrowsePagesPastLongSortKeys(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	shared := strings.Repeat("a", photostore.MaxPhotoSortKeyCharacters+100)
	want := map[string]bool{}
	for _, name := range []string{shared + "y.jpg", shared + "x.jpg", strings.Repeat("0", 17000) + ".jpg", "b.jpg"} {
		node := storetest.BrowsePhotoNode(t, s, name, storetest.BrowseHash(name), "image/jpeg")
		asset := storetest.MustAssetOf(t, s, node.ID)
		want[asset.ID] = true
	}
	request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{"sort":{"field":"name","direction":"asc"}}`), PageSize: 1}
	seen := map[string]bool{}
	var boundary *photostore.PhotoBrowsePosition
	for range want {
		page := storetest.MustBrowse(t, s, request, boundary)
		require.Len(t, page.Items, 1)
		seen[page.Items[0].AssetID] = true
		boundary = page.Next
		if boundary != nil {
			require.LessOrEqual(t, len(boundary.Key), photostore.MaxPhotoSortKeyBytes)
		}
	}
	require.Nil(t, boundary)
	require.Equal(t, want, seen)
}

func TestPhotoBrowseDisplayMetadata(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	raw := storetest.BrowsePhotoNode(t, s, "capture.raw", storetest.BrowseHash("raw-member"), "image/x-canon-cr2")
	storetest.DetachEnrolledImage(t, s, raw)
	jpeg := storetest.BrowsePhotoNode(t, s, "capture.jpg", storetest.BrowseHash("jpeg-member"), "image/jpeg")
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(jpeg), document.PhotoQualitySignals{Focus: 0.1}, ""))
	jpegAsset := storetest.MustAssetOf(t, s, jpeg.ID)
	storetest.MustDetach(t, s, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	pair := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	pair = storetest.MustAttach(t, s, pair.ID, pair.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	storetest.BrowsePhotoMetadata(t, s, raw, "raw-fields", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Camera A")))
	storetest.BrowsePhotoMetadata(t, s, jpeg, "jpeg-fields", storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens B")))
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(raw), document.PhotoQualitySignals{Focus: 0.8}, ""))
	mustSavedQuery(t, s, "Selected focus", []byte(`{"filters":{"focus_min":"0.7"}}`))
	qualityQuery := `{"syntax":"advanced","text":"saved:\"Selected focus\""}`
	require.Len(t, storetest.BrowsePhotoPage(t, s, qualityQuery).Items, 1)
	mustSavedQuery(t, s, "Camera match", []byte(`{"syntax":"advanced","text":"camera:\"Camera A\""}`))
	mustSavedQuery(t, s, "Nested camera", []byte(`{"syntax":"advanced","text":"saved:\"Camera match\""}`))
	for _, tc := range []struct {
		text  string
		count int64
	}{
		{`camera:"Camera A"`, 1}, {`lens:"Lens B"`, 0},
		{`camera:"Camera A" AND lens:"Lens B"`, 0}, {`camera:"Camera A" OR lens:"Lens B"`, 1},
		{`NOT camera:"Camera A"`, 0}, {`saved:"Camera match" AND lens:"Lens B"`, 0},
		{`saved:"Camera match" OR lens:"Lens B"`, 1},
		{`NOT lens:"Lens B"`, 1}, {`NOT iso:400`, 1}, {`NOT gps:"-1,-1,1,1"`, 1},
		{`saved:"Nested camera" AND NOT lens:"Lens B"`, 1},
	} {
		page, err := s.ListPhotoAssets(ctx, photostore.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "advanced", Mode: "lexical", Text: tc.text, Sort: query.Sort{Field: "name", Direction: "asc"}}, Facets: []string{"camera", "lens", "year"}}, nil)
		require.NoError(t, err, tc.text)
		require.Equal(t, tc.count, page.Total, tc.text)
		for _, facet := range page.Facets {
			require.True(t, facet.Available, tc.text)
			require.Equal(t, tc.count, *facet.Total, tc.text)
		}
		if tc.count > 0 {
			require.Len(t, page.Items, 1)
			require.Equal(t, pair.ID, page.Items[0].AssetID)
		}
	}
	for _, tc := range []struct {
		text  string
		count int64
	}{
		{`"Lens B"`, 1}, {`"Camera A" AND "Lens B"`, 0}, {`"Camera A" OR "Lens B"`, 1},
		{`saved:"Camera match" AND "Lens B"`, 1}, {`saved:"Camera match" AND NOT "Lens B"`, 1},
	} {
		ranked := query.Query{V: 1, Syntax: "advanced", Mode: "lexical", Text: tc.text, Sort: query.Sort{Field: "relevance", Direction: "desc"}}
		page, err := s.ListPhotoAssets(ctx, photostore.PhotoBrowseRequest{Query: ranked, Facets: []string{"camera", "lens"}}, nil)
		require.NoError(t, err, tc.text)
		require.Equal(t, tc.count, page.Total, tc.text)
		if tc.count > 0 {
			require.Equal(t, pair.ID, page.Items[0].AssetID)
			require.Equal(t, int64(1), *page.Facets[0].Total)
			require.Equal(t, "Camera A", page.Facets[0].Values[0].Key)
			require.Equal(t, int64(1), *page.Facets[1].Missing)
		}
	}
	sidecar := storetest.BrowsePhotoNode(t, s, "paired-sidecar.xmp", storetest.BrowseHash("paired-sidecar"), "application/octet-stream")
	rawID := storetest.FileByRole(pair.Files, photostore.PhotoRoleRAW).ID
	pair = storetest.MustAttach(t, s, pair.ID, pair.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &rawID)
	page := storetest.BrowsePhotoPage(t, s, `{"filters":{"extensions":["xmp"]}}`)
	require.Equal(t, int64(1), page.Total)
	require.NotEqual(t, sidecar.ID, page.Items[0].NodeID)
	page = storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"NOT camera:\"Camera A\""}`)
	require.Empty(t, page.Items, "a sidecar cannot bypass display metadata negation")
	page = storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"extension:xmp AND camera:\"Camera A\""}`)
	require.Len(t, page.Items, 1, "ordinary member predicates combine with display metadata")
	storetest.MustSetDisplay(t, s, pair.ID, pair.Revision, new(storetest.FileByRole(pair.Files, photostore.PhotoRoleImage).ID))
	page = storetest.BrowsePhotoPage(t, s, `{"filters":{"lenses":["Lens B"]}}`)
	require.Len(t, page.Items, 1, "changing the display changes its metadata matches")
	require.Empty(t, storetest.BrowsePhotoPage(t, s, qualityQuery).Items)
	require.Len(t, storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"extension:raw AND focus_max:0.2"}`).Items, 1)
	snapshot, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, qualityQuery)})
	require.NoError(t, err)
	require.Len(t, snapshot.Rows, 1)
	require.Equal(t, raw.ID, snapshot.Rows[0].NodeID)
}

func TestPhotoBrowseIgnoresTrashedPairMember(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	raw := storetest.BrowsePhotoNode(t, s, "capture.raw", storetest.BrowseHash("canon-raw"), "application/octet-stream")
	jpeg := storetest.BrowsePhotoNode(t, s, "capture.jpg", storetest.BrowseHash("nikon-jpeg"), "image/jpeg")
	jpegAsset := storetest.MustAssetOf(t, s, jpeg.ID)
	storetest.MustDetach(t, s, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	pair := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	storetest.MustAttach(t, s, pair.ID, pair.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	storetest.BrowsePhotoMetadata(t, s, raw, "canon-fields",
		storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Canon")),
		storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp("2024-01-01T12:00:00Z", "2024-01-01T12:00:00Z", document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, "")))
	storetest.BrowsePhotoMetadata(t, s, jpeg, "nikon-fields", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Nikon")))
	storetest.MustTrash(t, s, jpeg.ID, jpeg.Revision)
	for _, sort := range []string{"capture_time", "relevance"} {
		for _, collapse := range []bool{false, true} {
			for _, text := range []string{"Nikon", "Canon"} {
				page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{
					Query:  storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"text":%q,"sort":{"field":%q},"filters":{"collapse_duplicates":%t}}`, text, sort, collapse)),
					Facets: []string{"camera"},
				}, nil)
				if text == "Nikon" {
					require.Zero(t, page.Total, "%s collapse=%t", sort, collapse)
					require.Empty(t, page.Items)
					require.Zero(t, *page.Facets[0].Total)
					require.Empty(t, page.Facets[0].Values)
				} else {
					require.Equal(t, int64(1), page.Total)
					require.Len(t, page.Items, 1)
					require.Equal(t, pair.ID, page.Items[0].AssetID)
					require.Equal(t, []photostore.SnapshotFacetValue{{Key: "Canon", Label: "Canon", Count: 1}}, page.Facets[0].Values)
				}
			}
		}
	}
}

func TestPhotoBrowseActiveMetadata(t *testing.T) {
	t.Parallel()
	for _, dense := range []bool{false, true} {
		t.Run(fmt.Sprint("dense=", dense), func(t *testing.T) {
			s := storetest.New(t)
			node := storetest.BrowsePhotoNode(t, s, "active.jpg", storetest.BrowseHash("active-fields"), "image/jpeg")
			for i := range 8 {
				other := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("document-%d.txt", i), storetest.BrowseHash(fmt.Sprint("document", i)), "text/plain")
				storetest.BrowsePhotoMetadata(t, s, other, "document-fields", storetest.PhotoMetadataField("title", "pdf.info", "Title", storetest.PhotoString("Document")))
			}
			for i, value := range []string{"A", "B"} {
				latitude, longitude := "41.9028", "12.4964"
				if value == "B" {
					latitude, longitude = "48.8566", "2.3522"
				}
				if dense && i == 0 {
					for j := range 12 {
						storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprint("history", j), storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("A")))
					}
				}
				storetest.BrowsePhotoMetadata(t, s, node, "fields-"+value,
					storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString(value)),
					storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString(value)),
					storetest.PhotoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", storetest.PhotoString(latitude)),
					storetest.PhotoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", storetest.PhotoString(longitude)))
			}
			shared := storetest.BrowsePhotoNode(t, s, "shared.jpg", node.BlobHash, "image/jpeg")
			for _, tc := range []struct{ field, old, current string }{
				{"camera", "A", "B"}, {"lens", "A", "B"}, {"location", "Rome, Roma, Italy", "Paris, Paris, France"},
			} {
				for _, value := range []string{tc.old, tc.current} {
					want := int64(0)
					if value == tc.current {
						want = 2
					}
					q := storetest.CompilerQuery(t, fmt.Sprintf(`%s:%q`, tc.field, value))
					for _, set := range []bool{false, true} {
						compiled, err := (querystore.QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: set}).Compile(t.Context(), q, querystore.QueryResolver{Q: s.DB})
						require.NoError(t, err)
						ids := storetest.CompiledFixtureIDs(t, s.DB, compiled, "")
						if want == 0 {
							require.Empty(t, ids)
						} else {
							require.Equal(t, []int64{node.ID, shared.ID}, ids)
						}
						if dense && set && tc.field == "camera" && value == tc.old {
							plan := storetest.ExplainQueryPlan(t, s, "SELECT n.id FROM nodes n JOIN content_versions cv ON cv.version_id=n.current_version_id WHERE "+compiled.Predicate.SQL, compiled.Predicate.Args...)
							require.NotContains(t, plan, "SCAN p")
						}
					}
					page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: q, Facets: []string{"camera"}}, nil)
					require.Equal(t, want, page.Total)
					require.Len(t, page.Items, int(want))
					require.Equal(t, want, *page.Facets[0].Total)
				}
			}
		})
	}
}

func TestPhotoMetadataMatchDensity(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.BrowsePhotoNode(t, s, "density.jpg", storetest.BrowseHash("density"), "image/jpeg")
	for i := range 3 {
		storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprint("density", i), storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString(`Camera "A"`)))
		dense, err := (querystore.QueryResolver{Q: s.DB}).PhotoMetadataHeadsFirst(t.Context(), `Camera "A"`)
		require.NoError(t, err)
		require.Equal(t, i >= 1, dense)
	}
	dense, err := (querystore.QueryResolver{Q: s.DB}).PhotoMetadataHeadsFirst(t.Context(), "Rare")
	require.NoError(t, err)
	require.False(t, dense)
	for _, tc := range []struct {
		value string
		scan  bool
	}{
		{`Camera "A"`, false}, {"Rare", true},
	} {
		compiled, err := (querystore.QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: true}).Compile(t.Context(), storetest.CompilerQuery(t, fmt.Sprintf(`camera:%q`, tc.value)), querystore.QueryResolver{Q: s.DB})
		require.NoError(t, err)
		plan := storetest.ExplainQueryPlan(t, s, "SELECT n.id FROM nodes n JOIN content_versions cv ON cv.version_id=n.current_version_id WHERE "+compiled.Predicate.SQL, compiled.Predicate.Args...)
		require.Equal(t, tc.scan, strings.Contains(plan, "SCAN p"), tc.value)
		if !tc.scan {
			require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
		}
	}
	for i := range 8 {
		other := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("document-%d.txt", i), storetest.BrowseHash(fmt.Sprint("density-document", i)), "text/plain")
		storetest.BrowsePhotoMetadata(t, s, other, "document-fields", storetest.PhotoMetadataField("title", "pdf.info", "Title", storetest.PhotoString("Document")))
	}
	dense, err = (querystore.QueryResolver{Q: s.DB}).PhotoMetadataHeadsFirst(t.Context(), `Camera "A"`)
	require.NoError(t, err)
	require.False(t, dense)
	compiled, err := (querystore.QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: true}).Compile(t.Context(), storetest.CompilerQuery(t, `camera:"Camera \"A\""`), querystore.QueryResolver{Q: s.DB})
	require.NoError(t, err)
	plan := storetest.ExplainQueryPlan(t, s, "SELECT n.id FROM nodes n JOIN content_versions cv ON cv.version_id=n.current_version_id WHERE "+compiled.Predicate.SQL, compiled.Predicate.Args...)
	require.Contains(t, plan, "SCAN p")
	for i := range 7 {
		storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprint("mixed-density", i), storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString(`Camera "A"`)))
		dense, err = (querystore.QueryResolver{Q: s.DB}).PhotoMetadataHeadsFirst(t.Context(), `Camera "A"`)
		require.NoError(t, err)
		require.Equal(t, i == 6, dense)
	}
}

func TestPhotoMetadataMatchDensityLazy(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for _, tc := range []struct {
		text string
		set  bool
		want int
	}{
		{"", true, 0}, {"iso:100", true, 0}, {`gps:"-1,-1,1,1"`, true, 0},
		{"camera:A", false, 0}, {"camera:A", true, 1},
		{"camera:A OR camera:B OR lens:C OR location:Paris", true, 4},
		{"camera:A OR camera:A OR lens:A OR location:A", true, 4},
	} {
		calls := 0
		q := &photoStackGenerationQuerier{DB: s.DB, beforeLoad: func() { calls++ }}
		_, err := (querystore.QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: tc.set}).Compile(t.Context(), storetest.CompilerQuery(t, tc.text), querystore.QueryResolver{Q: q})
		require.NoError(t, err)
		require.Equal(t, tc.want, calls, tc.text)
	}
}

func checkPhotoBrowseEligibility(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	photo := storetest.BrowsePhotoNode(t, s, "included.jpg", storetest.BrowseHash("included"), "image/jpeg")
	video := storetest.BrowsePhotoNode(t, s, "included.mp4", storetest.BrowseHash("video"), "video/mp4")
	storetest.BrowsePhotoNode(t, s, "ordinary.txt", storetest.BrowseHash("ordinary"), "text/plain")
	require.Equal(t, int64(2), storetest.BrowsePhotoPage(t, s, `{}`).Total)
	request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"camera"}}
	page := storetest.MustBrowse(t, s, request, nil)
	require.Equal(t, page.Total, *page.Facets[0].Total)
	require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, s, `{"filters":{"kinds":["video"]}}`).Total)
	asset := storetest.MustAssetOf(t, s, photo.ID)
	mustExclude(t, s, asset.ID, asset.Revision)
	page = storetest.MustBrowse(t, s, request, nil)
	require.Equal(t, int64(1), page.Total)
	require.Equal(t, page.Total, *page.Facets[0].Total)
	require.Equal(t, video.ID, page.Items[0].NodeID)
	storetest.MustTrash(t, s, video.ID, video.Revision)
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{}`).Total)
	page = storetest.MustBrowse(t, s, request, nil)
	require.Zero(t, *page.Facets[0].Total)
}

func checkPhotoBrowsePagination(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	for i := range 7 {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("capture-%d.jpg", i), storetest.BrowseHash(fmt.Sprintf("capture-%d", i)), "image/jpeg")
		if i < 5 {
			date := "2024-01-02T03:04:05.1234567891Z"
			if i == 3 {
				date = "2024-01-01T03:04:05.1234567891Z"
			}
			if i == 4 {
				date = "2024-01-03T03:04:05.1234567891Z"
			}
			if i == 0 {
				date = "0000-01-02T03:04:05.1234567891Z"
			}
			storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprintf("capture-fields-%d", i), storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(date, date, document.SourceMetadataPrecisionFraction, document.SourceMetadataTimezoneUTC, "")))
		}
	}
	for _, direction := range []string{"asc", "desc"} {
		request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, sprintfPhotoSort("capture_time", direction)), PageSize: 2}
		seen := []string{}
		var boundary *photostore.PhotoBrowsePosition
		missingSeen := false
		previousKey := ""
		for {
			page := storetest.MustBrowse(t, s, request, boundary)
			require.Equal(t, int64(7), page.Total)
			for _, row := range page.Items {
				require.NotContains(t, seen, row.AssetID)
				seen = append(seen, row.AssetID)
				if row.Position.Missing {
					missingSeen = true
				} else {
					require.False(t, missingSeen)
					if previousKey != "" {
						if direction == "asc" {
							require.LessOrEqual(t, previousKey, row.Position.Key)
						} else {
							require.GreaterOrEqual(t, previousKey, row.Position.Key)
						}
					}
					previousKey = row.Position.Key
				}
			}
			if page.Next == nil {
				break
			}
			boundary = page.Next
		}
		require.Len(t, seen, 7)
	}
	page := storetest.BrowsePhotoPage(t, s, `{"filters":{"capture_after":"2024-01-02","capture_before":"2024-01-03"}}`)
	require.Equal(t, int64(2), page.Total)
	all := storetest.BrowsePhotoPage(t, s, `{"sort":{"field":"capture_time"}}`)
	equalIDs := []string{}
	for _, row := range all.Items {
		if row.Position.Key == "2024-01-02T03:04:05.123456789" {
			equalIDs = append(equalIDs, row.AssetID)
		}
	}
	require.True(t, slices.IsSorted(equalIDs))
	for _, field := range []string{"import_time", "name", "modified_at", "size", "media_type"} {
		require.Equal(t, int64(7), storetest.BrowsePhotoPage(t, s, sprintfPhotoSort(field, "desc")).Total)
	}
	for _, field := range []string{"path"} {
		_, err := s.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, sprintfPhotoSort(field, "asc"))}, nil)
		require.Error(t, err)
	}
}

func sprintfPhotoSort(field, direction string) string {
	return fmt.Sprintf(`{"sort":{"field":%q,"direction":%q}}`, field, direction)
}

func checkPhotoBrowseSnapshotAndCursorBinding(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	for i := range 3 {
		storetest.BrowsePhotoNode(t, s, fmt.Sprintf("saved-%d.jpg", i), storetest.BrowseHash(fmt.Sprintf("saved-%d", i)), "image/jpeg")
	}
	saved := mustSavedQuery(t, s, "Photos", []byte(`{"filters":{"kinds":["photo"]}}`))
	request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"saved:Photos"}`), PageSize: 1}
	page := storetest.MustBrowse(t, s, request, nil)
	require.NotNil(t, page.Next)
	beyond := *page.Next
	beyond.Key = "zzzz"
	empty := storetest.MustBrowse(t, s, request, &beyond)
	require.Empty(t, empty.Items)
	require.Equal(t, int64(3), empty.Total)
	changed := request
	changed.PageSize = 2
	_, err := s.ListPhotoAssets(t.Context(), changed, page.Next)
	require.ErrorIs(t, err, corestore.ErrInvalidPhotoCursor)
	_, err = s.UpdateSavedQuery(t.Context(), saved.ID, saved.Revision, querystore.SavedQueryPatch{Payload: new([]byte(`{"filters":{"kinds":["photo"],"extensions":["jpg"]}}`))})
	require.NoError(t, err)
	_, err = s.ListPhotoAssets(t.Context(), request, page.Next)
	require.ErrorIs(t, err, corestore.ErrInvalidPhotoCursor)
}

func checkPhotoBrowseDuplicateScope(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	hash := storetest.BrowseHash("identical")
	ordinary := storetest.BrowsePhotoNode(t, s, "ordinary.bin", hash, "application/octet-stream")
	storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, ordinary.ID)
	storetest.BrowsePhotoNode(t, s, "one.jpg", hash, "image/jpeg")
	storetest.BrowsePhotoNode(t, s, "two.jpg", hash, "image/jpeg")
	require.Equal(t, int64(2), storetest.BrowsePhotoPage(t, s, `{}`).Total)
	require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, s, `{"filters":{"collapse_duplicates":true}}`).Total)
}

func checkPhotoBrowseDuplicateCopies(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)

	stamp := func(node corestore.Node, at string) {
		storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=$1 WHERE id=$2`, at, node.ID)
	}
	camera := func(node corestore.Node, fingerprint string) {
		storetest.BrowsePhotoMetadata(t, s, node, fingerprint, storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Camera A")))
	}
	// Three copies with a modified_at tie, so the node ID breaks it.
	tieHash := storetest.BrowseHash("copies-tie")
	tieFirst := storetest.BrowsePhotoNode(t, s, "tie-1.jpg", tieHash, "image/jpeg")
	tieSecond := storetest.BrowsePhotoNode(t, s, "tie-2.jpg", tieHash, "image/jpeg")
	tieThird := storetest.BrowsePhotoNode(t, s, "tie-3.jpg", tieHash, "image/jpeg")
	stamp(tieFirst, "2020-02-01T00:00:00.000000000Z")
	stamp(tieSecond, "2020-02-01T00:00:00.000000000Z")
	stamp(tieThird, "2020-02-01T00:00:00.000000000Z")
	camera(tieFirst, "copies-tie")
	// The earliest copy fails a name filter, so a later copy represents the photo.
	nameHash := storetest.BrowseHash("copies-name")
	earlyName := storetest.BrowsePhotoNode(t, s, "early.jpg", nameHash, "image/jpeg")
	lateName := storetest.BrowsePhotoNode(t, s, "late-only.jpg", nameHash, "image/jpeg")
	stamp(earlyName, "2020-01-01T00:00:00.000000000Z")
	stamp(lateName, "2020-03-01T00:00:00.000000000Z")
	camera(earlyName, "copies-name")
	// The earliest copy's asset is excluded, so it cannot represent the photo.
	skipHash := storetest.BrowseHash("copies-excluded")
	skipped := storetest.BrowsePhotoNode(t, s, "skipped.jpg", skipHash, "image/jpeg")
	kept := storetest.BrowsePhotoNode(t, s, "kept.jpg", skipHash, "image/jpeg")
	stamp(skipped, "2020-01-01T00:00:00.000000000Z")
	stamp(kept, "2020-04-01T00:00:00.000000000Z")
	camera(kept, "copies-excluded")
	asset := storetest.MustAssetOf(t, s, skipped.ID)
	mustExclude(t, s, asset.ID, asset.Revision)
	unique := storetest.BrowsePhotoNode(t, s, "unique.jpg", storetest.BrowseHash("copies-unique"), "image/jpeg")
	camera(unique, "copies-unique")

	nodes := func(page photostore.PhotoBrowsePage) []int64 {
		ids := make([]int64, len(page.Items))
		for i, item := range page.Items {
			ids[i] = item.NodeID
		}
		return ids
	}
	page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{
		Query:  storetest.SnapshotTestQuery(t, `{"sort":{"field":"capture_time","direction":"asc"},"filters":{"collapse_duplicates":true}}`),
		Facets: []string{"camera"},
	}, nil)
	require.Equal(t, int64(4), page.Total)
	require.ElementsMatch(t, []int64{tieFirst.ID, earlyName.ID, kept.ID, unique.ID}, nodes(page))
	require.Equal(t, int64(4), *page.Facets[0].Total)
	tag := func(name string, members ...corestore.Node) {
		created := storetest.MustTag(t, s, name)
		for _, node := range members {
			storetest.MustAssignTag(t, s, created.ID, node.ID, node.Revision)
		}
	}
	tag("late", lateName)
	// A filter only the later copy passes moves the representative onto it.
	page = storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"tag:late","filters":{"collapse_duplicates":true}}`)
	require.Equal(t, int64(1), page.Total)
	require.Equal(t, []int64{lateName.ID}, nodes(page))
	// Text search ranks by relevance, which reads the collapsed population too.
	// Lexical queries run on SQLite only.
	if s.PostgresSchema == "" {
		// "tie" matches all three tied copies; only the earliest may represent them.
		page = storetest.BrowsePhotoPage(t, s, `{"text":"tie","sort":{"field":"relevance","direction":"desc"},"filters":{"collapse_duplicates":true}}`)
		require.Equal(t, int64(1), page.Total)
		require.Equal(t, []int64{tieFirst.ID}, nodes(page))
		// "late" matches only the later copy, which then represents its photo.
		page = storetest.BrowsePhotoPage(t, s, `{"text":"late","sort":{"field":"relevance","direction":"desc"},"filters":{"collapse_duplicates":true}}`)
		require.Equal(t, []int64{lateName.ID}, nodes(page))
		page = storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"name:late","filters":{"collapse_duplicates":true}}`)
		require.Equal(t, []int64{lateName.ID}, nodes(page))
	}
}

func checkPhotoBrowseDuplicateStacksAndCounts(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "synthetic duplicate bursts")
	var frames []string
	for i := range 3 {
		stamp := time.Date(2024, 6, 10, 12, 0, i, 0, time.UTC).Format(time.RFC3339)
		frames = append(frames, storetest.StackPhoto(t, s, run, fmt.Sprintf("/shots/frame-%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond))
	}
	// A later copy of the middle frame, in another folder.
	copied := storetest.MustIngestExact(t, s, run, s.RootID(), "dup-frame.jpg", storetest.BrowseHash("/shots/frame-1.jpg"), 20, "image/jpeg", "/dups/dup-frame.jpg", "2024-01-01T00:00:00Z")
	copyAsset := storetest.MustAssetOf(t, s, copied.ID)
	// An asset with two files: its JPEG has an earlier standalone copy.
	raw := storetest.BrowsePhotoNode(t, s, "pair.raw", storetest.BrowseHash("pair-raw"), "application/octet-stream")
	jpeg := storetest.BrowsePhotoNode(t, s, "pair.jpg", storetest.BrowseHash("pair-jpeg"), "image/jpeg")
	jpegAsset := storetest.MustAssetOf(t, s, jpeg.ID)
	storetest.MustDetach(t, s, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	pair := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	pair = storetest.MustAttach(t, s, pair.ID, pair.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	standalone := storetest.BrowsePhotoNode(t, s, "standalone.jpg", storetest.BrowseHash("pair-jpeg"), "image/jpeg")
	standaloneAsset := storetest.MustAssetOf(t, s, standalone.ID)
	tag := func(name string, members ...corestore.Node) {
		created := storetest.MustTag(t, s, name)
		for _, node := range members {
			var revision int64
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT revision FROM nodes WHERE id=$1`, node.ID).Scan(&revision))
			storetest.MustAssignTag(t, s, created.ID, node.ID, revision)
		}
	}
	tag("pairjpeg", jpeg)
	tag("pairdup", jpeg, standalone)
	// Tagging touches modified_at, so order the copies afterward.
	for node, at := range map[int64]string{copied.ID: "2030", standalone.ID: "2020"} {
		storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=$1 WHERE id=$2`, at+"-01-01T00:00:00.000000000Z", node)
	}

	collapsed := func(extra string) string {
		return `{` + extra + `"sort":{"field":"capture_time","direction":"asc"},"filters":{"collapse_duplicates":true}}`
	}
	plain := photostore.PhotoBrowseRequest{Stacks: true, PageSize: 2, Query: storetest.SnapshotTestQuery(t, `{"sort":{"field":"capture_time","direction":"asc"}}`)}
	request := plain
	request.Query = storetest.SnapshotTestQuery(t, collapsed(""))
	pages, stacks := stackPages(t, s, request)
	var ids []string
	for _, page := range pages {
		ids = append(ids, page...)
	}
	// A stack shows one frame; its other members are listed on the stack.
	require.Len(t, stacks, 1)
	require.ElementsMatch(t, frames, stacks[0])
	var shownFrames, others []string
	for _, id := range ids {
		if slices.Contains(frames, id) {
			shownFrames = append(shownFrames, id)
		} else {
			others = append(others, id)
		}
	}
	// Every frame of the burst is listed once, and the copy of the middle frame is not.
	require.ElementsMatch(t, frames, shownFrames)
	require.ElementsMatch(t, []string{pair.ID, standaloneAsset.ID}, others)
	require.NotContains(t, ids, copyAsset.ID)
	// Stacking the collapsed pages matches stacking the uncollapsed ones.
	_, plainStacks := stackPages(t, s, plain)
	require.Len(t, plainStacks, 1)
	require.ElementsMatch(t, stacks[0], plainStacks[0])

	page := storetest.BrowsePhotoPage(t, s, collapsed(""))
	require.Equal(t, int64(5), page.Total)
	calendar, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, collapsed("")), Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Equal(t, int64(5), *storetest.FacetByDimension(t, calendar, "capture_day").Total)

	for _, tc := range []struct {
		tag  string
		want []string
	}{
		{"pairjpeg", []string{pair.ID}},
		{"pairdup", []string{standaloneAsset.ID}},
	} {
		raw := collapsed(`"syntax":"advanced","text":"tag:` + tc.tag + `",`)
		page := storetest.BrowsePhotoPage(t, s, raw)
		require.Equal(t, int64(len(tc.want)), page.Total, tc.tag)
		require.Equal(t, tc.want, rowIDs(page.Items), tc.tag)
	}
}

func checkPhotoBrowseSavedDuplicateScope(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for _, scope := range []string{"excluded", "hidden"} {
		t.Run(scope, func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			hash := storetest.BrowseHash("saved-duplicate-scope")
			older := storetest.BrowsePhotoNode(t, s, "older.jpg", hash, "image/jpeg")
			included := storetest.BrowsePhotoNode(t, s, "included.jpg", hash, "image/jpeg")
			storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, older.ID)
			asset := storetest.MustAssetOf(t, s, older.ID)
			var err error
			if scope == "hidden" {
				require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
				_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
			} else {
				_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
			}
			require.NoError(t, err)
			storetest.BrowsePhotoMetadata(t, s, included, "duplicate-camera", storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Camera A")))
			definition := `{"syntax":"advanced","text":"camera:\"Camera A\"","filters":{"collapse_duplicates":true}}`
			mustSavedQuery(t, s, "Photo duplicates", []byte(definition))
			for _, raw := range []string{definition, `{"syntax":"advanced","text":"saved:\"Photo duplicates\""}`} {
				page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, raw), Facets: []string{"camera", "lens"}}, nil)
				require.Len(t, page.Items, 1, raw)
				require.Equal(t, included.ID, page.Items[0].NodeID, raw)
				require.Equal(t, int64(1), *page.Facets[0].Total, raw)
			}
			if scope == "hidden" {
				page, err := s.ListPhotoAssets(storetest.UnlockedContext(ctx, t, s, "correct"), photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"saved:\"Photo duplicates\""}`), Hidden: true}, nil)
				require.NoError(t, err)
				require.Len(t, page.Items, 1)
				require.Equal(t, older.ID, page.Items[0].NodeID)
			}
			compiled := storetest.CompileFixtureQuery(t, s, `saved:"Photo duplicates"`, query.Filters{})
			require.Equal(t, []int64{older.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""),
				"document queries retain the %s photo as their duplicate representative", scope)
		})
	}
}

func TestSnapshotRejectsPhotoSorts(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for _, populated := range []bool{false, true} {
		if populated {
			storetest.BrowsePhotoNode(t, s, "sort.jpg", storetest.BrowseHash("sort-rejection"), "image/jpeg")
		}
		for _, field := range []string{"capture_time", "import_time", "added_time"} {
			value := storetest.SnapshotTestQuery(t, sprintfPhotoSort(field, "asc"))
			_, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: value})
			require.ErrorContains(t, err, fmt.Sprintf("sort %q is only supported in Photos", field))
			saved := mustSavedQuery(t, s, fmt.Sprintf("%s-%t", field, populated), []byte(sprintfPhotoSort(field, "asc")))
			options := querystore.DefaultSnapshotMaterializeOptions()
			options.SavedQuery = &querystore.SavedQuerySnapshotInput{ID: saved.ID, ExpectedRevision: saved.Revision}
			_, err = s.BuildQuerySnapshot(t.Context(), querystore.SnapshotRequest{}, options)
			require.ErrorContains(t, err, fmt.Sprintf("sort %q is only supported in Photos", field))
		}
	}
}

func TestPhotoBrowseCaptureTimeTolerance(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for i, stamp := range []string{"2024-01-02T3", "2024-01-02T3:04", "2024-01-02T3:04:05", "2024-01-02T3:04:05.123", "2024-01-02T03:04:05", "2024-01-02T03:04:05"} {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("tolerant-%d.jpg", i), storetest.BrowseHash(fmt.Sprintf("tolerant-%d", i)), "image/jpeg")
		precision := []document.SourceMetadataTimestampPrecision{document.SourceMetadataPrecisionHour, document.SourceMetadataPrecisionMinute, document.SourceMetadataPrecisionSecond, document.SourceMetadataPrecisionFraction, document.SourceMetadataPrecisionSecond, document.SourceMetadataPrecisionSecond}[i]
		value := storetest.PhotoTimestamp(stamp, stamp, precision, document.SourceMetadataTimezoneOmitted, "")
		if i >= 4 {
			// Source metadata can retain unreadable text without claiming a normalized timestamp.
			value = storetest.PhotoString("unreadable date")
		}
		storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprintf("tolerant-fields-%d", i),
			storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", value))
	}
	storetest.BrowsePhotoNode(t, s, "absent.jpg", storetest.BrowseHash("tolerant-absent"), "image/jpeg")
	for _, direction := range []string{"asc", "desc"} {
		request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, sprintfPhotoSort("capture_time", direction)), PageSize: 2}
		var boundary *photostore.PhotoBrowsePosition
		seen := map[string]bool{}
		missing := 0
		previousKey := ""
		for {
			page := storetest.MustBrowse(t, s, request, boundary)
			require.Equal(t, int64(7), page.Total)
			for _, row := range page.Items {
				require.False(t, seen[row.AssetID])
				seen[row.AssetID] = true
				if row.Position.Missing {
					missing++
				} else {
					require.Zero(t, missing)
					if previousKey != "" {
						if direction == "asc" {
							require.LessOrEqual(t, previousKey, row.Position.Key)
						} else {
							require.GreaterOrEqual(t, previousKey, row.Position.Key)
						}
					}
					previousKey = row.Position.Key
				}
				if row.Name == "tolerant-2.jpg" {
					require.Equal(t, "2024-01-02T3:04:05", *row.Fields.CaptureTime)
					require.Equal(t, "2024-01-02T03:04:05.000000000", row.Position.Key)
				}
				if row.Name == "tolerant-4.jpg" {
					require.Nil(t, row.Fields.CaptureTime)
				}
			}
			if page.Next == nil {
				break
			}
			boundary = page.Next
		}
		require.Len(t, seen, 7)
		require.Equal(t, 3, missing)
	}
	for _, raw := range []string{`{"filters":{"capture_after":"2024-01-02","capture_before":"2024-01-03"}}`, `{"syntax":"advanced","text":"capture_after:2024-01-02 AND capture_before:2024-01-03"}`} {
		page := storetest.BrowsePhotoPage(t, s, raw)
		require.Equal(t, int64(4), page.Total)
		for _, row := range page.Items {
			require.NotContains(t, []string{"tolerant-4.jpg", "tolerant-5.jpg", "absent.jpg"}, row.Name)
		}
	}
}

func checkPhotoBrowsePreviewStates(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	node := storetest.BrowsePhotoNode(t, s, "previews.jpg", storetest.BrowseHash("preview-source"), "image/jpeg")
	recipe := storetest.VisualPreviewRecipe()
	recipe.MaxEdgePixels = 512
	canonical := storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.BrowseHash("preview-output"), 9, recipe)
	ready, err := s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, canonical, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	failedRecipe := recipe
	failedRecipe.MaxEdgePixels = 2560
	failed, err := s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, terminalVisualPreviewWithRecipe(t, node.BlobHash, failedRecipe, document.VisualPreviewFailed, "decode_failed"), nil)
	require.NoError(t, err)
	unsupported, err := s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, terminalVisualPreviewWithRecipe(t, node.BlobHash, storetest.VisualPreviewRecipe(), document.VisualPreviewUnsupported, "unsupported_media_type"), nil)
	require.NoError(t, err)
	video := storetest.BrowsePhotoNode(t, s, "clip.mp4", storetest.BrowseHash("preview-video"), "video/mp4")
	storedVideo := storetest.BrowsePhotoNode(t, s, "poster.mp4", storetest.BrowseHash("preview-video-poster"), "video/mp4")
	videoCanonical := storetest.ReadyVisualPreviewWithRecipe(t, storedVideo.BlobHash, storetest.BrowseHash("preview-video-output"), 9, recipe)
	_, err = s.PublishVisualPreviewGeneration(t.Context(), storedVideo.CurrentVersionID, videoCanonical, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	unprocessed := storetest.BrowsePhotoNode(t, s, "pending.jpg", storetest.BrowseHash("preview-pending"), "image/jpeg")
	replacedVideo := storetest.BrowsePhotoNode(t, s, "replaced.mp4", storetest.BrowseHash("preview-video-replaced"), "video/mp4")
	storetest.MustReplace(t, s, replacedVideo.ID, replacedVideo.Revision, storetest.BrowseHash("preview-video-replaced-jpeg"), 20, "image/jpeg")
	request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Recipes: map[string]string{"grid": ready.RecipeFingerprint, "fit": failed.RecipeFingerprint, "large": unsupported.RecipeFingerprint}}
	page := storetest.MustBrowse(t, s, request, nil)
	require.Len(t, page.Items, 5)
	byName := make(map[string]photostore.PhotoBrowseRow, len(page.Items))
	for _, item := range page.Items {
		byName[item.Name] = item
	}
	require.Equal(t, "ready", byName[node.Name].Previews["grid"].State)
	require.Equal(t, "failed", byName[node.Name].Previews["fit"].State)
	require.Equal(t, "unsupported", byName[node.Name].Previews["large"].State)
	require.Equal(t, "unsupported", byName[video.Name].Previews["grid"].State)
	require.Equal(t, "unsupported", byName[video.Name].Previews["fit"].State)
	require.Equal(t, "unsupported", byName[video.Name].Previews["large"].State)
	require.Equal(t, "ready", byName[storedVideo.Name].Previews["grid"].State)
	require.Equal(t, "unsupported", byName[storedVideo.Name].Previews["fit"].State)
	require.Equal(t, "unsupported", byName[storedVideo.Name].Previews["large"].State)
	require.Equal(t, "missing", byName[unprocessed.Name].Previews["grid"].State)
	require.Equal(t, photostore.PhotoKindVideo, byName[replacedVideo.Name].Kind)
	require.Equal(t, "image/jpeg", byName[replacedVideo.Name].MediaType)
	targets, err := s.MissingPhotoVisualPreviewTargetsAfter(t.Context(), ready.RecipeFingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, unprocessed.CurrentVersionID, targets[0].VersionID)
	require.Equal(t, "unsupported", byName[replacedVideo.Name].Previews["grid"].State)
	require.Equal(t, "missing", byName[replacedVideo.Name].Previews["fit"].State)
	require.Equal(t, "missing", byName[replacedVideo.Name].Previews["large"].State)
}

func checkPhotoPreviewGenerationBinding(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "bound.jpg", storetest.BrowseHash("bound-source"), "image/jpeg")
	asset := storetest.MustAssetOf(t, s, node.ID)
	generation, err := s.PublishVisualPreviewGeneration(ctx, node.CurrentVersionID, storetest.ReadyVisualPreview(t, node.BlobHash, storetest.BrowseHash("bound-output"), 9), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	view, err := s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", "")
	require.NoError(t, err)
	require.Equal(t, generation.Checksum, view.Generation.Checksum)
	other := storetest.BrowsePhotoNode(t, s, "other.jpg", storetest.BrowseHash("other-source"), "image/jpeg")
	otherAsset := storetest.MustAssetOf(t, s, other.ID)
	_, err = s.PhotoVisualPreviewByGeneration(ctx, otherAsset.ID, generation.GenerationID, "", "")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	storetest.MustReplace(t, s, node.ID, node.Revision, storetest.BrowseHash("replacement-source"), 20, "image/jpeg")
	_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", "")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	asset = storetest.MustAsset(t, s, asset.ID)
	mustExclude(t, s, asset.ID, asset.Revision)
	_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", "")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPhotoQueryUsesCompiledPopulation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "Synthetic photo collection")
	node := storetest.MustIngestExact(t, s, run, s.RootID(), "collected.jpg", storetest.BrowseHash("collected-photo"), 20, "image/jpeg", "collected.jpg", "")
	_, err := s.SetCollectionLabel(ctx, run.ID(), 1, new("Synthetic photo collection"))
	require.NoError(t, err)
	tag := storetest.MustTag(t, s, "photo-selection")
	storetest.MustAssignTag(t, s, tag.ID, node.ID, node.Revision)
	storetest.SeedCompiledLegacyText(t, s, node, "synthetic cobalt landscape")
	storetest.BrowsePhotoMetadata(t, s, node, "collected-fields", storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Synthetic Camera")), storetest.PhotoMetadataField("image.exif.iso", "image.exif", "ISO", storetest.PhotoInteger(400)), storetest.PhotoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", storetest.PhotoString("0")), storetest.PhotoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", storetest.PhotoString("179")))
	mustSavedQuery(t, s, "Photo source", []byte(`{"filters":{"cameras":["Synthetic Camera"]}}`))
	mustSavedQuery(t, s, "Nested photo source", []byte(`{"syntax":"advanced","text":"saved:\"Photo source\""}`))
	queryValue := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"saved:\"Nested photo source\" AND tag:photo-selection AND collection:\"Synthetic photo collection\" AND cobalt AND iso:400 AND gps:\"-1,170,1,-170\""}`)
	compiled, err := s.CompileQuery(ctx, queryValue)
	require.NoError(t, err)
	require.Len(t, compiled.Dependencies, 4)
	page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: queryValue}, nil)
	require.Equal(t, int64(1), page.Total)
	require.Equal(t, node.ID, page.Items[0].NodeID)
	snapshot, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: queryValue})
	require.NoError(t, err)
	require.Len(t, snapshot.Rows, 1)
	require.Equal(t, node.ID, snapshot.Rows[0].NodeID)
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"iso_min":401}}`).Total)
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"gps_bounds":{"south":"-1","west":"-170","north":"1","east":"170"}}}`).Total)
}

func checkPhotoBrowseCurrentLiveMembers(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "current.jpg", storetest.BrowseHash("current-a"), "image/jpeg")
	originalVersion := node.CurrentVersionID
	storetest.BrowsePhotoMetadata(t, s, node, "current-fields-a", storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("A")))
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.BrowseHash("current-b"), 20, "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, node, "current-fields-b", storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("B")))
	replacementVersion := node.CurrentVersionID
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"cameras":["A"]}}`).Total)
	require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, s, `{"filters":{"cameras":["B"]}}`).Total)
	node, _, _, err := s.RevertContent(ctx, node.ID, node.Revision, originalVersion)
	require.NoError(t, err)
	require.NotEqual(t, originalVersion, node.CurrentVersionID)
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"cameras":["B"]}}`).Total)
	require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, s, `{"filters":{"cameras":["A"]}}`).Total)
	storetest.MustPrune(t, s, node.ID, node.Revision, store.VersionPruneSelector{VersionIDs: []string{replacementVersion}})
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"cameras":["B"]}}`).Total)
	node = storetest.MustNode(t, s, node.ID)
	directory := storetest.MustDir(t, s, s.RootID(), "Trashed photos")
	storetest.MustMove(t, s, node.ID, directory.ID, node.Name, node.Revision)
	directory = storetest.MustNode(t, s, directory.ID)
	storetest.MustTrash(t, s, directory.ID, directory.Revision)
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{}`).Total)
}

func checkPhotoBrowseDisplayAuthorityAndRotation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)

	raw := storetest.BrowsePhotoNode(t, s, "display.raw", storetest.BrowseHash("display-raw"), "image/x-canon-cr2")
	storetest.DetachEnrolledImage(t, s, raw)
	jpeg := storetest.BrowsePhotoNode(t, s, "display.jpg", storetest.BrowseHash("display-jpeg"), "image/jpeg")
	jpegAsset := storetest.MustAssetOf(t, s, jpeg.ID)
	storetest.MustDetach(t, s, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	asset := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	asset = storetest.MustAttach(t, s, asset.ID, asset.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rotation: new(90)}}})
	compact := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Recipes: map[string]string{"grid": "grid"}}, nil)
	require.Len(t, compact.Items, 1)
	require.Equal(t, 90, compact.Items[0].Rotation)
	page := storetest.BrowsePhotoPage(t, s, `{}`)
	require.Equal(t, raw.ID, page.Items[0].NodeID)
	require.Equal(t, raw.CreatedAt, page.Items[0].ImportTime)
	mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image")})
	page = storetest.BrowsePhotoPage(t, s, `{}`)
	require.Equal(t, jpeg.ID, page.Items[0].NodeID)
	require.Equal(t, jpeg.CreatedAt, page.Items[0].ImportTime)
	compact = storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Recipes: map[string]string{"grid": "grid"}}, nil)
	require.Equal(t, 0, compact.Items[0].Rotation)
	asset = storetest.MustAsset(t, s, asset.ID)
	rawID := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).ID
	asset = storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &rawID)
	require.Equal(t, raw.ID, storetest.BrowsePhotoPage(t, s, `{}`).Items[0].NodeID)
	asset = storetest.MustDetach(t, s, asset.ID, asset.Revision, rawID, photostore.PhotoDetachOptions{})
	require.Equal(t, jpeg.ID, storetest.BrowsePhotoPage(t, s, `{}`).Items[0].NodeID)
	jpegID := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage).ID
	storetest.MustDetach(t, s, asset.ID, asset.Revision, jpegID, photostore.PhotoDetachOptions{})
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{}`).Total)
}

func checkPhotoBrowseReadSnapshot(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "snapshot.jpg", storetest.BrowseHash("snapshot-source"), "image/jpeg")
	canonicalA := storetest.PhotoCanonical(t, storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("A")))
	canonicalB := storetest.PhotoCanonical(t, storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("B")))
	storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.BrowseHash("snapshot-a"), canonicalA)
	done := make(chan error, 1)
	go func() {
		for i := range 30 {
			canonical, fingerprint := canonicalA, storetest.BrowseHash("snapshot-a")
			if i%2 == 0 {
				canonical, fingerprint = canonicalB, storetest.BrowseHash("snapshot-b")
			}
			if _, err := s.PublishSourceMetadata(ctx, node.BlobHash, fingerprint, canonical); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{"filters":{"cameras":["A"]}}`)}
	for range 60 {
		page := storetest.MustBrowse(t, s, request, nil)
		require.Equal(t, int64(len(page.Items)), page.Total)
		if len(page.Items) > 0 {
			require.Equal(t, "A", *page.Items[0].Fields.CameraModel)
		}
	}
	require.NoError(t, <-done)
}

func checkPhotoBrowseLocalCaptureDate(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	for _, tc := range []struct{ name, stamp, offset string }{
		{"january-1.jpg", "2024-01-01T23:30-08:00", "-08:00"},
		{"january-2.jpg", "2024-01-02T00:30+14:00", "+14:00"},
	} {
		node := storetest.BrowsePhotoNode(t, s, tc.name, storetest.BrowseHash(tc.name), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, tc.name, storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal",
			storetest.PhotoTimestamp(tc.stamp, tc.stamp, document.SourceMetadataPrecisionMinute,
				document.SourceMetadataTimezoneOffset, tc.offset)))
	}
	for _, raw := range []string{
		`{"filters":{"capture_after":"2024-01-01","capture_before":"2024-01-02"}}`,
		`{"syntax":"advanced","text":"capture_after:2024-01-01 AND capture_before:2024-01-02"}`,
	} {
		page := storetest.BrowsePhotoPage(t, s, raw)
		require.Len(t, page.Items, 1)
		require.Equal(t, "january-1.jpg", page.Items[0].Name)
	}
	page := storetest.BrowsePhotoPage(t, s, `{"sort":{"field":"capture_time","direction":"asc"}}`)
	require.Equal(t, "january-2.jpg", page.Items[0].Name, "sorting still uses the recorded offset")
}

func checkPhotoBrowseCameraAndLensIgnoreCase(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	node := storetest.BrowsePhotoNode(t, s, "camera.jpg", storetest.BrowseHash("camera-case"), "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, node, "camera-case",
		storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("SONY")),
		storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Straße")))
	for _, raw := range []string{
		`{"filters":{"cameras":["sony"],"lenses":["STRASSE"]}}`,
		`{"syntax":"advanced","text":"camera:sony AND lens:STRASSE"}`,
	} {
		page := storetest.BrowsePhotoPage(t, s, raw)
		require.Len(t, page.Items, 1)
		require.Equal(t, node.ID, page.Items[0].NodeID)
	}
}

func checkPhotoBrowseContinuationRetainsFirstTotal(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for _, tc := range []struct {
		name, query, inserted, next string
	}{
		{"default", `{}`, "c.jpg", "b.jpg"},
		{"name", `{"sort":{"field":"name","direction":"asc"}}`, "aa.jpg", "aa.jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			for _, name := range []string{"a.jpg", "b.jpg"} {
				storetest.BrowsePhotoNode(t, s, name, storetest.BrowseHash(name), "image/jpeg")
			}
			request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, tc.query), PageSize: 1}
			first := storetest.MustBrowse(t, s, request, nil)
			require.Len(t, first.Items, 1)
			require.Equal(t, "a.jpg", first.Items[0].Name)
			require.NotNil(t, first.Next)
			storetest.BrowsePhotoNode(t, s, tc.inserted, storetest.BrowseHash(tc.inserted), "image/jpeg")
			next := storetest.MustBrowse(t, s, request, first.Next)
			require.Len(t, next.Items, 1)
			require.Equal(t, int64(2), next.Total)
			require.Equal(t, tc.next, next.Items[0].Name)
			fresh := storetest.MustBrowse(t, s, request, nil)
			require.Equal(t, int64(3), fresh.Total)
		})
	}
}

func TestPhotoSearchFacetsRespectVisibilityAuthoredAndEmptyValues(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	assertSelectedFacet := func(facet photostore.SnapshotFacet, key string) {
		t.Helper()
		selected := false
		for _, value := range facet.Values {
			if value.Selected {
				selected = true
				require.Equal(t, key, value.Key)
				require.EqualValues(t, 1, value.Count)
			}
		}
		require.True(t, selected, facet.Dimension)
	}
	require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
	for i, rating := range []int{5, 5, 1} {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), storetest.BrowseHash(fmt.Sprint("scope", i)), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprint("scope", i), storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Canon")))
		asset := storetest.MustAssetOf(t, s, node.ID)
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(rating), Flag: new("pick"), Label: new("red")}}})
		if i == 1 {
			storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
		}
	}
	mustSavedQuery(t, s, "Rated harbor", []byte(`{"syntax":"advanced","text":"harbor AND rating:5 AND flag:pick AND label:red","filters":{"collapse_duplicates":true}}`))
	unlocked := storetest.UnlockedContext(ctx, t, s, "correct")
	for _, hidden := range []bool{false, true} {
		for _, field := range []string{"name", "relevance"} {
			for i, raw := range []string{
				`{"filters":{"rating_min":5,"rating_max":5,"flags":["pick"],"labels":["red"]}}`,
				`{"syntax":"advanced","text":"saved:\"Rated harbor\""}`,
			} {
				value := storetest.SnapshotTestQuery(t, raw)
				value.Sort.Field = field
				request := photostore.PhotoBrowseRequest{Query: value, Hidden: hidden, Facets: []string{"camera", "rating", "flag", "label"}}
				page, err := s.ListPhotoAssets(unlocked, request, nil)
				require.NoError(t, err)
				require.Equal(t, int64(1), page.Total)
				require.Len(t, page.Items, 1)
				require.Len(t, page.Facets, 4)
				require.Equal(t, int64(1), *page.Facets[0].Total)
				require.Equal(t, int64(1), page.Facets[0].Values[0].Count)
				if i == 0 && !hidden && field == "name" {
					for dimension, key := range map[string]string{"rating": "5", "flag": "pick", "label": "red"} {
						assertSelectedFacet(storetest.FacetByDimension(t, querystore.SnapshotProjection{Facets: page.Facets}, dimension), key)
					}
				}
			}
		}
	}
	unratedNode := storetest.BrowsePhotoNode(t, s, "unrated.jpg", storetest.BrowseHash("unrated-facets"), "image/jpeg")
	unratedAsset := storetest.MustAssetOf(t, s, unratedNode.ID)
	unratedQuery := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"filters":{"asset_ids":[%q],"rating_min":0,"rating_max":0,"flags":[""],"labels":[""]}}`, unratedAsset.ID))
	unrated, err := s.ListPhotoAssets(unlocked, photostore.PhotoBrowseRequest{Query: unratedQuery, Facets: []string{"rating", "flag", "label"}}, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, unrated.Total)
	require.Len(t, unrated.Facets, 3)
	expectedKeys := map[string]string{"rating": "0", "flag": "none", "label": "none"}
	for _, facet := range unrated.Facets {
		assertSelectedFacet(facet, expectedKeys[facet.Dimension])
	}
	require.NoError(t, s.LockPhotoHidden(ctx))
	_, err = s.ListPhotoAssets(unlocked, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Hidden: true, Facets: []string{"camera"}}, nil)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
}

func TestPhotoBrowseRelevanceWithSharedPredicates(t *testing.T) {
	t.Parallel()
	s, _, _, profile := storetest.CollectionCoverageFixture(t, 0)
	hash := storetest.BrowseHash("harbor-duplicate")
	complete := storetest.BrowsePhotoNode(t, s, "harbor-complete.jpg", hash, "image/jpeg")
	partial := storetest.BrowsePhotoNode(t, s, "harbor-partial.jpg", hash, "image/jpeg")
	storetest.BrowsePhotoNode(t, s, "harbor-unprocessed.jpg", storetest.BrowseHash("harbor-unique"), "image/jpeg")
	storetest.CollectionCoveragePublish(t, s, complete, profile, "complete")
	storetest.CollectionCoveragePublish(t, s, partial, profile, "partial")
	for _, tc := range []struct {
		name    string
		filters string
		want    []string
	}{
		{"duplicates", `{"has_duplicates":true}`, []string{complete.Name, partial.Name}},
		{"coverage", `{"text_coverage":["complete"]}`, []string{complete.Name}},
		{"both", `{"has_duplicates":true,"text_coverage":["complete"]}`, []string{complete.Name}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{
				Query:    storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","filters":`+tc.filters+`,"sort":{"field":"relevance","direction":"desc"}}`),
				Coverage: photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
			}, nil)
			require.Equal(t, int64(len(tc.want)), page.Total)
			names := make([]string, len(page.Items))
			for i, item := range page.Items {
				names[i] = item.Name
			}
			require.ElementsMatch(t, tc.want, names)
		})
	}
}

func TestPhotoLexicalActiveHeads(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.BrowsePhotoNode(t, s, "holiday.jpg", storetest.BrowseHash("holiday"), "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, node, "one", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Canon")), storetest.PhotoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", storetest.PhotoString("48.8566")), storetest.PhotoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", storetest.PhotoString("2.3522")))
	locationPage := storetest.BrowsePhotoPage(t, s, `{"text":"Paris","sort":{"field":"relevance"}}`)
	require.Equal(t, int64(1), locationPage.Total)
	label := *locationPage.Items[0].Fields.LocationLabel
	require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, s, fmt.Sprintf(`{"filters":{"locations":[%q]}}`, label)).Total)
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"locations":["Paris"]}}`).Total)
	require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, s, `{"text":"Canon","sort":{"field":"relevance"}}`).Total)
	value := storetest.SnapshotTestQuery(t, `{"text":"Canon"}`)
	snapshot, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Empty(t, snapshot.Rows)
	hits, _, err := s.SearchPageWithOptions(t.Context(), "Canon", 50, querystore.SearchOptions{})
	require.NoError(t, err)
	require.Empty(t, hits)
	storetest.BrowsePhotoMetadata(t, s, node, "two", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Nikon")))
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{"text":"Canon","sort":{"field":"relevance"}}`).Total)
	require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, s, `{"text":"Nikon","sort":{"field":"relevance"}}`).Total)
}

func TestPhotoYearFacetSelectionRequiresWholeYear(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		after, before string
		selected      bool
	}{
		{"2024-01-01", "2025-01-01", true}, {"2024-01-01", "2024-06-01", false}, {"2024-01-01", "", false}, {"9999-01-01", "", true},
	} {
		value := storetest.SnapshotTestQuery(t, `{}`)
		value.Filters.CaptureAfter, value.Filters.CaptureBefore = tc.after, tc.before
		require.Equal(t, tc.selected, querystore.SnapshotFacetSelected(value, "year")[tc.after[:4]])
	}
}

func TestPhotoRankingRetainedContentEvidence(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"legacy", "active_generation"} {
		t.Run(source, func(t *testing.T) {
			s, _ := storetest.NewRenditionCatalogFixture(t)
			profile := storetest.CatalogProcessingProfile(t, false)
			var nodes []corestore.Node
			for i := range 2 {
				node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("retained-%d.jpg", i), storetest.BrowseHash(fmt.Sprint("retained", i)), "image/jpeg")
				nodes = append(nodes, node)
				text := "harbor " + strings.Repeat("filler ", 39)
				if i == 1 {
					text = strings.Repeat("harbor ", 20) + strings.Repeat("filler ", 20)
				}
				if source == "legacy" {
					require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: text}))
					storetest.MustExec(t, s.DB, `INSERT INTO text_searchable_versions(version_id) VALUES(?)`, node.CurrentVersionID)
				} else {
					build := storetest.LexicalSearchBuild(s, profile, storetest.BrowseHash(fmt.Sprint("retained-build", i)), text)
					build.SourceSHA256 = node.BlobHash
					require.NoError(t, s.StageRenditionBuild(t.Context(), build))
					attachment := processingstore.RenditionAttachmentRecord{ID: storetest.BrowseHash(fmt.Sprint("retained-attachment", i)), VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
					require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, storetest.EmbeddingCatalogTime, storetest.BrowseHash(fmt.Sprint("retained-generation", i))))
				}
			}
			filename := storetest.BrowsePhotoNode(t, s, "harbor.jpg", storetest.BrowseHash("retained-filename"), "image/jpeg")
			request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{"text":"harbor","sort":{"field":"relevance","direction":"desc"}}`), PageSize: 1}
			metadata := storetest.BrowsePhotoNode(t, s, "metadata.jpg", storetest.BrowseHash("retained-metadata"), "image/jpeg")
			storetest.BrowsePhotoMetadata(t, s, metadata, "retained-metadata-fields", storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("harbor")))
			expected := []int64{filename.ID, metadata.ID, nodes[1].ID, nodes[0].ID}
			request.PageSize = len(expected)
			page := storetest.MustBrowse(t, s, request, nil)
			require.Equal(t, int64(4), page.Total)
			require.Len(t, page.Items, len(expected))
			require.Nil(t, page.Next)
			for i, id := range expected {
				require.Equal(t, id, page.Items[i].NodeID)
			}
			if source == "active_generation" {
				request.Coverage = photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: storetest.BrowseHash("other-profile")}
				page := storetest.MustBrowse(t, s, request, nil)
				require.Equal(t, int64(2), page.Total)
			}
		})
	}
	t.Run("sibling authored evidence outranks retained content and technical metadata", func(t *testing.T) {
		s, _ := storetest.NewRenditionCatalogFixture(t)
		asset := storetest.AuthoredPair(t, s)
		mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image")})
		display := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: display.ID, Revision: display.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("harbor")}}})
		content := storetest.BrowsePhotoNode(t, s, "retained.cr2", storetest.BrowseHash("retained raw"), "application/octet-stream")
		retained := storetest.MustPromote(t, s, content.ID, nil, photostore.PhotoRoleRAW, "")
		require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: content.BlobHash, Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "harbor"}))
		storetest.MustExec(t, s.DB, `INSERT INTO text_searchable_versions(version_id) VALUES(?)`, content.CurrentVersionID)
		page := storetest.BrowsePhotoPage(t, s, `{"text":"harbor","filters":{"extensions":["cr2"]},"sort":{"field":"relevance","direction":"desc"}}`)
		require.Equal(t, []string{asset.ID, retained.ID}, []string{page.Items[0].AssetID, page.Items[1].AssetID})
		raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: raw.ID, Revision: raw.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("mountain")}}})
		node := storetest.BrowsePhotoNode(t, s, "plain.jpg", storetest.BrowseHash("technical-mountain"), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, "technical-mountain", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("mountain mountain mountain")))
		page = storetest.BrowsePhotoPage(t, s, `{"text":"mountain","sort":{"field":"relevance","direction":"desc"}}`)
		require.Len(t, page.Items, 2)
		require.Equal(t, asset.ID, page.Items[0].AssetID)
	})
}

func TestPhotoFacetRawOperandsAndBudgets(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	raw := strings.Repeat("ß", 200)
	var invalidAssetID string
	var assetIDs []string
	var nodes []corestore.Node
	for i, model := range []string{raw, strings.Repeat("ss", 200)} {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("raw-operand-%d.jpg", i), storetest.BrowseHash(fmt.Sprint("raw-operand", i)), "image/jpeg")
		nodes = append(nodes, node)
		asset := storetest.MustAssetOf(t, s, node.ID)
		assetIDs = append(assetIDs, asset.ID)
		date := "2024-02-01"
		if i == 1 {
			date = "2024-08-01"
			asset := storetest.MustAssetOf(t, s, node.ID)
			invalidAssetID = asset.ID
		}
		storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprint("raw-operand", i), storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString(model)), storetest.PhotoMetadataField("image.exif.lens_make", "image.exif", "LensMake", storetest.PhotoString(model)), storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString(model)), storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(date, date, document.SourceMetadataPrecisionDate, document.SourceMetadataTimezoneOmitted, "")))
	}
	oversized := strings.Repeat("x", 300)
	node := storetest.BrowsePhotoNode(t, s, "oversized.jpg", storetest.BrowseHash("oversized"), "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, node, "oversized", storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString(oversized)), storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp("2025-01-01", "2025-01-01", document.SourceMetadataPrecisionDate, document.SourceMetadataTimezoneOmitted, "")))
	value := storetest.SnapshotTestQuery(t, `{}`)
	page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value, Facets: []string{"camera", "year", "lens"}}, nil)
	facets := page.Facets
	require.Equal(t, photostore.SnapshotFacetValue{Key: raw, Label: raw, Count: 2}, facets[0].Values[0])
	require.Equal(t, int64(3), *facets[1].Total)
	require.Equal(t, []photostore.SnapshotFacetValue{{Key: raw, Label: raw, Count: 2}}, facets[2].Values)
	require.Equal(t, int64(3), *facets[2].Total)
	require.Equal(t, int64(1), *facets[2].Missing)
	page = storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value, Facets: []string{"camera"}}, nil)
	require.Equal(t, int64(2), page.Facets[0].Values[0].Count)
	require.Equal(t, raw, page.Facets[0].Values[0].Key)
	require.Equal(t, photostore.SnapshotFacetValue{Key: oversized, Label: oversized, Count: 1}, page.Facets[0].Values[1])
	require.Zero(t, *page.Facets[0].Missing)
	options := querystore.DefaultSnapshotMaterializeOptions()
	options.FacetMemberLimit = 1
	facets, err := querystore.MaterializeSharedPhotoFacets(t.Context(), s.DB, storetest.MustPhotoCompiled(t, s, value), "", photostore.CoverageSelection{}, []string{"camera", "year"}, options)
	require.NoError(t, err)
	require.False(t, facets[0].Available)
	require.Equal(t, "member_budget_exceeded", facets[0].Reason)
	options.FacetMemberLimit = 100
	options.MaxSerializedBytes = 1
	facets, err = querystore.MaterializeSharedPhotoFacets(t.Context(), s.DB, storetest.MustPhotoCompiled(t, s, value), "", photostore.CoverageSelection{}, []string{"camera", "year"}, options)
	require.NoError(t, err)
	require.Equal(t, "byte_budget_exceeded", facets[0].Reason)
	require.Equal(t, int64(2), storetest.BrowsePhotoPage(t, s, fmt.Sprintf(`{"filters":{"cameras":[%q]}}`, raw)).Total)
	for _, tc := range []struct{ dimension, filter string }{{"camera", "cameras"}, {"lens", "lenses"}} {
		selected := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"filters":{"asset_ids":[%q],%q:[%q]}}`, invalidAssetID, tc.filter, raw))
		page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: selected, Facets: []string{tc.dimension}}, nil)
		facets := page.Facets
		require.Equal(t, photostore.SnapshotFacetValue{Key: raw, Label: raw, Count: 1, Selected: true}, facets[0].Values[0])
		require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, s, fmt.Sprintf(`{"filters":{"asset_ids":[%q],%q:[%q]}}`, invalidAssetID, tc.filter, facets[0].Values[0].Key)).Total)
	}
	for _, name := range []string{"First album", "Second album"} {
		album := mustCreatePhotoSet(t, s, name)
		mustChangeMembers(t, s, album.ID, album.Revision, true, photostore.PhotoSetSelection{AssetIDs: assetIDs})
	}
	deletedOnly := storetest.MustAssetOf(t, s, node.ID)
	deletedAlbum := mustCreatePhotoSet(t, s, "Deleted album")
	deletedAlbum = mustChangeMembers(t, s, deletedAlbum.ID, deletedAlbum.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{assetIDs[0], deletedOnly.ID}})
	_, err = s.DeletePhotoSet(t.Context(), deletedAlbum.ID, deletedAlbum.Revision)
	require.NoError(t, err)
	unassignedNode := storetest.BrowsePhotoNode(t, s, "unassigned.jpg", storetest.BrowseHash("unassigned"), "image/jpeg")
	unassigned := storetest.MustAssetOf(t, s, unassignedNode.ID)
	budgetQuery := storetest.SnapshotTestQuery(t, `{}`)
	for _, tc := range []struct {
		name     string
		assetIDs []string
		limit    int64
		missing  int64
	}{
		{"live albums", assetIDs, 4, 0},
		{"deleted album members", append(slices.Clone(assetIDs), deletedOnly.ID), 5, 1},
		{"photos without albums", append(slices.Clone(assetIDs), deletedOnly.ID, unassigned.ID), 6, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budgetQuery.Filters.AssetIDs = tc.assetIDs
			compiled := storetest.MustPhotoCompiled(t, s, budgetQuery)
			options := querystore.DefaultSnapshotMaterializeOptions()
			options.FacetMemberLimit = tc.limit - 1
			for _, dimensions := range [][]string{{"camera"}, {"camera", "set"}, {"set", "camera"}, {"camera", "lens", "year", "location", "set"}} {
				facets, err := querystore.MaterializePhotoFacets(t.Context(), s.DB, compiled, "", photostore.CoverageSelection{}, dimensions, options, new(int64))
				require.NoError(t, err)
				require.Len(t, facets, len(dimensions))
				for i, facet := range facets {
					require.Equal(t, dimensions[i], facet.Dimension)
					if facet.Dimension == "set" {
						require.False(t, facet.Available)
						require.Equal(t, "member_budget_exceeded", facet.Reason)
					} else {
						require.True(t, facet.Available, dimensions)
						require.Equal(t, int64(len(tc.assetIDs)), *facet.Total)
					}
				}
			}
			options.FacetMemberLimit = tc.limit
			facets, err := querystore.MaterializePhotoFacets(t.Context(), s.DB, compiled, "", photostore.CoverageSelection{}, []string{"set"}, options, new(int64))
			require.NoError(t, err)
			require.True(t, facets[0].Available)
			require.Equal(t, int64(len(tc.assetIDs)), *facets[0].Total)
			require.Equal(t, tc.missing, *facets[0].Missing)
			require.Len(t, facets[0].Values, 2)
			for _, value := range facets[0].Values {
				require.Equal(t, int64(2), value.Count)
			}
		})
	}
	budgetQuery.Filters.AssetIDs = assetIDs[:1]
	albums := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: budgetQuery, Facets: []string{"set"}}, nil)
	require.Equal(t, int64(1), *albums.Facets[0].Total)
	require.Len(t, albums.Facets[0].Values, 2)
	require.Equal(t, int64(1), albums.Facets[0].Values[0].Count)
	require.Zero(t, *albums.Facets[0].Missing)
	for i, camera := range []string{"SONY", "Sony"} {
		storetest.BrowsePhotoMetadata(t, s, nodes[i], fmt.Sprint("selected-camera", i),
			storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString(camera)),
			storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("sony")))
	}
	selected := storetest.SnapshotTestQuery(t, `{"filters":{"cameras":["SoNy"]}}`)
	selected.Filters.AssetIDs = assetIDs
	page = storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: selected, Facets: []string{"camera"}}, nil)
	require.Equal(t, int64(2), page.Total)
	require.Equal(t, []photostore.SnapshotFacetValue{{Key: "SONY", Label: "SONY", Count: 2, Selected: true}}, page.Facets[0].Values)
	require.Equal(t, int64(2), *page.Facets[0].Total)
	require.Zero(t, *page.Facets[0].Missing)
}

func TestPhotoRankedCaptureTimeTies(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	var expected []string
	for i, stamp := range []string{"2023-01-01T12:00:00", "2024-01-01T12:00:00", "2024-01-01T12:00:00", ""} {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("Canon-%d.jpg", i), storetest.BrowseHash(fmt.Sprintf("tie-%d", i)), "image/jpeg")
		if stamp != "" {
			storetest.BrowsePhotoMetadata(t, s, node, strconv.Itoa(i), storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOmitted, "")))
		}
		var id string
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT asset_id FROM photo_files WHERE node_id=?`, node.ID).Scan(&id))
		expected = append(expected, id)
	}
	slices.Sort(expected[1:3])
	expected = []string{expected[1], expected[2], expected[0], expected[3]}
	request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{"text":"Canon","sort":{"field":"relevance","direction":"desc"}}`), PageSize: 2}
	page := storetest.MustBrowse(t, s, request, nil)
	require.Equal(t, int64(4), page.Total)
	require.Nil(t, page.Next)
	_, err := s.ListPhotoAssets(t.Context(), request, &photostore.PhotoBrowsePosition{})
	require.ErrorIs(t, err, corestore.ErrInvalidPhotoCursor)
	actual := []string{page.Items[0].AssetID, page.Items[1].AssetID}
	require.Equal(t, expected[:2], actual)
	request.PageSize = 4
	page = storetest.MustBrowse(t, s, request, nil)
	actual = nil
	for _, row := range page.Items {
		actual = append(actual, row.AssetID)
	}
	require.Equal(t, expected, actual)

	mustTrashAsset(t, s, page.Items[0].AssetID, page.Items[0].Revision)
	request.PageSize = 10
	page = storetest.MustBrowse(t, s, request, nil)
	require.Equal(t, int64(3), page.Total)
	require.Len(t, page.Items, 3)
}

func TestPhotoRankedTotalCountsMatchingPhotosOnce(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	// A photo matching only through its non-display file counts once; a hidden one doesn't count.
	pair := storetest.AlbumAsset(t, s, "paired.jpg")
	raw := storetest.BrowsePhotoNode(t, s, "Canon-paired.cr2", storetest.BrowseHash("paired-raw"), "application/octet-stream")
	jpegFileID := pair.Files[0].ID
	attached := storetest.MustAttach(t, s, pair.ID, pair.Revision, raw.ID, photostore.PhotoRoleRAW, nil)
	// RAW wins the default display; pin the JPEG so Canon lives only in a non-display file.
	storetest.MustSetDisplay(t, s, pair.ID, attached.Revision, &jpegFileID)
	hidden := storetest.AlbumAsset(t, s, "Canon-hidden.jpg")
	storetest.MustExec(t, s.DB, `UPDATE photo_assets SET hidden_at=? WHERE asset_id=?`, "2024-01-01T00:00:00Z", hidden.ID)
	plain := storetest.AlbumAsset(t, s, "Canon-plain.jpg")
	for _, collapse := range []bool{false, true} {
		request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{"text":"Canon","sort":{"field":"relevance","direction":"desc"}}`), PageSize: 10}
		request.Query.Filters.CollapseDuplicates = collapse
		page := storetest.MustBrowse(t, s, request, nil)
		require.Equal(t, int64(2), page.Total)
		require.ElementsMatch(t, []string{pair.ID, plain.ID}, rowIDs(page.Items))
	}
}

// observeMtime records another sighting of the node, with new bytes when hash differs.
func observeMtime(t *testing.T, s *store.Store, run photostore.IngestRun, nodeID int64, hash, mtime string) {
	t.Helper()
	current := storetest.MustNode(t, s, nodeID)
	_, _, err := s.ReplaceContentForIngest(t.Context(), run, nodeID, current.Revision, hash, 20, "image/jpeg", "/shots/photo.jpg", mtime)
	require.NoError(t, err)
}

// revertTo restores an earlier content version of the node and returns the node.
func revertTo(t *testing.T, s *store.Store, nodeID int64, versionID string) corestore.Node {
	t.Helper()
	current := storetest.MustNode(t, s, nodeID)
	node, _, _, err := s.RevertContent(t.Context(), nodeID, current.Revision, versionID)
	require.NoError(t, err)
	return node
}

func photoModifiedTime(t *testing.T, s *store.Store, name string) *string {
	t.Helper()
	for _, item := range storetest.BrowsePhotoPage(t, s, `{}`).Items {
		if item.Name == name {
			return item.FileModifiedTime
		}
	}
	t.Fatalf("photo %q not listed", name)
	return nil
}

func checkPhotoBrowsePlacesUndatedPhotosByFileModifiedTime(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)

	run := storetest.MustIngestRun(t, s, "cli", "wallpapers")
	newer := storetest.IngestMtimePhoto(t, s, run, "newer.jpg", "2020-01-01T00:00:00Z")
	storetest.BrowsePhotoMetadata(t, s, newer, "newer", storetest.EXIFCapture("2024-06-10T12:00:00Z"))
	storetest.IngestMtimePhoto(t, s, run, "wallpaper.jpg", "2024-03-05T10:00:00.5Z")
	older := storetest.IngestMtimePhoto(t, s, run, "older.jpg", "")
	storetest.BrowsePhotoMetadata(t, s, older, "older", storetest.EXIFCapture("2024-01-15T09:00:00Z"))
	storetest.IngestMtimePhoto(t, s, run, "unknown.jpg", "")

	for direction, want := range map[string][]string{
		"desc": {"newer.jpg", "wallpaper.jpg", "older.jpg", "unknown.jpg"},
		"asc":  {"older.jpg", "wallpaper.jpg", "newer.jpg", "unknown.jpg"},
	} {
		request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"sort":{"field":"capture_time","direction":%q}}`, direction)), PageSize: 1}
		var names []string
		var boundary *photostore.PhotoBrowsePosition
		for {
			page := storetest.MustBrowse(t, s, request, boundary)
			for _, item := range page.Items {
				names = append(names, item.Name)
				if item.Name == "wallpaper.jpg" {
					require.NotNil(t, item.FileModifiedTime)
					require.Equal(t, "2024-03-05T10:00:00.5Z", *item.FileModifiedTime)
					require.Nil(t, item.Fields.CaptureTime)
				} else {
					require.Nil(t, item.FileModifiedTime, item.Name)
				}
			}
			if page.Next == nil {
				break
			}
			boundary = page.Next
		}
		require.Equal(t, want, names, direction)
	}

	// The EXIF day beats the mtime day, and an mtime day matches only photos without EXIF.
	page := storetest.BrowsePhotoPage(t, s, `{"filters":{"capture_after":"2024-03-05","capture_before":"2024-03-06"}}`)
	require.Len(t, page.Items, 1)
	require.Equal(t, "wallpaper.jpg", page.Items[0].Name)
	require.Zero(t, storetest.BrowsePhotoPage(t, s, `{"filters":{"capture_after":"2020-01-01","capture_before":"2020-01-02"}}`).Total)
}

func TestPhotoTimelineKeysMatchCaptureTimeKey(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "keys")
	for i, mtime := range []string{"2024-03-05T10:00:00Z", "2024-03-05T10:00:00.5Z", "2024-03-05T10:00:00.123456789Z"} {
		node := storetest.IngestMtimePhoto(t, s, run, fmt.Sprintf("key-%d.jpg", i), mtime)
		precision := "second"
		if strings.Contains(mtime, ".") {
			precision = "fraction"
		}
		var got string
		require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT pl.sort_key FROM photo_timeline pl JOIN photo_files f ON f.file_id=pl.file_id WHERE f.node_id=?", node.ID).Scan(&got))
		require.Equal(t, query.CaptureTimeKey(mtime, precision, "utc", ""), got, mtime)
	}
	zero := storetest.IngestMtimePhoto(t, s, run, "year-zero.jpg", "0000-01-01T00:00:00Z")
	var rows int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM photo_timeline pl JOIN photo_files f ON f.file_id=pl.file_id WHERE f.node_id=?", zero.ID).Scan(&rows))
	require.Zero(t, rows, "year 0000 has no sortable key")
}

func TestPhotoTimelineFollowsTheDisplayedBytes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	earlierStarted := storetest.MustIngestRun(t, s, "cli", "first run")
	laterStarted := storetest.MustIngestRun(t, s, "cli", "second run")
	// Keep the initial binding strictly before later observations, even on a coarse clock.
	earlierStarted.Record.StartedAt = "1999-01-01T00:00:00.000000000Z"
	laterStarted.Record.StartedAt = "1999-01-02T00:00:00.000000000Z"
	node := storetest.IngestMtimePhoto(t, s, laterStarted, "photo.jpg", "2024-03-05T10:00:00Z")
	original := node.CurrentVersionID
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))

	// Seeing the same bytes again never moves the photo, whatever the new mtime or run start order.
	observeMtime(t, s, earlierStarted, node.ID, node.BlobHash, "2024-02-01T10:00:00Z")
	observeMtime(t, s, laterStarted, node.ID, node.BlobHash, "2025-01-01T10:00:00Z")
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))

	// New bytes take their own mtime.
	observeMtime(t, s, laterStarted, node.ID, storetest.BrowseHash("cropped"), "2024-08-09T10:00:00Z")
	require.Equal(t, "2024-08-09T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))

	// Reverting regains the original date, and a chained revert keeps it.
	reverted := revertTo(t, s, node.ID, original)
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))
	observeMtime(t, s, laterStarted, node.ID, storetest.BrowseHash("cropped-again"), "2024-09-09T10:00:00Z")
	revertTo(t, s, node.ID, reverted.CurrentVersionID)
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))

	// Bytes recorded without an mtime stay undated rather than borrowing another version.
	observeMtime(t, s, laterStarted, node.ID, storetest.BrowseHash("no-mtime"), "")
	require.Nil(t, photoModifiedTime(t, s, "photo.jpg"))
}

func TestPhotoTimelineAppliesProvenanceCorrections(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	// Only caller-supplied provenance may be corrected, and a caller-supplied run can ingest the file.
	run, err := s.BeginCallerSuppliedIngest(ctx, "agent", "wallpapers")
	require.NoError(t, err)
	node := storetest.IngestMtimePhoto(t, s, run, "photo.jpg", "2024-03-05T10:00:00Z")
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))
	var identity string
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT identity FROM provenance WHERE node_id=?", node.ID).Scan(&identity))
	current := storetest.MustNode(t, s, node.ID)
	corrected := "2023-11-04T18:22:03Z"
	_, err = s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: current.Revision, SourceKind: "agent", SourceDescription: "correct",
		OriginalPath: "/shots/photo.jpg", OriginalMTime: &corrected, Supersedes: &identity,
	})
	require.NoError(t, err)
	require.Equal(t, corrected, *photoModifiedTime(t, s, "photo.jpg"))
}

// TestPhotoTimelineRebuildsOnceDespiteSharedBlobVersions pins that publishing
// technical metadata and a head for a blob enqueues and rebuilds a node's
// placement once, even when two reverts leave three content_versions rows
// sharing that blob_hash. Without DISTINCT on photo_timeline_technical_insert
// and photo_timeline_head_insert's node_id lookups, each extra content_versions
// row sharing the blob would cause an extra redundant rebuild of the same row;
// this issues exactly the inserts those triggers watch, skipping the rest of
// PublishSourceMetadata (document event invalidation legitimately scales with
// the number of versions, which would otherwise mask the signal).
func TestPhotoTimelineRebuildsOnceDespiteSharedBlobVersions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rebuildChanges := func(t *testing.T, reverts int) int64 {
		t.Helper()
		s := storetest.New(t)
		run := storetest.MustIngestRun(t, s, "cli", "reverts")
		node := storetest.IngestMtimePhoto(t, s, run, "photo.jpg", "2024-03-05T10:00:00Z")
		original := node.CurrentVersionID
		for i := range reverts {
			observeMtime(t, s, run, node.ID, storetest.BrowseHash(fmt.Sprintf("cropped-%d", i)), "2024-08-09T10:00:00Z")
			revertTo(t, s, node.ID, original)
		}
		generationID := peoplestore.SourceMetadataGenerationID(node.BlobHash, "v1", storetest.BrowseHash("fingerprint"), "checksum")
		captureTime := "2024-06-10T12:00:00Z"
		precision, timezone, offset := "second", "utc", ""
		var before int64
		require.NoError(t, s.WriteDB.QueryRowContext(ctx, "SELECT total_changes()").Scan(&before))
		require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO source_metadata_generations(
				generation_id,source_sha256,contract_version,extractor_fingerprint,canonical_json,checksum,created_at
			) VALUES(?,?,'v1',?,'{}','checksum',?)`,
				generationID, node.BlobHash, storetest.BrowseHash("fingerprint"), corestore.NowRFC3339()); err != nil {
				return err
			}
			if _, err := s.InsertPhotoTechnicalMetadataTx(ctx, tx, generationID, photostore.PhotoTechnicalFields{
				CaptureTime: &captureTime, CaptureTimePrecision: &precision,
				CaptureTimeTimezone: &timezone, CaptureTimeOffset: &offset,
			}); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO source_metadata_heads(source_sha256,generation_id,published_at)
				VALUES(?,?,?)`, node.BlobHash, generationID, corestore.NowRFC3339())
			return err
		}))
		var after int64
		require.NoError(t, s.WriteDB.QueryRowContext(ctx, "SELECT total_changes()").Scan(&after))
		var day string
		require.NoError(t, s.DB.QueryRowContext(ctx,
			"SELECT pl.day FROM photo_timeline pl JOIN photo_files f ON f.file_id=pl.file_id WHERE f.node_id=?",
			node.ID).Scan(&day))
		require.Equal(t, "2024-06-10", day)
		return after - before
	}
	// Two reverts leave three content_versions rows sharing the original blob_hash;
	// the write-level cost of placing the node must stay the same regardless.
	require.Equal(t, rebuildChanges(t, 0), rebuildChanges(t, 2))
}

func TestPhotoTimelineRefillsOnRestore(t *testing.T) {
	t.Parallel()

	source := storetest.New(t)
	run := storetest.MustIngestRun(t, source, "cli", "restore")
	dated := storetest.IngestMtimePhoto(t, source, run, "dated.jpg", "2020-01-01T00:00:00Z")
	storetest.BrowsePhotoMetadata(t, source, dated, "dated", storetest.EXIFCapture("2024-06-10T12:00:00Z"))
	storetest.IngestMtimePhoto(t, source, run, "restored.jpg", "2024-03-05T10:00:00Z")
	// A pruned photo keeps no bound mtime in either vault: crop, revert, then drop every prior version.
	pruned := storetest.IngestMtimePhoto(t, source, run, "pruned.jpg", "2024-04-01T10:00:00Z")
	observeMtime(t, source, run, pruned.ID, storetest.BrowseHash("pruned-crop"), "2024-08-09T10:00:00Z")
	revertTo(t, source, pruned.ID, pruned.CurrentVersionID)
	current := storetest.MustNode(t, source, pruned.ID)
	storetest.MustPrune(t, source, pruned.ID, current.Revision, store.VersionPruneSelector{AllPrior: true})

	target := restoredFromExport(t, source)
	for _, name := range []string{"dated.jpg", "restored.jpg", "pruned.jpg"} {
		require.Equal(t, photoModifiedTime(t, source, name), photoModifiedTime(t, target, name), name)
	}
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, target, "restored.jpg"))
}

func TestCaptureDateFilterMatchesPhotosWithoutAPhotoRow(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	dir := storetest.MustDir(t, s, s.RootID(), "Photos")
	// With audit history active, new files are not enrolled as photos, but document queries still match their capture date.
	storetest.SeedInitialAuditAuthority(t, s, dir.ID)
	node := storetest.MustFile(t, s, dir.ID, "audited.jpg", storetest.BrowseHash("audited"), 20, "image/jpeg")
	var rows int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM photo_files WHERE node_id=?", node.ID).Scan(&rows))
	require.Zero(t, rows)
	storetest.BrowsePhotoMetadata(t, s, node, "audited", storetest.EXIFCapture("2024-06-10T12:00:00Z"))
	for raw, want := range map[string]int{
		`{"filters":{"capture_after":"2024-06-10","capture_before":"2024-06-11"}}`: 1,
		`{"filters":{"capture_after":"2024-06-11"}}`:                               0,
	} {
		snapshot, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, raw)})
		require.NoError(t, err)
		require.Len(t, snapshot.Rows, want, raw)
	}
}

func TestPhotoAuthoredSearch(t *testing.T) {
	t.Parallel()
	fixture := func(t *testing.T) (*store.Store, photostore.PhotoFile) {
		t.Helper()
		s := storetest.New(t)
		asset := storetest.AuthoredPair(t, s)
		var display, other photostore.PhotoFile
		for _, file := range asset.Files {
			if file.ID == *asset.DisplayFileID {
				display = file
			} else {
				other = file
			}
		}
		for _, target := range []photostore.PhotoAuthoredTarget{
			{FileID: display.ID, Revision: display.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("blue harbor"), Creator: new("Rowan"), Copyright: new("Studio")}},
			{FileID: other.ID, Revision: other.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("mountain")}},
		} {
			mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{target})
		}
		return s, display
	}
	for _, mutation := range []string{"trashed", "detached"} {
		t.Run("authored match excludes "+mutation+" sibling", func(t *testing.T) {
			t.Parallel()
			s, raw := fixture(t)
			asset := storetest.MustAssetOf(t, s, raw.NodeID)
			image := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
			asset = storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &image.ID)
			require.EqualValues(t, 1, storetest.BrowsePhotoPage(t, s, `{"text":"harbor"}`).Total)
			var err error
			switch mutation {
			case "trashed":
				_, _, err = s.Trash(t.Context(), raw.NodeID, corestore.UnconditionalRev)
			case "detached":
				_, err = s.DetachPhotoFile(t.Context(), asset.ID, asset.Revision, raw.ID, photostore.PhotoDetachOptions{})
			}
			require.NoError(t, err)
			require.EqualValues(t, 1, storetest.BrowsePhotoPage(t, s, `{"text":"mountain"}`).Total)
			for _, sort := range []string{"name", "relevance"} {
				for _, collapse := range []bool{false, true} {
					value := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"text":"harbor","sort":{"field":%q},"filters":{"collapse_duplicates":%t}}`, sort, collapse))
					page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value}, nil)
					require.Zero(t, page.Total)
				}
			}
		})
	}
	t.Run("member and phrase scope", func(t *testing.T) {
		t.Parallel()
		s, _ := fixture(t)
		for _, term := range []string{"harbor", "Rowan", "Studio"} {
			require.EqualValues(t, 1, storetest.BrowsePhotoPage(t, s, fmt.Sprintf(`{"text":%q}`, term)).Total)
		}
		for _, text := range []string{`"harbor Rowan"`, `"Rowan Studio"`} {
			phrase := storetest.BrowsePhotoPage(t, s, fmt.Sprintf(`{"syntax":"advanced","text":%q}`, text))
			require.Zero(t, phrase.Total, text)
		}
		phrase := storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"\"blue harbor\""}`)
		require.EqualValues(t, 1, phrase.Total)
	})
	t.Run("INSERT trigger indexes restored photo files", func(t *testing.T) {
		t.Parallel()
		s, _ := fixture(t)
		restored := restoredFromExport(t, s)
		require.EqualValues(t, 1, storetest.BrowsePhotoPage(t, restored, `{"text":"harbor"}`).Total)
	})
	t.Run("index omits empty fields and sidecars across role changes", func(t *testing.T) {
		t.Parallel()
		s := storetest.New(t)
		asset := storetest.AuthoredPair(t, s)
		file := asset.Files[0]
		indexed := func(want int) {
			t.Helper()
			var count int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_authored_fts WHERE rowid=?`, file.NodeID).Scan(&count))
			require.Equal(t, want, count)
		}
		indexed(0)
		storetest.MustExec(t, s.DB, `UPDATE photo_files SET caption='harbor' WHERE file_id=?`, file.ID)
		indexed(1)
		storetest.MustExec(t, s.DB, `UPDATE photo_files SET caption='river' WHERE file_id=?`, file.ID)
		require.Zero(t, storetest.BrowsePhotoPage(t, s, `{"text":"harbor"}`).Total)
		require.EqualValues(t, 1, storetest.BrowsePhotoPage(t, s, `{"text":"river"}`).Total)
		storetest.MustExec(t, s.DB, `UPDATE photo_files SET role='sidecar' WHERE file_id=?`, file.ID)
		indexed(0)
		storetest.MustExec(t, s.DB, `UPDATE photo_files SET creator='Rowan' WHERE file_id=?`, file.ID)
		indexed(0)
		storetest.MustExec(t, s.DB, `UPDATE photo_files SET role=? WHERE file_id=?`, file.Role, file.ID)
		indexed(1)
		storetest.MustExec(t, s.DB, `UPDATE photo_files SET caption='',creator='',copyright='' WHERE file_id=?`, file.ID)
		indexed(0)
		storetest.MustExec(t, s.DB, `UPDATE photo_files SET caption='harbor' WHERE file_id=?`, file.ID)
		indexed(1)
		storetest.MustExec(t, s.DB, `DELETE FROM photo_files WHERE file_id=?`, file.ID)
		indexed(0)
	})
}

func checkLookupPhotoFlags(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	ids := []string{"00000000-0000-4000-8000-000000000001"}
	want := []photostore.PhotoFlagRow{}
	for _, name := range []string{"pick", "reject", "unflagged", "trashed", "excluded", "hidden"} {
		node := storetest.BrowsePhotoNode(t, s, name+".jpg", storetest.BrowseHash(name), "image/jpeg")
		asset := storetest.MustAssetOf(t, s, node.ID)
		ids = append(ids, asset.ID)
		var err error
		switch name {
		case "pick", "reject":
			_, err = storetest.EditPhotoAuthored(ctx, s, []photostore.PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new(name)}}})
			want = append(want, photostore.PhotoFlagRow{AssetID: asset.ID, Flag: name})
		case "unflagged":
			want = append(want, photostore.PhotoFlagRow{AssetID: asset.ID})
		case "trashed":
			_, _, err = s.Trash(ctx, node.ID, node.Revision)
		case "excluded":
			_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
		case "hidden":
			_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
		}
		require.NoError(t, err)
	}
	pair := storetest.AuthoredPair(t, s)
	var display, other photostore.PhotoFile
	for _, file := range pair.Files {
		if file.ID == *pair.DisplayFileID {
			display = file
		} else {
			other = file
		}
	}
	for _, target := range []photostore.PhotoAuthoredTarget{
		{FileID: other.ID, Revision: other.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("reject")}},
		{FileID: display.ID, Revision: display.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("pick")}},
	} {
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{target})
	}
	ids = append(ids, pair.ID, pair.ID)
	want = append(want, photostore.PhotoFlagRow{AssetID: pair.ID, Flag: "pick"})
	slices.SortFunc(want, func(a, b photostore.PhotoFlagRow) int { return strings.Compare(a.AssetID, b.AssetID) })
	got, err := s.LookupPhotoFlags(ctx, ids)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestPhotoBrowseRelevanceKeepsFilenameScoresWithoutSuggestionText(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	strong := storetest.BrowsePhotoNode(t, s, "harbor.jpg", storetest.BrowseHash("strong-harbor"), "image/jpeg")
	storetest.BrowsePhotoNode(t, s, "a very long holiday weekend away at the harbor with all of the family.jpg", storetest.BrowseHash("weak-harbor"), "image/jpeg")
	page := storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"relevance","direction":"desc"}}`)
	require.Len(t, page.Items, 2)
	require.Equal(t, strong.ID, page.Items[0].NodeID, "the stronger filename match leads, however recent the weaker one is")
}

func TestPhotoSourceClaimsFollowCurrentBytesAndRestore(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "first source")
	node := storetest.MustIngestExact(t, s, run, s.RootID(), "claims.jpg", storetest.BrowseHash("claims"), 20, "image/jpeg", "/first/claims.jpg", "")
	originalVersion := node.CurrentVersionID
	type claim struct{ Path, Mtime, Folder string }
	read := func(s *store.Store, nodeID int64) claim {
		var c claim
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COALESCE(c.original_path,''), COALESCE(c.original_mtime,''), COALESCE(c.folder_key,'') FROM photo_source_claims c JOIN photo_files f ON f.file_id=c.file_id WHERE f.node_id=?`, nodeID).Scan(&c.Path, &c.Mtime, &c.Folder))
		return c
	}
	first := read(s, node.ID)
	require.Equal(t, "/first/claims.jpg", first.Path)
	require.Empty(t, first.Mtime)
	var timelines int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_timeline t JOIN photo_files f ON f.file_id=t.file_id WHERE f.node_id=?`, node.ID).Scan(&timelines))
	require.Zero(t, timelines, "undated files still retain their source claim")
	current := storetest.MustNode(t, s, node.ID)
	mtime := "2024-03-05T10:00:00Z"
	_, _, err := s.ReplaceContentForIngest(ctx, run, node.ID, current.Revision, node.BlobHash, node.Size, node.MimeType, "/later/claims.jpg", mtime)
	require.NoError(t, err)
	corrected := read(s, node.ID)
	require.Equal(t, first.Path, corrected.Path, "the earliest folder stays canonical")
	require.Equal(t, mtime, corrected.Mtime, "a later valid mtime dates initially undated bytes")
	require.Equal(t, new(mtime), photoModifiedTime(t, s, "claims.jpg"))
	storetest.BrowsePhotoMetadata(t, s, node, "claims-exif", storetest.EXIFCapture("2024-06-10T12:00:00Z"))
	var folder string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT folder_key FROM photo_timeline t JOIN photo_files f ON f.file_id=t.file_id WHERE f.node_id=?`, node.ID).Scan(&folder))
	require.Equal(t, "z"+corrected.Folder, folder)

	current = storetest.MustNode(t, s, node.ID)
	_, _, err = s.ReplaceContentForIngest(ctx, run, node.ID, current.Revision, storetest.BrowseHash("edited-claims"), 20, "image/jpeg", "/edited/claims.jpg", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	edited := read(s, node.ID)
	require.Equal(t, "/edited/claims.jpg", edited.Path)
	require.Equal(t, "2025-01-01T00:00:00Z", edited.Mtime)
	revertTo(t, s, node.ID, originalVersion)
	require.Equal(t, corrected, read(s, node.ID))
	restored := restoredFromExport(t, s)
	require.Equal(t, corrected, read(restored, node.ID))
	// A source without a folder still dates the bytes; a later source supplies the folder and leaves that date alone.
	dated := storetest.MustIngestExact(t, s, run, s.RootID(), "dated.jpg", storetest.BrowseHash("dated"), 20, "image/jpeg", "dated.jpg", "2024-03-05T10:00:00Z")
	later := storetest.MustIngestRun(t, s, "cli", "later source")
	_, _, err = s.ReplaceContentForIngest(ctx, later, dated.ID, dated.Revision, dated.BlobHash, dated.Size, dated.MimeType, "/later/dated.jpg", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	require.Equal(t, new("2024-03-05T10:00:00Z"), photoModifiedTime(t, s, "dated.jpg"))
	storetest.BrowsePhotoMetadata(t, s, dated, "dated-exif", storetest.EXIFCapture("2024-06-10T12:00:00Z"))
	datedFolder, ok := query.PhotoFolderKey("cli", "", "/later/dated.jpg")
	require.True(t, ok)
	require.Equal(t, datedFolder, read(s, dated.ID).Folder)
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT folder_key FROM photo_timeline t JOIN photo_files f ON f.file_id=t.file_id WHERE f.node_id=?`, dated.ID).Scan(&folder))
	require.Equal(t, "z"+datedFolder, folder)
}

func checkPhotoFacetsCountSharedValuesOnce(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	var ids []string
	for i, camera := range [][2]string{{"Canon", "CANON"}, {"canon", ""}, {"", "Model"}, {"", ""}, {"Canon", "CANON"}} {
		hash := storetest.BrowseHash(fmt.Sprint("grouped", i))
		if i == 4 {
			hash = storetest.BrowseHash("grouped0")
		}
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("grouped-%d.jpg", i), hash, "image/jpeg")
		date := []string{"2024-01-01", "2023-01-01", "2023-01-01", "2022-01-01", "2024-01-01"}[i]
		fields := []document.SourceMetadataFieldV1{
			storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString(camera[0])),
			storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString(camera[1])),
			storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens")),
			storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(date, date, document.SourceMetadataPrecisionDate, document.SourceMetadataTimezoneOmitted, "")),
		}
		if i == 0 || i == 1 || i == 4 {
			fields = append(fields,
				storetest.PhotoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", storetest.PhotoString("48.8566")),
				storetest.PhotoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", storetest.PhotoString("2.3522")))
		}
		storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprint("grouped", i), fields...)
		asset := storetest.MustAssetOf(t, s, node.ID)
		ids = append(ids, asset.ID)
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new([]int{3, 4, 5, 4, 3}[i]), Flag: new([]string{"pick", "pick", "reject", "reject", "pick"}[i]), Label: new([]string{"red", "blue", "blue", "blue", "red"}[i])}}})
	}
	var sets []photostore.PhotoSet
	for i, name := range []string{"Live", "Second"} {
		set := mustCreatePhotoSet(t, s, name)
		set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: [][]string{ids[:2], ids[:1]}[i]})
		sets = append(sets, set)
	}
	for _, raw := range []string{`{}`, `{"filters":{"flags":["pick"]}}`, `{"filters":{"has_duplicates":true}}`} {
		total, missingCamera, missingSet, missingLocation, live := int64(5), int64(1), int64(3), int64(2), int64(2)
		want := map[string][]photostore.SnapshotFacetValue{
			"camera": {{Key: "CANON", Label: "CANON", Count: 3}, {Key: "Model", Label: "Model", Count: 1}},
			"year":   {{Key: "2023", Label: "2023", Count: 2}, {Key: "2024", Label: "2024", Count: 2}, {Key: "2022", Label: "2022", Count: 1}},
			"rating": {{Key: "3", Label: "3", Count: 2}, {Key: "4", Label: "4", Count: 2}, {Key: "5", Label: "5", Count: 1}},
			"flag":   {{Key: "pick", Label: "pick", Count: 3}, {Key: "reject", Label: "reject", Count: 2}},
			"label":  {{Key: "blue", Label: "blue", Count: 3}, {Key: "red", Label: "red", Count: 2}},
		}
		selectedFlag := strings.Contains(raw, "flags")
		if selectedFlag {
			total, missingCamera, missingSet, missingLocation = 3, 0, 1, 0
			want["camera"] = []photostore.SnapshotFacetValue{{Key: "CANON", Label: "CANON", Count: 3}}
			want["year"] = []photostore.SnapshotFacetValue{{Key: "2024", Label: "2024", Count: 2}, {Key: "2023", Label: "2023", Count: 1}}
			want["rating"] = []photostore.SnapshotFacetValue{{Key: "3", Label: "3", Count: 2}, {Key: "4", Label: "4", Count: 1}}
			want["label"] = []photostore.SnapshotFacetValue{{Key: "red", Label: "red", Count: 2}, {Key: "blue", Label: "blue", Count: 1}}
			want["flag"][0].Selected = true
		}
		if strings.Contains(raw, "has_duplicates") {
			total, missingCamera, missingSet, missingLocation, live = 2, 0, 1, 0, 1
			want["camera"] = []photostore.SnapshotFacetValue{{Key: "CANON", Label: "CANON", Count: 2}}
			want["year"] = []photostore.SnapshotFacetValue{{Key: "2024", Label: "2024", Count: 2}}
			want["rating"] = []photostore.SnapshotFacetValue{{Key: "3", Label: "3", Count: 2}}
			want["flag"] = []photostore.SnapshotFacetValue{{Key: "pick", Label: "pick", Count: 2}}
			want["label"] = []photostore.SnapshotFacetValue{{Key: "red", Label: "red", Count: 2}}
		}
		want["lens"] = []photostore.SnapshotFacetValue{{Key: "Lens", Label: "Lens", Count: total}}
		want["location"] = []photostore.SnapshotFacetValue{{Key: "Paris, Paris, France", Label: "Paris, Paris, France", Count: total - missingLocation}}
		want["set"] = []photostore.SnapshotFacetValue{{Key: sets[0].ID, Label: "Live", Count: live}, {Key: sets[1].ID, Label: "Second", Count: 1}}
		request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, raw)}
		for _, dimension := range []string{"camera", "set"} {
			request.Facets = []string{dimension}
			page, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err, dimension)
			require.Equal(t, total, page.Total, dimension)
		}
		compiled := storetest.MustPhotoCompiled(t, s, storetest.SnapshotTestQuery(t, raw))
		dimensions := []string{"camera", "lens", "year", "location", "set", "rating", "flag", "label"}
		facets, err := querystore.MaterializePhotoFacets(t.Context(), s.DB, compiled, "", photostore.CoverageSelection{}, dimensions, querystore.DefaultSnapshotMaterializeOptions(), new(int64))
		require.NoError(t, err, raw)
		require.Len(t, facets, 8)
		for i, facet := range facets {
			require.Equal(t, dimensions[i], facet.Dimension)
			require.True(t, facet.Available, facet.Dimension)
			facetTotal := total
			if selectedFlag && facet.Dimension == "flag" {
				facetTotal = 5
			}
			require.Equal(t, facetTotal, *facet.Total, facet.Dimension)
			missing := map[string]int64{"camera": missingCamera, "set": missingSet, "location": missingLocation}
			require.Equal(t, missing[facet.Dimension], *facet.Missing, facet.Dimension)
			if facet.Dimension == "set" {
				require.ElementsMatch(t, want[facet.Dimension], facet.Values)
			} else {
				require.Equal(t, want[facet.Dimension], facet.Values, facet.Dimension)
			}
		}
	}
}

func checkPhotoBrowseMediaTypeCursors(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	types := []string{`image/jpeg; note="a\\b"`, `image/jpeg; note="c"`, "image/jpeg; note=β", "image/jpeg\x00tail"}
	for index, mediaType := range types {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("mime-%d.jpg", index), storetest.BrowseHash(mediaType), "image/jpeg")
		// Media type is retained evidence. Seed the raw values while keeping
		// the native photo enrollment produced by CreateFile.
		storetest.MustExec(t, s.DB, `UPDATE content_versions SET mime_type=$1 WHERE version_id=$2`,
			corestore.StoredString(s.PostgresSchema != "", mediaType), node.CurrentVersionID)
	}
	want := []string{types[3], types[0], types[1], types[2]}
	for _, direction := range []string{"asc", "desc"} {
		request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, sprintfPhotoSort("media_type", direction)), PageSize: 1}
		var got []string
		var next *photostore.PhotoBrowsePosition
		for range types {
			page := storetest.MustBrowse(t, s, request, next)
			require.Len(t, page.Items, 1)
			got = append(got, page.Items[0].MediaType)
			next = page.Next
		}
		require.Nil(t, next)
		if direction == "desc" {
			slices.Reverse(want)
		}
		require.Equal(t, want, got)
	}
}

func checkPhotoBrowseStructuredFilterPages(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	ctx := t.Context()
	s, collection, _, profile := storetest.CollectionCoverageFixtureWithStore(t, open(t), 0)
	coast := storetest.MustDir(t, s, s.RootID(), "Côte")
	inland := storetest.MustDir(t, s, s.RootID(), "Inland")
	other := storetest.MustIngestRun(t, s, "cli", "Synthetic inland collection")
	embedded := storetest.MustIngestRun(t, s, "Embedded:agent", "Synthetic supplied evidence")
	ingest := func(run photostore.IngestRun, parent corestore.Node, name string, size int64, mimeType string) corestore.Node {
		t.Helper()
		node := storetest.MustIngestExact(t, s, run, parent.ID, name, storetest.BrowseHash(name), size, mimeType, name, "")
		return node
	}
	large := ingest(collection, coast, "b-large.jpg", 100, "image/jpeg")
	small := ingest(collection, coast, "z-small.jpg", 9, "image/jpeg")
	medium := ingest(other, inland, "a-medium.png", 20, "image/png")
	largest := ingest(embedded, coast, "c-largest.jpg", 1000, "image/jpeg")
	storetest.BrowsePhotoMetadata(t, s, large, "coastal-camera",
		storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString(`Sony\Mark`)))
	_, err := s.SetCollectionLabel(ctx, collection.ID(), 1, new("Coastal survey"))
	require.NoError(t, err)
	tag := storetest.MustTag(t, s, "Selected")
	storetest.MustAssignTag(t, s, tag.ID, large.ID, large.Revision)
	storetest.MustAssignTag(t, s, tag.ID, medium.ID, medium.Revision)
	storetest.CollectionCoveragePublish(t, s, small, profile, "complete")
	storetest.CollectionCoveragePublish(t, s, medium, profile, "partial")
	mustSavedQuery(t, s, "Coastal JPEGs", []byte(`{"syntax":"advanced","text":"collection:\"Coastal survey\" AND extension:jpg"}`))

	for _, tc := range []struct {
		name, raw string
		want      []int64
	}{
		{"size asc", `{}`, []int64{small.ID, medium.ID, large.ID, largest.ID}},
		{"size desc", `{"sort":{"field":"size","direction":"desc"}}`, []int64{largest.ID, large.ID, medium.ID, small.ID}},
		{"size range", `{"filters":{"size_min":10,"size_max":100}}`, []int64{medium.ID, large.ID}},
		{"path", `{"filters":{"paths":["/Côte"]}}`, []int64{small.ID, large.ID, largest.ID}},
		{"excluded path", `{"filters":{"exclude_paths":["/Côte"]}}`, []int64{medium.ID}},
		{"collection ID", fmt.Sprintf(`{"filters":{"collection_ids":[%q]}}`, collection.ID()), []int64{small.ID, large.ID}},
		{"excluded collection", fmt.Sprintf(`{"filters":{"exclude_collection_ids":[%q]}}`, collection.ID()), []int64{medium.ID, largest.ID}},
		{"tag", `{"syntax":"advanced","text":"tag:Selected"}`, []int64{medium.ID, large.ID}},
		{"no tags", `{"filters":{"no_tags":true}}`, []int64{small.ID, largest.ID}},
		{"saved reference", `{"syntax":"advanced","text":"saved:\"Coastal JPEGs\" AND tag:Selected"}`, []int64{large.ID}},
		{"camera bytes", `{"filters":{"cameras":["sony\\mark"]}}`, []int64{large.ID}},
		{"coverage", `{"filters":{"text_coverage":["complete"]}}`, []int64{small.ID}},
		{"coverage in collection", `{"syntax":"advanced","text":"saved:\"Coastal JPEGs\" AND text_coverage:complete"}`, []int64{small.ID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := storetest.SnapshotTestQuery(t, tc.raw)
			if tc.name != "size desc" {
				value.Sort = query.Sort{Field: "size", Direction: "asc"}
			}
			request := photostore.PhotoBrowseRequest{Query: value, PageSize: 1,
				Coverage: photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}}
			var cursor *photostore.PhotoBrowsePosition
			for index, want := range tc.want {
				page := storetest.MustBrowse(t, s, request, cursor)
				require.EqualValues(t, len(tc.want), page.Total)
				require.Len(t, page.Items, 1)
				require.Equal(t, want, page.Items[0].NodeID)
				cursor = page.Next
				if index+1 < len(tc.want) {
					require.NotNil(t, cursor)
				}
			}
			require.Nil(t, cursor)
		})
	}
}
