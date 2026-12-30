package storetest

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
)

// NewPostgresQueryStore: Queries use setup-owned DDL and an explicitly granted runtime login. This
// constructs the qualified store surface; complete PostgreSQL vaults are not openable.
func NewPostgresQueryStore(t *testing.T) *store.Store {
	t.Helper()
	_, cfg, config := pgstoretest.NewDatabase(t)
	s, err := store.OpenPostgres(t.Context(), config, cfg, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

// NewTemplateDatabase returns a new database that already holds the
// canonical "documents" schema, its owner, and the settings of a runtime
// login with the qualified Store grants. Use it when a test needs the
// installed schema, not the installation.
func NewTemplateDatabase(t *testing.T) (*sql.DB, string, *pgx.ConnConfig) {
	t.Helper()
	setup, cfg, runtime := pgstoretest.NewDatabase(t)
	return setup, cfg.SchemaOwner, runtime
}

// OpenPostgresStore opens a Store in the "documents" schema through the
// runtime login settings from NewTemplateDatabase.
func OpenPostgresStore(tb testing.TB, owner string, login *pgx.ConnConfig) *store.Store {
	tb.Helper()
	s, err := store.OpenPostgres(tb.Context(), login, pgschema.Config{Schema: "documents", SchemaOwner: owner}, tb.TempDir())
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, s.Close()) })
	return s
}

func NewPostgresSchemaStore(t *testing.T, setup *sql.DB, cfg pgschema.Config) *store.Store {
	t.Helper()
	config := pgstoretest.RuntimeConfig(t, setup, cfg)
	s, err := store.OpenPostgres(t.Context(), config, cfg, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

type AfterFirstSelect struct {
	once sync.Once
	Run  func()
}

func (*AfterFirstSelect) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (trace *AfterFirstSelect) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.Err == nil && data.CommandTag.Select() {
		trace.once.Do(trace.Run)
	}
}
