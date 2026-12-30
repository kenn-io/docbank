package querystore_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestScopedSearchPlansStartFromMatches(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	scope := storetest.MustDir(t, s, s.RootID(), "scope")
	file := storetest.MustFile(t, s, scope.ID, "mercury.txt", storetest.FakeHash("b2"), 4, "text/plain")
	for i := range 8 {
		storetest.MustFile(t, s, s.RootID(), "copy-"+strconv.Itoa(i)+".txt", file.BlobHash, 4, "text/plain")
	}
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: file.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "mercury"}))
	for _, published := range []bool{false, true} {
		if published {
			_, err := s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
		}
		var generationID string
		require.NoError(t, s.WithLexicalGenerationRead(ctx, func(_ corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error {
			generationID = generation.ID
			return nil
		}))
		for _, explained := range []bool{false, true} {
			plans := scopedSearchQueryPlans(t, s, scope.ID, generationID, explained)
			for i, detail := range plans {
				assert.NotRegexp(t, `(?m)^SCAN n(?: |$)`, detail, "published=%v explained=%v query=%d", published, explained, i)
				assert.NotContains(t, detail, "nodes_parent")
				assert.Contains(t, detail, "nodes_live_children")
				if i == 1 && published {
					assert.Contains(t, detail, "rendition_attachments_build")
				}
			}
		}
	}
}

func TestScopedSearchResultsFollowTopology(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	scope := storetest.MustDir(t, s, s.RootID(), "scope")
	nested := storetest.MustDir(t, s, scope.ID, "nested")
	storetest.MustFile(t, s, scope.ID, "mercury.txt", storetest.FakeHash("a1"), 4, "text/plain")
	for i, parent := range []int64{nested.ID, nested.ID, s.RootID()} {
		storetest.MustFile(t, s, parent, "copy-"+strconv.Itoa(i)+".txt", storetest.FakeHash("b2"), 4, "text/plain")
	}
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: storetest.FakeHash("b2"), Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "mercury"}))
	for _, published := range []bool{false, true} {
		if published {
			_, err := s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
		}
		for _, state := range []string{"live", "trash", "restore", "restored-root"} {
			var err error
			switch state {
			case "trash":
				_, _, err = s.Trash(ctx, nested.ID, corestore.UnconditionalRev)
			case "restore":
				_, _, err = s.Restore(ctx, nested.ID, corestore.UnconditionalRev)
			case "restored-root":
				storetest.MustTrash(t, s, scope.ID, corestore.UnconditionalRev)
				_, _, err = s.Restore(ctx, scope.ID, corestore.UnconditionalRev)
			}
			require.NoError(t, err)
			all, _, err := s.SearchPage(ctx, "mercury", 50)
			require.NoError(t, err)
			var want []querystore.SearchHit
			for _, hit := range all {
				if strings.HasPrefix(hit.Path, "/scope/") {
					want = append(want, hit)
				}
			}
			opts := querystore.SearchOptions{UnderNodeID: scope.ID}
			hits, more, err := s.SearchPageWithOptions(ctx, "mercury", 50, opts)
			require.NoError(t, err)
			assert.False(t, more)
			assert.Equal(t, want, hits, "published=%v state=%s", published, state)
			explained, more, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", 50, opts, false)
			require.NoError(t, err)
			assert.False(t, more)
			require.Len(t, explained, len(want))
			for i, hit := range explained {
				assert.Equal(t, want[i].Node.ID, hit.Node.ID)
				assert.Equal(t, want[i].Match, hit.Match)
			}
		}
	}
}

func TestRenditionAttachmentBuildIndexAddedOnReopen(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustExec(t, s.DB, `DROP INDEX rendition_attachments_build`)
	require.NoError(t, s.Close())
	reopened, err := store.Open(t.Context(), s.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	detail := storetest.ExplainQueryPlan(t, reopened, `SELECT attachment_id FROM rendition_attachments WHERE build_id=?`, storetest.CatalogBuildID)
	assert.Contains(t, detail, "rendition_attachments_build")
}

func TestPublishedSearchExcludesUnprocessedCopies(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	file := storetest.MustFile(t, s, s.RootID(), "inside.txt", storetest.FakeHash("b2"), 4, "text/plain")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: file.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "mercury"}))
	_, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	// Copies imported after publication have no rendition attachment.
	for i := range 8 {
		storetest.MustFile(t, s, s.RootID(), "copy-"+strconv.Itoa(i)+".txt", file.BlobHash, 4, "text/plain")
	}
	hits, more, err := s.SearchPage(ctx, "mercury", 50)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, hits, 1)
	assert.Equal(t, file.ID, hits[0].Node.ID)
	explained, more, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", 50, querystore.SearchOptions{}, false)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, explained, 1)
	assert.Equal(t, file.ID, explained[0].Node.ID)
}

