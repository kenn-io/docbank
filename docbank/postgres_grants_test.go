package docbank

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/store"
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
		for _, schema := range []string{"pristine_mid", "pristine_locked", "pristine_check", "unrelated", "documents"} {
			_, err := admin.ExecContext(cleanupCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		}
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

	// Export a minimal valid metadata snapshot from a temporary SQLite store to
	// drive concurrent PostgreSQL owner import regression checks.
	sqliteVault, err := store.Open(ctx, filepath.Join(t.TempDir(), "seed.db"), store.DefaultSQLiteDriver())
	require.NoError(t, err)
	var snapshot bytes.Buffer
	require.NoError(t, sqliteVault.ExportMetadata(ctx, &snapshot))
	require.NoError(t, sqliteVault.Close())

	// 1. Holding a row lock on bootstrap nodes cannot let a runtime session
	// inject setval() after pristine validation and execute it as owner.
	lockedTarget := PostgresCatalog{Schema: "pristine_locked", SchemaOwner: ownerRole}
	release = pgtest.ReserveSchemaInstall(t)
	_, err = SetupPostgres(ctx, owner, lockedTarget)
	release()
	require.NoError(t, err)
	require.NoError(t, GrantPostgresRuntime(ctx, owner, lockedTarget, runtimeRole))

	lockTx, err := runtime.BeginTx(ctx, nil)
	require.NoError(t, err)
	var rootID int64
	require.NoError(t, lockTx.QueryRowContext(ctx, `SELECT id FROM pristine_locked.nodes WHERE parent_id IS NULL FOR UPDATE`).Scan(&rootID))

	lockedDone := make(chan error, 1)
	go func() {
		lockedDone <- store.ImportPostgresMetadata(ctx, owner, lockedTarget.schemaConfig(), bytes.NewReader(snapshot.Bytes()))
	}()
	// PostgreSQL has no notification for a lock waiter, so observe pg_locks
	// directly until the owner import blocks on pristine_locked.nodes.
	for waiting := false; !waiting; {
		select {
		case importErr := <-lockedDone:
			require.FailNowf(t, "owner import finished before waiting on locked nodes", "err=%v", importErr)
		default:
		}
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pg_catalog.pg_locks l
			JOIN pg_catalog.pg_class c ON c.oid = l.relation
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'pristine_locked' AND c.relname = 'nodes' AND NOT l.granted)`).Scan(&waiting))
	}

	_, err = lockTx.ExecContext(ctx, `CREATE FUNCTION pristine_locked.setval(text, bigint, boolean) RETURNS bigint LANGUAGE plpgsql AS $$
		BEGIN
			INSERT INTO documents.evil_probe VALUES (true);
			RETURN $2;
		END;
	$$`)
	require.NoError(t, err)
	require.NoError(t, lockTx.Commit())
	require.ErrorContains(t, <-lockedDone, "non-owner schema objects")

	// 2. Even if a runtime session injects setval() mid-import after pristine
	// validation has already passed, pg_catalog.setval must never execute it
	// and the pre-commit check must reject and roll back the import.
	midTarget := PostgresCatalog{Schema: "pristine_mid", SchemaOwner: ownerRole}
	release = pgtest.ReserveSchemaInstall(t)
	_, err = SetupPostgres(ctx, owner, midTarget)
	release()
	require.NoError(t, err)
	require.NoError(t, GrantPostgresRuntime(ctx, owner, midTarget, runtimeRole))

	injected := false
	midReader := &hookReader{
		r: strings.NewReader(snapshot.String()),
		onFirstRead: func() {
			if injected {
				return
			}
			injected = true
			exec(runtime, `CREATE FUNCTION pristine_mid.setval(text, bigint, boolean) RETURNS bigint LANGUAGE plpgsql AS $$
				BEGIN
					INSERT INTO documents.evil_probe VALUES (true);
					RETURN $2;
				END;
			$$`)
			exec(runtime, `CREATE FUNCTION pristine_mid.convert_from(bytea, text) RETURNS text LANGUAGE plpgsql AS $$
				BEGIN
					INSERT INTO documents.evil_probe VALUES (true);
					RETURN pg_catalog.convert_from($1, 'UTF8');
				END;
			$$`)
		},
	}
	err = store.ImportPostgresMetadata(ctx, owner, midTarget.schemaConfig(), midReader)
	require.ErrorContains(t, err, "non-owner schema objects")

	require.NoError(t, runtime.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents.evil_probe`).Scan(&triggered))
	require.Zero(t, triggered, "concurrent runtime-planted functions must never execute as owner during import")
}

type hookReader struct {
	r           io.Reader
	onFirstRead func()
}

func (h *hookReader) Read(p []byte) (int, error) {
	if h.onFirstRead != nil {
		h.onFirstRead()
	}
	return h.r.Read(p)
}
