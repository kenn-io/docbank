// Package pgschema owns PostgreSQL schema installation and runtime validation.
package pgschema

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed schema.sql
var schemaSQL string

//go:embed vector_store.sql
var vectorStoreSQL string

// VectorSchemaSuffix names the companion schema that holds runtime-created
// per-generation pgvector chunk tables and HNSW indexes. Keeping it separate
// from the metadata schema leaves the metadata schema free of runtime CREATE
// privileges, and owner sessions never put the companion schema on search_path.
const VectorSchemaSuffix = "_vectors"

// VectorSchema returns the deterministic companion vector-chunk schema name for
// schema. Names up to 55 bytes use "<schema>_vectors"; longer names (up to
// PostgreSQL's 63-byte identifier limit) use a hash-suffixed 57-byte name so
// all released v0.19.0+ schema names remain supported.
func VectorSchema(schema string) string {
	if len(schema)+len(VectorSchemaSuffix) <= 63 {
		return schema + VectorSchemaSuffix
	}
	sum := sha256.Sum256([]byte(schema))
	return schema[:42] + "_v_" + hex.EncodeToString(sum[:6])
}

// VectorSchemaComment returns the PostgreSQL schema comment that binds a
// companion vector-chunk schema to its owning metadata schema.
func VectorSchemaComment(schema string) string {
	return "docbank:vector_chunks:" + schema
}

// VectorExtensionSupported reports whether a pgvector extversion string meets
// the 0.8.0 minimum required for iterative HNSW scans, matching Kit's
// pgvector version parser (three dot-separated unsigned 64-bit integers with
// no surrounding whitespace).
func VectorExtensionSupported(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return false
	}
	var nums [3]uint64
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return false
		}
		nums[i] = n
	}
	return nums[0] > 0 || (nums[0] == 0 && nums[1] >= 8)
}

// Config names an application's dedicated schema and its setup role. The
// operator provisions roles; this package never creates roles or
// shares ownership with a runtime credential.
type Config struct {
	Schema      string
	SchemaOwner string
}

var identifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// Validate rejects ambient schemas and invalid names before connecting.
func (c Config) Validate() error {
	if !identifier.MatchString(c.Schema) || c.Schema == "public" || c.Schema == "information_schema" || strings.HasPrefix(c.Schema, "pg_") {
		return errors.New("postgres metadata requires a dedicated lowercase schema name")
	}
	if c.SchemaOwner == "" || len(c.SchemaOwner) > 63 || strings.ContainsRune(c.SchemaOwner, 0) {
		return errors.New("postgres metadata requires an explicit schema owner name of at most 63 bytes")
	}
	return nil
}

// Setup installs a fresh schema or upgrades a supported schema atomically.
// The pool must authenticate as Config.SchemaOwner. Callers
// own the pool and deadline; no credentials are parsed, cached or logged here.
// Existing schemas without a valid identity are refused, including empty ones.
func Setup(ctx context.Context, db *sql.DB, c Config) (uuid.UUID, error) {
	return setup(ctx, db, c, migrations, true)
}

// Install creates a missing catalog or verifies an existing catalog at the
// current version. The pool must authenticate as Config.SchemaOwner.
func Install(ctx context.Context, db *sql.DB, c Config) (uuid.UUID, error) {
	return setup(ctx, db, c, migrations, false)
}

