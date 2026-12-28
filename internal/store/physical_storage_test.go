package store_test

import (
	"database/sql"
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

func TestLooseBacklogUsesIndexedPhysicalState(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	created := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC).Format(corestore.TimestampLayout)
	err := s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		for _, item := range []struct {
			hash     string
			size     int64
			physical corestore.BlobPhysical
		}{
			{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 10,
				corestore.BlobPhysical{Encoding: "raw", StoredBytes: 10, PackEligible: true}},
			{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 20,
				corestore.BlobPhysical{Encoding: "zstd", StoredBytes: 9, PackEligible: true}},
			{"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", 67108865,
				corestore.BlobPhysical{Encoding: "zstd", StoredBytes: 1024, PackEligible: false}},
			{"dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", 40,
				corestore.BlobPhysical{Encoding: "raw", StoredBytes: 40, PackEligible: true}},
		} {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO blobs(hash,size,created_at) VALUES(?,?,?)`,
				item.hash, item.size, created); err != nil {
				return err
			}
			if err := corestore.WriteLooseLocationTx(
				t.Context(), tx, s.PrimaryStoreID, item.hash, item.physical,
			); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
	packedHash, err := packstore.ParseHash(
		"dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	)
	require.NoError(t, err)
	require.NoError(t, store.NewPackCatalog(s).RecordPack(t.Context(), packstore.PackRecord{
		PackID: "01k00000000000000000000000", EntryCount: 1, StoredBytes: 19,
		CreatedAt: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC),
	}, []packstore.Adoption{{Entry: packstore.IndexEntry{
		Hash: packedHash, PackID: "01k00000000000000000000000",
		Offset: pack.MinEntryOffset, StoredLen: 19, RawLen: 40,
	}}}))

	backlog, err := s.LooseBacklog(t.Context())
	require.NoError(t, err)
	assert.Equal(t, corestore.LooseBacklog{
		EligibleObjects:     2,
		EligibleBytes:       30,
		EligibleStoredBytes: 19,
		RawObjects:          1,
		CompressedObjects:   1,
	}, backlog)

	candidates, err := store.NewPackCatalog(s).ListUnpacked(t.Context())
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	assert.Equal(t, packstore.Candidate{
		Hash:           "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		OriginalHashes: []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		Paths:          []string{"aa/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		Size:           10,
	}, candidates[0])
	assert.Equal(t, packstore.Candidate{
		Hash:           "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		OriginalHashes: []string{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		Paths:          []string{"bb/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.zst"},
		Size:           20,
	}, candidates[1])
}

// HeldPhysical receipts let an import record bytes the catalog already holds.
func TestHeldPhysicalReceiptsMatchAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	const (
		raw      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		zstd     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		packed   = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		orphaned = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
		missing  = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	)
	created := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC).Format(corestore.TimestampLayout)
	sizes := map[string]int64{raw: 10, zstd: 20, packed: 40, orphaned: 50}
	err := s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		for hash, size := range sizes {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO blobs(hash,size,created_at) VALUES(?,?,?)`,
				hash, size, created); err != nil {
				return err
			}
		}
		for hash, physical := range map[string]corestore.BlobPhysical{
			raw:    {Encoding: "raw", StoredBytes: 10, PackEligible: true},
			zstd:   {Encoding: "zstd", StoredBytes: 9, PackEligible: true},
			packed: {Encoding: "raw", StoredBytes: 40, PackEligible: true},
		} {
			if err := corestore.WriteLooseLocationTx(t.Context(), tx, s.PrimaryStoreID, hash, physical); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
	packedHash, err := packstore.ParseHash(packed)
	require.NoError(t, err)
	require.NoError(t, store.NewPackCatalog(s).RecordPack(t.Context(), packstore.PackRecord{
		PackID: "01k00000000000000000000000", EntryCount: 1, StoredBytes: 19,
		CreatedAt: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC),
	}, []packstore.Adoption{{Entry: packstore.IndexEntry{
		Hash: packedHash, PackID: "01k00000000000000000000000",
		Offset: pack.MinEntryOffset, StoredLen: 19, RawLen: 40,
	}}}))

	for hash, want := range map[string]corestore.BlobPhysical{
		raw:    {Encoding: "raw", StoredBytes: 10, PackEligible: true},
		zstd:   {Encoding: "zstd", StoredBytes: 9, PackEligible: true},
		packed: {Encoding: "raw", StoredBytes: 40, PackEligible: true},
	} {
		held, err := s.HeldPhysical(t.Context(), hash)
		require.NoError(t, err)
		assert.Equal(t, want, held)
	}
	_, err = s.HeldPhysical(t.Context(), orphaned)
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
	_, err = s.HeldPhysical(t.Context(), missing)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
