package store

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

func TestPhotoSearchRelevanceWithSuggestionsAndClosedFilters(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			s.photoSearchTest = &photoSearchTestHooks{}
			authored := albumAsset(t, s, "authored.jpg")
			machine := albumAsset(t, s, "machine.jpg")
			_, err := s.EditPhotoAuthoredBatch(t.Context(), PhotoAuthoredBatch{Targets: preparedPhotoTargets(t.Context(), t, s, PhotoSetSelection{AssetIDs: []string{authored.ID}}), Patch: PhotoAuthoredPatch{Caption: new("harbor")}})
			require.NoError(t, err)
			putPhotoSuggestion(t, s, machine, document.PhotoDescription{Caption: "harbor"})
			value := snapshotTestQuery(t, `{"syntax":"simple","text":"harbor","sort":{"field":"relevance","direction":"desc"}}`)
			request := PhotoBrowseRequest{Query: value}
			zero := 0
			s.photoSearchTest.budget = &zero
			want, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			s.photoSearchTest.budget = nil
			got, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Len(t, got.Items, 2)
			require.Equal(t, authored.ID, got.Items[0].AssetID)
			searches := 0
			recordPhotoStatements(t, s, func(statement string) {
				if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") && !strings.HasPrefix(statement, "SELECT a.asset_id FROM photo_assets a WHERE") {
					searches++
				}
			})
			request.Query.Sort.Field = "capture_time"
			request.Facets = []string{"camera", "year"}
			_, err = s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Zero(t, searches)
			request.Query.Sort.Field = "relevance"
			request.Query.Filters.RatingMin = new(int64(1))
			_, err = s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Zero(t, searches)
		})
	}
}

func TestPhotoSearchRelevanceDerivesAssetMatch(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			s.photoSearchTest = &photoSearchTestHooks{}
			ctx := t.Context()
			pair := authoredPair(t, s)
			raw := fileByRole(pair.Files, PhotoRoleRAW)
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:cr2","sort":{"field":"relevance","direction":"desc"}}`)
			request := PhotoBrowseRequest{Query: value}
			zero := 0
			s.photoSearchTest.budget = &zero
			want, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			s.photoSearchTest.budget = nil
			got, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Len(t, got.Items, 1)
			require.Equal(t, pair.ID, got.Items[0].AssetID)
			stored := request
			stored.Query.Sort.Field = "capture_time"
			stored.Facets = []string{"camera", "year"}
			searches := 0
			recordPhotoStatements(t, s, func(statement string) {
				if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
					searches++
				}
			})
			got, err = s.ListPhotoAssets(ctx, stored, nil)
			require.NoError(t, err)
			require.Zero(t, searches)
			s.photoSearchTest.budget = &zero
			want, err = s.ListPhotoAssets(ctx, stored, nil)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Len(t, got.Items, 1)
			require.Equal(t, pair.ID, got.Items[0].AssetID)
			s.photoSearchTest.budget = nil
			node, err := s.NodeByID(ctx, raw.NodeID)
			require.NoError(t, err)
			_, _, err = s.Trash(ctx, node.ID, node.Revision)
			require.NoError(t, err)
			got, err = s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			s.photoSearchTest.budget = &zero
			want, err = s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Empty(t, got.Items)
		})
	}
}

