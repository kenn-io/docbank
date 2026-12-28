package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"uuid"
)

type blockedPhotoMatchQuerier struct {
	corestore.MetadataQuerier

	queries atomic.Int32
	release chan struct{}
}

func (q *blockedPhotoMatchQuerier) QueryRowContext(ctx context.Context, statement string, args ...any) *sql.Row {
	q.queries.Add(1)
	<-q.release
	return q.MetadataQuerier.QueryRowContext(ctx, statement, args...)
}

func TestPhotoSearchMatchConcurrentDeduplication(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			t.Parallel()
			s := newTestStoreWithDriver(t, driverCase.driver)
			revision, idle := s.WriteStamp()
			read := s.PhotoSearchRead(revision, idle)
			synctest.Test(t, func(t *testing.T) {
				q := &blockedPhotoMatchQuerier{MetadataQuerier: s.DB, release: make(chan struct{})}
				done := make(chan error, 2)
				load := func() {
					_, err := read.List(t.Context(), q, "SELECT json_array(?)", []any{1})
					done <- err
				}
				go load()
				synctest.Wait()
				go load()
				synctest.Wait()
				queries := q.queries.Load()
				close(q.release)
				require.NoError(t, <-done)
				require.NoError(t, <-done)
				require.EqualValues(t, 1, queries)
			})
		})
	}
}

