package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPhotoSearchMatchReuseAndInvalidation(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	first := browsePhotoNode(t, s, "harbor-one.jpg", browseHash("memo-one"), "image/jpeg")
	browsePhotoNode(t, s, "harbor-two.jpg", browseHash("memo-two"), "image/jpeg")
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := PhotoBrowseRequest{Query: value, PageSize: 1, Facets: []string{"camera", "year", "rating", "set"}}
	zero := 0
	s.photoSearchMemoBudget = &zero
	want, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	wantNext, err := s.ListPhotoAssets(ctx, request, want.Next)
	require.NoError(t, err)
	s.photoSearchMemoBudget = nil
	matches := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "json_group_array(a.rowid)") {
			matches++
		}
	})
	got, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, matches)
	next, err := s.ListPhotoAssets(ctx, request, got.Next)
	require.NoError(t, err)
	require.Equal(t, wantNext, next)
	require.Equal(t, 1, matches)
	got, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, matches)

	browsePhotoNode(t, s, "harbor-three.jpg", browseHash("memo-three"), "image/jpeg")
	got, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.EqualValues(t, 3, got.Total)
	require.Equal(t, 2, matches)
	_, _, err = s.Trash(ctx, first.ID, first.Revision)
	require.NoError(t, err)
	got, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, got.Total)
	require.Equal(t, 3, matches)

	for _, sort := range []string{"name", "relevance"} {
		request.Query.Sort.Field = sort
		s.photoSearchMemoBudget = &zero
		want, err = s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err)
		s.photoSearchMemoBudget = nil
		got, err = s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestPhotoSearchMatchSnapshotRaces(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"before pin", "after pin", "commit in flight"} {
		t.Run(order, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			browsePhotoNode(t, s, "harbor-one.jpg", browseHash("race-one"), "image/jpeg")
			query := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
			request := PhotoBrowseRequest{Query: query}
			page, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.EqualValues(t, 1, page.Total)
			add := func() error {
				_, err := s.CreateFile(ctx, s.RootID(), "harbor-two.jpg", browseHash("race-two"), 20, "image/jpeg")
				return err
			}
			switch order {
			case "before pin":
				s.beforeLexicalReadHook = func() { s.beforeLexicalReadHook = nil; require.NoError(t, add()) }
				page, err = s.ListPhotoAssets(ctx, request, nil)
				require.NoError(t, err)
				require.EqualValues(t, 2, page.Total)
			case "after pin":
				s.photoSearchMemo = photoSearchMemo{}
				s.afterLexicalPinHook = func() { s.afterLexicalPinHook = nil; require.NoError(t, add()) }
				page, err = s.ListPhotoAssets(ctx, request, nil)
				require.NoError(t, err)
				require.EqualValues(t, 1, page.Total)
				page, err = s.ListPhotoAssets(ctx, request, nil)
				require.NoError(t, err)
				require.EqualValues(t, 2, page.Total)
			case "commit in flight":
				committed, release := make(chan struct{}), make(chan struct{})
				s.afterCommitHook = func() { close(committed); <-release }
				done := make(chan error, 1)
				go func() { done <- add() }()
				<-committed
				page, err = s.ListPhotoAssets(ctx, request, nil)
				close(release)
				require.NoError(t, <-done)
				s.afterCommitHook = nil
				require.NoError(t, err)
				require.EqualValues(t, 2, page.Total)
			}
		})
	}
}

func TestPhotoSearchMatchTimelineAndEdits(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "password"))
	one := browsePhotoNode(t, s, "harbor-one.jpg", browseHash("timeline-one"), "image/jpeg")
	two := browsePhotoNode(t, s, "harbor-two.jpg", browseHash("timeline-two"), "image/jpeg")
	browsePhotoMetadata(t, s, one, "timeline-one", exifCapture("2024-01-01T12:00:00Z"))
	browsePhotoMetadata(t, s, two, "timeline-two", exifCapture("2023-01-01T12:00:00Z"))
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor"}`)
	request := SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}}
	zero := 0
	s.photoSearchMemoBudget = &zero
	want, err := s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	s.photoSearchMemoBudget = nil
	got, err := s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	require.Equal(t, want.Facets, got.Facets)
	require.EqualValues(t, 2, *got.Facets[0].Total)
	asset, err := s.PhotoAssetForNode(ctx, one.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	got, err = s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 1, *got.Facets[0].Total)
	_, _, err = s.Move(ctx, two.ID, s.RootID(), "coast.jpg", two.Revision)
	require.NoError(t, err)
	got, err = s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	require.Zero(t, *got.Facets[0].Total)
}

