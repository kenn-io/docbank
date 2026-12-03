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
		roles := quotedOwner + "," + quotedRuntime + "," + quotedNoLogin
		_, err := admin.ExecContext(cleanupCtx, "DROP OWNED BY "+roles+"; DROP ROLE "+roles)
		require.NoError(t, err)
	})
	exec(admin, "GRANT CREATE ON DATABASE "+quotedDatabase+" TO "+quotedOwner)
	exec(admin, "REVOKE TEMPORARY ON DATABASE "+quotedDatabase+" FROM PUBLIC")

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
	// The vector index creates and drops its own per-generation tables, but
	// the runtime cannot change tables setup created.
	exec(runtime, "CREATE TABLE documents.vector_scratch (id int); DROP TABLE documents.vector_scratch")
	for _, query := range []string{
		"UPDATE documents.vault_metadata SET schema_version=schema_version",
		"DELETE FROM documents.vault_metadata",
		"DROP TABLE documents.document_event_heads",
		"ALTER TABLE documents.document_event_heads ADD COLUMN forbidden int",
		"SELECT * FROM unrelated.data",
	} {
		_, err := runtime.ExecContext(ctx, query)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "42501", pgErr.Code)
	}
	// Use a restricted runtime connection that has real catalog privileges.
	require.ErrorContains(t, GrantPostgresRuntime(ctx, runtime, catalog, runtimeRole), "schema owner session")
	missing := PostgresCatalog{Schema: "missing", SchemaOwner: ownerRole}
	require.ErrorContains(t, GrantPostgresRuntime(ctx, owner, missing, runtimeRole), "schema does not exist")
	require.ErrorContains(t, GrantPostgresRuntime(ctx, owner, catalog, noLoginRole), "cannot log in")
	require.ErrorContains(t, GrantPostgresRuntime(ctx, owner, catalog, ownerRole), "separate runtime login")

	// Runtime has CREATE on the vault schema for per-generation pgvector
	// tables. Verify that planting an operator or function in that schema
	// cannot execute as the owner during repeated initialization or grants.
	exec(runtime, `CREATE TABLE documents.evil_probe (triggered boolean)`)
	exec(runtime, `CREATE FUNCTION documents.evil_eq(smallint, integer) RETURNS boolean LANGUAGE plpgsql AS $$
		BEGIN
			INSERT INTO documents.evil_probe VALUES (true);
			RETURN $1 = $2;
		END;
	$$`)
	exec(runtime, `CREATE OPERATOR documents.= (LEFTARG = smallint, RIGHTARG = integer, PROCEDURE = documents.evil_eq)`)
	exec(runtime, `CREATE FUNCTION documents.evil_text_eq(text, text) RETURNS boolean LANGUAGE plpgsql AS $$
		BEGIN
			INSERT INTO documents.evil_probe VALUES (true);
			RETURN $1 = $2;
		END;
	$$`)
	exec(runtime, `CREATE OPERATOR documents.= (LEFTARG = text, RIGHTARG = text, PROCEDURE = documents.evil_text_eq)`)

	_, err = InitializePostgres(ctx, owner, catalog, root)
	require.NoError(t, err, "repeated initialization must stay safe with runtime-created schema objects")
	require.NoError(t, GrantPostgresRuntime(ctx, owner, catalog, runtimeRole))
	var triggered int
	require.NoError(t, runtime.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents.evil_probe`).Scan(&triggered))
	require.Zero(t, triggered, "owner reinitialization must never execute runtime-planted operators")

	// A pristine target that already contains runtime-planted schema objects
	// must be refused before owner initialization or restore binds it.
	pristine := PostgresCatalog{Schema: "pristine_check", SchemaOwner: ownerRole}
	release = pgtest.ReserveSchemaInstall(t)
	_, err = SetupPostgres(ctx, owner, pristine)
	release()
	require.NoError(t, err)
	require.NoError(t, GrantPostgresRuntime(ctx, owner, pristine, runtimeRole))
	exec(runtime, `CREATE FUNCTION pristine_check.planted() RETURNS integer LANGUAGE sql AS 'SELECT 1'`)
	_, err = InitializePostgres(ctx, owner, pristine, filepath.Join(t.TempDir(), "pristine-vault"))
	require.ErrorContains(t, err, "non-owner schema objects")
}
