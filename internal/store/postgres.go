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
	"github.com/jackc/pgx/v5/pgconn"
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
	return s, nil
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

func preserveCanceledDBError(ctx context.Context, err error) error {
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

type postgresContextConnector struct {
	base driver.Connector
}

func (c postgresContextConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, preserveCanceledDBError(ctx, err)
	}
	return postgresContextConn{conn: conn}, nil
}

func (c postgresContextConnector) Driver() driver.Driver {
	return c.base.Driver()
}

type postgresContextConn struct {
	conn driver.Conn
}

var (
	_ driver.ConnPrepareContext = postgresContextConn{}
	_ driver.ConnBeginTx        = postgresContextConn{}
	_ driver.ExecerContext      = postgresContextConn{}
	_ driver.QueryerContext     = postgresContextConn{}
	_ driver.Pinger             = postgresContextConn{}
	_ driver.NamedValueChecker  = postgresContextConn{}
	_ driver.SessionResetter    = postgresContextConn{}
)

func (c postgresContextConn) Conn() *pgx.Conn {
	if pg, ok := c.conn.(interface{ Conn() *pgx.Conn }); ok {
		return pg.Conn()
	}
	return nil
}

func (c postgresContextConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return postgresContextStmt{stmt: stmt}, nil
}

func (c postgresContextConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	preparer, ok := c.conn.(driver.ConnPrepareContext)
	if !ok {
		return c.Prepare(query)
	}
	stmt, err := preparer.PrepareContext(ctx, query)
	if err != nil {
		return nil, preserveCanceledDBError(ctx, err)
	}
	return postgresContextStmt{stmt: stmt}, nil
}

func (c postgresContextConn) Close() error {
	return c.conn.Close()
}

func (c postgresContextConn) Begin() (driver.Tx, error) {
	return c.conn.Begin() //nolint:staticcheck // Required to satisfy driver.Conn.
}

func (c postgresContextConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.conn.(driver.ConnBeginTx)
	if !ok {
		return c.Begin()
	}
	tx, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		return nil, preserveCanceledDBError(ctx, err)
	}
	return postgresContextTx{ctx: ctx, tx: tx}, nil
}

func (c postgresContextConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := c.conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	result, err := execer.ExecContext(ctx, query, args)
	return result, preserveCanceledDBError(ctx, err)
}

func (c postgresContextConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := c.conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := queryer.QueryContext(ctx, query, args)
	if err != nil {
		return nil, preserveCanceledDBError(ctx, err)
	}
	return postgresContextRows{ctx: ctx, Rows: rows}, nil
}

func (c postgresContextConn) Ping(ctx context.Context) error {
	pinger, ok := c.conn.(driver.Pinger)
	if !ok {
		return nil
	}
	return preserveCanceledDBError(ctx, pinger.Ping(ctx))
}

func (c postgresContextConn) CheckNamedValue(nv *driver.NamedValue) error {
	checker, ok := c.conn.(driver.NamedValueChecker)
	if !ok {
		return driver.ErrSkip
	}
	return checker.CheckNamedValue(nv)
}

func (c postgresContextConn) ResetSession(ctx context.Context) error {
	resetter, ok := c.conn.(driver.SessionResetter)
	if !ok {
		return nil
	}
	return preserveCanceledDBError(ctx, resetter.ResetSession(ctx))
}

type postgresContextStmt struct {
	stmt driver.Stmt
}

var (
	_ driver.StmtExecContext  = postgresContextStmt{}
	_ driver.StmtQueryContext = postgresContextStmt{}
)

func (s postgresContextStmt) Close() error  { return s.stmt.Close() }
func (s postgresContextStmt) NumInput() int { return s.stmt.NumInput() }

func (s postgresContextStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.stmt.Exec(args) //nolint:staticcheck // Required to satisfy driver.Stmt.
}

func (s postgresContextStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.stmt.Query(args) //nolint:staticcheck // Required to satisfy driver.Stmt.
}

func (s postgresContextStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := s.stmt.(driver.StmtExecContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	result, err := execer.ExecContext(ctx, args)
	return result, preserveCanceledDBError(ctx, err)
}

func (s postgresContextStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := s.stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := queryer.QueryContext(ctx, args)
	if err != nil {
		return nil, preserveCanceledDBError(ctx, err)
	}
	return postgresContextRows{ctx: ctx, Rows: rows}, nil
}

// postgresContextTx retains BeginTx's context because driver.Tx.Commit takes
// no context parameter.
type postgresContextTx struct {
	ctx context.Context //nolint:containedctx // driver.Tx.Commit takes no context.
	tx  driver.Tx
}

func (t postgresContextTx) Commit() error {
	return preserveCanceledDBError(t.ctx, t.tx.Commit())
}

func (t postgresContextTx) Rollback() error {
	return t.tx.Rollback()
}

// postgresContextRows retains QueryContext's context because driver.Rows.Next
// takes no context parameter.
type postgresContextRows struct {
	driver.Rows

	ctx context.Context //nolint:containedctx // driver.Rows.Next takes no context.
}

func (r postgresContextRows) Next(dest []driver.Value) error {
	return preserveCanceledDBError(r.ctx, r.Rows.Next(dest))
}
