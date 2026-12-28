package storetest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
)

// CopyRetentionStore: Copy native SQLite fixtures only after their producing operations have run.
// PostgreSQL executes the cleanup through its runtime role and canonical DDL.
func CopyRetentionStore(t *testing.T, source *store.Store) (*store.Store, *sql.DB) {
	t.Helper()
	setup, owner, login := NewTemplateDatabase(t)
	target := OpenPostgresStore(t, owner, login)
	_, err := setup.ExecContext(t.Context(), `UPDATE documents.vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	target.Vault = source.Vault
	tables := append(append([]string{}, PostgresEnrollmentCatalogs...), "blob_locations", "blob_packs", "blob_pack_entries", "photo_source_claims", "photo_timeline", "photo_technical_metadata_state", "document_event_state", "document_event_generations", "document_event_heads", "document_events", "document_event_actors", "document_event_primaries", "document_event_dirty", "text_searchable_versions", "text_extraction_queue")
	CopyStoreCatalogFixture(t, source, setup, tables)
	target.PrimaryStoreID = source.PrimaryStoreID
	return target, setup
}

func CheckRetentionMetadata(t *testing.T, s *store.Store) {
	t.Helper()
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		high, err := s.AuditNodeSequence(t.Context(), tx)
		if err != nil {
			return err
		}
		return s.ValidateMetadataState(t.Context(), tx, high)
	}))
}
