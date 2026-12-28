package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store/pgschema"
)

// OpenPostgres opens an installed schema through runtime credentials. It owns
// the pool; Close releases it. vaultDir locates local worker controls. Setup and
// logical import use separate owner credentials.
func OpenPostgres(ctx context.Context, connection *pgx.ConnConfig, cfg pgschema.Config, vaultDir string) (result *Store, err error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if connection == nil {
		return nil, errors.New("postgres metadata requires a connection configuration")
	}
	if vaultDir == "" {
		return nil, errors.New("postgres metadata requires a local vault directory")
	}
	vaultDir, err = filepath.Abs(vaultDir)
	if err != nil {
		return nil, fmt.Errorf("resolving postgres vault directory: %w", err)
	}
	config := connection.Copy()
	config.RuntimeParams["search_path"] = pgx.Identifier{cfg.Schema}.Sanitize() + ",pg_catalog"
	db := OpenPostgresDB(*config)
	defer func() {
		if err != nil {
			err = errors.Join(err, db.Close())
		}
	}()
	var effective string
	if err := db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&effective); err != nil {
		return nil, fmt.Errorf("checking postgres schema binding: %w", err)
	}
	if effective != cfg.Schema {
		return nil, errors.New("postgres metadata connection does not use the configured schema")
	}
	if _, err := pgschema.Validate(ctx, db, cfg); err != nil {
		return nil, fmt.Errorf("validating postgres metadata: %w", err)
	}
	s := New(&corestore.Core{DB: db, WriteDB: db, PostgresSchema: cfg.Schema})
	s.PostgresConfig = config.Copy()
	s.VaultDir = vaultDir
	if err := db.QueryRowContext(ctx, `SELECT n.id,v.vault_uid,b.store_id,v.primary_storage_bound
		FROM nodes n CROSS JOIN vault_metadata v CROSS JOIN blob_stores b
		WHERE n.parent_id IS NULL AND v.singleton=1 AND b.role='primary'`).
		Scan(&s.Root, &s.Vault, &s.PrimaryStoreID, &s.PrimaryBound); err != nil {
		return nil, fmt.Errorf("reading postgres vault roots: %w", err)
	}
	if err := s.RepairPostgresPhotos(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// OpenPostgresDB wraps pgx/v5/stdlib so canceled queries and transactions
// retain ctx.Err() instead of surfacing bare driver.ErrBadConn (which stdlib
// returns for SafeToRetry context-already-done errors and closed connections)
// or PostgreSQL 57014 query_canceled errors.
func OpenPostgresDB(config pgx.ConnConfig) *sql.DB {
	return sql.OpenDB(corestore.PostgresContextConnector{Base: stdlib.GetConnector(config)})
}

var (
	_ interface{ Conn() *pgx.Conn } = corestore.PostgresContextConn{}
	_ driver.ConnPrepareContext     = corestore.PostgresContextConn{}
	_ driver.ConnBeginTx            = corestore.PostgresContextConn{}
	_ driver.ExecerContext          = corestore.PostgresContextConn{}
	_ driver.QueryerContext         = corestore.PostgresContextConn{}
	_ driver.Pinger                 = corestore.PostgresContextConn{}
	_ driver.NamedValueChecker      = corestore.PostgresContextConn{}
	_ driver.SessionResetter        = corestore.PostgresContextConn{}
)

var (
	_ driver.StmtExecContext  = corestore.PostgresContextStmt{}
	_ driver.StmtQueryContext = corestore.PostgresContextStmt{}
)

var (
	_ driver.RowsColumnScanner              = corestore.PostgresContextRows{}
	_ driver.RowsColumnTypeDatabaseTypeName = corestore.PostgresContextRows{}
	_ driver.RowsColumnTypeLength           = corestore.PostgresContextRows{}
	_ driver.RowsColumnTypePrecisionScale   = corestore.PostgresContextRows{}
	_ driver.RowsColumnTypeScanType         = corestore.PostgresContextRows{}
)