func TestPhotoSearchSuggestionUsesPlainSibling(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			s.photoSearchTest = &photoSearchTestHooks{}
			pair := authoredPair(t, s)
			putPhotoSuggestion(t, s, pair, document.PhotoDescription{Caption: "harbor"})
			request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"(name:cr2 AND NOT harbor) OR (name:jpg AND harbor)","sort":{"field":"relevance","direction":"desc"}}`)}
			zero := 0
			s.photoSearchTest.budget = &zero
			want, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			s.photoSearchTest.budget = nil
			got, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Len(t, got.Items, 1)
			require.False(t, got.Items[0].MatchedAISuggestion)
			searches := 0
			recordPhotoStatements(t, s, func(statement string) {
				if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
					searches++
				}
			})
			again, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.Len(t, again.Items, 1)
			require.Equal(t, pair.ID, again.Items[0].AssetID)
			require.False(t, again.Items[0].MatchedAISuggestion)
			require.Zero(t, searches)
		})
	}
}

func TestPhotoSearchRankReuseWithSuggestions(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		for _, caption := range []string{"harbor", "unrelated"} {
			t.Run(driverCase.name+"/"+caption, func(t *testing.T) {
				s := newTestStoreWithDriver(t, driverCase.driver)
				s.photoSearchTest = &photoSearchTestHooks{}
				authored := albumAsset(t, s, "harbor.jpg")
				machine := albumAsset(t, s, "machine.jpg")
				_, err := s.EditPhotoAuthoredBatch(t.Context(), PhotoAuthoredBatch{Targets: preparedPhotoTargets(t.Context(), t, s, PhotoSetSelection{AssetIDs: []string{authored.ID, machine.ID}}), Patch: PhotoAuthoredPatch{Rating: new(3)}})
				require.NoError(t, err)
				putPhotoSuggestion(t, s, machine, document.PhotoDescription{Caption: caption})
				request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"simple","text":"harbor","sort":{"field":"relevance","direction":"desc"}}`)}
				compiled := mustPhotoCompiled(t, s, request.Query)
				plainKey, err := photoSearchRankKey(compiled, "", CoverageSelection{}, false)
				require.NoError(t, err)
				suggestionKey, err := photoSearchRankKey(compiled, "", CoverageSelection{}, true)
				require.NoError(t, err)
				require.NotEqual(t, plainKey, suggestionKey)
				_, err = s.ListPhotoAssets(t.Context(), request, nil)
				require.NoError(t, err)
				request.Query.Filters.RatingMin = new(int64(3))
				zero := 0
				s.photoSearchTest.budget = &zero
				want, err := s.ListPhotoAssets(t.Context(), request, nil)
				require.NoError(t, err)
				s.photoSearchTest.budget = nil
				searches := 0
				recordPhotoStatements(t, s, func(statement string) {
					if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
						searches++
					}
				})
				got, err := s.ListPhotoAssets(t.Context(), request, nil)
				require.NoError(t, err)
				require.Equal(t, want, got)
				if caption == "harbor" {
					require.Len(t, got.Items, 2)
					require.Equal(t, authored.ID, got.Items[0].AssetID)
					require.Equal(t, machine.ID, got.Items[1].AssetID)
					require.True(t, got.Items[1].MatchedAISuggestion)
				} else {
					require.Len(t, got.Items, 1)
					require.Equal(t, authored.ID, got.Items[0].AssetID)
				}
				require.Zero(t, searches)
			})
		}
	}
}

func TestPhotoSearchRankReuseForEmptyResults(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	browsePhotoNode(t, s, "harbor.jpg", browseHash("empty-rank"), "image/jpeg")
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"name:missing","sort":{"field":"relevance","direction":"desc"}}`)}
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	searches := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			searches++
		}
	})
	request.Query.Sort.Field = "capture_time"
	request.Facets = []string{"camera", "year"}
	page, err = s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Zero(t, searches)
}

func TestPhotoSearchComplexSuggestionFallback(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			s.photoSearchTest = &photoSearchTestHooks{}
			ctx := t.Context()
			pair := albumAsset(t, s, "harbor.jpg")
			raw := browsePhotoNode(t, s, "harbor.cr2", browseHash("complex-suggestion-raw"), "application/octet-stream")
			pair, err := s.AttachPhotoFile(ctx, pair.ID, pair.Revision, raw.ID, PhotoRoleRAW, nil)
			require.NoError(t, err)
			putPhotoSuggestion(t, s, pair, document.PhotoDescription{Tags: []string{"coast"}})
			query := `(extension:cr2 AND name:harbor AND coast) OR (extension:jpg AND NOT coast) OR lighthouse`
			value := snapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":%q,"sort":{"field":"relevance","direction":"desc"}}`, query))
			request := PhotoBrowseRequest{Query: value}
			zero := 0
			s.photoSearchTest.budget = &zero
			want, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			s.photoSearchTest.budget = nil
			got, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, want, got)
			searches := 0
			recordPhotoStatements(t, s, func(statement string) {
				if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
					searches++
				}
			})
			got, err = s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Len(t, got.Items, 1)
			require.Equal(t, pair.ID, got.Items[0].AssetID)
			require.False(t, got.Items[0].MatchedAISuggestion)
			require.Zero(t, searches)
		})
	}
}

func TestPhotoSearchMatchReuseAndInvalidation(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	first := browsePhotoNode(t, s, "harbor-one.jpg", browseHash("memo-one"), "image/jpeg")
	browsePhotoNode(t, s, "harbor-two.jpg", browseHash("memo-two"), "image/jpeg")
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := PhotoBrowseRequest{Query: value, PageSize: 1, Facets: []string{"camera", "year", "rating", "set"}}
	zero := 0
	s.photoSearchTest.budget = &zero
	want, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	wantNext, err := s.ListPhotoAssets(ctx, request, want.Next)
	require.NoError(t, err)
	s.photoSearchTest.budget = nil
	matches, searches := 0, 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "json_group_array(a.rowid)") {
			matches++
		}
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			searches++
		}
	})
	got, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Zero(t, matches)
	require.Equal(t, 1, searches)
	next, err := s.ListPhotoAssets(ctx, request, got.Next)
	require.NoError(t, err)
	require.Equal(t, wantNext, next)
	require.Zero(t, matches)
	require.Equal(t, 1, searches)
	got, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Zero(t, matches)
	require.Equal(t, 1, searches)

	browsePhotoNode(t, s, "harbor-three.jpg", browseHash("memo-three"), "image/jpeg")
	got, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.EqualValues(t, 3, got.Total)
	require.Zero(t, matches)
	require.Equal(t, 2, searches)
	_, _, err = s.Trash(ctx, first.ID, first.Revision)
	require.NoError(t, err)
	got, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, got.Total)
	require.Zero(t, matches)
	require.Equal(t, 3, searches)

	for _, sort := range []string{"name", "relevance"} {
		request.Query.Sort.Field = sort
		s.photoSearchTest.budget = &zero
		want, err = s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err)
		s.photoSearchTest.budget = nil
		got, err = s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestPhotoSearchMatchWithoutFacetsReusedOnNextPage(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	browsePhotoNode(t, s, "harbor-one.jpg", browseHash("closed-filters-one"), "image/jpeg")
	browsePhotoNode(t, s, "harbor-two.jpg", browseHash("closed-filters-two"), "image/jpeg")
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := PhotoBrowseRequest{Query: value, PageSize: 1}
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.NotNil(t, page.Next)
	searches := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			searches++
		}
	})
	next, err := s.ListPhotoAssets(t.Context(), request, page.Next)
	require.NoError(t, err)
	require.Len(t, next.Items, 1)
	require.NotEqual(t, page.Items[0].AssetID, next.Items[0].AssetID)
	require.Zero(t, searches)
}