func TestFencedLexicalSearchPlansAvoidAttachmentFenceLoop(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	var versionIDs []string
	for i := range 6 {
		name := "doc-" + strconv.Itoa(i) + ".txt"
		if i == 0 {
			name = "mercury-0.txt"
		}
		file := storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash("f"+strconv.Itoa(i)), 16, "text/plain")
		require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
			BlobHash: file.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "mercury common",
		}))
		versionIDs = append(versionIDs, file.CurrentVersionID)
	}
	fence := versionIDs[:3]
	encodedFence, err := json.Marshal(fence)
	require.NoError(t, err)

	for _, published := range []bool{false, true} {
		if published {
			_, err = s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
		}
		var generationID string
		require.NoError(t, s.WithLexicalGenerationRead(ctx, func(_ corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error {
			generationID = generation.ID
			return nil
		}))
		for _, analyzed := range []bool{false, true} {
			if analyzed {
				storetest.MustExec(t, s.DB, `ANALYZE`)
			}
			for _, explained := range []bool{false, true} {
				var queries []string
				func() {
					readDB := s.DB
					release := make(chan struct{})
					close(release)
					s.DB = sql.OpenDB(storetest.PhotoSearchBeginConnector{Db: readDB, Start: func() {}, Release: release, Query: func(_ context.Context, query string) {
						if strings.Contains(query, "WITH name_matches AS") || strings.Contains(query, "content_fts MATCH") || strings.Contains(query, "rendition_lexical_fts MATCH") {
							queries = append(queries, query)
						}
					}})
					defer func() {
						require.NoError(t, s.DB.Close())
						s.DB = readDB
					}()
					opts := querystore.SearchOptions{ContentVersionIDs: fence}
					if explained {
						_, _, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", 50, opts, true)
						require.NoError(t, err)
					} else {
						_, _, err := s.SearchPageWithOptions(ctx, "mercury", 50, opts)
						require.NoError(t, err)
					}
				}()
				require.Len(t, queries, 2, "published=%v analyzed=%v explained=%v", published, analyzed, explained)
				for i, query := range queries {
					var args []any
					if i == 0 {
						names, err := querystore.NameSearchCandidates(querystore.FTSQuery("mercury"))
						require.NoError(t, err)
						args = append(args, names.Args...)
						args = append(args, string(encodedFence), 51)
					} else {
						args = []any{querystore.FTSQuery("mercury")}
						if generationID != "" {
							args = append(args, generationID)
						}
						args = append(args, string(encodedFence))
						if !explained {
							args = append(args, 51)
						}
					}
					detail := storetest.ExplainQueryPlan(t, s, query, args...)
					assert.NotRegexp(t, `(?m)^SCAN n(?: |$)`, detail, "published=%v analyzed=%v explained=%v query=%d", published, analyzed, explained, i)
					assert.NotContains(t, detail, "rendition_attachments_build (build_id=? AND content_version_id=?)",
						"published=%v analyzed=%v explained=%v query=%d\n%s", published, analyzed, explained, i, detail)
					assert.Contains(t, detail, "CREATE BLOOM FILTER",
						"published=%v analyzed=%v explained=%v query=%d\n%s", published, analyzed, explained, i, detail)
					if i == 1 && published {
						assert.Contains(t, detail, "rendition_attachments_build (build_id=?)",
							"published=%v analyzed=%v explained=%v query=%d\n%s", published, analyzed, explained, i, detail)
					}
				}
			}
		}
	}
}

