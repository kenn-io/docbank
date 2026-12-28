package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
)

func TestFreshBlobCatalogHasOneFixedPrimary(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	primary, err := s.PrimaryBlobStore(t.Context())
	require.NoError(t, err)
	assert.Equal(t, s.PrimaryBlobStoreID(), primary.ID)
	assert.Equal(t, corestore.BlobStore{
		ID: primary.ID, Name: corestore.PrimaryBlobStoreName, Kind: corestore.BlobStoreKindFilesystem,
		Role: corestore.BlobStoreRolePrimary, Lifecycle: corestore.BlobStoreLifecycleActive,
		Binding: corestore.PrimaryBlobStoreBinding, OwnershipEpoch: primary.OwnershipEpoch,
		CreatedAt: primary.CreatedAt,
	}, primary)

	blobColumns, err := store.QueryTableColumns(t.Context(), s.DB, "blobs")
	require.NoError(t, err)
	assert.Equal(t, []string{"created_at", "hash", "size"}, blobColumns)

	_, err = s.DB.ExecContext(t.Context(), `
		INSERT INTO blob_stores(
			store_id, name, kind, role, lifecycle, binding, ownership_epoch, created_at
		) VALUES(?, 'other-primary', 'filesystem', 'primary', 'active', 'other',
		         ?, ?)`,
		"40000000-0000-4000-8000-000000000001",
		"40000000-0000-4000-8000-000000000002", corestore.NowRFC3339(),
	)
	require.Error(t, err)
}

func TestResolveBlobLocationsUsesStoreScopedAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	hash, err := packstore.ParseHash(
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	)
	require.NoError(t, err)
	storetest.MustFile(t, s, s.RootID(), "report.txt", hash.String(), 20, "text/plain",
		corestore.BlobPhysical{Encoding: corestore.LooseEncodingZstd, StoredBytes: 9, PackEligible: true},
	)

	resolution, err := s.ResolveBlobLocations(t.Context(), hash)
	require.NoError(t, err)
	require.True(t, resolution.Member)
	require.Len(t, resolution.Candidates, 1)
	assert.Equal(t, packstore.StoreID(s.PrimaryStoreID), resolution.Candidates[0].StoreID)
	require.NotNil(t, resolution.Candidates[0].Loose)
	assert.Equal(t, packstore.LooseEncodingZstd, resolution.Candidates[0].Loose.Encoding)

	packID := pack.NewPackID()
	require.NoError(t, store.NewPackCatalog(s).RecordPack(
		t.Context(),
		packstore.PackRecord{
			PackID: packID, EntryCount: 1, StoredBytes: 32,
			CreatedAt: time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
		},
		[]packstore.Adoption{{Entry: packstore.IndexEntry{
			Hash: hash, PackID: packID, Offset: pack.MinEntryOffset,
			StoredLen: 9, RawLen: 20,
		}}},
	))
	resolution, err = s.ResolveBlobLocations(t.Context(), hash)
	require.NoError(t, err)
	require.Len(t, resolution.Candidates, 1)
	assert.Nil(t, resolution.Candidates[0].Loose)
	require.NotNil(t, resolution.Candidates[0].Pack)
	assert.Equal(t, packID, resolution.Candidates[0].Pack.PackID)
}