func TestPhotoSearchCacheSurvivesExportProgress(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			ctx := t.Context()
			albumAsset(t, s, "harbor.jpg")
			plan := exportPlanFixture(t, s, "owner")
			_, err := s.QueueExportJob(ctx, "owner", bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
			require.NoError(t, err)
			claim, err := s.ClaimExportJob(ctx)
			require.NoError(t, err)
			request := photostore.PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"simple","text":"harbor"}`)}
			want := mustBrowse(t, s, request, nil)
			require.Len(t, want.Items, 1)
			searches := 0
			recordPhotoFTSSearches(t, s, &searches)
			revision := s.WriteRevision()
			require.NoError(t, s.AdvanceExportJob(ctx, claim, plan.RoleEntries, plan.RoleBytes))
			require.Greater(t, s.WriteRevision(), revision)
			got := mustBrowse(t, s, request, nil)
			require.Equal(t, want, got)
			require.Zero(t, searches)
		})
	}
}

func TestPhotoSearchCacheSurvivesPeopleUpdates(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	albumAsset(t, s, "harbor.jpg")
	linked := seedDocumentPeopleEvent(t, s, "letter.txt", "d5", nil)
	unlinked := seedDocumentPeopleEvent(t, s, "note.txt", "d6", nil)
	// The first publication gives the letter's author a person record.
	mustPublishPeople(t, s, documentPeoplePublicationForInput(t, mustPeopleInputs(t, s, linked.ID)))
	withoutPeople := documentPeoplePublicationForInput(t, mustPeopleInputs(t, s, unlinked.ID))
	withoutPeople.People.Edges = []document.DocumentPersonEdgeV1{}
	mustPublishPeople(t, s, withoutPeople)
	execStorageTx(t, s, `UPDATE document_people_state SET binding_epoch=binding_epoch+1`)

	// Adding a person clears saved results, so Grace must exist before the first
	// search for the tag at the end to be what clears them.
	grace := mustPerson(t, s, "Grace", "operator")
	request := photostore.PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"simple","text":"harbor"}`)}
	want := mustBrowse(t, s, request, nil)
	require.Len(t, want.Items, 1)
	searches := 0
	recordPhotoFTSSearches(t, s, &searches)
	events := watchPhotoChanges(t, s)

	withoutPeople = documentPeoplePublicationForInput(t, mustPeopleInputs(t, s, unlinked.ID))
	withoutPeople.People.Edges = []document.DocumentPersonEdgeV1{}
	mustPublishPeople(t, s, withoutPeople)
	require.Empty(t, events, "a document that links to nobody changes no open view")
	mustPublishPeople(t, s, documentPeoplePublicationForInput(t, mustPeopleInputs(t, s, linked.ID)))
	requirePhotoSignal(t, events, "the People view lists people by their document links")
	require.Equal(t, want, mustBrowse(t, s, request, nil))
	require.Zero(t, searches, "people updates must not repeat the search")

	saving, release := make(chan struct{}), make(chan struct{})
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{BeforeCommitHook: func() { close(saving); <-release }}
	saved := make(chan error, 1)
	go func() {
		saved <- s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE document_people_state SET binding_epoch=binding_epoch+1`)
			return err
		})
	}()
	<-saving
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	close(release)
	require.NoError(t, <-saved)
	s.PhotoSearchTest = nil
	require.NoError(t, err)
	require.Equal(t, want, page)
	require.Zero(t, searches, "a people update being saved must not repeat the search")

	mustMarkPerson(t, s, want.Items[0].ContentVersionID, grace.PersonID, "")
	mustBrowse(t, s, request, nil)
	require.NotZero(t, searches, "a person tag can change which photos match")
}

func recordPhotoFTSSearches(t *testing.T, s *Store, count *int) {
	t.Helper()
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			(*count)++
		}
	})
}

func uncachedPhotoSearchPage(t *testing.T, s *Store, request photostore.PhotoBrowseRequest) photostore.PhotoBrowsePage {
	t.Helper()
	zero := 0
	previous := s.PhotoSearchTest.Budget
	s.PhotoSearchTest.Budget = &zero
	defer func() { s.PhotoSearchTest.Budget = previous }()
	page := mustBrowse(t, s, request, nil)
	return page
}

func TestPhotoSearchRelevanceWithSuggestionsAndClosedFilters(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
			authored := albumAsset(t, s, "authored.jpg")
			machine := albumAsset(t, s, "machine.jpg")
			mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: []string{authored.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("harbor")}})
			mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: []string{authored.ID, machine.ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(3)}})
			putPhotoSuggestion(t, s, machine, document.PhotoDescription{Caption: "harbor"})
			value := snapshotTestQuery(t, `{"syntax":"simple","text":"harbor","sort":{"field":"relevance","direction":"desc"}}`)
			request := photostore.PhotoBrowseRequest{Query: value}
			want := uncachedPhotoSearchPage(t, s, request)
			got := mustBrowse(t, s, request, nil)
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
			mustBrowse(t, s, request, nil)
			require.Zero(t, searches)
			request.Query.Sort.Field = "relevance"
			request.Query.Filters.RatingMin = new(int64(3))
			want = uncachedPhotoSearchPage(t, s, request)
			searches = 0
			got = mustBrowse(t, s, request, nil)
			require.Equal(t, want, got)
			require.Len(t, got.Items, 2)
			require.Equal(t, authored.ID, got.Items[0].AssetID)
			require.Equal(t, machine.ID, got.Items[1].AssetID)
			require.True(t, got.Items[1].MatchedAISuggestion)
			require.Zero(t, searches)
		})
	}
}

func TestPhotoSearchRelevanceDerivesAssetMatch(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}

			pair := authoredPair(t, s)
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:cr2","sort":{"field":"relevance","direction":"desc"}}`)
			request := photostore.PhotoBrowseRequest{Query: value}
			zero := 0
			s.PhotoSearchTest.Budget = &zero
			want := mustBrowse(t, s, request, nil)
			s.PhotoSearchTest.Budget = nil
			got := mustBrowse(t, s, request, nil)
			require.Equal(t, want, got)
			require.Len(t, got.Items, 1)
			require.Equal(t, pair.ID, got.Items[0].AssetID)
			stored := request
			stored.Query.Sort.Field = "capture_time"
			stored.Facets = []string{"camera", "year"}
			searches := 0
			recordPhotoFTSSearches(t, s, &searches)
			got = mustBrowse(t, s, stored, nil)
			require.Zero(t, searches)
			s.PhotoSearchTest.Budget = &zero
			want = mustBrowse(t, s, stored, nil)
			require.Equal(t, want, got)
			require.Len(t, got.Items, 1)
			require.Equal(t, pair.ID, got.Items[0].AssetID)
			s.PhotoSearchTest.Budget = nil
			t.Run("empty result", func(t *testing.T) {
				request := photostore.PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"name:missing","sort":{"field":"relevance","direction":"desc"}}`)}
				page := mustBrowse(t, s, request, nil)
				require.Empty(t, page.Items)
				searches := 0
				recordPhotoFTSSearches(t, s, &searches)
				request.Query.Sort.Field = "capture_time"
				request.Facets = []string{"camera", "year"}
				page = mustBrowse(t, s, request, nil)
				require.Empty(t, page.Items)
				require.Zero(t, searches)
			})
			t.Run("member predicates", func(t *testing.T) {
				raw := fileByRole(pair.Files, photostore.PhotoRoleRAW)
				jpg := fileByRole(pair.Files, photostore.PhotoRoleImage)
				rawNode := mustNode(t, s, raw.NodeID)
				mustMove(t, s, rawNode.ID, s.RootID(), "cat.cr2", rawNode.Revision)
				jpgNode := mustNode(t, s, jpg.NodeID)
				mustMove(t, s, jpgNode.ID, s.RootID(), "cat2.cat", jpgNode.Revision)
				rawNode = mustNode(t, s, rawNode.ID)
				tag := mustTag(t, s, "travel")
				mustAssignTag(t, s, tag.ID, rawNode.ID, rawNode.Revision)
				zero := 0
				searches := 0
				recordPhotoFTSSearches(t, s, &searches)
				for _, text := range []string{"name:cat AND tag:travel", "name:cat2 AND tag:travel"} {
					for _, sort := range []string{"name", "relevance"} {
						value := snapshotTestQuery(t, `{"syntax":"advanced","text":"`+text+`","sort":{"field":"`+sort+`","direction":"desc"}}`)
						request := photostore.PhotoBrowseRequest{Query: value, Facets: []string{"camera", "year"}}
						s.PhotoSearchTest.Budget = &zero
						want := mustBrowse(t, s, request, nil)
						s.PhotoSearchTest.Budget = nil
						got := mustBrowse(t, s, request, nil)
						require.Equal(t, want, got, text, sort)
						searches = 0
						again := mustBrowse(t, s, request, nil)
						require.Equal(t, got, again, text, sort)
						require.Zero(t, searches, text, sort)
						if strings.Contains(text, "cat2") {
							require.Zero(t, got.Total)
						} else {
							require.EqualValues(t, 1, got.Total)
						}
					}
				}
			})
		})
	}
}

func TestPhotoSearchSuggestionUsesPlainSibling(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
			pair := authoredPair(t, s)
			putPhotoSuggestion(t, s, pair, document.PhotoDescription{Caption: "harbor"})
			request := photostore.PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"(name:cr2 AND NOT harbor) OR (name:jpg AND harbor)","sort":{"field":"relevance","direction":"desc"}}`)}
			want := uncachedPhotoSearchPage(t, s, request)
			got := mustBrowse(t, s, request, nil)
			require.Equal(t, want, got)
			require.Len(t, got.Items, 1)
			require.False(t, got.Items[0].MatchedAISuggestion)
			searches := 0
			recordPhotoFTSSearches(t, s, &searches)
			again := mustBrowse(t, s, request, nil)
			require.Len(t, again.Items, 1)
			require.Equal(t, pair.ID, again.Items[0].AssetID)
			require.False(t, again.Items[0].MatchedAISuggestion)
			require.Zero(t, searches)
		})
	}
}

