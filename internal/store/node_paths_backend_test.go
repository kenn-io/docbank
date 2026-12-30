package store_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// Run through the same canonical catalog fixture on SQLite and PostgreSQL.
func checkPathQueries(t *testing.T, s *store.Store, directory, file corestore.Node) {
	t.Helper()
	ctx := t.Context()
	for _, path := range []string{"/café/report.pdf", "//cafe\u0301//report.pdf/", "café/report.pdf"} {
		got := storetest.MustNodeAt(t, s, path)
		require.Equal(t, file, got)
	}
	for _, path := range []string{"", "/", "///"} {
		got := storetest.MustNodeAt(t, s, path)
		require.Equal(t, s.RootID(), got.ID)
	}
	for _, tc := range []struct {
		path string
		want error
	}{
		{"/Café/report.pdf", corestore.ErrNotFound},
		{"/café/missing/report.pdf", corestore.ErrNotFound},
		{"/café/report.pdf/child", corestore.ErrNotFound},
		{"/café/report.pdf/..", vaultrecord.ErrInvalidName},
		{"/café/missing/..", corestore.ErrNotFound},
		{"/café/\x00", vaultrecord.ErrInvalidName},
		{"/café/\xff", vaultrecord.ErrInvalidName},
		{"/café/../report.pdf", vaultrecord.ErrInvalidName},
		{"/./missing", vaultrecord.ErrInvalidName},
	} {
		_, err := s.NodeByPath(ctx, tc.path)
		require.ErrorIs(t, err, tc.want, tc.path)
	}

	tx, err := s.WriteDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	const recordedAt = "2026-01-01T00:00:00.000000000Z"
	const name = `資料 "notes"`
	nestedID, err := s.InsertNodeTx(ctx, tx, directory.ID, name, vaultrecord.NodeKindDir, nil, recordedAt)
	require.NoError(t, err)
	leafID, err := s.InsertNodeTx(ctx, tx, nestedID, "leaf", vaultrecord.NodeKindDir, nil, recordedAt)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	view, err := s.NodeViewByPath(ctx, `/café/資料 "notes"/leaf`)
	require.NoError(t, err)
	require.Equal(t, leafID, view.Node.ID)
	require.Equal(t, `/café/資料 "notes"/leaf`, view.Path)

	ids := []int64{leafID, s.RootID(), file.ID, directory.ID, leafID}
	wantPaths := []string{`/café/資料 "notes"/leaf`, "/", "/café/report.pdf", "/café", `/café/資料 "notes"/leaf`}
	paths, err := s.PathsOf(ctx, s.DB, ids)
	require.NoError(t, err)
	require.Equal(t, wantPaths, paths)
	_, err = s.PathsOf(ctx, s.DB, []int64{leafID, 1 << 62, file.ID})
	require.ErrorIs(t, err, corestore.ErrNotFound)

	read, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = read.Rollback() }()
	before, err := s.NodeByPathIn(ctx, read, `/café/資料 "notes"/leaf`)
	require.NoError(t, err)
	_, err = s.WriteDB.ExecContext(ctx, `UPDATE nodes SET name='renamed' WHERE id=$1`, nestedID)
	require.NoError(t, err)
	retained, err := s.NodeByPathIn(ctx, read, `/café/資料 "notes"/leaf`)
	require.NoError(t, err)
	require.Equal(t, before, retained)
	paths, err = s.PathsOf(ctx, read, ids)
	require.NoError(t, err)
	require.Equal(t, wantPaths, paths)
	require.NoError(t, read.Commit())
	_, err = s.NodeByPath(ctx, `/café/資料 "notes"/leaf`)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	paths, err = s.PathsOf(ctx, s.DB, []int64{leafID, leafID})
	require.NoError(t, err)
	require.Equal(t, []string{"/café/renamed/leaf", "/café/renamed/leaf"}, paths)

	// Match trashNodeTx's topology: stamp the whole subtree, record the top
	// node's origin, then detach it. Display paths still describe retained nodes.
	trashTx, err := s.WriteDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = trashTx.Rollback() }()
	_, err = trashTx.ExecContext(ctx, `UPDATE nodes SET trashed_at=$1 WHERE id=$2 OR id=$3`,
		recordedAt, nestedID, leafID)
	require.NoError(t, err)
	_, err = trashTx.ExecContext(ctx, `UPDATE nodes SET parent_id=$1,trash_parent=$2,trash_name=name WHERE id=$3`,
		s.RootID(), directory.ID, nestedID)
	require.NoError(t, err)
	require.NoError(t, trashTx.Commit())
	_, err = s.NodeByPath(ctx, "/renamed/leaf")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	paths, err = s.PathsOf(ctx, s.DB, []int64{nestedID, leafID})
	require.NoError(t, err)
	require.Equal(t, []string{"/renamed", "/renamed/leaf"}, paths)
}
