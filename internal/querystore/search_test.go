package querystore_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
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
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/docbank/internal/vectorindex"
)

func TestSearchContentHydrationCancellation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node, err := s.CreateFile(t.Context(), s.RootID(), "report.txt", storetest.FakeHash("ab"), 7, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: node.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "mercury",
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queryer := &searchHydrationCancelQuerier{MetadataQuerier: s.DB, cancel: cancel}
	hits, err := querystore.LeadingContentHits(ctx, queryer, "mercury", querystore.FTSQuery("mercury"), "", nil, 2, "", nil)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "loading content hits")
	require.Nil(t, hits)
}

type searchHydrationCancelQuerier struct {
	corestore.MetadataQuerier

	cancel context.CancelFunc
}

func (q *searchHydrationCancelQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "FROM json_each(?) page") {
		q.cancel()
	}
	return q.MetadataQuerier.QueryContext(ctx, query, args...)
}

func checkSimilarSharedRowsExpandMembershipBeforeSourceExclusion(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, sourceVersion, profile, sourceAttachment := storetest.SeedEmbeddingCatalog(t, open(t))
	var buildID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, sourceAttachment).Scan(&buildID))
	sourceNode, err := s.ContentVersionByID(t.Context(), sourceVersion)
	require.NoError(t, err)
	versions := []string{sourceVersion}
	attachments := []string{sourceAttachment}
	for _, name := range []string{"same-a.pdf", "same-b.pdf"} {
		node, err := s.CreateFile(t.Context(), s.RootID(), name, storetest.CatalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		attachment := processingstore.RenditionAttachmentRecord{ID: storetest.TestSHA256([]byte(name)), VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: buildID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
		require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
		versions, attachments = append(versions, node.CurrentVersionID), append(attachments, attachment.ID)
	}
	var records []processingstore.EmbeddingSetRecord
	for i, version := range versions {
		record := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachments[i])
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{FencingToken: 1,
			Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: "chunk", InputKind: record.InputKind}, SetID: record.ID,
			VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
		records = append(records, record)
	}
	require.Equal(t, records[0].VectorSet.ID, records[1].VectorSet.ID, "shared vector-set row fixture")
	require.Equal(t, records[1].VectorSet.ID, records[2].VectorSet.ID)
	source, err := s.CaptureVectorIndexSource(t.Context(), records[0].VectorSpace.ID)
	require.NoError(t, err)
	var neighbors []vectorindex.Neighbor
	for _, input := range records[0].InputGeneration.Inputs {
		neighbors = append(neighbors, vectorindex.Neighbor{SetID: records[0].VectorSet.ID, InputKey: input.ID, InputChecksum: input.RenderedChecksum, Score: 0.8})
	}
	t.Run("ordinary search keeps every document sharing a chunk", func(t *testing.T) {
		opts := querystore.SearchOptions{ContentVersionIDs: versions}
		ordinary, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, "chunk", records[0].InputKind,
			records[0].VectorSpace.ID, source.ManifestChecksum, neighbors, 10, opts, nil)
		require.NoError(t, err)
		require.Len(t, ordinary.Candidates, 3)
		require.False(t, ordinary.Truncated)
		got := make([]string, 0, 3)
		for _, candidate := range ordinary.Candidates {
			got = append(got, candidate.ContentVersionID)
		}
		require.ElementsMatch(t, versions, got)
		seen := make(map[int64]struct{})
		remaining := neighbors
		for page := range 3 {
			result, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, "chunk", records[0].InputKind,
				records[0].VectorSpace.ID, source.ManifestChecksum, remaining, 1, opts, seen)
			require.NoError(t, err)
			require.Len(t, result.Candidates, 1)
			id := result.Candidates[0].NodeID
			require.NotContains(t, seen, id)
			seen[id] = struct{}{}
			require.Equal(t, page < 2, result.Truncated)
			remaining = remaining[result.NextNeighbor:]
		}
	})
	t.Run("selected builds keep every selected document sharing a chunk", func(t *testing.T) {
		selectedBuilds := make([]querystore.SearchSelectedBuild, len(versions))
		for i, version := range versions {
			selectedBuilds[i] = querystore.SearchSelectedBuild{ContentVersionID: version, BuildID: buildID}
		}
		selectedOptions := querystore.SearchOptions{SelectedBuilds: selectedBuilds}
		limited, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, "chunk", records[0].InputKind,
			records[0].VectorSpace.ID, source.ManifestChecksum, neighbors, 1, selectedOptions, nil)
		require.NoError(t, err)
		require.Len(t, limited.Candidates, 1)
		require.True(t, limited.Truncated, "another selected document shares the scored vector row")
		all, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, "chunk", records[0].InputKind,
			records[0].VectorSpace.ID, source.ManifestChecksum, neighbors, 10, selectedOptions, nil)
		require.NoError(t, err)
		require.Len(t, all.Candidates, len(versions))
		gotVersions := make([]string, len(all.Candidates))
		for i, candidate := range all.Candidates {
			gotVersions[i] = candidate.ContentVersionID
		}
		require.ElementsMatch(t, versions, gotVersions)
		require.False(t, all.Truncated)
	})
	resolution, err := s.ResolveSimilarCandidates(t.Context(), profile.Fingerprint, "chunk", records[0].InputKind,
		records[0].VectorSpace.ID, source.ManifestChecksum, neighbors, 1, querystore.SearchOptions{ContentVersionIDs: versions}, querystore.SimilarSource{NodeID: sourceNode.NodeID, ContentVersionID: sourceVersion})
	require.NoError(t, err)
	require.Len(t, resolution.Candidates, 1)
	assert.Equal(t, versions[1], resolution.Candidates[0].ContentVersionID)
	assert.Equal(t, 1, resolution.Candidates[0].DuplicateCount, "duplicate_count=1")
	t.Log("duplicate_count=1 after shared row expansion and source exclusion")
	assert.False(t, resolution.Truncated)
	_, rows, _, err := s.SemanticSearchAuthorityFence(t.Context(), profile.Fingerprint, "chunk", records[0].InputKind, records[0].VectorSpace.ID, querystore.SearchOptions{ContentVersionIDs: versions}, nil)
	require.NoError(t, err)
	assert.Len(t, rows, len(neighbors), "only scoring rows are deduplicated")
	t.Run("shared inputs load only requested identities", func(t *testing.T) {
		require.Len(t, neighbors, 2)
		tx, err := s.DB.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, tx.Rollback()) }()
		for i := range 2 {
			keys := querystore.SemanticNeighborKeys(neighbors[i : i+1])
			members, err := s.LoadSemanticMemberships(t.Context(), tx, profile.Fingerprint, "chunk", records[0].InputKind, records[0].VectorSpace.ID, querystore.SearchOptions{}, keys)
			require.NoError(t, err)
			require.Len(t, members, 1, "a neighbor must not load the other inputs in its set")
			require.Len(t, members[keys[0]], 3, "all document memberships of the requested row survive")
		}
	})
	copyVersion, err := s.ContentVersionByID(t.Context(), versions[2])
	require.NoError(t, err)
	_, _, err = s.Trash(t.Context(), copyVersion.NodeID, corestore.UnconditionalRev)
	require.NoError(t, err)
	current, err := s.CaptureVectorIndexSource(t.Context(), records[0].VectorSpace.ID)
	require.NoError(t, err)
	resolution, err = s.ResolveSimilarCandidates(t.Context(), profile.Fingerprint, "chunk", records[0].InputKind,
		records[0].VectorSpace.ID, current.ManifestChecksum, neighbors, 1, querystore.SearchOptions{ContentVersionIDs: versions}, querystore.SimilarSource{NodeID: sourceNode.NodeID, ContentVersionID: sourceVersion})
	require.NoError(t, err)
	require.Len(t, resolution.Candidates, 1)
	assert.Zero(t, resolution.Candidates[0].DuplicateCount, "trashed copies do not contribute")
	copyVersion, err = s.ContentVersionByID(t.Context(), versions[1])
	require.NoError(t, err)
	_, _, err = s.ReplaceContent(t.Context(), copyVersion.NodeID, corestore.UnconditionalRev, storetest.FakeHash("replacement"), 1, "application/pdf")
	require.NoError(t, err)
	current, err = s.CaptureVectorIndexSource(t.Context(), records[0].VectorSpace.ID)
	require.NoError(t, err)
	resolution, err = s.ResolveSimilarCandidates(t.Context(), profile.Fingerprint, "chunk", records[0].InputKind,
		records[0].VectorSpace.ID, current.ManifestChecksum, neighbors, 1, querystore.SearchOptions{ContentVersionIDs: versions}, querystore.SimilarSource{NodeID: sourceNode.NodeID, ContentVersionID: sourceVersion})
	require.NoError(t, err)
	assert.Empty(t, resolution.Candidates, "historical versions in the fence do not contribute")
	_, _, err = s.Trash(t.Context(), sourceNode.NodeID, corestore.UnconditionalRev)
	require.NoError(t, err)
	_, err = s.ResolveSimilarCandidates(t.Context(), profile.Fingerprint, "chunk", records[0].InputKind,
		records[0].VectorSpace.ID, source.ManifestChecksum, neighbors, 1, querystore.SearchOptions{ContentVersionIDs: versions}, querystore.SimilarSource{NodeID: sourceNode.NodeID, ContentVersionID: sourceVersion})
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)
}

func checkSimilarDuplicateGroupUsesHighestScoringRepresentative(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, sourceVersion, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	sourceNode, err := s.ContentVersionByID(t.Context(), sourceVersion)
	require.NoError(t, err)
	var secondVersion string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>$1 AND blob_hash=$2 LIMIT 1`, sourceVersion, storetest.CatalogSourceHash).Scan(&secondVersion))
	third, err := s.CreateFile(t.Context(), s.RootID(), "third.txt", storetest.CatalogSourceHash, 20, "text/plain")
	require.NoError(t, err)
	versions := []string{sourceVersion, secondVersion, third.CurrentVersionID}
	scores := []float64{0.1, 0.2, 0.9}
	var records []processingstore.EmbeddingSetRecord
	var neighbors []vectorindex.Neighbor
	for i, version := range versions {
		record := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{FencingToken: 1,
			Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: "optional", InputKind: record.InputKind}, SetID: record.ID,
			VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
		records = append(records, record)
		neighbors = append(neighbors, vectorindex.Neighbor{SetID: record.VectorSet.ID, InputKey: version,
			InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: scores[i]})
	}
	neighbors[0], neighbors[2] = neighbors[2], neighbors[0]
	source, err := s.CaptureVectorIndexSource(t.Context(), records[0].VectorSpace.ID)
	require.NoError(t, err)
	resolution, err := s.ResolveSimilarCandidates(t.Context(), profile.Fingerprint, "optional", records[0].InputKind,
		records[0].VectorSpace.ID, source.ManifestChecksum, neighbors, 1,
		querystore.SearchOptions{ContentVersionIDs: versions}, querystore.SimilarSource{NodeID: sourceNode.NodeID, ContentVersionID: sourceVersion})
	require.NoError(t, err)
	require.Len(t, resolution.Candidates, 1)
	assert.Equal(t, third.ID, resolution.Candidates[0].NodeID)
	assert.Equal(t, third.CurrentVersionID, resolution.Candidates[0].ContentVersionID)
	assert.Equal(t, "/third.txt", resolution.Candidates[0].Path)
	assert.Equal(t, third.CurrentVersionID, resolution.Candidates[0].InputID)
	assert.InDelta(t, 0.9, resolution.Candidates[0].Score, 1e-12)
	assert.Equal(t, 1, resolution.Candidates[0].DuplicateCount)

	// The source PDF can be compared against a result scope containing only text.
	scoped, err := s.ResolveSimilarCandidates(t.Context(), profile.Fingerprint, "optional", records[0].InputKind,
		records[0].VectorSpace.ID, source.ManifestChecksum, neighbors, 1,
		querystore.SearchOptions{ContentVersionIDs: versions, MIMEType: "text/plain"},
		querystore.SimilarSource{NodeID: sourceNode.NodeID, ContentVersionID: sourceVersion})
	require.NoError(t, err)
	require.Len(t, scoped.Candidates, 1)
	assert.Equal(t, third.ID, scoped.Candidates[0].NodeID)
	assert.Zero(t, scoped.Candidates[0].DuplicateCount)
}

func checkSimilarMissingHeadBeforeLeaseAndSourceFenceBeforeCoverage(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	content, err := s.ContentVersionByID(t.Context(), version)
	require.NoError(t, err)
	source := querystore.SimilarSource{NodeID: content.NodeID, ContentVersionID: version}
	_, err = s.AcquireSimilarSearchAuthority(t.Context(), profile.Fingerprint, "optional", "similar-test", time.Now(), time.Minute, querystore.SearchOptions{ContentVersionIDs: []string{version}}, source)
	require.ErrorIs(t, err, querystore.ErrSimilarSourceUnavailable, "missing head before absent index")
	t.Log("missing head: unavailable before index lease")
	_, err = s.AcquireSimilarSearchAuthority(t.Context(), profile.Fingerprint, "optional", "similar-test", time.Now(), time.Minute, querystore.SearchOptions{}, source)
	require.ErrorIs(t, err, processingstore.ErrInvalidProcessingSourceFence)
}

func checkSimilarOrdinarySemanticSearchPreservesIdenticalDocuments(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, first, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	var second string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>$1 AND blob_hash=$2 LIMIT 1`, first, storetest.CatalogSourceHash).Scan(&second))
	var neighbors []vectorindex.Neighbor
	var space string
	for _, version := range []string{first, second} {
		record := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{FencingToken: 1,
			Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: "optional", InputKind: record.InputKind}, SetID: record.ID,
			VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
		space = record.VectorSpace.ID
		neighbors = append(neighbors, vectorindex.Neighbor{SetID: record.VectorSet.ID, InputKey: version, InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: 1})
	}
	source, err := s.CaptureVectorIndexSource(t.Context(), space)
	require.NoError(t, err)
	result, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, "optional", document.EmbeddingInputOriginalFile, space, source.ManifestChecksum, neighbors, 20, querystore.SearchOptions{ContentVersionIDs: []string{first, second}}, nil)
	require.NoError(t, err)
	require.Len(t, result.Candidates, 2, "ordinary search preserves duplicate content")
	t.Log("duplicate rows remain separate in ordinary semantic search")
	assert.Equal(t, result.Candidates[0].BlobHash, result.Candidates[1].BlobHash)
	assert.NotEqual(t, result.Candidates[0].NodeID, result.Candidates[1].NodeID)
}

func TestResolveSemanticCandidatesCollapsesPhotoDuplicatesBeforeLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		indexed       string
		wantNodeNames []string
		limit         int
	}{
		{name: "one representative before the limit", indexed: "all", wantNodeNames: []string{"duplicate-a.jpg", "distinct.jpg"}, limit: 2},
		{name: "keep the indexed later duplicate", indexed: "later", wantNodeNames: []string{"newer-indexed.jpg"}, limit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := storetest.NewImageEmbeddingCatalogFixture(t)
			s, profile := f.S, f.Request.Profile
			var nodes []corestore.Node
			if tc.indexed == "all" {
				for _, file := range []struct{ name, hash string }{
					{"duplicate-a.jpg", storetest.CatalogSourceHash},
					{"duplicate-b.jpg", storetest.CatalogSourceHash},
					{"distinct.jpg", storetest.CatalogEvidenceBlobHash},
				} {
					node, err := s.CreateFile(t.Context(), s.RootID(), file.name, file.hash,
						int64(len(storetest.CatalogBlobContents[file.hash])), "image/jpeg")
					require.NoError(t, err)
					nodes = append(nodes, node)
				}
			} else {
				older, err := s.CreateFile(t.Context(), s.RootID(), "older-unindexed.jpg",
					storetest.CatalogSourceHash, int64(len(storetest.CatalogBlobContents[storetest.CatalogSourceHash])), "image/jpeg")
				require.NoError(t, err)
				indexed, err := s.CreateFile(t.Context(), s.RootID(), "newer-indexed.jpg",
					storetest.CatalogSourceHash, int64(len(storetest.CatalogBlobContents[storetest.CatalogSourceHash])), "image/jpeg")
				require.NoError(t, err)
				_, err = s.DB.ExecContext(t.Context(), `UPDATE nodes SET modified_at=? WHERE id=?`,
					"2026-01-01T00:00:00.000000000Z", older.ID)
				require.NoError(t, err)
				_, err = s.DB.ExecContext(t.Context(), `UPDATE nodes SET modified_at=? WHERE id=?`,
					"2026-01-02T00:00:00.000000000Z", indexed.ID)
				require.NoError(t, err)
				nodes = []corestore.Node{older, indexed}
			}

			indexedNodes := nodes
			if tc.indexed == "later" {
				indexedNodes = nodes[1:]
			}
			var records []processingstore.EmbeddingSetRecord
			var neighbors []vectorindex.Neighbor
			for index, node := range indexedNodes {
				record, _ := f.ForNode(t, node).Publish(t)
				records = append(records, record)
				score := []float64{1, 0.99, 0.8}[index]
				neighbors = append(neighbors, vectorindex.Neighbor{
					SetID: record.VectorSet.ID, InputKey: record.InputGeneration.Inputs[0].ID,
					InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: score,
				})
			}
			source, err := s.CaptureVectorIndexSource(t.Context(), records[0].VectorSpace.ID)
			require.NoError(t, err)
			scope := photostore.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "lexical",
				Sort: query.Sort{Field: "name", Direction: "asc"}}}
			lexicalQuery := scope.Query
			lexicalQuery.Filters.CollapseDuplicates = true
			options := querystore.SearchOptions{PhotoScope: &scope, PhotoLexicalQuery: &lexicalQuery}
			_, annRows, _, err := s.SemanticSearchAuthorityFence(t.Context(), profile.Fingerprint,
				records[0].BindingID, records[0].InputKind, records[0].VectorSpace.ID, options, nil)
			require.NoError(t, err)
			wantInputKeys := make([]string, 0, len(tc.wantNodeNames))
			for _, name := range tc.wantNodeNames {
				for _, node := range indexedNodes {
					if node.Name == name {
						wantInputKeys = append(wantInputKeys, node.CurrentVersionID)
					}
				}
			}
			require.Len(t, annRows, len(wantInputKeys))
			gotInputKeys := make([]string, len(annRows))
			for index, row := range annRows {
				gotInputKeys[index] = row.InputKey
			}
			assert.ElementsMatch(t, wantInputKeys, gotInputKeys)

			resolution, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint,
				records[0].BindingID, records[0].InputKind, records[0].VectorSpace.ID,
				source.ManifestChecksum, neighbors, tc.limit, options, nil)
			require.NoError(t, err)
			wantIDs := make([]int64, 0, len(tc.wantNodeNames))
			for _, name := range tc.wantNodeNames {
				for _, node := range nodes {
					if node.Name == name {
						wantIDs = append(wantIDs, node.ID)
					}
				}
			}
			require.Len(t, resolution.Candidates, len(wantIDs))
			gotIDs := make([]int64, len(resolution.Candidates))
			for index, candidate := range resolution.Candidates {
				gotIDs[index] = candidate.NodeID
			}
			assert.ElementsMatch(t, wantIDs, gotIDs)
			assert.False(t, resolution.Truncated)
		})
	}
}

func checkResolveAndRevalidateSemanticCandidatesRespectScopeAndReportCoverage(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	version, err := s.ContentVersionByID(t.Context(), versionID)
	require.NoError(t, err)
	excerpt := strings.Repeat("界", 512)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: version.BlobHash, Extractor: "failed-extractor", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "synthetic extraction failure",
	}))
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: version.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: excerpt + " beyond the excerpt limit",
	}))
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID,
			InputKind: record.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.NoError(t, err)
	_, err = s.CreateFile(t.Context(), s.RootID(), "late-unembedded.pdf",
		storetest.FakeHash("late-unembedded"), 1, "application/pdf")
	require.NoError(t, err)

	resolution, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, record.BindingID,
		record.InputKind, record.VectorSpace.ID, source.ManifestChecksum,
		[]vectorindex.Neighbor{{
			SetID: record.VectorSet.ID, InputKey: versionID,
			InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.9}},
		10, querystore.SearchOptions{MIMEType: "application/pdf"}, nil)
	require.NoError(t, err)
	assert.False(t, resolution.Truncated)
	revalidation, err := s.RevalidateSearchCandidates(t.Context(), nil, querystore.SearchOptions{MIMEType: "application/pdf"}, profile.Fingerprint, record.BindingID)
	require.NoError(t, err)
	require.NotNil(t, revalidation.Coverage)
	assert.Equal(t, 3, revalidation.Coverage.ScopedDocuments)
	assert.Equal(t, 1, revalidation.Coverage.CompleteDocuments)
	require.Len(t, resolution.Candidates, 1)
	assert.Equal(t, versionID, resolution.Candidates[0].ContentVersionID)
	assert.Equal(t, record.ID, resolution.Candidates[0].EmbeddingSetID)
	assert.Equal(t, document.EmbeddingInputOriginalFile, resolution.Candidates[0].InputKind)
	assert.Equal(t, excerpt, resolution.Candidates[0].Excerpt)

	filtered, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, record.BindingID,
		record.InputKind, record.VectorSpace.ID, source.ManifestChecksum,
		[]vectorindex.Neighbor{{
			SetID: record.VectorSet.ID, InputKey: versionID,
			InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.9}},
		10, querystore.SearchOptions{MIMEType: "text/plain"}, nil)
	require.NoError(t, err)
	assert.Empty(t, filtered.Candidates, "scope filters apply before the semantic document cutoff")

	filtered, err = s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, record.BindingID,
		record.InputKind, record.VectorSpace.ID, source.ManifestChecksum,
		[]vectorindex.Neighbor{{SetID: record.VectorSet.ID, InputKey: versionID,
			InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.9}},
		1, querystore.SearchOptions{}, map[int64]struct{}{resolution.Candidates[0].NodeID: {}})
	require.NoError(t, err)
	assert.Empty(t, filtered.Candidates, "refills exclude documents already considered for this search")
	assert.False(t, filtered.Truncated)
}

