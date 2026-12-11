package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
)

func browsePhotoNode(t *testing.T, s *Store, name, hash, mime string) Node {
	t.Helper()
	node, err := s.CreateFile(t.Context(), s.RootID(), name, hash, 20, mime)
	require.NoError(t, err)
	return node
}

func browsePhotoMetadata(t *testing.T, s *Store, node Node, fingerprint string, fields ...document.SourceMetadataFieldV1) {
	t.Helper()
	_, err := s.PublishSourceMetadata(t.Context(), node.BlobHash, browseHash(fingerprint), photoCanonical(t, fields...))
	require.NoError(t, err)
}

func browsePhotoPage(t *testing.T, s *Store, raw string) PhotoBrowsePage {
	t.Helper()
	page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: snapshotTestQuery(t, raw)}, nil)
	require.NoError(t, err)
	return page
}

func TestPhotoBrowseReusesExactFacetTotal(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	var ids []string
	for _, camera := range []string{"Camera A", "Camera B"} {
		node := browsePhotoNode(t, s, camera+".jpg", browseHash(camera), "image/jpeg")
		fields := []document.SourceMetadataFieldV1{photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString(camera))}
		if camera == "Camera A" {
			fields = append(fields, exifCapture("2024-01-01T12:00:00Z"))
		}
		browsePhotoMetadata(t, s, node, camera, fields...)
		asset, err := s.PhotoAssetForNode(t.Context(), node.ID)
		require.NoError(t, err)
		ids = append(ids, asset.ID)
	}
	set, err := s.CreatePhotoSet(t.Context(), "Live")
	require.NoError(t, err)
	_, err = s.ChangePhotoSetMembers(t.Context(), set.ID, set.Revision, true, PhotoSetSelection{AssetIDs: ids[:1]})
	require.NoError(t, err)
	readDB := s.db
	release := make(chan struct{})
	close(release)
	counts, matches, rechecked := 0, 0, 0
	s.db = sql.OpenDB(photoSearchBeginConnector{db: readDB, start: func() {}, release: release, query: func(statement string) {
		if strings.HasPrefix(statement, "SELECT COUNT(*) FROM ") && strings.Contains(statement, "photo_assets a") {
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
	}})
	defer func() {
		require.NoError(t, s.db.Close())
		s.db = readDB
	}()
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
			counts = 0
			page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: snapshotTestQuery(t, tc.raw), Facets: tc.facets}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.total, page.Total)
			require.Equal(t, tc.counts, counts)
		})
	}
	// A second Camera A photo, outside the album.
	shot := browsePhotoNode(t, s, "shot.jpg", browseHash("shot"), "image/jpeg")
	browsePhotoMetadata(t, s, shot, "shot", photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Camera A")))
	// Two identical files, only the second in an album: with duplicates
	// collapsed, the album filter changes which copy represents them.
	browsePhotoNode(t, s, "twin one.jpg", browseHash("twin"), "image/jpeg")
	second := browsePhotoNode(t, s, "twin two.jpg", browseHash("twin"), "image/jpeg")
	twin, err := s.PhotoAssetForNode(t.Context(), second.ID)
	require.NoError(t, err)
	twins, err := s.CreatePhotoSet(t.Context(), "Twins")
	require.NoError(t, err)
	_, err = s.ChangePhotoSetMembers(t.Context(), twins.ID, twins.Revision, true, PhotoSetSelection{AssetIDs: []string{twin.ID}})
	require.NoError(t, err)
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
			request := PhotoBrowseRequest{Query: snapshotTestQuery(t, tc.raw), Facets: all, PageSize: 1}
			matches, rechecked = 0, 0
			together, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, tc.matches, matches)
			if strings.Contains(tc.raw, `"kinds"`) {
				require.Zero(t, rechecked)
			}
			require.Len(t, together.Facets, len(all))
			// The page read from the facets' match equals the page matched alone.
			request.Facets = nil
			plain, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, plain.Total, together.Total)
			ids := func(page PhotoBrowsePage) (ids []string) {
				for _, item := range page.Items {
					ids = append(ids, item.AssetID)
				}
				return ids
			}
			require.Equal(t, ids(plain), ids(together))
			require.Equal(t, plain.Next != nil, together.Next != nil)
			for i, dimension := range all {
				request.Facets = []string{dimension}
				alone, err := s.ListPhotoAssets(t.Context(), request, nil)
				require.NoError(t, err)
				require.Equal(t, together.Facets[i], alone.Facets[0], dimension)
				require.True(t, alone.Facets[0].Available, dimension)
			}
		})
	}
}

// expiredPhotoMatch lets the facet deadline pass while the read that lists the
// matched photos is open.
type expiredPhotoMatch struct{ metadataQuerier }

func (q expiredPhotoMatch) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	rows, err := q.metadataQuerier.QueryContext(ctx, statement, args...)
	if strings.Contains(statement, "json_group_array(m.arowid)") {
		<-ctx.Done()
		synctest.Wait() // database/sql closes the open rows
	}
	return rows, err
}

// stalledPhotoSets holds the set count until its deadline passes.
type stalledPhotoSets struct{ metadataQuerier }

func (q stalledPhotoSets) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	if strings.Contains(statement, "photo_set_members") {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return q.metadataQuerier.QueryContext(ctx, statement, args...)
}