func TestPhotoSearchCollapsedReuseKeepsMatchingRepresentative(t *testing.T) {
	t.Parallel()
	for _, sort := range []string{"name", "relevance"} {
		t.Run(sort, func(t *testing.T) {
			s := newTestStore(t)
			s.photoSearchTest = &photoSearchTestHooks{}
			ctx := t.Context()
			hash := browseHash("collapsed-reuse-pair")
			ordinary := browsePhotoNode(t, s, "harbor-0.bin", hash, "application/octet-stream")
			_, err := s.db.ExecContext(ctx, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=?`, ordinary.ID)
			require.NoError(t, err)
			firstCopy := browsePhotoNode(t, s, "harbor-a.jpg", hash, "image/jpeg")
			second := browsePhotoNode(t, s, "harbor-b.jpg", hash, "image/jpeg")
			third := browsePhotoNode(t, s, "harbor-c.jpg", browseHash("collapsed-reuse-third"), "image/jpeg")
			fourth := browsePhotoNode(t, s, "harbor-d.jpg", browseHash("collapsed-reuse-fourth"), "image/jpeg")
			firstAsset, err := s.PhotoAssetForNode(ctx, firstCopy.ID)
			require.NoError(t, err)
			selected, err := s.PhotoAssetForNode(ctx, second.ID)
			require.NoError(t, err)
			other, err := s.PhotoAssetForNode(ctx, third.ID)
			require.NoError(t, err)
			set, err := s.CreatePhotoSet(ctx, "Selected")
			require.NoError(t, err)
			_, err = s.ChangePhotoSetMembers(ctx, set.ID, set.Revision, true, PhotoSetSelection{AssetIDs: []string{selected.ID, other.ID}})
			require.NoError(t, err)
			fourthAsset, err := s.PhotoAssetForNode(ctx, fourth.ID)
			require.NoError(t, err)
			anotherSet, err := s.CreatePhotoSet(ctx, "Other")
			require.NoError(t, err)
			_, err = s.ChangePhotoSetMembers(ctx, anotherSet.ID, anotherSet.Revision, true, PhotoSetSelection{AssetIDs: []string{firstAsset.ID, fourthAsset.ID}})
			require.NoError(t, err)
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","filters":{"collapse_duplicates":true}}`)
			value.Filters.SetIDs = []string{set.ID}
			value.Sort.Field, value.Sort.Direction = sort, "asc"
			request := PhotoBrowseRequest{Query: value, PageSize: 1}
			first, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.EqualValues(t, 2, first.Total)
			searches := 0
			recordPhotoStatements(t, s, func(statement string) {
				if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
					searches++
				}
			})
			if sort == "relevance" {
				request.Query.Sort.Field = "name"
				first, err = s.ListPhotoAssets(ctx, request, nil)
				require.NoError(t, err)
				require.Zero(t, searches, "changing sort reuses the collapsed match")
			}
			require.Len(t, first.Items, 1)
			require.Equal(t, selected.ID, first.Items[0].AssetID)
			require.NotNil(t, first.Next)
			searches = 0
			next, err := s.ListPhotoAssets(ctx, request, first.Next)
			require.NoError(t, err)
			require.Len(t, next.Items, 1)
			require.Equal(t, other.ID, next.Items[0].AssetID)
			require.Zero(t, searches, "the next page reuses the collapsed match")
			request.PageSize = 2
			request.Facets = []string{"set", "camera"}
			_, err = s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			searches = 0
			reopened, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Zero(t, searches, "reopening Filters reuses its counts")
			zero := 0
			s.photoSearchTest.budget = &zero
			want, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, want, reopened)
			require.EqualValues(t, 3, *facetByDimension(t, SnapshotProjection{Facets: reopened.Facets}, "set").Total)
			s.photoSearchTest.budget = nil
			request.Query.Filters.SetIDs = []string{anotherSet.ID}
			searches = 0
			picked, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.NotZero(t, searches, "a different selection recomputes the match")
			require.Len(t, picked.Items, 2)
			require.Equal(t, firstAsset.ID, picked.Items[0].AssetID)
			require.Equal(t, fourthAsset.ID, picked.Items[1].AssetID)
			s.photoSearchTest.budget = &zero
			want, err = s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, want, picked)
			if sort == "relevance" {
				s.photoSearchTest.budget = nil
				s.photoSearchMemo = photoSearchMemo{}
				value.Filters.SetIDs = nil
				compiled := mustPhotoCompiled(t, s, value)
				coverage, err := normalizeCoverageSelection(CoverageSelection{})
				require.NoError(t, err)
				revision, idle := s.writeStamp()
				population, err := photoSearchRankPopulation(ctx, s.db, compiled, "", coverage, s.photoSearchRead(revision, idle), false)
				require.NoError(t, err)
				rows, err := s.db.QueryContext(ctx, `SELECT node_id FROM (`+population.sql+`)`, population.args...)
				require.NoError(t, err)
				defer func() { require.NoError(t, rows.Close()) }()
				var nodes []int64
				for rows.Next() {
					var id int64
					require.NoError(t, rows.Scan(&id))
					nodes = append(nodes, id)
				}
				require.NoError(t, rows.Err())
				require.Len(t, nodes, 3)
				require.NotContains(t, nodes, ordinary.ID)
				require.Contains(t, nodes, third.ID)
			}
		})
	}
}