func TestPhotoSearchMatchReuseAndInvalidation(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}

	first := browsePhotoNode(t, s, "harbor-one.jpg", browseHash("memo-one"), "image/jpeg")
	browsePhotoNode(t, s, "harbor-two.jpg", browseHash("memo-two"), "image/jpeg")
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := photostore.PhotoBrowseRequest{Query: value, PageSize: 1, Facets: []string{"camera", "year", "rating", "set"}}
	t.Run("closed filters", func(t *testing.T) {
		closed := request
		closed.Facets = nil
		page := mustBrowse(t, s, closed, nil)
		require.NotNil(t, page.Next)
		searches := 0
		recordPhotoFTSSearches(t, s, &searches)
		next := mustBrowse(t, s, closed, page.Next)
		require.Len(t, next.Items, 1)
		require.NotEqual(t, page.Items[0].AssetID, next.Items[0].AssetID)
		require.Zero(t, searches)
	})
	s.PhotoSearchMemo = corestore.PhotoSearchMemo{}
	zero := 0
	s.PhotoSearchTest.Budget = &zero
	want := mustBrowse(t, s, request, nil)
	wantNext := mustBrowse(t, s, request, want.Next)
	s.PhotoSearchTest.Budget = nil
	matches, searches := 0, 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "json_group_array(a.rowid)") {
			matches++
		}
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			searches++
		}
	})
	got := mustBrowse(t, s, request, nil)
	require.Equal(t, want, got)
	require.Zero(t, matches)
	require.Equal(t, 1, searches)
	next := mustBrowse(t, s, request, got.Next)
	require.Equal(t, wantNext, next)
	require.Zero(t, matches)
	require.Equal(t, 1, searches)
	got = mustBrowse(t, s, request, nil)
	require.Equal(t, want, got)
	require.Zero(t, matches)
	require.Equal(t, 1, searches)

	browsePhotoNode(t, s, "harbor-three.jpg", browseHash("memo-three"), "image/jpeg")
	got = mustBrowse(t, s, request, nil)
	require.EqualValues(t, 3, got.Total)
	require.Zero(t, matches)
	require.Equal(t, 2, searches)
	mustTrash(t, s, first.ID, first.Revision)
	got = mustBrowse(t, s, request, nil)
	require.EqualValues(t, 2, got.Total)
	require.Zero(t, matches)
	require.Equal(t, 3, searches)

	for _, sort := range []string{"name", "relevance"} {
		request.Query.Sort.Field = sort
		s.PhotoSearchTest.Budget = &zero
		want = mustBrowse(t, s, request, nil)
		s.PhotoSearchTest.Budget = nil
		got = mustBrowse(t, s, request, nil)
		require.Equal(t, want, got)
	}
	t.Run("lexical publication", func(t *testing.T) {
		s, _, _, profile := collectionCoverageFixture(t, 0)
		node := browsePhotoNode(t, s, "scene.jpg", browseHash("lexical-memo"), "image/jpeg")
		request := photostore.PhotoBrowseRequest{Query: snapshotTestQuery(t, `{"text":"Synthetic","sort":{"field":"name","direction":"asc"}}`), Facets: []string{"camera", "year"}}
		page := mustBrowse(t, s, request, nil)
		require.Zero(t, page.Total)
		collectionCoveragePublish(t, s, node, profile, "complete")
		page = mustBrowse(t, s, request, nil)
		require.EqualValues(t, 1, page.Total)
	})
}

