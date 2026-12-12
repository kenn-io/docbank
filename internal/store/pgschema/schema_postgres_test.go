package pgschema

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/pgtest"
)

func setupFreshSchema(t *testing.T, db *sql.DB, cfg Config) (uuid.UUID, error) {
	t.Helper()
	release := pgtest.ReserveSchemaInstall(t)
	defer release()
	return Setup(t.Context(), db, cfg)
}

func TestSchemaRequiresUTF8(t *testing.T) {
	t.Parallel()
	admin, owner := pgtest.NewDatabase(t)
	name := fmt.Sprintf("ascii_%x", uuid.New())
	quotedName := pgx.Identifier{name}.Sanitize()
	_, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+quotedName+" TEMPLATE template0 ENCODING 'SQL_ASCII' LOCALE_PROVIDER libc LC_COLLATE 'C' LC_CTYPE 'C'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE "+quotedName+" WITH (FORCE)")
		require.NoError(t, err)
	})
	c, err := pgx.ParseConfig(os.Getenv("DOCBANK_TEST_POSTGRES_DSN"))
	require.NoError(t, err)
	c.Database = name
	db := stdlib.OpenDB(*c)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	cfg := Config{Schema: "documents", SchemaOwner: owner}
	_, err = Setup(t.Context(), db, cfg)
	require.ErrorContains(t, err, "requires UTF8 database encoding; got SQL_ASCII")
	var exists bool
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname='documents')`).Scan(&exists))
	require.False(t, exists, "setup must reject the encoding before installing a schema")
	_, err = Validate(t.Context(), db, cfg)
	require.ErrorContains(t, err, "requires UTF8 database encoding; got SQL_ASCII")
}

func TestSetupPreservesIdentity(t *testing.T) {
	t.Parallel()
	db, owner := pgtest.NewDatabase(t)
	cfg := Config{Schema: "documents", SchemaOwner: owner}
	id, err := setupFreshSchema(t, db, cfg)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil(), id)
	var version int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT schema_version FROM documents.vault_metadata`).Scan(&version))
	require.Equal(t, len(migrations), version)
	var installed string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT schema_fingerprint FROM documents.vault_metadata`).Scan(&installed))
	require.Equal(t, migrations[version-1].fingerprint, installed)
	var rootID, childID int64
	var rootCreated string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id,created_at FROM documents.nodes WHERE parent_id IS NULL`).Scan(&rootID, &rootCreated))
	const childTime = "2026-01-01T00:00:00.000000000Z"
	require.NoError(t, db.QueryRowContext(t.Context(), `WITH allocated AS (UPDATE documents.node_allocation SET high_water=high_water+1 WHERE singleton=1 RETURNING high_water)
		INSERT INTO documents.nodes(id,parent_id,name,kind,created_at,modified_at)
		SELECT high_water,$1,'kept','dir',$2,$2 FROM allocated RETURNING id`, rootID, childTime).Scan(&childID))
	var primary, epoch string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT store_id,ownership_epoch FROM documents.blob_stores WHERE role='primary'`).Scan(&primary, &epoch))
	var bindingEpoch, publicationEpoch int64
	var fingerprint, peopleUpdated string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT binding_epoch,publication_epoch,resolver_fingerprint,updated_at FROM documents.document_people_state WHERE singleton=1`).Scan(&bindingEpoch, &publicationEpoch, &fingerprint, &peopleUpdated))
	assert.Equal(t, int64(1), bindingEpoch)
	assert.Equal(t, int64(1), publicationEpoch)
	assert.Empty(t, fingerprint)
	assert.Equal(t, rootCreated, peopleUpdated)
	_, err = db.ExecContext(t.Context(), `UPDATE documents.document_people_state SET binding_epoch=2,publication_epoch=3,updated_at=$1 WHERE singleton=1`, childTime)
	require.NoError(t, err)
	again, err := Setup(t.Context(), db, cfg)
	require.NoError(t, err)
	assert.Equal(t, id, again)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT binding_epoch,publication_epoch,updated_at FROM documents.document_people_state WHERE singleton=1`).Scan(&bindingEpoch, &publicationEpoch, &peopleUpdated))
	assert.Equal(t, int64(2), bindingEpoch)
	assert.Equal(t, int64(3), publicationEpoch)
	assert.Equal(t, childTime, peopleUpdated)
	var keptPrimary, keptEpoch string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT store_id,ownership_epoch FROM documents.blob_stores WHERE role='primary'`).Scan(&keptPrimary, &keptEpoch))
	assert.Equal(t, primary, keptPrimary)
	assert.Equal(t, epoch, keptEpoch)
	var keptRootID, keptParent int64
	var keptCreated, keptName string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id,created_at FROM documents.nodes WHERE parent_id IS NULL`).Scan(&keptRootID, &keptCreated))
	assert.Equal(t, rootID, keptRootID)
	assert.Equal(t, rootCreated, keptCreated)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT parent_id,name,created_at FROM documents.nodes WHERE id=$1`, childID).Scan(&keptParent, &keptName, &keptCreated))
	assert.Equal(t, rootID, keptParent)
	assert.Equal(t, "kept", keptName)
	assert.Equal(t, childTime, keptCreated)
	var highWater int64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT high_water FROM documents.node_allocation WHERE singleton=1`).Scan(&highWater))
	assert.Equal(t, childID, highWater)
	var stored uuid.UUID
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT vault_uid FROM documents.vault_metadata WHERE singleton=1`).Scan(&stored))
	assert.Equal(t, id, stored)

	// A separate schema is a separate vault, even within the same database.
	other, err := setupFreshSchema(t, db, Config{Schema: "other_documents", SchemaOwner: owner})
	require.NoError(t, err)
	assert.NotEqual(t, id, other)
}