func TestPhotoSearchMatchSnapshotRaces(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"before pin", "after pin", "commit in flight"} {
		for _, sort := range []string{"name", "relevance"} {
			t.Run(order+"/"+sort, func(t *testing.T) {
				s := newTestStore(t)
				s.photoSearchTest = &photoSearchTestHooks{}
				ctx := t.Context()
				browsePhotoNode(t, s, "harbor-one.jpg", browseHash("race-one"), "image/jpeg")
				query := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
				query.Sort.Field = sort
				request := PhotoBrowseRequest{Query: query, Facets: []string{"camera", "year"}}
				if sort == "relevance" {
					request.Facets = nil
				}
				page, err := s.ListPhotoAssets(ctx, request, nil)
				require.NoError(t, err)
				require.EqualValues(t, 1, page.Total)
				add := func() error {
					_, err := s.CreateFile(ctx, s.RootID(), "harbor-two.jpg", browseHash("race-two"), 20, "image/jpeg")
					return err
				}
				switch order {
				case "before pin":
					s.photoSearchTest.beforeLexicalReadHook = func() { s.photoSearchTest.beforeLexicalReadHook = nil; require.NoError(t, add()) }
					page, err = s.ListPhotoAssets(ctx, request, nil)
					require.NoError(t, err)
					require.EqualValues(t, 2, page.Total)
				case "after pin":
					s.photoSearchMemo = photoSearchMemo{}
					s.photoSearchTest.afterLexicalPinHook = func() { s.photoSearchTest.afterLexicalPinHook = nil; require.NoError(t, add()) }
					page, err = s.ListPhotoAssets(ctx, request, nil)
					require.NoError(t, err)
					require.EqualValues(t, 1, page.Total)
					for _, facet := range page.Facets {
						require.EqualValues(t, 1, *facet.Total)
					}
					page, err = s.ListPhotoAssets(ctx, request, nil)
					require.NoError(t, err)
					require.EqualValues(t, 2, page.Total)
				case "commit in flight":
					committed, release := make(chan struct{}), make(chan struct{})
					s.photoSearchTest.afterCommitHook = func() { close(committed); <-release }
					done := make(chan error, 1)
					go func() { done <- add() }()
					<-committed
					revision, idle := s.writeStamp()
					inFlightRead := s.photoSearchRead(revision, true)
					page, err = s.ListPhotoAssets(ctx, request, nil)
					close(release)
					require.NoError(t, <-done)
					s.photoSearchTest.afterCommitHook = nil
					settledRevision, _ := s.writeStamp()
					require.False(t, idle)
					require.Nil(t, inFlightRead)
					require.Nil(t, s.photoSearchRead(settledRevision, false))
					require.NoError(t, err)
					require.EqualValues(t, 2, page.Total)
				}
				if sort == "relevance" {
					request.Query.Sort.Field = "name"
					request.Facets = []string{"camera", "year"}
					page, err = s.ListPhotoAssets(ctx, request, nil)
					require.NoError(t, err)
				}
				for _, facet := range page.Facets {
					require.EqualValues(t, 2, *facet.Total)
				}
			})
		}
	}
}

