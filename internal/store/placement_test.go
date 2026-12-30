package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
)

func checkPlacementPlanUsesRetainedSubtreeAndCompleteReferenceClosure(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	archive := storetest.MustDir(t, s, s.RootID(), "archive")
	firstHash := storetest.FakeHash("a1")
	secondHash := storetest.FakeHash("b2")
	file := storetest.MustFile(t, s, archive.ID, "report.txt", firstHash, 5, "text/plain")
	storetest.MustReplace(t, s, file.ID, file.Revision, secondHash, 6, "text/plain")
	trashed := storetest.MustFile(t, s, archive.ID, "retained.txt", storetest.FakeHash("c3"), 8, "text/plain")
	storetest.MustTrash(t, s, trashed.ID, trashed.Revision)
	storetest.MustFile(t, s, s.RootID(), "shared.txt", firstHash, 5, "text/plain")
	storetest.MustFile(t, s, archive.ID, "duplicate.txt", firstHash, 5, "text/plain")
	destination, err := s.PrepareSecondaryBlobStore("archive-store", "filesystem", "archive")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, destination))

	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: archive.ID, SourceStoreID: s.PrimaryStoreID,
		DestinationStoreID: destination.ID, RetireSource: true,
	})
	require.NoError(t, err)
	require.Len(t, plan.Hashes, 3)
	assert.Equal(t, int64(4), plan.SelectedVersions)
	assert.Equal(t, int64(24), plan.LogicalBytes)
	byHash := placementHashesByID(plan.Hashes)
	assert.Equal(t, int64(2), byHash[firstHash].SelectedReferences)
	assert.Equal(t, int64(3), byHash[firstHash].TotalReferences)
	assert.True(t, byHash[firstHash].SharedReference)
	assert.False(t, byHash[firstHash].RetireSource)
	assert.True(t, byHash[secondHash].RetireSource)
	assert.True(t, byHash[storetest.FakeHash("c3")].RetireSource)
}

func checkPlacementCommitCannotExpandRetirementBeyondPreview(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	archive := storetest.MustDir(t, s, s.RootID(), "archive")
	hash := storetest.FakeHash("a2")
	storetest.MustFile(t, s, archive.ID, "selected.txt", hash, 5, "text/plain")
	outside := storetest.MustFile(t, s, s.RootID(), "outside.txt", hash, 5, "text/plain")
	destination, err := s.PrepareSecondaryBlobStore("archive-store", "filesystem", "archive")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, destination))
	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: archive.ID, SourceStoreID: s.PrimaryStoreID,
		DestinationStoreID: destination.ID, RetireSource: true,
	})
	require.NoError(t, err)
	require.Len(t, plan.Hashes, 1)
	assert.False(t, plan.Hashes[0].RetireSource)
	storetest.MustTrash(t, s, outside.ID, outside.Revision)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	operation, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: processingstore.StorageOperationKindPlace, StoreReferences: []store.StorageOperationStoreReference{
			{StoreID: s.PrimaryStoreID, Role: store.StorageOperationRoleSource},
			{StoreID: destination.ID, Role: store.StorageOperationRoleDestination},
		},
		RequestDigest: plan.Digest, RequestJSON: `{}`, PlanJSON: `{}`,
		TotalObjects: 1,
	})
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(ctx, operation.ID)
	require.NoError(t, err)
	receipt := packstore.ReadLocation{
		StoreID:    packstore.StoreID(destination.ID),
		Generation: "40000000-0000-4000-8000-000000000011",
		Loose: &packstore.LooseLocation{
			Encoding: packstore.LooseEncodingRaw, LogicalSize: 5, StoredSize: 5,
		},
	}
	committed, err := s.CommitPlacement(
		ctx, operation.ID, plan.Request, plan.Hashes[0], receipt,
	)
	require.NoError(t, err)
	assert.False(t, committed.SourceRevoked)
	resolution, err := s.ResolveBlobLocations(ctx, packstore.Hash(hash))
	require.NoError(t, err)
	require.Len(t, resolution.Candidates, 2)
}

