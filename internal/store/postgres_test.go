package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPostgresPoolBindingPostgres(t *testing.T) {
	t.Parallel()
	setup, owner := pgtest.NewDatabase(t)
	cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
	connection := pgstoretest.RuntimeConfig(t, setup, cfg)
	release := pgtest.ReserveSchemaInstall(t)
	_, err := pgschema.Setup(t.Context(), setup, pgschema.Config{Schema: "other", SchemaOwner: owner})
	release()
	require.NoError(t, err)
	connection.RuntimeParams["search_path"] = "other,pg_catalog"
	s, err := store.OpenPostgres(t.Context(), connection, cfg, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	first, err := s.DB.Conn(t.Context())
	require.NoError(t, err)
	defer func() { _ = first.Close() }()
	second, err := s.DB.Conn(t.Context())
	require.NoError(t, err)
	defer func() { _ = second.Close() }()
	for _, conn := range []*sql.Conn{first, second} {
		var schema string
		require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema))
		require.Equal(t, "documents", schema)
	}
	require.NoError(t, first.Close())
	require.NoError(t, second.Close())
	s.DB.SetMaxIdleConns(0)
	storetest.MustDir(t, s, s.RootID(), "bound")
	var wrong int
	require.NoError(t, setup.QueryRowContext(t.Context(), `SELECT count(*) FROM other.nodes WHERE name='bound'`).Scan(&wrong))
	require.Zero(t, wrong)
	var right int
	require.NoError(t, setup.QueryRowContext(t.Context(), `SELECT count(*) FROM documents.nodes WHERE name='bound'`).Scan(&right))
	require.Equal(t, 1, right)
}

func TestPostgresOpenerRefusesOwnerPostgres(t *testing.T) {
	t.Parallel()
	setup, owner := pgtest.NewDatabase(t)
	cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
	release := pgtest.ReserveSchemaInstall(t)
	_, err := pgschema.Setup(t.Context(), setup, cfg)
	release()
	require.NoError(t, err)
	var connection *pgx.ConnConfig
	conn, err := setup.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		pgConn, ok := raw.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("unexpected postgres driver %T", raw)
		}
		connection = pgConn.Conn().Config().Copy()
		return nil
	}))
	require.NoError(t, conn.Close())
	s, err := store.OpenPostgres(t.Context(), connection, cfg, t.TempDir())
	require.Error(t, err)
	require.Nil(t, s)
}

func TestPostgresLaneControlsAreVaultLocalPostgres(t *testing.T) {
	// Isolate the working directory in case the store uses it for lane controls.
	t.Chdir(t.TempDir())
	first := storetest.NewPostgresQueryStore(t)
	second := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	lane := processingstore.StorageOperationKindPhotoImport

	_, err := first.SetLaneControl(ctx, processingstore.LaneControl{Lane: lane, Paused: true, Concurrency: 1}, 1)
	require.NoError(t, err)
	firstControl, err := first.LaneControl(ctx, lane)
	require.NoError(t, err)
	require.True(t, firstControl.Paused)
	require.EqualValues(t, 2, firstControl.Revision)

	secondControl, err := second.LaneControl(ctx, lane)
	require.NoError(t, err)
	require.False(t, secondControl.Paused, "pausing one vault must not pause another vault")
	require.EqualValues(t, 1, secondControl.Revision)
}

// Template copies stand in for separate installations, so a copy must not
// share the identities that pgschema.Setup chose for the template.
func TestTemplateCopiesHaveTheirOwnIdentitiesPostgres(t *testing.T) {
	t.Parallel()
	identities := func(setup *sql.DB) []string {
		var vault, epoch, incarnation, current, store, ownership string
		require.NoError(t, setup.QueryRowContext(t.Context(), `SELECT
			(SELECT vault_uid::text FROM documents.vault_metadata),
			(SELECT epoch FROM documents.vault_change_head),
			(SELECT incarnation_id FROM documents.processing_incarnations),
			(SELECT incarnation_id FROM documents.current_processing_incarnation),
			(SELECT store_id FROM documents.blob_stores),
			(SELECT ownership_epoch FROM documents.blob_stores)`).Scan(&vault, &epoch, &incarnation, &current, &store, &ownership))
		require.Equal(t, incarnation, current)
		return []string{vault, epoch, incarnation, store, ownership}
	}
	first, _, _ := pgstoretest.NewDatabase(t)
	second, _, _ := pgstoretest.NewDatabase(t)
	a, b := identities(first), identities(second)
	for i := range a {
		require.NotEqual(t, a[i], b[i], "identity %d", i)
	}
}

