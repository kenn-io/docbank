package retrieval

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestRerankingOnlyRevalidatesCurrentCandidates(t *testing.T) {
	for _, change := range []string{"filename only", "unchanged", "ancestor moved", "moved outside scope", "trashed", "content changed"} {
		t.Run(change, func(t *testing.T) {
			catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "search.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, catalog.Close()) })
			ancestor, err := catalog.Mkdir(t.Context(), catalog.RootID(), "before")
			require.NoError(t, err)
			file, err := catalog.CreateFile(t.Context(), ancestor.ID, "needle.txt", strings.Repeat("a", 64), 1, "text/plain")
			require.NoError(t, err)
			if change != "filename only" {
				storetest.SeedCachedPlainText(t, catalog, file.BlobHash, "indexed passage")
			}
			backend := &changingSearchBackend{Store: catalog, afterSearch: func() {
				switch change {
				case "ancestor moved":
					ancestor, err = catalog.NodeByID(t.Context(), ancestor.ID)
					require.NoError(t, err)
					_, _, err = catalog.Move(t.Context(), ancestor.ID, catalog.RootID(), "after", ancestor.Revision)
				case "moved outside scope":
					_, _, err = catalog.Move(t.Context(), file.ID, catalog.RootID(), file.Name, file.Revision)
				case "trashed":
					_, _, err = catalog.Trash(t.Context(), file.ID, file.Revision)
				case "content changed":
					_, _, err = catalog.ReplaceContent(t.Context(), file.ID, file.Revision, strings.Repeat("b", 64), 2, "text/plain")
				}
				require.NoError(t, err)
			}}
			provider := &stageReranker{}
			searcher := mustSearcher(t, SearcherConfig{Backend: backend, Owner: "search-test", LeaseDuration: time.Minute,
				Reranking: RerankingConfig{Enabled: true, Profile: RerankingProfile{ID: "reranking", MaxCandidates: 10},
					Provider: provider, Authorizer: &stageAuthorizer{}, Deadline: time.Second, FailurePolicy: ProviderFailureFailClosed}})
			text := "indexed"
			if change == "filename only" {
				text = "needle"
			}
			report := mustSearch(t, searcher, Query{Text: text, Mode: ModeLexical,
				Scope: querystore.SearchOptions{UnderNodeID: ancestor.ID}})
			switch change {
			case "filename only":
				require.Len(t, report.Results, 1)
				require.Zero(t, provider.calls)
			case "unchanged", "ancestor moved":
				require.Len(t, report.Results, 1)
				require.Len(t, provider.candidates, 1)
				require.Equal(t, file.ID, provider.candidates[0].Document.NodeID)
				require.Contains(t, provider.candidates[0].Excerpt, "passage")
				wantPath := "/before/needle.txt"
				if change == "ancestor moved" {
					wantPath = "/after/needle.txt"
				}
				assert.Equal(t, wantPath, report.Results[0].Path)
			default:
				assert.Empty(t, provider.candidates)
				assert.Empty(t, report.Results)
				assert.True(t, report.Truncated)
			}
		})
	}
}

type changingSearchBackend struct {
	*store.Store

	afterSearch func()
}

func (backend *changingSearchBackend) SearchExplainedLexicalCandidates(ctx context.Context, query string, limit int,
	options querystore.SearchOptions, contentFirst bool,
) ([]querystore.ExplainedLexicalCandidate, bool, error) {
	candidates, truncated, err := backend.Store.SearchExplainedLexicalCandidates(ctx, query, limit, options, contentFirst)
	if err == nil {
		backend.afterSearch()
	}
	return candidates, truncated, err
}

func TestExpandedSearchRefreshesPathsAfterAncestorMove(t *testing.T) {
	catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "search.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	ancestor, err := catalog.Mkdir(t.Context(), catalog.RootID(), "before")
	require.NoError(t, err)
	file, err := catalog.CreateFile(t.Context(), ancestor.ID, "needle.txt", strings.Repeat("a", 64), 1, "text/plain")
	require.NoError(t, err)
	searcher := mustSearcher(t, SearcherConfig{Backend: catalog, Owner: "search-test", LeaseDuration: time.Minute})
	query := Query{Text: "needle", Mode: ModeLexical, Limit: 10}
	report := mustSearch(t, searcher, query)
	require.Len(t, report.Results, 1)
	assert.Equal(t, "/before/needle.txt", report.Results[0].Path)

	ancestor, err = catalog.NodeByID(t.Context(), ancestor.ID)
	require.NoError(t, err)
	_, _, err = catalog.Move(t.Context(), ancestor.ID, catalog.RootID(), "after", ancestor.Revision)
	require.NoError(t, err)
	current, err := catalog.NodeByID(t.Context(), file.ID)
	require.NoError(t, err)
	require.Equal(t, file.Revision, current.Revision)

	revalidated, err := searcher.revalidateReport(t.Context(), query, report)
	require.NoError(t, err)
	require.Len(t, revalidated.Results, 1)
	assert.Equal(t, "/after/needle.txt", revalidated.Results[0].Path)
}

