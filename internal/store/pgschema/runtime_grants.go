package pgschema

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

//go:embed runtime_grants.sql
var runtimeGrantsSQL string

// GrantRuntime applies catalog access for a dedicated runtime login.
func GrantRuntime(ctx context.Context, db *sql.DB, c Config, role string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if role == "" || len(role) > 63 || strings.ContainsRune(role, 0) {
		return errors.New("postgres runtime grants require a login name of at most 63 bytes")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path = pg_catalog, pg_temp`); err != nil {
		return err
	}
	if err := lockSchemaSetup(ctx, tx, c.Schema); err != nil {
		return err
	}
	if err := validateRuntimeGrantTarget(ctx, tx, c, role); err != nil {
		return err
	}
	identity, err := readIdentity(ctx, tx, c)
	if err != nil {
		return err
	}
	if err := checkMigrationState(identity, migrations, true); err != nil {
		return err
	}
	schemaIdent := pgx.Identifier{c.Schema}.Sanitize()
	roleIdent := pgx.Identifier{role}.Sanitize()
	if err := grantOwnedObjects(ctx, tx, c.Schema, c.SchemaOwner, schemaIdent, roleIdent); err != nil {
		return fmt.Errorf("apply postgres runtime grants: %w", err)
	}
	grants := strings.NewReplacer(
		"{{schema}}", schemaIdent,
		"{{role}}", roleIdent,
	).Replace(runtimeGrantsSQL)
	if _, err := tx.ExecContext(ctx, grants); err != nil {
		return fmt.Errorf("apply postgres runtime grants: %w", err)
	}
	return tx.Commit()
}

// grantOwnedObjects grants table DML and routine execution only on catalog
// objects owned by the schema owner. Blanket ON ALL TABLES/ROUTINES IN SCHEMA
// fails once the runtime login creates generation-scoped pgvector chunk tables
// (owned by the runtime role) in the same schema.
func grantOwnedObjects(ctx context.Context, tx *sql.Tx, schema, owner, schemaIdent, roleIdent string) error {
	tables, err := listOwnedTables(ctx, tx, schema, owner)
	if err != nil {
		return err
	}
	for _, table := range tables {
		stmt := fmt.Sprintf("GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE %s.%s TO %s",
			schemaIdent, pgx.Identifier{table}.Sanitize(), roleIdent)
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	routines, err := listOwnedRoutines(ctx, tx, schema, owner)
	if err != nil {
		return err
	}
	for _, sig := range routines {
		stmt := fmt.Sprintf("GRANT EXECUTE ON ROUTINE %s TO %s", sig, roleIdent)
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func listOwnedTables(ctx context.Context, tx *sql.Tx, schema, owner string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.relname::text
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_roles r ON r.oid = c.relowner
		WHERE n.nspname = $1 AND r.rolname::text = $2 AND c.relkind IN ('r','p','v','m','f')
		ORDER BY c.relname`, schema, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	return tables, rows.Err()
}

func listOwnedRoutines(ctx context.Context, tx *sql.Tx, schema, owner string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.oid::regprocedure::text
		FROM pg_catalog.pg_proc p
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		JOIN pg_catalog.pg_roles r ON r.oid = p.proowner
		WHERE n.nspname = $1 AND r.rolname::text = $2
		ORDER BY p.oid`, schema, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var routines []string
	for rows.Next() {
		var sig string
		if err := rows.Scan(&sig); err != nil {
			return nil, err
		}
		routines = append(routines, sig)
	}
	return routines, rows.Err()
}

func validateRuntimeGrantTarget(ctx context.Context, tx *sql.Tx, c Config, role string) error {
	var isOwner bool
	if err := tx.QueryRowContext(ctx, `SELECT current_user::text=$1 AND session_user::text=$1`, c.SchemaOwner).Scan(&isOwner); err != nil {
		return err
	}
	if !isOwner {
		return errors.New("postgres runtime grants require a schema owner session")
	}
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname=$1`, c.Schema).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("postgres runtime grants: schema does not exist: %q", c.Schema)
	}
	if err != nil {
		return err
	}
	if owner != c.SchemaOwner {
		return fmt.Errorf("postgres runtime grants: schema %q is owned by %q", c.Schema, owner)
	}

	var canLogIn, hasOwnerAuthority, hasTemp bool
	err = tx.QueryRowContext(ctx, `SELECT rolcanlogin, rolsuper OR pg_has_role(oid, $2::name, 'MEMBER'),
		has_database_privilege(oid, current_database(), 'TEMPORARY')
		FROM pg_roles WHERE rolname::text=$1`, role, owner).Scan(&canLogIn, &hasOwnerAuthority, &hasTemp)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("postgres runtime grants: role %q does not exist", role)
	case err != nil:
		return err
	case !canLogIn:
		return fmt.Errorf("postgres runtime grants: role %q cannot log in", role)
	case hasOwnerAuthority:
		return errors.New("postgres runtime grants require a separate runtime login without schema owner authority")
	case !hasTemp:
		return fmt.Errorf("postgres runtime grants: role %q needs TEMPORARY on the database", role)
	default:
		return nil
	}
}