func checkResolveAndRevalidateSemanticCandidatesIsolateSharedVectorSpaceAndCoverage(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	otherProfile := storetest.EmbeddingCatalogProfileVariant(t)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(t.Context(), tx, otherProfile, s.PostgresSchema != "")
	}))
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID,
			InputKind: record.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.NoError(t, err)
	for _, test := range []struct {
		name    string
		profile string
		binding string
		kind    document.EmbeddingInputKind
		want    bool
	}{
		{"matching authority", profile.Fingerprint, "optional", document.EmbeddingInputOriginalFile, true},
		{"other profile", otherProfile.Fingerprint, "optional", document.EmbeddingInputOriginalFile, false},
		{"other binding", profile.Fingerprint, "required", document.EmbeddingInputOriginalFile, false},
		{"other input kind", profile.Fingerprint, "chunk", document.EmbeddingInputRenditionChunk, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, fingerprints, err := processingstore.EmbeddingProfileBindingAuthority(t.Context(), s.DB, test.profile, test.binding)
			require.NoError(t, err)
			require.Equal(t, record.VectorSpace.ID, fingerprints.VectorSpace[test.binding])
			_, rows, _, err := s.SemanticSearchAuthorityFence(t.Context(), test.profile,
				test.binding, test.kind, record.VectorSpace.ID, querystore.SearchOptions{ContentVersionIDs: []string{versionID}}, nil)
			require.NoError(t, err)
			if test.want {
				require.Len(t, rows, 1)
				assert.Equal(t, record.VectorSet.ID, rows[0].SetID)
			} else {
				assert.NotNil(t, rows)
				assert.Empty(t, rows, "authority must exclude other bindings before vector scoring")
			}
			result, err := s.ResolveSemanticCandidates(t.Context(), test.profile, test.binding, test.kind,
				record.VectorSpace.ID, source.ManifestChecksum, []vectorindex.Neighbor{{
					SetID: record.VectorSet.ID, InputKey: versionID,
					InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.9,
				}}, 1, querystore.SearchOptions{}, nil)
			require.NoError(t, err)
			if test.want {
				require.Len(t, result.Candidates, 1)
				assert.Equal(t, record.ID, result.Candidates[0].EmbeddingSetID)
			} else {
				revalidation, err := s.RevalidateSearchCandidates(t.Context(), nil, querystore.SearchOptions{}, test.profile, test.binding)
				require.NoError(t, err)
				require.NotNil(t, revalidation.Coverage)
				assert.Zero(t, revalidation.Coverage.CompleteDocuments)
				assert.Empty(t, result.Candidates)
			}
		})
	}
}

func checkResolveSemanticCandidatesRejectsStaleSourceManifest(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID,
			InputKind: record.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))

	_, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, record.BindingID,
		record.InputKind, record.VectorSpace.ID, strings.Repeat("f", 64), nil, 10, querystore.SearchOptions{}, nil)

	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
}

func checkRevalidateSearchCandidatesPreservesOrderAtTheCandidateLimit(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	first, err := s.CreateFile(t.Context(), s.RootID(), "first.txt", storetest.FakeHash("first"), 5, "text/plain")
	require.NoError(t, err)
	second, err := s.CreateFile(t.Context(), s.RootID(), "second.txt", storetest.FakeHash("second"), 6, "text/plain")
	require.NoError(t, err)
	requested := make([]querystore.SearchCandidateIdentity, document.MaxRetrievalCandidateLimit)
	for i := range requested {
		node := first
		if i%2 == 0 {
			node = second
		}
		requested[i] = querystore.SearchCandidateIdentity{NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
			Evidence: []querystore.SearchEvidenceIdentity{{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Kind: "node_name", NodeName: node.Name}}}
	}

	revalidation, err := s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{}, "", "")

	require.NoError(t, err)
	require.Len(t, revalidation.Candidates, len(requested))
	for i := range requested {
		assert.Equal(t, requested[i].NodeID, revalidation.Candidates[i].NodeID)
		assert.Equal(t, requested[i].ContentVersionID, revalidation.Candidates[i].ContentVersionID)
	}
}

func checkRevalidateSearchCandidatesRefreshesPathsAfterFiltering(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	parent, err := s.MkdirAll(ctx, "/before/資料")
	require.NoError(t, err)
	first, err := s.CreateFile(ctx, parent.ID, "first.txt", storetest.FakeHash("first"), 5, "text/plain")
	require.NoError(t, err)
	second, err := s.CreateFile(ctx, parent.ID, "second.txt", storetest.FakeHash("second"), 6, "text/plain")
	require.NoError(t, err)
	a := querystore.SearchCandidateIdentity{NodeID: first.ID, ContentVersionID: first.CurrentVersionID,
		Evidence: []querystore.SearchEvidenceIdentity{{NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Kind: "node_name", NodeName: first.Name}}}
	b := querystore.SearchCandidateIdentity{NodeID: second.ID, ContentVersionID: second.CurrentVersionID,
		Evidence: []querystore.SearchEvidenceIdentity{{NodeID: second.ID, ContentVersionID: second.CurrentVersionID, Kind: "node_name", NodeName: second.Name}}}
	// Expanded query variants can read the same node before and after a rename.
	stale := a
	stale.Evidence = []querystore.SearchEvidenceIdentity{{NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Kind: "node_name", NodeName: "renamed.txt"},
		{NodeID: first.ID, ContentVersionID: first.CurrentVersionID, Kind: "node_name", NodeName: first.Name}}
	missing := a
	missing.NodeID = second.ID + 100
	requested := []querystore.SearchCandidateIdentity{stale, b, missing, a, a}
	_, _, err = s.Move(ctx, parent.ID, s.RootID(), "moved", corestore.UnconditionalRev)
	require.NoError(t, err)

	result, err := s.RevalidateSearchCandidates(ctx, requested, querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Equal(t, []querystore.RevalidatedSearchCandidate{
		{SearchCandidateIdentity: b, Path: "/moved/second.txt"},
		{SearchCandidateIdentity: a, Path: "/moved/first.txt"},
		{SearchCandidateIdentity: a, Path: "/moved/first.txt"},
	}, result.Candidates)

	result, err = s.RevalidateSearchCandidates(ctx, requested[:3], querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Equal(t, []querystore.RevalidatedSearchCandidate{
		{SearchCandidateIdentity: b, Path: "/moved/second.txt"},
	}, result.Candidates)

	_, _, err = s.Trash(ctx, parent.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	result, err = s.RevalidateSearchCandidates(ctx, requested, querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Empty(t, result.Candidates)
}

func checkRevalidateSearchCandidatesAppliesCurrentScopeAndBlobEvidence(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	text, err := s.CreateFile(t.Context(), s.RootID(), "text.txt", storetest.FakeHash("text"), 4, "text/plain")
	require.NoError(t, err)
	pdf, err := s.CreateFile(t.Context(), s.RootID(), "paper.pdf", storetest.FakeHash("pdf"), 3, "application/pdf")
	require.NoError(t, err)
	requested := []querystore.SearchCandidateIdentity{
		{NodeID: text.ID, ContentVersionID: text.CurrentVersionID,
			Evidence: []querystore.SearchEvidenceIdentity{{NodeID: text.ID, ContentVersionID: text.CurrentVersionID, Kind: "content_blob", BlobHash: text.BlobHash}}},
		{NodeID: pdf.ID, ContentVersionID: pdf.CurrentVersionID,
			Evidence: []querystore.SearchEvidenceIdentity{{NodeID: pdf.ID, ContentVersionID: pdf.CurrentVersionID, Kind: "content_blob", BlobHash: pdf.BlobHash}}},
	}

	revalidation, err := s.RevalidateSearchCandidates(t.Context(), requested,
		querystore.SearchOptions{MIMEType: "application/pdf"}, "", "")

	require.NoError(t, err)
	require.Len(t, revalidation.Candidates, 1)
	assert.Equal(t, pdf.ID, revalidation.Candidates[0].NodeID)
	requested[1].Evidence[0].BlobHash = storetest.FakeHash("stale-pdf")
	revalidation, err = s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Len(t, revalidation.Candidates, 1)
	assert.Equal(t, text.ID, revalidation.Candidates[0].NodeID)
	requested[1].Evidence[0].BlobHash = ""
	revalidation, err = s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Len(t, revalidation.Candidates, 1, "content evidence without a hash must be discarded")
	assert.Equal(t, text.ID, revalidation.Candidates[0].NodeID)
	tag, err := s.CreateTag(t.Context(), "reviewed")
	require.NoError(t, err)
	tagged, err := s.AssignTag(t.Context(), tag.ID, text.ID, text.Revision)
	require.NoError(t, err)
	revalidation, err = s.RevalidateSearchCandidates(t.Context(), requested[:1], querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Len(t, revalidation.Candidates, 1, "a tag edit must not discard current content evidence")
	nameMatch := querystore.SearchCandidateIdentity{NodeID: text.ID, ContentVersionID: text.CurrentVersionID,
		Evidence: []querystore.SearchEvidenceIdentity{{NodeID: text.ID, ContentVersionID: text.CurrentVersionID, Kind: "node_name", NodeName: text.Name}}}
	_, _, err = s.Move(t.Context(), text.ID, s.RootID(), "renamed.txt", tagged.Node.Revision)
	require.NoError(t, err)
	revalidation, err = s.RevalidateSearchCandidates(t.Context(),
		[]querystore.SearchCandidateIdentity{requested[0], nameMatch}, querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Len(t, revalidation.Candidates, 1, "a rename must discard only the stale name match")
	assert.Equal(t, requested[0], revalidation.Candidates[0].SearchCandidateIdentity)
	assert.Equal(t, "/renamed.txt", revalidation.Candidates[0].Path)
}

func TestRevalidateSearchCandidatesRechecksPhotoMetadataMatch(t *testing.T) {
	t.Parallel()
	t.Run("cleared caption", func(t *testing.T) {
		s := storetest.New(t)
		captioned := storetest.BrowsePhotoNode(t, s, "plain.jpg", storetest.BrowseHash("captioned"), "image/jpeg")
		named := storetest.BrowsePhotoNode(t, s, "sunset-b.jpg", storetest.BrowseHash("named"), "image/jpeg")
		file := storetest.MustPhotoAsset(t, s, captioned.ID).Files[0]
		_, err := storetest.EditPhotoAuthored(t.Context(), s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: file.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("sunset")}}})
		require.NoError(t, err)
		authored := storetest.SnapshotTestQuery(t, `{"text":"sunset"}`)
		opts := querystore.SearchOptions{PhotoScope: &photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`)}, PhotoLexicalQuery: &authored}
		hits, _, err := s.SearchExplainedLexicalCandidates(t.Context(), "sunset", 10, opts, false)
		require.NoError(t, err)
		require.Len(t, hits, 2)
		requested := make([]querystore.SearchCandidateIdentity, 0, len(hits))
		for _, hit := range hits {
			requested = append(requested, querystore.SearchCandidateIdentity{NodeID: hit.Node.ID, ContentVersionID: hit.Node.CurrentVersionID,
				Evidence: []querystore.SearchEvidenceIdentity{{NodeID: hit.Node.ID, ContentVersionID: hit.Node.CurrentVersionID, Kind: "node_name", NodeName: hit.Node.Name}}})
		}
		file = storetest.MustPhotoAsset(t, s, captioned.ID).Files[0]
		_, err = storetest.EditPhotoAuthored(t.Context(), s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: file.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("")}}})
		require.NoError(t, err)

		revalidation, err := s.RevalidateSearchCandidates(t.Context(), requested, opts, "", "")

		require.NoError(t, err)
		require.Len(t, revalidation.Candidates, 1, "a cleared caption must discard the metadata match")
		assert.Equal(t, named.ID, revalidation.Candidates[0].NodeID)
	})
	t.Run("per-source evidence", func(t *testing.T) {
		s := storetest.New(t)
		original := storetest.BrowsePhotoNode(t, s, "original.jpg", storetest.BrowseHash("shared"), "image/jpeg")
		matched := storetest.BrowsePhotoNode(t, s, "sunset.jpg", original.BlobHash, "image/jpeg")
		other := storetest.BrowsePhotoNode(t, s, "sunset-other.jpg", storetest.BrowseHash("other"), "image/jpeg")
		lexical := storetest.SnapshotTestQuery(t, `{"text":"sunset","filters":{"collapse_duplicates":true}}`)
		opts := querystore.SearchOptions{PhotoScope: &photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{}`)}, PhotoLexicalQuery: &lexical}
		valid := querystore.SearchCandidateIdentity{NodeID: matched.ID, ContentVersionID: matched.CurrentVersionID,
			Evidence: []querystore.SearchEvidenceIdentity{
				{NodeID: matched.ID, ContentVersionID: matched.CurrentVersionID, Kind: "node_name", NodeName: matched.Name},
				{NodeID: original.ID, ContentVersionID: original.CurrentVersionID, Kind: "content_blob", BlobHash: original.BlobHash},
			}}
		wrongPhoto := querystore.SearchCandidateIdentity{NodeID: matched.ID, ContentVersionID: matched.CurrentVersionID,
			Evidence: []querystore.SearchEvidenceIdentity{{NodeID: other.ID, ContentVersionID: other.CurrentVersionID, Kind: "node_name", NodeName: other.Name}}}

		result, err := s.RevalidateSearchCandidates(t.Context(), []querystore.SearchCandidateIdentity{valid, wrongPhoto}, opts, "", "")
		require.NoError(t, err)
		require.Len(t, result.Candidates, 1, "each source must be a current copy of the displayed photo")
		require.Equal(t, valid, result.Candidates[0].SearchCandidateIdentity)

		_, _, err = s.Trash(t.Context(), original.ID, original.Revision)
		require.NoError(t, err)
		result, err = s.RevalidateSearchCandidates(t.Context(), []querystore.SearchCandidateIdentity{valid}, opts, "", "")
		require.NoError(t, err)
		require.Empty(t, result.Candidates, "a live displayed photo must not hide stale evidence from another copy")
	})
}

func TestRevalidateSearchCandidatesRequiresCurrentActiveRenditionEvidence(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "current evidence")
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	generation, err := s.StageLexicalGeneration(t.Context(), storetest.HashVectorIndexTest("revalidation-lexical"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: storetest.EmbeddingCatalogTime}, generation.ID))
	var nodeID int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT n.id FROM nodes n JOIN content_versions cv
		ON cv.node_id=n.id WHERE cv.version_id=?`, versions[0]).Scan(&nodeID))
	requested := []querystore.SearchCandidateIdentity{{NodeID: nodeID, ContentVersionID: versions[0],
		Evidence: []querystore.SearchEvidenceIdentity{{NodeID: nodeID, ContentVersionID: versions[0], Kind: "rendition_segment", BuildID: build.ID,
			SegmentID: build.LexicalSegments[0].ID}}}}

	revalidation, err := s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Len(t, revalidation.Candidates, 1)

	_, err = s.DB.ExecContext(t.Context(), `DELETE FROM rendition_lexical_heads`)
	require.NoError(t, err)
	revalidation, err = s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	assert.Empty(t, revalidation.Candidates)
}

func TestRevalidateSearchCandidatesRejectsStaleSemanticSourceAndHead(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID,
			InputKind: record.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime, FencingToken: 1,
	}))
	source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.NoError(t, err)
	var nodeID int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT n.id FROM nodes n JOIN content_versions cv
		ON cv.node_id=n.id WHERE cv.version_id=?`, versionID).Scan(&nodeID))
	requested := []querystore.SearchCandidateIdentity{{NodeID: nodeID, ContentVersionID: versionID,
		Evidence: []querystore.SearchEvidenceIdentity{{NodeID: nodeID, ContentVersionID: versionID, Kind: "embedding", VectorSpaceID: record.VectorSpace.ID,
			EmbeddingSetID: record.ID, InputGenerationID: record.InputGeneration.ID,
			InputID: record.InputGeneration.Inputs[0].ID, InputKind: record.InputKind,
			SourceManifestChecksum: source.ManifestChecksum}}}}

	revalidation, err := s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{},
		profile.Fingerprint, record.BindingID)
	require.NoError(t, err)
	require.Len(t, revalidation.Candidates, 1)
	require.NotNil(t, revalidation.Coverage)
	assert.Equal(t, 2, revalidation.Coverage.ScopedDocuments)
	assert.Equal(t, 1, revalidation.Coverage.CompleteDocuments)

	_, err = s.DB.ExecContext(t.Context(), `DELETE FROM embedding_heads WHERE embedding_set_id=?`, record.ID)
	require.NoError(t, err)
	_, err = s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{},
		profile.Fingerprint, record.BindingID)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
}

func TestChunkSemanticCandidatesAndRevalidationCoverageTrackEvidenceChecksum(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID,
			InputKind: record.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime, FencingToken: 1,
	}))
	source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.NoError(t, err)
	neighbor := vectorindex.Neighbor{SetID: record.VectorSet.ID,
		InputKey:      record.InputGeneration.Inputs[0].ID,
		InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.9}

	resolution, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, record.BindingID,
		record.InputKind, record.VectorSpace.ID, source.ManifestChecksum,
		[]vectorindex.Neighbor{neighbor}, 10, querystore.SearchOptions{}, nil)
	require.NoError(t, err)
	require.Len(t, resolution.Candidates, 1)
	assert.Empty(t, resolution.Candidates[0].Excerpt,
		"retrieval resolves rendition-chunk text from the exact retained input")

	var nodeID int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT n.id FROM nodes n JOIN content_versions cv
		ON cv.node_id=n.id WHERE cv.version_id=?`, versionID).Scan(&nodeID))
	requested := []querystore.SearchCandidateIdentity{{NodeID: nodeID,
		ContentVersionID: versionID, Evidence: []querystore.SearchEvidenceIdentity{{NodeID: nodeID, ContentVersionID: versionID, Kind: "embedding",
			VectorSpaceID: record.VectorSpace.ID, EmbeddingSetID: record.ID,
			InputGenerationID: record.InputGeneration.ID, InputID: record.InputGeneration.Inputs[0].ID,
			InputKind: record.InputKind, SourceManifestChecksum: source.ManifestChecksum}}}}

	revalidation, err := s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{}, profile.Fingerprint, record.BindingID)
	require.NoError(t, err)
	require.NotNil(t, revalidation.Coverage)
	require.Equal(t, 1, revalidation.Coverage.CompleteDocuments)

	_, err = s.DB.ExecContext(t.Context(), `DROP TRIGGER rendition_builds_immutable_update`)
	require.NoError(t, err)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE rendition_builds SET evidence_checksum=? WHERE build_id=(
		SELECT build_id FROM rendition_attachments WHERE attachment_id=?)`, storetest.FakeHash("inconsistent"), attachmentID)
	require.NoError(t, err)

	resolution, err = s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, record.BindingID,
		record.InputKind, record.VectorSpace.ID, source.ManifestChecksum,
		[]vectorindex.Neighbor{neighbor}, 10, querystore.SearchOptions{}, nil)
	require.NoError(t, err)
	assert.Empty(t, resolution.Candidates)

	revalidation, err = s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{},
		profile.Fingerprint, record.BindingID)
	require.NoError(t, err)
	assert.Empty(t, revalidation.Candidates)
	require.NotNil(t, revalidation.Coverage)
	assert.Zero(t, revalidation.Coverage.CompleteDocuments)
}

func TestReduceSemanticCandidatesExhaustsNeighborsWithoutDatabaseWork(t *testing.T) {
	t.Parallel()
	const missed = 64
	neighbors := make([]vectorindex.Neighbor, missed+1)
	for index := range missed {
		neighbors[index] = vectorindex.Neighbor{
			SetID: "filtered", InputKey: fmt.Sprintf("filtered-%d", index), InputChecksum: storetest.FakeHash("filtered"),
		}
	}
	neighbors[missed] = vectorindex.Neighbor{
		SetID: "eligible", InputKey: "eligible-input", InputChecksum: storetest.FakeHash("eligible"), Score: 0.75,
	}
	key := querystore.SemanticEligibilityKey{
		VectorSetID: "eligible", InputID: "eligible-input", InputChecksum: storetest.FakeHash("eligible"),
	}
	eligible := map[querystore.SemanticEligibilityKey][]querystore.SemanticSearchCandidate{
		key: {{NodeID: 42, ContentVersionID: "version-42", EmbeddingSetID: "embedding-set", InputGenerationID: "generation",
			InputKind: document.EmbeddingInputOriginalFile}},
	}

	candidates, truncated, next := querystore.ReduceSemanticCandidates("vault", storetest.FakeHash("space"), neighbors, 10, eligible, nil)

	assert.False(t, truncated)
	assert.Equal(t, len(neighbors), next)
	require.Len(t, candidates, 1)
	assert.Equal(t, int64(42), candidates[0].NodeID)
	assert.InDelta(t, 0.75, candidates[0].Score, 1e-12)
}

