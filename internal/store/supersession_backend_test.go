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

func seedNULValidityDeclarations(t *testing.T, s *Store) {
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
}

func checkSupersessionRequeuesPhotoExportSQLite(t *testing.T) {
	t.Helper()
	for _, operation := range []string{"supersession", "effective_window"} {
		t.Run(operation, func(t *testing.T) {
			s, asset, raw := xmpSidecarPhoto(t, newTestStore(t))
			importXMP(t, s, raw.ID, PhotoAuthored{Rating: 3, Confirmed: PhotoConfirmedRating})
			successor, err := s.CreateFile(t.Context(), s.RootID(), "replacement.txt", fakeHash("succ"), 1, "text/plain")
			require.NoError(t, err)
			require.Empty(t, xmpTargets(t, s))
			verifySupersessionPhotoExportRequeue(t, s, asset.ID, raw.NodeID, successor.ID, operation)
		})
	}
}

func checkSupersessionRequeuesPhotoExportPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, operation := range []string{"supersession", "effective_window"} {
		t.Run(operation, func(t *testing.T) {
			source, asset, raw := xmpSidecarPhoto(t, newTestStore(t))
			importXMP(t, source, raw.ID, PhotoAuthored{Rating: 3, Confirmed: PhotoConfirmedRating})
			successor, err := source.CreateFile(t.Context(), source.RootID(), "replacement.txt", fakeHash("succ"), 1, "text/plain")
			require.NoError(t, err)
			require.Empty(t, xmpTargets(t, source))
			setup, owner, login := newTemplateDatabase(t)
			target := openPostgresStore(t, owner, login)
			tables := append(append([]string{}, postgresEnrollmentCatalogs...), "blob_locations", "blob_packs", "blob_pack_entries", "photo_source_claims", "photo_timeline")
			copyStoreCatalogFixture(t, source, setup, tables)
			target.primaryStoreID = source.primaryStoreID
			for _, s := range []*Store{source, target} {
				verifySupersessionPhotoExportRequeue(t, s, asset.ID, raw.NodeID, successor.ID, operation)
			}
		})
	}
}

func verifySupersessionPhotoExportRequeue(t *testing.T, s *Store, assetID string, photoNodeID, successorID int64, operation string) {
	t.Helper()
	ctx := t.Context()
	node, err := s.NodeByID(ctx, photoNodeID)
	require.NoError(t, err)

	var unchanged SupersessionChange
	if operation == "supersession" {
		unchanged, err = s.DeleteSupersession(ctx, successorID, node.ID, node.Revision)
	} else {
		unchanged, err = s.DeleteEffectiveWindow(ctx, node.ID, node.Revision)
	}
	require.NoError(t, err)
	require.False(t, unchanged.Changed)

	var queued int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM photo_xmp_unsettled WHERE asset_id=$1`, assetID).Scan(&queued))
	require.Zero(t, queued, "unchanged declaration must leave a settled photo unqueued")

	var updated SupersessionChange
	if operation == "supersession" {
		updated, err = s.PutSupersession(ctx, successorID, node.ID, node.Revision, new("replaced photo"))
	} else {
		updated, err = s.PutEffectiveWindow(ctx, node.ID, node.Revision, "2025-01-01", "2025-12-31")
	}
	require.NoError(t, err)
	require.True(t, updated.Changed)

	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM photo_xmp_unsettled WHERE asset_id=$1`, assetID).Scan(&queued))
	require.Equal(t, 1, queued, "changing declaration must requeue a previously settled photo")
}
