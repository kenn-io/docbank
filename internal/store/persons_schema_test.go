package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDocumentPeopleStateSurvivesReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "docbank.db")
	s, err := Open(t.Context(), path)
	require.NoError(t, err)
	mustExec(t, s.db, `UPDATE document_people_state SET binding_epoch=7 WHERE singleton=1`)
	require.NoError(t, s.Close())

	reopened, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var binding int64
	require.NoError(t, reopened.db.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&binding))
	require.EqualValues(t, 7, binding)
}

func TestPristineMetadataTargetRequiresUntouchedPeopleState(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		return requirePristineMetadataTarget(t.Context(), tx, false)
	}))
	mustExec(t, s.db, `UPDATE document_people_state SET binding_epoch=2 WHERE singleton=1`)
	err := s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		return requirePristineMetadataTarget(t.Context(), tx, false)
	})
	require.ErrorContains(t, err, "not pristine")
}

func seedPeopleVersion(t *testing.T, s *Store) (int64, string) {
	t.Helper()
	name := uuid.NewString()
	node := mustFile(t, s, s.RootID(), name+".txt", strings.Repeat("a", 64), 1, "text/plain")
	return node.ID, node.CurrentVersionID
}