func TestReduceSemanticCandidatesKeepsBestChunkPerDocument(t *testing.T) {
	t.Parallel()
	spaceID := storetest.FakeHash("space")
	firstKey := querystore.SemanticEligibilityKey{VectorSetID: "set", InputID: "chunk-1", InputChecksum: storetest.FakeHash("chunk-1")}
	secondKey := querystore.SemanticEligibilityKey{VectorSetID: "set", InputID: "chunk-2", InputChecksum: storetest.FakeHash("chunk-2")}
	eligible := map[querystore.SemanticEligibilityKey][]querystore.SemanticSearchCandidate{
		firstKey: {{NodeID: 42, ContentVersionID: "version-42", EmbeddingSetID: "embedding-set", InputGenerationID: "generation",
			InputKind: document.EmbeddingInputRenditionChunk}},
		secondKey: {{NodeID: 42, ContentVersionID: "version-42", EmbeddingSetID: "embedding-set", InputGenerationID: "generation",
			InputKind: document.EmbeddingInputRenditionChunk}},
	}

	thirdKey := querystore.SemanticEligibilityKey{VectorSetID: "other-set", InputID: "chunk-3", InputChecksum: storetest.FakeHash("chunk-3")}
	eligible[thirdKey] = []querystore.SemanticSearchCandidate{{NodeID: 43, ContentVersionID: "version-43"}}
	neighbors := []vectorindex.Neighbor{
		{SetID: firstKey.VectorSetID, InputKey: firstKey.InputID, InputChecksum: firstKey.InputChecksum, Score: 0.9},
		{SetID: secondKey.VectorSetID, InputKey: secondKey.InputID, InputChecksum: secondKey.InputChecksum, Score: 0.8},
		{SetID: thirdKey.VectorSetID, InputKey: thirdKey.InputID, InputChecksum: thirdKey.InputChecksum, Score: 0.7},
	}
	candidates, truncated, next := querystore.ReduceSemanticCandidates("vault", spaceID, neighbors, 1, eligible, nil)

	assert.True(t, truncated)
	require.Equal(t, 2, next, "resume at the next document after duplicate chunks")
	require.Len(t, candidates, 1)
	assert.Equal(t, "chunk-1", candidates[0].InputID)
	assert.InDelta(t, 0.9, candidates[0].Score, 1e-12)

	candidates, truncated, consumed := querystore.ReduceSemanticCandidates("vault", spaceID, neighbors[next:], 1, eligible, nil)
	require.Len(t, candidates, 1)
	assert.Equal(t, int64(43), candidates[0].NodeID)
	assert.False(t, truncated)
	assert.Equal(t, len(neighbors), next+consumed)

	candidates, truncated, consumed = querystore.ReduceSemanticCandidates("vault", spaceID, neighbors, 1, eligible,
		map[int64]struct{}{42: {}})
	require.Len(t, candidates, 1)
	assert.Equal(t, int64(43), candidates[0].NodeID, "previously selected chunks cannot consume a refill page")
	assert.False(t, truncated)
	assert.Equal(t, len(neighbors), consumed)
}

func TestAcquireSemanticSearchAuthorityUnavailableBindings(t *testing.T) {
	t.Parallel()
	s, _, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	for _, tc := range []struct {
		name, profile, binding string
		want                   error
	}{
		{name: "unknown binding", profile: profile.Fingerprint, binding: "missing", want: corestore.ErrNotFound},
		{name: "unprocessed profile", profile: strings.Repeat("f", 64), binding: "optional", want: processingstore.ErrVectorIndexUnavailable},
		{name: "unbuilt vector space", profile: profile.Fingerprint, binding: "optional", want: processingstore.ErrVectorIndexUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.AcquireSemanticSearchAuthority(t.Context(), tc.profile,
				tc.binding, "reader", time.Now().UTC(), time.Minute, querystore.SearchOptions{})
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func checkAcquireSemanticSearchAuthorityUsesStoredDescriptor(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID,
			InputKind: record.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	_, err := s.AcquireSemanticSearchAuthority(t.Context(), profile.Fingerprint,
		record.BindingID, "unindexed-reader", time.Now().UTC(), time.Minute, querystore.SearchOptions{})
	require.ErrorIs(t, err, processingstore.ErrVectorIndexUnavailable)
	source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.NoError(t, err)
	stored := semanticIndexFixture(t, s, record, source, time.Now().UTC())

	now := time.Now().UTC()
	authority, err := s.AcquireSemanticSearchAuthority(t.Context(), profile.Fingerprint,
		record.BindingID, "retrieval-test", now, time.Minute, querystore.SearchOptions{MIMEType: "application/pdf"})
	require.NoError(t, err)
	assert.Equal(t, record.VectorSpace.Descriptor, authority.VectorSpace.Descriptor)
	assert.False(t, authority.BindingRequired)
	require.Len(t, authority.ANNRows, 1)
	assert.Equal(t, record.VectorSet.ID, authority.ANNRows[0].SetID)
	assert.Equal(t, versionID, authority.ANNRows[0].InputKey)
	assert.Equal(t, stored, authority.Lease.Generation)
	require.NotNil(t, authority.Opened)
	assert.Equal(t, stored.ID, authority.Opened.GenerationID())
	assert.Equal(t, stored.RowCount, authority.Opened.RowCount())
	require.NoError(t, s.ReleaseVectorIndexGeneration(t.Context(), authority.Lease.ID,
		authority.Lease.FencingToken, now))
	authority, err = s.AcquireSemanticSearchAuthority(t.Context(), profile.Fingerprint,
		record.BindingID, "whole-space-reader", now, time.Minute, querystore.SearchOptions{})
	require.NoError(t, err)
	assert.True(t, authority.WholeSpace)
	assert.Nil(t, authority.ANNRows)
	require.NoError(t, s.ReleaseVectorIndexGeneration(t.Context(), authority.Lease.ID,
		authority.Lease.FencingToken, now))

	authority, err = s.AcquireSemanticSearchAuthority(t.Context(), profile.Fingerprint,
		record.BindingID, "reader", now, time.Minute, querystore.SearchOptions{
			ContentVersionIDs: []string{"123e4567-e89b-42d3-a456-426614174001"},
		})
	require.NoError(t, err)
	assert.NotNil(t, authority.ANNRows)
	assert.Empty(t, authority.ANNRows, "excluded versions must not enter vector scoring")
	require.NoError(t, s.ReleaseVectorIndexGeneration(t.Context(), authority.Lease.ID,
		authority.Lease.FencingToken, now))
}

func checkSearchExplainedLexicalCandidatesCitesActiveRenditionSegment(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID,
		strings.Repeat("x", 2048)+" mercury bounded evidence excerpt")
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	generation, err := s.StageLexicalGeneration(t.Context(), storetest.HashVectorIndexTest("e9-lexical"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: storetest.EmbeddingCatalogTime}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: storetest.EmbeddingCatalogTime}, generation.ID))

	candidates, truncated, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", 10, querystore.SearchOptions{}, false)
	require.NoError(t, err)
	assert.False(t, truncated)
	require.Len(t, candidates, 1)
	assert.Equal(t, build.ID, candidates[0].BuildID)
	assert.Equal(t, build.LexicalSegments[0].ID, candidates[0].SegmentID)
	assert.Contains(t, candidates[0].Excerpt, "mercury")
	assert.LessOrEqual(t, len([]rune(candidates[0].Excerpt)), querystore.MaxExplainedSearchExcerptRunes)
	assert.Equal(t, versions[0], candidates[0].Node.CurrentVersionID)
	requested := []querystore.SearchCandidateIdentity{{NodeID: candidates[0].Node.ID, ContentVersionID: versions[0],
		Evidence: []querystore.SearchEvidenceIdentity{{NodeID: candidates[0].Node.ID, ContentVersionID: versions[0],
			Kind: "rendition_segment", BuildID: build.ID, SegmentID: build.LexicalSegments[0].ID}}}}
	revalidated, err := s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Len(t, revalidated.Candidates, 1)
	requested[0].Evidence[0].SegmentID += "-missing"
	revalidated, err = s.RevalidateSearchCandidates(t.Context(), requested, querystore.SearchOptions{}, "", "")
	require.NoError(t, err)
	require.Empty(t, revalidated.Candidates)
	t.Run("image interpretation", func(t *testing.T) {
		s := open(t)
		storetest.SeedRenditionCatalogVersions(t, s)
		node, err := s.CreateFile(t.Context(), s.RootID(), "synthetic-image.jpg", storetest.CatalogSourceHash, 20, "image/jpeg")
		require.NoError(t, err)
		profile := storetest.CatalogProcessingProfileWith(t, false, func(p *document.ProcessingProfileV1) {
			p.Rendition.AdapterContract = document.ImageUnderstandingAdapterContract
			p.Rendition.Descriptor.ID = document.ImageUnderstandingProviderID
		})
		build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "SAVE\nNOW\nR and D \\&amp; partners")
		build.Units[0].HeadingPath = []string{document.ImageUnderstandingHeading, "Visible text (best-effort transcription)"}
		build.Units[0].Locator = document.EvidenceLocatorV1{Kind: document.EvidenceLocatorGeneric, IndexOrigin: document.EvidenceIndexOriginNone, Name: "synthetic-vision"}
		build.Completeness = document.EvidenceDegradedProvenance
		receipt, err := json.Marshal(document.RenditionReceipt{ProviderID: document.ImageUnderstandingProviderID, DescriptorFingerprint: storetest.FakeHash("a3"), PolicyFingerprint: storetest.TestSHA256([]byte("policy")), RenditionRequestFingerprint: profile.RenditionRequestFingerprint, AuthorizationFingerprint: storetest.TestSHA256([]byte("authorization")), SourceSHA256: storetest.CatalogSourceHash, OperationID: "synthetic-operation", StartedAt: storetest.EmbeddingCatalogTime, CompletedAt: storetest.EmbeddingCatalogTime, Usage: document.RenditionUsage{Requests: 1, InputBytes: 20, Units: 1}})
		require.NoError(t, err)
		build.ProviderReceipt = receipt
		require.NoError(t, s.StageRenditionBuild(t.Context(), build))
		generation, err := s.StageLexicalGeneration(t.Context(), storetest.HashVectorIndexTest("image-lexical"))
		require.NoError(t, err)
		attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
		require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment, corestore.RenditionHeadRecord{ContentVersionID: node.CurrentVersionID, ProcessingProfileFingerprint: profile.Fingerprint, AttachmentID: attachment.ID, PublishedAt: storetest.EmbeddingCatalogTime}, generation.ID))
		candidates, _, err := s.SearchExplainedLexicalCandidates(t.Context(), "partners", 10, querystore.SearchOptions{}, false)
		require.NoError(t, err)
		require.Len(t, candidates, 1)
		assert.Contains(t, candidates[0].Excerpt, document.ImageUnderstandingHeading+" / Visible text (best-effort transcription)")
		assert.Contains(t, candidates[0].Excerpt, "SAVE\nNOW\nR and D \\&amp; partners")
	})
}

func checkSearchExplainedLexicalCandidatesIncludesNamePath(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	docs, err := s.Mkdir(t.Context(), s.RootID(), "docs")
	require.NoError(t, err)
	_, err = s.Mkdir(t.Context(), s.RootID(), "alpha-folder")
	require.NoError(t, err)
	_, err = s.CreateFile(t.Context(), docs.ID, "alpha.pdf", storetest.FakeHash("alpha"), 1, "application/pdf")
	require.NoError(t, err)

	candidates, truncated, err := s.SearchExplainedLexicalCandidates(t.Context(), "alpha", 10, querystore.SearchOptions{}, false)

	require.NoError(t, err)
	assert.False(t, truncated)
	require.Len(t, candidates, 1)
	assert.Equal(t, "/docs/alpha.pdf", candidates[0].Path)
}

func TestExplainedLexicalRankTiesAtPageBoundary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := storetest.New(t)
	dir := storetest.MustDir(t, s, s.RootID(), "folder")
	file := func(parent int64, name, hash string) corestore.Node {
		return storetest.MustFile(t, s, parent, name, storetest.FakeHash(hash), 16, "text/plain")
	}
	first := file(dir.ID, "same.txt", "01")
	second := file(s.RootID(), "same.txt", "02")
	name := file(s.RootID(), "mercury.txt", "03")
	alpha := file(s.RootID(), "alpha.txt", "04")
	best := file(s.RootID(), "zulu.txt", "05")
	last := file(s.RootID(), "aardvark.txt", "06")
	// Insert the tied rows in reverse order by name, then by node ID.
	for _, node := range []corestore.Node{second, first, name, alpha} {
		storetest.SeedCachedPlainText(t, s, node.BlobHash, "mercury first")
	}
	storetest.SeedCachedPlainText(t, s, best.BlobHash, "mercury")
	storetest.SeedCachedPlainText(t, s, last.BlobHash, "mercury with extra words")
	// Record a second extractor row on the same file so deduplication keeps the first match.
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: alpha.BlobHash, Extractor: "synthetic", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "mercury second",
	}))
	for _, published := range []bool{false, true} {
		if published {
			_, err := s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
		}
		for _, tc := range []struct {
			contentFirst bool
			limit        int
			want         []int64
			truncated    bool
		}{
			{false, 1, []int64{name.ID}, true},
			{false, 4, []int64{name.ID, best.ID, alpha.ID, first.ID}, true},
			{true, 4, []int64{best.ID, alpha.ID, name.ID, first.ID}, true},
			{true, 5, []int64{best.ID, alpha.ID, name.ID, first.ID, second.ID}, true},
			{false, 6, []int64{name.ID, best.ID, alpha.ID, first.ID, second.ID, last.ID}, false},
		} {
			hits, truncated, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", tc.limit, querystore.SearchOptions{}, tc.contentFirst)
			require.NoError(t, err)
			var ids []int64
			for _, hit := range hits {
				ids = append(ids, hit.Node.ID)
				switch hit.Node.ID {
				case alpha.ID:
					require.Equal(t, "mercury first", hit.Excerpt)
				case name.ID:
					require.Equal(t, tc.contentFirst, hit.Match == querystore.SearchMatchContent)
				}
			}
			require.Equal(t, tc.want, ids, "published=%t contentFirst=%t", published, tc.contentFirst)
			require.Equal(t, tc.truncated, truncated)
		}
		// A filename fills the page. Its own content must not signal another page,
		// while a distinct match behind it must still report truncation.
		opts := querystore.SearchOptions{ContentVersionIDs: []string{name.CurrentVersionID}}
		hits, truncated, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", 1, opts, false)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.Equal(t, querystore.SearchMatchName, hits[0].Match)
		require.False(t, truncated)
		opts.ContentVersionIDs = append(opts.ContentVersionIDs, last.CurrentVersionID)
		_, truncated, err = s.SearchExplainedLexicalCandidates(ctx, "mercury", 1, opts, false)
		require.NoError(t, err)
		require.True(t, truncated)
	}
	// Exercise the unfiltered streaming path when a filename fills the page and
	// its own content is the highest-ranked content row ahead of another file.
	s2 := storetest.New(t)
	topName := storetest.MustFile(t, s2, s2.RootID(), "mercury.txt", storetest.FakeHash("61"), 16, "text/plain")
	other := storetest.MustFile(t, s2, s2.RootID(), "other.txt", storetest.FakeHash("62"), 16, "text/plain")
	storetest.SeedCachedPlainText(t, s2, topName.BlobHash, "mercury")
	storetest.SeedCachedPlainText(t, s2, other.BlobHash, "mercury with extra words")
	for _, published := range []bool{false, true} {
		if published {
			_, err := s2.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
		}
		hits, truncated, err := s2.SearchExplainedLexicalCandidates(ctx, "mercury", 1, querystore.SearchOptions{}, false)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.Equal(t, topName.ID, hits[0].Node.ID)
		require.True(t, truncated, "published=%t", published)
	}
}

func TestFilteredLexicalStreamMatchesSQLOrder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := storetest.New(t)
	tag := storetest.MustTag(t, s, "project")
	var versions []string
	// Exclude the two strongest hits. Insert the next three in reverse
	// name order at the same rank, with two competing excerpts per file.
	for i := range 40 {
		mime := "text/plain"
		if i == 0 {
			mime = "text/markdown"
		}
		node := storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("report-%02d.txt", 40-i), fmt.Sprintf("%064x", i+1), 16, mime)
		versions = append(versions, node.CurrentVersionID)
		if i != 1 {
			storetest.MustAssignTag(t, s, tag.ID, node.ID, node.Revision)
		}
		length := i
		if i >= 2 && i <= 4 {
			length = 2
		}
		body := strings.Repeat(" item", length)
		storetest.SeedCachedPlainText(t, s, node.BlobHash, "mercury first"+body)
		require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
			BlobHash: node.BlobHash, Extractor: "synthetic", ExtractorVersion: 1,
			Status: processingstore.ExtractionOK, Text: "mercury second" + body,
		}))
	}
	opts := querystore.SearchOptions{TagID: tag.ID, MIMEType: "text/plain"}
	// A fence containing every version forces SQL sorting without changing eligibility.
	fenced := opts
	fenced.ContentVersionIDs = versions
	for _, published := range []bool{false, true} {
		if published {
			_, err := s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
		}
		for _, limit := range []int{1, 3, 5} {
			want, more, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", limit, fenced, false)
			require.NoError(t, err)
			require.Len(t, want, limit)
			require.True(t, more)
			page, truncated, err := s.SearchPageWithOptions(ctx, "mercury", limit, opts)
			require.NoError(t, err)
			require.Len(t, page, limit)
			require.Equal(t, more, truncated)
			hits, truncated, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", limit, opts, false)
			require.NoError(t, err)
			require.Equal(t, more, truncated)
			require.Equal(t, want, hits)
			for i, hit := range page {
				require.Equal(t, want[i].Node.ID, hit.Node.ID)
			}
		}
	}
}

func TestExplainedLexicalLargeTieKeepsDistinctFiles(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	// Insert the winners last. The first file by name also matches by
	// filename, and each file has two equally ranked excerpts.
	for i := 20; i >= 0; i-- {
		name := fmt.Sprintf("report-%02d.txt", i)
		if i == 0 {
			name = "mercury.txt"
		}
		node := storetest.MustFile(t, s, s.RootID(), name, fmt.Sprintf("%064x", i+1), 16, "text/plain")
		storetest.SeedCachedPlainText(t, s, node.BlobHash, "mercury first")
		require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
			BlobHash: node.BlobHash, Extractor: "synthetic", ExtractorVersion: 1,
			Status: processingstore.ExtractionOK, Text: "mercury second",
		}))
	}
	hits, truncated, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", 3, querystore.SearchOptions{}, false)
	require.NoError(t, err)
	require.True(t, truncated)
	require.Len(t, hits, 3)
	require.Equal(t, "mercury.txt", hits[0].Node.Name)
	require.Equal(t, "report-01.txt", hits[1].Node.Name)
	require.Equal(t, "report-02.txt", hits[2].Node.Name)
	require.Equal(t, "mercury first", hits[1].Excerpt)
}

func TestExplainedLexicalTiedBuildsAndSegments(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	var selected []querystore.SearchSelectedBuild
	// Publish the greater build ID first. Within each build the smaller
	// segment ID also comes second, followed by a lower-ranked duplicate.
	winningSegment := "lexical_segment_" + storetest.FakeHash("40")
	for i, id := range []string{storetest.CatalogBuildReplacement, storetest.CatalogBuildID} {
		profile := storetest.CatalogProcessingProfile(t, i == 0)
		build := storetest.LexicalSearchBuild(s, profile, id, "mercury second")
		winner := build.LexicalSegments[0]
		winner.ID, winner.Order, winner.Text = winningSegment, 1, "mercury first"
		winner.CharEnd, winner.Checksum = len(winner.Text), storetest.TestSHA256([]byte(winner.Text))
		later := winner
		later.ID, later.Order, later.Text = "lexical_segment_"+storetest.FakeHash("39"), 2, "mercury with more text"
		later.CharEnd, later.Checksum = len(later.Text), storetest.TestSHA256([]byte(later.Text))
		build.LexicalSegments = append(build.LexicalSegments, winner, later)
		require.NoError(t, s.StageRenditionBuild(ctx, build))
		require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
			ID: storetest.TestSHA256([]byte(id)), VaultID: s.VaultID(), ContentVersionID: versions[0],
			BuildID: id, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
		}))
		selected = append(selected, querystore.SearchSelectedBuild{ContentVersionID: versions[0], BuildID: id})
	}
	for _, tc := range []struct {
		builds    []querystore.SearchSelectedBuild
		limit     int
		want      []string
		truncated bool
	}{
		{nil, 1, []string{storetest.CatalogBuildID}, false},
		{selected, 1, []string{storetest.CatalogBuildID}, true},
		{selected, 2, []string{storetest.CatalogBuildID, storetest.CatalogBuildReplacement}, false},
	} {
		opts := querystore.SearchOptions{SelectedBuilds: tc.builds}
		hits, truncated, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", tc.limit, opts, true)
		require.NoError(t, err)
		require.Equal(t, tc.truncated, truncated)
		require.Len(t, hits, len(tc.want))
		for i, hit := range hits {
			require.Equal(t, tc.want[i], hit.BuildID)
			require.Equal(t, winningSegment, hit.SegmentID)
			require.Equal(t, "mercury first", hit.Excerpt)
		}
	}
}

