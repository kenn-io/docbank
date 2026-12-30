package auditstore_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkAuditHistoryPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source, reader, publish, scopeID, child, outside := newAuditHistoryPostgresFixture(t)
	publish()
	ctx := t.Context()

	tx, err := reader.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	storetest.MustExec(t, tx, `SET LOCAL enable_seqscan=off; SET LOCAL enable_bitmapscan=off`)
	for _, tc := range []struct {
		query, index string
		args         []any
	}{
		{auditstore.AuditScopeHistoryPageSQL, "audit_record_event_scope", []any{scopeID, 3}},
		{auditstore.AuditScopeHistoryCursorPageSQL, "audit_record_event_scope", []any{scopeID, 2, 0, storetest.FakeHash("a720"), 3}},
		{auditstore.AuditNodeHistoryPageSQL, "audit_record_event_node", []any{child.ID, 3}},
		{auditstore.AuditNodeHistoryCursorPageSQL, "audit_record_event_node", []any{child.ID, 2, 0, storetest.FakeHash("a720"), 3}},
	} {
		rows, err := tx.QueryContext(ctx, "EXPLAIN "+tc.query, tc.args...)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var lines []string
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			lines = append(lines, line)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		plan := strings.Join(lines, "\n")
		require.Contains(t, plan, "Index Scan Backward using "+tc.index)
		require.NotContains(t, plan, "Sort")
	}
	require.NoError(t, tx.Rollback())

	first, err := reader.AuditHistory(ctx, child.ID, 2, "")
	require.NoError(t, err)
	require.Equal(t, "/Documents/renamed", first.Path)
	require.Equal(t, 3, first.Total)
	require.Len(t, first.Items, 2)
	require.Equal(t, "node_path", first.Items[0].Kind)
	require.Equal(t, "node_create", first.Items[1].Kind)
	require.NotNil(t, first.Items[0].OldPath)
	require.Equal(t, "/Documents/original", first.Items[0].OldPath.Path)
	require.NotEmpty(t, first.NextCursor)
	second, err := reader.AuditHistory(ctx, child.ID, 2, first.NextCursor)
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	require.Equal(t, "audit_inherit", second.Items[0].Kind)
	require.Empty(t, second.NextCursor)
	byPath, err := reader.AuditHistoryPath(ctx, first.Path, 2, "")
	require.NoError(t, err)
	require.Equal(t, first, byPath)
	_, err = reader.AuditHistory(ctx, outside.ID, 2, "")
	require.ErrorIs(t, err, corestore.ErrAuditNotEnrolled)

	// Pages cross both operation and event-ordinal boundaries. Compare with
	// history generated and read by the native SQLite store, including the
	// scope's baseline, chain head, member count and all canonical event fields.
	cursor := ""
	for page, kinds := range [][]string{{"node_path", "node_create"}, {"audit_inherit", "audit_enroll"}} {
		want, err := source.AuditScopeHistory(ctx, scopeID, 2, cursor)
		require.NoError(t, err)
		got, err := reader.AuditScopeHistory(ctx, scopeID, 2, cursor)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, 4, got.Total)
		require.Len(t, got.Items, 2)
		require.Equal(t, kinds[0], got.Items[0].Kind)
		require.Equal(t, kinds[1], got.Items[1].Kind)
		cursor = got.NextCursor
		if page == 0 {
			require.NotEmpty(t, cursor)
		}
	}
	require.Empty(t, cursor)
	_, err = reader.AuditScopeHistory(ctx, "11111111-1111-4111-8111-111111111111", 2, "")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkAuditHistorySnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, method := range []string{"node", "path", "scope"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			source, reader, publish, scopeID, child, _ := newAuditHistoryPostgresFixture(t)
			publish()
			read := func(s *store.Store) (any, error) {
				switch method {
				case "node":
					return s.AuditHistory(t.Context(), child.ID, 2, "")
				case "path":
					return s.AuditHistoryPath(t.Context(), "/Documents/renamed", 2, "")
				default:
					return s.AuditScopeHistory(t.Context(), scopeID, 2, "")
				}
			}
			before, err := read(reader)
			require.NoError(t, err)

			conn, err := reader.DB.Conn(t.Context())
			require.NoError(t, err)
			var config *pgx.ConnConfig
			err = conn.Raw(func(driverConn any) error {
				pgConn, ok := driverConn.(interface{ Conn() *pgx.Conn })
				require.True(t, ok)
				config = pgConn.Conn().Config().Copy()
				return nil
			})
			require.NoError(t, conn.Close())
			require.NoError(t, err)
			config.Tracer = &storetest.AfterFirstSelect{Run: func() {
				// Restore the queried path after two real renames, so each
				// entry point can read both the old and the new history.
				moved := storetest.MustMove(t, source, child.ID, *child.ParentID, "temporary", child.Revision)
				storetest.MustMove(t, source, child.ID, *child.ParentID, child.Name, moved.Revision)
				publish()
			}}
			db := stdlib.OpenDB(*config)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			snapshot := store.New(&corestore.Core{DB: db, Root: reader.RootID(), PostgresSchema: reader.PostgresSchema})
			during, err := read(snapshot)
			require.NoError(t, err)
			require.Equal(t, before, during)
			after, err := read(reader)
			require.NoError(t, err)
			require.NotEqual(t, before, after)
			want, err := read(source)
			require.NoError(t, err)
			require.Equal(t, want, after)
		})
	}
}

// Build a reachable directory-only history through normal operations, then
// copy its catalogs to canonical PostgreSQL DDL. This is a read fixture, not
// a production import path or a replacement for full metadata validation.
func newAuditHistoryPostgresFixture(t *testing.T) (*store.Store, *store.Store, func(), string, corestore.Node, corestore.Node) {
	t.Helper()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	reader := storetest.OpenPostgresStore(t, owner, login)
	source := storetest.New(t)
	require.NoError(t, reader.DB.QueryRowContext(t.Context(), `SELECT vault_uid FROM vault_metadata`).Scan(&source.Vault))
	_, err := source.WriteDB.ExecContext(t.Context(), `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	directory := storetest.MustDir(t, source, source.RootID(), "Documents")
	outside := storetest.MustDir(t, source, source.RootID(), "Outside")
	plan, err := source.PreviewInitialAudit(t.Context(), directory.ID, "cli", nil)
	require.NoError(t, err)
	status, err := source.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	child := storetest.MustDir(t, source, directory.ID, "original")
	child = storetest.MustMove(t, source, child.ID, directory.ID, "renamed", child.Revision)
	return source, reader, func() { copyAuditHistoryFixture(t, source, setup) }, status.Scopes[0].ID, child, outside
}

func copyAuditHistoryFixture(t *testing.T, source *store.Store, setup *sql.DB) {
	t.Helper()
	storetest.CopyStoreCatalogFixture(t, source, setup, []string{"nodes", "audit_records", "audit_authority", "audit_scopes", "audit_baselines", "audit_memberships"})
}
