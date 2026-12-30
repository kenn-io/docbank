package store_test

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// BenchmarkBlobStoreInventory measures the inventory used by info and storage
// status. The second store holds replicas of half the objects; further stores
// are empty. Catalog creation and replica placement are outside the timer.
func BenchmarkBlobStoreInventory(b *testing.B) {
	for _, files := range []int{100, 10000} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			for i := range files {
				name := fmt.Sprintf("file-%06d.bin", i)
				hash := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
				storetest.MustFile(b, s, s.RootID(), name, hash, 128,
					"application/octet-stream")
			}
			registered := 1
			for _, stores := range []int{1, 2, 20} {
				for registered < stores {
					name := fmt.Sprintf("archive-%d", registered)
					secondary, err := s.PrepareSecondaryBlobStore(name, "filesystem", name)
					require.NoError(b, err)
					require.NoError(b, s.RegisterBlobStore(b.Context(), secondary))
					if registered == 1 {
						storetest.MustExec(b, s.DB, `
						INSERT INTO blob_locations
						SELECT blob_hash, ?, generation, kind, encoding, stored_size, pack_eligible
						FROM blob_locations WHERE store_id=? LIMIT ?`,
							secondary.ID, s.PrimaryStoreID, files/2)
					}
					registered++
				}
				b.Run(fmt.Sprintf("stores=%d", stores), func(b *testing.B) {
					affected := int64(files)
					if stores > 1 {
						affected /= 2
					}
					b.ReportAllocs()
					for b.Loop() {
						inventory, err := s.BlobStoreInventory(b.Context())
						require.NoError(b, err)
						require.Equal(b, store.BlobStoreStats{
							AuthoritativeObjects: int64(files), LogicalBytes: int64(files * 128),
							StoredBytes: int64(files * 128), SoleAuthorityObjects: affected,
							AffectedDocuments: affected,
						}, inventory[s.PrimaryStoreID])
					}
				})
			}
		})
	}
}

// BenchmarkBlobStoreUnreadableObjects measures health reporting as the number
// of retained objects grows. Half the primary objects also have a replica.
func BenchmarkBlobStoreUnreadableObjects(b *testing.B) {
	for _, objects := range []int{100, 10000, 100000} {
		b.Run(fmt.Sprintf("objects=%d", objects), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			secondary, err := s.PrepareSecondaryBlobStore("archive", "filesystem", "archive")
			require.NoError(b, err)
			require.NoError(b, s.RegisterBlobStore(b.Context(), secondary))
			require.NoError(b, s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
				for i := range objects {
					if err := s.EnsureBlobTx(b.Context(), tx, fmt.Sprintf("%064x", i+1), 128); err != nil {
						return err
					}
				}
				_, err := tx.ExecContext(b.Context(), `
					INSERT INTO blob_locations
					SELECT blob_hash, ?, generation, kind, encoding, stored_size, pack_eligible
					FROM blob_locations WHERE store_id=? LIMIT ?`,
					secondary.ID, s.PrimaryStoreID, objects/2)
				return err
			}))
			for _, tc := range []struct {
				name   string
				online map[string]bool
				want   map[string]int64
			}{
				{"all-online", map[string]bool{s.PrimaryStoreID: true, secondary.ID: true},
					map[string]int64{}},
				{"secondary-offline", map[string]bool{s.PrimaryStoreID: true},
					map[string]int64{}},
				{"primary-offline", map[string]bool{secondary.ID: true},
					map[string]int64{s.PrimaryStoreID: int64(objects / 2)}},
				{"all-offline", nil,
					map[string]int64{s.PrimaryStoreID: int64(objects), secondary.ID: int64(objects / 2)}},
			} {
				b.Run(tc.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						unreadable, err := s.BlobStoreUnreadableObjects(b.Context(), tc.online)
						require.NoError(b, err)
						require.Equal(b, tc.want, unreadable)
					}
				})
			}
		})
	}
}
