package processingstore_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestMissingProcessingTargetsPagesCurrentLiveVersions(t *testing.T) {
	t.Parallel()
	checkMissingProcessingTargets(t, storetest.New)
}

func TestMissingProcessingTargetsPostgres(t *testing.T) {
	t.Parallel()
	checkMissingProcessingTargets(t, storetest.NewPostgresQueryStore)
}

func checkMissingProcessingTargets(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	directory := storetest.MustDir(t, s, s.RootID(), "temporary")
	for i := range 3 {
		storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("text-%02d.txt", i), storetest.FakeHash("a1"), 12, "text/plain")
	}
	hidden := storetest.MustFile(t, s, directory.ID, "hidden.txt", storetest.FakeHash("a1"), 12, "text/plain")
	directory = storetest.MustNode(t, s, directory.ID)
	storetest.MustTrash(t, s, directory.ID, directory.Revision)
	first, err := s.MissingProcessingTargetsAfter(t.Context(), storetest.FakeHash("f1"), "", 1, 2)
	require.NoError(t, err)
	require.Len(t, first, 2)
	last, err := s.MissingProcessingTargetsAfter(t.Context(), storetest.FakeHash("f1"), first[1].ContentVersionID, 1, 2)
	require.NoError(t, err)
	require.Len(t, last, 1)
	require.Less(t, first[0].ContentVersionID, first[1].ContentVersionID)
	require.Less(t, first[1].ContentVersionID, last[0].ContentVersionID)
	for _, item := range append(first, last...) {
		require.NotEqual(t, hidden.CurrentVersionID, item.ContentVersionID)
		node := storetest.MustNode(t, s, item.NodeID)
		require.Equal(t, node.Name, item.Name)
	}
	node := storetest.MustNode(t, s, last[0].NodeID)
	storetest.MustMove(t, s, node.ID, *node.ParentID, "renamed.pdf", node.Revision)
	last, err = s.MissingProcessingTargetsAfter(t.Context(), storetest.FakeHash("f1"), first[1].ContentVersionID, 1, 2)
	require.NoError(t, err)
	require.Equal(t, "renamed.pdf", last[0].Name)
	require.Equal(t, node.CurrentVersionID, last[0].ContentVersionID)
	key := processingstore.EmbeddingHeadKey{ContentVersionID: node.CurrentVersionID, BindingID: "local-text", InputKind: document.EmbeddingInputRenditionChunk}
	storetest.MustExec(t, s.DB, `INSERT INTO derivative_purge_suppressions(source_sha256,profile_fingerprint,build_id,purged_at,active) VALUES($1,$2,$3,$4,1)`, storetest.FakeHash("a1"), processingstore.DerivativeBuildSuppressionProfile, processingstore.EmbeddingPurgeScope(key, storetest.FakeHash("f1")), "2026-01-01T00:00:00.000000000Z")
	suppressed, err := s.EmbeddingPurgeSuppressedVersions(t.Context(), storetest.FakeHash("f1"), []processingstore.EmbeddingHeadKey{key})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{node.CurrentVersionID: true}, suppressed)
	suppressed, err = s.EmbeddingPurgeSuppressedVersions(t.Context(), storetest.FakeHash("f2"), []processingstore.EmbeddingHeadKey{key})
	require.NoError(t, err)
	require.Empty(t, suppressed, "another profile has its own suppression identity")
}

