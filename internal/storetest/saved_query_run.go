package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func SavedQueryRunCount(t *testing.T, s *store.Store, id string, photos bool) int {
	t.Helper()
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM saved_query_runs WHERE saved_query_id=$1 AND photos=$2`, id, corestore.BoolInt(photos),
	).Scan(&count))
	return count
}

func PersistedSavedQueryRun(t *testing.T, s *store.Store, id string) querystore.SavedQueryRun {
	t.Helper()
	run, err := querystore.ScanSavedQueryRun(s.DB.QueryRowContext(t.Context(), querystore.SavedQueryRunSelect+` WHERE run_id=$1`, id))
	require.NoError(t, err)
	return run
}