func TestPhotoSetTimeoutKeepsOtherFacets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		stall      func(metadataQuerier) metadataQuerier
		dimensions []string
		check      func(*testing.T, []SnapshotFacet, compiledQueryFragment)
	}{
		// A read cut off by the deadline must not pass as the complete match.
		{"match read", func(q metadataQuerier) metadataQuerier { return expiredPhotoMatch{q} }, []string{"camera"}, func(t *testing.T, facets []SnapshotFacet, matched compiledQueryFragment) {
			t.Helper()
			require.Equal(t, "time_budget_exceeded", facets[0].Reason)
			require.Empty(t, matched.sql)
		}},
		{"set count", func(q metadataQuerier) metadataQuerier { return stalledPhotoSets{q} }, []string{"camera", "lens", "year", "location", "set"}, func(t *testing.T, facets []SnapshotFacet, _ compiledQueryFragment) {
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
				s := newTestStore(t)
				browsePhotoNode(t, s, "shared.jpg", browseHash("shared"), "image/jpeg")
				compiled := mustPhotoCompiled(t, s, snapshotTestQuery(t, `{"text":"shared"}`))
				require.NoError(t, s.withLexicalGenerationRead(t.Context(), func(q metadataQuerier, generation LexicalGeneration) error {
					var matched compiledQueryFragment
					options := defaultSnapshotMaterializeOptions()
					options.PageMatch = &matched
					facets, err := materializePhotoFacets(t.Context(), tc.stall(q), compiled, generation.ID, CoverageSelection{}, tc.dimensions, options, new(int64))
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
	s := newTestStore(t)
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"name:harbor", true},
		{"rating:5", false},
		{"NOT harbor", false},
	} {
		page := browsePhotoPage(t, s, `{"syntax":"advanced","text":"`+tc.text+`"}`)
		require.Equal(t, tc.want, page.RelevanceAvailable, tc.text)
	}
}

func TestCompilePhotoPredicates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ typed, expression string }{
		{`{"rating_min":3}`, `rating_min:3`}, {`{"rating_max":3}`, `rating_max:3`}, {`{"flags":["pick"]}`, `flag:pick`}, {`{"labels":["red"]}`, `label:red`}, {`{"flags":[""]}`, `flag:""`}, {`{"labels":[""]}`, `label:""`},
		{`{"kinds":["photo"]}`, `kind:photo`}, {`{"cameras":["Camera A"]}`, `camera:"Camera A"`}, {`{"lenses":["Lens B"]}`, `lens:"Lens B"`}, {`{"locations":["Paris"]}`, `location:Paris`}, {`{"iso_min":0}`, `iso_min:0`}, {`{"iso_max":400}`, `iso_max:400`}, {`{"capture_after":"2024-01-01"}`, `capture_after:2024-01-01`}, {`{"capture_before":"2025-01-01"}`, `capture_before:2025-01-01`}, {`{"gps_bounds":{"south":"-1","west":"170","north":"1","east":"-170"}}`, `gps:"-1,170,1,-170"`}, {`{"asset_ids":["00000000-0000-4000-8000-000000000001"]}`, `asset:00000000-0000-4000-8000-000000000001`},
	} {
		typed, err := compileQuery(t.Context(), snapshotTestQuery(t, `{"filters":`+tc.typed+`}`), nil)
		require.NoError(t, err)
		expression, err := compileQuery(t.Context(), query.Query{V: 1, Syntax: "advanced", Mode: "lexical", Text: tc.expression, Sort: query.Sort{Field: "name", Direction: "asc"}}, nil)
		require.NoError(t, err)
		require.Equal(t, typed.predicate.args, expression.predicate.args)
		require.Contains(t, typed.predicate.sql, strings.Trim(expression.predicate.sql, "()"))
		require.Contains(t, typed.predicate.sql, "?")
	}
	for _, text := range []string{`rating:5*`, `camera:A*`, `kind:image`, `iso:1.0`, `capture_after:2023-02-29`, `gps:"0,0,91,0"`, `asset:bad`, `camera:foo NEAR/2 lens:bar`, `name:""`, `camera:""`, `rating:""`, `flag:`, `label:`, `flag:""*`, `label:""*`} {
		_, err := compileQuery(t.Context(), query.Query{V: 1, Syntax: "advanced", Mode: "lexical", Text: text, Sort: query.Sort{Field: "name", Direction: "asc"}}, nil)
		require.Error(t, err)
	}
}

func TestCompilePhotoPredicatesReuseDocumentVersion(t *testing.T) {
	t.Parallel()
	for _, text := range []string{`camera:A`, `lens:B`, `iso:100`, `capture_after:2024-01-01`, `gps:"-1,-1,1,1"`, `focus_min:0.5`, `unevaluated:true`} {
		for _, photos := range []bool{false, true} {
			compiled, err := (queryCompiler{photoDisplayMetadata: photos}).compile(t.Context(), compilerQuery(t, text), nil)
			require.NoError(t, err, text)
			if photos {
				require.Contains(t, compiled.predicate.sql, "JOIN content_versions v ON v.version_id=display_node.current_version_id", text)
			} else {
				require.NotContains(t, compiled.predicate.sql, "FROM content_versions", text)
				require.Contains(t, compiled.predicate.sql, "cv.", text)
			}
		}
	}
}

func TestPhotoBrowseMetadataMatch(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	first := browsePhotoNode(t, s, "first.jpg", browseHash("shared"), "image/jpeg")
	second := browsePhotoNode(t, s, "second.jpg", first.BlobHash, "image/jpeg")
	browsePhotoMetadata(t, s, first, "shared-fields",
		photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Camera A")),
		photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens A")),
		photoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", photoString("41.9028")),
		photoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", photoString("12.4964")),
		exifCapture("2024-01-01T12:00:00Z"))
	replaced := browsePhotoNode(t, s, "replaced.jpg", browseHash("old"), "image/jpeg")
	browsePhotoMetadata(t, s, replaced, "old-fields", photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Camera A")))
	replaced, _, err := s.ReplaceContent(t.Context(), replaced.ID, replaced.Revision, browseHash("new"), 20, "image/jpeg")
	require.NoError(t, err)
	browsePhotoMetadata(t, s, replaced, "new-fields",
		photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Camera B")),
		photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens B")))
	hidden := browsePhotoNode(t, s, "hidden.jpg", browseHash("hidden"), "image/jpeg")
	browsePhotoMetadata(t, s, hidden, "hidden-fields",
		photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Camera A")),
		photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens Hidden")))
	require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
	hiddenAsset, err := s.PhotoAssetForNode(t.Context(), hidden.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetHidden(t.Context(), hiddenAsset.ID, hiddenAsset.Revision, true)
	require.NoError(t, err)
	hiddenToken, _, err := s.UnlockPhotoHidden(t.Context(), "synthetic-passcode")
	require.NoError(t, err)
	for _, set := range []bool{false, true} {
		compiled, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: set}).compile(t.Context(), snapshotTestQuery(t, `{"filters":{"cameras":["Camera A"]}}`), queryResolver{q: s.db})
		require.NoError(t, err)
		require.Equal(t, []int64{first.ID, second.ID, hidden.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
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
			ctx = WithPhotoHiddenToken(ctx, hiddenToken)
		}
		page, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: snapshotTestQuery(t, tc.raw), Hidden: tc.hidden, Facets: []string{"camera", "lens"}}, nil)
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

func checkPhotoBrowseISOAndAssetPredicates(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	for _, item := range []struct {
		name string
		iso  int64
	}{{"low.jpg", 200}, {"boundary.jpg", 400}, {"high.jpg", 800}} {
		node := browsePhotoNode(t, s, item.name, browseHash(item.name), "image/jpeg")
		browsePhotoMetadata(t, s, node, item.name, photoMetadataField("image.exif.iso", "image.exif", "ISO", photoInteger(item.iso)))
	}
	boundary := browsePhotoPage(t, s, `{"filters":{"iso_min":400,"iso_max":400}}`)
	require.Equal(t, int64(1), boundary.Total)
	require.Equal(t, "boundary.jpg", boundary.Items[0].Name)
	for _, raw := range []string{`{"filters":{"iso_max":400}}`, `{"syntax":"advanced","text":"iso_max:400"}`} {
		page := browsePhotoPage(t, s, raw)
		require.Equal(t, int64(2), page.Total, raw)
		require.ElementsMatch(t, []string{"low.jpg", "boundary.jpg"}, []string{page.Items[0].Name, page.Items[1].Name}, raw)
	}
	id := boundary.Items[0].AssetID
	for _, raw := range []string{`{"filters":{"asset_ids":["` + id + `"]}}`, `{"syntax":"advanced","text":"asset:` + id + `"}`} {
		page := browsePhotoPage(t, s, raw)
		require.Equal(t, int64(1), page.Total, raw)
		require.Equal(t, id, page.Items[0].AssetID, raw)
	}
}

func checkPhotoBrowseMissingDisplayMediaType(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	jpeg := browsePhotoNode(t, s, "untagged.jpg", browseHash("untagged-jpeg"), "")
	_, err := s.PhotoAssetForNode(t.Context(), jpeg.ID)
	require.NoError(t, err)
	raw := browsePhotoNode(t, s, "untagged.raw", browseHash("untagged-raw"), "")
	promoted, err := s.PromotePhotoNode(t.Context(), raw.ID, nil, PhotoRoleRAW, PhotoKindPhoto)
	require.NoError(t, err)
	for _, field := range []string{"name", "media_type"} {
		page := browsePhotoPage(t, s, fmt.Sprintf(`{"sort":{"field":%q,"direction":"asc"}}`, field))
		require.Equal(t, int64(2), page.Total)
		require.Len(t, page.Items, 2)
		for _, row := range page.Items {
			require.Empty(t, row.MediaType)
		}
		require.Contains(t, []string{page.Items[0].AssetID, page.Items[1].AssetID}, promoted.ID)
	}
	images := browsePhotoPage(t, s, `{"syntax":"advanced","text":"media_family:image AND extension:jpg"}`)
	require.EqualValues(t, 1, images.Total)
	require.Len(t, images.Items, 1)
	require.Equal(t, "untagged.jpg", images.Items[0].Name)
	documents := browsePhotoPage(t, s, `{"filters":{"media_families":["document"]}}`)
	require.Zero(t, documents.Total)

	sidecar := browsePhotoNode(t, s, "metadata.xmp", browseHash("untagged-sidecar"), "application/rdf+xml")
	asset, err := s.PhotoAssetForNode(t.Context(), jpeg.ID)
	require.NoError(t, err)
	require.Len(t, asset.Files, 1)
	_, err = s.AttachPhotoFile(t.Context(), asset.ID, asset.Revision, sidecar.ID, PhotoRoleSidecar, &asset.Files[0].ID)
	require.NoError(t, err)
	unknown := browsePhotoPage(t, s, `{"syntax":"advanced","text":"media_family:unknown AND extension:xmp"}`)
	require.EqualValues(t, 1, unknown.Total)
	require.Len(t, unknown.Items, 1)
	require.Equal(t, "untagged.jpg", unknown.Items[0].Name)
}

func checkPhotoBrowsePagesPastLongSortKeys(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	shared := strings.Repeat("a", MaxPhotoSortKeyCharacters+100)
	want := map[string]bool{}
	for _, name := range []string{shared + "y.jpg", shared + "x.jpg", strings.Repeat("0", 17000) + ".jpg", "b.jpg"} {
		node := browsePhotoNode(t, s, name, browseHash(name), "image/jpeg")
		asset, err := s.PhotoAssetForNode(t.Context(), node.ID)
		require.NoError(t, err)
		want[asset.ID] = true
	}
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"sort":{"field":"name","direction":"asc"}}`), PageSize: 1}
	seen := map[string]bool{}
	var boundary *PhotoBrowsePosition
	for range want {
		page, err := s.ListPhotoAssets(t.Context(), request, boundary)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		seen[page.Items[0].AssetID] = true
		boundary = page.Next
		if boundary != nil {
			require.LessOrEqual(t, len(boundary.Key), MaxPhotoSortKeyBytes)
		}
	}
	require.Nil(t, boundary)
	require.Equal(t, want, seen)
}

func TestPhotoBrowseDisplayMetadata(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	raw := browsePhotoNode(t, s, "capture.raw", browseHash("raw-member"), "application/octet-stream")
	jpeg := browsePhotoNode(t, s, "capture.jpg", browseHash("jpeg-member"), "image/jpeg")
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(jpeg), document.PhotoQualitySignals{Focus: 0.1}, ""))
	jpegAsset, err := s.PhotoAssetForNode(ctx, jpeg.ID)
	require.NoError(t, err)
	_, err = s.DetachPhotoFile(ctx, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, PhotoDetachOptions{})
	require.NoError(t, err)
	pair, err := s.PromotePhotoNode(ctx, raw.ID, nil, PhotoRoleRAW, "")
	require.NoError(t, err)
	pair, err = s.AttachPhotoFile(ctx, pair.ID, pair.Revision, jpeg.ID, PhotoRoleImage, nil)
	require.NoError(t, err)
	browsePhotoMetadata(t, s, raw, "raw-fields", photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Camera A")))
	browsePhotoMetadata(t, s, jpeg, "jpeg-fields", photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens B")))
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(raw), document.PhotoQualitySignals{Focus: 0.8}, ""))
	_, err = s.CreateSavedQuery(ctx, "Selected focus", "", SavedQueryKindQuery, []byte(`{"filters":{"focus_min":"0.7"}}`))
	require.NoError(t, err)
	qualityQuery := `{"syntax":"advanced","text":"saved:\"Selected focus\""}`
	require.Len(t, browsePhotoPage(t, s, qualityQuery).Items, 1)
	_, err = s.CreateSavedQuery(ctx, "Camera match", "", SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"camera:\"Camera A\""}`))
	require.NoError(t, err)
	_, err = s.CreateSavedQuery(ctx, "Nested camera", "", SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"saved:\"Camera match\""}`))
	require.NoError(t, err)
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
		page, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "advanced", Mode: "lexical", Text: tc.text, Sort: query.Sort{Field: "name", Direction: "asc"}}, Facets: []string{"camera", "lens", "year"}}, nil)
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
		page, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: ranked, Facets: []string{"camera", "lens"}}, nil)
		require.NoError(t, err, tc.text)
		require.Equal(t, tc.count, page.Total, tc.text)
		if tc.count > 0 {
			require.Equal(t, pair.ID, page.Items[0].AssetID)
			require.Equal(t, int64(1), *page.Facets[0].Total)
			require.Equal(t, "Camera A", page.Facets[0].Values[0].Key)
			require.Equal(t, int64(1), *page.Facets[1].Missing)
		}
	}
	sidecar := browsePhotoNode(t, s, "paired-sidecar.xmp", browseHash("paired-sidecar"), "application/octet-stream")
	rawID := fileByRole(pair.Files, PhotoRoleRAW).ID
	pair, err = s.AttachPhotoFile(ctx, pair.ID, pair.Revision, sidecar.ID, PhotoRoleSidecar, &rawID)
	require.NoError(t, err)
	page := browsePhotoPage(t, s, `{"filters":{"extensions":["xmp"]}}`)
	require.Equal(t, int64(1), page.Total)
	require.NotEqual(t, sidecar.ID, page.Items[0].NodeID)
	page = browsePhotoPage(t, s, `{"syntax":"advanced","text":"NOT camera:\"Camera A\""}`)
	require.Empty(t, page.Items, "a sidecar cannot bypass display metadata negation")
	page = browsePhotoPage(t, s, `{"syntax":"advanced","text":"extension:xmp AND camera:\"Camera A\""}`)
	require.Len(t, page.Items, 1, "ordinary member predicates combine with display metadata")
	_, err = s.SetPhotoDisplay(ctx, pair.ID, pair.Revision, new(fileByRole(pair.Files, PhotoRoleImage).ID))
	require.NoError(t, err)
	page = browsePhotoPage(t, s, `{"filters":{"lenses":["Lens B"]}}`)
	require.Len(t, page.Items, 1, "changing the display changes its metadata matches")
	require.Empty(t, browsePhotoPage(t, s, qualityQuery).Items)
	require.Len(t, browsePhotoPage(t, s, `{"syntax":"advanced","text":"extension:raw AND focus_max:0.2"}`).Items, 1)
	snapshot, err := s.MaterializeQuerySnapshot(ctx, SnapshotRequest{Query: snapshotTestQuery(t, qualityQuery)})
	require.NoError(t, err)
	require.Len(t, snapshot.Rows, 1)
	require.Equal(t, raw.ID, snapshot.Rows[0].NodeID)
}

func TestPhotoBrowseIgnoresTrashedPairMember(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	raw := browsePhotoNode(t, s, "capture.raw", browseHash("canon-raw"), "application/octet-stream")
	jpeg := browsePhotoNode(t, s, "capture.jpg", browseHash("nikon-jpeg"), "image/jpeg")
	jpegAsset, err := s.PhotoAssetForNode(ctx, jpeg.ID)
	require.NoError(t, err)
	_, err = s.DetachPhotoFile(ctx, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, PhotoDetachOptions{})
	require.NoError(t, err)
	pair, err := s.PromotePhotoNode(ctx, raw.ID, nil, PhotoRoleRAW, "")
	require.NoError(t, err)
	_, err = s.AttachPhotoFile(ctx, pair.ID, pair.Revision, jpeg.ID, PhotoRoleImage, nil)
	require.NoError(t, err)
	browsePhotoMetadata(t, s, raw, "canon-fields",
		photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Canon")),
		photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp("2024-01-01T12:00:00Z", "2024-01-01T12:00:00Z", document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, "")))
	browsePhotoMetadata(t, s, jpeg, "nikon-fields", photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Nikon")))
	_, _, err = s.Trash(ctx, jpeg.ID, jpeg.Revision)
	require.NoError(t, err)
	for _, sort := range []string{"capture_time", "relevance"} {
		for _, collapse := range []bool{false, true} {
			for _, text := range []string{"Nikon", "Canon"} {
				page, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{
					Query:  snapshotTestQuery(t, fmt.Sprintf(`{"text":%q,"sort":{"field":%q},"filters":{"collapse_duplicates":%t}}`, text, sort, collapse)),
					Facets: []string{"camera"},
				}, nil)
				require.NoError(t, err)
				if text == "Nikon" {
					require.Zero(t, page.Total, "%s collapse=%t", sort, collapse)
					require.Empty(t, page.Items)
					require.Zero(t, *page.Facets[0].Total)
					require.Empty(t, page.Facets[0].Values)
				} else {
					require.Equal(t, int64(1), page.Total)
					require.Len(t, page.Items, 1)
					require.Equal(t, pair.ID, page.Items[0].AssetID)
					require.Equal(t, []SnapshotFacetValue{{Key: "Canon", Label: "Canon", Count: 1}}, page.Facets[0].Values)
				}
			}
		}
	}
}

func TestPhotoBrowseActiveMetadata(t *testing.T) {
	t.Parallel()
	for _, dense := range []bool{false, true} {
		t.Run(fmt.Sprint("dense=", dense), func(t *testing.T) {
			s := newTestStore(t)
			node := browsePhotoNode(t, s, "active.jpg", browseHash("active-fields"), "image/jpeg")
			for i := range 8 {
				other := browsePhotoNode(t, s, fmt.Sprintf("document-%d.txt", i), browseHash(fmt.Sprint("document", i)), "text/plain")
				browsePhotoMetadata(t, s, other, "document-fields", photoMetadataField("title", "pdf.info", "Title", photoString("Document")))
			}
			for i, value := range []string{"A", "B"} {
				latitude, longitude := "41.9028", "12.4964"
				if value == "B" {
					latitude, longitude = "48.8566", "2.3522"
				}
				if dense && i == 0 {
					for j := range 12 {
						browsePhotoMetadata(t, s, node, fmt.Sprint("history", j), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("A")))
					}
				}
				browsePhotoMetadata(t, s, node, "fields-"+value,
					photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(value)),
					photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString(value)),
					photoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", photoString(latitude)),
					photoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", photoString(longitude)))
			}
			shared := browsePhotoNode(t, s, "shared.jpg", node.BlobHash, "image/jpeg")
			for _, tc := range []struct{ field, old, current string }{
				{"camera", "A", "B"}, {"lens", "A", "B"}, {"location", "Rome, Roma, Italy", "Paris, Paris, France"},
			} {
				for _, value := range []string{tc.old, tc.current} {
					want := int64(0)
					if value == tc.current {
						want = 2
					}
					q := compilerQuery(t, fmt.Sprintf(`%s:%q`, tc.field, value))
					for _, set := range []bool{false, true} {
						compiled, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: set}).compile(t.Context(), q, queryResolver{q: s.db})
						require.NoError(t, err)
						ids := compiledFixtureIDs(t, s.db, compiled, "")
						if want == 0 {
							require.Empty(t, ids)
						} else {
							require.Equal(t, []int64{node.ID, shared.ID}, ids)
						}
						if dense && set && tc.field == "camera" && value == tc.old {
							plan := explainQueryPlan(t, s, "SELECT n.id FROM nodes n JOIN content_versions cv ON cv.version_id=n.current_version_id WHERE "+compiled.predicate.sql, compiled.predicate.args...)
							require.NotContains(t, plan, "SCAN p")
						}
					}
					page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: q, Facets: []string{"camera"}}, nil)
					require.NoError(t, err)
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
	s := newTestStore(t)
	node := browsePhotoNode(t, s, "density.jpg", browseHash("density"), "image/jpeg")
	for i := range 3 {
		browsePhotoMetadata(t, s, node, fmt.Sprint("density", i), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(`Camera "A"`)))
		dense, err := (queryResolver{q: s.db}).photoMetadataHeadsFirst(t.Context(), `Camera "A"`)
		require.NoError(t, err)
		require.Equal(t, i >= 1, dense)
	}
	dense, err := (queryResolver{q: s.db}).photoMetadataHeadsFirst(t.Context(), "Rare")
	require.NoError(t, err)
	require.False(t, dense)
	for _, tc := range []struct {
		value string
		scan  bool
	}{
		{`Camera "A"`, false}, {"Rare", true},
	} {
		compiled, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: true}).compile(t.Context(), compilerQuery(t, fmt.Sprintf(`camera:%q`, tc.value)), queryResolver{q: s.db})
		require.NoError(t, err)
		plan := explainQueryPlan(t, s, "SELECT n.id FROM nodes n JOIN content_versions cv ON cv.version_id=n.current_version_id WHERE "+compiled.predicate.sql, compiled.predicate.args...)
		require.Equal(t, tc.scan, strings.Contains(plan, "SCAN p"), tc.value)
		if !tc.scan {
			require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
		}
	}
	for i := range 8 {
		other := browsePhotoNode(t, s, fmt.Sprintf("document-%d.txt", i), browseHash(fmt.Sprint("density-document", i)), "text/plain")
		browsePhotoMetadata(t, s, other, "document-fields", photoMetadataField("title", "pdf.info", "Title", photoString("Document")))
	}
	dense, err = (queryResolver{q: s.db}).photoMetadataHeadsFirst(t.Context(), `Camera "A"`)
	require.NoError(t, err)
	require.False(t, dense)
	compiled, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: true}).compile(t.Context(), compilerQuery(t, `camera:"Camera \"A\""`), queryResolver{q: s.db})
	require.NoError(t, err)
	plan := explainQueryPlan(t, s, "SELECT n.id FROM nodes n JOIN content_versions cv ON cv.version_id=n.current_version_id WHERE "+compiled.predicate.sql, compiled.predicate.args...)
	require.Contains(t, plan, "SCAN p")
	for i := range 7 {
		browsePhotoMetadata(t, s, node, fmt.Sprint("mixed-density", i), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(`Camera "A"`)))
		dense, err = (queryResolver{q: s.db}).photoMetadataHeadsFirst(t.Context(), `Camera "A"`)
		require.NoError(t, err)
		require.Equal(t, i == 6, dense)
	}
}

func TestPhotoMetadataMatchDensityLazy(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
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
		q := &photoStackGenerationQuerier{DB: s.db, beforeLoad: func() { calls++ }}
		_, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: tc.set}).compile(t.Context(), compilerQuery(t, tc.text), queryResolver{q: q})
		require.NoError(t, err)
		require.Equal(t, tc.want, calls, tc.text)
	}
}

func checkPhotoBrowseEligibility(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	photo := browsePhotoNode(t, s, "included.jpg", browseHash("included"), "image/jpeg")
	video := browsePhotoNode(t, s, "included.mp4", browseHash("video"), "video/mp4")
	browsePhotoNode(t, s, "ordinary.txt", browseHash("ordinary"), "text/plain")
	require.Equal(t, int64(2), browsePhotoPage(t, s, `{}`).Total)
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{}`), Facets: []string{"camera"}}
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Equal(t, page.Total, *page.Facets[0].Total)
	require.Equal(t, int64(1), browsePhotoPage(t, s, `{"filters":{"kinds":["video"]}}`).Total)
	asset, err := s.PhotoAssetForNode(t.Context(), photo.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetExcluded(t.Context(), asset.ID, asset.Revision, true)
	require.NoError(t, err)
	page, err = s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), page.Total)
	require.Equal(t, page.Total, *page.Facets[0].Total)
	require.Equal(t, video.ID, page.Items[0].NodeID)
	_, _, err = s.Trash(t.Context(), video.ID, video.Revision)
	require.NoError(t, err)
	require.Zero(t, browsePhotoPage(t, s, `{}`).Total)
	page, err = s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Zero(t, *page.Facets[0].Total)
}

