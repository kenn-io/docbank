package peoplestore_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPendingAndFailedTextExtractions(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	textNode, err := s.CreateFile(
		ctx, s.RootID(), "notes.txt", storetest.FakeHash("a1"), 10, "text/plain; charset=utf-8",
	)
	require.NoError(t, err)
	jsonNode, err := s.CreateFile(
		ctx, s.RootID(), "session.jsonl", storetest.FakeHash("b2"), 20, "application/x-ndjson",
	)
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "scan.pdf", storetest.FakeHash("c3"), 30, "application/pdf")
	require.NoError(t, err)
	oldTextHash := textNode.BlobHash
	textNode, _, err = s.ReplaceContent(
		ctx, textNode.ID, textNode.Revision, storetest.FakeHash("a0"), 12, "text/plain",
	)
	require.NoError(t, err)

	_, err = s.DB.ExecContext(t.Context(), `DELETE FROM text_extraction_queue`)
	require.NoError(t, err)
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
	require.NoError(t, s.SeedTextExtractionQueue(ctx, "plain-text", 1))

	pending, err = s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	assert.ElementsMatch(t, []string{textNode.BlobHash, jsonNode.BlobHash},
		[]string{pending[0].BlobHash, pending[1].BlobHash})
	assert.NotEqual(t, oldTextHash, textNode.BlobHash,
		"startup discovery should seed selected versions, not retained history")

	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: textNode.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "not valid UTF-8",
	}))
	pending, err = s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, jsonNode.BlobHash, pending[0].BlobHash)

	// A future extractor implementation naturally retries the old result.
	require.NoError(t, s.SeedTextExtractionQueue(ctx, "plain-text", 2))
	pending, err = s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Len(t, pending, 2)

	_, err = s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: textNode.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "content is not UTF-8 plain text",
	}))
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: jsonNode.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "content is not readable plain text",
	}))
	require.NoError(t, s.SeedTextExtractionQueue(ctx, "plain-text", 1))
	pending, err = s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, textNode.BlobHash, pending[0].BlobHash)
}

func checkRecordExtractionNotifiesCurrentLiveNodesOnce(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	hash := storetest.FakeHash("aa")
	first, err := s.CreateFile(ctx, s.RootID(), "stable.txt", hash, 10, "text/plain")
	require.NoError(t, err)
	second, err := s.CreateFile(ctx, s.RootID(), "shared.txt", hash, 10, "text/plain")
	require.NoError(t, err)
	historical, err := s.CreateFile(ctx, s.RootID(), "historical.txt", hash, 10, "text/plain")
	require.NoError(t, err)
	_, _, err = s.ReplaceContent(ctx, historical.ID, historical.Revision, storetest.FakeHash("bb"), 10, "text/plain")
	require.NoError(t, err)
	trashed, err := s.CreateFile(ctx, s.RootID(), "trashed.txt", hash, 10, "text/plain")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, trashed.ID, trashed.Revision)
	require.NoError(t, err)
	_, cursor, err := s.VaultChanges(ctx, "", 500)
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "stable-extraction-authority",
	}))
	changes, cursor, err := s.VaultChanges(ctx, cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 2)
	require.ElementsMatch(t, []int64{first.ID, second.ID}, []int64{changes[0].NodeID, changes[1].NodeID})
	require.Equal(t, "processed", changes[0].Kind)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "stable-extraction-authority",
	}))
	changes, _, err = s.VaultChanges(ctx, cursor, 500)
	require.NoError(t, err)
	require.Empty(t, changes)
}

func checkRecordExtractionRetiresFailureAfterLegacyMigration(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	storetest.SeedLegacyMigrationRow(t, s, "published.txt", "ac", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "published lexical authority",
	})
	_, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)

	failedHash := storetest.FakeHash("ad")
	_, err = s.CreateFile(ctx, s.RootID(), "failed.txt", failedHash, 1, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: failedHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "synthetic terminal failure",
	}))

	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func checkPendingTextExtractionsSkipsSupersededQueuedContent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	created, err := s.CreateFile(
		ctx, s.RootID(), "notes.txt", storetest.FakeHash("d1"), 10, "text/plain",
	)
	require.NoError(t, err)
	current, _, err := s.ReplaceContent(
		ctx, created.ID, created.Revision, storetest.FakeHash("d2"), 12, "text/plain",
	)
	require.NoError(t, err)

	var queued int
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM text_extraction_queue`,
	).Scan(&queued))
	assert.Equal(t, 2, queued, "the stale queue hint should exercise dequeue validation")

	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, current.BlobHash, pending[0].BlobHash)
	assert.NotEqual(t, created.BlobHash, pending[0].BlobHash)
}

func checkTextExtractionQueueDefersFailuresBehindReadyWork(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	hashes := make([]string, 65)
	for i := range hashes {
		hashes[i] = storetest.FakeHash(fmt.Sprintf("%02x", i+1))
		_, err := s.CreateFile(
			ctx, s.RootID(), fmt.Sprintf("item-%02d.txt", i+1),
			hashes[i], 1, "text/plain",
		)
		require.NoError(t, err)
	}
	notBefore := time.Now().UTC().Add(time.Hour)
	for _, hash := range hashes[:64] {
		require.NoError(t, s.DeferTextExtraction(ctx, hash, notBefore))
	}

	pending, err := s.PendingTextExtractions(ctx, 64)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, hashes[64], pending[0].BlobHash,
		"deferred failures must not starve later ready work")
}
