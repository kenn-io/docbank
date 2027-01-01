package storetest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

// HoldTestSQLiteWriter takes SQLite's writer lock on a separate connection and
// reopens the store's writer pool with NoBusyWait, so a contended BEGIN fails
// at once instead of waiting out SQLite's wall-clock busy timeout. Run the
// caller inside synctest.Test so retry backoff uses fake time.
func HoldTestSQLiteWriter(t *testing.T, s *store.Store) *sql.Tx {
	t.Helper()
	require.NoError(t, s.WriteDB.Close())
	var err error
	s.WriteDB, err = s.Driver.Open(s.DBPath, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate, BusyTimeout: docsqlite.NoBusyWait})
	require.NoError(t, err)
	s.WriteDB.SetMaxOpenConns(1)
	writer, err := s.Driver.Open(s.DBPath, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	lock, err := writer.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := lock.Rollback(); err != nil {
			require.ErrorIs(t, err, sql.ErrTxDone)
		}
	})
	return lock
}