func checkPhotoBrowsePagination(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	for i := range 7 {
		node := browsePhotoNode(t, s, fmt.Sprintf("capture-%d.jpg", i), browseHash(fmt.Sprintf("capture-%d", i)), "image/jpeg")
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
			browsePhotoMetadata(t, s, node, fmt.Sprintf("capture-fields-%d", i), photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp(date, date, document.SourceMetadataPrecisionFraction, document.SourceMetadataTimezoneUTC, "")))
		}
	}
	for _, direction := range []string{"asc", "desc"} {
		request := PhotoBrowseRequest{Query: snapshotTestQuery(t, sprintfPhotoSort("capture_time", direction)), PageSize: 2}
		seen := []string{}
		var boundary *PhotoBrowsePosition
		missingSeen := false
		previousKey := ""
		for {
			page, err := s.ListPhotoAssets(t.Context(), request, boundary)
			require.NoError(t, err)
			require.Equal(t, int64(7), page.Total)
			for _, row := range page.Items {
				require.NotContains(t, seen, row.AssetID)
				seen = append(seen, row.AssetID)
				if row.position.Missing {
					missingSeen = true
				} else {
					require.False(t, missingSeen)
					if previousKey != "" {
						if direction == "asc" {
							require.LessOrEqual(t, previousKey, row.position.Key)
						} else {
							require.GreaterOrEqual(t, previousKey, row.position.Key)
						}
					}
					previousKey = row.position.Key
				}
			}
			if page.Next == nil {
				break
			}
			boundary = page.Next
		}
		require.Len(t, seen, 7)
	}
	page := browsePhotoPage(t, s, `{"filters":{"capture_after":"2024-01-02","capture_before":"2024-01-03"}}`)
	require.Equal(t, int64(2), page.Total)
	all := browsePhotoPage(t, s, `{"sort":{"field":"capture_time"}}`)
	equalIDs := []string{}
	for _, row := range all.Items {
		if row.position.Key == "2024-01-02T03:04:05.123456789" {
			equalIDs = append(equalIDs, row.AssetID)
		}
	}
	require.True(t, slices.IsSorted(equalIDs))
	for _, field := range []string{"import_time", "name", "modified_at", "size", "media_type"} {
		require.Equal(t, int64(7), browsePhotoPage(t, s, sprintfPhotoSort(field, "desc")).Total)
	}
	for _, field := range []string{"path"} {
		_, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: snapshotTestQuery(t, sprintfPhotoSort(field, "asc"))}, nil)
		require.Error(t, err)
	}
}

func sprintfPhotoSort(field, direction string) string {
	return fmt.Sprintf(`{"sort":{"field":%q,"direction":%q}}`, field, direction)
}

func checkPhotoBrowseSnapshotAndCursorBinding(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	for i := range 3 {
		browsePhotoNode(t, s, fmt.Sprintf("saved-%d.jpg", i), browseHash(fmt.Sprintf("saved-%d", i)), "image/jpeg")
	}
	saved, err := s.CreateSavedQuery(t.Context(), "Photos", "", SavedQueryKindQuery, []byte(`{"filters":{"kinds":["photo"]}}`))
	require.NoError(t, err)
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"saved:Photos"}`), PageSize: 1}
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.NotNil(t, page.Next)
	beyond := *page.Next
	beyond.Key = "zzzz"
	empty, err := s.ListPhotoAssets(t.Context(), request, &beyond)
	require.NoError(t, err)
	require.Empty(t, empty.Items)
	require.Equal(t, int64(3), empty.Total)
	changed := request
	changed.PageSize = 2
	_, err = s.ListPhotoAssets(t.Context(), changed, page.Next)
	require.ErrorIs(t, err, ErrInvalidPhotoCursor)
	_, err = s.UpdateSavedQuery(t.Context(), saved.ID, saved.Revision, SavedQueryPatch{Payload: new([]byte(`{"filters":{"kinds":["photo"],"extensions":["jpg"]}}`))})
	require.NoError(t, err)
	_, err = s.ListPhotoAssets(t.Context(), request, page.Next)
	require.ErrorIs(t, err, ErrInvalidPhotoCursor)
}

func checkPhotoBrowseDuplicateScope(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	hash := browseHash("identical")
	ordinary := browsePhotoNode(t, s, "ordinary.bin", hash, "application/octet-stream")
	_, err := s.db.ExecContext(t.Context(), `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, ordinary.ID)
	require.NoError(t, err)
	browsePhotoNode(t, s, "one.jpg", hash, "image/jpeg")
	browsePhotoNode(t, s, "two.jpg", hash, "image/jpeg")
	require.Equal(t, int64(2), browsePhotoPage(t, s, `{}`).Total)
	require.Equal(t, int64(1), browsePhotoPage(t, s, `{"filters":{"collapse_duplicates":true}}`).Total)
}