func checkSearchExplainedContentPathsFollowRankAndMoves(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	folder, err := s.MkdirAll(ctx, "/資料/reports")
	require.NoError(t, err)
	for _, file := range []struct {
		parent int64
		name   string
	}{
		{s.RootID(), "zulu.txt"},
		{folder.ID, "alpha.txt"},
		{s.RootID(), "middle.txt"},
	} {
		_, err := s.CreateFile(ctx, file.parent, file.name, storetest.FakeHash("a1"), 1, "text/plain")
		require.NoError(t, err)
	}
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: storetest.FakeHash("a1"), Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "mercury notes",
	}))
	for _, generation := range []bool{false, true} {
		if generation {
			_, err := s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
		}
		for _, first := range []bool{false, true} {
			hits, truncated, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", 2, querystore.SearchOptions{}, first)
			require.NoError(t, err)
			require.True(t, truncated)
			require.Len(t, hits, 2)
			require.Equal(t, "/資料/reports/alpha.txt", hits[0].Path)
			require.Equal(t, "/middle.txt", hits[1].Path)
		}
	}
	_, _, err = s.Move(ctx, folder.ID, s.RootID(), "moved", corestore.UnconditionalRev)
	require.NoError(t, err)
	hits, truncated, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", 3, querystore.SearchOptions{}, true)
	require.NoError(t, err)
	require.False(t, truncated)
	require.Len(t, hits, 3)
	require.Equal(t, "/moved/alpha.txt", hits[0].Path)
	require.Equal(t, "/middle.txt", hits[1].Path)
	require.Equal(t, "/zulu.txt", hits[2].Path)
}

func checkSearchPathsPreserveResultOrder(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	directory, err := s.MkdirAll(ctx, "/資料/reports")
	require.NoError(t, err)
	file, err := s.CreateFile(ctx, directory.ID, "summary.txt", storetest.FakeHash("summary"), 1, "text/plain")
	require.NoError(t, err)
	rootFile, err := s.CreateFile(ctx, s.RootID(), "summary.txt", storetest.FakeHash("root-summary"), 1, "text/plain")
	require.NoError(t, err)
	hits := []querystore.SearchHit{
		{Node: rootFile}, {Node: file}, {Node: directory},
		{Node: corestore.Node{ID: s.RootID()}}, {Node: file},
	}
	require.NoError(t, s.AddSearchPaths(ctx, hits))
	paths := make([]string, len(hits))
	for i, hit := range hits {
		paths[i] = hit.Path
	}
	require.Equal(t, []string{
		"/summary.txt", "/資料/reports/summary.txt", "/資料/reports",
		"/", "/資料/reports/summary.txt",
	}, paths)

	_, _, err = s.Move(ctx, directory.ID, s.RootID(), "renamed", corestore.UnconditionalRev)
	require.NoError(t, err)
	page, truncated, err := s.SearchPage(ctx, "summary", 10)
	require.NoError(t, err)
	require.False(t, truncated)
	require.Len(t, page, 2)
	require.Equal(t, "/renamed/summary.txt", page[0].Path)
	require.Equal(t, "/summary.txt", page[1].Path)

	require.ErrorIs(t, s.AddSearchPaths(ctx, []querystore.SearchHit{
		{Node: file}, {Node: corestore.Node{ID: -1}}, {Node: rootFile},
	}), corestore.ErrNotFound)
	require.NoError(t, s.AddSearchPaths(ctx, nil))
}

func checkSearchExplainedLexicalCandidatesBoundsLongNameExcerpt(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	name := "alpha-" + strings.Repeat("é", 9000) + ".pdf"
	_, err := s.CreateFile(t.Context(), s.RootID(), name, storetest.FakeHash("long-name"), 1, "application/pdf")
	require.NoError(t, err)

	candidates, _, err := s.SearchExplainedLexicalCandidates(t.Context(), "alpha", 10, querystore.SearchOptions{}, false)

	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, "/"+name, candidates[0].Path)
	assert.Equal(t, string([]rune(name)[:querystore.MaxExplainedSearchExcerptRunes]), candidates[0].Excerpt)
}

func checkSearchExplainedLexicalCandidatesRanksFilteredNamesBeforeLimit(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	docs, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)
	tag, err := s.CreateTag(ctx, "selected")
	require.NoError(t, err)
	for _, name := range []string{"tax c.pdf", "tax b.pdf", "tax tax tax.pdf"} {
		node, err := s.CreateFile(ctx, docs.ID, name, storetest.FakeHash(name), 1, "application/pdf")
		require.NoError(t, err)
		_, err = s.AssignTag(ctx, tag.ID, node.ID, node.Revision)
		require.NoError(t, err)
	}
	_, err = s.CreateFile(ctx, docs.ID, "tax tax tax tax tax tax.pdf", storetest.FakeHash("untagged"), 1, "application/pdf")
	require.NoError(t, err)
	// Higher-ranked matches outside the scope must not consume the page.
	outside, err := s.CreateFile(ctx, s.RootID(), "tax tax tax tax.pdf", storetest.FakeHash("outside"), 1, "application/pdf")
	require.NoError(t, err)
	text, err := s.CreateFile(ctx, docs.ID, "tax tax tax tax.txt", storetest.FakeHash("text"), 1, "text/plain")
	require.NoError(t, err)
	trashed, err := s.CreateFile(ctx, docs.ID, "tax tax tax tax tax.pdf", storetest.FakeHash("trashed"), 1, "application/pdf")
	require.NoError(t, err)
	for _, node := range []corestore.Node{outside, text, trashed} {
		_, err = s.AssignTag(ctx, tag.ID, node.ID, node.Revision)
		require.NoError(t, err)
	}
	_, _, err = s.Trash(ctx, trashed.ID, corestore.UnconditionalRev)
	require.NoError(t, err)

	candidates, truncated, err := s.SearchExplainedLexicalCandidates(ctx, "tax", 2,
		querystore.SearchOptions{TagID: tag.ID, UnderNodeID: docs.ID, MIMEType: "application/pdf"}, false)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	assert.True(t, truncated)
	assert.Equal(t, "/docs/tax tax tax.pdf", candidates[0].Path)
	assert.Equal(t, "/docs/tax b.pdf", candidates[1].Path)
}

func checkSearchFindsLiveNodesOnly(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()

	docs, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, docs.ID, "tax-return-2024.pdf", storetest.FakeHash("a1"), 1, "application/pdf")
	require.NoError(t, err)
	trashed, err := s.CreateFile(ctx, docs.ID, "tax-return-2019.pdf", storetest.FakeHash("b2"), 1, "application/pdf")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, trashed.ID, -1)
	require.NoError(t, err)

	hits, _, err := s.SearchPage(ctx, "tax", 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "tax-return-2024.pdf", hits[0].Node.Name)
	assert.Equal(t, "/docs/tax-return-2024.pdf", hits[0].Path)
	assert.Equal(t, querystore.SearchMatchName, hits[0].Match)
}

func checkSearchPrefixAndRename(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()

	f, err := s.CreateFile(ctx, s.RootID(), "insurance-policy.pdf", storetest.FakeHash("a1"), 1, "application/pdf")
	require.NoError(t, err)

	hits, _, err := s.SearchPage(ctx, "insur", 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)

	// Rename must update the index (FTS triggers).
	_, _, err = s.Move(ctx, f.ID, s.RootID(), "car-policy.pdf", -1)
	require.NoError(t, err)
	hits, _, err = s.SearchPage(ctx, "insur", 0)
	require.NoError(t, err)
	assert.Empty(t, hits)
	hits, _, err = s.SearchPage(ctx, "car", 0)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
}

func checkSearchPreparedWordsAndPhrases(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	words, err := s.Mkdir(t.Context(), s.RootID(), "words")
	require.NoError(t, err)
	stops, err := s.Mkdir(t.Context(), s.RootID(), "stops")
	require.NoError(t, err)
	for _, group := range []struct {
		parent int64
		names  []string
	}{
		{words.ID, []string{"invoice.pdf", "tax 2026.pdf", "tax draft 2026.pdf", "2026 tax.pdf", "case.pdf", "cased.pdf", "casing.pdf", "cases.pdf", "casework.pdf", "cash.pdf", "李·明.pdf", "café-receipt.pdf"}},
		{stops.ID, []string{"who.pdf", "who when.pdf", "what's.pdf", "what's when.pdf", "the report.pdf", "the and.pdf", "tax.pdf", "of to and.pdf", "of to.pdf", "tax value.pdf", "the of.pdf"}},
	} {
		for _, name := range group.names {
			_, err := s.CreateFile(t.Context(), group.parent, name, storetest.FakeHash(name), 1, "application/pdf")
			require.NoError(t, err)
		}
	}
	content, err := s.CreateFile(t.Context(), words.ID, "memo.txt", storetest.FakeHash("bc"), 4, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: content.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "Refunds take five days."}))
	for _, tc := range []struct {
		query  string
		parent int64
		want   []string
		terms  []string
	}{
		{"the invoices", 0, []string{"invoice.pdf"}, []string{"invoices"}},
		{"invoice.pdf", 0, []string{"invoice.pdf"}, []string{"invoice.pdf"}},
		{"明", 0, []string{"李·明.pdf"}, []string{"明"}},
		{"cafe", 0, []string{"café-receipt.pdf"}, []string{"cafe"}},
		{"the invoice absent", 0, nil, []string{"invoice", "absent"}},
		{`"tax 2026"`, 0, []string{"tax 2026.pdf"}, []string{`"tax 2026"`}},
		{`«who» when`, stops.ID, []string{"who when.pdf"}, []string{"when", `"who"`}},
		{`"tax 2026" absent`, 0, nil, []string{"absent", `"tax 2026"`}},
		{`"the invoices`, 0, nil, []string{`"the`, "invoices"}},
		{"the refunds", 0, []string{"memo.txt"}, []string{"refunds"}},
		{"When are the refunds?", 0, []string{"memo.txt"}, []string{"refunds"}},
		{`"refunds take"`, 0, []string{"memo.txt"}, []string{`"refunds take"`}},
		{`"who" when`, stops.ID, []string{"who when.pdf"}, []string{"when", `"who"`}},
		{`"what's" when`, stops.ID, []string{"what's when.pdf"}, []string{"when", `"what's"`}},
		{`"what’s" when`, stops.ID, []string{"what's when.pdf"}, []string{"when", `"what’s"`}},
		{`"who" the`, stops.ID, []string{"who.pdf", "who when.pdf"}, []string{`"who"`}},
		{`"the" and`, stops.ID, []string{"the and.pdf"}, []string{"and", `"the"`}},
		{`"the +" and`, stops.ID, []string{"the and.pdf"}, []string{"and", `"the +"`}},
		{`"the report" and`, stops.ID, []string{"the report.pdf"}, []string{`"the report"`}},
		{`"the" and absent`, stops.ID, nil, []string{"absent", `"the"`}},
		{`"tax" and`, stops.ID, []string{"tax.pdf", "tax value.pdf"}, []string{`"tax"`}},
		{`"of to" and`, stops.ID, []string{"of to and.pdf"}, []string{"and", `"of to"`}},
		{`"of-to" and`, stops.ID, []string{"of to and.pdf"}, []string{"and", `"of-to"`}},
		{`"tax-value" and`, stops.ID, []string{"tax value.pdf"}, []string{`"tax-value"`}},
		{`"the" "of"`, stops.ID, []string{"the of.pdf"}, []string{`"the"`, `"of"`}},
		{`"the" "of" and`, stops.ID, nil, []string{"and", `"the"`, `"of"`}},
	} {
		hits, _, err := s.SearchPageWithOptions(t.Context(), tc.query, 20, querystore.SearchOptions{UnderNodeID: tc.parent})
		require.NoError(t, err)
		var names []string
		for _, hit := range hits {
			names = append(names, hit.Node.Name)
		}
		if s.PostgresSchema != "" {
			require.ElementsMatch(t, tc.want, names, tc.query) // Native relevance scores differ; membership does not.
		} else {
			require.Equal(t, tc.want, names, tc.query)
		}
		require.Equal(t, tc.terms, querystore.SearchRequiredTerms(tc.query), tc.query)
	}
	hits, _, err := s.SearchPage(t.Context(), "cases", 20)
	require.NoError(t, err)
	var names []string
	for _, hit := range hits {
		names = append(names, hit.Node.Name)
	}
	require.ElementsMatch(t, []string{"case.pdf", "cased.pdf", "casing.pdf", "cases.pdf"}, names)
	for _, query := range []string{"case cases", "cases case"} {
		hits, _, err := s.SearchPage(t.Context(), query, 20)
		require.NoError(t, err)
		var names []string
		for _, hit := range hits {
			names = append(names, hit.Node.Name)
		}
		require.ElementsMatch(t, []string{"case.pdf", "cased.pdf", "casing.pdf", "cases.pdf", "casework.pdf"}, names, query)
	}
}

func checkSearchSurvivesOperatorInput(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	_, err := s.CreateFile(ctx, s.RootID(), "a.txt", storetest.FakeHash("a1"), 1, "text/plain")
	require.NoError(t, err)

	// FTS operator syntax in user input must not error.
	for _, q := range []string{`"unbalanced`, `AND OR NOT`, `a*b(c)`} {
		_, _, err := s.SearchPage(ctx, q, 0)
		assert.NoError(t, err, q)
	}
}

func TestSearchRanksMoreRelevantFirst(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	// Create two files: one with term frequency 3, one with frequency 1.
	// BM25 ranking should place the higher-frequency match first. The
	// less-relevant name is inserted FIRST so unordered rowid/scan order
	// disagrees with rank order — dropping the ORDER BY fails this test.
	_, err := s.CreateFile(ctx, s.RootID(), "tax report.pdf", storetest.FakeHash("b2"), 1, "application/pdf")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "tax tax tax.pdf", storetest.FakeHash("a1"), 1, "application/pdf")
	require.NoError(t, err)

	hits, _, err := s.SearchPage(ctx, "tax", 0)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.Equal(t, "tax tax tax.pdf", hits[0].Node.Name)
	assert.Equal(t, "tax report.pdf", hits[1].Node.Name)
}

func checkSearchTieBreaksByName(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()

	// Same token count and term frequency → equal BM25 rank. Insert in
	// reverse name order so unordered scan order disagrees with the name
	// tie-break — dropping the secondary ORDER BY fails this test.
	_, err := s.CreateFile(ctx, s.RootID(), "tax c.pdf", storetest.FakeHash("c3"), 1, "application/pdf")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "tax b.pdf", storetest.FakeHash("b2"), 1, "application/pdf")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "tax a.pdf", storetest.FakeHash("a1"), 1, "application/pdf")
	require.NoError(t, err)

	hits, _, err := s.SearchPage(ctx, "tax", 0)
	require.NoError(t, err)
	require.Len(t, hits, 3)
	assert.Equal(t, "tax a.pdf", hits[0].Node.Name)
	assert.Equal(t, "tax b.pdf", hits[1].Node.Name)
	assert.Equal(t, "tax c.pdf", hits[2].Node.Name)
}

func checkSearchPageReportsTruncation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	for i, name := range []string{"report-a.pdf", "report-b.pdf", "report-c.pdf"} {
		_, err := s.CreateFile(ctx, s.RootID(), name, storetest.FakeHash(string(rune('a'+i))), 1, "application/pdf")
		require.NoError(t, err)
	}

	hits, truncated, err := s.SearchPage(ctx, "report", 2)
	require.NoError(t, err)
	assert.Len(t, hits, 2)
	assert.True(t, truncated)

	hits, truncated, err = s.SearchPage(ctx, "report", 3)
	require.NoError(t, err)
	assert.Len(t, hits, 3)
	assert.False(t, truncated)
}

func checkSearchPageFiltersNameAndContentMatchesByTag(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "taxes")
	require.NoError(t, err)

	hits, truncated, err := s.SearchPageWithOptions(ctx, "quarterly", 10, querystore.SearchOptions{TagID: tag.ID})
	require.NoError(t, err)
	assert.Empty(t, hits, "an existing tag with no assignments is a valid search scope")
	assert.False(t, truncated)

	nameMatch, err := s.CreateFile(
		ctx, s.RootID(), "quarterly-return.pdf", storetest.FakeHash("a1"), 4, "application/pdf",
	)
	require.NoError(t, err)
	contentMatch, err := s.CreateFile(
		ctx, s.RootID(), "notes.md", storetest.FakeHash("b2"), 4, "text/markdown",
	)
	require.NoError(t, err)
	untagged, err := s.CreateFile(
		ctx, s.RootID(), "quarterly-draft.pdf", storetest.FakeHash("c3"), 4, "application/pdf",
	)
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, nameMatch.ID, nameMatch.Revision)
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, contentMatch.ID, contentMatch.Revision)
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: contentMatch.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "quarterly tax notes",
	}))

	hits, truncated, err = s.SearchPageWithOptions(
		ctx, "quarterly", 10, querystore.SearchOptions{TagID: tag.ID},
	)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.False(t, truncated)
	assert.Equal(t, nameMatch.ID, hits[0].Node.ID)
	assert.Equal(t, querystore.SearchMatchName, hits[0].Match)
	assert.Equal(t, contentMatch.ID, hits[1].Node.ID)
	assert.Equal(t, querystore.SearchMatchContent, hits[1].Match)
	assert.NotEqual(t, untagged.ID, hits[0].Node.ID)
	assert.NotEqual(t, untagged.ID, hits[1].Node.ID)

	candidates, truncated, err := s.SearchExplainedLexicalCandidates(
		ctx, "quarterly", 10, querystore.SearchOptions{TagID: tag.ID}, false,
	)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	assert.False(t, truncated)
	assert.Equal(t, nameMatch.ID, candidates[0].Node.ID)
	assert.Equal(t, contentMatch.ID, candidates[1].Node.ID)

	hits, truncated, err = s.SearchPageWithOptions(
		ctx, "quarterly", 1, querystore.SearchOptions{TagID: tag.ID},
	)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
	assert.True(t, truncated)

	for _, id := range []string{"11111111-1111-4111-8111-111111111111", "not-a-uuid"} {
		_, _, err = s.SearchPageWithOptions(ctx, "quarterly", 10, querystore.SearchOptions{TagID: id})
		require.ErrorIs(t, err, corestore.ErrNotFound)
	}
}

func checkSearchPageFiltersCurrentMediaTypeWithParameters(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "reviewed")
	require.NoError(t, err)
	nameMatch, err := s.CreateFile(
		ctx, s.RootID(), "quarterly-return.txt", storetest.FakeHash("d4"), 4, "text/plain",
	)
	require.NoError(t, err)
	contentMatch, err := s.CreateFile(
		ctx, s.RootID(), "notes.bin", storetest.FakeHash("e5"), 4, "text/plain; charset=utf-8",
	)
	require.NoError(t, err)
	untaggedText, err := s.CreateFile(
		ctx, s.RootID(), "quarterly-draft.txt", storetest.FakeHash("f6"), 4, "text/plain; charset=us-ascii",
	)
	require.NoError(t, err)
	_, err = s.CreateFile(
		ctx, s.RootID(), "quarterly-scan.pdf", storetest.FakeHash("a7"), 4, "application/pdf",
	)
	require.NoError(t, err)
	_, err = s.Mkdir(ctx, s.RootID(), "quarterly-folder")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, nameMatch.ID, nameMatch.Revision)
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, contentMatch.ID, contentMatch.Revision)
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: contentMatch.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "quarterly notes",
	}))

	hits, truncated, err := s.SearchPageWithOptions(
		ctx, "quarterly", 10, querystore.SearchOptions{MIMEType: "TEXT/PLAIN"},
	)
	require.NoError(t, err)
	assert.False(t, truncated)
	require.Len(t, hits, 3)
	assert.Equal(t, untaggedText.ID, hits[0].Node.ID)
	assert.Equal(t, nameMatch.ID, hits[1].Node.ID)
	assert.Equal(t, contentMatch.ID, hits[2].Node.ID)
	assert.Equal(t, querystore.SearchMatchContent, hits[2].Match)

	hits, _, err = s.SearchPageWithOptions(ctx, "quarterly", 10, querystore.SearchOptions{
		TagID: tag.ID, MIMEType: "text/plain",
	})
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.Equal(t, nameMatch.ID, hits[0].Node.ID)
	assert.Equal(t, contentMatch.ID, hits[1].Node.ID)

	_, _, err = s.SearchPageWithOptions(
		ctx, "quarterly", 10, querystore.SearchOptions{MIMEType: "text/plain; charset=utf-8"},
	)
	require.ErrorContains(t, err, "must not include parameters")
	_, _, err = s.SearchPageWithOptions(
		ctx, "quarterly", 10, querystore.SearchOptions{MIMEType: "not a media type"},
	)
	require.ErrorContains(t, err, "is invalid")
	_, _, err = s.SearchPageWithOptions(
		ctx, "quarterly", 10, querystore.SearchOptions{MIMEType: "text/*"},
	)
	require.ErrorContains(t, err, "must not contain wildcards")
}