func TestPhotoSearchCollapsedReuseKeepsMatchingRepresentative(t *testing.T) {
	t.Parallel()
	for _, sort := range []string{"name", "relevance"} {
		t.Run(sort, func(t *testing.T) {
			s := newTestStore(t)
			s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
			ctx := t.Context()
			hash := browseHash("collapsed-reuse-pair")
			ordinary := browsePhotoNode(t, s, "harbor-0.bin", hash, "application/octet-stream")
			mustExec(t, s.DB, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=?`, ordinary.ID)
			firstCopy := browsePhotoNode(t, s, "harbor-a.jpg", hash, "image/jpeg")
			second := browsePhotoNode(t, s, "harbor-b.jpg", hash, "image/jpeg")
			third := browsePhotoNode(t, s, "harbor-c.jpg", browseHash("collapsed-reuse-third"), "image/jpeg")
			fourth := browsePhotoNode(t, s, "harbor-d.jpg", browseHash("collapsed-reuse-fourth"), "image/jpeg")
			firstAsset := mustAssetOf(t, s, firstCopy.ID)
			selected := mustAssetOf(t, s, second.ID)
			other := mustAssetOf(t, s, third.ID)
			set := mustCreatePhotoSet(t, s, "Selected")
			mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{selected.ID, other.ID}})
			fourthAsset := mustAssetOf(t, s, fourth.ID)
			anotherSet := mustCreatePhotoSet(t, s, "Other")
			mustChangeMembers(t, s, anotherSet.ID, anotherSet.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{firstAsset.ID, fourthAsset.ID}})
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","filters":{"collapse_duplicates":true}}`)
			value.Filters.SetIDs = []string{set.ID}
			value.Sort.Field, value.Sort.Direction = sort, "asc"
			request := photostore.PhotoBrowseRequest{Query: value, PageSize: 1}
			t.Run("reuse and selections", func(t *testing.T) {
				first := mustBrowse(t, s, request, nil)
				require.EqualValues(t, 2, first.Total)
				searches := 0
				recordPhotoFTSSearches(t, s, &searches)
				if sort == "relevance" {
					request.Query.Sort.Field = "name"
					first = mustBrowse(t, s, request, nil)
					require.Zero(t, searches, "changing sort reuses the collapsed match")
				}
				require.Len(t, first.Items, 1)
				require.Equal(t, selected.ID, first.Items[0].AssetID)
				require.NotNil(t, first.Next)
				searches = 0
				next := mustBrowse(t, s, request, first.Next)
				require.Len(t, next.Items, 1)
				require.Equal(t, other.ID, next.Items[0].AssetID)
				require.Zero(t, searches, "the next page reuses the collapsed match")
				request.PageSize = 2
				request.Facets = []string{"set", "camera"}
				mustBrowse(t, s, request, nil)
				searches = 0
				reopened := mustBrowse(t, s, request, nil)
				require.Zero(t, searches, "reopening Filters reuses its counts")
				zero := 0
				s.PhotoSearchTest.Budget = &zero
				want := mustBrowse(t, s, request, nil)
				require.Equal(t, want, reopened)
				require.EqualValues(t, 3, *facetByDimension(t, querystore.SnapshotProjection{Facets: reopened.Facets}, "set").Total)
				s.PhotoSearchTest.Budget = nil
				request.Query.Filters.SetIDs = []string{anotherSet.ID}
				searches = 0
				picked := mustBrowse(t, s, request, nil)
				require.NotZero(t, searches, "a different selection recomputes the match")
				require.Len(t, picked.Items, 2)
				require.Equal(t, firstAsset.ID, picked.Items[0].AssetID)
				require.Equal(t, fourthAsset.ID, picked.Items[1].AssetID)
				s.PhotoSearchTest.Budget = &zero
				want = mustBrowse(t, s, request, nil)
				require.Equal(t, want, picked)
			})
			if sort == "relevance" {
				t.Run("rank representative", func(t *testing.T) {
					s.PhotoSearchTest.Budget = nil
					s.PhotoSearchMemo = corestore.PhotoSearchMemo{}
					value.Filters.SetIDs = nil
					compiled := mustPhotoCompiled(t, s, value)
					coverage, err := photostore.NormalizeCoverageSelection(photostore.CoverageSelection{})
					require.NoError(t, err)
					revision, idle := s.WriteStamp()
					population, err := querystore.PhotoSearchRankPopulation(ctx, s.DB, compiled, "", coverage, s.PhotoSearchRead(revision, idle), false)
					require.NoError(t, err)
					rows, err := s.DB.QueryContext(ctx, `SELECT node_id FROM (`+population.SQL+`)`, population.Args...)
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
				})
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
				s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
				ctx := t.Context()
				browsePhotoNode(t, s, "harbor-one.jpg", browseHash("race-one"), "image/jpeg")
				query := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
				query.Sort.Field = sort
				request := photostore.PhotoBrowseRequest{Query: query, Facets: []string{"camera", "year"}}
				if sort == "relevance" {
					request.Facets = nil
				}
				page := mustBrowse(t, s, request, nil)
				require.EqualValues(t, 1, page.Total)
				add := func() error {
					_, err := s.CreateFile(ctx, s.RootID(), "harbor-two.jpg", browseHash("race-two"), 20, "image/jpeg")
					return err
				}
				switch order {
				case "before pin":
					s.PhotoSearchTest.BeforeLexicalReadHook = func() { s.PhotoSearchTest.BeforeLexicalReadHook = nil; require.NoError(t, add()) }
					page = mustBrowse(t, s, request, nil)
					require.EqualValues(t, 2, page.Total)
				case "after pin":
					s.PhotoSearchMemo = corestore.PhotoSearchMemo{}
					revision, idle := s.WriteStamp()
					oldRead := s.PhotoSearchRead(revision, idle)
					oldKey, err := photostore.PhotoSearchKey("after-pin-stale")
					require.NoError(t, err)
					s.PhotoSearchTest.AfterLexicalPinHook = func() { s.PhotoSearchTest.AfterLexicalPinHook = nil; require.NoError(t, add()) }
					page = mustBrowse(t, s, request, nil)
					require.EqualValues(t, 1, page.Total)
					oldRead.Remember(oldKey, "stale")
					_, hit := oldRead.Lookup(oldKey)
					require.False(t, hit)
					for _, facet := range page.Facets {
						require.EqualValues(t, 1, *facet.Total)
					}
					page = mustBrowse(t, s, request, nil)
					require.EqualValues(t, 2, page.Total)
				case "commit in flight":
					committed, release := make(chan struct{}), make(chan struct{})
					s.PhotoSearchTest.BeforeCommitHook = func() { close(committed); <-release }
					done := make(chan error, 1)
					go func() { done <- add() }()
					<-committed
					revision, idle := s.WriteStamp()
					inFlightRead := s.PhotoSearchRead(revision, idle)
					var err error
					page, err = s.ListPhotoAssets(ctx, request, nil)
					close(release)
					require.NoError(t, <-done)
					require.Greater(t, s.PhotoSearchRevision.Load(), revision)
					s.PhotoSearchTest.BeforeCommitHook = nil
					require.False(t, idle)
					require.Nil(t, inFlightRead)
					require.NoError(t, err)
					require.EqualValues(t, 1, page.Total)
					page = mustBrowse(t, s, request, nil)
					require.EqualValues(t, 2, page.Total)
				}
				if sort == "relevance" {
					request.Query.Sort.Field = "name"
					request.Facets = []string{"camera", "year"}
					page = mustBrowse(t, s, request, nil)
				}
				for _, facet := range page.Facets {
					require.EqualValues(t, 2, *facet.Total)
				}
			})
		}
	}
}