func checkPhotoBrowseDuplicateCopies(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	stamp := func(node Node, at string) {
		_, err := s.db.ExecContext(ctx, `UPDATE nodes SET modified_at=$1 WHERE id=$2`, at, node.ID)
		require.NoError(t, err)
	}
	camera := func(node Node, fingerprint string) {
		browsePhotoMetadata(t, s, node, fingerprint, photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Camera A")))
	}
	// Three copies with a modified_at tie, so the node ID breaks it.
	tieHash := browseHash("copies-tie")
	tieFirst := browsePhotoNode(t, s, "tie-1.jpg", tieHash, "image/jpeg")
	tieSecond := browsePhotoNode(t, s, "tie-2.jpg", tieHash, "image/jpeg")
	tieThird := browsePhotoNode(t, s, "tie-3.jpg", tieHash, "image/jpeg")
	stamp(tieFirst, "2020-02-01T00:00:00.000000000Z")
	stamp(tieSecond, "2020-02-01T00:00:00.000000000Z")
	stamp(tieThird, "2020-02-01T00:00:00.000000000Z")
	camera(tieFirst, "copies-tie")
	// The earliest copy fails a name filter, so a later copy represents the photo.
	nameHash := browseHash("copies-name")
	earlyName := browsePhotoNode(t, s, "early.jpg", nameHash, "image/jpeg")
	lateName := browsePhotoNode(t, s, "late-only.jpg", nameHash, "image/jpeg")
	stamp(earlyName, "2020-01-01T00:00:00.000000000Z")
	stamp(lateName, "2020-03-01T00:00:00.000000000Z")
	camera(earlyName, "copies-name")
	// The earliest copy's asset is excluded, so it cannot represent the photo.
	skipHash := browseHash("copies-excluded")
	skipped := browsePhotoNode(t, s, "skipped.jpg", skipHash, "image/jpeg")
	kept := browsePhotoNode(t, s, "kept.jpg", skipHash, "image/jpeg")
	stamp(skipped, "2020-01-01T00:00:00.000000000Z")
	stamp(kept, "2020-04-01T00:00:00.000000000Z")
	camera(kept, "copies-excluded")
	asset, err := s.PhotoAssetForNode(ctx, skipped.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	unique := browsePhotoNode(t, s, "unique.jpg", browseHash("copies-unique"), "image/jpeg")
	camera(unique, "copies-unique")

	nodes := func(page PhotoBrowsePage) []int64 {
		ids := make([]int64, len(page.Items))
		for i, item := range page.Items {
			ids[i] = item.NodeID
		}
		return ids
	}
	for _, sort := range []string{"", `"sort":{"field":"capture_time","direction":"asc"},`, `"sort":{"field":"import_time","direction":"desc"},`} {
		page, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{
			Query:  snapshotTestQuery(t, `{`+sort+`"filters":{"collapse_duplicates":true}}`),
			Facets: []string{"camera"},
		}, nil)
		require.NoError(t, err, sort)
		require.Equal(t, int64(4), page.Total, sort)
		require.ElementsMatch(t, []int64{tieFirst.ID, earlyName.ID, kept.ID, unique.ID}, nodes(page), sort)
		require.Equal(t, int64(4), *page.Facets[0].Total, sort)
	}
	tag := func(name string, members ...Node) {
		created, err := s.CreateTag(ctx, name)
		require.NoError(t, err)
		for _, node := range members {
			_, err = s.AssignTag(ctx, created.ID, node.ID, node.Revision)
			require.NoError(t, err)
		}
	}
	tag("late", lateName)
	tag("later-ties", tieSecond, tieThird)
	// A filter only the later copies pass moves the representative onto them.
	page := browsePhotoPage(t, s, `{"syntax":"advanced","text":"tag:late","filters":{"collapse_duplicates":true}}`)
	require.Equal(t, int64(1), page.Total)
	require.Equal(t, []int64{lateName.ID}, nodes(page))
	page = browsePhotoPage(t, s, `{"syntax":"advanced","text":"tag:later-ties","filters":{"collapse_duplicates":true}}`)
	require.Equal(t, int64(1), page.Total)
	require.Equal(t, []int64{tieSecond.ID}, nodes(page))
}

func checkPhotoBrowseDuplicateStacksAndCounts(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "cli", "synthetic duplicate bursts")
	require.NoError(t, err)
	var frames []string
	for i := range 3 {
		stamp := time.Date(2024, 6, 10, 12, 0, i, 0, time.UTC).Format(time.RFC3339)
		frames = append(frames, stackPhoto(t, s, run, fmt.Sprintf("/shots/frame-%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond))
	}
	// A later copy of the middle frame, in another folder.
	copied, err := s.IngestFileExact(ctx, run, s.RootID(), "dup-frame.jpg", browseHash("/shots/frame-1.jpg"), 20, "image/jpeg", "/dups/dup-frame.jpg", "2024-01-01T00:00:00Z")
	require.NoError(t, err)
	copyAsset, err := s.PhotoAssetForNode(ctx, copied.ID)
	require.NoError(t, err)
	// An asset with two files: its JPEG has an earlier standalone copy.
	raw := browsePhotoNode(t, s, "pair.raw", browseHash("pair-raw"), "application/octet-stream")
	jpeg := browsePhotoNode(t, s, "pair.jpg", browseHash("pair-jpeg"), "image/jpeg")
	jpegAsset, err := s.PhotoAssetForNode(ctx, jpeg.ID)
	require.NoError(t, err)
	_, err = s.DetachPhotoFile(ctx, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, PhotoDetachOptions{})
	require.NoError(t, err)
	pair, err := s.PromotePhotoNode(ctx, raw.ID, nil, PhotoRoleRAW, "")
	require.NoError(t, err)
	pair, err = s.AttachPhotoFile(ctx, pair.ID, pair.Revision, jpeg.ID, PhotoRoleImage, nil)
	require.NoError(t, err)
	standalone := browsePhotoNode(t, s, "standalone.jpg", browseHash("pair-jpeg"), "image/jpeg")
	standaloneAsset, err := s.PhotoAssetForNode(ctx, standalone.ID)
	require.NoError(t, err)
	tag := func(name string, members ...Node) {
		created, err := s.CreateTag(ctx, name)
		require.NoError(t, err)
		for _, node := range members {
			var revision int64
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT revision FROM nodes WHERE id=$1`, node.ID).Scan(&revision))
			_, err = s.AssignTag(ctx, created.ID, node.ID, revision)
			require.NoError(t, err)
		}
	}
	tag("copyonly", copied)
	tag("pairjpeg", jpeg)
	tag("pairdup", jpeg, standalone)
	// Tagging touches modified_at, so order the copies afterward.
	for node, at := range map[int64]string{copied.ID: "2030", standalone.ID: "2020"} {
		_, err = s.db.ExecContext(ctx, `UPDATE nodes SET modified_at=$1 WHERE id=$2`, at+"-01-01T00:00:00.000000000Z", node)
		require.NoError(t, err)
	}

	collapsed := func(extra string) string {
		return `{` + extra + `"sort":{"field":"capture_time","direction":"asc"},"filters":{"collapse_duplicates":true}}`
	}
	all := append(slices.Clone(frames), pair.ID, standaloneAsset.ID)
	plain := PhotoBrowseRequest{Stacks: true, PageSize: 2, Query: snapshotTestQuery(t, `{"sort":{"field":"capture_time","direction":"asc"}}`)}
	request := plain
	request.Query = snapshotTestQuery(t, collapsed(""))
	pages, stacks := stackPages(t, s, request)
	var ids []string
	for _, page := range pages {
		ids = append(ids, page...)
	}
	// A stack shows one frame; its other members are listed on the stack.
	require.Len(t, stacks, 1)
	require.ElementsMatch(t, frames, stacks[0])
	require.ElementsMatch(t, all, append(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(frames, id) }), frames...))
	require.NotContains(t, ids, copyAsset.ID)
	// Stacking the collapsed pages matches stacking the uncollapsed ones.
	_, plainStacks := stackPages(t, s, plain)
	require.Len(t, plainStacks, 1)
	require.ElementsMatch(t, stacks[0], plainStacks[0])

	page := browsePhotoPage(t, s, collapsed(""))
	require.Equal(t, int64(5), page.Total)
	calendar, err := s.MaterializeQuerySnapshot(ctx, SnapshotRequest{FacetsOnly: true, Query: snapshotTestQuery(t, collapsed("")), Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Equal(t, int64(5), *facetByDimension(t, calendar, "capture_day").Total)
	require.Equal(t, int64(3), facetCounts(facetByDimension(t, calendar, "capture_day"))["2024-06-10"])

	for _, tc := range []struct {
		tag  string
		want []string
	}{
		{"copyonly", []string{copyAsset.ID}},
		{"pairjpeg", []string{pair.ID}},
		{"pairdup", []string{standaloneAsset.ID}},
	} {
		raw := collapsed(`"syntax":"advanced","text":"tag:` + tc.tag + `",`)
		page := browsePhotoPage(t, s, raw)
		require.Equal(t, int64(len(tc.want)), page.Total, tc.tag)
		require.Equal(t, tc.want, rowIDs(page.Items), tc.tag)
		filtered, err := s.MaterializeQuerySnapshot(ctx, SnapshotRequest{FacetsOnly: true, Query: snapshotTestQuery(t, raw), Facets: []string{"capture_day"}})
		require.NoError(t, err)
		require.Equal(t, int64(len(tc.want)), *facetByDimension(t, filtered, "capture_day").Total, tc.tag)
	}
}

// Text search ranks by relevance, which reads the collapsed population too.
func TestPhotoBrowseRelevanceCollapsesDuplicates(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	hash := browseHash("relevance-copies")
	first := browsePhotoNode(t, s, "alpha-first.jpg", hash, "image/jpeg")
	second := browsePhotoNode(t, s, "zeta-second.jpg", hash, "image/jpeg")
	_, err := s.db.ExecContext(t.Context(), `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, first.ID)
	require.NoError(t, err)
	other := browsePhotoNode(t, s, "alpha-other.jpg", browseHash("relevance-other"), "image/jpeg")
	for _, tc := range []struct {
		text string
		want []int64
	}{
		{"alpha", []int64{first.ID, other.ID}},
		{"zeta", []int64{second.ID}},
	} {
		page := browsePhotoPage(t, s, `{"text":"`+tc.text+`","sort":{"field":"relevance","direction":"desc"},"filters":{"collapse_duplicates":true}}`)
		var got []int64
		for _, item := range page.Items {
			got = append(got, item.NodeID)
		}
		require.Equal(t, int64(len(tc.want)), page.Total, tc.text)
		require.ElementsMatch(t, tc.want, got, tc.text)
	}
}

func checkPhotoBrowseSavedDuplicateScope(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	for _, scope := range []string{"excluded", "hidden"} {
		t.Run(scope, func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			hash := browseHash("saved-duplicate-scope")
			older := browsePhotoNode(t, s, "older.jpg", hash, "image/jpeg")
			included := browsePhotoNode(t, s, "included.jpg", hash, "image/jpeg")
			_, err := s.db.ExecContext(ctx, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, older.ID)
			require.NoError(t, err)
			asset, err := s.PhotoAssetForNode(ctx, older.ID)
			require.NoError(t, err)
			if scope == "hidden" {
				require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
				_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
			} else {
				_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
			}
			require.NoError(t, err)
			browsePhotoMetadata(t, s, included, "duplicate-camera", photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Camera A")))
			definition := `{"syntax":"advanced","text":"camera:\"Camera A\"","filters":{"collapse_duplicates":true}}`
			_, err = s.CreateSavedQuery(ctx, "Photo duplicates", "", SavedQueryKindQuery, []byte(definition))
			require.NoError(t, err)
			for _, raw := range []string{definition, `{"syntax":"advanced","text":"saved:\"Photo duplicates\""}`} {
				page, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: snapshotTestQuery(t, raw), Facets: []string{"camera", "lens"}}, nil)
				require.NoError(t, err)
				require.Len(t, page.Items, 1, raw)
				require.Equal(t, included.ID, page.Items[0].NodeID, raw)
				require.Equal(t, int64(1), *page.Facets[0].Total, raw)
			}
			if scope == "hidden" {
				token, _, err := s.UnlockPhotoHidden(ctx, "correct")
				require.NoError(t, err)
				page, err := s.ListPhotoAssets(WithPhotoHiddenToken(ctx, token), PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"saved:\"Photo duplicates\""}`), Hidden: true}, nil)
				require.NoError(t, err)
				require.Len(t, page.Items, 1)
				require.Equal(t, older.ID, page.Items[0].NodeID)
			}
			compiled := compileFixtureQuery(t, s, `saved:"Photo duplicates"`, query.Filters{})
			require.Equal(t, []int64{older.ID}, compiledFixtureIDs(t, s.db, compiled, ""),
				"document queries retain the %s photo as their duplicate representative", scope)
		})
	}
}

func TestSnapshotRejectsPhotoSorts(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, populated := range []bool{false, true} {
		if populated {
			browsePhotoNode(t, s, "sort.jpg", browseHash("sort-rejection"), "image/jpeg")
		}
		for _, field := range []string{"capture_time", "import_time", "added_time"} {
			value := snapshotTestQuery(t, sprintfPhotoSort(field, "asc"))
			_, err := s.MaterializeQuerySnapshot(t.Context(), SnapshotRequest{Query: value})
			require.ErrorContains(t, err, fmt.Sprintf("sort %q is only supported in Photos", field))
			saved, err := s.CreateSavedQuery(t.Context(), fmt.Sprintf("%s-%t", field, populated), "", SavedQueryKindQuery, []byte(sprintfPhotoSort(field, "asc")))
			require.NoError(t, err)
			options := defaultSnapshotMaterializeOptions()
			options.SavedQuery = &savedQuerySnapshotInput{ID: saved.ID, ExpectedRevision: saved.Revision}
			_, err = s.materializeQuerySnapshot(t.Context(), SnapshotRequest{}, options)
			require.ErrorContains(t, err, fmt.Sprintf("sort %q is only supported in Photos", field))
		}
	}
}

func TestPhotoBrowseCaptureTimeTolerance(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for i, stamp := range []string{"2024-01-02T3", "2024-01-02T3:04", "2024-01-02T3:04:05", "2024-01-02T3:04:05.123", "2024-01-02T03:04:05", "2024-01-02T03:04:05"} {
		node := browsePhotoNode(t, s, fmt.Sprintf("tolerant-%d.jpg", i), browseHash(fmt.Sprintf("tolerant-%d", i)), "image/jpeg")
		precision := []document.SourceMetadataTimestampPrecision{document.SourceMetadataPrecisionHour, document.SourceMetadataPrecisionMinute, document.SourceMetadataPrecisionSecond, document.SourceMetadataPrecisionFraction, document.SourceMetadataPrecisionSecond, document.SourceMetadataPrecisionSecond}[i]
		value := photoTimestamp(stamp, stamp, precision, document.SourceMetadataTimezoneOmitted, "")
		if i >= 4 {
			// Source metadata can retain unreadable text without claiming a normalized timestamp.
			value = photoString("unreadable date")
		}
		browsePhotoMetadata(t, s, node, fmt.Sprintf("tolerant-fields-%d", i),
			photoMetadataField("created", "image.exif", "DateTimeOriginal", value))
	}
	browsePhotoNode(t, s, "absent.jpg", browseHash("tolerant-absent"), "image/jpeg")
	for _, direction := range []string{"asc", "desc"} {
		request := PhotoBrowseRequest{Query: snapshotTestQuery(t, sprintfPhotoSort("capture_time", direction)), PageSize: 2}
		var boundary *PhotoBrowsePosition
		seen := map[string]bool{}
		missing := 0
		previousKey := ""
		for {
			page, err := s.ListPhotoAssets(t.Context(), request, boundary)
			require.NoError(t, err)
			require.Equal(t, int64(7), page.Total)
			for _, row := range page.Items {
				require.False(t, seen[row.AssetID])
				seen[row.AssetID] = true
				if row.position.Missing {
					missing++
				} else {
					require.Zero(t, missing)
					if previousKey != "" {
						if direction == "asc" {
							require.LessOrEqual(t, previousKey, row.position.Key)
						} else {
							require.GreaterOrEqual(t, previousKey, row.position.Key)
						}
					}
					previousKey = row.position.Key
				}
				if row.Name == "tolerant-2.jpg" {
					require.Equal(t, "2024-01-02T3:04:05", *row.Fields.CaptureTime)
					require.Equal(t, "2024-01-02T03:04:05.000000000", row.position.Key)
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
		page := browsePhotoPage(t, s, raw)
		require.Equal(t, int64(4), page.Total)
		for _, row := range page.Items {
			require.NotContains(t, []string{"tolerant-4.jpg", "tolerant-5.jpg", "absent.jpg"}, row.Name)
		}
	}
}

func checkPhotoBrowsePreviewStates(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	node := browsePhotoNode(t, s, "previews.jpg", browseHash("preview-source"), "image/jpeg")
	recipe := visualPreviewRecipe()
	recipe.MaxEdgePixels = 512
	canonical := readyVisualPreviewWithRecipe(t, node.BlobHash, browseHash("preview-output"), 9, recipe)
	ready, err := s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, canonical, &BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	failedRecipe := recipe
	failedRecipe.MaxEdgePixels = 2560
	failed, err := s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, terminalVisualPreviewWithRecipe(t, node.BlobHash, failedRecipe, document.VisualPreviewFailed, "decode_failed"), nil)
	require.NoError(t, err)
	unsupported, err := s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, terminalVisualPreviewWithRecipe(t, node.BlobHash, visualPreviewRecipe(), document.VisualPreviewUnsupported, "unsupported_media_type"), nil)
	require.NoError(t, err)
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{}`), Recipes: map[string]string{"grid": ready.RecipeFingerprint, "fit": failed.RecipeFingerprint, "large": unsupported.RecipeFingerprint}}
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "ready", page.Items[0].Previews["grid"].State)
	require.Equal(t, "failed", page.Items[0].Previews["fit"].State)
	require.Equal(t, "unsupported", page.Items[0].Previews["large"].State)
}

func checkPhotoPreviewGenerationBinding(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "bound.jpg", browseHash("bound-source"), "image/jpeg")
	asset, err := s.PhotoAssetForNode(ctx, node.ID)
	require.NoError(t, err)
	generation, err := s.PublishVisualPreviewGeneration(ctx, node.CurrentVersionID, readyVisualPreview(t, node.BlobHash, browseHash("bound-output"), 9), &BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	view, err := s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", "")
	require.NoError(t, err)
	require.Equal(t, generation.Checksum, view.Generation.Checksum)
	other := browsePhotoNode(t, s, "other.jpg", browseHash("other-source"), "image/jpeg")
	otherAsset, err := s.PhotoAssetForNode(ctx, other.ID)
	require.NoError(t, err)
	_, err = s.PhotoVisualPreviewByGeneration(ctx, otherAsset.ID, generation.GenerationID, "", "")
	require.ErrorIs(t, err, ErrNotFound)
	_, _, err = s.ReplaceContent(ctx, node.ID, node.Revision, browseHash("replacement-source"), 20, "image/jpeg")
	require.NoError(t, err)
	_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", "")
	require.ErrorIs(t, err, ErrNotFound)
	asset, err = s.PhotoAssetByID(ctx, asset.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, "", "")
	require.ErrorIs(t, err, ErrNotFound)
}

func browseHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func TestPhotoQueryUsesCompiledPopulation(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "cli", "Synthetic photo collection")
	require.NoError(t, err)
	node, err := s.IngestFileExact(ctx, run, s.RootID(), "collected.jpg", browseHash("collected-photo"), 20, "image/jpeg", "collected.jpg", "")
	require.NoError(t, err)
	_, err = s.SetCollectionLabel(ctx, run.ID(), 1, new("Synthetic photo collection"))
	require.NoError(t, err)
	tag, err := s.CreateTag(ctx, "photo-selection")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, node.ID, node.Revision)
	require.NoError(t, err)
	seedCompiledLegacyText(t, s, node, "synthetic cobalt landscape")
	browsePhotoMetadata(t, s, node, "collected-fields", photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Synthetic Camera")), photoMetadataField("image.exif.iso", "image.exif", "ISO", photoInteger(400)), photoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", photoString("0")), photoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", photoString("179")))
	_, err = s.CreateSavedQuery(ctx, "Photo source", "", SavedQueryKindQuery, []byte(`{"filters":{"cameras":["Synthetic Camera"]}}`))
	require.NoError(t, err)
	_, err = s.CreateSavedQuery(ctx, "Nested photo source", "", SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"saved:\"Photo source\""}`))
	require.NoError(t, err)
	queryValue := snapshotTestQuery(t, `{"syntax":"advanced","text":"saved:\"Nested photo source\" AND tag:photo-selection AND collection:\"Synthetic photo collection\" AND cobalt AND iso:400 AND gps:\"-1,170,1,-170\""}`)
	compiled, err := s.CompileQuery(ctx, queryValue)
	require.NoError(t, err)
	require.Len(t, compiled.Dependencies, 4)
	page, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: queryValue}, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), page.Total)
	require.Equal(t, node.ID, page.Items[0].NodeID)
	snapshot, err := s.MaterializeQuerySnapshot(ctx, SnapshotRequest{Query: queryValue})
	require.NoError(t, err)
	require.Len(t, snapshot.Rows, 1)
	require.Equal(t, node.ID, snapshot.Rows[0].NodeID)
	require.Zero(t, browsePhotoPage(t, s, `{"filters":{"iso_min":401}}`).Total)
	require.Zero(t, browsePhotoPage(t, s, `{"filters":{"gps_bounds":{"south":"-1","west":"-170","north":"1","east":"170"}}}`).Total)
}

func checkPhotoBrowseCurrentLiveMembers(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "current.jpg", browseHash("current-a"), "image/jpeg")
	originalVersion := node.CurrentVersionID
	browsePhotoMetadata(t, s, node, "current-fields-a", photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("A")))
	node, _, err := s.ReplaceContent(ctx, node.ID, node.Revision, browseHash("current-b"), 20, "image/jpeg")
	require.NoError(t, err)
	browsePhotoMetadata(t, s, node, "current-fields-b", photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("B")))
	replacementVersion := node.CurrentVersionID
	require.Zero(t, browsePhotoPage(t, s, `{"filters":{"cameras":["A"]}}`).Total)
	require.Equal(t, int64(1), browsePhotoPage(t, s, `{"filters":{"cameras":["B"]}}`).Total)
	node, _, _, err = s.RevertContent(ctx, node.ID, node.Revision, originalVersion)
	require.NoError(t, err)
	require.NotEqual(t, originalVersion, node.CurrentVersionID)
	require.Zero(t, browsePhotoPage(t, s, `{"filters":{"cameras":["B"]}}`).Total)
	require.Equal(t, int64(1), browsePhotoPage(t, s, `{"filters":{"cameras":["A"]}}`).Total)
	_, err = s.PruneContentVersions(ctx, node.ID, node.Revision, VersionPruneSelector{VersionIDs: []string{replacementVersion}}, true)
	require.NoError(t, err)
	require.Zero(t, browsePhotoPage(t, s, `{"filters":{"cameras":["B"]}}`).Total)
	node, err = s.NodeByID(ctx, node.ID)
	require.NoError(t, err)
	directory, err := s.Mkdir(ctx, s.RootID(), "Trashed photos")
	require.NoError(t, err)
	_, _, err = s.Move(ctx, node.ID, directory.ID, node.Name, node.Revision)
	require.NoError(t, err)
	directory, err = s.NodeByID(ctx, directory.ID)
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, directory.ID, directory.Revision)
	require.NoError(t, err)
	require.Zero(t, browsePhotoPage(t, s, `{}`).Total)
}

func checkPhotoBrowseDisplayAuthorityAndRotation(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	raw := browsePhotoNode(t, s, "display.raw", browseHash("display-raw"), "application/octet-stream")
	jpeg := browsePhotoNode(t, s, "display.jpg", browseHash("display-jpeg"), "image/jpeg")
	jpegAsset, err := s.PhotoAssetForNode(ctx, jpeg.ID)
	require.NoError(t, err)
	_, err = s.DetachPhotoFile(ctx, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, PhotoDetachOptions{})
	require.NoError(t, err)
	asset, err := s.PromotePhotoNode(ctx, raw.ID, nil, PhotoRoleRAW, "")
	require.NoError(t, err)
	asset, err = s.AttachPhotoFile(ctx, asset.ID, asset.Revision, jpeg.ID, PhotoRoleImage, nil)
	require.NoError(t, err)
	_, err = editPhotoAuthored(ctx, s, []PhotoAuthoredTarget{{FileID: fileByRole(asset.Files, PhotoRoleRAW).ID, Revision: 1, Patch: PhotoAuthoredPatch{Rotation: new(90)}}})
	require.NoError(t, err)
	compact, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: snapshotTestQuery(t, `{}`), Recipes: map[string]string{"grid": "grid"}}, nil)
	require.NoError(t, err)
	require.Len(t, compact.Items, 1)
	require.Equal(t, 90, compact.Items[0].Rotation)
	page := browsePhotoPage(t, s, `{}`)
	require.Equal(t, raw.ID, page.Items[0].NodeID)
	require.Equal(t, raw.CreatedAt, page.Items[0].ImportTime)
	_, err = s.SetPhotoSettings(ctx, 1, PhotoSettingsUpdate{Preference: new("image")})
	require.NoError(t, err)
	page = browsePhotoPage(t, s, `{}`)
	require.Equal(t, jpeg.ID, page.Items[0].NodeID)
	require.Equal(t, jpeg.CreatedAt, page.Items[0].ImportTime)
	compact, err = s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: snapshotTestQuery(t, `{}`), Recipes: map[string]string{"grid": "grid"}}, nil)
	require.NoError(t, err)
	require.Equal(t, 0, compact.Items[0].Rotation)
	asset, err = s.PhotoAssetByID(ctx, asset.ID)
	require.NoError(t, err)
	rawID := fileByRole(asset.Files, PhotoRoleRAW).ID
	asset, err = s.SetPhotoDisplay(ctx, asset.ID, asset.Revision, &rawID)
	require.NoError(t, err)
	require.Equal(t, raw.ID, browsePhotoPage(t, s, `{}`).Items[0].NodeID)
	asset, err = s.DetachPhotoFile(ctx, asset.ID, asset.Revision, rawID, PhotoDetachOptions{})
	require.NoError(t, err)
	require.Equal(t, jpeg.ID, browsePhotoPage(t, s, `{}`).Items[0].NodeID)
	jpegID := fileByRole(asset.Files, PhotoRoleImage).ID
	_, err = s.DetachPhotoFile(ctx, asset.ID, asset.Revision, jpegID, PhotoDetachOptions{})
	require.NoError(t, err)
	require.Zero(t, browsePhotoPage(t, s, `{}`).Total)
}

func checkPhotoBrowseReadSnapshot(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "snapshot.jpg", browseHash("snapshot-source"), "image/jpeg")
	canonicalA := photoCanonical(t, photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("A")))
	canonicalB := photoCanonical(t, photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("B")))
	_, err := s.PublishSourceMetadata(ctx, node.BlobHash, browseHash("snapshot-a"), canonicalA)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		for i := range 30 {
			canonical, fingerprint := canonicalA, browseHash("snapshot-a")
			if i%2 == 0 {
				canonical, fingerprint = canonicalB, browseHash("snapshot-b")
			}
			if _, err := s.PublishSourceMetadata(ctx, node.BlobHash, fingerprint, canonical); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"filters":{"cameras":["A"]}}`)}
	for range 60 {
		page, err := s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err)
		require.Equal(t, int64(len(page.Items)), page.Total)
		if len(page.Items) > 0 {
			require.Equal(t, "A", *page.Items[0].Fields.CameraModel)
		}
	}
	require.NoError(t, <-done)
}