func checkSearchPageFiltersDescendantsByStableDirectory(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	scope, err := s.Mkdir(ctx, s.RootID(), "quarterly")
	require.NoError(t, err)
	nested, err := s.Mkdir(ctx, scope.ID, "2026")
	require.NoError(t, err)
	insidePDF, err := s.CreateFile(
		ctx, scope.ID, "quarterly-a.pdf", storetest.FakeHash("b8"), 4, "application/pdf",
	)
	require.NoError(t, err)
	insideText, err := s.CreateFile(
		ctx, nested.ID, "quarterly-b.txt", storetest.FakeHash("c9"), 4, "text/plain",
	)
	require.NoError(t, err)
	outside, err := s.CreateFile(
		ctx, s.RootID(), "quarterly-c.pdf", storetest.FakeHash("da"), 4, "application/pdf",
	)
	require.NoError(t, err)
	tag, err := s.CreateTag(ctx, "reviewed")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, insidePDF.ID, insidePDF.Revision)
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, outside.ID, outside.Revision)
	require.NoError(t, err)

	hits, truncated, err := s.SearchPageWithOptions(
		ctx, "quarterly", 10, querystore.SearchOptions{UnderNodeID: scope.ID},
	)
	require.NoError(t, err)
	assert.False(t, truncated)
	require.Len(t, hits, 2)
	assert.ElementsMatch(t, []int64{insidePDF.ID, insideText.ID},
		[]int64{hits[0].Node.ID, hits[1].Node.ID})
	for _, hit := range hits {
		assert.NotEqual(t, scope.ID, hit.Node.ID, "the selected directory is not its own descendant")
	}

	hits, _, err = s.SearchPageWithOptions(ctx, "quarterly", 10, querystore.SearchOptions{
		TagID: tag.ID, MIMEType: "application/pdf", UnderNodeID: scope.ID,
	})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, insidePDF.ID, hits[0].Node.ID)

	_, _, err = s.SearchPageWithOptions(
		ctx, "quarterly", 10, querystore.SearchOptions{UnderNodeID: insidePDF.ID},
	)
	require.ErrorIs(t, err, corestore.ErrNotDir)
	trashed, err := s.Mkdir(ctx, s.RootID(), "old-quarterly")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, trashed.ID, trashed.Revision)
	require.NoError(t, err)
	_, _, err = s.SearchPageWithOptions(
		ctx, "quarterly", 10, querystore.SearchOptions{UnderNodeID: trashed.ID},
	)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkSearchContentScopeFollowsMovedDirectories(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	scope, err := s.Mkdir(ctx, s.RootID(), "scope")
	require.NoError(t, err)
	branch, err := s.Mkdir(ctx, scope.ID, "branch")
	require.NoError(t, err)
	deep, err := s.Mkdir(ctx, branch.ID, "deep")
	require.NoError(t, err)
	file, err := s.CreateFile(ctx, deep.ID, "notes.txt", storetest.FakeHash("a1"), 4, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: file.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "quarterly notes",
	}))
	requested := []querystore.SearchCandidateIdentity{{NodeID: file.ID, ContentVersionID: file.CurrentVersionID,
		Evidence: []querystore.SearchEvidenceIdentity{{NodeID: file.ID, ContentVersionID: file.CurrentVersionID, Kind: "content_blob", BlobHash: file.BlobHash}}}}
	opts := querystore.SearchOptions{UnderNodeID: scope.ID}
	branch, err = s.NodeByID(ctx, branch.ID)
	require.NoError(t, err)
	for _, step := range []struct {
		parent int64
		path   string
	}{
		{scope.ID, "/scope/branch/deep/notes.txt"},
		{s.RootID(), ""},
		{scope.ID, "/scope/branch/deep/notes.txt"},
	} {
		branch, _, err = s.Move(ctx, branch.ID, step.parent, "branch", branch.Revision)
		require.NoError(t, err)
		hits, truncated, err := s.SearchPageWithOptions(ctx, "quarterly", 10, opts)
		require.NoError(t, err)
		require.False(t, truncated)
		explained, truncated, err := s.SearchExplainedLexicalCandidates(ctx, "quarterly", 10, opts, false)
		require.NoError(t, err)
		require.False(t, truncated)
		current, err := s.RevalidateSearchCandidates(ctx, requested, opts, "", "")
		require.NoError(t, err)
		if step.path == "" {
			require.Empty(t, hits)
			require.Empty(t, explained)
			require.Empty(t, current.Candidates)
			continue
		}
		require.Len(t, hits, 1)
		require.Equal(t, file.ID, hits[0].Node.ID)
		require.Equal(t, querystore.SearchMatchContent, hits[0].Match)
		require.Equal(t, step.path, hits[0].Path)
		require.Len(t, explained, 1)
		require.Equal(t, file.ID, explained[0].Node.ID)
		require.Equal(t, step.path, explained[0].Path)
		require.Len(t, current.Candidates, 1)
		require.Equal(t, file.ID, current.Candidates[0].NodeID)
		require.Equal(t, step.path, current.Candidates[0].Path)
	}
}

func checkSearchPageFiltersByModificationTime(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	old, err := s.CreateFile(
		ctx, s.RootID(), "quarterly-old.txt", storetest.FakeHash("eb"), 4, "text/plain",
	)
	require.NoError(t, err)
	nameMatch, err := s.CreateFile(
		ctx, s.RootID(), "quarterly-current.txt", storetest.FakeHash("fc"), 4, "text/plain",
	)
	require.NoError(t, err)
	contentMatch, err := s.CreateFile(
		ctx, s.RootID(), "notes.txt", storetest.FakeHash("0d"), 4, "text/plain",
	)
	require.NoError(t, err)
	boundary, err := s.CreateFile(
		ctx, s.RootID(), "quarterly-boundary.txt", storetest.FakeHash("1e"), 4, "text/plain",
	)
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: contentMatch.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "quarterly notes",
	}))
	for id, stamp := range map[int64]string{
		old.ID:          "2026-01-01T00:00:00.000000000Z",
		nameMatch.ID:    "2026-01-02T00:00:00.000000000Z",
		contentMatch.ID: "2026-01-02T12:00:00.000000000Z",
		boundary.ID:     "2026-01-03T00:00:00.000000000Z",
	} {
		_, err = s.DB.ExecContext(ctx, `UPDATE nodes SET modified_at=$1 WHERE id=$2`, stamp, id)
		require.NoError(t, err)
	}

	hits, truncated, err := s.SearchPageWithOptions(ctx, "quarterly", 10, querystore.SearchOptions{
		ModifiedSince:  "2026-01-01T19:00:00-05:00",
		ModifiedBefore: "2026-01-03T00:00:00Z",
	})
	require.NoError(t, err)
	assert.False(t, truncated)
	require.Len(t, hits, 2)
	assert.Equal(t, nameMatch.ID, hits[0].Node.ID)
	assert.Equal(t, querystore.SearchMatchName, hits[0].Match)
	assert.Equal(t, contentMatch.ID, hits[1].Node.ID)
	assert.Equal(t, querystore.SearchMatchContent, hits[1].Match)

	since, before, err := querystore.NormalizeSearchTimeBounds(
		"2026-01-01T19:00:00-05:00", "2026-01-03T01:00:00+01:00",
	)
	require.NoError(t, err)
	assert.Equal(t, "2026-01-02T00:00:00.000000000Z", since)
	assert.Equal(t, "2026-01-03T00:00:00.000000000Z", before)
	_, _, err = querystore.NormalizeSearchTimeBounds("yesterday", "")
	require.ErrorContains(t, err, "absolute RFC3339 timestamp")
	_, _, err = querystore.NormalizeSearchTimeBounds(
		"2026-01-03T00:00:00Z", "2026-01-03T00:00:00Z",
	)
	require.ErrorContains(t, err, "must be earlier")
}

func checkSearchPageAllowsOnlyBoundedQuerylessFilters(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "briefing")
	require.NoError(t, err)
	old, err := s.CreateFile(ctx, s.RootID(), "old.txt", storetest.FakeHash("queryless-old"), 1, "text/plain")
	require.NoError(t, err)
	newer, err := s.CreateFile(ctx, s.RootID(), "new.txt", storetest.FakeHash("queryless-new"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "outside.txt", storetest.FakeHash("queryless-outside"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, newer.ID, newer.Revision)
	require.NoError(t, err)
	for id, stamp := range map[int64]string{
		old.ID:   "2026-01-01T00:00:00.000000000Z",
		newer.ID: "2026-01-03T00:00:00.000000000Z",
	} {
		_, err = s.DB.ExecContext(ctx, `UPDATE nodes SET modified_at=$1 WHERE id=$2`, stamp, id)
		require.NoError(t, err)
	}
	hits, truncated, err := s.SearchPageWithOptions(ctx, "", 10, querystore.SearchOptions{TagID: tag.ID})
	require.NoError(t, err)
	require.False(t, truncated)
	require.Len(t, hits, 1)
	assert.Equal(t, newer.ID, hits[0].Node.ID)
	assert.Equal(t, querystore.SearchMatchFilter, hits[0].Match)

	hits, truncated, err = s.SearchPageWithOptions(ctx, " ", 1, querystore.SearchOptions{
		ModifiedSince: "2026-01-01T00:00:00Z", ModifiedBefore: "2026-01-04T00:00:00Z",
	})
	require.NoError(t, err)
	assert.True(t, truncated)
	require.Len(t, hits, 1)
	assert.Equal(t, newer.ID, hits[0].Node.ID)
	assert.Equal(t, querystore.SearchMatchFilter, hits[0].Match)

	for _, opts := range []querystore.SearchOptions{
		{}, {MIMEType: "text/plain"}, {UnderNodeID: s.RootID()},
	} {
		_, _, err = s.SearchPageWithOptions(ctx, "", 10, opts)
		require.ErrorIs(t, err, querystore.ErrSearchQueryRequired)
	}
	_, _, err = s.SearchPageWithOptions(ctx, "", 10, querystore.SearchOptions{MIMEType: "not a media type"})
	require.ErrorContains(t, err, "is invalid")
	_, _, err = s.SearchPageWithOptions(ctx, "", 10, querystore.SearchOptions{ModifiedSince: "yesterday"})
	require.ErrorContains(t, err, "absolute RFC3339 timestamp")
}

func TestSearchFilterPagePathsAndTies(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "briefing")
	require.NoError(t, err)
	directory, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)
	nested, err := s.Mkdir(ctx, directory.ID, "nested")
	require.NoError(t, err)
	first, err := s.CreateFile(ctx, directory.ID, "same.txt", storetest.FakeHash("first"), 1, "text/plain")
	require.NoError(t, err)
	second, err := s.CreateFile(ctx, nested.ID, "same.txt", storetest.FakeHash("second"), 1, "text/plain")
	require.NoError(t, err)
	trashed, err := s.CreateFile(ctx, directory.ID, "trashed.txt", storetest.FakeHash("trashed"), 1, "text/plain")
	require.NoError(t, err)
	root, err := s.NodeByID(ctx, s.RootID())
	require.NoError(t, err)
	for _, node := range []corestore.Node{root, nested, first, second, trashed} {
		_, err = s.AssignTag(ctx, tag.ID, node.ID, -1)
		require.NoError(t, err)
	}
	_, _, err = s.Trash(ctx, trashed.ID, -1)
	require.NoError(t, err)
	_, err = s.DB.ExecContext(ctx, `UPDATE nodes SET modified_at=?`, "2026-01-01T00:00:00.000000000Z")
	require.NoError(t, err)

	opts := querystore.SearchOptions{TagID: tag.ID, ModifiedSince: "2026-01-01T00:00:00Z"}
	hits, truncated, err := s.SearchPageWithOptions(ctx, "", 2, opts)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.True(t, truncated)
	assert.Equal(t, nested.ID, hits[0].Node.ID)
	assert.Equal(t, "/docs/nested", hits[0].Path)
	assert.Equal(t, first.ID, hits[1].Node.ID)
	assert.Equal(t, "/docs/same.txt", hits[1].Path)

	hits, truncated, err = s.SearchPageWithOptions(ctx, "", 3, opts)
	require.NoError(t, err)
	require.Len(t, hits, 3)
	assert.False(t, truncated)
	assert.Equal(t, second.ID, hits[2].Node.ID)
	assert.Equal(t, "/docs/nested/same.txt", hits[2].Path)

	opts.UnderNodeID = nested.ID
	opts.MIMEType = "text/plain"
	hits, truncated, err = s.SearchPageWithOptions(ctx, "", 3, opts)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.False(t, truncated)
	assert.Equal(t, second.ID, hits[0].Node.ID)
	assert.Equal(t, "/docs/nested/same.txt", hits[0].Path)
}

func checkSearchContentFollowsStableNameMatches(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()

	nameMatch, err := s.CreateFile(
		ctx, s.RootID(), "quarterly-forecast.md", storetest.FakeHash("a1"), 5, "text/markdown",
	)
	require.NoError(t, err)
	bodyMatch, err := s.CreateFile(
		ctx, s.RootID(), "notes.md", storetest.FakeHash("b2"), 5, "text/markdown; charset=utf-8",
	)
	require.NoError(t, err)
	unsupported, err := s.CreateFile(
		ctx, s.RootID(), "scan.pdf", bodyMatch.BlobHash, 5, "application/pdf",
	)
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: nameMatch.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "unrelated body",
	}))
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: bodyMatch.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "quarterly forecast assumptions",
	}))

	hits, truncated, err := s.SearchPage(ctx, "quarterly", 10)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.False(t, truncated)
	assert.Equal(t, nameMatch.ID, hits[0].Node.ID)
	assert.Equal(t, querystore.SearchMatchName, hits[0].Match)
	assert.Equal(t, bodyMatch.ID, hits[1].Node.ID)
	assert.Equal(t, querystore.SearchMatchContent, hits[1].Match)
	assert.NotEqual(t, unsupported.ID, hits[1].Node.ID,
		"a shared blob does not make an unsupported current MIME searchable")

	// The same limit still returns the filename match first and truthfully
	// reports that a content match remains.
	hits, truncated, err = s.SearchPage(ctx, "quarterly", 1)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, nameMatch.ID, hits[0].Node.ID)
	assert.True(t, truncated)

	// Relabeling the current bytes with an unsupported MIME must revoke the
	// content match even though the immutable blob's derived text remains.
	_, _, err = s.ReplaceContent(
		ctx, bodyMatch.ID, bodyMatch.Revision, bodyMatch.BlobHash, bodyMatch.Size,
		"application/octet-stream",
	)
	require.NoError(t, err)
	hits, truncated, err = s.SearchPage(ctx, "quarterly", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.False(t, truncated)
	assert.Equal(t, nameMatch.ID, hits[0].Node.ID)
}

func TestSearchAttachmentEligibilityKeepsSharedBuildVersionScoped(t *testing.T) {
	t.Parallel()
	// Mutation caught: joining lexical rows to content by source hash or build
	// alone would let one attachment confer search visibility on another version.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "eligible mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("91"))
	require.NoError(t, err)

	first := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, first, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: first.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, generation.ID))

	hits, truncated, err := s.SearchPage(ctx, "mercury", 10)
	require.NoError(t, err)
	assert.False(t, truncated)
	require.Len(t, hits, 1)
	assert.Equal(t, versions[0], hits[0].Node.CurrentVersionID)
	assert.Equal(t, querystore.SearchMatchContent, hits[0].Match)

	secondProfile := storetest.CatalogProcessingProfile(t, true)
	second := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(),
		ContentVersionID: versions[1], BuildID: build.ID, Profile: secondProfile,
		AttachedAt: "2026-08-22T10:02:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, second, corestore.RenditionHeadRecord{
		ContentVersionID: versions[1], ProcessingProfileFingerprint: secondProfile.Fingerprint,
		AttachmentID: second.ID, PublishedAt: "2026-08-22T10:03:00.000000000Z",
	}, generation.ID))
	hits, _, err = s.SearchPageWithOptions(ctx, "mercury", 10, querystore.SearchOptions{MIMEType: "application/pdf"})
	require.NoError(t, err)
	require.Len(t, hits, 2, "independently headed attachments may share one vault-local build")
	assert.Equal(t, "synthetic-source-a.pdf", hits[0].Node.Name)
	assert.Equal(t, "synthetic-source-b.pdf", hits[1].Node.Name)

	secondNode, err := s.NodeByPath(ctx, "/synthetic-source-b.pdf")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, secondNode.ID, secondNode.Revision)
	require.NoError(t, err)
	hits, _, err = s.SearchPage(ctx, "mercury", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1, "a trashed attachment must not remain searchable")

	firstNode, err := s.NodeByPath(ctx, "/synthetic-source-a.pdf")
	require.NoError(t, err)
	_, _, err = s.ReplaceContent(
		ctx, firstNode.ID, firstNode.Revision, storetest.FakeHash("d9"), 7, "application/pdf",
	)
	require.NoError(t, err)
	hits, _, err = s.SearchPage(ctx, "mercury", 10)
	require.NoError(t, err)
	assert.Empty(t, hits, "an attachment to a historical source version must not serve")
}

func TestLexicalGenerationBuildFailureLeavesNoReadablePartialGeneration(t *testing.T) {
	t.Parallel()
	// Mutation caught: committing FTS rows before marking the generation
	// complete would leave a failed generation available to a later head flip.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstBuild := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "prior mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, firstBuild))
	firstGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("92"))
	require.NoError(t, err)
	firstAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: firstBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, firstAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: firstAttachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, firstGeneration.ID))

	secondBuild, _ := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("b3"), "replacement venus phrase",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, secondBuild))
	secondGenerationID := storetest.FakeHash("93")
	_, err = s.DB.ExecContext(t.Context(), `
		CREATE TRIGGER fail_lexical_generation_catalog
		BEFORE INSERT ON rendition_lexical_generations
		WHEN new.generation_id = '`+secondGenerationID+`'
		BEGIN SELECT RAISE(ABORT, 'injected failure after FTS build'); END`)
	require.NoError(t, err)

	_, err = s.StageLexicalGeneration(ctx, secondGenerationID)
	require.ErrorContains(t, err, "injected failure after FTS build")
	var partialRows int
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM rendition_lexical_index WHERE build_id=?`, secondBuild.ID,
	).Scan(&partialRows))
	assert.Zero(t, partialRows)
	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, firstGeneration, active)
	hits, _, err := s.SearchPage(ctx, "mercury", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	hits, _, err = s.SearchPage(ctx, "venus", 10)
	require.NoError(t, err)
	assert.Empty(t, hits)
}

func TestLexicalGenerationHeadFailureRollsBackAttachmentAndBothHeads(t *testing.T) {
	t.Parallel()
	// Mutation caught: publishing the attachment or rendition head outside the
	// lexical-head transaction would replace the prior serving state on failure.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstBuild := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "prior mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, firstBuild))
	firstGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("94"))
	require.NoError(t, err)
	firstAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: firstBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, firstAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: firstAttachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, firstGeneration.ID))

	secondBuild, secondVersion := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("b4"), "replacement venus phrase",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, secondBuild))
	secondGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("95"))
	require.NoError(t, err)
	secondAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.FakeHash("53"), VaultID: s.VaultID(), ContentVersionID: secondVersion,
		BuildID: secondBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:02:00.000000000Z",
	}
	_, err = s.DB.ExecContext(t.Context(), `
		CREATE TRIGGER fail_lexical_head_flip
		BEFORE UPDATE ON rendition_lexical_heads
		BEGIN SELECT RAISE(ABORT, 'injected failure before head flip'); END`)
	require.NoError(t, err)

	err = s.PublishRenditionAndLexicalHeads(ctx, secondAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: secondVersion, ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: secondAttachment.ID, PublishedAt: "2026-08-22T10:03:00.000000000Z",
	}, secondGeneration.ID)
	require.ErrorContains(t, err, "injected failure before head flip")

	view, err := s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, firstAttachment.ID, view.Attachment.ID)
	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, firstGeneration, active)
	var attachments int
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM rendition_attachments WHERE attachment_id=?`, secondAttachment.ID,
	).Scan(&attachments))
	assert.Zero(t, attachments)
	hits, _, err := s.SearchPage(ctx, "mercury", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	hits, _, err = s.SearchPage(ctx, "venus", 10)
	require.NoError(t, err)
	assert.Empty(t, hits)
}

func TestLexicalGenerationPublicationRejectsForbiddenArtifacts(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	buildProfile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, buildProfile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("9c"))
	require.NoError(t, err)

	attachmentProfile := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.RetentionDisclosure.RetainSanitizedMarkdown = false
	})
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: attachmentProfile,
		AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	err = s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: attachmentProfile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, generation.ID)
	require.ErrorContains(t, err, `artifact role "sanitized_markdown" is forbidden`)

	_, err = s.ActiveRendition(ctx, versions[0], attachmentProfile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.ActiveLexicalGeneration(ctx)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestLexicalGenerationPublicationRejectsGenerationMissingPublishedBuild(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstBuild := storetest.LexicalSearchBuild(s, profile, storetest.FakeHash("b7"), "first mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, firstBuild))
	staleGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("9d"))
	require.NoError(t, err)

	secondBuild, secondVersion := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("b8"), "second venus phrase",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, secondBuild))
	currentGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("9e"))
	require.NoError(t, err)
	secondAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: secondVersion,
		BuildID: secondBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, secondAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: secondVersion, ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: secondAttachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, currentGeneration.ID))

	firstAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: firstBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:02:00.000000000Z",
	}
	err = s.PublishRenditionAndLexicalHeads(ctx, firstAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: firstAttachment.ID, PublishedAt: "2026-08-22T10:03:00.000000000Z",
	}, staleGeneration.ID)
	require.ErrorContains(t, err, "does not cover published rendition build")

	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, currentGeneration, active)
	_, err = s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func lexicalPublicationPair(
	version, attachmentID string, profile processingstore.ProcessingProfileRecord, build processingstore.RenditionBuildRecord,
) querystore.RenditionPublicationPair {
	return querystore.RenditionPublicationPair{
		Attachment: processingstore.RenditionAttachmentRecord{
			ID: attachmentID, VaultID: build.VaultID, ContentVersionID: version,
			BuildID: build.ID, Profile: profile, AttachedAt: build.CompletedAt,
		},
		Head: corestore.RenditionHeadRecord{
			ContentVersionID: version, ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: attachmentID, PublishedAt: build.CompletedAt,
		},
	}
}

