package storetest

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func HashVectorIndexTest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func NewPublishedVectorIndexFixture(tb testing.TB) (*store.Store, processingstore.EmbeddingSetRecord, processingstore.VectorIndexSource) {
	tb.Helper()
	return PublishedVectorIndexFixture(tb, New(tb))
}

func PublishedVectorIndexFixture(tb testing.TB, catalog *store.Store) (*store.Store, processingstore.EmbeddingSetRecord, processingstore.VectorIndexSource) {
	tb.Helper()
	s, versionID, profile, _ := SeedEmbeddingCatalog(tb, catalog)
	record := EmbeddingSetFixture(tb.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(tb, s.StageEmbeddingSet(tb.Context(), record))
	require.NoError(tb, s.PublishEmbeddingHead(tb.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: EmbeddingCatalogTime,
	}))
	source, err := s.CaptureVectorIndexSource(tb.Context(), record.VectorSpace.ID)
	require.NoError(tb, err)
	return s, record, source
}
