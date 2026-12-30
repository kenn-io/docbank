package storetest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func ExplainQueryPlan(t *testing.T, s *store.Store, query string, args ...any) string {
	t.Helper()
	rows, err := s.DB.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(details, "\n")
}

func WalkTestDrivers() []struct {
	Name   string
	Driver docsqlite.Driver
} {
	return []struct {
		Name   string
		Driver docsqlite.Driver
	}{
		{Name: "build default", Driver: corestore.DefaultSQLiteDriver()},
		{Name: "pure Go", Driver: modernc.Driver{}},
	}
}

func NewTestStoreWithDriver(t *testing.T, driver docsqlite.Driver) *store.Store {
	t.Helper()
	s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"), driver)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}
