package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDuplicateSuppressionChecks(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	q := &recordingMetadataQuerier{next: s.db}
	form := ExtractionResult{BlobHash: fakeHash("ab"), Extractor: legacyPlainTextExtractor, ExtractorVersion: legacyPlainTextExtractorVersion, Status: ExtractionOK, Text: "plain"}
	_, err := extractionResultSuppressedTx(ctx, q, form)
	require.NoError(t, err)
	single := q.queries
	require.NotEmpty(t, single)
	q.queries = nil
	_, err = extractionResultSuppressedTx(ctx, q, form, form)
	require.NoError(t, err)
	require.Equal(t, single, q.queries)
}