func checkPhotoBrowseLocalCaptureDate(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	for _, tc := range []struct{ name, stamp, offset string }{
		{"january-1.jpg", "2024-01-01T23:30-08:00", "-08:00"},
		{"january-2.jpg", "2024-01-02T00:30+14:00", "+14:00"},
	} {
		node := browsePhotoNode(t, s, tc.name, browseHash(tc.name), "image/jpeg")
		browsePhotoMetadata(t, s, node, tc.name, photoMetadataField("created", "image.exif", "DateTimeOriginal",
			photoTimestamp(tc.stamp, tc.stamp, document.SourceMetadataPrecisionMinute,
				document.SourceMetadataTimezoneOffset, tc.offset)))
	}
	for _, raw := range []string{
		`{"filters":{"capture_after":"2024-01-01","capture_before":"2024-01-02"}}`,
		`{"syntax":"advanced","text":"capture_after:2024-01-01 AND capture_before:2024-01-02"}`,
	} {
		page := browsePhotoPage(t, s, raw)
		require.Len(t, page.Items, 1)
		require.Equal(t, "january-1.jpg", page.Items[0].Name)
	}
	page := browsePhotoPage(t, s, `{"sort":{"field":"capture_time","direction":"asc"}}`)
	require.Equal(t, "january-2.jpg", page.Items[0].Name, "sorting still uses the recorded offset")
}

func checkPhotoBrowseCameraAndLensIgnoreCase(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	node := browsePhotoNode(t, s, "camera.jpg", browseHash("camera-case"), "image/jpeg")
	browsePhotoMetadata(t, s, node, "camera-case",
		photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("SONY")),
		photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Straße")))
	for _, raw := range []string{
		`{"filters":{"cameras":["sony"],"lenses":["STRASSE"]}}`,
		`{"syntax":"advanced","text":"camera:sony AND lens:STRASSE"}`,
	} {
		page := browsePhotoPage(t, s, raw)
		require.Len(t, page.Items, 1)
		require.Equal(t, node.ID, page.Items[0].NodeID)
	}
}

func checkPhotoBrowseContinuationRetainsFirstTotal(t *testing.T, open func(*testing.T) *Store) {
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
				browsePhotoNode(t, s, name, browseHash(name), "image/jpeg")
			}
			request := PhotoBrowseRequest{Query: snapshotTestQuery(t, tc.query), PageSize: 1}
			first, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Len(t, first.Items, 1)
			require.Equal(t, "a.jpg", first.Items[0].Name)
			require.NotNil(t, first.Next)
			browsePhotoNode(t, s, tc.inserted, browseHash(tc.inserted), "image/jpeg")
			next, err := s.ListPhotoAssets(t.Context(), request, first.Next)
			require.NoError(t, err)
			require.Len(t, next.Items, 1)
			require.Equal(t, int64(2), next.Total)
			require.Equal(t, tc.next, next.Items[0].Name)
			fresh, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, int64(3), fresh.Total)
		})
	}
}

func TestPhotoSearchFacetsRespectVisibilityAuthoredAndEmptyValues(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	assertSelectedFacet := func(facet SnapshotFacet, key string) {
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
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), browseHash(fmt.Sprint("scope", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, fmt.Sprint("scope", i), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Canon")))
		asset, err := s.PhotoAssetForNode(ctx, node.ID)
		require.NoError(t, err)
		_, err = editPhotoAuthored(ctx, s, []PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: PhotoAuthoredPatch{Rating: new(rating), Flag: new("pick"), Label: new("red")}}})
		require.NoError(t, err)
		if i == 1 {
			_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
			require.NoError(t, err)
		}
	}
	_, err := s.CreateSavedQuery(ctx, "Rated harbor", "", SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"harbor AND rating:5 AND flag:pick AND label:red","filters":{"collapse_duplicates":true}}`))
	require.NoError(t, err)
	token, _, err := s.UnlockPhotoHidden(ctx, "correct")
	require.NoError(t, err)
	for _, hidden := range []bool{false, true} {
		for _, field := range []string{"name", "relevance"} {
			for i, raw := range []string{
				`{"filters":{"rating_min":5,"rating_max":5,"flags":["pick"],"labels":["red"]}}`,
				`{"syntax":"advanced","text":"saved:\"Rated harbor\""}`,
			} {
				value := snapshotTestQuery(t, raw)
				value.Sort.Field = field
				request := PhotoBrowseRequest{Query: value, Hidden: hidden, Facets: []string{"camera", "rating", "flag", "label"}}
				page, err := s.ListPhotoAssets(WithPhotoHiddenToken(ctx, token), request, nil)
				require.NoError(t, err)
				require.Equal(t, int64(1), page.Total)
				require.Len(t, page.Items, 1)
				require.Len(t, page.Facets, 4)
				require.Equal(t, int64(1), *page.Facets[0].Total)
				require.Equal(t, int64(1), page.Facets[0].Values[0].Count)
				if i == 0 && !hidden && field == "name" {
					for dimension, key := range map[string]string{"rating": "5", "flag": "pick", "label": "red"} {
						assertSelectedFacet(facetByDimension(t, SnapshotProjection{Facets: page.Facets}, dimension), key)
					}
				}
			}
		}
	}
	unratedNode := browsePhotoNode(t, s, "unrated.jpg", browseHash("unrated-facets"), "image/jpeg")
	unratedAsset, err := s.PhotoAssetForNode(ctx, unratedNode.ID)
	require.NoError(t, err)
	unratedQuery := snapshotTestQuery(t, fmt.Sprintf(`{"filters":{"asset_ids":[%q],"rating_min":0,"rating_max":0,"flags":[""],"labels":[""]}}`, unratedAsset.ID))
	unrated, err := s.ListPhotoAssets(WithPhotoHiddenToken(ctx, token), PhotoBrowseRequest{Query: unratedQuery, Facets: []string{"rating", "flag", "label"}}, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, unrated.Total)
	require.Len(t, unrated.Facets, 3)
	expectedKeys := map[string]string{"rating": "0", "flag": "none", "label": "none"}
	for _, facet := range unrated.Facets {
		assertSelectedFacet(facet, expectedKeys[facet.Dimension])
	}
	require.NoError(t, s.LockPhotoHidden(ctx))
	_, err = s.ListPhotoAssets(WithPhotoHiddenToken(ctx, token), PhotoBrowseRequest{Query: snapshotTestQuery(t, `{}`), Hidden: true, Facets: []string{"camera"}}, nil)
	require.ErrorIs(t, err, ErrHiddenLocked)
}

func TestPhotoBrowseRelevanceWithSharedPredicates(t *testing.T) {
	t.Parallel()
	s, _, _, profile := collectionCoverageFixture(t, 0)
	hash := browseHash("harbor-duplicate")
	complete := browsePhotoNode(t, s, "harbor-complete.jpg", hash, "image/jpeg")
	partial := browsePhotoNode(t, s, "harbor-partial.jpg", hash, "image/jpeg")
	browsePhotoNode(t, s, "harbor-unprocessed.jpg", browseHash("harbor-unique"), "image/jpeg")
	collectionCoveragePublish(t, s, complete, profile, "complete")
	collectionCoveragePublish(t, s, partial, profile, "partial")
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
			page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{
				Query:    snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","filters":`+tc.filters+`,"sort":{"field":"relevance","direction":"desc"}}`),
				Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
			}, nil)
			require.NoError(t, err)
			require.Equal(t, int64(len(tc.want)), page.Total)
			names := make([]string, len(page.Items))
			for i, item := range page.Items {
				names[i] = item.Name
			}
			require.ElementsMatch(t, tc.want, names)
		})
	}
}

func mustPhotoCompiled(t *testing.T, s *Store, value query.Query) CompiledQuery {
	t.Helper()
	compiled, err := (queryCompiler{photoDisplayMetadata: true}).compile(t.Context(), value, queryResolver{q: s.db, postgres: s.postgresSchema != ""})
	require.NoError(t, err)
	return compiled
}

