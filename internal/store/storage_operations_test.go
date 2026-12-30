package store_test

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/packstore"
)

// SQLite accepts any bytes in a text column, so a daemon could save an error
// that no JSON answer can hold.
func TestStorageOperationReadRepairsSavedErrorBytes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	created, err := s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: "place", RequestDigest: storetest.FakeHash("a5"), RequestJSON: `{}`, PlanJSON: `{}`,
	})
	require.NoError(t, err)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE storage_operations SET error=$1 WHERE operation_id=$2`,
		"caf\xe9.jpg: denied", created.ID)
	require.NoError(t, err)
	listed, err := s.StorageOperations(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "caf\uFFFD.jpg: denied", listed[0].Error)
}

func checkStorageOperationPersistsProgressAndCancellation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	created, err := s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: "place", RequestDigest: storetest.FakeHash("a5"),
		RequestJSON: `{"version":1}`, PlanJSON: `{"hashes":["a"]}`, TotalObjects: 3,
	})
	require.NoError(t, err)
	require.NoError(t, corestore.ValidateUUIDv4(created.ID))
	assert.Equal(t, photostore.StorageOperationQueued, created.State)
	// A file name in an error may not be UTF-8; PostgreSQL would refuse it.
	require.NoError(t, s.NoteQueuedStorageOperation(t.Context(), created.ID, "caf\xe9.jpg: denied"))
	noted, err := s.StorageOperation(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, "caf\uFFFD.jpg: denied", noted.Error)
	require.NoError(t, s.NoteQueuedStorageOperation(t.Context(), created.ID, strings.Repeat("界", 2000)))
	queued, err := s.StorageOperation(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("界", 4096/3), queued.Error)

	claimed, err := s.ClaimStorageOperation(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, photostore.StorageOperationRunning, claimed.State)
	resumable, err := s.ResumableStorageOperations(t.Context())
	require.NoError(t, err)
	require.Equal(t, []store.StorageOperation{claimed}, resumable)
	claimed, err = s.ClaimStorageOperation(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, photostore.StorageOperationRunning, claimed.State)
	require.NoError(t, s.AdvanceStorageOperation(
		t.Context(), created.ID, "hash-1", 1, 1, 12,
	))
	require.NoError(t, s.RequestStorageOperationCancel(t.Context(), created.ID))

	current, err := s.StorageOperation(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, "hash-1", current.Cursor)
	assert.Equal(t, int64(1), current.CopiedObjects)
	assert.Equal(t, int64(1), current.CompletedObjects)
	assert.Equal(t, int64(12), current.CopiedBytes)
	assert.True(t, current.CancelRequested)

	require.NoError(t, s.FinishStorageOperation(
		t.Context(), created.ID, store.StorageOperationCancelled, `{"cancelled":true}`, "",
		time.Now().Add(24*time.Hour),
	))
	items, err := s.StorageOperations(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, store.StorageOperationCancelled, items[0].State)
	assert.NotNil(t, items[0].FinishedAt)
	require.ErrorIs(t, s.RequestStorageOperationCancel(t.Context(), created.ID), corestore.ErrStorageOperationTerminal)
}

func checkStorageOperationRejectsConcurrentEvacuationsForOneStore(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(t.Context(), secondary))

	first, err := s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: processingstore.StorageOperationKindEvacuate, SourceStoreID: secondary.ID,
		RequestDigest: storetest.FakeHash("b7"),
		RequestJSON:   `{"version":1}`, PlanJSON: `{"hashes":[]}`,
	})
	require.NoError(t, err)
	_, err = s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: processingstore.StorageOperationKindEvacuate, SourceStoreID: secondary.ID,
		RequestDigest: storetest.FakeHash("b8"),
		RequestJSON:   `{"version":1}`, PlanJSON: `{"hashes":[]}`,
	})
	require.ErrorIs(t, err, corestore.ErrBlobStoreState)

	require.NoError(t, s.FinishStorageOperation(
		t.Context(), first.ID, store.StorageOperationCompleted, `{}`, "",
		time.Now().Add(24*time.Hour),
	))
	_, err = s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: processingstore.StorageOperationKindEvacuate, SourceStoreID: secondary.ID,
		RequestDigest: storetest.FakeHash("b9"),
		RequestJSON:   `{"version":1}`, PlanJSON: `{"hashes":[]}`,
	})
	require.NoError(t, err)
}

func checkStorageOperationRetryPreservesEvacuationFinalization(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, phase := range []string{"queued", "reclaimed"} {
		t.Run(phase, func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			primary, err := s.PrimaryBlobStore(ctx)
			require.NoError(t, err)
			secondary, err := s.PrepareSecondaryBlobStore("archive", "filesystem", "archive_nas")
			require.NoError(t, err)
			require.NoError(t, s.RegisterBlobStore(ctx, secondary))
			require.NoError(t, s.BeginBlobStoreEvacuation(ctx, secondary.ID))
			op, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
				Kind: processingstore.StorageOperationKindEvacuate, SourceStoreID: secondary.ID,
				RequestDigest: storetest.FakeHash("ba"), RequestJSON: `{"version":1}`, PlanJSON: `{"hashes":[]}`,
			})
			require.NoError(t, err)
			_, err = s.ClaimStorageOperation(ctx, op.ID)
			require.NoError(t, err)
			hash := storetest.FakeHash("bb")
			storetest.MustExec(t, s.DB, `INSERT INTO blobs(hash,size,created_at) VALUES($1,4,$2)`, hash, corestore.NowRFC3339())
			for _, location := range []struct{ storeID, generation string }{
				{secondary.ID, "40000000-0000-4000-8000-000000000001"},
				{primary.ID, "40000000-0000-4000-8000-000000000002"},
			} {
				storetest.MustExec(t, s.DB, `INSERT INTO blob_locations(blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible) VALUES($1,$2,$3,'loose','raw',4,1)`, hash, location.storeID, location.generation)
			}
			finalized, err := s.FinalizeBlobStoreEvacuation(ctx, op.ID, secondary.ID, primary.ID)
			require.NoError(t, err)
			require.False(t, finalized.Detached)
			require.Equal(t, int64(1), finalized.RevokedLocations)
			remaining, err := s.ResolveBlobLocations(ctx, packstore.Hash(hash))
			require.NoError(t, err)
			require.Len(t, remaining.Candidates, 1)
			require.Equal(t, packstore.StoreID(primary.ID), remaining.Candidates[0].StoreID)
			cleanups, err := s.StorageOperationCleanups(ctx, op.ID)
			require.NoError(t, err)
			require.Equal(t, []store.StorageOperationCleanup{{StoreID: secondary.ID, Ref: packstore.ObjectRef{LooseHash: packstore.Hash(hash), LooseEncoding: packstore.LooseEncodingRaw}}}, cleanups)
			draining, err := s.BlobStoreBySelector(ctx, secondary.ID)
			require.NoError(t, err)
			require.Equal(t, "draining", draining.Lifecycle)
			require.ErrorIs(t, s.RequestStorageOperationCancel(ctx, op.ID), corestore.ErrStorageOperationTerminal)

			// Physical cleanup can fail after source authority has been revoked.
			require.NoError(t, s.DeferStorageOperation(ctx, op.ID, errors.New("cleanup unavailable")))
			queued, err := s.StorageOperation(ctx, op.ID)
			require.NoError(t, err)
			require.Equal(t, photostore.StorageOperationQueued, queued.State)
			require.Equal(t, "@finalizing", queued.Cursor)

			if phase == "reclaimed" {
				retried, err := s.ClaimStorageOperation(ctx, op.ID)
				require.NoError(t, err)
				assert.Equal(t, "@finalizing", retried.Cursor)
			}
			require.ErrorIs(t, s.RequestStorageOperationCancel(ctx, op.ID), corestore.ErrStorageOperationTerminal)
			current, err := s.StorageOperation(ctx, op.ID)
			require.NoError(t, err)
			assert.False(t, current.CancelRequested, "retry must preserve the finalizing evacuation's cancellation boundary")
		})
	}
}

func checkStorageOperationRejectsCancellationAfterTerminalState(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	created, err := s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: "place", RequestDigest: storetest.FakeHash("c7"),
		RequestJSON: `{"version":1}`, PlanJSON: `{"hashes":[]}`,
	})
	require.NoError(t, err)
	require.NoError(t, s.FinishStorageOperation(
		t.Context(), created.ID, store.StorageOperationCompleted, `{}`, "",
		time.Now().Add(24*time.Hour),
	))

	err = s.RequestStorageOperationCancel(t.Context(), created.ID)
	require.ErrorIs(t, err, corestore.ErrStorageOperationTerminal)
}

func checkStorageOperationCleanupPersistsUntilCompleted(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	created, err := s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: "place", RequestDigest: storetest.FakeHash("d8"),
		RequestJSON: `{"version":1}`, PlanJSON: `{"hashes":[]}`,
	})
	require.NoError(t, err)
	ref := packstore.ObjectRef{
		LooseHash:     packstore.Hash(storetest.FakeHash("e9")),
		LooseEncoding: packstore.LooseEncodingRaw,
	}
	err = s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return store.RecordStorageOperationCleanupTx(
			t.Context(), tx, created.ID, s.PrimaryStoreID, []packstore.ObjectRef{ref},
		)
	})
	require.NoError(t, err)

	items, err := s.StorageOperationCleanups(t.Context(), created.ID)
	require.NoError(t, err)
	require.Equal(t, []store.StorageOperationCleanup{{
		StoreID: s.PrimaryStoreID, Ref: ref,
	}}, items)
	require.NoError(t, s.CompleteStorageOperationCleanup(
		t.Context(), created.ID, items[0],
	))
	items, err = s.StorageOperationCleanups(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func checkPruneExpiredStorageOperationsPreservesPendingCleanup(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	now := time.Now().UTC()
	createTerminal := func() store.StorageOperation {
		created, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
			Kind: "place", RequestDigest: storetest.FakeHash("fa"),
			RequestJSON: `{"version":1}`, PlanJSON: `{"hashes":[]}`,
		})
		require.NoError(t, err)
		require.NoError(t, s.FinishStorageOperation(
			ctx, created.ID, store.StorageOperationCompleted, `{}`, "", now.Add(24*time.Hour),
		))
		return created
	}
	expired := createTerminal()
	atBoundary := createTerminal()
	future := createTerminal()
	protected := createTerminal()
	storetest.MustExec(t, s.DB, `
		UPDATE storage_operations
		SET retention_until=CASE operation_id
			WHEN $1 THEN $2 WHEN $3 THEN $4 WHEN $5 THEN $6 WHEN $7 THEN $8 END
		WHERE operation_id IN ($9,$10,$11,$12)`,
		expired.ID, now.Add(-time.Hour).Format(corestore.TimestampLayout),
		atBoundary.ID, now.Format(corestore.TimestampLayout),
		future.ID, now.Add(time.Hour).Format(corestore.TimestampLayout),
		protected.ID, now.Add(-time.Hour).Format(corestore.TimestampLayout),
		expired.ID, atBoundary.ID, future.ID, protected.ID,
	)
	ref := packstore.ObjectRef{
		LooseHash:     packstore.Hash(storetest.FakeHash("fb")),
		LooseEncoding: packstore.LooseEncodingRaw,
	}
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return store.RecordStorageOperationCleanupTx(
			ctx, tx, protected.ID, s.PrimaryStoreID, []packstore.ObjectRef{ref},
		)
	}))

	pruned, err := s.PruneExpiredStorageOperations(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, int64(2), pruned)
	_, err = s.StorageOperation(ctx, expired.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.StorageOperation(ctx, atBoundary.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.StorageOperation(ctx, future.ID)
	require.NoError(t, err)
	_, err = s.StorageOperation(ctx, protected.ID)
	require.NoError(t, err)

	require.NoError(t, s.CompleteStorageOperationCleanup(
		ctx, protected.ID, store.StorageOperationCleanup{StoreID: s.PrimaryStoreID, Ref: ref},
	))
	pruned, err = s.PruneExpiredStorageOperations(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, int64(1), pruned)
	_, err = s.StorageOperation(ctx, protected.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