func TestRuntimeCannotChangeSchema(t *testing.T) {
	t.Parallel()
	admin, _ := pgtest.NewDatabase(t)
	idSuffix := uuid.New()
	owner := fmt.Sprintf("Owner \"setup\" %x", idSuffix[:])
	role := fmt.Sprintf("runtime_%x", idSuffix[:])
	quotedOwner, quotedRole := pgx.Identifier{owner}.Sanitize(), pgx.Identifier{role}.Sanitize()
	quotedAssumed := pgx.Identifier{role + "_assumed"}.Sanitize()
	quotedIndirect := pgx.Identifier{role + "_indirect"}.Sanitize()
	_, err := admin.ExecContext(t.Context(), "CREATE ROLE "+quotedOwner+" LOGIN PASSWORD 'fixture-owner-only'; CREATE ROLE "+quotedRole+" LOGIN NOINHERIT PASSWORD 'fixture-runtime-only'; CREATE ROLE "+quotedAssumed+" NOLOGIN NOINHERIT; CREATE ROLE "+quotedIndirect+" NOLOGIN NOINHERIT; GRANT "+quotedAssumed+" TO "+quotedRole+"; GRANT "+quotedIndirect+" TO "+quotedAssumed)
	require.NoError(t, err)
	t.Cleanup(func() {
		roles := strings.Join([]string{quotedRole, quotedAssumed, quotedIndirect, quotedOwner}, ", ")
		_, err := admin.ExecContext(context.Background(), "DROP OWNED BY "+roles+" CASCADE; DROP ROLE "+roles)
		require.NoError(t, err)
	})
	var database string
	require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT current_database()`).Scan(&database))
	_, err = admin.ExecContext(t.Context(), "GRANT CREATE ON DATABASE "+pgx.Identifier{database}.Sanitize()+" TO "+quotedOwner)
	require.NoError(t, err)
	connect := func(user, password, activeRole string) *sql.DB {
		c, err := pgx.ParseConfig(os.Getenv("DOCBANK_TEST_POSTGRES_DSN"))
		require.NoError(t, err)
		c.Database, c.User, c.Password = database, user, password
		if activeRole != "" {
			c.RuntimeParams["role"] = activeRole
		}
		db := stdlib.OpenDB(*c)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
	setup := connect(owner, "fixture-owner-only", "")
	runtime := connect(role, "fixture-runtime-only", "")
	cfg := Config{Schema: "documents", SchemaOwner: owner}
	id, err := setupFreshSchema(t, setup, cfg)
	require.NoError(t, err)
	_, err = admin.ExecContext(t.Context(), "GRANT USAGE ON SCHEMA documents TO "+quotedRole+"; GRANT SELECT ON documents.vault_metadata TO "+quotedRole)
	require.NoError(t, err)
	actual, err := Validate(t.Context(), runtime, cfg)
	require.NoError(t, err)
	assert.Equal(t, id, actual)
	_, err = Setup(t.Context(), runtime, cfg)
	require.Error(t, err)
	_, err = Validate(t.Context(), setup, cfg)
	require.Error(t, err, "the owner must not be accepted as a runtime credential")
	for _, tc := range []struct{ name, grant, revoke string }{
		{"schema create", "GRANT CREATE ON SCHEMA documents TO ", "REVOKE CREATE ON SCHEMA documents FROM "},
		{"identity write", "GRANT UPDATE ON documents.vault_metadata TO ", "REVOKE UPDATE ON documents.vault_metadata FROM "},
		{"identity column write", "GRANT UPDATE(vault_uid) ON documents.vault_metadata TO ", "REVOKE UPDATE(vault_uid) ON documents.vault_metadata FROM "},
		{"owner membership", "GRANT " + quotedOwner + " TO ", "REVOKE " + quotedOwner + " FROM "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, recipient := range []struct{ name, role string }{
				{"direct", quotedRole}, {"assumed", quotedAssumed}, {"indirect", quotedIndirect},
			} {
				t.Run(recipient.name, func(t *testing.T) {
					_, err := admin.ExecContext(t.Context(), tc.grant+recipient.role)
					require.NoError(t, err)
					t.Cleanup(func() {
						_, err := admin.ExecContext(context.Background(), tc.revoke+recipient.role)
						require.NoError(t, err)
					})
					_, err = Validate(t.Context(), runtime, cfg)
					require.Error(t, err)
					_, err = admin.ExecContext(t.Context(), tc.revoke+recipient.role)
					require.NoError(t, err)
					actual, err := Validate(t.Context(), runtime, cfg)
					require.NoError(t, err)
					assert.Equal(t, id, actual)
				})
			}
		})
	}
	t.Run("membership without SET or INHERIT", func(t *testing.T) {
		_, err := admin.ExecContext(t.Context(), "GRANT UPDATE ON documents.vault_metadata TO "+quotedIndirect+"; GRANT "+quotedIndirect+" TO "+quotedAssumed+" WITH SET FALSE")
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := admin.ExecContext(context.Background(), "REVOKE UPDATE ON documents.vault_metadata FROM "+quotedIndirect+"; GRANT "+quotedIndirect+" TO "+quotedAssumed+" WITH SET TRUE")
			require.NoError(t, err)
		})
		actual, err := Validate(t.Context(), runtime, cfg)
		require.NoError(t, err)
		assert.Equal(t, id, actual)
	})
	t.Run("owner login with runtime role selected", func(t *testing.T) {
		_, err := admin.ExecContext(t.Context(), "GRANT "+quotedRole+" TO "+quotedOwner+"; REVOKE CREATE ON SCHEMA documents FROM "+quotedOwner+"; REVOKE INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER ON documents.vault_metadata FROM "+quotedOwner)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := admin.ExecContext(context.Background(), "REVOKE "+quotedRole+" FROM "+quotedOwner+"; GRANT CREATE ON SCHEMA documents TO "+quotedOwner+"; GRANT INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER ON documents.vault_metadata TO "+quotedOwner)
			require.NoError(t, err)
		})
		selected := connect(owner, "fixture-owner-only", role)
		_, err = Validate(t.Context(), selected, cfg)
		require.ErrorContains(t, err, "requires a separate runtime role", "selecting a lesser role must not hide the login's privileges")
	})
	t.Run("owner upgrades a populated catalog", func(t *testing.T) {
		checkOwnerMigration(t, setup, runtime, cfg)
	})
	t.Run("schema fingerprint mismatch", func(t *testing.T) {
		var installedFingerprint string
		require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT schema_fingerprint FROM documents.vault_metadata`).Scan(&installedFingerprint))
		// Both the setup and runtime entry points must refuse incompatible
		// schemas without rewriting the fingerprint, identity or existing data.
		checkRefused := func(t *testing.T, message string) {
			t.Helper()
			var before, after sql.NullString
			query := `SELECT to_jsonb(m)->>'schema_fingerprint' FROM documents.vault_metadata m`
			require.NoError(t, admin.QueryRowContext(t.Context(), query).Scan(&before))
			_, err := Setup(t.Context(), setup, cfg)
			require.ErrorContains(t, err, message)
			_, err = Validate(t.Context(), runtime, cfg)
			require.ErrorContains(t, err, message)
			require.NoError(t, admin.QueryRowContext(t.Context(), query).Scan(&after))
			require.Equal(t, before, after)
			var kept uuid.UUID
			require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT vault_uid FROM documents.vault_metadata`).Scan(&kept))
			require.Equal(t, id, kept)
		}
		for _, fingerprint := range []string{"", strings.Repeat("0", sha256.Size*2)} {
			t.Run(fmt.Sprintf("fingerprint %q", fingerprint), func(t *testing.T) {
				_, err := admin.ExecContext(t.Context(), `UPDATE documents.vault_metadata SET schema_fingerprint=$1`, fingerprint)
				require.NoError(t, err)
				checkRefused(t, "migration history differs")
			})
		}
		_, err := admin.ExecContext(t.Context(), `UPDATE documents.vault_metadata SET schema_fingerprint=$1`, installedFingerprint)
		require.NoError(t, err)
		actual, err := Validate(t.Context(), runtime, cfg)
		require.NoError(t, err)
		require.Equal(t, id, actual)
		t.Run("fingerprint-only development layout", func(t *testing.T) {
			_, err := admin.ExecContext(t.Context(), `ALTER TABLE documents.vault_metadata DROP COLUMN schema_version`)
			require.NoError(t, err)
			checkRefused(t, "unsupported table layout")
		})
	})
}

func TestSetupRefusesUnownedOrInvalidState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, prepare string }{
		{"empty schema", `CREATE SCHEMA documents`},
		{"unrelated schema", `CREATE SCHEMA documents; CREATE TABLE documents.kept(value text); INSERT INTO documents.kept VALUES('keep me')`},
		{"wrong singleton", `UPDATE documents.vault_metadata SET singleton=2`},
		{"multiple identities", `INSERT INTO documents.vault_metadata(singleton,vault_uid,schema_version,schema_fingerprint) SELECT 2,'11111111-1111-4111-8111-111111111111',schema_version,schema_fingerprint FROM documents.vault_metadata`},
		{"missing identity", `DELETE FROM documents.vault_metadata`},
		{"nil identity", `UPDATE documents.vault_metadata SET vault_uid='00000000-0000-0000-0000-000000000000'`},
		{"wrong table shape", `ALTER TABLE documents.vault_metadata DROP CONSTRAINT vault_metadata_pkey`},
		{"wrong schema owner", `ALTER SCHEMA documents OWNER TO pg_database_owner`},
		{"wrong table owner", `ALTER TABLE documents.vault_metadata OWNER TO pg_database_owner`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, owner := pgtest.NewDatabase(t)
			cfg := Config{Schema: "documents", SchemaOwner: owner}
			if tc.name != "empty schema" && tc.name != "unrelated schema" {
				_, err := setupFreshSchema(t, db, cfg)
				require.NoError(t, err)
			}
			_, err := db.ExecContext(t.Context(), tc.prepare)
			require.NoError(t, err)
			_, err = Setup(t.Context(), db, cfg)
			require.Error(t, err)
			if tc.name == "unrelated schema" {
				var kept string
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT value FROM documents.kept`).Scan(&kept))
				assert.Equal(t, "keep me", kept)
			}
		})
	}
}