func TestPhotoSearchMatchTimelineAndEdits(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "password"))
	one := browsePhotoNode(t, s, "harbor-one.jpg", browseHash("timeline-one"), "image/jpeg")
	two := browsePhotoNode(t, s, "harbor-two.jpg", browseHash("timeline-two"), "image/jpeg")
	browsePhotoMetadata(t, s, one, "timeline-one", exifCapture("2024-01-01T12:00:00Z"))
	browsePhotoMetadata(t, s, two, "timeline-two", exifCapture("2023-01-01T12:00:00Z"))
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor"}`)
	request := querystore.SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}}
	zero := 0
	s.PhotoSearchTest.Budget = &zero
	want, err := s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	s.PhotoSearchTest.Budget = nil
	selected := value
	selected.Filters.CaptureAfter, selected.Filters.CaptureBefore = "2024-01-01", "2025-01-01"
	mustBrowse(t, s, photostore.PhotoBrowseRequest{Query: selected, Facets: []string{"year"}}, nil)
	searches := 0
	recordPhotoFTSSearches(t, s, &searches)
	got, err := s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	require.Equal(t, want.Facets, got.Facets)
	require.EqualValues(t, 2, *got.Facets[0].Total)
	require.Zero(t, searches)
	asset := mustAssetOf(t, s, one.ID)
	mustHideAsset(t, s, asset.ID, asset.Revision, true)
	got, err = s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 1, *got.Facets[0].Total)
	require.NotZero(t, searches)
	mustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value}, nil)
	searches = 0
	mustMove(t, s, two.ID, s.RootID(), "coast.jpg", two.Revision)
	got, err = s.MaterializeQuerySnapshot(ctx, request)
	require.NoError(t, err)
	require.Zero(t, *got.Facets[0].Total)
	require.NotZero(t, searches)
}