func setup(ctx context.Context, db *sql.DB, c Config, chain []migration, upgrade bool) (_ uuid.UUID, retErr error) {
	defer func() { retErr = PreserveCanceledDBError(ctx, retErr) }()
	if migrationLoadErr != nil {
		return uuid.Nil(), migrationLoadErr
	}
	if err := c.Validate(); err != nil {
		return uuid.Nil(), err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return uuid.Nil(), err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path = pg_catalog, pg_temp`); err != nil {
		return uuid.Nil(), err
	}
	if err := validateEncoding(ctx, tx); err != nil {
		return uuid.Nil(), err
	}
	var user string
	if err := tx.QueryRowContext(ctx, `SELECT current_user`).Scan(&user); err != nil {
		return uuid.Nil(), err
	}
	if user != c.SchemaOwner {
		return uuid.Nil(), errors.New("postgres metadata setup requires the schema owner role")
	}
	if err := lockSchemaSetup(ctx, tx, c.Schema); err != nil {
		return uuid.Nil(), err
	}
	var owner string
	freshSchema := false
	err = tx.QueryRowContext(ctx, `SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname=$1`, c.Schema).Scan(&owner)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		freshSchema = true
		// Use pgx's identifier quoting for the restricted schema and provisioned role.
		if _, err := tx.ExecContext(ctx, `CREATE SCHEMA `+pgx.Identifier{c.Schema}.Sanitize()+` AUTHORIZATION `+pgx.Identifier{c.SchemaOwner}.Sanitize()); err != nil {
			return uuid.Nil(), fmt.Errorf("create postgres metadata schema: %w", err)
		}
		if _, err := tx.ExecContext(ctx, strings.ReplaceAll(schemaSQL, "{{schema}}", pgx.Identifier{c.Schema}.Sanitize())); err != nil {
			return uuid.Nil(), fmt.Errorf("install postgres metadata schema: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+pgx.Identifier{c.Schema}.Sanitize()+`.vault_metadata
			(singleton, vault_uid, schema_version, schema_fingerprint) VALUES (1,$1,$2,$3)`,
			uuid.New(), len(chain), chain[len(chain)-1].fingerprint); err != nil {
			return uuid.Nil(), fmt.Errorf("initialize postgres vault identity: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+pgx.Identifier{c.Schema}.Sanitize()+`.node_allocation(singleton, high_water) VALUES (1,1)`); err != nil {
			return uuid.Nil(), fmt.Errorf("initialize postgres node allocation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+pgx.Identifier{c.Schema}.Sanitize()+`.vault_change_head(singleton,epoch) VALUES(1,$1)`, uuid.New().String()); err != nil {
			return uuid.Nil(), fmt.Errorf("initialize postgres change feed: %w", err)
		}
		// Shared queries compare timestamps as text, using fixed-width UTC values.
		now := time.Now().UTC().Format(TimestampLayout)
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+pgx.Identifier{c.Schema}.Sanitize()+`.nodes(id, name, kind, created_at, modified_at) VALUES (1,'','dir',$1,$1)`, now); err != nil {
			return uuid.Nil(), fmt.Errorf("initialize postgres root: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+pgx.Identifier{c.Schema}.Sanitize()+`.document_people_state(singleton,binding_epoch,updated_at) VALUES (1,1,$1)`, now); err != nil {
			return uuid.Nil(), fmt.Errorf("initialize postgres people state: %w", err)
		}
		// Consent belongs to this storage incarnation, including an empty vault.
		// Restore keeps a fresh target's pointer rather than reviving old grants.
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+pgx.Identifier{c.Schema}.Sanitize()+`.processing_incarnations(incarnation_id,created_at) VALUES ($1::uuid::text,$2)`, uuid.New(), now); err != nil {
			return uuid.Nil(), fmt.Errorf("initialize postgres processing incarnation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+pgx.Identifier{c.Schema}.Sanitize()+`.current_processing_incarnation(singleton,incarnation_id) SELECT 1,incarnation_id FROM `+pgx.Identifier{c.Schema}.Sanitize()+`.processing_incarnations`); err != nil {
			return uuid.Nil(), fmt.Errorf("activate postgres processing incarnation: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `INSERT INTO `+pgx.Identifier{c.Schema}.Sanitize()+`.blob_stores
			(store_id,name,kind,role,lifecycle,binding,ownership_epoch,created_at)
			VALUES ($1::uuid::text,'primary','filesystem','primary','active','builtin-primary',$2::uuid::text,$3)`, uuid.New(), uuid.New(), now); err != nil {
			return uuid.Nil(), fmt.Errorf("initialize postgres primary blob store: %w", err)
		}

	case err != nil:
		return uuid.Nil(), err
	case owner != c.SchemaOwner:
		return uuid.Nil(), errors.New("postgres metadata schema has a different owner")
	}
	installed, err := readIdentity(ctx, tx, c)
	if err != nil {
		return uuid.Nil(), err
	}
	if err := checkMigrationState(installed, chain, !upgrade); err != nil {
		return uuid.Nil(), err
	}
	if upgrade {
		if err := applyMigrations(ctx, tx, c.Schema, installed, chain); err != nil {
			return uuid.Nil(), err
		}
	}
	if err := installVectorStore(ctx, tx, c, freshSchema); err != nil {
		return uuid.Nil(), err
	}
	if err := tx.Commit(); err != nil {
		return uuid.Nil(), err
	}
	return installed.id, nil
}

// Validate reads an installed schema through a runtime role. It performs no
// DDL, grants or repairs. The runtime may read the identity, but must neither
// own the schema, assume its owner role, create objects nor change the identity.
func Validate(ctx context.Context, db *sql.DB, c Config) (uuid.UUID, error) {
	if migrationLoadErr != nil {
		return uuid.Nil(), migrationLoadErr
	}
	return validate(ctx, db, c, migrations)
}

func validate(ctx context.Context, db *sql.DB, c Config, chain []migration) (_ uuid.UUID, retErr error) {
	defer func() { retErr = PreserveCanceledDBError(ctx, retErr) }()
	if err := c.Validate(); err != nil {
		return uuid.Nil(), err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return uuid.Nil(), err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path = pg_catalog, pg_temp`); err != nil {
		return uuid.Nil(), err
	}
	if err := validateEncoding(ctx, tx); err != nil {
		return uuid.Nil(), err
	}
	var owner string
	var canCreate, canAssumeOwner bool
	// SET ROLE follows session_user, even if the pool changed current_user.
	// PostgreSQL resolves indirect SET grants and inherited object privileges.
	// Ownership survives revoked object ACLs; reject owner membership for both
	// identities independently. MEMBER includes indirect role memberships.
	if err := tx.QueryRowContext(ctx, `SELECT pg_get_userbyid(nspowner),
		EXISTS(SELECT 1 FROM pg_roles r
			WHERE (r.rolname=current_user OR pg_has_role(session_user, r.oid, 'SET'))
			AND has_schema_privilege(r.oid, n.oid, 'CREATE')),
		pg_has_role(current_user, nspowner, 'MEMBER')
			OR pg_has_role(session_user, nspowner, 'MEMBER')
		FROM pg_namespace n WHERE nspname=$1`, c.Schema).Scan(&owner, &canCreate, &canAssumeOwner); err != nil {
		return uuid.Nil(), fmt.Errorf("read postgres metadata schema: %w", err)
	}
	if owner != c.SchemaOwner || canCreate || canAssumeOwner {
		return uuid.Nil(), errors.New("postgres metadata requires a separate runtime role without schema ownership or CREATE")
	}
	installed, err := readIdentity(ctx, tx, c)
	if err != nil {
		return uuid.Nil(), err
	}
	if err := checkMigrationState(installed, chain, true); err != nil {
		return uuid.Nil(), err
	}
	var canWrite bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_roles r
		WHERE (r.rolname=current_user OR pg_has_role(session_user, r.oid, 'SET'))
		AND (has_table_privilege(r.oid, c.oid, 'INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER')
			OR has_any_column_privilege(r.oid, c.oid, 'INSERT,UPDATE')))
		FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname=$1 AND c.relname='vault_metadata'`, c.Schema).Scan(&canWrite); err != nil {
		return uuid.Nil(), err
	}
	if canWrite {
		return uuid.Nil(), errors.New("postgres runtime role must not change vault identity")
	}
	if err := tx.Commit(); err != nil {
		return uuid.Nil(), err
	}
	return installed.id, nil
}

func lockSchemaSetup(ctx context.Context, tx *sql.Tx, schema string) error {
	// Locks are database-local. Include the schema so unrelated vault setups do
	// not block one another. Read state in a NEW statement after acquiring it.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('docbank:metadata:' || $1, 0))`, schema); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("lock postgres metadata setup: %w", err)
	}
	return nil
}

