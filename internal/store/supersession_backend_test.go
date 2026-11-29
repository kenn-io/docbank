package store

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/store/pgschema"
)

func checkSupersessionMetadataGraphValidationPostgres(t *testing.T) {
	t.Helper()
	setup, owner := pgtest.NewDatabase(t)
	cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
	s := newPostgresSchemaStore(t, setup, cfg)
	ctx := t.Context()
	seedNULValidityDeclarations(t, s)
	predecessor, err := s.CreateFile(ctx, s.RootID(), "previous.txt", fakeHash("abc1"), 1, "text/plain")
	require.NoError(t, err)
	successor, err := s.CreateFile(ctx, s.RootID(), "next.txt", fakeHash("abc2"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.PutSupersession(ctx, successor.ID, predecessor.ID, predecessor.Revision, nil)
	require.NoError(t, err)

	require.NoError(t, s.withStorageTx(ctx, func(tx *sql.Tx) error {
		high, err := s.auditNodeSequence(ctx, tx)
		if err != nil {
			return err
		}
		return s.validateMetadataState(ctx, tx, high)
	}))

	// Inject corruption outside the supported Store boundary, as in the batch-tag
	// receipt validator tests. Retained PostgreSQL authority must reject cycles
	// independently of write/import guards.
	_, err = setup.ExecContext(ctx, `INSERT INTO documents.node_supersessions(successor_node_id,predecessor_node_id,note,recorded_at) VALUES($1,$2,$3,$4)`,
		predecessor.ID, successor.ID, []byte{}, nowRFC3339())
	require.NoError(t, err)
	require.ErrorIs(t, s.withStorageTx(ctx, func(tx *sql.Tx) error {
		high, err := s.auditNodeSequence(ctx, tx)
		if err != nil {
			return err
		}
		return s.validateMetadataState(ctx, tx, high)
	}), ErrInvalidSupersession)
}

func seedNULValidityDeclarations(t *testing.T, s *Store) (Node, Node) {
	t.Helper()
	ctx := t.Context()
	predecessor, err := s.CreateFile(ctx, s.RootID(), "before.txt", fakeHash("beef"), 1, "text/plain")
	require.NoError(t, err)
	successor, err := s.CreateFile(ctx, s.RootID(), "after.txt", fakeHash("cafe"), 1, "text/plain")
	require.NoError(t, err)
	_, err = s.PutSupersession(ctx, successor.ID, predecessor.ID, predecessor.Revision, new("replacement\x00note"))
	require.NoError(t, err)
	_, err = s.PutEffectiveWindow(ctx, successor.ID, successor.Revision, "2025-01-01", "")
	require.NoError(t, err)
	return predecessor, successor
}