func TestPhotoSearchMatchDropsOldRevisions(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	revision, idle := s.writeStamp()
	old := s.photoSearchRead(revision, idle)
	oldKey, err := photoSearchKey("old")
	require.NoError(t, err)
	old.remember(oldKey, "old")
	browsePhotoNode(t, s, "new.jpg", browseHash("revision-change"), "image/jpeg")
	revision, idle = s.writeStamp()
	current := s.photoSearchRead(revision, idle)
	newKey, err := photoSearchKey("new")
	require.NoError(t, err)
	current.remember(newKey, "new")
	s.photoSearchMemo.mu.Lock()
	defer s.photoSearchMemo.mu.Unlock()
	_, exists := s.photoSearchMemo.entries[oldKey]
	require.False(t, exists)
	require.Len(t, s.photoSearchMemo.entries, 1)
}

func TestPhotoSearchMatchTimelineAndEdits(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "password"))
	one := browsePhotoNode(t, s, "harbor-one.jpg", browseHash("timeline-one"), "image/jpeg")
	two := browsePhotoNode(t, s, "harbor-two.jpg", browseHash("timeline-two"), "image/jpeg")
	browsePhotoMetadata(t, s, one, "timeline-one", exifCapture("2024-01-01T12:00:00Z"))
	browsePhotoMetadata(t, s, two, "timeline-two", exifCapture("2023-01-01T12:00:00Z"))
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor"}`)
	request := SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}}
	zero := 0
	s.photoSearchTest.budget = &zero
	want, err := s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	s.photoSearchTest.budget = nil
	_, err = s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: value}, nil)
	require.NoError(t, err)
	searches := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			searches++
		}
	})
	got, err := s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	require.Equal(t, want.Facets, got.Facets)
	require.EqualValues(t, 2, *got.Facets[0].Total)
	require.Zero(t, searches)
	asset, err := s.PhotoAssetForNode(ctx, one.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	got, err = s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 1, *got.Facets[0].Total)
	require.NotZero(t, searches)
	_, _, err = s.Move(ctx, two.ID, s.RootID(), "coast.jpg", two.Revision)
	require.NoError(t, err)
	got, err = s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	require.Zero(t, *got.Facets[0].Total)
}

func TestPhotoSearchInvalidatesAfterAnotherStoreHidesPhoto(t *testing.T) {
	t.Parallel()
	for _, dc := range walkTestDrivers() {
		t.Run(dc.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, dc.driver)
			s.photoSearchTest = &photoSearchTestHooks{}
			ctx := t.Context()
			require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
			node := browsePhotoNode(t, s, "harbor.jpg", browseHash("another-store-hide"), "image/jpeg")
			asset, err := s.PhotoAssetForNode(ctx, node.ID)
			require.NoError(t, err)
			other, err := Open(ctx, s.path, dc.driver)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, other.Close()) })
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"capture_time","direction":"desc"}}`)
			request := PhotoBrowseRequest{Query: value, Facets: []string{"camera"}}
			timeline := SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}}
			revision := s.WriteRevision()
			first, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, revision, s.WriteRevision(), "a search does not report a write")
			require.EqualValues(t, 1, first.Total)
			initial, err := s.MaterializeQuerySnapshot(ctx, timeline)
			require.NoError(t, err)
			require.EqualValues(t, 1, *initial.Facets[0].Total)
			hidden, err := other.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
			require.NoError(t, err)
			changed, err := s.MaterializeQuerySnapshot(ctx, timeline)
			require.NoError(t, err)
			require.Zero(t, *changed.Facets[0].Total)
			after, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, revision, s.WriteRevision(), "another Store does not report a local write")
			require.Zero(t, after.Total)
			require.Empty(t, after.Items)
			require.Zero(t, *after.Facets[0].Total)
			token, _, err := other.UnlockPhotoHidden(ctx, "synthetic-passcode")
			require.NoError(t, err)
			visible, err := other.SetPhotoAssetHidden(WithPhotoHiddenToken(ctx, token), hidden.ID, hidden.Revision, false)
			require.NoError(t, err)
			changed, err = s.MaterializeQuerySnapshot(ctx, timeline)
			require.NoError(t, err)
			require.EqualValues(t, 1, *changed.Facets[0].Total)
			after, err = s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.EqualValues(t, 1, after.Total)
			require.Len(t, after.Items, 1)
			require.EqualValues(t, 1, *after.Facets[0].Total)
			var hideErr error
			var intervening PhotoBrowsePage
			s.photoSearchTest.afterLexicalPinHook = func() {
				s.photoSearchTest.afterLexicalPinHook = nil
				_, hideErr = other.SetPhotoAssetHidden(ctx, visible.ID, visible.Revision, true)
				if hideErr == nil {
					intervening, hideErr = s.ListPhotoAssets(ctx, request, nil)
				}
			}
			pinned, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, hideErr)
			require.Zero(t, intervening.Total)
			require.NoError(t, err)
			require.EqualValues(t, 1, pinned.Total)
			after, err = s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Zero(t, after.Total)
			require.Empty(t, after.Items)
		})
	}
}

func TestPhotoSearchObserverKeepsRelativeVaultPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	ctx := t.Context()
	s, err := Open(ctx, "docbank.db")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	node := browsePhotoNode(t, s, "harbor.jpg", browseHash("relative-observer"), "image/jpeg")
	asset, err := s.PhotoAssetForNode(ctx, node.ID)
	require.NoError(t, err)
	other, err := Open(ctx, filepath.Join(dir, "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	t.Chdir(t.TempDir())
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"capture_time","direction":"desc"}}`), Facets: []string{"camera"}}
	_, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	searches := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			searches++
		}
	})
	_, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Zero(t, searches)
	_, err = other.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	after, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Zero(t, after.Total)
}