func TestExpansionValidatesScopeBeforeAuthorizationAndProvider(t *testing.T) {
	catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "search.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	file, err := catalog.CreateFile(t.Context(), catalog.RootID(), "needle.txt", strings.Repeat("a", 64), 1, "text/plain")
	require.NoError(t, err)
	for _, scope := range []querystore.SearchOptions{
		{TagID: "missing-tag"},
		{MIMEType: "text/*"},
		{MIMEType: "text/plain; charset=utf-8"},
		{UnderNodeID: -1},
		{UnderNodeID: file.ID},
		{UnderNodeID: 99999},
		{ModifiedSince: "yesterday"},
	} {
		authorizer := &stageAuthorizer{}
		provider := &stageExpander{}
		searcher := mustSearcher(t, SearcherConfig{Backend: catalog, Owner: "search-test", LeaseDuration: time.Minute,
			Expansion: ExpansionConfig{Enabled: true, Profile: ExpansionProfile{ID: "expansion", MaxVariants: 1},
				Provider: provider, Authorizer: authorizer, Deadline: time.Second, FailurePolicy: ProviderFailureFailClosed}})

		_, err = searcher.Search(t.Context(), Query{Text: "needle", Mode: ModeLexical, Scope: scope})
		require.Error(t, err)
		assert.Empty(t, authorizer.operations, "invalid scope: %+v", scope)
		assert.Zero(t, provider.calls, "invalid scope: %+v", scope)
	}

	authorizer := &stageAuthorizer{}
	provider := &stageExpander{}
	searcher := mustSearcher(t, SearcherConfig{Backend: catalog, Owner: "search-test", LeaseDuration: time.Minute,
		Expansion: ExpansionConfig{Enabled: true, Profile: ExpansionProfile{ID: "expansion", MaxVariants: 1},
			Provider: provider, Authorizer: authorizer, Deadline: time.Second, FailurePolicy: ProviderFailureFailClosed}})
	report := mustSearch(t, searcher, Query{Text: "needle", Mode: ModeLexical,
		Scope: querystore.SearchOptions{MIMEType: "Text/Plain", UnderNodeID: catalog.RootID(),
			ModifiedSince: "2026-01-01T01:00:00+01:00"}})
	require.Len(t, report.Results, 1)
	assert.Equal(t, 1, provider.calls)
	require.Len(t, authorizer.operations, 1)
	assert.Equal(t, querystore.SearchOptions{MIMEType: "text/plain", UnderNodeID: catalog.RootID(),
		ModifiedSince: "2026-01-01T00:00:00.000000000Z"}, authorizer.operations[0].Scope)
}

func TestSearchContentFirstModes(t *testing.T) {
	catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "search.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	name, err := catalog.CreateFile(t.Context(), catalog.RootID(), "mercury-name.txt", strings.Repeat("a", 64), 1, "text/plain")
	require.NoError(t, err)
	content, err := catalog.CreateFile(t.Context(), catalog.RootID(), "notes.txt", strings.Repeat("b", 64), 1, "text/plain")
	require.NoError(t, err)
	require.NoError(t, catalog.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: content.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "mercury retained evidence"}))
	for _, mode := range []Mode{ModeAuto, ModeLexical, ModeHybrid, ModeSemantic} {
		t.Run(string(mode), func(t *testing.T) {
			_, stub, provider, descriptor := retrievalSearcherFixture(t, true, 2)
			stub.vaultID = catalog.VaultID()
			stub.semantic[0].VaultID = catalog.VaultID()
			stub.semantic[0].NodeID = content.ID
			stub.semantic[0].NodeRevision = content.Revision
			stub.semantic[0].ContentVersionID = content.CurrentVersionID
			stub.semantic[0].Path = "/notes.txt"
			backend := &contentFirstSearchBackend{retrievalBackendStub: stub, catalog: catalog}
			searcher := mustSearcher(t, SearcherConfig{Backend: backend, Encoders: &retrievalResolver{provider: provider}, Owner: "content-first-test", LeaseDuration: time.Minute})
			query := Query{Text: "mercury", Mode: mode, Limit: 2, Scope: querystore.SearchOptions{ContentVersionIDs: []string{name.CurrentVersionID, content.CurrentVersionID}}, ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required", Authorization: retrievalAuthorization(descriptor)}
			control := mustSearch(t, searcher, query)
			calls := provider.calls
			query.ContentFirst = true
			report := mustSearch(t, searcher, query)
			if mode == ModeSemantic {
				require.Equal(t, control.Results, report.Results)
				require.Equal(t, calls+1, provider.calls)
			} else {
				require.Len(t, report.Results, 2)
				require.Equal(t, content.ID, report.Results[0].Document.NodeID)
				require.Equal(t, "rendition_segment", report.Results[0].Evidence[0].Kind)
				require.Equal(t, 1, report.Results[0].LexicalRank)
				if mode == ModeHybrid {
					require.Equal(t, 2, control.Results[0].LexicalRank)
					require.Equal(t, 1, report.Results[0].SemanticRank)
					require.InDelta(t, 2.0/61.0, report.Results[0].Score, 1e-12)
					require.Equal(t, calls+1, provider.calls)
				} else {
					require.Equal(t, name.ID, control.Results[0].Document.NodeID)
					require.Zero(t, provider.calls)
				}
			}
		})
	}
}

type contentFirstSearchBackend struct {
	*retrievalBackendStub

	catalog *store.Store
}

func (backend *contentFirstSearchBackend) SearchExplainedLexicalCandidates(ctx context.Context, query string, limit int, options querystore.SearchOptions, contentFirst bool) ([]querystore.ExplainedLexicalCandidate, bool, error) {
	hits, truncated, err := backend.catalog.SearchExplainedLexicalCandidates(ctx, query, limit, options, contentFirst)
	backend.lexical = hits
	return hits, truncated, err
}

func (backend *contentFirstSearchBackend) NormalizeSearchOptions(ctx context.Context, options querystore.SearchOptions) (querystore.SearchOptions, error) {
	return backend.catalog.NormalizeSearchOptions(ctx, options)
}