func TestPhotoLexicalActiveHeads(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	node := browsePhotoNode(t, s, "holiday.jpg", browseHash("holiday"), "image/jpeg")
	browsePhotoMetadata(t, s, node, "one", photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Canon")), photoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", photoString("48.8566")), photoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", photoString("2.3522")))
	locationPage := browsePhotoPage(t, s, `{"text":"Paris","sort":{"field":"relevance"}}`)
	require.Equal(t, int64(1), locationPage.Total)
	label := *locationPage.Items[0].Fields.LocationLabel
	require.Equal(t, int64(1), browsePhotoPage(t, s, fmt.Sprintf(`{"filters":{"locations":[%q]}}`, label)).Total)
	require.Zero(t, browsePhotoPage(t, s, `{"filters":{"locations":["Paris"]}}`).Total)
	require.Equal(t, int64(1), browsePhotoPage(t, s, `{"text":"Canon","sort":{"field":"relevance"}}`).Total)
	value := snapshotTestQuery(t, `{"text":"Canon"}`)
	snapshot, err := s.MaterializeQuerySnapshot(t.Context(), SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Empty(t, snapshot.Rows)
	hits, _, err := s.SearchPageWithOptions(t.Context(), "Canon", 50, SearchOptions{})
	require.NoError(t, err)
	require.Empty(t, hits)
	browsePhotoMetadata(t, s, node, "two", photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Nikon")))
	require.Zero(t, browsePhotoPage(t, s, `{"text":"Canon","sort":{"field":"relevance"}}`).Total)
	require.Equal(t, int64(1), browsePhotoPage(t, s, `{"text":"Nikon","sort":{"field":"relevance"}}`).Total)
}

func TestPhotoYearFacetSelectionRequiresWholeYear(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		after, before string
		selected      bool
	}{
		{"2024-01-01", "2025-01-01", true}, {"2024-01-01", "2024-06-01", false}, {"2024-01-01", "", false}, {"9999-01-01", "", true},
	} {
		value := snapshotTestQuery(t, `{}`)
		value.Filters.CaptureAfter, value.Filters.CaptureBefore = tc.after, tc.before
		require.Equal(t, tc.selected, snapshotFacetSelected(value, "year")[tc.after[:4]])
	}
}

func TestPhotoRankingRetainedContentEvidence(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"legacy", "active_generation"} {
		t.Run(source, func(t *testing.T) {
			s, _ := newRenditionCatalogFixture(t)
			profile := catalogProcessingProfile(t, false)
			var nodes []Node
			for i := range 2 {
				node := browsePhotoNode(t, s, fmt.Sprintf("retained-%d.jpg", i), browseHash(fmt.Sprint("retained", i)), "image/jpeg")
				nodes = append(nodes, node)
				text := "harbor " + strings.Repeat("filler ", 39)
				if i == 1 {
					text = strings.Repeat("harbor ", 20) + strings.Repeat("filler ", 20)
				}
				if source == "legacy" {
					require.NoError(t, s.RecordExtraction(t.Context(), ExtractionResult{BlobHash: node.BlobHash, Extractor: "synthetic", ExtractorVersion: 1, Status: ExtractionOK, Text: text}))
					_, err := s.db.ExecContext(t.Context(), `INSERT INTO text_searchable_versions(version_id) VALUES(?)`, node.CurrentVersionID)
					require.NoError(t, err)
				} else {
					build := lexicalSearchBuild(s, profile, browseHash(fmt.Sprint("retained-build", i)), text)
					build.SourceSHA256 = node.BlobHash
					require.NoError(t, s.StageRenditionBuild(t.Context(), build))
					attachment := RenditionAttachmentRecord{ID: browseHash(fmt.Sprint("retained-attachment", i)), VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: embeddingCatalogTime}
					require.NoError(t, publishRenditionForTest(t, s, attachment, embeddingCatalogTime, browseHash(fmt.Sprint("retained-generation", i))))
				}
			}
			filename := browsePhotoNode(t, s, "harbor.jpg", browseHash("retained-filename"), "image/jpeg")
			request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"text":"harbor","sort":{"field":"relevance","direction":"desc"}}`), PageSize: 1}
			metadata := browsePhotoNode(t, s, "metadata.jpg", browseHash("retained-metadata"), "image/jpeg")
			browsePhotoMetadata(t, s, metadata, "retained-metadata-fields", photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("harbor")))
			expected := []int64{filename.ID, metadata.ID, nodes[1].ID, nodes[0].ID}
			request.PageSize = len(expected)
			page, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, int64(4), page.Total)
			require.Len(t, page.Items, len(expected))
			require.Nil(t, page.Next)
			for i, id := range expected {
				require.Equal(t, id, page.Items[i].NodeID)
			}
			if source == "active_generation" {
				request.Coverage = CoverageSelection{Configuration: "configured", ProfileFingerprint: browseHash("other-profile")}
				page, err := s.ListPhotoAssets(t.Context(), request, nil)
				require.NoError(t, err)
				require.Equal(t, int64(2), page.Total)
			}
		})
	}
	t.Run("sibling authored evidence outranks retained content and technical metadata", func(t *testing.T) {
		s, _ := newRenditionCatalogFixture(t)
		asset := authoredPair(t, s)
		_, err := s.SetPhotoSettings(t.Context(), 1, PhotoSettingsUpdate{Preference: new("image")})
		require.NoError(t, err)
		display := fileByRole(asset.Files, PhotoRoleImage)
		_, err = editPhotoAuthored(t.Context(), s, []PhotoAuthoredTarget{{FileID: display.ID, Revision: display.Revision, Patch: PhotoAuthoredPatch{Caption: new("harbor")}}})
		require.NoError(t, err)
		content := browsePhotoNode(t, s, "retained.cr2", browseHash("retained raw"), "application/octet-stream")
		retained, err := s.PromotePhotoNode(t.Context(), content.ID, nil, PhotoRoleRAW, "")
		require.NoError(t, err)
		require.NoError(t, s.RecordExtraction(t.Context(), ExtractionResult{BlobHash: content.BlobHash, Extractor: "synthetic", ExtractorVersion: 1, Status: ExtractionOK, Text: "harbor"}))
		_, err = s.db.ExecContext(t.Context(), `INSERT INTO text_searchable_versions(version_id) VALUES(?)`, content.CurrentVersionID)
		require.NoError(t, err)
		page := browsePhotoPage(t, s, `{"text":"harbor","filters":{"extensions":["cr2"]},"sort":{"field":"relevance","direction":"desc"}}`)
		require.Equal(t, []string{asset.ID, retained.ID}, []string{page.Items[0].AssetID, page.Items[1].AssetID})
		raw := fileByRole(asset.Files, PhotoRoleRAW)
		_, err = editPhotoAuthored(t.Context(), s, []PhotoAuthoredTarget{{FileID: raw.ID, Revision: raw.Revision, Patch: PhotoAuthoredPatch{Caption: new("mountain")}}})
		require.NoError(t, err)
		node := browsePhotoNode(t, s, "plain.jpg", browseHash("technical-mountain"), "image/jpeg")
		browsePhotoMetadata(t, s, node, "technical-mountain", photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("mountain mountain mountain")))
		page = browsePhotoPage(t, s, `{"text":"mountain","sort":{"field":"relevance","direction":"desc"}}`)
		require.Len(t, page.Items, 2)
		require.Equal(t, asset.ID, page.Items[0].AssetID)
	})
}

func TestPhotoFacetRawOperandsAndBudgets(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	raw := strings.Repeat("ß", 200)
	var invalidAssetID string
	var assetIDs []string
	var nodes []Node
	for i, model := range []string{raw, strings.Repeat("ss", 200)} {
		node := browsePhotoNode(t, s, fmt.Sprintf("raw-operand-%d.jpg", i), browseHash(fmt.Sprint("raw-operand", i)), "image/jpeg")
		nodes = append(nodes, node)
		asset, err := s.PhotoAssetForNode(t.Context(), node.ID)
		require.NoError(t, err)
		assetIDs = append(assetIDs, asset.ID)
		date := "2024-02-01"
		if i == 1 {
			date = "2024-08-01"
			asset, err := s.PhotoAssetForNode(t.Context(), node.ID)
			require.NoError(t, err)
			invalidAssetID = asset.ID
		}
		browsePhotoMetadata(t, s, node, fmt.Sprint("raw-operand", i), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(model)), photoMetadataField("image.exif.lens_make", "image.exif", "LensMake", photoString(model)), photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString(model)), photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp(date, date, document.SourceMetadataPrecisionDate, document.SourceMetadataTimezoneOmitted, "")))
	}
	oversized := strings.Repeat("x", 300)
	node := browsePhotoNode(t, s, "oversized.jpg", browseHash("oversized"), "image/jpeg")
	browsePhotoMetadata(t, s, node, "oversized", photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(oversized)), photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp("2025-01-01", "2025-01-01", document.SourceMetadataPrecisionDate, document.SourceMetadataTimezoneOmitted, "")))
	value := snapshotTestQuery(t, `{}`)
	page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: value, Facets: []string{"camera", "year", "lens"}}, nil)
	require.NoError(t, err)
	facets := page.Facets
	require.Equal(t, SnapshotFacetValue{Key: raw, Label: raw, Count: 2}, facets[0].Values[0])
	require.Equal(t, int64(3), *facets[1].Total)
	require.Equal(t, []SnapshotFacetValue{{Key: raw, Label: raw, Count: 2}}, facets[2].Values)
	require.Equal(t, int64(3), *facets[2].Total)
	require.Equal(t, int64(1), *facets[2].Missing)
	page, err = s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: value, Facets: []string{"camera"}}, nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), page.Facets[0].Values[0].Count)
	require.Equal(t, raw, page.Facets[0].Values[0].Key)
	require.Equal(t, SnapshotFacetValue{Key: oversized, Label: oversized, Count: 1}, page.Facets[0].Values[1])
	require.Zero(t, *page.Facets[0].Missing)
	options := defaultSnapshotMaterializeOptions()
	options.FacetMemberLimit = 1
	facets, err = materializeSharedPhotoFacets(t.Context(), s.db, mustPhotoCompiled(t, s, value), "", CoverageSelection{}, []string{"camera", "year"}, options)
	require.NoError(t, err)
	require.False(t, facets[0].Available)
	require.Equal(t, "member_budget_exceeded", facets[0].Reason)
	options.FacetMemberLimit = 100
	options.MaxSerializedBytes = 1
	facets, err = materializeSharedPhotoFacets(t.Context(), s.db, mustPhotoCompiled(t, s, value), "", CoverageSelection{}, []string{"camera", "year"}, options)
	require.NoError(t, err)
	require.Equal(t, "byte_budget_exceeded", facets[0].Reason)
	require.Equal(t, int64(2), browsePhotoPage(t, s, fmt.Sprintf(`{"filters":{"cameras":[%q]}}`, raw)).Total)
	for _, tc := range []struct{ dimension, filter string }{{"camera", "cameras"}, {"lens", "lenses"}} {
		selected := snapshotTestQuery(t, fmt.Sprintf(`{"filters":{"asset_ids":[%q],%q:[%q]}}`, invalidAssetID, tc.filter, raw))
		page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: selected, Facets: []string{tc.dimension}}, nil)
		require.NoError(t, err)
		facets := page.Facets
		require.Equal(t, SnapshotFacetValue{Key: raw, Label: raw, Count: 1, Selected: true}, facets[0].Values[0])
		require.Equal(t, int64(1), browsePhotoPage(t, s, fmt.Sprintf(`{"filters":{"asset_ids":[%q],%q:[%q]}}`, invalidAssetID, tc.filter, facets[0].Values[0].Key)).Total)
	}
	for _, name := range []string{"First album", "Second album"} {
		album, err := s.CreatePhotoSet(t.Context(), name)
		require.NoError(t, err)
		_, err = s.ChangePhotoSetMembers(t.Context(), album.ID, album.Revision, true, PhotoSetSelection{AssetIDs: assetIDs})
		require.NoError(t, err)
	}
	deletedOnly, err := s.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	deletedAlbum, err := s.CreatePhotoSet(t.Context(), "Deleted album")
	require.NoError(t, err)
	deletedAlbum, err = s.ChangePhotoSetMembers(t.Context(), deletedAlbum.ID, deletedAlbum.Revision, true, PhotoSetSelection{AssetIDs: []string{assetIDs[0], deletedOnly.ID}})
	require.NoError(t, err)
	_, err = s.DeletePhotoSet(t.Context(), deletedAlbum.ID, deletedAlbum.Revision)
	require.NoError(t, err)
	unassignedNode := browsePhotoNode(t, s, "unassigned.jpg", browseHash("unassigned"), "image/jpeg")
	unassigned, err := s.PhotoAssetForNode(t.Context(), unassignedNode.ID)
	require.NoError(t, err)
	budgetQuery := snapshotTestQuery(t, `{}`)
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
			compiled := mustPhotoCompiled(t, s, budgetQuery)
			options := defaultSnapshotMaterializeOptions()
			options.FacetMemberLimit = tc.limit - 1
			for _, dimensions := range [][]string{{"camera"}, {"camera", "set"}, {"set", "camera"}, {"camera", "lens", "year", "location", "set"}} {
				facets, err := materializePhotoFacets(t.Context(), s.db, compiled, "", CoverageSelection{}, dimensions, options, new(int64))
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
			facets, err := materializePhotoFacets(t.Context(), s.db, compiled, "", CoverageSelection{}, []string{"set"}, options, new(int64))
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
	albums, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: budgetQuery, Facets: []string{"set"}}, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), *albums.Facets[0].Total)
	require.Len(t, albums.Facets[0].Values, 2)
	require.Equal(t, int64(1), albums.Facets[0].Values[0].Count)
	require.Zero(t, *albums.Facets[0].Missing)
	for i, camera := range []string{"SONY", "Sony"} {
		browsePhotoMetadata(t, s, nodes[i], fmt.Sprint("selected-camera", i),
			photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString(camera)),
			photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("sony")))
	}
	selected := snapshotTestQuery(t, `{"filters":{"cameras":["SoNy"]}}`)
	selected.Filters.AssetIDs = assetIDs
	page, err = s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: selected, Facets: []string{"camera"}}, nil)
	require.NoError(t, err)
	require.Equal(t, int64(2), page.Total)
	require.Equal(t, []SnapshotFacetValue{{Key: "SONY", Label: "SONY", Count: 2, Selected: true}}, page.Facets[0].Values)
	require.Equal(t, int64(2), *page.Facets[0].Total)
	require.Zero(t, *page.Facets[0].Missing)
}

func TestPhotoRankedCaptureTimeTies(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	var expected []string
	for i, stamp := range []string{"2023-01-01T12:00:00", "2024-01-01T12:00:00", "2024-01-01T12:00:00", ""} {
		node := browsePhotoNode(t, s, fmt.Sprintf("Canon-%d.jpg", i), browseHash(fmt.Sprintf("tie-%d", i)), "image/jpeg")
		if stamp != "" {
			browsePhotoMetadata(t, s, node, strconv.Itoa(i), photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOmitted, "")))
		}
		var id string
		require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT asset_id FROM photo_files WHERE node_id=?`, node.ID).Scan(&id))
		expected = append(expected, id)
	}
	slices.Sort(expected[1:3])
	expected = []string{expected[1], expected[2], expected[0], expected[3]}
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"text":"Canon","sort":{"field":"relevance","direction":"desc"}}`), PageSize: 2}
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Equal(t, int64(4), page.Total)
	require.Nil(t, page.Next)
	_, err = s.ListPhotoAssets(t.Context(), request, &PhotoBrowsePosition{})
	require.ErrorIs(t, err, ErrInvalidPhotoCursor)
	actual := []string{page.Items[0].AssetID, page.Items[1].AssetID}
	require.Equal(t, expected[:2], actual)
	request.PageSize = 4
	page, err = s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	actual = nil
	for _, row := range page.Items {
		actual = append(actual, row.AssetID)
	}
	require.Equal(t, expected, actual)

	_, err = s.TrashPhotoAsset(t.Context(), page.Items[0].AssetID, page.Items[0].Revision)
	require.NoError(t, err)
	request.PageSize = 10
	page, err = s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Equal(t, int64(3), page.Total)
	require.Len(t, page.Items, 3)
}

func TestPhotoRankedTotalCountsMatchingPhotosOnce(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	// A photo matching only through its non-display file counts once; a hidden one doesn't count.
	pair := albumAsset(t, s, "paired.jpg")
	raw := browsePhotoNode(t, s, "Canon-paired.cr2", browseHash("paired-raw"), "application/octet-stream")
	jpegFileID := pair.Files[0].ID
	attached, err := s.AttachPhotoFile(t.Context(), pair.ID, pair.Revision, raw.ID, PhotoRoleRAW, nil)
	require.NoError(t, err)
	// RAW wins the default display; pin the JPEG so Canon lives only in a non-display file.
	_, err = s.SetPhotoDisplay(t.Context(), pair.ID, attached.Revision, &jpegFileID)
	require.NoError(t, err)
	hidden := albumAsset(t, s, "Canon-hidden.jpg")
	_, err = s.db.ExecContext(t.Context(), `UPDATE photo_assets SET hidden_at=? WHERE asset_id=?`, "2024-01-01T00:00:00Z", hidden.ID)
	require.NoError(t, err)
	plain := albumAsset(t, s, "Canon-plain.jpg")
	for _, collapse := range []bool{false, true} {
		request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"text":"Canon","sort":{"field":"relevance","direction":"desc"}}`), PageSize: 10}
		request.Query.Filters.CollapseDuplicates = collapse
		page, err := s.ListPhotoAssets(t.Context(), request, nil)
		require.NoError(t, err)
		require.Equal(t, int64(2), page.Total)
		require.ElementsMatch(t, []string{pair.ID, plain.ID}, rowIDs(page.Items))
	}
}

func ingestMtimePhoto(t *testing.T, s *Store, run IngestRun, name, mtime string) Node {
	t.Helper()
	node, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, browseHash(name), 20, "image/jpeg", "/shots/"+name, mtime)
	require.NoError(t, err)
	return node
}

func exifCapture(stamp string) document.SourceMetadataFieldV1 {
	return photoMetadataField("created", "image.exif", "DateTimeOriginal",
		photoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, ""))
}

// observeMtime records another sighting of the node, with new bytes when hash differs.
func observeMtime(t *testing.T, s *Store, run IngestRun, nodeID int64, hash, mtime string) {
	t.Helper()
	current, err := s.NodeByID(t.Context(), nodeID)
	require.NoError(t, err)
	_, _, err = s.ReplaceContentForIngest(t.Context(), run, nodeID, current.Revision, hash, 20, "image/jpeg", "/shots/photo.jpg", mtime)
	require.NoError(t, err)
}

// revertTo restores an earlier content version of the node and returns the node.
func revertTo(t *testing.T, s *Store, nodeID int64, versionID string) Node {
	t.Helper()
	current, err := s.NodeByID(t.Context(), nodeID)
	require.NoError(t, err)
	node, _, _, err := s.RevertContent(t.Context(), nodeID, current.Revision, versionID)
	require.NoError(t, err)
	return node
}

func photoModifiedTime(t *testing.T, s *Store, name string) *string {
	t.Helper()
	for _, item := range browsePhotoPage(t, s, `{}`).Items {
		if item.Name == name {
			return item.FileModifiedTime
		}
	}
	t.Fatalf("photo %q not listed", name)
	return nil
}

