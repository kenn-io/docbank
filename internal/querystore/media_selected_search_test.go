package querystore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vectorindex"
)

func checkSelectedMediaEmbeddingBuildFence(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, attachment := storetest.SeedEmbeddingCatalog(t, open(t))
	record := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachment)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		Key:                          processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID:                        record.ID,
		VectorSpaceID:                record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint,
		PublishedAt:                  storetest.EmbeddingCatalogTime,
		FencingToken:                 1,
	}))
	source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.NoError(t, err)
	var build string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, attachment).Scan(&build))
	neighbors := []vectorindex.Neighbor{{
		SetID:         record.VectorSet.ID,
		InputKey:      record.InputGeneration.Inputs[0].ID,
		InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum,
		Score:         1,
	}}
	nodeID := sRootVersionNode(t, s, version)
	requested := []querystore.SearchCandidateIdentity{{
		NodeID:           nodeID,
		ContentVersionID: version,
		BuildID:          build,
		Evidence: []querystore.SearchEvidenceIdentity{{
			NodeID:                 nodeID,
			ContentVersionID:       version,
			Kind:                   "embedding",
			BuildID:                build,
			VectorSpaceID:          record.VectorSpace.ID,
			EmbeddingSetID:         record.ID,
			InputGenerationID:      record.InputGeneration.ID,
			InputID:                record.InputGeneration.Inputs[0].ID,
			InputKind:              record.InputKind,
			SourceManifestChecksum: source.ManifestChecksum,
		}},
	}}
	for _, wrong := range []bool{false, true} {
		selected := build
		if wrong {
			selected = storetest.FakeHash("different-selected-build")
		}
		opts := querystore.SearchOptions{SelectedBuilds: []querystore.SearchSelectedBuild{{ContentVersionID: version, BuildID: selected}}}
		require.NoError(t, s.WithReadTx(t.Context(), func(tx *sql.Tx) error {
			rows, whole, err := s.SemanticANNRowsForSourceTx(t.Context(), tx, profile.Fingerprint, record.BindingID, record.InputKind, record.VectorSpace.ID, opts)
			require.NoError(t, err)
			require.False(t, whole)
			if wrong {
				require.Empty(t, rows)
			} else {
				require.NotEmpty(t, rows)
			}
			return nil
		}))
		result, err := s.ResolveSemanticCandidates(t.Context(), profile.Fingerprint, record.BindingID, record.InputKind, record.VectorSpace.ID, source.ManifestChecksum, neighbors, 1, opts, nil)
		require.NoError(t, err)
		current, err := s.RevalidateSearchCandidates(t.Context(), requested, opts, profile.Fingerprint, record.BindingID)
		require.NoError(t, err)
		require.NotNil(t, current.Coverage)
		require.Equal(t, 1, current.Coverage.ScopedDocuments)
		if wrong {
			require.Empty(t, result.Candidates)
			require.Empty(t, current.Candidates)
			require.Zero(t, current.Coverage.CompleteDocuments)
			require.Empty(t, current.Coverage.CompleteContentVersionIDs)
		} else {
			require.Len(t, result.Candidates, 1)
			require.Len(t, current.Candidates, 1)
			require.Equal(t, 1, current.Coverage.CompleteDocuments)
			require.Equal(t, []string{version}, current.Coverage.CompleteContentVersionIDs)
		}
	}
	// Two selected builds for the same content are not covered by one head.
	opts := querystore.SearchOptions{SelectedBuilds: []querystore.SearchSelectedBuild{
		{ContentVersionID: version, BuildID: build},
		{ContentVersionID: version, BuildID: storetest.FakeHash("another-selected-build")},
	}}
	current, err := s.RevalidateSearchCandidates(t.Context(), nil, opts, profile.Fingerprint, record.BindingID)
	require.NoError(t, err)
	require.Equal(t, 1, current.Coverage.ScopedDocuments)
	require.Zero(t, current.Coverage.CompleteDocuments)
	require.Empty(t, current.Coverage.CompleteContentVersionIDs)
}

func checkSelectedSemanticRowsAvailable(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, attachment := storetest.SeedEmbeddingCatalog(t, open(t))
	record := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachment)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		Key:                          processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID:                        record.ID,
		VectorSpaceID:                record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint,
		PublishedAt:                  storetest.EmbeddingCatalogTime,
		FencingToken:                 1,
	}))
	var buildID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, attachment).Scan(&buildID))
	opts := querystore.SearchOptions{SelectedBuilds: []querystore.SearchSelectedBuild{{ContentVersionID: version, BuildID: buildID}}}
	available, err := s.SelectedSemanticRowsAvailable(t.Context(), profile.Fingerprint, "chunk", opts)
	require.NoError(t, err)
	require.True(t, available)
	opts.ContentVersionIDs = []string{"123e4567-e89b-42d3-a456-426614174001"}
	available, err = s.SelectedSemanticRowsAvailable(t.Context(), profile.Fingerprint, "chunk", opts)
	require.NoError(t, err)
	require.False(t, available, "selected builds must still respect a separate version fence")
	opts.ContentVersionIDs = nil
	available, err = s.SelectedSemanticRowsAvailable(t.Context(), storetest.TestSHA256([]byte("unpersisted-profile")), "chunk", opts)
	require.NoError(t, err)
	require.False(t, available)
	_, err = s.SelectedSemanticRowsAvailable(t.Context(), profile.Fingerprint, "missing-binding", opts)
	require.ErrorIs(t, err, corestore.ErrNotFound, "a missing binding in a stored profile remains an authority error")
	_, err = s.SelectedSemanticRowsAvailable(t.Context(), "malformed-profile", "chunk", opts)
	require.ErrorContains(t, err, "fingerprint")
}

func sRootVersionNode(t *testing.T, s *store.Store, version string) int64 {
	t.Helper()
	value := storetest.MustVersion(t, s, version)
	return value.NodeID
}