func TestSetupRollsBackFailedCommit(t *testing.T) {
	t.Parallel()
	db, owner := pgtest.NewDatabase(t)
	// A deferred trigger fails after setup has created and validated the identity.
	// This exercises the commit boundary, not just an early syntax failure.
	_, err := db.ExecContext(t.Context(), `
		CREATE FUNCTION public.reject_identity_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'test deferred commit failure'; END $$;
		CREATE FUNCTION public.install_commit_failure() RETURNS event_trigger LANGUAGE plpgsql AS $$
		BEGIN
		  IF EXISTS (SELECT 1 FROM pg_event_trigger_ddl_commands()
		      WHERE object_identity='documents.vault_metadata' AND command_tag='CREATE TABLE') THEN
		    CREATE CONSTRAINT TRIGGER reject_commit AFTER INSERT ON documents.vault_metadata
		    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.reject_identity_commit();
		  END IF;
		END $$;
		CREATE EVENT TRIGGER install_failure ON ddl_command_end WHEN TAG IN ('CREATE TABLE')
		EXECUTE FUNCTION public.install_commit_failure();`)
	require.NoError(t, err)
	_, err = setupFreshSchema(t, db, Config{Schema: "documents", SchemaOwner: owner})
	require.ErrorContains(t, err, "test deferred commit failure")
	var exists bool
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname='documents')`).Scan(&exists))
	assert.False(t, exists, "failed commit must not publish a schema or identity")
	_, err = db.ExecContext(t.Context(), `DROP EVENT TRIGGER install_failure`)
	require.NoError(t, err)
	_, err = setupFreshSchema(t, db, Config{Schema: "documents", SchemaOwner: owner})
	require.NoError(t, err)
}

func TestConcurrentSetup(t *testing.T) {
	t.Parallel()
	db, owner := pgtest.NewDatabase(t)
	cfg := Config{Schema: "documents", SchemaOwner: owner}
	const count = 6
	ids := make([]uuid.UUID, count)
	errs := make([]error, count)
	// The calls race for one schema; only the first installs it.
	release := pgtest.ReserveSchemaInstall(t)
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() { ids[i], errs[i] = Setup(t.Context(), db, cfg) })
	}
	wg.Wait()
	release()
	for i := range count {
		require.NoError(t, errs[i])
		assert.Equal(t, ids[0], ids[i])
	}
}

func TestSetupCancellationDoesNotPublish(t *testing.T) {
	t.Parallel()
	db, owner := pgtest.NewDatabase(t)
	cfg := Config{Schema: "documents", SchemaOwner: owner}
	release := pgtest.ReserveSchemaInstall(t)
	defer release()
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('docbank:metadata:' || $1, 0))`, cfg.Schema)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := Setup(ctx, db, cfg); done <- err }()
	// Cancel only after PostgreSQL reports that setup is waiting for our lock.
	// PostgreSQL has no notification for a lock waiter, so ask until it
	// reports one. The timeout bounds a broken test; it does not decide when
	// to cancel.
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelWait()
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("setup returned while our lock was held: %v", err)
		default:
		}
		require.NoError(t, db.QueryRowContext(waitCtx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event='advisory')`).Scan(&waiting))
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	var exists bool
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname='documents')`).Scan(&exists))
	assert.False(t, exists)
	require.NoError(t, tx.Rollback())
	_, err = Setup(t.Context(), db, cfg)
	require.NoError(t, err)
}