func checkPublishRenditionMigratesLegacyText(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	ctx := t.Context()
	s := open(t)
	failed := storetest.SeedLegacyMigrationRow(t, s, "retry.txt", "75", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "synthetic failure",
	})
	cached := storetest.MustFile(t, s, s.RootID(), "notes.txt", storetest.FakeHash("76"), 32, "text/plain")
	storetest.SeedCachedPlainText(t, s, cached.BlobHash, "legacyword")

	storetest.SeedRenditionCatalogArtifactBlobs(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	build, version := storetest.LexicalSearchReplacementBuild(t, s, profile, storetest.FakeHash("ab"), "supplied")
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	pair := lexicalPublicationPair(version, storetest.CatalogAttachmentFirst, profile, build)
	_, err := s.PublishRendition(ctx, pair.Attachment, pair.Head)
	require.NoError(t, err)

	hits, _, err := s.SearchPage(ctx, "legacyword", 10)
	require.NoError(t, err)
	if assert.Len(t, hits, 1) {
		assert.Equal(t, cached.CurrentVersionID, hits[0].Node.CurrentVersionID)
	}
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, failed, pending[0].BlobHash)
}

func TestLexicalExtensionRejectsCurrentHeadPastCutoff(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	publish := func(word, attachmentID string) (processingstore.RenditionBuildRecord, processingstore.LexicalGeneration) {
		t.Helper()
		build := storetest.LexicalSearchBuild(s, profile, storetest.TestSHA256([]byte(word)), word)
		require.NoError(t, s.StageRenditionBuild(ctx, build))
		pair := lexicalPublicationPair(versions[0], attachmentID, profile, build)
		generation, err := s.PublishRendition(ctx, pair.Attachment, pair.Head)
		require.NoError(t, err)
		lease, err := s.AcquireLexicalGeneration(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lease.Release()) })
		return build, generation
	}
	_, base := publish("mercury", storetest.FakeHash("50"))
	middle, candidate := publish("venus", storetest.CatalogAttachmentFirst)
	latest, _ := publish("mars", storetest.FakeHash("53"))

	// Simulate a lagging lexical pointer. The candidate extends the base,
	// but the first version still serves the build at ordinal three.
	storetest.MustExec(t, s.DB, `UPDATE rendition_lexical_heads SET generation_id=$1`, base.ID)
	other := lexicalPublicationPair(versions[1], storetest.CatalogAttachmentSecond, profile, middle)
	err := s.PublishRenditionAndLexicalHeads(ctx, other.Attachment, other.Head, candidate.ID)
	require.ErrorIs(t, err, photostore.ErrLexicalGenerationStale)
	require.ErrorContains(t, err, latest.ID)
	_, err = s.ActiveRendition(ctx, versions[1], profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	require.Equal(t, base, active)

	// Replacing the offending head leaves its attachment at the same
	// version and profile. Only the exact current attachment counts.
	replacement := lexicalPublicationPair(versions[0], storetest.CatalogAttachmentFirst, profile, middle)
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, replacement.Attachment, replacement.Head, candidate.ID))
	active, err = s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	require.Equal(t, candidate, active)
}

func TestEmailPDFOutsideLexicalStreamDoesNotCreateRenditionHead(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build, base := storetest.PublishCatalogHead(t, s, versions[0], profile, storetest.FakeHash("99"))

	// The PDF gets a separate staged generation and a retained attachment.
	pdf := storetest.StageEmailPDFFixture(t, s)
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, pdf))
	_, err := s.ActiveRendition(ctx, pdf.ContentVersionID, pdf.Profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	other := lexicalPublicationPair(versions[1], storetest.CatalogAttachmentSecond, profile, build)
	generation, err := s.PublishRendition(ctx, other.Attachment, other.Head)
	require.NoError(t, err)
	require.Equal(t, base, generation)
}

func TestLexicalGenerationRejectsOutOfOrderStagedSnapshot(t *testing.T) {
	t.Parallel()
	// Two workers may stage snapshots before either publishes. An older snapshot
	// must not publish after a newer head because it would silently remove that
	// headed build from the active lexical generation.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstBuild := storetest.LexicalSearchBuild(s, profile, storetest.FakeHash("a8"), "first mercury authority")
	require.NoError(t, s.StageRenditionBuild(ctx, firstBuild))
	olderGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("a9"))
	require.NoError(t, err)

	secondBuild, secondVersion := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("aa"), "second venus authority",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, secondBuild))
	newerGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("ab"))
	require.NoError(t, err)
	secondAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.FakeHash("ac"), VaultID: s.VaultID(), ContentVersionID: secondVersion,
		BuildID: secondBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, secondAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: secondVersion, ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: secondAttachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, newerGeneration.ID))

	firstAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.FakeHash("ad"), VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: firstBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:02:00.000000000Z",
	}
	err = s.PublishRenditionAndLexicalHeads(ctx, firstAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: firstAttachment.ID, PublishedAt: "2026-08-22T10:03:00.000000000Z",
	}, olderGeneration.ID)
	require.ErrorContains(t, err, "current rendition head build")
	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, newerGeneration, active)
	_, err = s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound, "the rejected publication rolls back its rendition head")
	hits, _, err := s.SearchPage(ctx, "venus", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
}

func TestLexicalGenerationReaderLeasePinsAndEnumeratesExactRoots(t *testing.T) {
	t.Parallel()
	// Mutation caught: returning only the active generation value leaves no
	// acquire/release lifetime or enumerable root for generation garbage collection.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstBuild := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "prior mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, firstBuild))
	firstGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("96"))
	require.NoError(t, err)
	firstAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: firstBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, firstAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: firstAttachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, firstGeneration.ID))

	firstLease, err := s.AcquireLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, firstGeneration, firstLease.Generation)
	assert.Equal(t, []querystore.LexicalGenerationRoot{{
		GenerationID: firstGeneration.ID, ReaderCount: 1,
	}}, s.LeasedLexicalGenerationRoots())

	secondBuild, secondVersion := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("b6"), "replacement venus phrase",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, secondBuild))
	secondGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("97"))
	require.NoError(t, err)
	secondAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.FakeHash("57"), VaultID: s.VaultID(), ContentVersionID: secondVersion,
		BuildID: secondBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:02:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, secondAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: secondVersion, ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: secondAttachment.ID, PublishedAt: "2026-08-22T10:03:00.000000000Z",
	}, secondGeneration.ID))
	assert.Equal(t, []querystore.LexicalGenerationRoot{{
		GenerationID: firstGeneration.ID, ReaderCount: 1,
	}}, s.LeasedLexicalGenerationRoots(), "the old generation remains rooted after the head flip")

	secondLease, err := s.AcquireLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, secondGeneration, secondLease.Generation)
	assert.Equal(t, []querystore.LexicalGenerationRoot{
		{GenerationID: firstGeneration.ID, ReaderCount: 1},
		{GenerationID: secondGeneration.ID, ReaderCount: 1},
	}, s.LeasedLexicalGenerationRoots())

	require.NoError(t, firstLease.Release())
	assert.Equal(t, []querystore.LexicalGenerationRoot{{
		GenerationID: secondGeneration.ID, ReaderCount: 1,
	}}, s.LeasedLexicalGenerationRoots())
	require.NoError(t, firstLease.Release(), "release is idempotent")
	require.NoError(t, secondLease.Release())
	assert.Empty(t, s.LeasedLexicalGenerationRoots())
}

func checkLexicalGenerationReadSnapshotCannotMixPublicationEpochs(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	// Mutation caught: selecting a generation before starting the query's read
	// snapshot lets a concurrent head flip combine old FTS rows with new
	// rendition heads, returning the empty hybrid instead of either epoch.
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstBuild := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "prior epoch phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, firstBuild))
	firstGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("9a"))
	require.NoError(t, err)
	firstAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: firstBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, firstAttachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: firstAttachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, firstGeneration.ID))

	secondBuild := storetest.LexicalSearchBuild(s, profile, storetest.FakeHash("ba"), "replacement epoch phrase")
	secondPolicy := jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"provider_markdown"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
	secondBuild.CapturedArtifactPolicy = secondPolicy
	secondBuild.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(secondPolicy)
	secondBuild.ProviderOperationID = "synthetic-operation-replacement"
	require.NoError(t, s.StageRenditionBuild(ctx, secondBuild))
	secondGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("9b"))
	require.NoError(t, err)
	secondAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: secondBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:02:00.000000000Z",
	}

	var visibleBuildIDs []string
	err = s.WithLexicalGenerationRead(ctx, func(
		queryer corestore.MetadataQuerier, generation processingstore.LexicalGeneration,
	) (retErr error) {
		assert.Equal(t, firstGeneration, generation)
		require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, secondAttachment, corestore.RenditionHeadRecord{
			ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: secondAttachment.ID, PublishedAt: "2026-08-22T10:03:00.000000000Z",
		}, secondGeneration.ID))
		assert.Equal(t, []querystore.LexicalGenerationRoot{{
			GenerationID: firstGeneration.ID, ReaderCount: 1,
		}}, s.LeasedLexicalGenerationRoots(), "the selected old generation remains externally rooted")

		if s.PostgresSchema != "" {
			statement, err := querystore.PostgresContentSearch("epoch", generation.ID, querystore.SearchOptions{})
			if err != nil {
				return err
			}
			rows, err := queryer.QueryContext(ctx, statement.SQL, statement.Args...)
			if err != nil {
				return err
			}
			defer func() { retErr = errors.Join(retErr, rows.Close()) }()
			for rows.Next() {
				var candidate querystore.ExplainedLexicalCandidate
				var rowID int64
				if _, err := querystore.ScanExplainedLexicalRow(rows, &candidate, &rowID); err != nil {
					return err
				}
				visibleBuildIDs = append(visibleBuildIDs, candidate.BuildID)
			}
			return rows.Err()
		}
		rows, queryErr := queryer.QueryContext(ctx, `
			SELECT f.build_id
			FROM rendition_lexical_fts f
			JOIN rendition_attachments a ON a.build_id=f.build_id
			JOIN rendition_heads rh
			  ON rh.content_version_id=a.content_version_id
			 AND rh.profile_fingerprint=a.profile_fingerprint
			 AND rh.attachment_id=a.attachment_id
			WHERE rendition_lexical_fts MATCH 'epoch'
			  AND EXISTS (SELECT 1 FROM rendition_lexical_generation_builds gb
			              WHERE gb.generation_id=? AND gb.build_id=f.build_id)`, generation.ID)
		if queryErr != nil {
			return queryErr
		}
		defer func() {
			retErr = errors.Join(retErr, rows.Close())
		}()
		for rows.Next() {
			var buildID string
			if queryErr := rows.Scan(&buildID); queryErr != nil {
				return queryErr
			}
			visibleBuildIDs = append(visibleBuildIDs, buildID)
		}
		if queryErr := rows.Err(); queryErr != nil {
			return queryErr
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{firstBuild.ID}, visibleBuildIDs,
		"the read returns the complete old epoch; old FTS plus new heads would be empty")
	assert.Empty(t, s.LeasedLexicalGenerationRoots(), "the lease releases after row consumption")
	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, secondGeneration, active)
}

func TestLexicalGenerationReuseRejectsSameCountContentSubstitution(t *testing.T) {
	t.Parallel()
	// Mutation caught: validating only row counts lets a substituted FTS row
	// masquerade as an already-complete immutable generation.
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "canonical mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generationID := storetest.FakeHash("98")
	_, err := s.StageLexicalGeneration(ctx, generationID)
	require.NoError(t, err)
	_, err = s.DB.ExecContext(ctx, `
		UPDATE rendition_lexical_index SET text='substituted venus phrase'
		WHERE build_id=?`, build.ID)
	require.NoError(t, err)

	t.Run("reuse existing generation", func(t *testing.T) {
		_, err := s.StageLexicalGeneration(ctx, generationID)
		require.ErrorContains(t, err, "immutable manifest")
	})
	t.Run("stage fresh generation", func(t *testing.T) {
		freshID := storetest.FakeHash("99")
		_, err := s.StageLexicalGeneration(ctx, freshID)
		require.ErrorContains(t, err, "has a different immutable manifest")
		var count int
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rendition_lexical_generations
			WHERE generation_id=?`, freshID).Scan(&count))
		assert.Zero(t, count, "failed staging rolls back the new generation")
	})
}

func TestLexicalGenerationPublicationRejectsSameCountContentSubstitution(t *testing.T) {
	t.Parallel()
	// Mutation caught: target-build count equality alone allows substituted FTS
	// content to become serving authority during the atomic head flip.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "canonical mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generationID := storetest.FakeHash("99")
	_, err := s.StageLexicalGeneration(ctx, generationID)
	require.NoError(t, err)
	_, err = s.DB.ExecContext(ctx, `
		UPDATE rendition_lexical_index SET text='substituted venus phrase'
		WHERE build_id=?`, build.ID)
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}

	err = s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, generationID)
	require.ErrorContains(t, err, generationID,
		"substituted index text must be rejected before the head can move")
	_, err = s.ActiveLexicalGeneration(ctx)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestLexicalGenerationPublicationRejectsMissingZeroSegmentBuildMembership(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("9a"))
	require.NoError(t, err)
	build := storetest.CatalogRenditionBuild(s, profile)
	build.Units = nil
	build.LexicalSegments = nil
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:04:00.000000000Z",
	}

	err = s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: "2026-08-22T10:05:00.000000000Z",
	}, generation.ID)
	require.ErrorContains(t, err, "does not exactly contain build")
	_, err = s.ActiveLexicalGeneration(ctx)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

// Publishing a new lexical generation must not copy text an earlier one
// indexed, and the generation it replaces must go away once no reader pins
// it. Before this, every publication copied every segment of every build into
// a new generation and nothing ever collected the old ones.
func TestPublishCollectsSupersededLexicalGenerationsWithoutCopyingText(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	publish := func(build processingstore.RenditionBuildRecord, version, attachmentID, generationID string) {
		t.Helper()
		require.NoError(t, s.StageRenditionBuild(ctx, build))
		generation, err := s.StageLexicalGeneration(ctx, generationID)
		require.NoError(t, err)
		attachment := processingstore.RenditionAttachmentRecord{
			ID: attachmentID, VaultID: s.VaultID(), ContentVersionID: version,
			BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
		}
		require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{
			ContentVersionID: version, ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: attachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
		}, generation.ID))
	}
	counts := func() (generations, indexRows, ftsRows int) {
		t.Helper()
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
			(SELECT COUNT(*) FROM rendition_lexical_generations),
			(SELECT COUNT(*) FROM rendition_lexical_index),
			(SELECT COUNT(*) FROM rendition_lexical_fts)`).Scan(&generations, &indexRows, &ftsRows))
		return generations, indexRows, ftsRows
	}

	publish(storetest.LexicalSearchBuild(s, profile, storetest.FakeHash("c1"), "first mercury phrase"),
		versions[0], storetest.CatalogAttachmentFirst, storetest.FakeHash("d1"))
	replacement := func(seed, text string) (processingstore.RenditionBuildRecord, string) {
		t.Helper()
		sourceHash := storetest.FakeHash(seed + "e")
		node, err := s.CreateFile(ctx, s.RootID(), "replacement-"+seed+".pdf",
			sourceHash, 7, "application/pdf")
		require.NoError(t, err)
		build := storetest.LexicalSearchBuild(s, profile, storetest.FakeHash(seed), text)
		build.SourceSHA256 = sourceHash
		return build, node.CurrentVersionID
	}
	secondBuild, secondVersion := replacement("c2", "second venus phrase")
	publish(secondBuild, secondVersion, storetest.CatalogAttachmentSecond, storetest.FakeHash("d2"))

	generations, indexRows, ftsRows := counts()
	assert.Equal(t, []int{1, 2, 2}, []int{generations, indexRows, ftsRows},
		"one live generation, one indexed row per build, no per-generation copies")
	for _, query := range []string{"mercury", "venus"} {
		hits, _, err := s.SearchPage(ctx, query, 10)
		require.NoError(t, err)
		assert.Len(t, hits, 1, query)
	}

	lease, err := s.AcquireLexicalGeneration(ctx)
	require.NoError(t, err)
	thirdBuild, thirdVersion := replacement("c3", "third mars phrase")
	publish(thirdBuild, thirdVersion, storetest.FakeHash("a3"), storetest.FakeHash("d3"))
	generations, _, _ = counts()
	assert.Equal(t, 2, generations, "a generation a reader still pins is retained")

	require.NoError(t, lease.Release())
	fourthBuild, fourthVersion := replacement("c4", "fourth jupiter phrase")
	publish(fourthBuild, fourthVersion, storetest.FakeHash("a4"), storetest.FakeHash("d4"))
	generations, indexRows, ftsRows = counts()
	assert.Equal(t, []int{1, 4, 4}, []int{generations, indexRows, ftsRows},
		"the released generation is collected by the next head flip")
}

// Each rendition publication adds its build to the current head's stream.
// Copying every earlier build into a new stream made publication slower as
// the vault grew and left the copies behind for collection.
func TestPublishRenditionExtendsTheCurrentLexicalHead(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	words := []string{"mercury", "venus", "mars"}
	var generations []processingstore.LexicalGeneration
	streamIDs := make(map[string]struct{})
	for index, word := range words {
		build := storetest.LexicalSearchBuild(s, profile, storetest.TestSHA256([]byte("extend-"+word)), word+" phrase")
		version := versions[0]
		if index > 0 {
			build, version = storetest.LexicalSearchReplacementBuild(t, s, profile, build.ID, word+" phrase")
		}
		require.NoError(t, s.StageRenditionBuild(ctx, build))
		attachment := processingstore.RenditionAttachmentRecord{
			ID: storetest.TestSHA256([]byte("extend-attachment-" + word)), VaultID: s.VaultID(), ContentVersionID: version,
			BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
		}
		generation, err := s.PublishRendition(ctx, attachment, corestore.RenditionHeadRecord{
			ContentVersionID: version, ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: attachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
		})
		require.NoError(t, err)
		generations = append(generations, generation)
		var streamID string
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT stream_id FROM rendition_lexical_generations
			WHERE generation_id=$1`, generation.ID).Scan(&streamID))
		streamIDs[streamID] = struct{}{}
	}
	assert.Len(t, streamIDs, 1, "every publication extends the same stream")

	head, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, generations[len(generations)-1], head)
	assert.Equal(t, len(words), head.BuildCount)
	var liveGenerations, streamBuilds int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM rendition_lexical_generations),
		(SELECT COUNT(*) FROM rendition_lexical_stream_builds)`).Scan(&liveGenerations, &streamBuilds))
	assert.Equal(t, []int{1, len(words)}, []int{liveGenerations, streamBuilds},
		"one live generation with one membership row per build")
	for _, word := range words {
		hits, _, err := s.SearchPage(ctx, word, 10)
		require.NoError(t, err)
		assert.Len(t, hits, 1, word)
	}
}

