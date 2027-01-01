package store_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
)

func checkSecondaryBlobStoreLifecycle(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	secondary, err := s.PrepareSecondaryBlobStore("archive", "filesystem", "archive_nas")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(t.Context(), secondary))

	stores, err := s.BlobStores(t.Context())
	require.NoError(t, err)
	require.Len(t, stores, 2)
	assert.Equal(t, "primary", stores[0].Role)
	assert.Equal(t, secondary, stores[1])

	resolved, err := s.BlobStoreBySelector(t.Context(), secondary.ID)
	require.NoError(t, err)
	assert.Equal(t, secondary, resolved)
	resolved, err = s.BlobStoreBySelector(t.Context(), "archive")
	require.NoError(t, err)
	assert.Equal(t, secondary, resolved)

	require.NoError(t, s.DetachBlobStore(t.Context(), secondary.ID))
	detached, err := s.BlobStoreBySelector(t.Context(), secondary.ID)
	require.NoError(t, err)
	assert.Equal(t, "detached", detached.Lifecycle)
	require.NoError(t, s.UnregisterBlobStore(t.Context(), secondary.ID))
	_, err = s.BlobStoreBySelector(t.Context(), secondary.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkBlobStoreRemovalRejectsActiveDestinationOperation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	secondary, err := s.PrepareSecondaryBlobStore("archive", "filesystem", "archive_nas")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(t.Context(), secondary))
	operation, err := s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: "place", StoreReferences: []store.StorageOperationStoreReference{{
			StoreID: secondary.ID, Role: "destination",
		}},
		RequestDigest: storetest.FakeHash("91"), RequestJSON: `{}`, PlanJSON: `{}`,
	})
	require.NoError(t, err)
	require.ErrorIs(t, s.DetachBlobStore(t.Context(), secondary.ID), corestore.ErrBlobStoreState)
	require.NoError(t, s.FinishStorageOperation(
		t.Context(), operation.ID, store.StorageOperationCompleted, `{}`, "",
		time.Now().Add(time.Hour),
	))

	operation, err = s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: "repair", StoreReferences: []store.StorageOperationStoreReference{{
			StoreID: secondary.ID, Role: "destination",
		}},
		RequestDigest: storetest.FakeHash("92"), RequestJSON: `{}`, PlanJSON: `{}`,
	})
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE blob_stores SET lifecycle=$1 WHERE store_id=$2`,
		store.BlobStoreLifecycleDetached, secondary.ID,
	)
	require.ErrorIs(t, s.UnregisterBlobStore(t.Context(), secondary.ID), corestore.ErrBlobStoreState)
	_, err = s.BlobStoreBySelector(t.Context(), secondary.ID)
	require.NoError(t, err)

	_, err = s.ClaimStorageOperation(t.Context(), operation.ID)
	require.NoError(t, err)
	require.ErrorIs(t, s.UnregisterBlobStore(t.Context(), secondary.ID), corestore.ErrBlobStoreState)
	require.NoError(t, s.FinishStorageOperation(
		t.Context(), operation.ID, store.StorageOperationCompleted, `{}`, "",
		time.Now().Add(time.Hour),
	))
	require.NoError(t, s.UnregisterBlobStore(t.Context(), secondary.ID))
}

func checkBlobStoreRemovalRequiresEmptyDetachedSecondary(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	primary, err := s.PrimaryBlobStore(t.Context())
	require.NoError(t, err)
	require.ErrorIs(t, s.DetachBlobStore(t.Context(), primary.ID), corestore.ErrBlobStorePrimary)

	secondary, err := s.PrepareSecondaryBlobStore("archive", "filesystem", "archive_nas")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(t.Context(), secondary))
	require.ErrorIs(t, s.UnregisterBlobStore(t.Context(), secondary.ID), corestore.ErrBlobStoreState)

	hash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	storetest.MustExec(t, s.DB, `INSERT INTO blobs(hash, size, created_at) VALUES($1, 1, $2)`,
		hash, corestore.NowRFC3339(),
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash, store_id, generation, kind, encoding, stored_size, pack_eligible
		) VALUES($1, $2, $3, 'loose', 'raw', 1, 1)`,
		hash,
		secondary.ID, "30000000-0000-4000-8000-000000000001",
	)
	require.ErrorIs(t, s.DetachBlobStore(t.Context(), secondary.ID), corestore.ErrBlobStoreNotEmpty)
}