func TestPhotoSearchMatchSelectedFilters(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
	ctx := t.Context()
	var assets []string
	for i, camera := range []string{"Camera A", "Camera B"} {
		node := browsePhotoNode(t, s, "harbor-"+camera+".jpg", browseHash("filters-"+camera), "image/jpeg")
		year := []string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z"}[i]
		browsePhotoMetadata(t, s, node, camera, photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(camera)), exifCapture(year))
		asset := mustAssetOf(t, s, node.ID)
		assets = append(assets, asset.ID)
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(i + 3)}}})
	}
	set := mustCreatePhotoSet(t, s, "Selection")
	mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: assets[:1]})
	zero := 0
	searches := 0
	recordPhotoFTSSearches(t, s, &searches)
	for _, filters := range []string{`{"cameras":["Camera A"]}`, `{"capture_after":"2024-01-01","capture_before":"2025-01-01"}`, `{"rating_min":3,"rating_max":3}`, `{"set_ids":["` + set.ID + `"]}`} {
		for _, sort := range []string{"name", "relevance", "capture_time"} {
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","filters":`+filters+`,"sort":{"field":"`+sort+`","direction":"desc"}}`)
			request := photostore.PhotoBrowseRequest{Query: value, Facets: []string{"camera", "year", "rating", "set"}}
			timelineRequest := querystore.SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}}
			s.PhotoSearchTest.Budget = &zero
			want := mustBrowse(t, s, request, nil)
			wantTimeline, err := s.MaterializeQuerySnapshot(ctx, timelineRequest)
			require.NoError(t, err)
			s.PhotoSearchTest.Budget = nil
			s.PhotoSearchMemo = corestore.PhotoSearchMemo{}
			mustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value}, nil)
			searches = 0
			got := mustBrowse(t, s, request, nil)
			gotTimeline, err := s.MaterializeQuerySnapshot(ctx, timelineRequest)
			require.NoError(t, err)
			require.Equal(t, want, got, filters, sort)
			require.Equal(t, wantTimeline.Facets, gotTimeline.Facets, filters, sort)
			require.EqualValues(t, 1, got.Total)
			require.Zero(t, searches, filters, sort)
		}
	}
}

func TestPhotoSearchMatchEvictsLeastRecentlyUsed(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
	budget := 2 * (6 + photostore.PhotoSearchEntryOverhead)
	s.PhotoSearchTest.Budget = &budget
	revision, idle := s.WriteStamp()
	read := s.PhotoSearchRead(revision, idle)
	queries := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.HasPrefix(statement, "SELECT json_array(") {
			queries++
		}
	})
	load := func(n int) string {
		value, err := read.List(t.Context(), s.DB, "SELECT json_array(?)", []any{n})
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
	t.Run("old revisions", func(t *testing.T) {
		s.PhotoSearchMemo = corestore.PhotoSearchMemo{}
		s.PhotoSearchTest.Budget = nil
		revision, idle := s.WriteStamp()
		old := s.PhotoSearchRead(revision, idle)
		oldKey, err := photostore.PhotoSearchKey("old")
		require.NoError(t, err)
		old.Remember(oldKey, "old")
		browsePhotoNode(t, s, "new.jpg", browseHash("revision-change"), "image/jpeg")
		revision, idle = s.WriteStamp()
		current := s.PhotoSearchRead(revision, idle)
		newKey, err := photostore.PhotoSearchKey("new")
		require.NoError(t, err)
		current.Remember(newKey, "new")
		s.PhotoSearchMemo.Mu.Lock()
		defer s.PhotoSearchMemo.Mu.Unlock()
		_, exists := s.PhotoSearchMemo.Entries[oldKey]
		require.False(t, exists)
		require.Len(t, s.PhotoSearchMemo.Entries, 1)
	})
}

func evictPhotoSearchMemoEntry(s *Store, matches func([32]byte, photostore.PhotoSearchMemoEntry) bool) bool {
	memo := &s.PhotoSearchMemo
	memo.Mu.Lock()
	defer memo.Mu.Unlock()
	for key, item := range memo.Entries {
		entry := photostore.PhotoSearchEntry(item)
		if matches(key, entry) {
			delete(memo.Entries, key)
			memo.Bytes -= len(entry.Value) + photostore.PhotoSearchEntryOverhead
			memo.Lru.Remove(item)
			return true
		}
	}
	return false
}

func TestPhotoSearchFacetMemoRegroupsAndEvicts(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}

	for i, camera := range []string{"Camera A", "Camera B"} {
		node := browsePhotoNode(t, s, "harbor-"+camera+".jpg", browseHash("facet-memo-"+camera), "image/jpeg")
		browsePhotoMetadata(t, s, node, "facet-memo-"+camera, photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(camera)), photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens")), exifCapture([]string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z"}[i]))
	}
	groups := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "SELECT 'metadata'") {
			groups++
		}
	})
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := photostore.PhotoBrowseRequest{Query: value, Facets: []string{"camera", "lens", "year"}}
	first := mustBrowse(t, s, request, nil)
	require.Equal(t, 1, groups)
	groups = 0
	again := mustBrowse(t, s, request, nil)
	require.Equal(t, first, again)
	require.Zero(t, groups)
	selected := request
	selected.Query.Filters.Cameras = []string{"Camera A"}
	picked := mustBrowse(t, s, selected, nil)
	require.Equal(t, 1, groups, "the camera observation survives regrouping")
	require.EqualValues(t, 1, picked.Total)
	require.True(t, picked.Facets[0].Values[0].Selected)
	zero := 0
	s.PhotoSearchTest.Budget = &zero
	want := mustBrowse(t, s, selected, nil)
	s.PhotoSearchTest.Budget = nil
	require.Equal(t, want, picked)

	year := request
	year.Query.Filters.CaptureAfter, year.Query.Filters.CaptureBefore = "2024-01-01", "2025-01-01"
	groups = 0
	yearPage := mustBrowse(t, s, year, nil)
	require.Equal(t, 1, groups, "the year observation survives regrouping")
	s.PhotoSearchTest.Budget = &zero
	yearWant := mustBrowse(t, s, year, nil)
	s.PhotoSearchTest.Budget = nil
	require.Equal(t, yearWant, yearPage)

	drop := func(dimension string) bool {
		return evictPhotoSearchMemoEntry(s, func(_ [32]byte, entry photostore.PhotoSearchMemoEntry) bool {
			var value photostore.PhotoFacetMemoValue
			return json.Unmarshal([]byte(entry.Value), &value) == nil && value.Dimension == dimension && value.Total == 2
		})
	}
	groups = 0
	again = mustBrowse(t, s, request, nil)
	require.Equal(t, first, again)
	require.Zero(t, groups, "per-dimension observations reconstruct the group")
	require.True(t, drop("lens"))
	groups = 0
	again = mustBrowse(t, s, request, nil)
	require.Equal(t, first, again)
	require.Equal(t, 1, groups, "a missing dimension rebuilds the group")
}

