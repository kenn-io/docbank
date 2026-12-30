package storetest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

const LegacyMigrationTimestamp = "2026-08-22T12:00:00.000000000Z"

// SeedCachedPlainText: Seed the cache as it existed before extraction published rendition heads.
func SeedCachedPlainText(t *testing.T, s *store.Store, hash, text string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		result := peoplestore.ExtractionResult{BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: text}
		if err := s.StoreExtractionTx(ctx, tx, result, LegacyMigrationTimestamp); err != nil {
			return err
		}
		if err := s.ReplaceContentFTSTx(ctx, tx, result); err != nil {
			return err
		}
		return peoplestore.FinishTextExtractionTx(ctx, tx, hash)
	}))
}

func SeedLegacyMigrationRow(
	t *testing.T, s *store.Store, name, hashSuffix string, result peoplestore.ExtractionResult,
) string {
	t.Helper()
	hash := FakeHash(hashSuffix)
	node := MustFile(t, s, s.RootID(), name, hash, 32, "text/plain")
	require.NotEmpty(t, node.CurrentVersionID)
	result.BlobHash = hash
	require.NoError(t, s.RecordExtraction(t.Context(), result))
	return hash
}
