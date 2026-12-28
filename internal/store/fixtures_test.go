package store_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/storetest"
)

// The must helpers are the setup steps that tests share. Each one fails the
// test when its step fails. Call the Store method directly when its error, or
// a result that the helper leaves out, is what the test checks.

// requireImportRefused imports a backup into a new vault and requires that the
// import fails with message and leaves that vault as it was.
func requireImportRefused(t *testing.T, export []byte, message string) {
	t.Helper()
	target := storetest.New(t)
	vaultID := target.VaultID()

	err := target.ImportMetadata(t.Context(), bytes.NewReader(export))
	require.ErrorContains(t, err, message)

	require.Equal(t, vaultID, target.VaultID())
	var storedVaultID string
	var nodes, imported int
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT vault_uid FROM vault_metadata WHERE singleton=1),
		(SELECT COUNT(*) FROM nodes),
		(SELECT COUNT(*) FROM tags)+(SELECT COUNT(*) FROM ingests)+(SELECT COUNT(*) FROM provenance)+
		(SELECT COUNT(*) FROM extracted_text)+(SELECT COUNT(*) FROM watch_sources)+
		(SELECT COUNT(*) FROM audit_records)+(SELECT COUNT(*) FROM audit_scopes)`,
	).Scan(&storedVaultID, &nodes, &imported))
	require.Equal(t, vaultID, storedVaultID)
	require.Equal(t, 1, nodes, "a refused import must leave only the root")
	require.Zero(t, imported, "a refused import must not keep records")
}