func checkPlacementCommitRejectsPlannedDestinationDrift(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	hash := storetest.FakeHash("a3")
	file := storetest.MustFile(t, s, s.RootID(), "document.txt", hash, 7, "text/plain")
	destination, err := s.PrepareSecondaryBlobStore("archive-store", "filesystem", "archive")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, destination))
	const firstGeneration = "40000000-0000-4000-8000-000000000012"
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES($1,$2,$3,'loose','raw',7,1)`,
		hash, destination.ID, firstGeneration,
	)
	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: file.ID, SourceStoreID: s.PrimaryStoreID,
		DestinationStoreID: destination.ID,
	})
	require.NoError(t, err)
	require.NotNil(t, plan.Hashes[0].Destination)
	const secondGeneration = "40000000-0000-4000-8000-000000000013"
	storetest.MustExec(t, s.DB, `
		UPDATE blob_locations SET generation=$1
		WHERE blob_hash=$2 AND store_id=$3`,
		secondGeneration, hash, destination.ID,
	)
	operation, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: processingstore.StorageOperationKindPlace, StoreReferences: []store.StorageOperationStoreReference{
			{StoreID: s.PrimaryStoreID, Role: store.StorageOperationRoleSource},
			{StoreID: destination.ID, Role: store.StorageOperationRoleDestination},
		},
		RequestDigest: plan.Digest, RequestJSON: `{}`, PlanJSON: `{}`,
		TotalObjects: 1,
	})
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(ctx, operation.ID)
	require.NoError(t, err)
	actual := *plan.Hashes[0].Destination
	actual.Generation = secondGeneration
	_, err = s.CommitPlacement(ctx, operation.ID, plan.Request, plan.Hashes[0], actual)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}

func checkPlacementPlanPinsAuditedContentToPrimaryByDefault(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	archive := storetest.MustDir(t, s, s.RootID(), "archive")
	hash := storetest.FakeHash("a4")
	storetest.MustFile(t, s, archive.ID, "record.txt", hash, 7, "text/plain")
	auditPlan, err := s.PreviewInitialAudit(ctx, archive.ID, "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(ctx, auditPlan)
	require.NoError(t, err)
	destination, err := s.PrepareSecondaryBlobStore("cold", "filesystem", "cold")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, destination))

	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: archive.ID, SourceStoreID: s.PrimaryStoreID,
		DestinationStoreID: destination.ID, RetireSource: true,
	})
	require.NoError(t, err)
	require.Len(t, plan.Hashes, 1)
	assert.True(t, plan.Hashes[0].AuditPinned)
	assert.False(t, plan.Hashes[0].RetireSource)
	assert.Equal(t, int64(7), plan.AuditPinnedBytes)

	remoteOnly, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: archive.ID, SourceStoreID: s.PrimaryStoreID,
		DestinationStoreID: destination.ID, RetireSource: true,
		AllowAuditedRemoteOnly: true,
	})
	require.NoError(t, err)
	assert.True(t, remoteOnly.Hashes[0].RetireSource)
}

func checkPlacementPlanRejectsContentMissingFromBothRequestedStores(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	file := storetest.MustFile(t, s, s.RootID(), "elsewhere.txt", storetest.FakeHash("ac"), 9, "text/plain")
	first, err := s.PrepareSecondaryBlobStore("first", "filesystem", "first")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, first))
	second, err := s.PrepareSecondaryBlobStore("second", "filesystem", "second")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, second))

	_, err = s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: file.ID, SourceStoreID: first.ID,
		DestinationStoreID: second.ID,
	})
	require.ErrorIs(t, err, packstore.ErrPhysicalAuthorityMissing)
}

func checkEvacuationPlansOnlyAuthorityHeldBySource(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	firstHash := storetest.FakeHash("d4")
	secondHash := storetest.FakeHash("e5")
	storetest.MustFile(t, s, s.RootID(), "first.txt", firstHash, 4, "text/plain")
	storetest.MustFile(t, s, s.RootID(), "second.txt", secondHash, 5, "text/plain")
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES($1,$2,$3,'loose','raw',4,1)`,
		firstHash, secondary.ID, "40000000-0000-4000-8000-000000000004",
	)

	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: s.RootID(), SourceStoreID: secondary.ID,
		DestinationStoreID: s.PrimaryStoreID, RetireSource: true,
		Evacuate: true,
	})
	require.NoError(t, err)
	require.Len(t, plan.Hashes, 1)
	assert.Equal(t, firstHash, plan.Hashes[0].Hash)
}

