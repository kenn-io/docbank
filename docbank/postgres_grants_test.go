package docbank

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/store/pgschema"
)

func TestGrantRuntimePostgres(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	admin, _ := pgtest.NewDatabase(t)
	var database string
	require.NoError(t, admin.QueryRowContext(ctx, "SELECT current_database()").Scan(&database))
	quotedDatabase := pgx.Identifier{database}.Sanitize()
	ownerRole := "owner_" + uuid.New().String()
	runtimeRole := "runtime_" + uuid.New().String()
	noLoginRole := "no_login_" + uuid.New().String()
	quotedOwner := pgx.Identifier{ownerRole}.Sanitize()
	quotedRuntime := pgx.Identifier{runtimeRole}.Sanitize()
	quotedNoLogin := pgx.Identifier{noLoginRole}.Sanitize()

	exec := func(db *sql.DB, query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	exec(admin, "CREATE ROLE "+quotedOwner+" LOGIN PASSWORD 'fixture'")
	exec(admin, "CREATE ROLE "+quotedRuntime+" LOGIN PASSWORD 'fixture'")
	exec(admin, "CREATE ROLE "+quotedNoLogin+" NOLOGIN")
	t.Cleanup(func() {
		cleanupCtx := context.WithoutCancel(ctx)
		for _, schema := range []string{"documents_vectors", "unrelated", "documents"} {
			_, err := admin.ExecContext(cleanupCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		}
		roles := quotedOwner + "," + quotedRuntime + "," + quotedNoLogin
		_, err := admin.ExecContext(cleanupCtx, "DROP OWNED BY "+roles+"; DROP ROLE "+roles)
		require.NoError(t, err)
	})
	exec(admin, "GRANT CREATE ON DATABASE "+quotedDatabase+" TO "+quotedOwner)
	exec(admin, "REVOKE TEMPORARY ON DATABASE "+quotedDatabase+" FROM PUBLIC")
	var vectorAvailable bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_available_extensions WHERE name='vector')`).Scan(&vectorAvailable))
	var vectorSupported bool
	if vectorAvailable {
		exec(admin, "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public")
		var extVersion string
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT extversion FROM pg_extension WHERE extname='vector'`).Scan(&extVersion))
		vectorSupported = pgschema.VectorExtensionSupported(extVersion)
	}

	connect := func(role string) *sql.DB {
		t.Helper()
		cfg := pgtest.ServerConfig(t)
		cfg.Database = database
		cfg.User = role
		cfg.Password = "fixture"
		db := stdlib.OpenDB(*cfg)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
	owner := connect(ownerRole)
	runtime := connect(runtimeRole)

	catalog := PostgresCatalog{Schema: "documents", SchemaOwner: ownerRole}
	root := filepath.Join(t.TempDir(), "vault")
	release := pgtest.ReserveSchemaInstall(t)
	_, err := InitializePostgres(ctx, owner, catalog, root)
	release()
	require.NoError(t, err)
	require.ErrorContains(t, GrantPostgresRuntime(ctx, owner, catalog, runtimeRole), "TEMPORARY")
	exec(admin, "GRANT TEMPORARY ON DATABASE "+quotedDatabase+" TO "+quotedRuntime)
	exec(owner, "CREATE SCHEMA unrelated; CREATE TABLE unrelated.data (id INT)")
	require.NoError(t, GrantPostgresRuntime(ctx, owner, catalog, runtimeRole))

	// The embedded application can write workflow data.
	exec(runtime, "UPDATE documents.document_event_heads SET content_version_id=content_version_id")

	exec(runtime, "CREATE TEMP TABLE scratch (id int)")
	// When pgvector is installed, Kit's pgvector store creates per-generation
	// chunk tables in the companion <schema>_vectors schema, while the metadata
	// schema itself always forbids runtime object creation.
	var hasVectorSchema bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname='documents_vectors')`).Scan(&hasVectorSchema))
	require.Equal(t, vectorSupported, hasVectorSchema)
	if hasVectorSchema {
		exec(runtime, "CREATE TABLE documents_vectors.vector_scratch (id int)")
	}
	for _, query := range []string{
		"UPDATE documents.vault_metadata SET schema_version=schema_version",
		"DELETE FROM documents.vault_metadata",
		"CREATE TABLE documents.forbidden (id int)",
		"CREATE FUNCTION documents.forbidden_fn() RETURNS integer LANGUAGE sql AS 'SELECT 1'",
		"DROP TABLE documents.document_event_heads",
		"ALTER TABLE documents.document_event_heads ADD COLUMN forbidden int",
		"SELECT * FROM unrelated.data",
	} {
		_, err := runtime.ExecContext(ctx, query)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "42501", pgErr.Code)
	}
	// Owner re-initialization and repeated runtime grants stay clean even when
	// runtime already owns tables in the companion vector chunks schema.
	_, err = InitializePostgres(ctx, owner, catalog, root)
	require.NoError(t, err)
	require.NoError(t, GrantPostgresRuntime(ctx, owner, catalog, runtimeRole))
	if hasVectorSchema {
		exec(runtime, "DROP TABLE documents_vectors.vector_scratch")
	}

	// Use a restricted runtime connection that has real catalog privileges.
	require.ErrorContains(t, GrantPostgresRuntime(ctx, runtime, catalog, runtimeRole), "schema owner session")
	missing := PostgresCatalog{Schema: "missing", SchemaOwner: ownerRole}
	require.ErrorContains(t, GrantPostgresRuntime(ctx, owner, missing, runtimeRole), "schema does not exist")
	require.ErrorContains(t, GrantPostgresRuntime(ctx, owner, catalog, noLoginRole), "cannot log in")
	require.ErrorContains(t, GrantPostgresRuntime(ctx, owner, catalog, ownerRole), "separate runtime login")
}