func TestPhotoSearchRelevanceWithoutPositiveText(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
	ctx := t.Context()
	node := browsePhotoNode(t, s, "harbor.jpg", browseHash("negative-harbor"), "image/jpeg")
	browsePhotoMetadata(t, s, node, "negative-harbor", photoMetadataField("image.exif.iso", "image.exif", "ISO", photoInteger(100)))
	coast := browsePhotoNode(t, s, "coast.jpg", browseHash("negative-coast"), "image/jpeg")
	harborAsset := mustAssetOf(t, s, node.ID)
	coastAsset := mustAssetOf(t, s, coast.ID)
	zero := 0
	searches, candidateQueries, rankQueries := 0, 0, 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			searches++
		}
		if strings.Contains(statement, "ranked AS MATERIALIZED") {
			rankQueries++
			if strings.Contains(statement, "SELECT rowid node_id,5 tier,-bm25(nodes_fts)") {
				candidateQueries++
			}
		}
	})
	for _, tc := range []struct {
		text, expected string
		checkSearches  bool
	}{{"NOT name:harbor", coastAsset.ID, true}, {"iso:100", harborAsset.ID, false}} {
		value := snapshotTestQuery(t, `{"syntax":"advanced","text":"`+tc.text+`","sort":{"field":"relevance","direction":"desc"}}`)
		request := photostore.PhotoBrowseRequest{Query: value}
		s.PhotoSearchTest.Budget = &zero
		want, err := s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err, tc.text)
		s.PhotoSearchTest.Budget = nil
		got, err := s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err, tc.text)
		require.Equal(t, want, got, tc.text)
		require.Len(t, got.Items, 1, tc.text)
		require.Equal(t, tc.expected, got.Items[0].AssetID, tc.text)
		searches = 0
		again, err := s.ListPhotoAssets(ctx, request, nil)
		require.NoError(t, err, tc.text)
		require.Equal(t, want, again, tc.text)
		if tc.checkSearches {
			require.Zero(t, searches, tc.text)
		}
	}
	require.NotZero(t, rankQueries)
	require.Zero(t, candidateQueries)
}

func TestPhotoSearchFacetMemoGroupBudget(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
	ctx := t.Context()
	var ids []string
	for i := range 3 {
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%02d.jpg", i), browseHash(fmt.Sprint("memo-budget", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, fmt.Sprint("memo-budget", i), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(strings.Repeat("C", 100))), photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString(strings.Repeat("L", 100))), exifCapture("2024-01-01T12:00:00Z"))
		asset := mustAssetOf(t, s, node.ID)
		ids = append(ids, asset.ID)
	}
	for _, name := range []string{"one", "two"} {
		set := mustCreatePhotoSet(t, s, name)
		mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: ids})
	}
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor"}`)
	compiled := mustPhotoCompiled(t, s, value)
	revision, idle := s.WriteStamp()
	read := s.PhotoSearchRead(revision, idle)
	_, key, _, err := querystore.LookupPhotoSearchMatch(ctx, s.DB, value, false, "", photostore.CoverageSelection{}, read)
	require.NoError(t, err)
	listed, err := querystore.ListPhotoSearchMatch(ctx, s.DB, value, false, "", photostore.CoverageSelection{}, read)
	require.NoError(t, err)
	options := querystore.DefaultSnapshotMaterializeOptions()
	options.SearchRead, options.SearchKey, options.SearchMatch, options.SearchFilters = read, key, &listed, value.Filters
	options.MaxSerializedBytes = 500
	for _, dimension := range []string{"camera", "lens", "year"} {
		facets, err := querystore.MaterializePhotoFacets(ctx, s.DB, compiled, "", photostore.CoverageSelection{}, []string{dimension}, options, new(int64))
		require.NoError(t, err)
		require.True(t, facets[0].Available, dimension)
	}
	combined, err := querystore.MaterializePhotoFacets(ctx, s.DB, compiled, "", photostore.CoverageSelection{}, []string{"camera", "lens", "year"}, options, new(int64))
	require.NoError(t, err)
	uncached := options
	uncached.SearchRead = nil
	want, err := querystore.MaterializePhotoFacets(ctx, s.DB, compiled, "", photostore.CoverageSelection{}, []string{"camera", "lens", "year"}, uncached, new(int64))
	require.NoError(t, err)
	require.Equal(t, want, combined)
	for _, facet := range combined {
		require.Equal(t, "byte_budget_exceeded", facet.Reason)
	}
	t.Run("member limit", func(t *testing.T) {
		s.PhotoSearchMemo = corestore.PhotoSearchMemo{}
		options := querystore.DefaultSnapshotMaterializeOptions()
		options.SearchRead, options.SearchKey, options.SearchMatch, options.SearchFilters = read, key, &listed, value.Filters
		options.FacetMemberLimit = 5
		for _, dimension := range []string{"camera", "year"} {
			facets, err := querystore.MaterializePhotoFacets(ctx, s.DB, compiled, "", photostore.CoverageSelection{}, []string{dimension}, options, new(int64))
			require.NoError(t, err)
			require.True(t, facets[0].Available)
		}
		got, err := querystore.MaterializePhotoFacets(ctx, s.DB, compiled, "", photostore.CoverageSelection{}, []string{"camera", "set"}, options, new(int64))
		require.NoError(t, err)
		_, hit, err := querystore.PhotoFacetMemoLoad(ctx, s.DB, compiled, photostore.CoverageSelection{}, []string{"set"}, options)
		require.NoError(t, err)
		require.False(t, hit, "an over-budget group is not cached")
		options.SearchRead = nil
		want, err := querystore.MaterializePhotoFacets(ctx, s.DB, compiled, "", photostore.CoverageSelection{}, []string{"camera", "set"}, options, new(int64))
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.True(t, got[0].Available)
		require.Equal(t, "member_budget_exceeded", got[1].Reason)
	})
}