// renewIdentities renews the tables in which Setup writes rows. A new table
// that Setup fills needs a renewal there too, or every copy shares its rows.
func TestSetupFillsOnlyRenewedTablesPostgres(t *testing.T) {
	t.Parallel()
	setup, owner := pgtest.NewDatabase(t)
	release := pgtest.ReserveSchemaInstall(t)
	_, err := pgschema.Setup(t.Context(), setup, pgschema.Config{Schema: "documents", SchemaOwner: owner})
	release()
	require.NoError(t, err)
	rows, err := setup.QueryContext(t.Context(), `SELECT table_name FROM information_schema.tables
		WHERE table_schema='documents' AND table_type='BASE TABLE' ORDER BY table_name`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var tables []string
	for rows.Next() {
		var table string
		require.NoError(t, rows.Scan(&table))
		tables = append(tables, table)
	}
	require.NoError(t, rows.Err())
	var filled []string
	for _, table := range tables {
		var exists bool
		require.NoError(t, setup.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM documents.`+pgx.Identifier{table}.Sanitize()+`)`).Scan(&exists))
		if exists {
			filled = append(filled, table)
		}
	}
	require.Equal(t, pgstoretest.InitializedTables, filled)
}

func TestOpenPostgresDBPreservesCancellationPostgres(t *testing.T) {
	t.Parallel()
	setup, owner := pgtest.NewDatabase(t)
	cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
	runtime := pgstoretest.RuntimeConfig(t, setup, cfg)

	t.Run("query canceled before send inside tx", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		config := runtime.Copy()
		config.Tracer = postgresQueryTracer{onStart: func(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) {
			if strings.Contains(data.SQL, "SELECT 42") {
				cancel()
			}
		}}
		db := store.OpenPostgresDB(*config)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		var value int
		err = tx.QueryRowContext(ctx, "SELECT 42").Scan(&value)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, driver.ErrBadConn)
	})

	t.Run("exec canceled before send inside tx", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		config := runtime.Copy()
		config.Tracer = postgresQueryTracer{onStart: func(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) {
			if strings.Contains(data.SQL, "SELECT 43") {
				cancel()
			}
		}}
		db := store.OpenPostgresDB(*config)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, "SELECT 43")
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, driver.ErrBadConn)
	})

	t.Run("prepared statement canceled before send inside tx", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"query", "exec"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				config := runtime.Copy()
				config.Tracer = postgresQueryTracer{onStart: func(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) {
					if strings.Contains(data.SQL, "SELECT $1::int") {
						cancel()
					}
				}}
				db := store.OpenPostgresDB(*config)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
				tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				stmt, err := tx.PrepareContext(ctx, "SELECT $1::int")
				require.NoError(t, err)
				defer func() { _ = stmt.Close() }()
				if mode == "query" {
					var value int
					err = stmt.QueryRowContext(ctx, 7).Scan(&value)
				} else {
					_, err = stmt.ExecContext(ctx, 7)
				}
				require.ErrorIs(t, err, context.Canceled)
			})
		}
	})

	t.Run("deadline exceeded before send inside tx", func(t *testing.T) {
		t.Parallel()
		ctx, expire := context.WithCancelCause(t.Context())
		defer expire(nil)
		deadlineCtx := deadlineErrorContext{Context: ctx}
		config := runtime.Copy()
		config.Tracer = postgresQueryTracer{onStart: func(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) {
			if strings.Contains(data.SQL, "SELECT 44") {
				expire(context.DeadlineExceeded)
			}
		}}
		db := store.OpenPostgresDB(*config)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		tx, err := db.BeginTx(deadlineCtx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		var value int
		err = tx.QueryRowContext(deadlineCtx, "SELECT 44").Scan(&value)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, driver.ErrBadConn)
	})

	t.Run("unrelated SQL error is not masked even when ctx cancels concurrently", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		config := runtime.Copy()
		config.Tracer = postgresQueryTracer{onEnd: func(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
			if pgErr, ok := errors.AsType[*pgconn.PgError](data.Err); ok && pgErr.Code == "42P01" {
				cancel()
			}
		}}
		db := store.OpenPostgresDB(*config)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, "SELECT * FROM nonexistent_table_for_cancel_test")
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "expected PgError, got %v", err)
		require.Equal(t, "42P01", pgErr.Code)
		require.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("rows column scanner and column types preserved", func(t *testing.T) {
		t.Parallel()
		db := store.OpenPostgresDB(*runtime)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		rows, err := db.QueryContext(t.Context(),
			`SELECT ARRAY['alpha','beta']::text[], 42::int4, 'hello'::varchar(16), 12.34::numeric(10,2)`)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()

		types, err := rows.ColumnTypes()
		require.NoError(t, err)
		require.Len(t, types, 4)
		require.Equal(t, "INT4", types[1].DatabaseTypeName())
		require.Equal(t, reflect.TypeFor[int32](), types[1].ScanType())
		require.Equal(t, "VARCHAR", types[2].DatabaseTypeName())
		length, ok := types[2].Length()
		require.True(t, ok)
		require.EqualValues(t, 16, length)
		require.Equal(t, "NUMERIC", types[3].DatabaseTypeName())
		precision, scale, ok := types[3].DecimalSize()
		require.True(t, ok)
		require.EqualValues(t, 10, precision)
		require.EqualValues(t, 2, scale)

		require.True(t, rows.Next())
		var (
			tags   []string
			num    int32
			label  string
			amount float64
		)
		// Scanning a PostgreSQL text[] directly into []string requires Go 1.27
		// driver.RowsColumnScanner forwarding.
		require.NoError(t, rows.Scan(&tags, &num, &label, &amount))
		require.Equal(t, []string{"alpha", "beta"}, tags)
		require.Equal(t, int32(42), num)
		require.Equal(t, "hello", label)
		require.InDelta(t, 12.34, amount, 1e-9)
		require.False(t, rows.Next())
		require.NoError(t, rows.Err())
	})

	t.Run("rows close preserves 57014 cancellation", func(t *testing.T) {
		t.Parallel()
		config := runtime.Copy()
		config.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
			return &pgconn.CancelRequestContextWatcherHandler{Conn: conn, DeadlineDelay: 5 * time.Second}
		}
		db := store.OpenPostgresDB(*config)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		db.SetMaxOpenConns(1)
		var pid int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid))

		holder, err := setup.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = holder.Rollback() }()
		const lockKey = int64(912082)
		_, err = holder.ExecContext(t.Context(), `SELECT pg_advisory_xact_lock($1)`, lockKey)
		require.NoError(t, err)

		queryCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// Send a small first row followed by 128 KiB of filler rows so row 1 is
		// completely flushed out of PostgreSQL's wire send buffer (8 KiB on PG 16)
		// before the final row blocks on the advisory lock.
		rows, err := db.QueryContext(queryCtx,
			`SELECT 'first' UNION ALL SELECT repeat('x', 4096) FROM generate_series(1, 32) UNION ALL SELECT pg_advisory_xact_lock($1)::text`,
			lockKey)
		require.NoError(t, err)
		require.True(t, rows.Next())
		var first string
		require.NoError(t, rows.Scan(&first))
		require.NoError(t, rows.Err())
		require.Equal(t, "first", first)

		closed := make(chan error, 1)
		go func() { closed <- rows.Close() }()
		for waiting := false; !waiting; {
			select {
			case err := <-closed:
				t.Fatalf("rows.Close returned before cancellation: %v", err)
			default:
			}
			require.NoError(t, setup.QueryRowContext(t.Context(), `SELECT EXISTS (
				SELECT 1 FROM pg_catalog.pg_locks WHERE pid=$1 AND locktype='advisory' AND NOT granted
			)`, pid).Scan(&waiting))
		}
		cancel()
		err = <-closed
		require.ErrorIs(t, err, context.Canceled)
	})
}

type postgresQueryTracer struct {
	onStart func(context.Context, *pgx.Conn, pgx.TraceQueryStartData)
	onEnd   func(context.Context, *pgx.Conn, pgx.TraceQueryEndData)
}

func (tr postgresQueryTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if tr.onStart != nil {
		tr.onStart(ctx, conn, data)
	}
	return ctx
}

func (tr postgresQueryTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	if tr.onEnd != nil {
		tr.onEnd(ctx, conn, data)
	}
}

type deadlineErrorContext struct{ context.Context }

func (c deadlineErrorContext) Err() error {
	if errors.Is(context.Cause(c.Context), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}
