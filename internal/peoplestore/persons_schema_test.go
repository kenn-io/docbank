package peoplestore_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestDocumentPeopleStateSurvivesReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "docbank.db")
	s, err := store.Open(t.Context(), path)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE document_people_state SET binding_epoch=7 WHERE singleton=1`)
	require.NoError(t, s.Close())

	reopened, err := store.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var binding int64
	require.NoError(t, reopened.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&binding))
	require.EqualValues(t, 7, binding)
}

func TestPristineMetadataTargetRequiresUntouchedPeopleState(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return store.RequirePristineMetadataTarget(t.Context(), tx, false)
	}))
	storetest.MustExec(t, s.DB, `UPDATE document_people_state SET binding_epoch=2 WHERE singleton=1`)
	err := s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return store.RequirePristineMetadataTarget(t.Context(), tx, false)
	})
	require.ErrorContains(t, err, "not pristine")
}