// A vault that already holds a large backlog of superseded generations must
// not stall one publication while it collects all of them. Each head flip
// takes one batch, and later flips finish the rest.
func TestPublishDrainsSupersededLexicalBacklogInBatches(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	publish := func(index int) {
		t.Helper()
		seed := "backlog-" + strconv.Itoa(index)
		sourceHash := storetest.TestSHA256([]byte(seed + "-source"))
		node, err := s.CreateFile(ctx, s.RootID(), seed+".pdf", sourceHash, 7, "application/pdf")
		require.NoError(t, err)
		build := storetest.LexicalSearchBuild(s, profile, storetest.TestSHA256([]byte(seed+"-build")), seed+" phrase")
		build.SourceSHA256 = sourceHash
		require.NoError(t, s.StageRenditionBuild(ctx, build))
		attachment := processingstore.RenditionAttachmentRecord{
			ID: storetest.TestSHA256([]byte(seed + "-attachment")), VaultID: s.VaultID(),
			ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile,
			AttachedAt: "2026-08-22T10:00:00.000000000Z",
		}
		require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment,
			"2026-08-22T10:01:00.000000000Z", storetest.TestSHA256([]byte(seed+"-generation"))))
	}
	superseded := func() int {
		t.Helper()
		var count int
		require.NoError(t, s.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM rendition_lexical_superseded`).Scan(&count))
		return count
	}

	// Reader leases hold every generation, building a backlog the next
	// flips can collect once the leases go away.
	var leases []*querystore.LexicalGenerationLease
	for index := range querystore.LexicalCollectionBatch + 2 {
		publish(index)
		lease, err := s.AcquireLexicalGeneration(ctx)
		require.NoError(t, err)
		leases = append(leases, lease)
	}
	require.Equal(t, querystore.LexicalCollectionBatch+1, superseded())
	for _, lease := range leases {
		require.NoError(t, lease.Release())
	}

	publish(querystore.LexicalCollectionBatch + 2)
	assert.Equal(t, 2, superseded(), "one flip collects one batch")
	publish(querystore.LexicalCollectionBatch + 3)
	assert.Zero(t, superseded(), "the next flip collects the rest")
}

// Derivative purge holds its reader gate across a whole write transaction,
// and publication takes the pin map while it already holds the write lock.
// Those must be different locks: with one mutex, a publication in flight and
// a concurrent purge each wait for the other until SQLite's busy timeout
// fails the purge.
func TestPublicationDoesNotDeadlockAgainstDerivativePurge(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("e1"))
	require.NoError(t, err)

	inTransaction := make(chan struct{})
	release := make(chan struct{})
	published := make(chan error, 1)
	go func() {
		published <- s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			close(inTransaction)
			<-release
			return s.PublishLexicalHeadTx(ctx, tx, generation.ID)
		})
	}()
	<-inTransaction
	waits := s.WriteDB.Stats().WaitCount
	purged := make(chan error, 1)
	go func() {
		_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
		purged <- err
	}()
	// Release the publication only once the purge holds whatever it takes
	// before the write transaction and is queued for the writer connection.
	waitCtx, cancelWait := context.WithTimeout(ctx, storetest.PoolWaitBudget)
	purgeErr, finished, err := storetest.WaitForPoolWaiter(waitCtx, s.WriteDB, waits, purged)
	cancelWait()
	require.NoError(t, err)
	if finished {
		t.Fatalf("purge finished while the publication held the writer: %v", purgeErr)
	}
	close(release)

	for name, done := range map[string]chan error{"publication": published, "purge": purged} {
		select {
		case err := <-done:
			require.NoError(t, err, name)
		case <-time.After(30 * time.Second):
			t.Fatalf("%s did not finish; lock ordering deadlock", name)
		}
	}
}

// A standalone lease must not pin a generation that an in-flight publication
// is about to collect. Acquisition waits for the publication to commit and
// then pins the new head.
func TestAcquireLexicalGenerationSerializesWithPublication(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	first := storetest.LexicalSearchBuild(s, profile, storetest.FakeHash("e2"), "first mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, first))
	firstGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("e3"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: first.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z",
	}, firstGeneration.ID))
	secondSource := storetest.FakeHash("e4e")
	_, err = s.CreateFile(ctx, s.RootID(), "replacement-e4.pdf", secondSource, 7, "application/pdf")
	require.NoError(t, err)
	second := storetest.LexicalSearchBuild(s, profile, storetest.FakeHash("e4"), "second venus phrase")
	second.SourceSHA256 = secondSource
	require.NoError(t, s.StageRenditionBuild(ctx, second))
	secondGeneration, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("e5"))
	require.NoError(t, err)

	inTransaction := make(chan struct{})
	release := make(chan struct{})
	published := make(chan error, 1)
	go func() {
		published <- s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			close(inTransaction)
			<-release
			return s.PublishLexicalHeadTx(ctx, tx, secondGeneration.ID)
		})
	}()
	<-inTransaction
	type acquired struct {
		lease *querystore.LexicalGenerationLease
		err   error
	}
	leases := make(chan acquired, 1)
	waits := s.WriteDB.Stats().WaitCount
	go func() {
		lease, err := s.AcquireLexicalGeneration(ctx)
		leases <- acquired{lease: lease, err: err}
	}()
	// The in-flight publication keeps the lease queued for the writer.
	waitCtx, cancelWait := context.WithTimeout(ctx, storetest.PoolWaitBudget)
	early, finished, err := storetest.WaitForPoolWaiter(waitCtx, s.WriteDB, waits, leases)
	cancelWait()
	require.NoError(t, err)
	if finished {
		t.Fatalf("lease acquired %v while a publication was in flight", early)
	}
	close(release)
	require.NoError(t, <-published)
	got := <-leases
	require.NoError(t, got.err)
	assert.Equal(t, secondGeneration.ID, got.lease.Generation.ID,
		"the lease pins the head the publication installed, not the one it collected")
	require.NoError(t, got.lease.Release())
}

func TestSeedTextExtractionQueuePublishesCachedScript(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	const text = "nightlybackup"
	node, err := s.CreateFile(ctx, s.RootID(), "notes.txt", storetest.FakeHash("a1"), int64(len(text)), "text/plain")
	require.NoError(t, err)
	script, err := s.CreateFile(ctx, s.RootID(), "backup.sh", node.BlobHash, node.Size, "application/x-shellscript")
	require.NoError(t, err)
	// Older vaults only marked the .txt version as searchable.
	_, err = s.DB.ExecContext(ctx, `DELETE FROM text_searchable_versions WHERE version_id=?`, script.CurrentVersionID)
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: node.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: text,
	}))
	_, err = s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)

	require.NoError(t, s.SeedTextExtractionQueue(ctx, "plain-text", 1))
	hits, _, err := s.SearchPage(ctx, text, 20)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	require.ElementsMatch(t, []string{"/notes.txt", "/backup.sh"}, []string{hits[0].Path, hits[1].Path})
}

func TestSeedTextExtractionQueueSettledWithoutWriter(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first, err := s.CreateFile(ctx, s.RootID(), "first.txt", storetest.FakeHash("a1"), 10, "text/plain")
	require.NoError(t, err)
	second, err := s.CreateFile(ctx, s.RootID(), "second.txt", storetest.FakeHash("b2"), 20, "text/plain")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "scan.pdf", storetest.FakeHash("c3"), 30, "application/pdf")
	require.NoError(t, err)
	for _, hash := range []string{first.BlobHash, second.BlobHash} {
		require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
			BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
			Status: processingstore.ExtractionOK, Text: "synthetic text",
		}))
	}
	lock := storetest.HoldTestSQLiteWriter(t, s)
	require.NoError(t, s.SeedTextExtractionQueue(ctx, "plain-text", 1))
	require.NoError(t, lock.Rollback())

	_, err = s.DB.ExecContext(ctx, `DELETE FROM text_searchable_versions WHERE version_id=?`, first.CurrentVersionID)
	require.NoError(t, err)
	require.NoError(t, s.SeedTextExtractionQueue(ctx, "plain-text", 1))
	rows, err := s.DB.QueryContext(ctx, `SELECT version_id FROM text_searchable_versions ORDER BY version_id`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var restored []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		restored = append(restored, id)
	}
	require.NoError(t, rows.Err())
	require.ElementsMatch(t, []string{first.CurrentVersionID, second.CurrentVersionID}, restored)
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestSeedSkipsNewerUTF8Failure(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("a9")
	_, err := s.CreateFile(ctx, s.RootID(), "versioned.txt", hash, 10, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 2,
		Status: processingstore.ExtractionFailed, Error: "content is not UTF-8 plain text",
	}))
	require.NoError(t, s.SeedTextExtractionQueue(ctx, "plain-text", 1))
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, pending)
}

// Mutation caught: accepting an older extractor result replaces newer cached
// text and its serving projection with a version downgrade.
func TestRecordExtractionRejectsVersionDowngrade(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("a9")
	_, err := s.CreateFile(ctx, s.RootID(), "versioned.txt", hash, 10, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 2,
		Status: processingstore.ExtractionOK, Text: "newer-version-authority",
	}))

	err = s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "downgraded-authority",
	})
	require.Error(t, err)
	var version int64
	var text string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT extractor_version,text FROM extracted_text
		WHERE blob_hash=? AND extractor='plain-text'`, hash,
	).Scan(&version, &text))
	assert.Equal(t, int64(2), version)
	assert.Equal(t, "newer-version-authority", text)
	hits, _, err := s.SearchPage(ctx, "newer-version-authority", 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
}

// Mutation caught: replacing a successful extraction with a same-version
// failure leaves its published rendition ahead of the portable cache.
func TestRecordExtractionRejectsSameVersionFailureAfterSuccess(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("aa")
	_, err := s.CreateFile(ctx, s.RootID(), "stable.txt", hash, 10, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "stable-extraction-authority",
	}))
	_, err = s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)

	err = s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "synthetic later failure",
	})
	require.ErrorContains(t, err, "cannot replace a successful extraction")
	_, err = s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	hits, _, err := s.SearchPage(ctx, "stable-extraction-authority", 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
}

// Mutation caught: accepting a newer plain-text result after legacy authority
// publication can replace the portable version-1 source without a compatible
// rendition transition.
func TestRecordExtractionRejectsUnsupportedVersionAfterLegacyMigration(t *testing.T) {
	t.Parallel()
	for name, replacement := range map[string]peoplestore.ExtractionResult{
		"failure": {
			Extractor: "plain-text", ExtractorVersion: 2,
			Status: processingstore.ExtractionFailed, Error: "synthetic newer failure",
		},
		"success": {
			Extractor: "plain-text", ExtractorVersion: 2,
			Status: processingstore.ExtractionOK, Text: "unsupported-newer-authority",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			hash := storetest.FakeHash("ab")
			_, err := s.CreateFile(ctx, s.RootID(), "stable.txt", hash, 10, "text/plain")
			require.NoError(t, err)
			require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
				BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
				Status: processingstore.ExtractionOK, Text: "stable-version-one-authority",
			}))
			_, err = s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)

			replacement.BlobHash = hash
			err = s.RecordExtraction(ctx, replacement)
			require.ErrorContains(t, err, "unsupported newer plain-text extraction")
			var version int64
			var status, text string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT extractor_version,status,text
				FROM extracted_text WHERE blob_hash=? AND extractor='plain-text'`, hash,
			).Scan(&version, &status, &text))
			assert.Equal(t, int64(1), version)
			assert.Equal(t, processingstore.ExtractionOK, status)
			assert.Equal(t, "stable-version-one-authority", text)
			hits, _, searchErr := s.SearchPage(ctx, "stable-version-one-authority", 20)
			require.NoError(t, searchErr)
			require.Len(t, hits, 1)
		})
	}
}

func TestPendingTextExtractionsLooksUpNodesByID(t *testing.T) {
	t.Parallel()
	plan := storetest.ExplainQueryPlan(t, storetest.New(t), peoplestore.PendingTextExtractionsQuery, corestore.NowRFC3339(), 64)
	require.Contains(t, plan, "SEARCH n USING INTEGER PRIMARY KEY", plan)
}

func TestFTSPrefixPreparationPreservesBytes(t *testing.T) {
	t.Parallel()
	for input, expected := range map[string]string{
		"": "", " \t\n": "", "alpha beta": `"alpha"* "beta"*`,
		`a"b OR c*`:          `"a""b"* "or"* "c*"*`,
		"alpha\u00a0日本語":     `"alpha"* "日本語"*`,
		`name:thing (value)`: `"name:thing"* "(value)"*`,
	} {
		assert.Equal(t, expected, querystore.FTSQuery(input))
	}
}

func checkSearchContentFirstDefaultParity(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	nodes := make(map[string]corestore.Node)
	for index, name := range []string{"mércury-a.txt", "mercury-b.txt", "notes.txt"} {
		node, err := s.CreateFile(t.Context(), s.RootID(), name, storetest.FakeHash(fmt.Sprintf("%02x", index+1)), 1, "text/plain")
		require.NoError(t, err)
		nodes[name] = node
		storetest.SeedCachedPlainText(t, s, node.BlobHash, "mercury overlap")
	}
	names := []string{"mercury-b.txt", "mércury-a.txt", "notes.txt"}
	kinds := []string{"node_name", "node_name", "content_blob"}
	for _, limit := range []int{1, 2, 3} {
		hits, overflow, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", limit, querystore.SearchOptions{}, false)
		require.NoError(t, err)
		require.Len(t, hits, limit)
		require.Equal(t, limit < len(names), overflow)
		for index, hit := range hits {
			require.Equal(t, names[index], hit.Node.Name)
			require.Equal(t, kinds[index], hit.EvidenceKind)
			require.Equal(t, nodes[names[index]].ID, hit.Node.ID)
			require.Equal(t, nodes[names[index]].CurrentVersionID, hit.Node.CurrentVersionID)
		}
	}
}

func checkSearchContentFirstPageBoundary(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name      string
		names     []string
		texts     []string
		truncated bool
	}{
		{"no_tail", []string{"notes.txt"}, []string{"mercury"}, false},
		{"duplicate_only_tail", []string{"mercury.txt"}, []string{"mercury"}, false},
		{"filename_only_tail", []string{"mercury.txt", "mercury-tail.txt"}, []string{"mercury", "unrelated"}, true},
		{"content_overflow", []string{"first.txt", "second.txt"}, []string{"mercury", "mercury"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			for index, name := range test.names {
				node, err := s.CreateFile(t.Context(), s.RootID(), name, storetest.FakeHash(fmt.Sprintf("%02x", index+1)), 1, "text/plain")
				require.NoError(t, err)
				storetest.SeedCachedPlainText(t, s, node.BlobHash, test.texts[index])
			}
			hits, truncated, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", 1, querystore.SearchOptions{}, true)
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.Equal(t, "content_blob", hits[0].EvidenceKind)
			require.Equal(t, test.truncated, truncated)
		})
	}
}

func checkSearchContentFirstFence(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	var ids []string
	for index, name := range []string{"excluded.txt", "notes.txt", "mercury-tail.txt"} {
		node, err := s.CreateFile(t.Context(), s.RootID(), name, storetest.FakeHash(fmt.Sprintf("%02x", index+1)), 1, "text/plain")
		require.NoError(t, err)
		text := []string{"mercury mercury mercury", "mercury scoped content", "unrelated"}[index]
		storetest.SeedCachedPlainText(t, s, node.BlobHash, text)
		if index != 0 {
			ids = append(ids, node.CurrentVersionID)
		}
	}
	hits, truncated, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", 2, querystore.SearchOptions{ContentVersionIDs: ids}, true)
	require.NoError(t, err)
	require.False(t, truncated)
	require.Len(t, hits, 2)
	require.Equal(t, ids[0], hits[0].Node.CurrentVersionID)
	require.Equal(t, "content_blob", hits[0].EvidenceKind)
	require.Equal(t, ids[1], hits[1].Node.CurrentVersionID)
	require.Equal(t, "node_name", hits[1].EvidenceKind)
}

func checkSearchContentFirstNodeStates(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, state := range []string{"live_file", "directory_only_match", "trash_root", "trash_descendant", "cascade_deleted"} {
		t.Run(state, func(t *testing.T) {
			s := open(t)
			parent, err := s.Mkdir(t.Context(), s.RootID(), "mercury-parent")
			require.NoError(t, err)
			node, err := s.CreateFile(t.Context(), parent.ID, "mercury.txt", storetest.FakeHash("01"), 1, "text/plain")
			require.NoError(t, err)
			storetest.SeedCachedPlainText(t, s, node.BlobHash, "mercury evidence")
			switch state {
			case "directory_only_match":
				_, _, err = s.Move(t.Context(), node.ID, parent.ID, "other.txt", node.Revision)
				require.NoError(t, err)
				_, _, err = s.ReplaceContent(t.Context(), node.ID, -1, storetest.FakeHash("02"), 1, "text/plain")
			case "trash_root":
				_, _, err = s.Trash(t.Context(), node.ID, node.Revision)
			case "trash_descendant", "cascade_deleted":
				parent, err = s.NodeByID(t.Context(), parent.ID)
				require.NoError(t, err)
				_, _, err = s.Trash(t.Context(), parent.ID, parent.Revision)
				if state == "cascade_deleted" {
					require.NoError(t, err)
					_, err = s.TrashEmpty(t.Context(), 0, true)
				}
			}
			require.NoError(t, err)
			for _, preference := range []bool{false, true} {
				hits, _, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", 10, querystore.SearchOptions{}, preference)
				require.NoError(t, err)
				if state == "live_file" {
					require.Len(t, hits, 1)
					require.Equal(t, node.ID, hits[0].Node.ID)
				} else {
					require.Empty(t, hits)
				}
			}
		})
	}
}

func checkSearchContentFirstContentVersions(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, state := range []string{"current", "historical", "pruned", "replace", "revert"} {
		t.Run(state, func(t *testing.T) {
			s := open(t)
			node, err := s.CreateFile(t.Context(), s.RootID(), "mercury.txt", storetest.FakeHash("01"), 1, "text/plain")
			require.NoError(t, err)
			storetest.SeedCachedPlainText(t, s, node.BlobHash, "mercury original")
			original := node.CurrentVersionID
			fenced := original
			if state != "current" {
				node, _, err = s.ReplaceContent(t.Context(), node.ID, node.Revision, storetest.FakeHash("02"), 1, "text/plain")
				require.NoError(t, err)
				storetest.SeedCachedPlainText(t, s, node.BlobHash, "mercury replacement")
				if state == "pruned" {
					_, err = s.PruneContentVersions(t.Context(), node.ID, node.Revision, store.VersionPruneSelector{VersionIDs: []string{original}}, true)
				}
				if state == "revert" {
					node, _, _, err = s.RevertContent(t.Context(), node.ID, node.Revision, original)
				}
				require.NoError(t, err)
				if state == "replace" || state == "revert" {
					fenced = node.CurrentVersionID
				}
			}
			hits, _, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", 1, querystore.SearchOptions{ContentVersionIDs: []string{fenced}}, true)
			require.NoError(t, err)
			if state == "historical" || state == "pruned" {
				require.Empty(t, hits)
			} else {
				require.Len(t, hits, 1)
				require.Equal(t, node.CurrentVersionID, hits[0].Node.CurrentVersionID)
				require.Equal(t, "content_blob", hits[0].EvidenceKind)
			}
		})
	}
}

func checkSearchContentFirstPriority(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "mercury exact ranked evidence")
	second := build.LexicalSegments[0]
	second.ID = "lexical_segment_" + storetest.FakeHash("42")
	second.Order = 1
	second.Text = "mercury less relevant extra words in a second segment"
	second.CharEnd = len([]rune(second.Text))
	second.Checksum = storetest.TestSHA256([]byte(second.Text))
	build.LexicalSegments = append(build.LexicalSegments, second)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	for index, id := range versions {
		version, err := s.ContentVersionByID(t.Context(), id)
		require.NoError(t, err)
		_, _, err = s.Move(t.Context(), version.NodeID, s.RootID(), fmt.Sprintf("mercury-%d.pdf", index), -1)
		require.NoError(t, err)
		attachment := processingstore.RenditionAttachmentRecord{ID: []string{storetest.CatalogAttachmentFirst, storetest.CatalogAttachmentSecond}[index], VaultID: s.VaultID(), ContentVersionID: id, BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
		require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, storetest.EmbeddingCatalogTime, storetest.FakeHash("c8")))
	}
	_, err := s.CreateFile(t.Context(), s.RootID(), "mercury-tail.txt", storetest.FakeHash("03"), 1, "text/plain")
	require.NoError(t, err)
	hits, truncated, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", 3, querystore.SearchOptions{}, true)
	require.NoError(t, err)
	require.False(t, truncated)
	require.Len(t, hits, 3)
	for index := range 2 {
		require.Equal(t, versions[index], hits[index].Node.CurrentVersionID)
		require.Equal(t, "rendition_segment", hits[index].EvidenceKind)
		require.Equal(t, build.LexicalSegments[0].ID, hits[index].SegmentID)
		require.Equal(t, build.Units[0].Locator, hits[index].Locator)
		require.Equal(t, "mercury exact ranked evidence", hits[index].Excerpt)
	}
	require.Equal(t, "node_name", hits[2].EvidenceKind)
	require.Equal(t, "mercury-tail.txt", hits[2].Node.Name)
	for _, contentFirst := range []bool{false, true} {
		selected, truncated, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", 3, querystore.SearchOptions{SelectedBuilds: []querystore.SearchSelectedBuild{{ContentVersionID: versions[0], BuildID: build.ID}}}, contentFirst)
		require.NoError(t, err)
		require.False(t, truncated)
		require.Equal(t, hits[:1], selected, "selected builds exclude filename matches in either ordering mode")
	}
}

func TestSearchContentFirstGenerationSources(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"legacy", "active_generation"} {
		t.Run(source, func(t *testing.T) {
			s, versions := storetest.NewRenditionCatalogFixture(t)
			profile := storetest.CatalogProcessingProfile(t, false)
			build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, strings.Repeat("x", 2048)+" mercury bounded evidence excerpt")
			version, err := s.ContentVersionByID(t.Context(), versions[0])
			require.NoError(t, err)
			if source == "legacy" {
				_, _, err = s.ReplaceContent(t.Context(), version.NodeID, -1, version.BlobHash, version.Size, "text/plain")
				require.NoError(t, err)
				storetest.SeedCachedPlainText(t, s, version.BlobHash, build.LexicalSegments[0].Text)
			} else {
				require.NoError(t, s.StageRenditionBuild(t.Context(), build))
				attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
				require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, storetest.EmbeddingCatalogTime, storetest.FakeHash("c9")))
			}
			hits, truncated, err := s.SearchExplainedLexicalCandidates(t.Context(), "mercury", 1, querystore.SearchOptions{}, true)
			require.NoError(t, err)
			require.False(t, truncated)
			require.Len(t, hits, 1)
			require.Contains(t, hits[0].Excerpt, "mercury")
			require.LessOrEqual(t, len([]rune(hits[0].Excerpt)), querystore.MaxExplainedSearchExcerptRunes)
			if source == "legacy" {
				require.Equal(t, "content_blob", hits[0].EvidenceKind)
				require.Equal(t, version.BlobHash, hits[0].BlobHash)
			} else {
				require.Equal(t, "rendition_segment", hits[0].EvidenceKind)
				require.Equal(t, build.ID, hits[0].BuildID)
				require.Equal(t, build.LexicalSegments[0].ID, hits[0].SegmentID)
				require.Equal(t, versions[0], hits[0].Node.CurrentVersionID)
			}
		})
	}
}