func TestFencedLexicalSearchReturnsOnlyFencedMatches(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	scope := storetest.MustDir(t, s, s.RootID(), "mercury-dir")
	tag := storetest.MustTag(t, s, "important")

	sharedHash := storetest.FakeHash("c1")
	fencedShared := storetest.MustFile(t, s, scope.ID, "shared-in.txt", sharedHash, 8, "text/plain")
	storetest.MustFile(t, s, scope.ID, "shared-out.txt", sharedHash, 8, "text/plain")
	fencedName := storetest.MustFile(t, s, s.RootID(), "mercury-name.txt", storetest.FakeHash("c2"), 8, "text/plain")
	trashed := storetest.MustFile(t, s, scope.ID, "trashed.txt", storetest.FakeHash("c3"), 8, "text/plain")
	replaced := storetest.MustFile(t, s, scope.ID, "replaced.txt", storetest.FakeHash("c4"), 8, "text/plain")
	oldReplacedVersion := replaced.CurrentVersionID
	storetest.MustReplace(t, s, replaced.ID, corestore.UnconditionalRev, storetest.FakeHash("c5"), 8, "text/plain")
	storetest.MustTrash(t, s, trashed.ID, corestore.UnconditionalRev)
	storetest.MustAssignTag(t, s, tag.ID, fencedShared.ID, corestore.UnconditionalRev)

	for _, hash := range []string{sharedHash, storetest.FakeHash("c2"), storetest.FakeHash("c3"), storetest.FakeHash("c4"), storetest.FakeHash("c5")} {
		require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
			BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "mercury",
		}))
	}

	fence := []string{
		fencedShared.CurrentVersionID,
		fencedName.CurrentVersionID,
		trashed.CurrentVersionID,
		oldReplacedVersion,
		"11111111-1111-4111-8111-000000000099",
	}

	for _, published := range []bool{false, true} {
		if published {
			_, err := s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
		}
		opts := querystore.SearchOptions{ContentVersionIDs: fence}
		hits, more, err := s.SearchPageWithOptions(ctx, "mercury", 50, opts)
		require.NoError(t, err)
		assert.False(t, more)
		require.Len(t, hits, 2, "published=%v", published)
		assert.ElementsMatch(t, []int64{fencedName.ID, fencedShared.ID}, []int64{hits[0].Node.ID, hits[1].Node.ID})

		explained, more, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", 50, opts, true)
		require.NoError(t, err)
		assert.False(t, more)
		require.Len(t, explained, 2, "published=%v", published)
		assert.ElementsMatch(t, []int64{fencedName.ID, fencedShared.ID}, []int64{explained[0].Node.ID, explained[1].Node.ID})

		narrow := querystore.SearchOptions{ContentVersionIDs: fence, UnderNodeID: scope.ID, TagID: tag.ID}
		explainedNarrow, more, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", 50, narrow, true)
		require.NoError(t, err)
		assert.False(t, more)
		require.Len(t, explainedNarrow, 1, "published=%v", published)
		assert.Equal(t, fencedShared.ID, explainedNarrow[0].Node.ID)
	}
}

func scopedSearchQueryPlans(t *testing.T, s *store.Store, scopeID int64, generationID string, explained bool) []string {
	t.Helper()
	var queries []string
	func() {
		readDB := s.DB
		release := make(chan struct{})
		close(release)
		s.DB = sql.OpenDB(storetest.PhotoSearchBeginConnector{Db: readDB, Start: func() {}, Release: release, Query: func(_ context.Context, query string) {
			if strings.Contains(query, "WITH name_matches AS") || strings.Contains(query, "content_fts MATCH") || strings.Contains(query, "rendition_lexical_fts MATCH") {
				queries = append(queries, query)
			}
		}})
		defer func() {
			require.NoError(t, s.DB.Close())
			s.DB = readDB
		}()
		opts := querystore.SearchOptions{UnderNodeID: scopeID}
		if explained {
			_, _, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", 50, opts, false)
			require.NoError(t, err)
		} else {
			_, _, err := s.SearchPageWithOptions(t.Context(), "mercury", 50, opts)
			require.NoError(t, err)
		}
	}()
	require.Len(t, queries, 2)
	plans := make([]string, len(queries))
	for i, query := range queries {
		args := []any{querystore.FTSQuery("mercury")}
		if i == 0 {
			names, err := querystore.NameSearchCandidates(querystore.FTSQuery("mercury"))
			require.NoError(t, err)
			args = names.Args
		} else if generationID != "" {
			args = append(args, generationID)
		}
		if scopeID != 0 {
			args = append(args, scopeID)
		}
		if i == 0 || !explained {
			args = append(args, 51)
		}
		plans[i] = storetest.ExplainQueryPlan(t, s, query, args...)
	}
	return plans
}