func checkBlobStoreDetachRequiresCompletedPhysicalCleanup(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(t.Context(), secondary))
	operation, err := s.CreateStorageOperation(
		t.Context(), store.StorageOperationCreate{
			Kind: "place", RequestDigest: storetest.FakeHash("91"),
			RequestJSON: `{}`, PlanJSON: `{}`,
		},
	)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `
		INSERT INTO storage_operation_cleanup(
			operation_id,store_id,loose_hash,loose_encoding,pack_id
		) VALUES($1,$2,$3,$4,'')`,
		operation.ID, secondary.ID, storetest.FakeHash("92"), packstore.LooseEncodingRaw,
	)

	require.ErrorIs(
		t, s.DetachBlobStore(t.Context(), secondary.ID), corestore.ErrBlobStoreNotEmpty,
	)
}

func checkEvacuationCleanupIncludesPackAfterMappingsAreRevoked(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(t.Context(), secondary))
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_packs(
			store_id,pack_id,entry_count,stored_bytes,created_at
		) VALUES($1,$2,1,100,$3)`,
		secondary.ID, "pack-after-mapping-revocation", corestore.NowRFC3339(),
	)
	tx, err := s.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()

	refs, err := store.BlobStoreObjectRefsTx(t.Context(), tx, secondary.ID)
	require.NoError(t, err)
	require.Equal(t, []packstore.ObjectRef{{
		PackID: "pack-after-mapping-revocation",
	}}, refs)
}

func checkBlobStoreInventoryReportsSoleAuthorityAndAffectedDocuments(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	primary, err := s.PrimaryBlobStore(ctx)
	require.NoError(t, err)
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	empty, err := s.PrepareSecondaryBlobStore("empty", "filesystem", "empty")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, empty))

	sharedHash := storetest.FakeHash("31")
	soleHash := storetest.FakeHash("32")
	storetest.MustFile(t, s, s.RootID(), "shared.txt", sharedHash, 7, "text/plain")
	storetest.MustFile(t, s, s.RootID(), "sole.txt", soleHash, 9, "text/plain")
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES($1,$2,$3,'loose','raw',7,1)`,
		sharedHash, secondary.ID, "31000000-0000-4000-8000-000000000001",
	)

	inventory, err := s.BlobStoreInventory(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), inventory[primary.ID].SoleAuthorityObjects)
	assert.Equal(t, int64(1), inventory[primary.ID].AffectedDocuments)
	assert.Zero(t, inventory[secondary.ID].SoleAuthorityObjects)
	assert.Zero(t, inventory[secondary.ID].AffectedDocuments)
	assert.Contains(t, inventory, empty.ID)
	assert.Equal(t, store.BlobStoreStats{}, inventory[empty.ID])

	// Shared content counts once in storage totals but once per live current
	// document in the impact count. Historical and trashed references do not.
	storetest.MustFile(t, s, s.RootID(), "duplicate.txt", soleHash, 9, "text/plain")
	historical := storetest.MustFile(t, s, s.RootID(), "historical.txt", soleHash, 9, "text/plain")
	storetest.MustReplace(t, s, historical.ID, historical.Revision, sharedHash, 7, "text/plain")
	trashed := storetest.MustFile(t, s, s.RootID(), "trashed.txt", soleHash, 9, "text/plain")
	storetest.MustTrash(t, s, trashed.ID, trashed.Revision)

	remoteHash := storetest.FakeHash("33")
	storetest.MustFile(t, s, s.RootID(), "remote.txt", remoteHash, 11, "text/plain")
	storetest.MustExec(t, s.DB, `
		UPDATE blob_locations SET store_id=$1 WHERE blob_hash=$2`, secondary.ID, remoteHash)

	hash, err := packstore.ParseHash(soleHash)
	require.NoError(t, err)
	packID := pack.NewPackID()
	require.NoError(t, store.NewPackCatalog(s).RecordPack(ctx, packstore.PackRecord{
		PackID: packID, EntryCount: 1, StoredBytes: 10,
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}, []packstore.Adoption{{Entry: packstore.IndexEntry{
		Hash: hash, PackID: packID, Offset: pack.MinEntryOffset,
		StoredLen: 4, RawLen: 9,
	}}}))

	inventory, err = s.BlobStoreInventory(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]store.BlobStoreStats{
		primary.ID: {
			AuthoritativeObjects: 2, LogicalBytes: 16, StoredBytes: 11,
			PackCount: 1, DeadPackedBytes: 6, SoleAuthorityObjects: 1, AffectedDocuments: 2,
		},
		secondary.ID: {
			AuthoritativeObjects: 2, LogicalBytes: 18, StoredBytes: 18,
			SoleAuthorityObjects: 1, AffectedDocuments: 1,
		},
		empty.ID: {},
	}, inventory)

	// Revoking a replica makes both current documents using it depend on primary.
	storetest.MustExec(t, s.DB, `DELETE FROM blob_locations WHERE blob_hash=$1 AND store_id=$2`, sharedHash, secondary.ID)
	inventory, err = s.BlobStoreInventory(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(2), inventory[primary.ID].SoleAuthorityObjects)
	assert.Equal(t, int64(4), inventory[primary.ID].AffectedDocuments)
}

