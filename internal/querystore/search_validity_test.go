package querystore_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
)

func checkSearchValiditySQLite(t *testing.T) {
	t.Helper()
	checkSearchValidity(t, storetest.New(t), nil)
}

func checkSearchValidityPostgres(t *testing.T) {
	t.Helper()
	setup, owner := pgtest.NewDatabase(t)
	s := storetest.NewPostgresSchemaStore(t, setup, pgschema.Config{Schema: "documents", SchemaOwner: owner})
	checkSearchValidity(t, s, func(old, next int64) {
		_, err := setup.ExecContext(t.Context(), `INSERT INTO documents.node_supersessions(successor_node_id,predecessor_node_id,note,recorded_at) VALUES($1,$2,'','2025-01-01T00:00:00Z')`, next, old)
		require.NoError(t, err)
		_, err = setup.ExecContext(t.Context(), `INSERT INTO documents.node_effective_windows(node_id,effective_from,effective_to) VALUES($1,'2025-01-01',NULL)`, next)
		require.NoError(t, err)
	})
}

func checkSearchValiditySnapshotPostgres(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	setup, owner := pgtest.NewDatabase(t)
	s := storetest.NewPostgresSchemaStore(t, setup, pgschema.Config{Schema: "documents", SchemaOwner: owner})
	scope := storetest.MustDir(t, s, s.RootID(), "leases")
	old := storetest.MustFile(t, s, scope.ID, "old.txt", storetest.FakeHash("old"), 1, "text/plain")
	next := storetest.MustFile(t, s, scope.ID, "new.txt", storetest.FakeHash("new"), 1, "text/plain")
	_, err := setup.ExecContext(ctx, `INSERT INTO documents.node_supersessions(successor_node_id,predecessor_node_id,note,recorded_at) VALUES($1,$2,'','2025-01-01T00:00:00Z')`, next.ID, old.ID)
	require.NoError(t, err)

	conn, err := s.DB.Conn(ctx)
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
	var moveErr error
	var movedPath string
	// Commit the move after eligibility is read, before successor paths are read.
	config.Tracer = &storetest.AfterFirstSelect{Run: func() {
		_, movedPath, moveErr = s.Move(ctx, next.ID, s.RootID(), "new.txt", next.Revision)
	}}
	readDB := stdlib.OpenDB(*config)
	t.Cleanup(func() { require.NoError(t, readDB.Close()) })
	reader := store.New(&corestore.Core{DB: readDB, Root: s.Root, PostgresSchema: s.PostgresSchema})
	filter := querystore.SearchOptions{UnderNodeID: scope.ID}
	got, err := reader.SearchResultValidity(ctx, filter, []int64{old.ID})
	require.NoError(t, moveErr)
	require.Equal(t, "/new.txt", movedPath)
	require.NoError(t, err)
	require.Equal(t, []querystore.SearchValiditySuccessor{{NodeID: next.ID, Path: "/leases/new.txt"}}, got[old.ID].Successors)
}

func checkSearchValidity(t *testing.T, s *store.Store, seed func(int64, int64)) {
	t.Helper()
	ctx := t.Context()
	scope := storetest.MustDir(t, s, s.RootID(), "leases")
	old := storetest.MustFile(t, s, scope.ID, "old.txt", storetest.FakeHash("old"), 1, "text/plain; charset=utf-8")
	next := storetest.MustFile(t, s, s.RootID(), "new.txt", storetest.FakeHash("new"), 1, "text/plain")
	if seed != nil {
		seed(old.ID, next.ID)
	} else {
		_, err := s.PutSupersession(ctx, next.ID, old.ID, old.Revision, new(""))
		require.NoError(t, err)
		_, err = s.PutEffectiveWindow(ctx, next.ID, next.Revision, "2025-01-01", "")
		require.NoError(t, err)
	}
	ids := []int64{old.ID, next.ID}
	got, err := s.SearchResultValidity(ctx, querystore.SearchOptions{}, ids)
	require.NoError(t, err)
	require.True(t, got[old.ID].Declared)
	require.Equal(t, []querystore.SearchValiditySuccessor{{NodeID: next.ID, Path: "/new.txt", EffectiveFrom: "2025-01-01"}}, got[old.ID].Successors)
	require.True(t, got[next.ID].Declared)
	require.Equal(t, "2025-01-01", got[next.ID].Window.From)
	for _, filter := range []querystore.SearchOptions{{ContentVersionIDs: []string{old.CurrentVersionID}}, {UnderNodeID: scope.ID}} {
		got, err = s.SearchResultValidity(ctx, filter, ids)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Empty(t, got[old.ID].Successors)
		require.False(t, got[old.ID].Declared)
	}
	next = storetest.MustNode(t, s, next.ID)
	storetest.MustTrash(t, s, next.ID, next.Revision)
	got, err = s.SearchResultValidity(ctx, querystore.SearchOptions{}, ids)
	require.NoError(t, err)
	require.Empty(t, got[old.ID].Successors)
}
