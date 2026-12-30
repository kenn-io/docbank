package photostore_test

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoSearchRevalidationCompilesAfterPublication(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	node := storetest.BrowsePhotoNode(t, s, "photo.jpg", storetest.BrowseHash("photo"), "image/jpeg")
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "mercury harbor")
	build.SourceSHA256 = node.BlobHash
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	first, err := s.StageLexicalGeneration(t.Context(), storetest.FakeHash("91"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	head := corestore.RenditionHeadRecord{ContentVersionID: node.CurrentVersionID, ProcessingProfileFingerprint: profile.Fingerprint, AttachmentID: attachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z"}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment, head, first.ID))
	second, err := s.StageLexicalGeneration(t.Context(), storetest.FakeHash("92"))
	require.NoError(t, err)
	publisher, err := store.Open(t.Context(), s.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, publisher.Close()) })

	// Gate only BEGIN. Ordinary reads must remain available so compilation
	// outside the transaction would select the generation publication collects.
	started, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	readDB := s.DB
	s.DB = sql.OpenDB(storetest.PhotoSearchBeginConnector{
		Db: readDB, Start: sync.OnceFunc(func() { close(started) }), Release: release,
	})
	t.Cleanup(func() {
		require.NoError(t, s.DB.Close())
		require.NoError(t, readDB.Close())
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	scope := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`)}
	lexical := storetest.SnapshotTestQuery(t, `{"text":"mercury"}`)
	candidates := []querystore.SearchCandidateIdentity{{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Evidence: []querystore.SearchEvidenceIdentity{{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Kind: "node_name", NodeName: node.Name}}}}
	done := make(chan struct {
		result querystore.SearchCandidateRevalidation
		err    error
	}, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result, err := s.RevalidateSearchCandidates(ctx, candidates, querystore.SearchOptions{PhotoScope: &scope, PhotoLexicalQuery: &lexical}, "", "")
		done <- struct {
			result querystore.SearchCandidateRevalidation
			err    error
		}{result, err}
	}()
	defer func() {
		cancel()
		resume()
		<-finished
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("revalidation did not reach BEGIN:", ctx.Err())
	}
	require.NoError(t, publisher.PublishRenditionAndLexicalHeads(t.Context(), attachment, head, second.ID))
	var remaining int
	require.NoError(t, publisher.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_lexical_generations WHERE generation_id=?`, first.ID).Scan(&remaining))
	require.Zero(t, remaining)
	resume()
	got := <-done
	require.NoError(t, got.err)
	require.Len(t, got.result.Candidates, 1)
	require.Equal(t, node.ID, got.result.Candidates[0].NodeID)
}

func TestPhotoSemanticCoverage(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`)}
	check := func(want int) {
		t.Helper()
		count, err := s.PhotoSearchScopeCount(t.Context(), querystore.SearchOptions{PhotoScope: &request})
		require.NoError(t, err)
		require.Equal(t, want, count)
	}
	storetest.BrowsePhotoNode(t, s, "clip.mp4", storetest.BrowseHash("clip"), "video/mp4")
	check(0)
	err := s.WithSearchOptionsTx(t.Context(), querystore.SearchOptions{PhotoScope: &request}, func(tx *sql.Tx, opts querystore.SearchOptions) error {
		required, _, err := s.SemanticSearchCoverageTx(t.Context(), tx, "profile", "binding", document.EmbeddingInputImage, "space", opts)
		require.NoError(t, err)
		require.Zero(t, required)
		return nil
	})
	require.NoError(t, err)
	grid, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	heic := storetest.BrowsePhotoNode(t, s, "photo.heic", storetest.BrowseHash("heic"), "image/heic")
	check(1)
	_, err = s.PublishVisualPreviewGeneration(t.Context(), heic.CurrentVersionID, terminalVisualPreviewWithRecipe(t, heic.BlobHash, grid, document.VisualPreviewUnsupported, "unsupported_media_type"), nil)
	require.NoError(t, err)
	check(0)
	photo := storetest.BrowsePhotoNode(t, s, "photo.jpg", storetest.BrowseHash("supported"), "image/jpeg")
	check(1)
	_, err = s.PublishVisualPreviewGeneration(t.Context(), photo.CurrentVersionID, terminalVisualPreviewWithRecipe(t, photo.BlobHash, grid, document.VisualPreviewFailed, "decode_failed"), nil)
	require.NoError(t, err)
	check(0)
	recipe := storetest.VisualPreviewRecipe()
	recipe.MaxEdgePixels++
	_, err = s.PublishVisualPreviewGeneration(t.Context(), photo.CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, photo.BlobHash, storetest.BrowseHash("ready-output"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	check(0)
	other := storetest.BrowsePhotoNode(t, s, "other.jpg", storetest.BrowseHash("other"), "image/jpeg")
	_, err = s.PublishVisualPreviewGeneration(t.Context(), other.CurrentVersionID, terminalVisualPreviewWithRecipe(t, other.BlobHash, storetest.VisualPreviewRecipe(), document.VisualPreviewFailed, "decode_failed"), nil)
	require.NoError(t, err)
	check(1)
}
