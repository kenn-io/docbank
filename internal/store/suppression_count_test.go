package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestDuplicateSuppressionChecks(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	q := &storetest.RecordingMetadataQuerier{Next: s.DB}
	form := peoplestore.ExtractionResult{BlobHash: storetest.FakeHash("ab"), Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: "plain"}
	_, err := peoplestore.ExtractionResultSuppressedTx(ctx, q, form)
	require.NoError(t, err)
	single := q.Queries
	require.NotEmpty(t, single)
	q.Queries = nil
	_, err = peoplestore.ExtractionResultSuppressedTx(ctx, q, form, form)
	require.NoError(t, err)
	require.Equal(t, single, q.Queries)
}
