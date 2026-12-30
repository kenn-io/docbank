package corestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"go.kenn.io/docbank/internal/store/pgschema"
)

// PostgresPrimaryBound reports whether initialization or restore published
// physical storage for this PostgreSQL catalog.
func (s *Core) PostgresPrimaryBound() bool { return s.PrimaryBound }

func SelectPostgresStorageSchema(ctx context.Context, tx *sql.Tx, schema string) error {
	// PostgreSQL implicitly searches temporary relations first. List pg_temp
	// last so a reused owner session gives the vault catalog priority.
	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path=`+pgx.Identifier{schema}.Sanitize()+`,pg_catalog,pg_temp`); err != nil {
		return fmt.Errorf("selecting postgres storage schema: %w", err)
	}
	return nil
}

type PostgresContextConnector struct {
	Base driver.Connector
}

func (c PostgresContextConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Base.Connect(ctx)
	if err != nil {
		return nil, pgschema.PreserveCanceledDBError(ctx, err)
	}
	pgConn, ok := conn.(*stdlib.Conn)
	if !ok {
		return nil, errors.Join(fmt.Errorf("unexpected postgres stdlib connection %T", conn), conn.Close())
	}
	return PostgresContextConn{stdlibConn: pgConn}, nil
}

func (c PostgresContextConnector) Driver() driver.Driver {
	return c.Base.Driver()
}

type stdlibConn = stdlib.Conn

type PostgresContextConn struct {
	*stdlibConn
}

func (c PostgresContextConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.stdlibConn.Prepare(query)
	if err != nil {
		return nil, fmt.Errorf("preparing postgres statement: %w", err)
	}
	return wrapPostgresStmt(stmt)
}

func (c PostgresContextConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.stdlibConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, pgschema.PreserveCanceledDBError(ctx, err)
	}
	return wrapPostgresStmt(stmt)
}

func (c PostgresContextConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.stdlibConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, pgschema.PreserveCanceledDBError(ctx, err)
	}
	return postgresContextTx{ctx: ctx, tx: tx}, nil
}

func (c PostgresContextConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.stdlibConn.ExecContext(ctx, query, args)
	return result, pgschema.PreserveCanceledDBError(ctx, err)
}

func (c PostgresContextConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.stdlibConn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, pgschema.PreserveCanceledDBError(ctx, err)
	}
	return wrapPostgresRows(ctx, rows)
}

func (c PostgresContextConn) Ping(ctx context.Context) error {
	return pgschema.PreserveCanceledDBError(ctx, c.stdlibConn.Ping(ctx))
}

func (c PostgresContextConn) ResetSession(ctx context.Context) error {
	return pgschema.PreserveCanceledDBError(ctx, c.stdlibConn.ResetSession(ctx))
}

type PostgresContextStmt struct {
	*stdlib.Stmt
}

func wrapPostgresStmt(stmt driver.Stmt) (driver.Stmt, error) {
	pgStmt, ok := stmt.(*stdlib.Stmt)
	if !ok {
		return nil, errors.Join(fmt.Errorf("unexpected postgres stdlib statement %T", stmt), stmt.Close())
	}
	return PostgresContextStmt{Stmt: pgStmt}, nil
}

func (s PostgresContextStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	result, err := s.Stmt.ExecContext(ctx, args)
	return result, pgschema.PreserveCanceledDBError(ctx, err)
}

func (s PostgresContextStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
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

// PostgresContextRows embeds *stdlib.Rows to retain Go 1.27 RowsColumnScanner
// and RowsColumnType* methods while preserving QueryContext's cancellation on
// Next, NextRow, and Close.
type PostgresContextRows struct {
	*stdlib.Rows

	ctx context.Context //nolint:containedctx // driver.Rows methods take no context.
}

func wrapPostgresRows(ctx context.Context, rows driver.Rows) (driver.Rows, error) {
	pgRows, ok := rows.(*stdlib.Rows)
	if !ok {
		return nil, errors.Join(fmt.Errorf("unexpected postgres stdlib rows %T", rows), rows.Close())
	}
	return PostgresContextRows{Rows: pgRows, ctx: ctx}, nil
}

func (r PostgresContextRows) Next(dest []driver.Value) error {
	return pgschema.PreserveCanceledDBError(r.ctx, r.Rows.Next(dest))
}

func (r PostgresContextRows) NextRow() error {
	return pgschema.PreserveCanceledDBError(r.ctx, r.Rows.NextRow())
}

func (r PostgresContextRows) Close() error {
	return pgschema.PreserveCanceledDBError(r.ctx, r.Rows.Close())
}