func checkResolveSemanticCandidatesPagesPastIneligibleNeighbors(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	first, err := s.ContentVersionByID(t.Context(), version)
	require.NoError(t, err)
	nodes := []corestore.Node{{ID: first.NodeID, CurrentVersionID: version}}
	for i := range 4 {
		node, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("page-%d.txt", i), storetest.TestSHA256(fmt.Appendf(nil, "page-%d", i)), 20, "text/plain")
		require.NoError(t, err)
		nodes = append(nodes, node)
	}
	var neighbors []vectorindex.Neighbor
	var space string
	for i, node := range nodes {
		record := storetest.EmbeddingSetFixture(t.Context(), s, node.CurrentVersionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{FencingToken: 1,
			Key:   processingstore.EmbeddingHeadKey{ContentVersionID: node.CurrentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
		space = record.VectorSpace.ID
		neighbors = append(neighbors, vectorindex.Neighbor{SetID: record.VectorSet.ID, InputKey: node.CurrentVersionID,
			InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: 1 - float64(i)/10})
	}
	source, err := s.CaptureVectorIndexSource(t.Context(), space)
	require.NoError(t, err)
	result, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, "optional", document.EmbeddingInputOriginalFile,
		space, source.ManifestChecksum, neighbors, 1, querystore.SearchOptions{}, map[int64]struct{}{nodes[0].ID: {}, nodes[1].ID: {}, nodes[2].ID: {}})
	require.NoError(t, err)
	require.Len(t, result.Candidates, 1)
	assert.Equal(t, nodes[3].ID, result.Candidates[0].NodeID)
	assert.True(t, result.Truncated)
	assert.Equal(t, 4, result.NextNeighbor)
}

func TestSimilarCandidatesCountUnvisitedCopiesKeepBoundaryTiesAndStopBeforeTiedTail(t *testing.T) {
	t.Parallel()
	s, version, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	sourceNode, err := s.ContentVersionByID(t.Context(), version)
	require.NoError(t, err)
	// The oldest copy is last among the top-score ties. The low-score copy
	// lies beyond the stopping prefix but must still count toward the group.
	var nodes []corestore.Node
	for _, file := range []struct{ name, hash, modified string }{
		{"old.txt", storetest.TestSHA256([]byte("copy-group")), "2026-01-01"},
		{"new.txt", storetest.TestSHA256([]byte("copy-group")), "2026-01-02"},
		{"other.txt", storetest.TestSHA256([]byte("other-group")), "2026-01-01"},
		{"low.txt", storetest.TestSHA256([]byte("copy-group")), "2026-01-03"},
		{"tail.txt", storetest.TestSHA256([]byte("tail-group")), "2026-01-01"},
	} {
		node, err := s.CreateFile(t.Context(), s.RootID(), file.name, file.hash, 20, "text/plain")
		require.NoError(t, err)
		_, err = s.DB.ExecContext(t.Context(), `UPDATE nodes SET modified_at=? WHERE id=?`, file.modified, node.ID)
		require.NoError(t, err)
		nodes = append(nodes, node)
	}
	// new, other, old all tie. tail starts below the two strong groups;
	// low is beyond that stopping point.
	order := []int{1, 2, 0, 4, 3}
	var neighbors []vectorindex.Neighbor
	var space string
	versions := []string{version}
	for _, node := range append([]corestore.Node{{ID: sourceNode.NodeID, CurrentVersionID: version}}, nodes...) {
		record := storetest.EmbeddingSetFixture(t.Context(), s, node.CurrentVersionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{FencingToken: 1,
			Key:   processingstore.EmbeddingHeadKey{ContentVersionID: node.CurrentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
		space = record.VectorSpace.ID
		if node.ID == sourceNode.NodeID {
			continue
		}
		versions = append(versions, node.CurrentVersionID)
	}
	for i, index := range order {
		node := nodes[index]
		record := storetest.EmbeddingSetFixture(t.Context(), s, node.CurrentVersionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
		score := 0.9
		if i >= 3 {
			score = 0.5 - float64(i)/10
		}
		neighbors = append(neighbors, vectorindex.Neighbor{SetID: record.VectorSet.ID, InputKey: node.CurrentVersionID,
			InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: score})
	}
	source, err := s.CaptureVectorIndexSource(t.Context(), space)
	require.NoError(t, err)
	t.Run("copy counting and boundary ties", func(t *testing.T) {
		result, err := s.ResolveSimilarCandidates(t.Context(), profile.Fingerprint, "optional", document.EmbeddingInputOriginalFile,
			space, source.ManifestChecksum, neighbors, 1, querystore.SearchOptions{ContentVersionIDs: versions}, querystore.SimilarSource{NodeID: sourceNode.NodeID, ContentVersionID: version})
		require.NoError(t, err)
		require.Len(t, result.Candidates, 1)
		assert.Equal(t, nodes[0].ID, result.Candidates[0].NodeID)
		assert.Equal(t, 2, result.Candidates[0].DuplicateCount)
		assert.True(t, result.Truncated)
	})

	t.Run("tied tail is not loaded", func(t *testing.T) {
		// One winner and a tied zero-score tail settle the page as soon as an
		// overflow group appears. Walking the rest cannot change the winner.
		for i := range neighbors {
			neighbors[i].Score = 0
		}
		neighbors[0].Score = 1
		loaded := 0
		result := querystore.SimilarSearchResolution{}
		err := s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
			return s.SimilarCandidatesTx(t.Context(), semanticMembershipCountingQuerier{MetadataQuerier: tx, loaded: &loaded},
				profile.Fingerprint, "optional", document.EmbeddingInputOriginalFile, space, neighbors, 1,
				querystore.SearchOptions{ContentVersionIDs: versions}, querystore.SimilarSource{NodeID: sourceNode.NodeID}, &result)
		})
		require.NoError(t, err)
		require.Len(t, result.Candidates, 1)
		assert.Equal(t, nodes[1].ID, result.Candidates[0].NodeID)
		assert.Equal(t, 2, result.Candidates[0].DuplicateCount)
		assert.True(t, result.Truncated)
		assert.Equal(t, 2, loaded, "a tied tail must not force loading every identity")
	})
}

type semanticMembershipCountingQuerier struct {
	corestore.MetadataQuerier

	loaded *int
}

func (q semanticMembershipCountingQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "$.VectorSetID") {
		var keys []json.RawMessage
		encoded, ok := args[0].(string)
		if !ok {
			return nil, errors.New("membership identities must be JSON text")
		}
		if err := json.Unmarshal([]byte(encoded), &keys); err != nil {
			return nil, err
		}
		*q.loaded += len(keys)
	}
	return q.MetadataQuerier.QueryContext(ctx, query, args...)
}

func TestSemanticAcquisitionSkipsUnscopedRowsAndMatchesVersionFence(t *testing.T) {
	t.Parallel()
	s, version, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	ctx := t.Context()
	versions := []string{version}
	for _, name := range []string{"second.txt", "other-binding.txt"} {
		node, err := s.CreateFile(ctx, s.RootID(), name, storetest.TestSHA256([]byte(name)), 20, "text/plain")
		require.NoError(t, err)
		versions = append(versions, node.CurrentVersionID)
	}
	var space string
	publish := func(t *testing.T, record processingstore.EmbeddingSetRecord, fence int64) {
		t.Helper()
		require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			return s.EnsureBlobTx(ctx, tx, record.VectorSet.PayloadBlobHash, int64(len(record.VectorSet.Payload)))
		}))
		require.NoError(t, s.StageEmbeddingSet(ctx, record))
		require.NoError(t, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{FencingToken: fence,
			Key:   processingstore.EmbeddingHeadKey{ContentVersionID: record.ContentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
		space = record.VectorSpace.ID
	}
	for i, version := range versions {
		binding := "optional"
		if i == 2 {
			binding = "required"
		}
		record := storetest.EmbeddingSetFixture(ctx, s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, binding, "")
		publish(t, record, 1)
	}
	counted := &storetest.MembershipCountingQuerier{MetadataQuerier: s.DB}
	rows, wholeSpace, err := s.SemanticANNRowsForSourceTx(ctx, counted, profile.Fingerprint, "optional", document.EmbeddingInputOriginalFile, space, querystore.SearchOptions{})
	require.NoError(t, err)
	require.True(t, wholeSpace)
	require.Nil(t, rows)
	require.Zero(t, counted.Queries, "unscoped acquisition must not read the catalog")
	opts := querystore.SearchOptions{ContentVersionIDs: versions}
	rows, _, err = s.SemanticANNRowsForSourceTx(ctx, s.DB, profile.Fingerprint, "optional", document.EmbeddingInputOriginalFile, space, opts)
	require.NoError(t, err)
	filter, args := querystore.SearchFilterSQL(opts, false, 0)
	args = append([]any{space, profile.Fingerprint, "optional", document.EmbeddingInputOriginalFile}, args...)
	oldRows, err := s.DB.QueryContext(ctx, `SELECT evr.vector_set_id,evr.input_id,evr.checksum `+querystore.SemanticMembershipSQL(`FROM embedding_sets es`, 0)+filter, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, oldRows.Close()) }()
	var want []vectorindex.RowIdentity
	for oldRows.Next() {
		var row vectorindex.RowIdentity
		require.NoError(t, oldRows.Scan(&row.SetID, &row.InputKey, &row.InputChecksum))
		want = append(want, row)
	}
	require.NoError(t, oldRows.Err())
	require.ElementsMatch(t, want, rows)
}

func TestSemanticSparseFilteredAcquisitionUsesEmbeddingCandidates(t *testing.T) {
	t.Parallel()
	s, version, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{FencingToken: 1,
		Key:   processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
	for i := range 16 {
		_, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("unembedded-%d.pdf", i), storetest.TestSHA256(fmt.Appendf(nil, "unembedded-%d", i)), 20, "application/pdf")
		require.NoError(t, err)
	}
	q := &semanticScanPlanQuerier{MetadataQuerier: s.DB, store: s, t: t}
	_, _, err := s.SemanticANNRowsForSourceTx(t.Context(), q, profile.Fingerprint, "optional", record.InputKind, record.VectorSpace.ID, querystore.SearchOptions{MIMEType: "application/pdf"})
	require.NoError(t, err)
	// Start with embedding candidates. Materializing all matching files makes
	// sparse semantic searches grow with unembedded files.
	require.True(t, strings.HasPrefix(q.plan, "SEARCH es "), q.plan)
}

func TestSemanticVersionFenceAcquisitionUsesKeyLookups(t *testing.T) {
	t.Parallel()
	s, record, _ := storetest.NewPublishedVectorIndexFixture(t)
	q := &semanticScanPlanQuerier{MetadataQuerier: s.DB, store: s, t: t}
	rows, wholeSpace, err := s.SemanticANNRowsForSourceTx(t.Context(), q, record.ProcessingProfileFingerprint, record.BindingID,
		record.InputKind, record.VectorSpace.ID, querystore.SearchOptions{ContentVersionIDs: []string{record.ContentVersionID}})
	require.NoError(t, err)
	require.False(t, wholeSpace)
	require.Equal(t, []vectorindex.RowIdentity{{SetID: record.VectorSet.ID, InputKey: record.InputGeneration.Inputs[0].ID,
		InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum}}, rows)
	// A bounded version fence must look up nodes by key even when most files
	// have no embeddings. Scanning nodes makes similar search grow with the vault.
	require.NotContains(t, q.plan, "SCAN n ", q.plan)
	require.Contains(t, q.plan, "SEARCH n USING INTEGER PRIMARY KEY", q.plan)
}

type semanticScanPlanQuerier struct {
	corestore.MetadataQuerier

	store *store.Store
	t     *testing.T
	plan  string
}

func (q *semanticScanPlanQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.plan = storetest.ExplainQueryPlan(q.t, q.store, query, args...)
	return q.MetadataQuerier.QueryContext(ctx, query, args...)
}

func TestSemanticSearchReadsDoNotWaitForOpenWriter(t *testing.T) {
	t.Parallel()
	s, record, source := storetest.NewPublishedVectorIndexFixture(t)
	version, err := s.ContentVersionByID(t.Context(), record.InputGeneration.SourceVersionID)
	require.NoError(t, err)
	opts := querystore.SearchOptions{ContentVersionIDs: []string{version.ID}}
	neighbor := vectorindex.Neighbor{SetID: record.VectorSet.ID, InputKey: record.InputGeneration.Inputs[0].ID, InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.8}
	for _, name := range []string{"fence", "similar", "similar-source-fence", "stale-index"} {
		t.Run(name, func(t *testing.T) {
			if name == "stale-index" {
				now := time.Now().UTC()
				semanticIndexFixture(t, s, record, source, now)
				storetest.PublishVectorIndexMembersForTest(t, s, record, 2)
			}
			tx, err := s.WriteDB.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			switch name {
			case "stale-index":
				_, err := s.AcquireSemanticSearchAuthority(ctx, record.ProcessingProfileFingerprint, record.BindingID, "stale-search", time.Now().UTC(), time.Minute, querystore.SearchOptions{})
				require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
			case "fence":
				got, _, _, err := s.SemanticSearchAuthorityFence(ctx, record.ProcessingProfileFingerprint, record.BindingID, record.InputKind, source.VectorSpaceID, opts, nil)
				require.NoError(t, err)
				require.Equal(t, source.ManifestChecksum, got)
			case "similar":
				got, err := s.ResolveSimilarCandidates(ctx, record.ProcessingProfileFingerprint, record.BindingID, record.InputKind, source.VectorSpaceID, source.ManifestChecksum, []vectorindex.Neighbor{neighbor}, 10, opts, querystore.SimilarSource{NodeID: version.NodeID, ContentVersionID: version.ID})
				require.NoError(t, err)
				require.Equal(t, 1, got.CompleteDocuments)
			case "similar-source-fence":
				now := time.Now().UTC()
				_, err := s.AcquireSimilarSearchAuthority(ctx, record.ProcessingProfileFingerprint, "binding-without-head", "reader", now, time.Minute, opts, querystore.SimilarSource{NodeID: version.NodeID, ContentVersionID: version.ID})
				require.ErrorIs(t, err, querystore.ErrSimilarSourceUnavailable)
			}
		})
	}
}

func TestAcquireSemanticSearchAuthorityReleasesLeaseOnFenceCancellation(t *testing.T) {
	t.Parallel()
	s, first, source := storetest.NewPublishedVectorIndexFixture(t)
	now := time.Now().UTC()
	semanticIndexFixture(t, s, first, source, now)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	close(release)
	readDB := s.DB
	s.DB = sql.OpenDB(storetest.PhotoSearchBeginConnector{Db: readDB, Start: func() {}, Release: release, Query: func(_ context.Context, query string) {
		// Cancel eligibility loading after the lease and source checks succeed.
		if strings.Contains(query, "SELECT evr.vector_set_id,evr.input_id,evr.checksum") {
			cancel()
		}
	}})
	t.Cleanup(func() {
		require.NoError(t, s.DB.Close())
		require.NoError(t, readDB.Close())
	})
	_, err := s.AcquireSemanticSearchAuthority(ctx, first.ProcessingProfileFingerprint, first.BindingID, "canceled-search", now, time.Minute, querystore.SearchOptions{MIMEType: "text/plain"})
	require.ErrorIs(t, err, context.Canceled)
	var leases int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_index_reader_leases`).Scan(&leases))
	require.Zero(t, leases)
}

// semanticIndexFixture publishes the space's index with record's exact
// canonical vectors.
func semanticIndexFixture(t *testing.T, s *store.Store, record processingstore.EmbeddingSetRecord, source processingstore.VectorIndexSource, now time.Time) processingstore.VectorIndexGenerationRecord {
	t.Helper()
	set, _, err := document.DecodeVectorSetV1(record.VectorSet.Payload, document.VectorBounds{MaxRows: 100, MaxDimension: record.VectorSpace.Descriptor.Dimension, MaxBytes: len(record.VectorSet.Payload)})
	require.NoError(t, err)
	return storetest.PublishVectorIndexForTest(t, s, source.VectorSpaceID, now, storetest.VectorIndexPublish{Vectors: map[string][][]float32{record.VectorSet.ID: set.Vectors}})
}

// Compare paging with the original grouped query across ties and duplicate rows.
func TestSearchPageLeadingContentMatchesGrouped(t *testing.T) {
	t.Parallel()
	for _, generation := range []bool{false, true} {
		t.Run(fmt.Sprintf("generation=%t", generation), func(t *testing.T) {
			s, _ := storetest.NewRenditionCatalogFixture(t)
			ctx := t.Context()
			profile := storetest.CatalogProcessingProfile(t, false)
			tag := storetest.MustTag(t, s, "project")
			var eligible []int64
			for i, name := range []string{"z.txt", "y.txt", "x.txt", "a.txt", "same.txt", "same.txt", "mercury.txt", "short.txt", "long.txt", "trashed.txt", "replaced.txt"} {
				parent, err := s.Mkdir(ctx, s.RootID(), fmt.Sprintf("folder-%d", i))
				require.NoError(t, err)
				hash := storetest.FakeHash(fmt.Sprintf("%02x", i+1))
				if i < 3 {
					hash = storetest.FakeHash("01")
				}
				mimeType := "text/plain"
				if name == "long.txt" {
					mimeType = "text/markdown"
				}
				node, err := s.CreateFile(ctx, parent.ID, name, hash, 7, mimeType)
				require.NoError(t, err)
				text := "mercury equal evidence"
				switch name {
				case "short.txt":
					text = "mercury mercury"
				case "long.txt":
					text += strings.Repeat(" filler", 30)
				}
				if generation {
					build := storetest.LexicalSearchBuild(s, profile, storetest.FakeHash(fmt.Sprintf("%02x", i+32)), text)
					build.SourceSHA256 = node.BlobHash
					second := build.LexicalSegments[0]
					second.ID = "lexical_segment_" + storetest.FakeHash("42")
					second.Order = 1
					second.Text = text + strings.Repeat(" filler", 50)
					second.CharEnd = len([]rune(second.Text))
					second.Checksum = storetest.TestSHA256([]byte(second.Text))
					build.LexicalSegments = append(build.LexicalSegments, second)
					require.NoError(t, s.StageRenditionBuild(ctx, build))
					attachment := processingstore.RenditionAttachmentRecord{ID: storetest.FakeHash(fmt.Sprintf("%02x", i+64)), VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
					require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
				}
				if !generation {
					for j, body := range []string{text, text + strings.Repeat(" filler", 50)} {
						require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: []string{"plain-text", "synthetic"}[j], ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: body}))
					}
				}
				switch name {
				case "trashed.txt":
					_, _, err = s.Trash(ctx, node.ID, node.Revision)
				case "replaced.txt":
					_, _, err = s.ReplaceContent(ctx, node.ID, node.Revision, storetest.FakeHash("f9"), 7, "text/plain")
				default:
					eligible = append(eligible, node.ID)
					if name != "short.txt" {
						storetest.MustAssignTag(t, s, tag.ID, node.ID, node.Revision)
					}
				}
				require.NoError(t, err)
			}
			names, err := querystore.NameSearchCandidates(querystore.FTSQuery("mercury"))
			require.NoError(t, err)
			rows, err := s.DB.QueryContext(ctx, querystore.NameSearchPageSQL(names.SQL, ""), append(names.Args, 1000)...) //nolint:rowserrcheck // ScanSearchRows checks rows.Err and closes rows.
			require.NoError(t, err)
			grouped, err := querystore.ScanSearchRows(rows, querystore.SearchMatchName, "mercury")
			require.NoError(t, err)
			require.Len(t, grouped, 1)
			require.Equal(t, "mercury.txt", grouped[0].Node.Name)
			require.NoError(t, s.WithLexicalGenerationRead(ctx, func(queryer corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error {
				cte, from, rank, args := photostore.ContentSearchMatches(querystore.FTSQuery("mercury"), generation.ID, nil)
				rows, err := queryer.QueryContext(ctx, `WITH `+cte+` SELECT `+corestore.NodeCols+` FROM `+from+` WHERE n.trashed_at IS NULL ORDER BY `+rank+`,n.name,n.id`, args...) //nolint:rowserrcheck // ScanSearchRows checks rows.Err and closes rows.
				if err != nil {
					return err
				}
				content, err := querystore.ScanSearchRows(rows, querystore.SearchMatchContent, "mercury")
				if err != nil {
					return err
				}
				for _, hit := range content {
					if hit.Node.ID != grouped[0].Node.ID {
						grouped = append(grouped, hit)
					}
				}
				return nil
			}))
			require.NoError(t, s.AddSearchPaths(ctx, grouped))
			for _, limit := range []int{1, 2, 5, len(grouped) - 1, len(grouped), 1000} {
				hits, truncated, err := s.SearchPage(ctx, "mercury", limit)
				require.NoError(t, err)
				require.Equal(t, grouped[:min(limit, len(grouped))], hits, "limit %d", limit)
				require.Equal(t, limit < len(grouped), truncated)
			}
			var ids []int64
			for _, hit := range grouped {
				ids = append(ids, hit.Node.ID)
			}
			expected := []int64{eligible[6], eligible[7], eligible[3], eligible[4], eligible[5], eligible[2], eligible[1], eligible[0], eligible[8]}
			require.Equal(t, expected, ids)

			// The filtered page must exclude name/content overlap and still
			// detect the eighth matching file beyond the seven-hit page.
			hits, truncated, err := s.SearchPageWithOptions(ctx, "mercury", 7, querystore.SearchOptions{MIMEType: "text/plain"})
			require.NoError(t, err)
			ids = ids[:0]
			for _, hit := range hits {
				ids = append(ids, hit.Node.ID)
			}
			require.Equal(t, expected[:7], ids)
			require.True(t, truncated)

			// The tag excludes the top content hit and the MIME type excludes
			// the last. Both paths must resolve ties after filtering.
			opts := querystore.SearchOptions{TagID: tag.ID, MIMEType: "text/plain"}
			want := append([]int64{expected[0]}, expected[2:8]...)
			for _, limit := range []int{1, 4, len(want)} {
				page, more, err := s.SearchPageWithOptions(ctx, "mercury", limit, opts)
				require.NoError(t, err)
				explained, moreExplained, err := s.SearchExplainedLexicalCandidates(ctx, "mercury", limit, opts, false)
				require.NoError(t, err)
				require.Len(t, page, limit)
				require.Len(t, explained, limit)
				require.Equal(t, limit < len(want), more)
				require.Equal(t, more, moreExplained)
				for i, id := range want[:limit] {
					require.Equal(t, id, page[i].Node.ID)
					require.Equal(t, id, explained[i].Node.ID)
				}
			}
		})
	}
}
