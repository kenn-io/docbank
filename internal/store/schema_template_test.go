package store_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestNewVaultFollowsEmbeddedSchemaChange(t *testing.T) { //nolint:paralleltest // swaps the package-level SchemaSQL
	originalSchema := store.SchemaSQL
	t.Cleanup(func() { store.SchemaSQL = originalSchema })
	// The first vault leaves a template of the embedded schema behind.
	first, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
	require.NoError(t, err)
	require.NoError(t, first.Close())

	store.SchemaSQL = schemaSQLWithAddedColumn(t, originalSchema, "blobs", "synthetic_template_column")
	s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	columns, err := store.QueryTableColumns(t.Context(), s.DB, "blobs")
	require.NoError(t, err)
	assert.Contains(t, columns, "synthetic_template_column")
}

func TestOpenBootstrapsVaultCopiedFromSchemaTemplate(t *testing.T) {
	t.Parallel()
	// Another opener can publish the template and not have bootstrapped it
	// yet when this open inspects the file.
	dbPath := filepath.Join(t.TempDir(), "docbank.db")
	store.CreateFromSchemaTemplate(t.Context(), dbPath, corestore.DefaultSQLiteDriver())
	template, err := corestore.DefaultSQLiteDriver().Open(dbPath, docsqlite.OpenOptions{
		Access: docsqlite.ReadOnlyImmutable, TransactionMode: docsqlite.Deferred,
	})
	require.NoError(t, err)
	var versionColumns, identityRows int
	require.NoError(t, template.QueryRowContext(t.Context(), `
		SELECT (SELECT COUNT(*) FROM pragma_table_info('vault_metadata') WHERE name = 'schema_version'),
		       (SELECT COUNT(*) FROM vault_metadata)`).Scan(&versionColumns, &identityRows))
	require.NoError(t, template.Close())
	require.Equal(t, 1, versionColumns, "the template must carry the versioned vault_metadata table")
	require.Zero(t, identityRows, "the template must not carry a vault identity")

	s, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	require.NoError(t, corestore.ValidateUUIDv4(s.VaultID()))
	var version int
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT schema_version FROM vault_metadata WHERE singleton = 1`).Scan(&version))
	assert.Equal(t, vaultrecord.CurrentStorageSchemaVersion, version)
}

func TestOpenRefusesPopulatedVaultWithoutIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "docbank.db")
	s, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	storetest.MustDir(t, s, s.RootID(), "kept")
	storetest.MustTag(t, s, "kept-tag")
	_, err = s.WriteDB.ExecContext(ctx, `DELETE FROM vault_metadata`)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	reopened, err := store.Open(ctx, dbPath)
	if reopened != nil {
		require.NoError(t, reopened.Close())
	}
	require.ErrorContains(t, err, "vault has data but no vault_metadata identity row")

	db, err := corestore.DefaultSQLiteDriver().Open(dbPath, docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	var identityRows, keptDirs, keptTags int
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM vault_metadata),
		       (SELECT COUNT(*) FROM nodes WHERE name = 'kept' AND kind = 'dir'),
		       (SELECT COUNT(*) FROM tags WHERE name = 'kept-tag')`).Scan(&identityRows, &keptDirs, &keptTags))
	assert.Zero(t, identityRows, "a refused open must not mint a new vault identity")
	assert.Equal(t, 1, keptDirs)
	assert.Equal(t, 1, keptTags)
}