func checkBlobStoreUnreadableObjectsAccountsForUnavailableReplicaSet(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	primary, err := s.PrimaryBlobStore(ctx)
	require.NoError(t, err)
	first, err := s.PrepareSecondaryBlobStore("first", "filesystem", "first")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, first))
	second, err := s.PrepareSecondaryBlobStore("second", "filesystem", "second")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, second))
	empty, err := s.PrepareSecondaryBlobStore("empty", "filesystem", "empty")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, empty))

	hash := storetest.FakeHash("41")
	storetest.MustFile(t, s, s.RootID(), "remote.txt", hash, 7, "text/plain")
	for index, storeID := range []string{first.ID, second.ID} {
		storetest.MustExec(t, s.DB, `
			INSERT INTO blob_locations(
				blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
			) VALUES($1,$2,$3,'loose','raw',7,1)`,
			hash, storeID, fmt.Sprintf("41000000-0000-4000-8000-%012d", index+1),
		)
	}
	storetest.MustExec(t, s.DB, `DELETE FROM blob_locations WHERE blob_hash=$1 AND store_id=$2`, hash, primary.ID)

	storetest.MustFile(t, s, s.RootID(), "local.txt", storetest.FakeHash("42"), 11, "text/plain")
	storetest.MustFile(t, s, s.RootID(), "duplicate.txt", storetest.FakeHash("42"), 11, "text/plain")
	storetest.MustFile(t, s, s.RootID(), "shared.txt", storetest.FakeHash("43"), 13, "text/plain")
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations
		SELECT blob_hash, $1, generation, kind, encoding, stored_size, pack_eligible
		FROM blob_locations WHERE blob_hash=$2 AND store_id=$3`,
		first.ID, storetest.FakeHash("43"), primary.ID)
	storetest.MustFile(t, s, s.RootID(), "secondary.txt", storetest.FakeHash("44"), 17, "text/plain")
	storetest.MustExec(t, s.DB, `UPDATE blob_locations SET store_id=$1 WHERE blob_hash=$2`, second.ID, storetest.FakeHash("44"))

	for _, tc := range []struct {
		name   string
		online map[string]bool
		want   map[string]int64
	}{
		{"all-unobserved", nil, map[string]int64{primary.ID: 2, first.ID: 2, second.ID: 2}},
		{"only-primary-online", map[string]bool{primary.ID: true},
			map[string]int64{first.ID: 1, second.ID: 2}},
		{"only-first-online", map[string]bool{first.ID: true},
			map[string]int64{primary.ID: 1, second.ID: 1}},
		{"only-second-online", map[string]bool{second.ID: true},
			map[string]int64{primary.ID: 2, first.ID: 1}},
		{"explicitly-offline", map[string]bool{primary.ID: false, first.ID: false, second.ID: false},
			map[string]int64{primary.ID: 2, first.ID: 2, second.ID: 2}},
		{"unknown-online-store", map[string]bool{"unknown": true},
			map[string]int64{primary.ID: 2, first.ID: 2, second.ID: 2}},
		{"all-online", map[string]bool{
			primary.ID: true, first.ID: true, second.ID: true, empty.ID: true,
		}, map[string]int64{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unreadable, err := s.BlobStoreUnreadableObjects(ctx, tc.online)
			require.NoError(t, err)
			assert.Equal(t, tc.want, unreadable)
		})
	}
}

func checkBlobStoreRegistrationRejectsConflicts(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	first, err := s.PrepareSecondaryBlobStore("archive", "filesystem", "archive_nas")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(t.Context(), first))

	for _, candidate := range []corestore.BlobStore{
		{
			ID: first.ID, Name: "other", Kind: "filesystem", Role: "secondary",
			Lifecycle: "active", Binding: "other", OwnershipEpoch: first.OwnershipEpoch,
			CreatedAt: first.CreatedAt,
		},
		{
			ID:   "30000000-0000-4000-8000-000000000002",
			Name: first.Name, Kind: "filesystem", Role: "secondary",
			Lifecycle: "active", Binding: "other",
			OwnershipEpoch: "30000000-0000-4000-8000-000000000003",
			CreatedAt:      first.CreatedAt,
		},
	} {
		require.ErrorIs(t, s.RegisterBlobStore(t.Context(), candidate), corestore.ErrExists)
	}
}

func checkBlobStoreEvacuationRequiresVerifiedDestinationCoverage(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	primary, err := s.PrimaryBlobStore(ctx)
	require.NoError(t, err)
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	require.ErrorIs(t, s.BeginBlobStoreEvacuation(ctx, primary.ID), corestore.ErrBlobStorePrimary)
	require.NoError(t, s.BeginBlobStoreEvacuation(ctx, secondary.ID))
	operation, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: processingstore.StorageOperationKindEvacuate, RequestDigest: storetest.FakeHash("e9"),
		SourceStoreID: secondary.ID,
		RequestJSON:   `{"version":1}`, PlanJSON: `{"hashes":[]}`, TotalObjects: 1,
	})
	require.NoError(t, err)
	operation, err = s.ClaimStorageOperation(ctx, operation.ID)
	require.NoError(t, err)

	draining, err := s.BlobStoreBySelector(ctx, secondary.ID)
	require.NoError(t, err)
	assert.Equal(t, "draining", draining.Lifecycle)

	hash := storetest.FakeHash("d8")
	storetest.MustExec(t, s.DB, `INSERT INTO blobs(hash,size,created_at) VALUES($1,4,$2)`,
		hash, corestore.NowRFC3339(),
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES($1,$2,$3,'loose','raw',4,1)`,
		hash, secondary.ID, "40000000-0000-4000-8000-000000000001",
	)

	_, err = s.FinalizeBlobStoreEvacuation(
		ctx, operation.ID, secondary.ID, primary.ID,
	)
	require.ErrorIs(t, err, corestore.ErrBlobStoreNotEmpty)

	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES($1,$2,$3,'loose','raw',4,1)`,
		hash, primary.ID, "40000000-0000-4000-8000-000000000002",
	)

	require.NoError(t, s.RequestStorageOperationCancel(ctx, operation.ID))
	_, err = s.FinalizeBlobStoreEvacuation(
		ctx, operation.ID, secondary.ID, primary.ID,
	)
	require.ErrorIs(t, err, store.ErrStorageOperationCancelled)
	remaining, err := s.ResolveBlobLocations(ctx, packstore.Hash(hash))
	require.NoError(t, err)
	require.Len(t, remaining.Candidates, 2)

	storetest.MustExec(t, s.DB, `UPDATE storage_operations SET cancel_requested=0 WHERE operation_id=$1`,
		operation.ID,
	)
	finalized, err := s.FinalizeBlobStoreEvacuation(
		ctx, operation.ID, secondary.ID, primary.ID,
	)
	require.NoError(t, err)
	assert.Equal(t, []packstore.ObjectRef{{
		LooseHash: packstore.Hash(hash), LooseEncoding: packstore.LooseEncodingRaw,
	}}, finalized.Retire)
	assert.False(t, finalized.Detached)
	cleanups, err := s.StorageOperationCleanups(ctx, operation.ID)
	require.NoError(t, err)
	require.Len(t, cleanups, 1)
	err = s.RequestStorageOperationCancel(ctx, operation.ID)
	require.ErrorIs(t, err, corestore.ErrStorageOperationTerminal)

	draining, err = s.BlobStoreBySelector(ctx, secondary.ID)
	require.NoError(t, err)
	assert.Equal(t, "draining", draining.Lifecycle)
	require.NoError(t, s.CompleteStorageOperationCleanup(ctx, operation.ID, cleanups[0]))

	otherOperation, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: "place", RequestDigest: storetest.FakeHash("ec"),
		RequestJSON: `{"version":1}`, PlanJSON: `{"hashes":[]}`,
	})
	require.NoError(t, err)
	otherRef := packstore.ObjectRef{
		LooseHash:     packstore.Hash(storetest.FakeHash("ed")),
		LooseEncoding: packstore.LooseEncodingRaw,
	}
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return store.RecordStorageOperationCleanupTx(
			ctx, tx, otherOperation.ID, secondary.ID, []packstore.ObjectRef{otherRef},
		)
	}))
	finalized, err = s.FinalizeBlobStoreEvacuation(
		ctx, operation.ID, secondary.ID, primary.ID,
	)
	require.NoError(t, err)
	assert.False(t, finalized.Detached)
	otherCleanups, err := s.StorageOperationCleanups(ctx, otherOperation.ID)
	require.NoError(t, err)
	assert.Empty(t, otherCleanups)
	evacuationCleanups, err := s.StorageOperationCleanups(ctx, operation.ID)
	require.NoError(t, err)
	require.Equal(t, []store.StorageOperationCleanup{{
		StoreID: secondary.ID, Ref: otherRef,
	}}, evacuationCleanups)
	require.NoError(t, s.CompleteStorageOperationCleanup(
		ctx, operation.ID, store.StorageOperationCleanup{
			StoreID: secondary.ID, Ref: otherRef,
		},
	))

	finalized, err = s.FinalizeBlobStoreEvacuation(
		ctx, operation.ID, secondary.ID, primary.ID,
	)
	require.NoError(t, err)
	assert.True(t, finalized.Detached)
	detached, err := s.BlobStoreBySelector(ctx, secondary.ID)
	require.NoError(t, err)
	assert.Equal(t, "detached", detached.Lifecycle)
}

func checkBlobStoreEvacuationBeginRejectsActiveDestinationOperation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	primary, err := s.PrimaryBlobStore(ctx)
	require.NoError(t, err)
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	operation, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: "repair", StoreReferences: []store.StorageOperationStoreReference{
			{StoreID: primary.ID, Role: "source"},
			{StoreID: secondary.ID, Role: "destination"},
		},
		RequestDigest: storetest.FakeHash("ee"), RequestJSON: `{}`, PlanJSON: `{}`,
	})
	require.NoError(t, err)

	require.ErrorIs(
		t, s.BeginBlobStoreEvacuation(ctx, secondary.ID), corestore.ErrBlobStoreState,
	)
	active, err := s.BlobStoreBySelector(ctx, secondary.ID)
	require.NoError(t, err)
	assert.Equal(t, corestore.BlobStoreLifecycleActive, active.Lifecycle)

	require.NoError(t, s.FinishStorageOperation(
		ctx, operation.ID, store.StorageOperationCompleted, `{}`, "",
		time.Now().Add(time.Hour),
	))
	require.NoError(t, s.BeginBlobStoreEvacuation(ctx, secondary.ID))
	draining, err := s.BlobStoreBySelector(ctx, secondary.ID)
	require.NoError(t, err)
	assert.Equal(t, corestore.BlobStoreLifecycleDraining, draining.Lifecycle)
}

func checkBlobStoreEvacuationFinalizationRejectsActiveSourceOperation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	primary, err := s.PrimaryBlobStore(ctx)
	require.NoError(t, err)
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	require.NoError(t, s.BeginBlobStoreEvacuation(ctx, secondary.ID))
	evacuation, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: processingstore.StorageOperationKindEvacuate, SourceStoreID: secondary.ID,
		StoreReferences: []store.StorageOperationStoreReference{{
			StoreID: primary.ID, Role: "destination",
		}},
		RequestDigest: storetest.FakeHash("ef"), RequestJSON: `{}`, PlanJSON: `{}`,
	})
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(ctx, evacuation.ID)
	require.NoError(t, err)
	other, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: "repair", StoreReferences: []store.StorageOperationStoreReference{
			{StoreID: secondary.ID, Role: "source"},
			{StoreID: primary.ID, Role: "destination"},
		},
		RequestDigest: storetest.FakeHash("f0"), RequestJSON: `{}`, PlanJSON: `{}`,
	})
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(ctx, other.ID)
	require.NoError(t, err)

	_, err = s.FinalizeBlobStoreEvacuation(
		ctx, evacuation.ID, secondary.ID, primary.ID,
	)
	require.ErrorIs(t, err, corestore.ErrBlobStoreState)
	draining, err := s.BlobStoreBySelector(ctx, secondary.ID)
	require.NoError(t, err)
	assert.Equal(t, corestore.BlobStoreLifecycleDraining, draining.Lifecycle)

	require.NoError(t, s.FinishStorageOperation(
		ctx, other.ID, store.StorageOperationCompleted, `{}`, "",
		time.Now().Add(time.Hour),
	))
	finalized, err := s.FinalizeBlobStoreEvacuation(
		ctx, evacuation.ID, secondary.ID, primary.ID,
	)
	require.NoError(t, err)
	assert.True(t, finalized.Detached)
}

func checkEmptyBlobStoreEvacuationFinalizationRejectsCancellation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	primary, err := s.PrimaryBlobStore(ctx)
	require.NoError(t, err)
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	require.NoError(t, s.BeginBlobStoreEvacuation(ctx, secondary.ID))
	operation, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: processingstore.StorageOperationKindEvacuate, RequestDigest: storetest.FakeHash("ea"),
		SourceStoreID: secondary.ID,
		RequestJSON:   `{"version":1}`, PlanJSON: `{"hashes":[]}`,
	})
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(ctx, operation.ID)
	require.NoError(t, err)

	finalized, err := s.FinalizeBlobStoreEvacuation(
		ctx, operation.ID, secondary.ID, primary.ID,
	)
	require.NoError(t, err)
	assert.True(t, finalized.Detached)
	err = s.RequestStorageOperationCancel(ctx, operation.ID)
	require.ErrorIs(t, err, corestore.ErrStorageOperationTerminal)
}

func checkDetachedBlobStoreEvacuationFinalizationRejectsCancellation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	primary, err := s.PrimaryBlobStore(ctx)
	require.NoError(t, err)
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	operation, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: processingstore.StorageOperationKindEvacuate, RequestDigest: storetest.FakeHash("eb"),
		SourceStoreID: secondary.ID,
		RequestJSON:   `{"version":1}`, PlanJSON: `{"hashes":[]}`,
	})
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(ctx, operation.ID)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE blob_stores SET lifecycle=$1 WHERE store_id=$2`,
		store.BlobStoreLifecycleDetached, secondary.ID,
	)

	finalized, err := s.FinalizeBlobStoreEvacuation(
		ctx, operation.ID, secondary.ID, primary.ID,
	)
	require.NoError(t, err)
	assert.True(t, finalized.Detached)
	err = s.RequestStorageOperationCancel(ctx, operation.ID)
	require.ErrorIs(t, err, corestore.ErrStorageOperationTerminal)
}