func checkEvacuationPlansRetainedBlobsWithoutVersionReferences(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	hash := storetest.FakeHash("ab")
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	storetest.MustExec(t, s.DB, `INSERT INTO blobs(hash,size,created_at) VALUES($1,12,$2)`,
		hash, corestore.NowRFC3339(),
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES($1,$2,$3,'loose','raw',12,1)`,
		hash, secondary.ID,
		"40000000-0000-4000-8000-000000000012",
	)

	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: s.RootID(), SourceStoreID: secondary.ID,
		DestinationStoreID: s.PrimaryStoreID, RetireSource: true,
		Evacuate: true,
	})
	require.NoError(t, err)
	require.Len(t, plan.Hashes, 1)
	assert.Equal(t, hash, plan.Hashes[0].Hash)
	assert.Zero(t, plan.Hashes[0].SelectedReferences)
	assert.Zero(t, plan.Hashes[0].TotalReferences)
	assert.True(t, plan.Hashes[0].RetireSource)
}

func checkS3PackedPlacementReportsContainerScratchAndEgress(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	hash := storetest.FakeHash("f6")
	storetest.MustFile(t, s, s.RootID(), "packed.txt", hash, 7, "text/plain")
	secondary, err := s.PrepareSecondaryBlobStore("cold", "s3", "cold")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	packID := pack.NewPackID()
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_packs(store_id,pack_id,entry_count,stored_bytes,created_at)
		VALUES($1,$2,1,4096,$3)`,
		secondary.ID, packID, corestore.NowRFC3339(),
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_pack_entries(
			blob_hash,store_id,pack_id,pack_offset,stored_len,raw_len,flags,crc32c
		) VALUES($1,$2,$3,$4,7,7,0,0)`,
		hash, secondary.ID, packID, pack.MinEntryOffset,
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,stored_size,pack_eligible
		) VALUES($1,$2,$3,'packed',7,1)`,
		hash, secondary.ID, "40000000-0000-4000-8000-000000000005",
	)
	storetest.MustExec(t, s.DB, `DELETE FROM blob_locations WHERE blob_hash=$1 AND store_id=$2`,
		hash, s.PrimaryStoreID,
	)
	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: s.RootID(), SourceStoreID: secondary.ID,
		DestinationStoreID: s.PrimaryStoreID, RetireSource: true,
		Evacuate: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(7), plan.TransferBytes)
	assert.Equal(t, int64(7), plan.ReadBackBytes)
	assert.Equal(t, int64(4096), plan.RemoteEgressBytes)
	assert.Equal(t, int64(4096), plan.ScratchBytes)
}

func checkPlacementExistingLocalDestinationReportsVerificationRead(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	hash := storetest.FakeHash("f7")
	storetest.MustFile(t, s, s.RootID(), "present.txt", hash, 11, "text/plain")
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", corestore.BlobStoreKindFilesystem, "archive",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES($1,$2,$3,'loose','raw',11,1)`,
		hash, secondary.ID, "40000000-0000-4000-8000-000000000006",
	)

	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: s.RootID(), SourceStoreID: secondary.ID,
		DestinationStoreID: s.PrimaryStoreID,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(11), plan.AlreadyPresentBytes)
	assert.Equal(t, int64(11), plan.ReadBackBytes)
	assert.Zero(t, plan.TransferBytes)
	assert.Zero(t, plan.RemoteEgressBytes)
}

func checkPlacementExistingS3PackReportsVerificationEgressAndScratch(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	hash := storetest.FakeHash("f8")
	storetest.MustFile(t, s, s.RootID(), "remote.txt", hash, 13, "text/plain")
	secondary, err := s.PrepareSecondaryBlobStore("cold", store.BlobStoreKindS3, "cold")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	packID := pack.NewPackID()
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_packs(store_id,pack_id,entry_count,stored_bytes,created_at)
		VALUES($1,$2,1,8192,$3)`,
		secondary.ID, packID, corestore.NowRFC3339(),
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_pack_entries(
			blob_hash,store_id,pack_id,pack_offset,stored_len,raw_len,flags,crc32c
		) VALUES($1,$2,$3,$4,13,13,0,0)`,
		hash, secondary.ID, packID, pack.MinEntryOffset,
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,stored_size,pack_eligible
		) VALUES($1,$2,$3,'packed',13,1)`,
		hash, secondary.ID, "40000000-0000-4000-8000-000000000007",
	)

	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: s.RootID(), SourceStoreID: s.PrimaryStoreID,
		DestinationStoreID: secondary.ID,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(13), plan.AlreadyPresentBytes)
	assert.Equal(t, int64(13), plan.ReadBackBytes)
	assert.Zero(t, plan.TransferBytes)
	assert.Equal(t, int64(8192), plan.RemoteEgressBytes)
	assert.Equal(t, int64(8192), plan.ScratchBytes)
}

func checkPlacementExistingS3LooseReportsPhysicalVerificationEgress(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	hash := storetest.FakeHash("f9")
	storetest.MustFile(t, s, s.RootID(), "compressed.txt", hash, 100, "text/plain")
	secondary, err := s.PrepareSecondaryBlobStore("cold", store.BlobStoreKindS3, "cold")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES($1,$2,$3,'loose','zstd',25,1)`,
		hash, secondary.ID, "40000000-0000-4000-8000-000000000008",
	)

	plan, err := s.PlanPlacement(ctx, store.PlacementRequest{
		TargetNodeID: s.RootID(), SourceStoreID: s.PrimaryStoreID,
		DestinationStoreID: secondary.ID,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(100), plan.AlreadyPresentBytes)
	assert.Equal(t, int64(100), plan.ReadBackBytes)
	assert.Equal(t, int64(25), plan.RemoteEgressBytes)
}

func placementHashesByID(items []store.PlacementHash) map[string]store.PlacementHash {
	result := make(map[string]store.PlacementHash, len(items))
	for _, item := range items {
		result[item.Hash] = item
	}
	return result
}