// PreserveCanceledDBError joins ctx.Err() onto transaction and connection abort
// errors returned when cancellation races with database/sql or pgx/v5/stdlib,
// without masking unrelated SQL or domain errors.
func PreserveCanceledDBError(ctx context.Context, err error) error {
	ctxErr := ctx.Err()
	if err == nil || ctxErr == nil || errors.Is(err, ctxErr) {
		return err
	}
	if isCanceledDBError(err) {
		return errors.Join(ctxErr, err)
	}
	return err
}

func isCanceledDBError(err error) bool {
	if errors.Is(err, sql.ErrTxDone) || errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, pgconn.ErrConnClosed) {
		return true
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "57014"
}

func validateEncoding(ctx context.Context, tx *sql.Tx) error {
	var encoding string
	if err := tx.QueryRowContext(ctx, `SHOW server_encoding`).Scan(&encoding); err != nil {
		return fmt.Errorf("read postgres database encoding: %w", err)
	}
	// Unicode word boundaries must operate on code points rather than bytes.
	if encoding != "UTF8" {
		return fmt.Errorf("postgres metadata requires UTF8 database encoding; got %s", encoding)
	}
	return nil
}

type schemaIdentity struct {
	id          uuid.UUID
	version     int
	fingerprint string
}

func readIdentity(ctx context.Context, tx *sql.Tx, c Config) (schemaIdentity, error) {
	// Never execute a view or adopt a foreign table as the identity authority.
	var owner, kind, persistence string
	var relation int64
	err := tx.QueryRowContext(ctx, `SELECT c.oid, pg_get_userbyid(c.relowner), c.relkind, c.relpersistence
		FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname=$1 AND c.relname='vault_metadata'`, c.Schema).Scan(&relation, &owner, &kind, &persistence)
	if err != nil {
		return schemaIdentity{}, fmt.Errorf("read postgres vault identity table: %w", err)
	}
	if owner != c.SchemaOwner || kind != "r" || persistence != "p" {
		return schemaIdentity{}, errors.New("postgres vault identity must be a permanent table owned by the setup role")
	}
	// Check the structural keys as well as row contents. A missing key cannot
	// be repaired by runtime startup or hidden by a currently well-formed row.
	var columns, keys int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_attribute WHERE attrelid=$1 AND attnum>0 AND NOT attisdropped
		AND attnotnull AND ((attname='singleton' AND atttypid='int2'::regtype)
		OR (attname='vault_uid' AND atttypid='uuid'::regtype)
		OR (attname='schema_version' AND atttypid='int4'::regtype)
		OR (attname='schema_fingerprint' AND atttypid='text'::regtype))`, relation).Scan(&columns)
	if err != nil {
		return schemaIdentity{}, err
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint c
		JOIN pg_attribute a ON a.attrelid=c.conrelid AND c.conkey=ARRAY[a.attnum]
		WHERE c.conrelid=$1 AND c.convalidated AND NOT c.condeferrable
		AND ((c.contype='p' AND a.attname='singleton') OR (c.contype='u' AND a.attname='vault_uid'))`, relation).Scan(&keys)
	if err != nil {
		return schemaIdentity{}, err
	}
	if columns != 4 || keys != 2 {
		return schemaIdentity{}, errors.New("postgres vault identity has an unsupported table layout; recreate disposable development schemas or restore retained data from backup")
	}
	rows, err := tx.QueryContext(ctx, `SELECT singleton, vault_uid, schema_version, schema_fingerprint FROM `+pgx.Identifier{c.Schema}.Sanitize()+`.vault_metadata`)
	if err != nil {
		return schemaIdentity{}, fmt.Errorf("read postgres vault identity: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var installed schemaIdentity
	var singleton, count int
	for rows.Next() {
		count++
		if count > 1 {
			return schemaIdentity{}, errors.New("postgres metadata has multiple vault identities")
		}
		if err := rows.Scan(&singleton, &installed.id, &installed.version, &installed.fingerprint); err != nil {
			return schemaIdentity{}, err
		}
	}
	if err := rows.Err(); err != nil {
		return schemaIdentity{}, err
	}
	if count != 1 || singleton != 1 || installed.id == uuid.Nil() || installed.id[6]>>4 != 4 || installed.id[8]>>6 != 2 {
		return schemaIdentity{}, errors.New("postgres metadata has no valid vault identity")
	}
	return installed, nil
}

// installVectorStore adds Kit's pgvector bookkeeping tables and the companion
// vector-chunk schema when pgvector 0.8.0+ is available. Semantic search is
// optional on PostgreSQL: a server without a supported pgvector extension, or
// an owner role without database CREATE (and no pre-created empty companion
// schema), keeps the rest of the vault and reports the vector index as
// unavailable. If the extension is not installed yet, setup tries installing
// it in public (never pg_catalog); a refusal only skips the vector index.
func installVectorStore(ctx context.Context, tx *sql.Tx, c Config, freshSchema bool) error {
	var extVersion string
	err := tx.QueryRowContext(ctx, `SELECT extversion FROM pg_extension WHERE extname='vector'`).Scan(&extVersion)
	if errors.Is(err, sql.ErrNoRows) {
		if _, spErr := tx.ExecContext(ctx, `SAVEPOINT docbank_vector_extension`); spErr != nil {
			return spErr
		}
		if _, createErr := tx.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public`); createErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, rbErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT docbank_vector_extension`); rbErr != nil {
				return rbErr
			}
		}
		if _, relErr := tx.ExecContext(ctx, `RELEASE SAVEPOINT docbank_vector_extension`); relErr != nil {
			return relErr
		}
		err = tx.QueryRowContext(ctx, `SELECT extversion FROM pg_extension WHERE extname='vector'`).Scan(&extVersion)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find pgvector extension: %w", err)
	}
	if !VectorExtensionSupported(extVersion) {
		return nil
	}
	vectorSchema := VectorSchema(c.Schema)
	vectorIdent := pgx.Identifier{vectorSchema}.Sanitize()
	schemaIdent := pgx.Identifier{c.Schema}.Sanitize()
	wantComment := VectorSchemaComment(c.Schema)
	var bookkeepingExists bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, schemaIdent+".vector_store_generations").Scan(&bookkeepingExists); err != nil {
		return fmt.Errorf("check postgres vector index bookkeeping: %w", err)
	}
	var owner, comment string
	err = tx.QueryRowContext(ctx, `SELECT pg_get_userbyid(nspowner), COALESCE(obj_description(oid, 'pg_namespace'), '')
		FROM pg_namespace WHERE nspname=$1`, vectorSchema).Scan(&owner, &comment)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// An owner role that received a pre-created metadata schema may lack
		// CREATE ON DATABASE; degrade to unavailable instead of failing Setup.
		if _, spErr := tx.ExecContext(ctx, `SAVEPOINT docbank_vector_schema`); spErr != nil {
			return spErr
		}
		created := true
		if _, createErr := tx.ExecContext(ctx, `CREATE SCHEMA `+vectorIdent+` AUTHORIZATION `+pgx.Identifier{c.SchemaOwner}.Sanitize()); createErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			created = false
			if _, rbErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT docbank_vector_schema`); rbErr != nil {
				return rbErr
			}
		}
		if _, relErr := tx.ExecContext(ctx, `RELEASE SAVEPOINT docbank_vector_schema`); relErr != nil {
			return relErr
		}
		if !created {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `COMMENT ON SCHEMA `+vectorIdent+` IS '`+wantComment+`'`); err != nil {
			return fmt.Errorf("tag postgres vector chunks schema: %w", err)
		}
	case err != nil:
		return fmt.Errorf("read postgres vector chunks schema: %w", err)
	case owner != c.SchemaOwner:
		// Another role owns a schema with this name; leave it untouched and
		// keep the vault working without pgvector indexing.
		return nil
	case comment == wantComment:
		if freshSchema || !bookkeepingExists {
			// Guard against reusing leftover chunk tables from a dropped vault
			// whose companion schema was not dropped alongside it — both on a
			// fresh metadata install and when enabling pgvector for the first
			// time on an existing metadata schema.
			hasObjects, err := schemaHasObjectsTx(ctx, tx, vectorSchema)
			if err != nil {
				return fmt.Errorf("inspect postgres vector chunks schema: %w", err)
			}
			if hasObjects {
				return fmt.Errorf("postgres vector chunks schema %q contains leftover objects from a previous vault; drop it before reinstalling %q", vectorSchema, c.Schema)
			}
		}
	case comment == "":
		// Allow operators whose owner lacks CREATE ON DATABASE to pre-create an
		// empty companion schema owned by SchemaOwner, but never adopt a
		// non-empty unrelated schema (such as another vault named *_vectors).
		hasObjects, err := schemaHasObjectsTx(ctx, tx, vectorSchema)
		if err != nil {
			return fmt.Errorf("inspect postgres vector chunks schema: %w", err)
		}
		if hasObjects {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `COMMENT ON SCHEMA `+vectorIdent+` IS '`+wantComment+`'`); err != nil {
			return fmt.Errorf("tag postgres vector chunks schema: %w", err)
		}
	default:
		// Tagged for a different vault schema; never adopt it.
		return nil
	}
	ddl := strings.ReplaceAll(vectorStoreSQL, "{{schema}}", schemaIdent)
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("install postgres vector index tables: %w", err)
	}
	return nil
}

func schemaHasObjectsTx(ctx context.Context, tx *sql.Tx, schema string) (bool, error) {
	// Check pg_depend for any namespace-owned object (tables, views,
	// sequences, functions, types, operators, collations, text-search configs,
	// extensions, etc.) so an unrelated schema is never misclassified as empty.
	// Exclude pg_default_acl rows created by ALTER DEFAULT PRIVILEGES so an
	// empty pre-created schema with default privileges still counts as empty.
	var hasObjects bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM pg_depend d
		JOIN pg_namespace n ON n.oid = d.refobjid
		WHERE n.nspname = $1
		  AND d.refclassid = 'pg_namespace'::regclass
		  AND d.classid <> 'pg_default_acl'::regclass
		  AND d.deptype IN ('n', 'a', 'i', 'e', 'x')
	)`, schema).Scan(&hasObjects)
	return hasObjects, err
}