func TestPhotoSearchMatchKeepsMemberPredicatesTogether(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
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
	searches := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			searches++
		}
	})
	for _, text := range []string{"name:cat AND tag:travel", "name:cat2 AND tag:travel"} {
		for _, sort := range []string{"name", "relevance"} {
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"`+text+`","sort":{"field":"`+sort+`","direction":"desc"}}`)
			request := PhotoBrowseRequest{Query: value, Facets: []string{"camera", "year"}}
			s.photoSearchTest.budget = &zero
			want, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			s.photoSearchTest.budget = nil
			got, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, want, got, text, sort)
			searches = 0
			again, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Equal(t, got, again, text, sort)
			require.Zero(t, searches, text, sort)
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
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	browsePhotoNode(t, s, "harbor-one.jpg", browseHash("pinned-one"), "image/jpeg")
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`), Facets: []string{"camera", "year"}}
	_, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	pinned, resume := make(chan struct{}), make(chan struct{})
	committed, finish := make(chan struct{}), make(chan struct{})
	s.photoSearchTest.afterLexicalPinHook = func() {
		close(pinned)
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}
	s.photoSearchTest.afterCommitHook = func() {
		close(committed)
		select {
		case <-finish:
		case <-ctx.Done():
		}
	}
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal("timed out waiting for the read or commit")
		}
	}
	type pageResult struct {
		page PhotoBrowsePage
		err  error
	}
	result := make(chan pageResult, 1)
	go func() { page, err := s.ListPhotoAssets(ctx, request, nil); result <- pageResult{page, err} }()
	wait(pinned)
	written := make(chan error, 1)
	go func() {
		_, err := s.CreateFile(ctx, s.RootID(), "harbor-two.jpg", browseHash("pinned-two"), 20, "image/jpeg")
		written <- err
	}()
	wait(committed)
	close(resume)
	var got pageResult
	select {
	case got = <-result:
	case <-ctx.Done():
		t.Fatal("timed out waiting for the page")
	}
	close(finish)
	select {
	case err := <-written:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for the commit")
	}
	s.photoSearchTest.afterLexicalPinHook = nil
	s.photoSearchTest.afterCommitHook = nil
	require.NoError(t, got.err)
	require.EqualValues(t, 1, got.page.Total)
	for _, facet := range got.page.Facets {
		require.EqualValues(t, 1, *facet.Total)
	}
	page, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, page.Total)
	for _, facet := range page.Facets {
		require.EqualValues(t, 2, *facet.Total)
	}
}