func checkPhotoBrowsePlacesUndatedPhotosByFileModifiedTime(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "cli", "wallpapers")
	require.NoError(t, err)
	newer := ingestMtimePhoto(t, s, run, "newer.jpg", "2020-01-01T00:00:00Z")
	browsePhotoMetadata(t, s, newer, "newer", exifCapture("2024-06-10T12:00:00Z"))
	ingestMtimePhoto(t, s, run, "wallpaper.jpg", "2024-03-05T10:00:00.5Z")
	older := ingestMtimePhoto(t, s, run, "older.jpg", "")
	browsePhotoMetadata(t, s, older, "older", exifCapture("2024-01-15T09:00:00Z"))
	ingestMtimePhoto(t, s, run, "unknown.jpg", "")

	for direction, want := range map[string][]string{
		"desc": {"newer.jpg", "wallpaper.jpg", "older.jpg", "unknown.jpg"},
		"asc":  {"older.jpg", "wallpaper.jpg", "newer.jpg", "unknown.jpg"},
	} {
		request := PhotoBrowseRequest{Query: snapshotTestQuery(t, fmt.Sprintf(`{"sort":{"field":"capture_time","direction":%q}}`, direction)), PageSize: 1}
		var names []string
		var boundary *PhotoBrowsePosition
		for {
			page, err := s.ListPhotoAssets(ctx, request, boundary)
			require.NoError(t, err)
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
	page := browsePhotoPage(t, s, `{"filters":{"capture_after":"2024-03-05","capture_before":"2024-03-06"}}`)
	require.Len(t, page.Items, 1)
	require.Equal(t, "wallpaper.jpg", page.Items[0].Name)
	require.Zero(t, browsePhotoPage(t, s, `{"filters":{"capture_after":"2020-01-01","capture_before":"2020-01-02"}}`).Total)
}

func TestPhotoTimelineKeysMatchCaptureTimeKey(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "cli", "keys")
	require.NoError(t, err)
	for i, mtime := range []string{"2024-03-05T10:00:00Z", "2024-03-05T10:00:00.5Z", "2024-03-05T10:00:00.123456789Z"} {
		node := ingestMtimePhoto(t, s, run, fmt.Sprintf("key-%d.jpg", i), mtime)
		precision := "second"
		if strings.Contains(mtime, ".") {
			precision = "fraction"
		}
		var got string
		require.NoError(t, s.db.QueryRowContext(ctx, "SELECT pl.sort_key FROM photo_timeline pl JOIN photo_files f ON f.file_id=pl.file_id WHERE f.node_id=?", node.ID).Scan(&got))
		require.Equal(t, query.CaptureTimeKey(mtime, precision, "utc", ""), got, mtime)
	}
	zero := ingestMtimePhoto(t, s, run, "year-zero.jpg", "0000-01-01T00:00:00Z")
	var rows int
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM photo_timeline pl JOIN photo_files f ON f.file_id=pl.file_id WHERE f.node_id=?", zero.ID).Scan(&rows))
	require.Zero(t, rows, "year 0000 has no sortable key")
}

func TestPhotoTimelineFollowsTheDisplayedBytes(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	earlierStarted, err := s.BeginIngest(ctx, "cli", "first run")
	require.NoError(t, err)
	laterStarted, err := s.BeginIngest(ctx, "cli", "second run")
	require.NoError(t, err)
	// Keep the initial binding strictly before later observations, even on a coarse clock.
	earlierStarted.record.StartedAt = "1999-01-01T00:00:00.000000000Z"
	laterStarted.record.StartedAt = "1999-01-02T00:00:00.000000000Z"
	node := ingestMtimePhoto(t, s, laterStarted, "photo.jpg", "2024-03-05T10:00:00Z")
	original := node.CurrentVersionID
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))

	// Seeing the same bytes again never moves the photo, whatever the new mtime or run start order.
	observeMtime(t, s, earlierStarted, node.ID, node.BlobHash, "2024-02-01T10:00:00Z")
	observeMtime(t, s, laterStarted, node.ID, node.BlobHash, "2025-01-01T10:00:00Z")
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))

	// New bytes take their own mtime.
	observeMtime(t, s, laterStarted, node.ID, browseHash("cropped"), "2024-08-09T10:00:00Z")
	require.Equal(t, "2024-08-09T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))

	// Reverting regains the original date, and a chained revert keeps it.
	reverted := revertTo(t, s, node.ID, original)
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))
	observeMtime(t, s, laterStarted, node.ID, browseHash("cropped-again"), "2024-09-09T10:00:00Z")
	revertTo(t, s, node.ID, reverted.CurrentVersionID)
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))

	// Bytes recorded without an mtime stay undated rather than borrowing another version.
	observeMtime(t, s, laterStarted, node.ID, browseHash("no-mtime"), "")
	require.Nil(t, photoModifiedTime(t, s, "photo.jpg"))
}

func TestPhotoTimelineAppliesProvenanceCorrections(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	// Only caller-supplied provenance may be corrected, and a caller-supplied run can ingest the file.
	run, err := s.BeginCallerSuppliedIngest(ctx, "agent", "wallpapers")
	require.NoError(t, err)
	node := ingestMtimePhoto(t, s, run, "photo.jpg", "2024-03-05T10:00:00Z")
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, s, "photo.jpg"))
	var identity string
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT identity FROM provenance WHERE node_id=?", node.ID).Scan(&identity))
	current, err := s.NodeByID(ctx, node.ID)
	require.NoError(t, err)
	corrected := "2023-11-04T18:22:03Z"
	_, err = s.AppendNodeProvenance(ctx, ProvenanceAppendInput{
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
		s := newTestStore(t)
		run, err := s.BeginIngest(ctx, "cli", "reverts")
		require.NoError(t, err)
		node := ingestMtimePhoto(t, s, run, "photo.jpg", "2024-03-05T10:00:00Z")
		original := node.CurrentVersionID
		for i := range reverts {
			observeMtime(t, s, run, node.ID, browseHash(fmt.Sprintf("cropped-%d", i)), "2024-08-09T10:00:00Z")
			revertTo(t, s, node.ID, original)
		}
		generationID := sourceMetadataGenerationID(node.BlobHash, "v1", browseHash("fingerprint"), "checksum")
		captureTime := "2024-06-10T12:00:00Z"
		precision, timezone, offset := "second", "utc", ""
		var before int64
		require.NoError(t, s.writeDB.QueryRowContext(ctx, "SELECT total_changes()").Scan(&before))
		require.NoError(t, s.withStorageTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO source_metadata_generations(
				generation_id,source_sha256,contract_version,extractor_fingerprint,canonical_json,checksum,created_at
			) VALUES(?,?,'v1',?,'{}','checksum',?)`,
				generationID, node.BlobHash, browseHash("fingerprint"), nowRFC3339()); err != nil {
				return err
			}
			if _, err := s.insertPhotoTechnicalMetadataTx(ctx, tx, generationID, PhotoTechnicalFields{
				CaptureTime: &captureTime, CaptureTimePrecision: &precision,
				CaptureTimeTimezone: &timezone, CaptureTimeOffset: &offset,
			}); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO source_metadata_heads(source_sha256,generation_id,published_at)
				VALUES(?,?,?)`, node.BlobHash, generationID, nowRFC3339())
			return err
		}))
		var after int64
		require.NoError(t, s.writeDB.QueryRowContext(ctx, "SELECT total_changes()").Scan(&after))
		var day string
		require.NoError(t, s.db.QueryRowContext(ctx,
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
	ctx := t.Context()
	source := newTestStore(t)
	run, err := source.BeginIngest(ctx, "cli", "restore")
	require.NoError(t, err)
	dated := ingestMtimePhoto(t, source, run, "dated.jpg", "2020-01-01T00:00:00Z")
	browsePhotoMetadata(t, source, dated, "dated", exifCapture("2024-06-10T12:00:00Z"))
	ingestMtimePhoto(t, source, run, "restored.jpg", "2024-03-05T10:00:00Z")
	// A pruned photo keeps no bound mtime in either vault: crop, revert, then drop every prior version.
	pruned := ingestMtimePhoto(t, source, run, "pruned.jpg", "2024-04-01T10:00:00Z")
	observeMtime(t, source, run, pruned.ID, browseHash("pruned-crop"), "2024-08-09T10:00:00Z")
	revertTo(t, source, pruned.ID, pruned.CurrentVersionID)
	current, err := source.NodeByID(ctx, pruned.ID)
	require.NoError(t, err)
	_, err = source.PruneContentVersions(ctx, pruned.ID, current.Revision, VersionPruneSelector{AllPrior: true}, true)
	require.NoError(t, err)

	var exported bytes.Buffer
	require.NoError(t, source.ExportMetadata(ctx, &exported))
	target := newTestStore(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	for _, name := range []string{"dated.jpg", "restored.jpg", "pruned.jpg"} {
		require.Equal(t, photoModifiedTime(t, source, name), photoModifiedTime(t, target, name), name)
	}
	require.Equal(t, "2024-03-05T10:00:00Z", *photoModifiedTime(t, target, "restored.jpg"))
}

func TestCaptureDateFilterMatchesPhotosWithoutAPhotoRow(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	dir, err := s.Mkdir(ctx, s.RootID(), "Photos")
	require.NoError(t, err)
	// With audit history active, new files are not enrolled as photos, but document queries still match their capture date.
	seedInitialAuditAuthority(t, s, dir.ID)
	node, err := s.CreateFile(ctx, dir.ID, "audited.jpg", browseHash("audited"), 20, "image/jpeg")
	require.NoError(t, err)
	var rows int
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM photo_files WHERE node_id=?", node.ID).Scan(&rows))
	require.Zero(t, rows)
	browsePhotoMetadata(t, s, node, "audited", exifCapture("2024-06-10T12:00:00Z"))
	for raw, want := range map[string]int{
		`{"filters":{"capture_after":"2024-06-10","capture_before":"2024-06-11"}}`: 1,
		`{"filters":{"capture_after":"2024-06-11"}}`:                               0,
	} {
		snapshot, err := s.MaterializeQuerySnapshot(ctx, SnapshotRequest{Query: snapshotTestQuery(t, raw)})
		require.NoError(t, err)
		require.Len(t, snapshot.Rows, want, raw)
	}
}

func TestPhotoAuthoredSearch(t *testing.T) {
	t.Parallel()
	fixture := func(t *testing.T) (*Store, PhotoFile) {
		t.Helper()
		s := newTestStore(t)
		asset := authoredPair(t, s)
		var display, other PhotoFile
		for _, file := range asset.Files {
			if file.ID == *asset.DisplayFileID {
				display = file
			} else {
				other = file
			}
		}
		for _, target := range []PhotoAuthoredTarget{
			{FileID: display.ID, Revision: display.Revision, Patch: PhotoAuthoredPatch{Caption: new("blue harbor"), Creator: new("Rowan"), Copyright: new("Studio")}},
			{FileID: other.ID, Revision: other.Revision, Patch: PhotoAuthoredPatch{Caption: new("mountain")}},
		} {
			_, err := editPhotoAuthored(t.Context(), s, []PhotoAuthoredTarget{target})
			require.NoError(t, err)
		}
		return s, display
	}
	for _, mutation := range []string{"trashed", "detached"} {
		t.Run("authored match excludes "+mutation+" sibling", func(t *testing.T) {
			t.Parallel()
			s, raw := fixture(t)
			asset, err := s.PhotoAssetForNode(t.Context(), raw.NodeID)
			require.NoError(t, err)
			image := fileByRole(asset.Files, PhotoRoleImage)
			asset, err = s.SetPhotoDisplay(t.Context(), asset.ID, asset.Revision, &image.ID)
			require.NoError(t, err)
			require.EqualValues(t, 1, browsePhotoPage(t, s, `{"text":"harbor"}`).Total)
			switch mutation {
			case "trashed":
				_, _, err = s.Trash(t.Context(), raw.NodeID, UnconditionalRev)
			case "detached":
				_, err = s.DetachPhotoFile(t.Context(), asset.ID, asset.Revision, raw.ID, PhotoDetachOptions{})
			}
			require.NoError(t, err)
			require.EqualValues(t, 1, browsePhotoPage(t, s, `{"text":"mountain"}`).Total)
			for _, sort := range []string{"name", "relevance"} {
				for _, collapse := range []bool{false, true} {
					value := snapshotTestQuery(t, fmt.Sprintf(`{"text":"harbor","sort":{"field":%q},"filters":{"collapse_duplicates":%t}}`, sort, collapse))
					page, err := s.ListPhotoAssets(t.Context(), PhotoBrowseRequest{Query: value}, nil)
					require.NoError(t, err)
					require.Zero(t, page.Total)
				}
			}
		})
	}
	t.Run("member and phrase scope", func(t *testing.T) {
		t.Parallel()
		s, _ := fixture(t)
		for _, term := range []string{"harbor", "Rowan", "Studio"} {
			require.EqualValues(t, 1, browsePhotoPage(t, s, fmt.Sprintf(`{"text":%q}`, term)).Total)
		}
		for _, text := range []string{`"harbor Rowan"`, `"Rowan Studio"`} {
			phrase := browsePhotoPage(t, s, fmt.Sprintf(`{"syntax":"advanced","text":%q}`, text))
			require.Zero(t, phrase.Total, text)
		}
		phrase := browsePhotoPage(t, s, `{"syntax":"advanced","text":"\"blue harbor\""}`)
		require.EqualValues(t, 1, phrase.Total)
	})
	t.Run("INSERT trigger indexes restored photo files", func(t *testing.T) {
		t.Parallel()
		s, _ := fixture(t)
		var backup bytes.Buffer
		require.NoError(t, s.ExportMetadata(t.Context(), &backup))
		restored := newTestStore(t)
		require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(backup.Bytes())))
		require.EqualValues(t, 1, browsePhotoPage(t, restored, `{"text":"harbor"}`).Total)
	})
	t.Run("index omits empty fields and sidecars across role changes", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		asset := authoredPair(t, s)
		file := asset.Files[0]
		indexed := func(want int) {
			t.Helper()
			var count int
			require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_authored_fts WHERE rowid=?`, file.NodeID).Scan(&count))
			require.Equal(t, want, count)
		}
		indexed(0)
		_, err := s.db.ExecContext(t.Context(), `UPDATE photo_files SET caption='harbor' WHERE file_id=?`, file.ID)
		require.NoError(t, err)
		indexed(1)
		_, err = s.db.ExecContext(t.Context(), `UPDATE photo_files SET caption='river' WHERE file_id=?`, file.ID)
		require.NoError(t, err)
		require.Zero(t, browsePhotoPage(t, s, `{"text":"harbor"}`).Total)
		require.EqualValues(t, 1, browsePhotoPage(t, s, `{"text":"river"}`).Total)
		_, err = s.db.ExecContext(t.Context(), `UPDATE photo_files SET role='sidecar' WHERE file_id=?`, file.ID)
		require.NoError(t, err)
		indexed(0)
		_, err = s.db.ExecContext(t.Context(), `UPDATE photo_files SET creator='Rowan' WHERE file_id=?`, file.ID)
		require.NoError(t, err)
		indexed(0)
		_, err = s.db.ExecContext(t.Context(), `UPDATE photo_files SET role=? WHERE file_id=?`, file.Role, file.ID)
		require.NoError(t, err)
		indexed(1)
		_, err = s.db.ExecContext(t.Context(), `UPDATE photo_files SET caption='',creator='',copyright='' WHERE file_id=?`, file.ID)
		require.NoError(t, err)
		indexed(0)
		_, err = s.db.ExecContext(t.Context(), `UPDATE photo_files SET caption='harbor' WHERE file_id=?`, file.ID)
		require.NoError(t, err)
		indexed(1)
		_, err = s.db.ExecContext(t.Context(), `DELETE FROM photo_files WHERE file_id=?`, file.ID)
		require.NoError(t, err)
		indexed(0)
	})
}

func checkLookupPhotoFlags(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	ids := []string{"00000000-0000-4000-8000-000000000001"}
	want := []PhotoFlagRow{}
	for _, name := range []string{"pick", "reject", "unflagged", "trashed", "excluded", "hidden"} {
		node := browsePhotoNode(t, s, name+".jpg", browseHash(name), "image/jpeg")
		asset, err := s.PhotoAssetForNode(ctx, node.ID)
		require.NoError(t, err)
		ids = append(ids, asset.ID)
		switch name {
		case "pick", "reject":
			_, err = editPhotoAuthored(ctx, s, []PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: PhotoAuthoredPatch{Flag: new(name)}}})
			want = append(want, PhotoFlagRow{AssetID: asset.ID, Flag: name})
		case "unflagged":
			want = append(want, PhotoFlagRow{AssetID: asset.ID})
		case "trashed":
			_, _, err = s.Trash(ctx, node.ID, node.Revision)
		case "excluded":
			_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
		case "hidden":
			_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
		}
		require.NoError(t, err)
	}
	pair := authoredPair(t, s)
	var display, other PhotoFile
	for _, file := range pair.Files {
		if file.ID == *pair.DisplayFileID {
			display = file
		} else {
			other = file
		}
	}
	for _, target := range []PhotoAuthoredTarget{
		{FileID: other.ID, Revision: other.Revision, Patch: PhotoAuthoredPatch{Flag: new("reject")}},
		{FileID: display.ID, Revision: display.Revision, Patch: PhotoAuthoredPatch{Flag: new("pick")}},
	} {
		_, err := editPhotoAuthored(ctx, s, []PhotoAuthoredTarget{target})
		require.NoError(t, err)
	}
	ids = append(ids, pair.ID, pair.ID)
	want = append(want, PhotoFlagRow{AssetID: pair.ID, Flag: "pick"})
	slices.SortFunc(want, func(a, b PhotoFlagRow) int { return strings.Compare(a.AssetID, b.AssetID) })
	got, err := s.LookupPhotoFlags(ctx, ids)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestPhotoBrowseRelevanceKeepsFilenameScoresWithoutSuggestionText(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	strong := browsePhotoNode(t, s, "harbor.jpg", browseHash("strong-harbor"), "image/jpeg")
	browsePhotoNode(t, s, "a very long holiday weekend away at the harbor with all of the family.jpg", browseHash("weak-harbor"), "image/jpeg")
	page := browsePhotoPage(t, s, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"relevance","direction":"desc"}}`)
	require.Len(t, page.Items, 2)
	require.Equal(t, strong.ID, page.Items[0].NodeID, "the stronger filename match leads, however recent the weaker one is")
}

func TestPhotoSourceClaimsFollowCurrentBytesAndRestore(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "cli", "first source")
	require.NoError(t, err)
	node, err := s.IngestFileExact(ctx, run, s.RootID(), "claims.jpg", browseHash("claims"), 20, "image/jpeg", "/first/claims.jpg", "")
	require.NoError(t, err)
	originalVersion := node.CurrentVersionID
	type claim struct{ Path, Mtime, Folder string }
	read := func(s *Store, nodeID int64) claim {
		var c claim
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COALESCE(c.original_path,''), COALESCE(c.original_mtime,''), COALESCE(c.folder_key,'') FROM photo_source_claims c JOIN photo_files f ON f.file_id=c.file_id WHERE f.node_id=?`, nodeID).Scan(&c.Path, &c.Mtime, &c.Folder))
		return c
	}
	first := read(s, node.ID)
	require.Equal(t, "/first/claims.jpg", first.Path)
	require.Empty(t, first.Mtime)
	var timelines int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_timeline t JOIN photo_files f ON f.file_id=t.file_id WHERE f.node_id=?`, node.ID).Scan(&timelines))
	require.Zero(t, timelines, "undated files still retain their source claim")
	current, err := s.NodeByID(ctx, node.ID)
	require.NoError(t, err)
	mtime := "2024-03-05T10:00:00Z"
	_, _, err = s.ReplaceContentForIngest(ctx, run, node.ID, current.Revision, node.BlobHash, node.Size, node.MimeType, "/later/claims.jpg", mtime)
	require.NoError(t, err)
	corrected := read(s, node.ID)
	require.Equal(t, first.Path, corrected.Path, "the earliest folder stays canonical")
	require.Equal(t, mtime, corrected.Mtime, "a later valid mtime dates initially undated bytes")
	require.Equal(t, new(mtime), photoModifiedTime(t, s, "claims.jpg"))
	browsePhotoMetadata(t, s, node, "claims-exif", exifCapture("2024-06-10T12:00:00Z"))
	var folder string
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT folder_key FROM photo_timeline t JOIN photo_files f ON f.file_id=t.file_id WHERE f.node_id=?`, node.ID).Scan(&folder))
	require.Equal(t, "z"+corrected.Folder, folder)

	current, err = s.NodeByID(ctx, node.ID)
	require.NoError(t, err)
	_, _, err = s.ReplaceContentForIngest(ctx, run, node.ID, current.Revision, browseHash("edited-claims"), 20, "image/jpeg", "/edited/claims.jpg", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	edited := read(s, node.ID)
	require.Equal(t, "/edited/claims.jpg", edited.Path)
	require.Equal(t, "2025-01-01T00:00:00Z", edited.Mtime)
	revertTo(t, s, node.ID, originalVersion)
	require.Equal(t, corrected, read(s, node.ID))
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	require.Equal(t, corrected, read(restored, node.ID))
	// A source without a folder still dates the bytes; a later source supplies the folder and leaves that date alone.
	dated, err := s.IngestFileExact(ctx, run, s.RootID(), "dated.jpg", browseHash("dated"), 20, "image/jpeg", "dated.jpg", "2024-03-05T10:00:00Z")
	require.NoError(t, err)
	later, err := s.BeginIngest(ctx, "cli", "later source")
	require.NoError(t, err)
	_, _, err = s.ReplaceContentForIngest(ctx, later, dated.ID, dated.Revision, dated.BlobHash, dated.Size, dated.MimeType, "/later/dated.jpg", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	require.Equal(t, new("2024-03-05T10:00:00Z"), photoModifiedTime(t, s, "dated.jpg"))
	browsePhotoMetadata(t, s, dated, "dated-exif", exifCapture("2024-06-10T12:00:00Z"))
	datedFolder, ok := query.PhotoFolderKey("cli", "", "/later/dated.jpg")
	require.True(t, ok)
	require.Equal(t, datedFolder, read(s, dated.ID).Folder)
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT folder_key FROM photo_timeline t JOIN photo_files f ON f.file_id=t.file_id WHERE f.node_id=?`, dated.ID).Scan(&folder))
	require.Equal(t, "z"+datedFolder, folder)
}