func TestSetupUsesPreinstalledVectorExtensionInCustomSchema(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, owner := pgtest.NewDatabase(t)
	var available bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_available_extensions WHERE name='vector')`).Scan(&available))
	if !available {
		t.Skip("pgvector extension not available on test server")
	}
	_, err := db.ExecContext(ctx, `CREATE SCHEMA extensions; CREATE EXTENSION vector WITH SCHEMA extensions`)
	require.NoError(t, err)
	var extVersion string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT extversion FROM pg_extension WHERE extname='vector'`).Scan(&extVersion))
	if !VectorExtensionSupported(extVersion) {
		t.Skipf("installed pgvector %s is below 0.8.0", extVersion)
	}
	cfg := Config{Schema: "documents", SchemaOwner: owner}
	_, err = setupFreshSchema(t, db, cfg)
	require.NoError(t, err)
	var extSchema string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='vector'`).Scan(&extSchema))
	assert.Equal(t, "extensions", extSchema, "setup must keep preinstalled pgvector in its existing schema")
	var chunksSchemaExists, generationsExists bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname='documents_vectors')`).Scan(&chunksSchemaExists))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT to_regclass('documents.vector_store_generations') IS NOT NULL`).Scan(&generationsExists))
	assert.True(t, chunksSchemaExists, "setup must create companion <schema>_vectors schema")
	assert.True(t, generationsExists, "setup must install vector_store_generations table")
}

func TestSetupAndGrantCompanionVectorSchemaBoundaries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	admin, _ := pgtest.NewDatabase(t)
	var available bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_available_extensions WHERE name='vector')`).Scan(&available))
	if !available {
		t.Skip("pgvector extension not available on test server")
	}
	_, err := admin.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public`)
	require.NoError(t, err)
	var extVersion string
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT extversion FROM pg_extension WHERE extname='vector'`).Scan(&extVersion))
	if !VectorExtensionSupported(extVersion) {
		t.Skipf("installed pgvector %s is below 0.8.0", extVersion)
	}

	var database string
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT current_database()`).Scan(&database))
	idSuffix := uuid.New()
	owner := fmt.Sprintf("owner_nocreate_%x", idSuffix[:])
	runtimeRole := fmt.Sprintf("runtime_nocreate_%x", idSuffix[:])
	quotedOwner := pgx.Identifier{owner}.Sanitize()
	quotedRuntime := pgx.Identifier{runtimeRole}.Sanitize()
	_, err = admin.ExecContext(ctx, "CREATE ROLE "+quotedOwner+" LOGIN PASSWORD 'fixture'; CREATE ROLE "+quotedRuntime+" LOGIN PASSWORD 'fixture'")
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx := context.WithoutCancel(ctx)
		for _, s := range []string{"documents", "documents_vectors", "unrelated_vault", "unrelated_vault_vectors"} {
			_, err := admin.ExecContext(cleanupCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{s}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		}
		_, err := admin.ExecContext(cleanupCtx, "DROP OWNED BY "+quotedRuntime+", "+quotedOwner+" CASCADE; DROP ROLE "+quotedRuntime+", "+quotedOwner)
		require.NoError(t, err)
	})

	connect := func(role string) *sql.DB {
		c, err := pgx.ParseConfig(os.Getenv("DOCBANK_TEST_POSTGRES_DSN"))
		require.NoError(t, err)
		c.Database, c.User, c.Password = database, role, "fixture"
		db := stdlib.OpenDB(*c)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
	ownerDB := connect(owner)

	// 1. Existing vault whose owner does NOT have CREATE ON DATABASE: first
	// install with CREATE, drop vector objects, revoke CREATE ON DATABASE, and
	// verify Setup still succeeds (degrading cleanly instead of failing).
	_, err = admin.ExecContext(ctx, "GRANT CREATE ON DATABASE "+pgx.Identifier{database}.Sanitize()+" TO "+quotedOwner)
	require.NoError(t, err)
	cfg := Config{Schema: "documents", SchemaOwner: owner}
	_, err = setupFreshSchema(t, ownerDB, cfg)
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `DROP SCHEMA documents_vectors CASCADE; DROP TABLE documents.vector_store_stamps, documents.vector_store_generations`)
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, "REVOKE CREATE ON DATABASE "+pgx.Identifier{database}.Sanitize()+" FROM "+quotedOwner)
	require.NoError(t, err)
	_, err = Setup(ctx, ownerDB, cfg)
	require.NoError(t, err, "setup must degrade cleanly when owner lacks database CREATE")
	var vecExists bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT to_regclass('documents.vector_store_generations') IS NOT NULL`).Scan(&vecExists))
	assert.False(t, vecExists)

	// Pre-creating an empty companion schema owned by SchemaOwner (even with
	// ALTER DEFAULT PRIVILEGES set) lets Setup adopt it and enable vector
	// storage without database CREATE.
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA documents_vectors AUTHORIZATION "+quotedOwner)
	require.NoError(t, err)
	_, err = ownerDB.ExecContext(ctx, "ALTER DEFAULT PRIVILEGES IN SCHEMA documents_vectors GRANT SELECT ON TABLES TO "+quotedRuntime)
	require.NoError(t, err)
	_, err = Setup(ctx, ownerDB, cfg)
	require.NoError(t, err)
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT to_regclass('documents.vector_store_generations') IS NOT NULL`).Scan(&vecExists))
	assert.True(t, vecExists, "setup must adopt a pre-created empty companion schema owned by SchemaOwner")

	// 2. GrantRuntime must never grant access to an unrelated non-empty
	// same-owner <schema>_vectors schema — even when it holds only a
	// text-search configuration rather than tables or functions.
	_, err = admin.ExecContext(ctx, "GRANT CREATE ON DATABASE "+pgx.Identifier{database}.Sanitize()+" TO "+quotedOwner)
	require.NoError(t, err)
	_, err = ownerDB.ExecContext(ctx, "CREATE SCHEMA unrelated_vault_vectors; CREATE TEXT SEARCH CONFIGURATION unrelated_vault_vectors.custom_cfg (COPY = pg_catalog.simple)")
	require.NoError(t, err)
	unrelatedCfg := Config{Schema: "unrelated_vault", SchemaOwner: owner}
	_, err = setupFreshSchema(t, ownerDB, unrelatedCfg)
	require.NoError(t, err)
	require.NoError(t, GrantRuntime(ctx, ownerDB, unrelatedCfg, runtimeRole))
	var runtimeCanCreate bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT has_schema_privilege($1, 'unrelated_vault_vectors', 'CREATE')`, runtimeRole).Scan(&runtimeCanCreate))
	assert.False(t, runtimeCanCreate, "GrantRuntime must never grant CREATE on an unrelated same-owner schema")

	// 3. Reinstalling a fresh metadata schema OR enabling pgvector for the
	// first time on an existing metadata schema must refuse a leftover
	// non-empty companion schema from a dropped vault.
	_, err = ownerDB.ExecContext(ctx, `CREATE TABLE documents_vectors.leftover(id int)`)
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `DROP TABLE documents.vector_store_stamps, documents.vector_store_generations`)
	require.NoError(t, err)
	_, err = Setup(ctx, ownerDB, cfg)
	require.ErrorContains(t, err, "leftover objects", "deferred first-time vector install must also refuse leftover companion objects")
	_, err = admin.ExecContext(ctx, `DROP SCHEMA documents CASCADE`)
	require.NoError(t, err)
	_, err = setupFreshSchema(t, ownerDB, cfg)
	require.ErrorContains(t, err, "leftover objects")
}

type cancelOnMatchTracer struct {
	match  string
	cancel context.CancelFunc
}

func (tr cancelOnMatchTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, tr.match) {
		tr.cancel()
	}
	return ctx
}

func (cancelOnMatchTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestSetupPreservesCancellationOnStdlibBadConn(t *testing.T) {
	t.Parallel()
	db, owner := pgtest.NewDatabase(t)
	cfg := Config{Schema: "documents", SchemaOwner: owner}
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	var config *pgx.ConnConfig
	require.NoError(t, conn.Raw(func(raw any) error {
		pg, ok := raw.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("unexpected PostgreSQL connection %T", raw)
		}
		config = pg.Conn().Config().Copy()
		return nil
	}))
	require.NoError(t, conn.Close())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	config.Tracer = cancelOnMatchTracer{match: "SHOW server_encoding", cancel: cancel}
	plain := stdlib.OpenDB(*config)
	t.Cleanup(func() { require.NoError(t, plain.Close()) })
	_, err = Setup(ctx, plain, cfg)
	require.ErrorIs(t, err, context.Canceled)
}
