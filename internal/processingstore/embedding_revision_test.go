package processingstore_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkEmbeddingWriteRevision(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	_, unsubscribe := s.SubscribePhotoEvents()
	defer unsubscribe()
	revision := s.WriteRevision()
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		var count int
		return tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes`).Scan(&count)
	}))
	require.Equal(t, revision, s.WriteRevision(), "read-only transactions leave the vault idle")
	rollback := errors.New("synthetic rollback")
	require.ErrorIs(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		storetest.MustExec(t, tx, `UPDATE nodes SET name=name WHERE id=$1`, s.RootID())
		return rollback
	}), rollback)
	require.Equal(t, revision, s.WriteRevision(), "rolled-back writes leave the vault idle")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE nodes SET name=name WHERE id=$1`, s.RootID())
		return err
	}))
	require.Greater(t, s.WriteRevision(), revision)
	revision = s.WriteRevision()
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "idle-worker", time.Now(), time.Minute, []string{storetest.EmbeddingCatalogDescriptor().Fingerprint})
	require.NoError(t, err)
	require.False(t, found)
	require.Equal(t, revision, s.WriteRevision(), "empty claims leave the vault idle")
}

func checkVectorReaderAcceptedOwnersAndBookkeeping(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, _, source := storetest.PublishedVectorIndexFixture(t, open(t))
	now := time.Now().UTC()
	generation := storetest.PublishVectorIndexForTest(t, s, source.VectorSpaceID, now, storetest.VectorIndexPublish{})
	events := storetest.WatchPhotoChanges(t, s)
	revision := s.WriteRevision()
	owner := "reader\\one\x00two"
	lease, err := s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, owner, now, time.Minute)
	require.NoError(t, err)
	require.Equal(t, generation, lease.Generation)
	var stored string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT owner FROM vector_index_reader_leases WHERE lease_id=$1`, lease.ID).Scan(&stored))
	require.Equal(t, owner, stored)
	require.Equal(t, revision, s.WriteRevision(), "search acquisition keeps discovery settled")
	require.Empty(t, events, "search acquisition keeps photo subscribers quiet")
	require.NoError(t, s.ReleaseVectorIndexGeneration(t.Context(), lease.ID, lease.FencingToken, now))
	require.Equal(t, revision, s.WriteRevision(), "search release keeps discovery settled")
	require.Empty(t, events, "search release keeps photo subscribers quiet")
	_, err = s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "expired-reader", now, time.Minute)
	require.NoError(t, err)
	_, err = s.ReclaimVectorIndexGenerations(t.Context(), now.Add(2*time.Minute))
	require.NoError(t, err)
	require.Equal(t, revision, s.WriteRevision(), "expired reader cleanup keeps discovery settled")
	require.Empty(t, events, "expired reader cleanup keeps photo subscribers quiet")
}

func TestEmbeddingWriteRevisionIgnoresUnavailableCoverageBookkeeping(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	coverage := []processingstore.VectorIndexUnavailableCoverage{{
		VectorSpaceID: storetest.HashVectorIndexTest("space"), SourceManifestChecksum: storetest.HashVectorIndexTest("source"),
		Missing: []processingstore.VectorIndexUnavailableSet{{EmbeddingSetID: storetest.HashVectorIndexTest("set"),
			VectorSetID: storetest.HashVectorIndexTest("vectors"), PayloadBlobHash: storetest.HashVectorIndexTest("blob")}},
		ExternalReembeddingRequired: true,
	}}
	revision := s.WriteRevision()
	for range 2 {
		require.NoError(t, s.ReplaceVectorIndexUnavailableCoverage(t.Context(), coverage))
		require.Equal(t, revision, s.WriteRevision(), "periodic coverage replacement keeps discovery settled")
	}
	var missing int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_index_unavailable_coverage`).Scan(&missing))
	require.Equal(t, 1, missing)
	require.NoError(t, s.ReplaceVectorIndexUnavailableCoverage(t.Context(), nil))
	require.Equal(t, revision, s.WriteRevision(), "clearing coverage keeps discovery settled")
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_index_unavailable_coverage`).Scan(&missing))
	require.Zero(t, missing)
}