func TestPhotoSearchFacetMemoRestoresEvictedMatch(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
	ctx := t.Context()
	browsePhotoNode(t, s, "harbor.jpg", browseHash("evict-asset"), "image/jpeg")
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := photostore.PhotoBrowseRequest{Query: value, Facets: []string{"camera", "lens"}}
	searches := 0
	recordPhotoFTSSearches(t, s, &searches)
	mustBrowse(t, s, request, nil)
	_, _, key, err := querystore.PhotoSearchMatchStatement(ctx, s.DB, querystore.PhotoSearchUnpicked(value), false, "", photostore.CoverageSelection{})
	require.NoError(t, err)
	require.True(t, evictPhotoSearchMemoEntry(s, func(candidate [32]byte, _ photostore.PhotoSearchMemoEntry) bool { return candidate == key }))
	searches = 0
	mustBrowse(t, s, request, nil)
	require.Equal(t, 1, searches)
	request.Facets = nil
	mustBrowse(t, s, request, nil)
	require.Equal(t, 1, searches, "the counts request restored the list")
}

func TestPhotoSearchFacetMemoKeepsSelectedBeyondTopValues(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}

	for i := range 55 {
		name := fmt.Sprintf("Camera %02d", i)
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%02d.jpg", i), browseHash(fmt.Sprint("memo-top", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, fmt.Sprint("memo-top", i), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(name)))
	}
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"name","direction":"asc"}}`)
	request := photostore.PhotoBrowseRequest{Query: value, Facets: []string{"camera"}}
	mustBrowse(t, s, request, nil)
	request.Query.Filters.Cameras = []string{"Camera 54"}
	groups := 0
	recordPhotoStatements(t, s, func(statement string) {
		if strings.Contains(statement, "SELECT 'metadata'") {
			groups++
		}
	})
	got := mustBrowse(t, s, request, nil)
	require.Zero(t, groups)
	zero := 0
	s.PhotoSearchTest.Budget = &zero
	want := mustBrowse(t, s, request, nil)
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
	for _, tc := range []struct {
		name     string
		selected bool
	}{{"first page fill", false}, {"filtered population", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}

			short := browsePhotoNode(t, s, "harbor.jpg", browseHash("score-list-harbor"), "image/jpeg")
			long := browsePhotoNode(t, s, "longer-harbor-name.jpg", browseHash("score-list-long"), "image/jpeg")
			browsePhotoMetadata(t, s, short, "score-short", exifCapture("2023-01-01T12:00:00Z"))
			browsePhotoMetadata(t, s, long, "score-long", exifCapture("2024-01-01T12:00:00Z"))
			value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"relevance","direction":"desc"}}`)
			if tc.selected {
				value.Filters.RatingMin = new(int64(0))
			}
			request := photostore.PhotoBrowseRequest{Query: value}
			want := uncachedPhotoSearchPage(t, s, request)
			require.Len(t, want.Items, 2)
			require.Equal(t, short.ID, want.Items[0].NodeID)
			lists := 0
			recordPhotoFTSSearches(t, s, &lists)
			got := mustBrowse(t, s, request, nil)
			require.Equal(t, want, got)
			require.Equal(t, 1, lists)
			got = mustBrowse(t, s, request, nil)
			require.Equal(t, want, got)
			require.Equal(t, 1, lists)
		})
	}
}