func checkPhotoFacetsCountSharedValuesOnce(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	var ids []string
	for i, camera := range [][2]string{{"Canon", "CANON"}, {"canon", ""}, {"", "Model"}, {"", ""}, {"Canon", "CANON"}} {
		hash := browseHash(fmt.Sprint("grouped", i))
		if i == 4 {
			hash = browseHash("grouped0")
		}
		node := browsePhotoNode(t, s, fmt.Sprintf("grouped-%d.jpg", i), hash, "image/jpeg")
		date := []string{"2024-01-01", "2023-01-01", "2023-01-01", "2022-01-01", "2024-01-01"}[i]
		fields := []document.SourceMetadataFieldV1{
			photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString(camera[0])),
			photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(camera[1])),
			photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens")),
			photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp(date, date, document.SourceMetadataPrecisionDate, document.SourceMetadataTimezoneOmitted, "")),
		}
		if i == 0 || i == 1 || i == 4 {
			fields = append(fields,
				photoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", photoString("48.8566")),
				photoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", photoString("2.3522")))
		}
		browsePhotoMetadata(t, s, node, fmt.Sprint("grouped", i), fields...)
		asset, err := s.PhotoAssetForNode(t.Context(), node.ID)
		require.NoError(t, err)
		ids = append(ids, asset.ID)
		_, err = editPhotoAuthored(t.Context(), s, []PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: PhotoAuthoredPatch{Rating: new([]int{3, 4, 5, 4, 3}[i]), Flag: new([]string{"pick", "pick", "reject", "reject", "pick"}[i]), Label: new([]string{"red", "blue", "blue", "blue", "red"}[i])}}})
		require.NoError(t, err)
	}
	var sets []PhotoSet
	for i, name := range []string{"Live", "Second"} {
		set, err := s.CreatePhotoSet(t.Context(), name)
		require.NoError(t, err)
		set, err = s.ChangePhotoSetMembers(t.Context(), set.ID, set.Revision, true, PhotoSetSelection{AssetIDs: [][]string{ids[:2], ids[:1]}[i]})
		require.NoError(t, err)
		sets = append(sets, set)
	}
	for _, raw := range []string{`{}`, `{"filters":{"flags":["pick"]}}`, `{"filters":{"has_duplicates":true}}`} {
		total, missingCamera, missingSet, missingLocation, live := int64(5), int64(1), int64(3), int64(2), int64(2)
		want := map[string][]SnapshotFacetValue{
			"camera": {{Key: "CANON", Label: "CANON", Count: 3}, {Key: "Model", Label: "Model", Count: 1}},
			"year":   {{Key: "2023", Label: "2023", Count: 2}, {Key: "2024", Label: "2024", Count: 2}, {Key: "2022", Label: "2022", Count: 1}},
			"rating": {{Key: "3", Label: "3", Count: 2}, {Key: "4", Label: "4", Count: 2}, {Key: "5", Label: "5", Count: 1}},
			"flag":   {{Key: "pick", Label: "pick", Count: 3}, {Key: "reject", Label: "reject", Count: 2}},
			"label":  {{Key: "blue", Label: "blue", Count: 3}, {Key: "red", Label: "red", Count: 2}},
		}
		selectedFlag := strings.Contains(raw, "flags")
		if selectedFlag {
			total, missingCamera, missingSet, missingLocation = 3, 0, 1, 0
			want["camera"] = []SnapshotFacetValue{{Key: "CANON", Label: "CANON", Count: 3}}
			want["year"] = []SnapshotFacetValue{{Key: "2024", Label: "2024", Count: 2}, {Key: "2023", Label: "2023", Count: 1}}
			want["rating"] = []SnapshotFacetValue{{Key: "3", Label: "3", Count: 2}, {Key: "4", Label: "4", Count: 1}}
			want["label"] = []SnapshotFacetValue{{Key: "red", Label: "red", Count: 2}, {Key: "blue", Label: "blue", Count: 1}}
			want["flag"][0].Selected = true
		}
		if strings.Contains(raw, "has_duplicates") {
			total, missingCamera, missingSet, missingLocation, live = 2, 0, 1, 0, 1
			want["camera"] = []SnapshotFacetValue{{Key: "CANON", Label: "CANON", Count: 2}}
			want["year"] = []SnapshotFacetValue{{Key: "2024", Label: "2024", Count: 2}}
			want["rating"] = []SnapshotFacetValue{{Key: "3", Label: "3", Count: 2}}
			want["flag"] = []SnapshotFacetValue{{Key: "pick", Label: "pick", Count: 2}}
			want["label"] = []SnapshotFacetValue{{Key: "red", Label: "red", Count: 2}}
		}
		want["lens"] = []SnapshotFacetValue{{Key: "Lens", Label: "Lens", Count: total}}
		want["location"] = []SnapshotFacetValue{{Key: "Paris, Paris, France", Label: "Paris, Paris, France", Count: total - missingLocation}}
		want["set"] = []SnapshotFacetValue{{Key: sets[0].ID, Label: "Live", Count: live}, {Key: sets[1].ID, Label: "Second", Count: 1}}
		request := PhotoBrowseRequest{Query: snapshotTestQuery(t, raw)}
		for _, dimension := range []string{"camera", "set"} {
			request.Facets = []string{dimension}
			page, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err, dimension)
			require.Equal(t, total, page.Total, dimension)
		}
		compiled := mustPhotoCompiled(t, s, snapshotTestQuery(t, raw))
		dimensions := []string{"camera", "lens", "year", "location", "set", "rating", "flag", "label"}
		facets, err := materializePhotoFacets(t.Context(), s.db, compiled, "", CoverageSelection{}, dimensions, defaultSnapshotMaterializeOptions(), new(int64))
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

func checkPhotoBrowseMediaTypeCursors(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	types := []string{`image/jpeg; note="a\\b"`, `image/jpeg; note="c"`, "image/jpeg; note=β", "image/jpeg\x00tail"}
	for index, mediaType := range types {
		node := browsePhotoNode(t, s, fmt.Sprintf("mime-%d.jpg", index), browseHash(mediaType), "image/jpeg")
		// Media type is retained evidence. Seed the raw values while keeping
		// the native photo enrollment produced by CreateFile.
		_, err := s.db.ExecContext(t.Context(), `UPDATE content_versions SET mime_type=$1 WHERE version_id=$2`,
			storedString(s.postgresSchema != "", mediaType), node.CurrentVersionID)
		require.NoError(t, err)
	}
	want := []string{types[3], types[0], types[1], types[2]}
	for _, direction := range []string{"asc", "desc"} {
		request := PhotoBrowseRequest{Query: snapshotTestQuery(t, sprintfPhotoSort("media_type", direction)), PageSize: 1}
		var got []string
		var next *PhotoBrowsePosition
		for range types {
			page, err := s.ListPhotoAssets(t.Context(), request, next)
			require.NoError(t, err)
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

func checkPhotoBrowseStructuredFilterPages(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	ctx := t.Context()
	s, collection, _, profile := collectionCoverageFixtureWithStore(t, open(t), 0)
	coast, err := s.Mkdir(ctx, s.RootID(), "Côte")
	require.NoError(t, err)
	inland, err := s.Mkdir(ctx, s.RootID(), "Inland")
	require.NoError(t, err)
	other, err := s.BeginIngest(ctx, "cli", "Synthetic inland collection")
	require.NoError(t, err)
	embedded, err := s.BeginIngest(ctx, "Embedded:agent", "Synthetic supplied evidence")
	require.NoError(t, err)
	ingest := func(run IngestRun, parent Node, name string, size int64, mimeType string) Node {
		t.Helper()
		node, err := s.IngestFileExact(ctx, run, parent.ID, name, browseHash(name), size, mimeType, name, "")
		require.NoError(t, err)
		return node
	}
	large := ingest(collection, coast, "b-large.jpg", 100, "image/jpeg")
	small := ingest(collection, coast, "z-small.jpg", 9, "image/jpeg")
	medium := ingest(other, inland, "a-medium.png", 20, "image/png")
	largest := ingest(embedded, coast, "c-largest.jpg", 1000, "image/jpeg")
	browsePhotoMetadata(t, s, large, "coastal-camera",
		photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString(`Sony\Mark`)))
	_, err = s.SetCollectionLabel(ctx, collection.ID(), 1, new("Coastal survey"))
	require.NoError(t, err)
	tag, err := s.CreateTag(ctx, "Selected")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, large.ID, large.Revision)
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, medium.ID, medium.Revision)
	require.NoError(t, err)
	collectionCoveragePublish(t, s, small, profile, "complete")
	collectionCoveragePublish(t, s, medium, profile, "partial")
	_, err = s.CreateSavedQuery(ctx, "Coastal JPEGs", "", SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"collection:\"Coastal survey\" AND extension:jpg"}`))
	require.NoError(t, err)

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
			value := snapshotTestQuery(t, tc.raw)
			if tc.name != "size desc" {
				value.Sort = query.Sort{Field: "size", Direction: "asc"}
			}
			request := PhotoBrowseRequest{Query: value, PageSize: 1,
				Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}}
			var cursor *PhotoBrowsePosition
			for index, want := range tc.want {
				page, err := s.ListPhotoAssets(ctx, request, cursor)
				require.NoError(t, err)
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