func checkLocalTextEmbeddingHeads(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s, version, profile, attachment := storetest.SeedEmbeddingCatalog(t, open(t))
	retained, err := s.HasEmbeddingHeads(t.Context(), profile.Fingerprint, "chunk")
	require.NoError(t, err)
	require.False(t, retained)
	plain := storetest.MustFile(t, s, s.RootID(), "unrendered.txt", storetest.FakeHash("a1"), 12, "text/plain")
	publish := func(record processingstore.EmbeddingSetRecord) {
		t.Helper()
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
			FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
		}))
	}
	original := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), original))
	publish(original)

	record := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachment)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	retained, err = s.HasEmbeddingHeads(t.Context(), profile.Fingerprint, "chunk")
	require.NoError(t, err)
	require.False(t, retained, "staging is not published authority")
	items, err := s.MissingProcessingTargetsAfter(t.Context(), profile.Fingerprint, "", 2, 100)
	require.NoError(t, err)
	require.Contains(t, storetest.VersionIDsForLocalText(items), version)
	require.Contains(t, storetest.VersionIDsForLocalText(items), plain.CurrentVersionID)
	watched := func(watches ...string) []processingstore.WatchedRenditionTarget {
		t.Helper()
		items, err := s.MissingWatchedRenditionTargetsAfter(t.Context(), profile.Fingerprint, "", 1, 100, watches)
		require.NoError(t, err)
		return items
	}
	require.Empty(t, watched("inbox"), "a version no watch recorded is not a watched target")
	content := storetest.MustVersion(t, s, version)
	storetest.MustExec(t, s.DB, `INSERT INTO watch_sources(watch_name,source_ref,node_id,blob_hash,size) VALUES($1,$2,$3,$4,$5)`,
		corestore.StoredString(s.PostgresSchema != "", "inbox"), corestore.StoredString(s.PostgresSchema != "", "nested/report.pdf"),
		content.NodeID, content.BlobHash, content.Size)
	require.Empty(t, watched(), "no routed watch selects nothing")
	require.Empty(t, watched("other"), "another watch's source does not admit the version")
	node := storetest.MustNode(t, s, content.NodeID)
	require.Equal(t, []processingstore.WatchedRenditionTarget{{
		NodeID: node.ID, ContentVersionID: version, Name: node.Name,
		WatchName: "inbox", SourceRef: "nested/report.pdf", MediaType: content.MimeType,
	}}, watched("other", "inbox"), "a whole-file head does not settle chunk work")
	storetest.MustExec(t, s.DB, `UPDATE watch_sources SET size=size+1 WHERE node_id=$1`, content.NodeID)
	require.Empty(t, watched("inbox"), "the watch's latest bytes must be the current version")
	storetest.MustExec(t, s.DB, `UPDATE watch_sources SET size=$1 WHERE node_id=$2`, content.Size, content.NodeID)
	publish(record)
	require.Empty(t, watched("inbox"))
	retained, err = s.HasEmbeddingHeads(t.Context(), profile.Fingerprint, "chunk")
	require.NoError(t, err)
	require.True(t, retained)
	for _, key := range [][2]string{{profile.Fingerprint, "other"}, {storetest.FakeHash("f2"), "chunk"}} {
		retained, err = s.HasEmbeddingHeads(t.Context(), key[0], key[1])
		require.NoError(t, err)
		require.False(t, retained)
	}
	storetest.MustTrash(t, s, content.NodeID, corestore.UnconditionalRev)
	retained, err = s.HasEmbeddingHeads(t.Context(), profile.Fingerprint, "chunk")
	require.NoError(t, err)
	require.True(t, retained, "trashed documents retain reusable vectors")
	t.Run("image head", func(t *testing.T) {
		fixture := storetest.SeedImageEmbeddingCatalog(t, open(t))
		fixture.Publish(t)
		items, err := fixture.S.MissingProcessingTargetsAfter(t.Context(), fixture.Request.Profile.Fingerprint, "", 1, 100)
		require.NoError(t, err)
		require.Contains(t, storetest.VersionIDsForLocalText(items), fixture.Node.CurrentVersionID, "an image head does not finish text")
	})
}

func TestWebPageTargetsAfter(t *testing.T) {
	t.Parallel()
	checkWebPageTargets(t, storetest.New)
}

func TestWebPageTargetsAfterPostgres(t *testing.T) {
	t.Parallel()
	checkWebPageTargets(t, storetest.NewPostgresQueryStore)
}

func checkWebPageTargets(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	dir := storetest.MustDir(t, s, s.RootID(), "saved")
	node := storetest.MustFile(t, s, dir.ID, "page.txt", storetest.FakeHash("ab"), 12, "text/plain")
	storetest.MustFile(t, s, dir.ID, "large.doc", storetest.FakeHash("bc"), 13, "application/msword")
	storetest.MustFile(t, s, dir.ID, "export.doc", storetest.FakeHash("cd"), 12, "message/rfc822")
	list := func(after string) []processingstore.DocumentSummary {
		t.Helper()
		items, err := s.WebPageTargetsAfter(t.Context(), storetest.FakeHash("ff"), after, 12, 100, false)
		require.NoError(t, err)
		return items
	}
	require.Empty(t, list(""))
	storetest.MustMove(t, s, node.ID, dir.ID, "page.MhT", node.Revision)
	require.Equal(t, []processingstore.DocumentSummary{{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: "page.MhT"}}, list(""))
	require.Empty(t, list(node.CurrentVersionID))
	dir = storetest.MustNode(t, s, dir.ID)
	storetest.MustTrash(t, s, dir.ID, dir.Revision)
	require.Empty(t, list(""))
}
