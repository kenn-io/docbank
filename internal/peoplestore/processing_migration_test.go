package peoplestore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// Mutation caught: reusing the ordinary enqueue upsert on migration retry
// postpones already-scheduled repair work and makes convergence non-idempotent.
func checkMigrateLegacyPlainTextRetryPreservesQueuedWork(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	storetest.MustFile(t, s, s.RootID(), "stable.txt", storetest.FakeHash("76"), 32, "text/plain")
	storetest.SeedCachedPlainText(t, s, storetest.FakeHash("76"), "stable immutable legacy build")
	hash := storetest.SeedLegacyMigrationRow(t, s, "retry.txt", "75", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "synthetic retry failure",
	})
	first, err := s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)
	const scheduled = "2030-01-02T03:04:05.000000000Z"
	storetest.MustExec(t, s.DB, `UPDATE text_extraction_queue SET next_attempt_at=$1 WHERE blob_hash=$2`, scheduled, hash)

	second, err := s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)
	assert.Equal(t, first.ProfileFingerprint, second.ProfileFingerprint)
	assert.Zero(t, second.EligibleRows, "a retry with nothing new to publish reads no cached text")
	assert.Zero(t, second.MigratedBuilds)
	assert.Zero(t, second.QueuedBlobs)
	var stored string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT next_attempt_at FROM text_extraction_queue WHERE blob_hash=$1`, hash,
	).Scan(&stored))
	assert.Equal(t, scheduled, stored)
	for _, table := range []string{
		"rendition_lexical_generations", "rendition_lexical_generation_manifests",
	} {
		var count int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&count))
		assert.Equal(t, 1, count, table)
	}
}
