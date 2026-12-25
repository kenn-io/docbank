package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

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
	db := openPostgresDB(*config)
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
	s := &Store{db: db, writeDB: db, postgresSchema: cfg.Schema, postgresConfig: config.Copy(), vaultDir: vaultDir, providerEgressMu: NewWaitRWMutex(), photoHiddenSessions: make(map[string]time.Time), photoExportSlot: make(chan struct{}, 1)}
	if err := db.QueryRowContext(ctx, `SELECT n.id,v.vault_uid,b.store_id,v.primary_storage_bound
		FROM nodes n CROSS JOIN vault_metadata v CROSS JOIN blob_stores b
		WHERE n.parent_id IS NULL AND v.singleton=1 AND b.role='primary'`).
		Scan(&s.rootID, &s.vaultID, &s.primaryStoreID, &s.postgresPrimaryBound); err != nil {
		return nil, fmt.Errorf("reading postgres vault roots: %w", err)
	}
	if err := s.repairPostgresPhotos(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// repairPostgresPhotos repairs displays, then re-projects photo metadata, which
// records the recipe. PostgreSQL has no background job to do the latter.
func (s *Store) repairPostgresPhotos(ctx context.Context) error {
	if err := s.repairPhotoDisplays(ctx); err != nil {
		return err
	}
	return s.refreshPhotoTechnicalMetadata(ctx)
}

// PostgresPrimaryBound reports whether initialization or restore published
// physical storage for this PostgreSQL catalog.
func (s *Store) PostgresPrimaryBound() bool { return s.postgresPrimaryBound }

func selectPostgresStorageSchema(ctx context.Context, tx *sql.Tx, schema string) error {
	// PostgreSQL implicitly searches temporary relations first. List pg_temp
	// last so a reused owner session gives the vault catalog priority.
	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path=`+pgx.Identifier{schema}.Sanitize()+`,pg_catalog,pg_temp`); err != nil {
		return fmt.Errorf("selecting postgres storage schema: %w", err)
	}
	return nil
}

// openPostgresDB wraps pgx/v5/stdlib so canceled queries and transactions
// retain ctx.Err() instead of surfacing bare driver.ErrBadConn (which stdlib
// returns for SafeToRetry context-already-done errors and closed connections)
// or PostgreSQL 57014 query_canceled errors.
func openPostgresDB(config pgx.ConnConfig) *sql.DB {
	return sql.OpenDB(postgresContextConnector{base: stdlib.GetConnector(config)})
}

type postgresContextConnector struct {
	base driver.Connector
}

func (c postgresContextConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, pgschema.PreserveCanceledDBError(ctx, err)
	}
	pgConn, ok := conn.(*stdlib.Conn)
	if !ok {
		return nil, errors.Join(fmt.Errorf("unexpected postgres stdlib connection %T", conn), conn.Close())
	}
	return postgresContextConn{stdlibConn: pgConn}, nil
}

func (c postgresContextConnector) Driver() driver.Driver {
	return c.base.Driver()
}

type stdlibConn = stdlib.Conn

type postgresContextConn struct {
	*stdlibConn
}

var (
	_ interface{ Conn() *pgx.Conn } = postgresContextConn{}
	_ driver.ConnPrepareContext     = postgresContextConn{}
	_ driver.ConnBeginTx            = postgresContextConn{}
	_ driver.ExecerContext          = postgresContextConn{}
	_ driver.QueryerContext         = postgresContextConn{}
	_ driver.Pinger                 = postgresContextConn{}
	_ driver.NamedValueChecker      = postgresContextConn{}
	_ driver.SessionResetter        = postgresContextConn{}
)

func (c postgresContextConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.stdlibConn.Prepare(query)
	if err != nil {
		return nil, fmt.Errorf("preparing postgres statement: %w", err)
	}
	return wrapPostgresStmt(stmt)
}

func (c postgresContextConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.stdlibConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, pgschema.PreserveCanceledDBError(ctx, err)
	}
	return wrapPostgresStmt(stmt)
}

func (c postgresContextConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.stdlibConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, pgschema.PreserveCanceledDBError(ctx, err)
	}
	return postgresContextTx{ctx: ctx, tx: tx}, nil
}

func (c postgresContextConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.stdlibConn.ExecContext(ctx, query, args)
	return result, pgschema.PreserveCanceledDBError(ctx, err)
}

func (c postgresContextConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.stdlibConn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, pgschema.PreserveCanceledDBError(ctx, err)
	}
	return wrapPostgresRows(ctx, rows)
}

func (c postgresContextConn) Ping(ctx context.Context) error {
	return pgschema.PreserveCanceledDBError(ctx, c.stdlibConn.Ping(ctx))
}

func (c postgresContextConn) ResetSession(ctx context.Context) error {
	return pgschema.PreserveCanceledDBError(ctx, c.stdlibConn.ResetSession(ctx))
}

type postgresContextStmt struct {
	*stdlib.Stmt
}

var (
	_ driver.StmtExecContext  = postgresContextStmt{}
	_ driver.StmtQueryContext = postgresContextStmt{}
)

func wrapPostgresStmt(stmt driver.Stmt) (driver.Stmt, error) {
	pgStmt, ok := stmt.(*stdlib.Stmt)
	if !ok {
		return nil, errors.Join(fmt.Errorf("unexpected postgres stdlib statement %T", stmt), stmt.Close())
	}
	return postgresContextStmt{Stmt: pgStmt}, nil
}

func (s postgresContextStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	result, err := s.Stmt.ExecContext(ctx, args)
	return result, pgschema.PreserveCanceledDBError(ctx, err)
}

func (s postgresContextStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := s.Stmt.QueryContext(ctx, args)
	if err != nil {
		return nil, pgschema.PreserveCanceledDBError(ctx, err)
	}
	return wrapPostgresRows(ctx, rows)
}

// postgresContextTx retains BeginTx's context because driver.Tx.Commit takes
// no context parameter.
type postgresContextTx struct {
	ctx context.Context //nolint:containedctx // driver.Tx.Commit takes no context.
	tx  driver.Tx
}

func (t postgresContextTx) Commit() error {
	return pgschema.PreserveCanceledDBError(t.ctx, t.tx.Commit())
}

func (t postgresContextTx) Rollback() error {
	return t.tx.Rollback()
}

// postgresContextRows embeds *stdlib.Rows to retain Go 1.27 RowsColumnScanner
// and RowsColumnType* methods while preserving QueryContext's cancellation on
// Next, NextRow, and Close.
type postgresContextRows struct {
	*stdlib.Rows

	ctx context.Context //nolint:containedctx // driver.Rows methods take no context.
}

var (
	_ driver.RowsColumnScanner              = postgresContextRows{}
	_ driver.RowsColumnTypeDatabaseTypeName = postgresContextRows{}
	_ driver.RowsColumnTypeLength           = postgresContextRows{}
	_ driver.RowsColumnTypePrecisionScale   = postgresContextRows{}
	_ driver.RowsColumnTypeScanType         = postgresContextRows{}
)

func wrapPostgresRows(ctx context.Context, rows driver.Rows) (driver.Rows, error) {
	pgRows, ok := rows.(*stdlib.Rows)
	if !ok {
		return nil, errors.Join(fmt.Errorf("unexpected postgres stdlib rows %T", rows), rows.Close())
	}
	return postgresContextRows{Rows: pgRows, ctx: ctx}, nil
}

func (r postgresContextRows) Next(dest []driver.Value) error {
	return pgschema.PreserveCanceledDBError(r.ctx, r.Rows.Next(dest))
}

func (r postgresContextRows) NextRow() error {
	return pgschema.PreserveCanceledDBError(r.ctx, r.Rows.NextRow())
}

func (r postgresContextRows) Close() error {
	return pgschema.PreserveCanceledDBError(r.ctx, r.Rows.Close())
}