func TestPhotoSearchMatchKeepsMemberPredicatesTogether(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := authoredPair(t, s)
	raw := fileByRole(asset.Files, PhotoRoleRAW)
	jpg := fileByRole(asset.Files, PhotoRoleImage)
	rawNode, err := s.NodeByID(ctx, raw.NodeID)
	require.NoError(t, err)
	_, _, err = s.Move(ctx, rawNode.ID, s.RootID(), "cat.cr2", rawNode.Revision)
	require.NoError(t, err)
	jpgNode, err := s.NodeByID(ctx, jpg.NodeID)
	require.NoError(t, err)
	_, _, err = s.Move(ctx, jpgNode.ID, s.RootID(), "cat2.cat", jpgNode.Revision)
	require.NoError(t, err)
	rawNode, err = s.NodeByID(ctx, rawNode.ID)
	require.NoError(t, err)
	tag, err := s.CreateTag(ctx, "travel")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, rawNode.ID, rawNode.Revision)
	require.NoError(t, err)
	zero := 0
	for _, text := range []string{"name:cat AND tag:travel", "name:cat2 AND tag:travel"} {
		for _, sort := range []string{"name", "relevance"} {
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"`+text+`","sort":{"field":"`+sort+`","direction":"desc"}}`)
			request := PhotoBrowseRequest{Query: value, Facets: []string{"camera", "year"}}
			s.photoSearchMemoBudget = &zero
			want, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			s.photoSearchMemoBudget = nil
			got, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, want, got, text, sort)
			if strings.Contains(text, "cat2") {
				require.Zero(t, got.Total)
			} else {
				require.EqualValues(t, 1, got.Total)
			}
		}
	}
}

func TestPhotoSearchMatchPinnedBeforeCommit(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	browsePhotoNode(t, s, "harbor-one.jpg", browseHash("pinned-one"), "image/jpeg")
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)}
	_, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	pinned, resume := make(chan struct{}), make(chan struct{})
	committed, finish := make(chan struct{}), make(chan struct{})
	s.afterLexicalPinHook = func() { close(pinned); <-resume }
	s.afterCommitHook = func() { close(committed); <-finish }
	type pageResult struct {
		page PhotoBrowsePage
		err  error
	}
	result := make(chan pageResult, 1)
	go func() { page, err := s.ListPhotoAssets(ctx, request, nil); result <- pageResult{page, err} }()
	<-pinned
	written := make(chan error, 1)
	go func() {
		_, err := s.CreateFile(ctx, s.RootID(), "harbor-two.jpg", browseHash("pinned-two"), 20, "image/jpeg")
		written <- err
	}()
	<-committed
	close(resume)
	got := <-result
	close(finish)
	require.NoError(t, <-written)
	s.afterLexicalPinHook = nil
	s.afterCommitHook = nil
	require.NoError(t, got.err)
	require.EqualValues(t, 1, got.page.Total)
	page, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, page.Total)
}

func TestPhotoSearchMatchSelectedFilters(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	var assets []string
	for i, camera := range []string{"Camera A", "Camera B"} {
		node := browsePhotoNode(t, s, "harbor-"+camera+".jpg", browseHash("filters-"+camera), "image/jpeg")
		year := []string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z"}[i]
		browsePhotoMetadata(t, s, node, camera, photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(camera)), exifCapture(year))
		asset, err := s.PhotoAssetForNode(ctx, node.ID)
		require.NoError(t, err)
		assets = append(assets, asset.ID)
		_, err = editPhotoAuthored(ctx, s, []PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: PhotoAuthoredPatch{Rating: new(i + 3)}}})
		require.NoError(t, err)
	}
	set, err := s.CreatePhotoSet(ctx, "Selection")
	require.NoError(t, err)
	_, err = s.ChangePhotoSetMembers(ctx, set.ID, set.Revision, true, PhotoSetSelection{AssetIDs: assets[:1]})
	require.NoError(t, err)
	zero := 0
	for _, filters := range []string{`{"cameras":["Camera A"]}`, `{"capture_after":"2024-01-01","capture_before":"2025-01-01"}`, `{"rating_min":3,"rating_max":3}`, `{"set_ids":["` + set.ID + `"]}`} {
		for _, sort := range []string{"name", "relevance"} {
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","filters":`+filters+`,"sort":{"field":"`+sort+`","direction":"desc"}}`)
			request := PhotoBrowseRequest{Query: value, Facets: []string{"camera", "year", "rating", "set"}}
			s.photoSearchMemoBudget = &zero
			want, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			s.photoSearchMemoBudget = nil
			got, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, want, got, filters, sort)
			require.EqualValues(t, 1, got.Total)
		}
	}
}

func TestPhotoSearchMatchLexicalGeneration(t *testing.T) {
	t.Parallel()
	s, _, _, profile := collectionCoverageFixture(t, 0)
	node := browsePhotoNode(t, s, "scene.jpg", browseHash("lexical-memo"), "image/jpeg")
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"text":"Synthetic","sort":{"field":"name","direction":"asc"}}`), Facets: []string{"camera", "year"}}
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Zero(t, page.Total)
	collectionCoveragePublish(t, s, node, profile, "complete")
	page, err = s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
}

func TestPhotoSearchMatchEvictsLeastRecentlyUsed(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	budget := 2 * (6 + photoSearchEntryOverhead)
	s.photoSearchMemoBudget = &budget
	revision, idle := s.writeStamp()
	read := s.photoSearchRead(revision, idle)
	queries := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.HasPrefix(statement, "SELECT json_array(") {
			queries++
		}
	})
	load := func(n int) string {
		value, err := read.list(t.Context(), s.db, "SELECT json_array(?)", []any{n})
		require.NoError(t, err)
		return value
	}
	require.Equal(t, "[1111]", load(1111))
	require.Equal(t, "[2222]", load(2222))
	require.Equal(t, "[1111]", load(1111))
	require.Equal(t, "[3333]", load(3333))
	require.Equal(t, "[1111]", load(1111))
	require.Equal(t, "[2222]", load(2222))
	require.Equal(t, 4, queries)
}