func TestPhotoSearchMatchSelectedFilters(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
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
			s.photoSearchTest.budget = &zero
			want, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			s.photoSearchTest.budget = nil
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
	_, _, oldKey, err := photoSearchMatchStatement(t.Context(), s.db, request.Query, false, "generation-one", CoverageSelection{})
	require.NoError(t, err)
	_, _, newKey, err := photoSearchMatchStatement(t.Context(), s.db, request.Query, false, "generation-two", CoverageSelection{})
	require.NoError(t, err)
	require.NotEqual(t, oldKey, newKey)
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
	s.photoSearchTest = &photoSearchTestHooks{}
	budget := 2 * (6 + photoSearchEntryOverhead)
	s.photoSearchTest.budget = &budget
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

func TestPhotoSearchFacetMemoRegroupsAndEvicts(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	for i, camera := range []string{"Camera A", "Camera B"} {
		node := browsePhotoNode(t, s, "harbor-"+camera+".jpg", browseHash("facet-memo-"+camera), "image/jpeg")
		browsePhotoMetadata(t, s, node, "facet-memo-"+camera, photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(camera)), photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens")), exifCapture([]string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z"}[i]))
	}
	groups := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.HasPrefix(statement, "WITH m AS MATERIALIZED") {
			groups++
		}
	})
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := PhotoBrowseRequest{Query: value, Facets: []string{"camera", "lens", "year"}}
	first, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, 1, groups)
	groups = 0
	again, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.Zero(t, groups)
	selected := request
	selected.Query.Filters.Cameras = []string{"Camera A"}
	picked, err := s.ListPhotoAssets(ctx, selected, nil)
	require.NoError(t, err)
	require.Equal(t, 1, groups, "the camera observation survives regrouping")
	require.EqualValues(t, 1, picked.Total)
	require.True(t, picked.Facets[0].Values[0].Selected)
	zero := 0
	s.photoSearchTest.budget = &zero
	want, err := s.ListPhotoAssets(ctx, selected, nil)
	require.NoError(t, err)
	s.photoSearchTest.budget = nil
	require.Equal(t, want, picked)

	year := request
	year.Query.Filters.CaptureAfter, year.Query.Filters.CaptureBefore = "2024-01-01", "2025-01-01"
	groups = 0
	yearPage, err := s.ListPhotoAssets(ctx, year, nil)
	require.NoError(t, err)
	require.Equal(t, 1, groups, "the year observation survives regrouping")
	s.photoSearchTest.budget = &zero
	yearWant, err := s.ListPhotoAssets(ctx, year, nil)
	require.NoError(t, err)
	s.photoSearchTest.budget = nil
	require.Equal(t, yearWant, yearPage)

	memo := &s.photoSearchMemo
	drop := func(dimension string) bool {
		memo.mu.Lock()
		defer memo.mu.Unlock()
		for key, item := range memo.entries {
			entry := photoSearchEntry(item)
			var value photoFacetMemoValue
			if json.Unmarshal([]byte(entry.value), &value) != nil || value.Dimension != dimension || value.Total != 2 {
				continue
			}
			delete(memo.entries, key)
			memo.bytes -= len(entry.value) + photoSearchEntryOverhead
			memo.lru.Remove(item)
			return true
		}
		return false
	}
	groups = 0
	again, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.Zero(t, groups, "per-dimension observations reconstruct the group")
	require.True(t, drop("lens"))
	groups = 0
	again, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.Equal(t, 1, groups, "a missing dimension rebuilds the group")
}

func TestPhotoSearchRelevanceWithoutPositiveText(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	node := browsePhotoNode(t, s, "harbor.jpg", browseHash("negative-harbor"), "image/jpeg")
	browsePhotoMetadata(t, s, node, "negative-harbor", photoMetadataField("image.exif.iso", "image.exif", "ISO", photoInteger(100)))
	coast := browsePhotoNode(t, s, "coast.jpg", browseHash("negative-coast"), "image/jpeg")
	harborAsset, err := s.PhotoAssetForNode(ctx, node.ID)
	require.NoError(t, err)
	coastAsset, err := s.PhotoAssetForNode(ctx, coast.ID)
	require.NoError(t, err)
	zero := 0
	for text, expected := range map[string]string{"NOT name:harbor": coastAsset.ID, "iso:100": harborAsset.ID} {
		value := snapshotTestQuery(t, `{"syntax":"advanced","text":"`+text+`","sort":{"field":"relevance","direction":"desc"}}`)
		request := PhotoBrowseRequest{Query: value}
		s.photoSearchTest.budget = &zero
		want, err := s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err, text)
		s.photoSearchTest.budget = nil
		got, err := s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err, text)
		require.Equal(t, want, got, text)
		require.Len(t, got.Items, 1, text)
		require.Equal(t, expected, got.Items[0].AssetID, text)
	}
}

func TestPhotoSearchFacetMemoGroupBudget(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	for i := range 20 {
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%02d.jpg", i), browseHash(fmt.Sprint("memo-budget", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, fmt.Sprint("memo-budget", i), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(strings.Repeat("C", 40))), photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString(strings.Repeat("L", 40))), exifCapture("2024-01-01T12:00:00Z"))
	}
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor"}`)
	compiled := mustPhotoCompiled(t, s, value)
	revision, idle := s.writeStamp()
	read := s.photoSearchRead(revision, idle)
	_, key, _, err := lookupPhotoSearchMatch(ctx, s.db, value, false, "", CoverageSelection{}, read)
	require.NoError(t, err)
	listed, err := listPhotoSearchMatch(ctx, s.db, value, false, "", CoverageSelection{}, read)
	require.NoError(t, err)
	options := defaultSnapshotMaterializeOptions()
	options.SearchRead, options.SearchKey, options.SearchMatch, options.SearchFilters = read, key, &listed, value.Filters
	options.MaxSerializedBytes = 1800
	for _, dimension := range []string{"camera", "lens", "year"} {
		facets, err := materializePhotoFacets(ctx, s.db, compiled, "", CoverageSelection{}, []string{dimension}, options, new(int64))
		require.NoError(t, err)
		require.True(t, facets[0].Available, dimension)
	}
	combined, err := materializePhotoFacets(ctx, s.db, compiled, "", CoverageSelection{}, []string{"camera", "lens", "year"}, options, new(int64))
	require.NoError(t, err)
	uncached := options
	uncached.SearchRead = nil
	want, err := materializePhotoFacets(ctx, s.db, compiled, "", CoverageSelection{}, []string{"camera", "lens", "year"}, uncached, new(int64))
	require.NoError(t, err)
	require.Equal(t, want, combined)
	for _, facet := range combined {
		require.Equal(t, "byte_budget_exceeded", facet.Reason)
	}
}

