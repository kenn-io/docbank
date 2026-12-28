package store

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestDuplicateSuppressionChecks(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	q := &recordingMetadataQuerier{next: s.DB}
	form := peoplestore.ExtractionResult{BlobHash: fakeHash("ab"), Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: "plain"}
	_, err := peoplestore.ExtractionResultSuppressedTx(ctx, q, form)
	require.NoError(t, err)
	single := q.queries
	require.NotEmpty(t, single)
	q.queries = nil
	_, err = peoplestore.ExtractionResultSuppressedTx(ctx, q, form, form)
	require.NoError(t, err)
	require.Equal(t, single, q.queries)
}