func TestPhotoSearchFacetMemoGroupMemberBudget(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	var ids []string
	for i := range 3 {
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%02d.jpg", i), browseHash(fmt.Sprint("member-budget", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, fmt.Sprint("member-budget", i), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Camera")), exifCapture("2024-01-01T12:00:00Z"))
		asset, err := s.PhotoAssetForNode(ctx, node.ID)
		require.NoError(t, err)
		ids = append(ids, asset.ID)
	}
	for _, name := range []string{"one", "two"} {
		set, err := s.CreatePhotoSet(ctx, name)
		require.NoError(t, err)
		_, err = s.ChangePhotoSetMembers(ctx, set.ID, set.Revision, true, PhotoSetSelection{AssetIDs: ids})
		require.NoError(t, err)
	}
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor"}`)
	compiled := mustPhotoCompiled(t, s, value)
	revision, idle := s.writeStamp()
	read := s.photoSearchRead(revision, idle)
	_, key, _, err := lookupPhotoSearchMatch(ctx, s.db, value, false, "", CoverageSelection{}, read)
	require.NoError(t, err)
	listed, err := listPhotoSearchMatch(ctx, s.db, value, false, "", CoverageSelection{}, read)
	require.NoError(t, err)
	options := defaultSnapshotMaterializeOptions()
	options.SearchRead, options.SearchKey, options.SearchMatch, options.SearchFilters = read, key, &listed, value.Filters
	options.FacetMemberLimit = 5
	for _, dimension := range []string{"camera", "year"} {
		facets, err := materializePhotoFacets(ctx, s.db, compiled, "", CoverageSelection{}, []string{dimension}, options, new(int64))
		require.NoError(t, err)
		require.True(t, facets[0].Available)
	}
	got, err := materializePhotoFacets(ctx, s.db, compiled, "", CoverageSelection{}, []string{"camera", "set"}, options, new(int64))
	require.NoError(t, err)
	options.SearchRead = nil
	want, err := materializePhotoFacets(ctx, s.db, compiled, "", CoverageSelection{}, []string{"camera", "set"}, options, new(int64))
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.True(t, got[0].Available)
	require.Equal(t, "member_budget_exceeded", got[1].Reason)
}

func TestPhotoSearchFacetMemoRestoresEvictedMatch(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	browsePhotoNode(t, s, "harbor.jpg", browseHash("evict-asset"), "image/jpeg")
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := PhotoBrowseRequest{Query: value, Facets: []string{"camera", "lens"}}
	searches := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			searches++
		}
	})
	_, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	_, _, key, err := photoSearchMatchStatement(ctx, s.db, photoSearchUnpicked(value), false, "", CoverageSelection{})
	require.NoError(t, err)
	memo := &s.photoSearchMemo
	memo.mu.Lock()
	item := memo.entries[key]
	if item != nil {
		entry := photoSearchEntry(item)
		delete(memo.entries, key)
		memo.bytes -= len(entry.value) + photoSearchEntryOverhead
		memo.lru.Remove(item)
	}
	memo.mu.Unlock()
	require.NotNil(t, item)
	searches = 0
	_, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, 1, searches)
	request.Facets = nil
	_, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, 1, searches, "the counts request restored the list")
}

func TestPhotoSearchFacetMemoKeepsSelectedBeyondTopValues(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	for i := range 55 {
		name := fmt.Sprintf("Camera %02d", i)
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%02d.jpg", i), browseHash(fmt.Sprint("memo-top", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, fmt.Sprint("memo-top", i), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(name)))
	}
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := PhotoBrowseRequest{Query: value, Facets: []string{"camera"}}
	_, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	request.Query.Filters.Cameras = []string{"Camera 54"}
	groups := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "SELECT 'metadata'") {
			groups++
		}
	})
	got, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Zero(t, groups)
	zero := 0
	s.photoSearchTest.budget = &zero
	want, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	var selected bool
	for _, v := range got.Facets[0].Values {
		if v.Key == "Camera 54" {
			selected = v.Selected
		}
	}
	require.True(t, selected)
}

func TestPhotoSearchRelevanceCachesScoredMembers(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	browsePhotoNode(t, s, "harbor.jpg", browseHash("score-list-harbor"), "image/jpeg")
	browsePhotoNode(t, s, "longer-harbor-name.jpg", browseHash("score-list-long"), "image/jpeg")
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"relevance","direction":"desc"}}`)
	request := PhotoBrowseRequest{Query: value}
	zero := 0
	s.photoSearchTest.budget = &zero
	want, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	s.photoSearchTest.budget = nil
	lists := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			lists++
		}
	})
	got, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, lists)
	got, err = s.ListPhotoAssets(ctx, request, nil)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, lists)
}
