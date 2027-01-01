package docbank

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"

	internalblob "go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/maintenance"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func TestGarbageCollectBudgetResumesEveryCandidateExactlyOnce(t *testing.T) {
	t.Parallel()
	for _, test := range maintenanceDrivers() {
		t.Run(test.name, func(t *testing.T) {
			vault := newMaintenanceVault(t, test.driver)
			created := putMaintenanceFiles(t, vault, 7)
			trashMaintenanceFiles(t, vault, created)

			var removed int
			var cursor string
			for {
				report, err := vault.GarbageCollect(t.Context(), GCOptions{Budget: WorkBudget{
					MaxObjects: 3, Cursor: cursor,
				}})
				require.NoError(t, err)
				require.LessOrEqual(t, report.CandidateBlobs, 3)
				assert.Equal(t, report.CandidateBlobs, report.RemovedBlobs)
				removed += report.RemovedBlobs
				if !report.More {
					assert.Empty(t, report.NextCursor)
					break
				}
				require.NotEmpty(t, report.NextCursor)
				cursor = report.NextCursor
			}
			assert.Equal(t, len(created), removed)
			for _, item := range created {
				recorded, err := vault.metadata.HasBlob(t.Context(), item.Node.BlobHash)
				require.NoError(t, err)
				assert.False(t, recorded)
			}
		})
	}
}

func TestGarbageCollectRemovesZeroByteLooseBlob(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	created, err := vault.Put(t.Context(), "/empty", strings.NewReader(""), PutOptions{})
	require.NoError(t, err)
	trashMaintenanceFiles(t, vault, []PutReceipt{created})
	blobPath := filepath.Join(vault.root.Name(), "blobs", created.Node.BlobHash[:2], created.Node.BlobHash)
	require.FileExists(t, blobPath)

	report, err := vault.GarbageCollect(t.Context(), GCOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.ReclaimedFiles)
	assert.NoFileExists(t, blobPath)
}

func TestGarbageCollectMissingLooseFileDoesNotCountPhysicalReclamation(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	created, err := vault.Put(t.Context(), "/missing", strings.NewReader("missing"), PutOptions{})
	require.NoError(t, err)
	trashMaintenanceFiles(t, vault, []PutReceipt{created})
	blobPath := filepath.Join(vault.root.Name(), "blobs", created.Node.BlobHash[:2], created.Node.BlobHash)
	require.NoError(t, os.Remove(blobPath))

	report, err := vault.GarbageCollect(t.Context(), GCOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.CandidateBlobs)
	assert.Equal(t, 1, report.RemovedBlobs)
	assert.Zero(t, report.ReclaimedFiles,
		"only a file actually unlinked by this call is physically reclaimed")
}

func TestGarbageCollectKeepsLooseBytesWhenLogicalDeletionFails(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	created, err := vault.Put(t.Context(), "/blocked", strings.NewReader("blocked"), PutOptions{})
	require.NoError(t, err)
	trashMaintenanceFiles(t, vault, []PutReceipt{created})
	blobPath := filepath.Join(
		vault.root.Name(), "blobs", created.Node.BlobHash[:2], created.Node.BlobHash,
	)
	require.FileExists(t, blobPath)
	db, err := vault.metadata.SQLiteDriver().Open(
		filepath.Join(vault.root.Name(), "docbank.db"),
		docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate},
	)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		CREATE TRIGGER block_blob_delete
		BEFORE DELETE ON blobs BEGIN
			SELECT RAISE(ABORT, 'synthetic logical delete failure');
		END`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = vault.GarbageCollect(t.Context(), GCOptions{})
	require.ErrorContains(t, err, "synthetic logical delete failure")
	assert.FileExists(t, blobPath)
	recorded, recordErr := vault.metadata.HasBlob(t.Context(), created.Node.BlobHash)
	require.NoError(t, recordErr)
	assert.True(t, recorded)
}

func TestGarbageCollectRetriesDurablyRecordedLooseRetirement(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	created, err := vault.Put(
		t.Context(), "/retry.txt", strings.NewReader("durable gc retry"), PutOptions{},
	)
	require.NoError(t, err)
	trashMaintenanceFiles(t, vault, []PutReceipt{created})

	loosePath := filepath.Join(
		vault.root.Name(), "blobs", created.Node.BlobHash[:2], created.Node.BlobHash,
	)
	require.NoError(t, os.Remove(loosePath))
	require.NoError(t, os.Mkdir(loosePath, 0o700))
	blocker := filepath.Join(loosePath, "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))

	_, err = vault.GarbageCollect(t.Context(), GCOptions{})
	require.Error(t, err)
	recorded, err := vault.metadata.HasBlob(t.Context(), created.Node.BlobHash)
	require.NoError(t, err)
	assert.False(t, recorded, "logical reclamation commits with durable retry authority")
	pending, err := vault.metadata.PendingGCLooseRetirements(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, created.Node.BlobHash, pending[0].Hash.String())

	require.NoError(t, os.Remove(blocker))
	require.NoError(t, os.Remove(loosePath))
	_, err = vault.GarbageCollect(t.Context(), GCOptions{})
	require.NoError(t, err)
	pending, err = vault.metadata.PendingGCLooseRetirements(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func TestGarbageCollectAdvancesAcrossLiveOnlyScanWindow(t *testing.T) {
	t.Parallel()
	for _, test := range maintenanceDrivers() {
		t.Run(test.name, func(t *testing.T) {
			vault := newMaintenanceVault(t, test.driver)
			target := putMaintenanceFilesAt(t, vault, 7100, 1)
			trashMaintenanceFiles(t, vault, target)
			for i := range 8 {
				_, err := vault.metadata.CreateFile(t.Context(), vault.metadata.RootID(),
					fmt.Sprintf("live-window-%03d", i), fmt.Sprintf("0-live-window-%03d", i),
					1, "application/octet-stream")
				require.NoError(t, err)
			}

			first, err := vault.GarbageCollect(t.Context(), GCOptions{Budget: WorkBudget{
				MaxObjects: 4,
			}})
			require.NoError(t, err)
			assert.Zero(t, first.CandidateBlobs)
			require.True(t, first.More)
			require.NotEmpty(t, first.NextCursor,
				"a live-only raw window still makes resumable scan progress")

			cursor := first.NextCursor
			var candidates, removed int
			for range 3 {
				page, pageErr := vault.GarbageCollect(t.Context(), GCOptions{Budget: WorkBudget{
					MaxObjects: 4, Cursor: cursor,
				}})
				require.NoError(t, pageErr)
				candidates += page.CandidateBlobs
				removed += page.RemovedBlobs
				if !page.More {
					break
				}
				require.NotEmpty(t, page.NextCursor)
				cursor = page.NextCursor
			}
			assert.Equal(t, 1, candidates)
			assert.Equal(t, 1, removed)
		})
	}
}

func TestGarbageCollectDryRunPreservesRowsAndLooseFiles(t *testing.T) {
	t.Parallel()
	for _, test := range maintenanceDrivers() {
		t.Run(test.name, func(t *testing.T) {
			vault := newMaintenanceVault(t, test.driver)
			created := putMaintenanceFiles(t, vault, 2)
			trashMaintenanceFiles(t, vault, created)

			report, err := vault.GarbageCollect(t.Context(), GCOptions{
				Budget: WorkBudget{MaxObjects: 1}, DryRun: true,
			})
			require.NoError(t, err)
			assert.Equal(t, 1, report.CandidateBlobs)
			assert.Zero(t, report.RemovedBlobs)
			assert.Zero(t, report.ReclaimedFiles)
			assert.True(t, report.More)
			for _, item := range created {
				recorded, recordErr := vault.metadata.HasBlob(t.Context(), item.Node.BlobHash)
				require.NoError(t, recordErr)
				assert.True(t, recorded)
				assert.FileExists(t, filepath.Join(vault.root.Name(), "blobs",
					item.Node.BlobHash[:2], item.Node.BlobHash))
			}
		})
	}
}

func TestGarbageCollectRetiresSecondaryLooseAuthority(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	secondaryRoot := t.TempDir()
	require.NoError(t, internalblob.EnsureFilesystemNamespace(secondaryRoot))
	metadata, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
	require.NoError(t, err)
	secondary, err := metadata.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive",
	)
	require.NoError(t, err)
	backend, err := internalblob.NewFilesystemBackend(secondaryRoot, nil)
	require.NoError(t, err)
	require.NoError(t, backend.ReplaceOwnership(ctx, packstore.Ownership{
		Format: packstore.OwnershipFormatV1,
		Vault:  metadata.VaultID(), Store: packstore.StoreID(secondary.ID),
		Epoch: secondary.OwnershipEpoch,
	}, nil))
	require.NoError(t, backend.Close())
	require.NoError(t, metadata.RegisterBlobStore(ctx, secondary))
	require.NoError(t, metadata.Close())

	vault := OpenTestVault(t, Config{
		Root: root,
		StoreBindings: map[string]StoreBinding{
			"archive": {Kind: "filesystem", Path: secondaryRoot},
		},
	})
	const content = "secondary gc content"
	created, err := vault.Put(
		ctx, "/secondary.txt", strings.NewReader(content), PutOptions{},
	)
	require.NoError(t, err)
	hash, err := packstore.ParseHash(created.Node.BlobHash)
	require.NoError(t, err)
	secondaryBackend, ok := vault.blobs.WritableBackend(packstore.StoreID(secondary.ID))
	require.True(t, ok)
	published, err := secondaryBackend.PublishLoose(
		ctx, hash, strings.NewReader(content), packstore.PublishOptions{
			Durability: packstore.DurablePublication, Dedup: packstore.VerifyFullHash,
			ExpectedSize: int64(len(content)), SizeKnown: true,
		},
	)
	require.NoError(t, err)
	require.NoError(t, vault.metadata.AddRestoredBlobLocation(
		ctx, created.Node.BlobHash, packstore.ReadLocation{
			StoreID: published.StoreID, Generation: published.Generation,
			Loose: &published.Location,
		},
	))
	trashMaintenanceFiles(t, vault, []PutReceipt{created})

	report, err := vault.GarbageCollect(ctx, GCOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(len(content)*2), report.ReclaimableBytes)
	assert.Equal(t, 2, report.ReclaimedFiles)
	reader, _, err := secondaryBackend.OpenLoose(ctx, hash, published.Location)
	require.ErrorIs(t, err, packstore.ErrPhysicalMissing)
	assert.Nil(t, reader)
	recorded, err := vault.metadata.HasBlob(ctx, created.Node.BlobHash)
	require.NoError(t, err)
	assert.False(t, recorded)
}

func TestGarbageCollectPreservesCatalogWhenSecondaryCleanupIsUnavailable(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	ctx := t.Context()
	secondary, err := vault.metadata.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive",
	)
	require.NoError(t, err)
	require.NoError(t, vault.metadata.RegisterBlobStore(ctx, secondary))
	const content = "unavailable secondary"
	created, err := vault.Put(
		ctx, "/unavailable.txt", strings.NewReader(content), PutOptions{},
	)
	require.NoError(t, err)
	require.NoError(t, vault.metadata.AddRestoredBlobLocation(
		ctx, created.Node.BlobHash, packstore.ReadLocation{
			StoreID:    packstore.StoreID(secondary.ID),
			Generation: "30000000-0000-4000-8000-000000000003",
			Loose: &packstore.LooseLocation{
				Encoding:    packstore.LooseEncodingRaw,
				LogicalSize: int64(len(content)), StoredSize: int64(len(content)),
			},
		},
	))
	trashMaintenanceFiles(t, vault, []PutReceipt{created})

	_, err = vault.GarbageCollect(ctx, GCOptions{})
	require.ErrorIs(t, err, packstore.ErrStoreUnavailable)
	recorded, err := vault.metadata.HasBlob(ctx, created.Node.BlobHash)
	require.NoError(t, err)
	assert.True(t, recorded, "failed physical cleanup must preserve retry authority")
}

func TestGarbageCollectDoesNotScaleWithSingleShardPhysicalOrphans(t *testing.T) {
	t.Parallel()
	var reports []GCReport
	for _, count := range []int{3, 500} {
		vault := newMaintenanceVault(t, nil)
		shard := filepath.Join(vault.root.Name(), "blobs", "aa")
		require.NoError(t, os.MkdirAll(shard, 0o700))
		for i := range count {
			hash := fmt.Sprintf("aa%062x", i)
			require.NoError(t, os.WriteFile(filepath.Join(shard, hash), []byte("orphan"), 0o600))
		}

		report, err := vault.GarbageCollect(t.Context(), GCOptions{Budget: WorkBudget{MaxObjects: 1}})
		require.NoError(t, err)
		reports = append(reports, report)
		assert.FileExists(t, filepath.Join(shard, fmt.Sprintf("aa%062x", count-1)))
	}
	require.Len(t, reports, 2)
	assert.Equal(t, reports[0], reports[1])
	assert.Zero(t, reports[1].UntrackedFiles)
	assert.False(t, reports[1].More)
}

func TestVerifyBudgetResumesEveryCandidateExactlyOnce(t *testing.T) {
	t.Parallel()
	for _, test := range maintenanceDrivers() {
		t.Run(test.name, func(t *testing.T) {
			vault := newMaintenanceVault(t, test.driver)
			created := putMaintenanceFiles(t, vault, 7)
			want := make([]string, 0, len(created))
			for _, item := range created {
				want = append(want, item.Node.BlobHash)
				path := filepath.Join(vault.root.Name(), "blobs", item.Node.BlobHash[:2], item.Node.BlobHash)
				require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("x", int(item.Node.Size))), 0o600))
			}
			sort.Strings(want)

			var got []string
			var cursor string
			for {
				report, err := vault.Verify(t.Context(), VerifyOptions{Budget: WorkBudget{
					MaxObjects: 3, Cursor: cursor,
				}})
				require.NoError(t, err)
				require.LessOrEqual(t, report.OK+len(report.Problems), 3)
				for _, problem := range report.Problems {
					got = append(got, problem.Hash)
					assert.Equal(t, "corrupt", problem.Problem)
				}
				if !report.More {
					assert.Empty(t, report.NextCursor)
					break
				}
				require.NotEmpty(t, report.NextCursor)
				cursor = report.NextCursor
			}
			assert.Equal(t, want, got)
		})
	}
}

// A cursor resumes after whatever key it stopped on, including a stored key
// that is not a hash and one that is empty, which must not read as the start.
func TestVerifyCursorResumesPastMalformedStoredKeys(t *testing.T) {
	t.Parallel()
	low, high := strings.Repeat("0", 63)+"1", strings.Repeat("f", 64)
	for _, key := range []struct {
		name          string
		stored        []string
		budget        int
		first, second []VerifyProblem
	}{
		{
			name: "malformed hash on the page boundary", stored: []string{low, "1-malformed-boundary", high}, budget: 2,
			first:  []VerifyProblem{{Hash: low, Problem: "missing"}, {Hash: "1-malformed-boundary", Problem: "unreadable"}},
			second: []VerifyProblem{{Hash: high, Problem: "missing"}},
		},
		{
			name: "empty key", stored: []string{"", high}, budget: 1,
			first:  []VerifyProblem{{Hash: "", Problem: "unreadable"}},
			second: []VerifyProblem{{Hash: high, Problem: "missing"}},
		},
	} {
		for _, test := range maintenanceDrivers() {
			t.Run(key.name+"/"+test.name, func(t *testing.T) {
				vault := newMaintenanceVault(t, test.driver)
				db, err := vault.metadata.SQLiteDriver().Open(filepath.Join(vault.root.Name(), "docbank.db"),
					docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
				require.NoError(t, err)
				primary := maintenancePrimaryStoreID(t, vault)
				for _, hash := range key.stored {
					_, err = db.ExecContext(t.Context(),
						`INSERT INTO blobs(hash, size, created_at) VALUES (?, 1, ?)`,
						hash, "2026-07-21T00:00:00.000000000Z")
					require.NoError(t, err)
					_, err = db.ExecContext(t.Context(), `
						INSERT INTO blob_locations(
							blob_hash, store_id, generation, kind, encoding, stored_size, pack_eligible
						) VALUES(?, ?, 'test-generation', 'loose', 'raw', 1, 1)`,
						hash, primary)
					require.NoError(t, err)
				}
				require.NoError(t, db.Close())

				first, err := vault.Verify(t.Context(), VerifyOptions{Budget: WorkBudget{MaxObjects: key.budget}})
				require.NoError(t, err)
				require.True(t, first.More)
				require.NotEmpty(t, first.NextCursor)
				assert.Equal(t, key.first, first.Problems)

				second, err := vault.Verify(t.Context(), VerifyOptions{Budget: WorkBudget{
					MaxObjects: key.budget, Cursor: first.NextCursor,
				}})
				require.NoError(t, err)
				assert.False(t, second.More)
				assert.Equal(t, key.second, second.Problems)
			})
		}
	}
}

func TestVerifyDoesNotScaleWithUnrelatedMetadata(t *testing.T) {
	t.Parallel()
	baseline := newMaintenanceVault(t, nil)
	_, err := baseline.Put(t.Context(), "/baseline", strings.NewReader("shared"), PutOptions{})
	require.NoError(t, err)
	baselineReport, err := baseline.Verify(t.Context(), VerifyOptions{Budget: WorkBudget{MaxObjects: 1}})
	require.NoError(t, err)

	large := newMaintenanceVault(t, nil)
	var hash string
	for i := range 500 {
		created, putErr := large.Put(t.Context(), fmt.Sprintf("/large-%03d", i),
			strings.NewReader("shared"), PutOptions{})
		require.NoError(t, putErr)
		hash = created.Node.BlobHash
	}
	db, err := large.metadata.SQLiteDriver().Open(filepath.Join(large.root.Name(), "docbank.db"),
		docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		UPDATE content_versions SET mime_type=char(0) WHERE blob_hash=?`, hash)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	largeReport, err := large.Verify(t.Context(), VerifyOptions{Budget: WorkBudget{MaxObjects: 1}})
	require.NoError(t, err)
	assert.Equal(t, baselineReport, largeReport,
		"bounded verification must not export or validate the unrelated metadata catalog")
}

func TestMaintenanceDefaultObjectAndSoftByteBudgetsAreFinite(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	putMaintenanceFiles(t, vault, DefaultMaintenanceMaxObjects+1)

	defaulted, err := vault.Verify(t.Context(), VerifyOptions{})
	require.NoError(t, err)
	assert.Equal(t, DefaultMaintenanceMaxObjects, defaulted.OK)
	assert.True(t, defaulted.More)
	require.NotEmpty(t, defaulted.NextCursor)

	byteBounded, err := vault.Verify(t.Context(), VerifyOptions{Budget: WorkBudget{MaxBytes: 1}})
	require.NoError(t, err)
	assert.Equal(t, 1, byteBounded.OK,
		"the soft byte budget admits one complete object before stopping")
	assert.True(t, byteBounded.More)
}

func TestMaintenanceCursorIsOpaqueAndOperationBound(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	created := putMaintenanceFiles(t, vault, 2)
	trashMaintenanceFiles(t, vault, created)

	preview, err := vault.GarbageCollect(t.Context(), GCOptions{
		Budget: WorkBudget{MaxObjects: 1}, DryRun: true,
	})
	require.NoError(t, err)
	require.True(t, preview.More)
	require.NotEmpty(t, preview.NextCursor)
	assert.NotContains(t, preview.NextCursor, created[0].Node.BlobHash)

	_, err = vault.Verify(t.Context(), VerifyOptions{Budget: WorkBudget{
		MaxObjects: 1, Cursor: preview.NextCursor,
	}})
	require.ErrorIs(t, err, ErrInvalidMaintenanceCursor)
	_, err = vault.GarbageCollect(t.Context(), GCOptions{Budget: WorkBudget{
		MaxObjects: 1, Cursor: "not-a-cursor",
	}})
	require.ErrorIs(t, err, ErrInvalidMaintenanceCursor)
	invalidSparseStart := base64.RawURLEncoding.EncodeToString([]byte(
		`{"v":1,"op":"repack","phase":"sparse","hash":"","set":true}`))
	_, err = vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{Cursor: invalidSparseStart}})
	require.ErrorIs(t, err, ErrInvalidMaintenanceCursor)
	validPackID := pack.NewPackID()
	invalidRepackCursors := map[string]string{
		"mapping pack id": `{"v":1,"op":"repack","phase":"mappings","hash":"raw",` +
			`"pack_id":"` + validPackID + `","set":true}`,
		"dead hash": `{"v":1,"op":"repack","phase":"dead","hash":"raw","set":true}`,
		"dead pack id": `{"v":1,"op":"repack","phase":"dead","hash":"",` +
			`"pack_id":"` + validPackID + `","set":true}`,
		"sparse missing pack id": `{"v":1,"op":"repack","phase":"sparse",` +
			`"hash":"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",` +
			`"set":true}`,
		"missing phase": `{"v":1,"op":"repack","hash":"raw","set":true}`,
	}
	for name, payload := range invalidRepackCursors {
		t.Run(name, func(t *testing.T) {
			encoded := base64.RawURLEncoding.EncodeToString([]byte(payload))
			_, cursorErr := vault.Repack(t.Context(), RepackOptions{
				Budget: WorkBudget{Cursor: encoded},
			})
			require.ErrorIs(t, cursorErr, ErrInvalidMaintenanceCursor)
		})
	}
}

func TestPackReportsIndexedLooseBacklog(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	putMaintenanceFiles(t, vault, 2)

	first, err := vault.Pack(t.Context(), PackOptions{MaxBytes: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, first.BlobsPacked)
	assert.True(t, first.BudgetExhausted)
	assert.True(t, first.More)

	second, err := vault.Pack(t.Context(), PackOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, second.BlobsPacked)
	assert.False(t, second.More)
}

func TestRepackPreservesRawByteBudgetResumeAndCancellation(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	var dead []PutReceipt
	for batch := range 2 {
		items := putMaintenanceFilesAt(t, vault, batch*3, 3)
		dead = append(dead, items[:2]...)
		packed, err := vault.Pack(t.Context(), PackOptions{})
		require.NoError(t, err)
		require.Equal(t, 3, packed.BlobsPacked)
	}
	ageMaintenancePacks(t, vault)
	trashMaintenanceFiles(t, vault, dead)
	_, err := vault.GarbageCollect(t.Context(), GCOptions{})
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = vault.Repack(canceled, RepackOptions{Budget: WorkBudget{MaxBytes: 1},
		MinAge: time.Nanosecond, MinDeadBytes: 1})
	require.ErrorIs(t, err, context.Canceled)

	first, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
		MaxObjects: 7, MaxBytes: 1,
	}, MinAge: time.Nanosecond, MinDeadBytes: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, first.PacksRewritten)
	assert.Positive(t, first.BytesRepacked)
	assert.True(t, first.More)
	require.NotEmpty(t, first.NextCursor)

	second, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
		MaxObjects: 1, MaxBytes: 1, Cursor: first.NextCursor,
	}, MinAge: time.Nanosecond, MinDeadBytes: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, second.PacksRewritten)
	assert.False(t, second.More)
	assert.Empty(t, second.NextCursor)
}

func TestRepackBoundsDeadPackRetirementWithoutCursor(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	createDeadMaintenancePacks(t, vault, 3)

	var removed, mappings int64
	for range 10 {
		report, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{MaxObjects: 1}})
		require.NoError(t, err)
		assert.LessOrEqual(t, report.PacksRemoved, 1)
		assert.LessOrEqual(t, report.MappingsPruned, int64(1))
		if report.More {
			require.NotEmpty(t, report.NextCursor)
		}
		removed += int64(report.PacksRemoved)
		mappings += report.MappingsPruned
		if !report.More {
			break
		}
	}
	assert.Equal(t, int64(1), mappings,
		"later Pack calls already prune mappings for prior dead packs")
	assert.Equal(t, int64(3), removed)
}

func TestRepackDeadRetirementFailureReturnsErrorAndDoesNotStarveLaterPack(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	createDeadMaintenancePacks(t, vault, 2)
	records, err := store.NewPackCatalog(vault.metadata).ListPackRecords(t.Context())
	require.NoError(t, err)
	require.Len(t, records, 2)
	sort.Slice(records, func(i, j int) bool {
		if !records[i].CreatedAt.Equal(records[j].CreatedAt) {
			return records[i].CreatedAt.Before(records[j].CreatedAt)
		}
		return records[i].PackID < records[j].PackID
	})
	blockedPath := filepath.Join(vault.root.Name(), "blobs", "packs", records[0].PackID[:2],
		records[0].PackID+packstore.PackExt)
	require.NoError(t, os.Remove(blockedPath))
	require.NoError(t, os.Mkdir(blockedPath, 0o700),
		"a directory at the pack path makes file retirement fail on every supported platform")
	require.NoError(t, os.WriteFile(filepath.Join(blockedPath, "keep"), []byte("occupied"), 0o600))

	pruned, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{MaxObjects: 1}})
	require.NoError(t, err)
	assert.Equal(t, int64(1), pruned.MappingsPruned)
	assert.True(t, pruned.More)

	report, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{MaxObjects: 2}})
	require.Error(t, err)
	assert.Equal(t, 1, report.PacksRemoved, "the later dead pack still retires")
	assert.True(t, report.More, "the failed physical retirement remains retryable")
	records, err = store.NewPackCatalog(vault.metadata).ListPackRecords(t.Context())
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, filepath.Base(blockedPath), records[0].PackID+packstore.PackExt)

	require.NoError(t, os.Remove(filepath.Join(blockedPath, "keep")))
	require.NoError(t, os.Remove(blockedPath))

	retry, retryErr := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{MaxObjects: 2}})
	require.NoError(t, retryErr)
	assert.Equal(t, 1, retry.PacksRemoved)
	assert.False(t, retry.More)
	records, err = store.NewPackCatalog(vault.metadata).ListPackRecords(t.Context())
	require.NoError(t, err)
	assert.Empty(t, records)
}

func TestRepackDeadPhaseCursorDefersNewMappingsUntilFreshCycle(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	createDeadMaintenancePacks(t, vault, 2)
	stable := putMaintenanceFilesAt(t, vault, 950, 1)
	packed, err := vault.Pack(t.Context(), PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.BlobsPacked)
	records, err := store.NewPackCatalog(vault.metadata).ListPackRecords(t.Context())
	require.NoError(t, err)
	var stablePackID string
	for _, record := range records {
		entries, entryErr := store.NewPackCatalog(vault.metadata).ListPackEntries(t.Context(), record.PackID)
		require.NoError(t, entryErr)
		if len(entries) == 1 && entries[0].Hash.String() == stable[0].Node.BlobHash {
			stablePackID = record.PackID
		}
	}
	require.NotEmpty(t, stablePackID)

	first, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{MaxObjects: 1}})
	require.NoError(t, err)
	require.True(t, first.More)
	require.NotEmpty(t, first.NextCursor)

	insertDanglingMaintenanceMapping(t, vault,
		"0000000000000000000000000000000000000000000000000000000000000001", stablePackID)
	second, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
		MaxObjects: 10, Cursor: first.NextCursor,
	}})
	require.NoError(t, err)
	assert.Zero(t, second.MappingsPruned,
		"dead-phase continuation must not restart the completed mapping phase")

	fresh, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{MaxObjects: 10}})
	require.NoError(t, err)
	assert.Equal(t, int64(1), fresh.MappingsPruned)
}

func TestRepackAutomaticModeContinuesPastCorruptSparseSource(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	var dead []PutReceipt
	for batch := range 2 {
		items := putMaintenanceFilesAt(t, vault, 200+batch*3, 3)
		dead = append(dead, items[:2]...)
		packed, err := vault.Pack(t.Context(), PackOptions{})
		require.NoError(t, err)
		require.Equal(t, 3, packed.BlobsPacked)
	}
	ageMaintenancePacks(t, vault)
	trashMaintenanceFiles(t, vault, dead)
	collected, err := vault.GarbageCollect(t.Context(), GCOptions{})
	require.NoError(t, err)
	require.Equal(t, len(dead), collected.RemovedBlobs)
	candidates, _, err := vault.metadata.SparseRepackPage(t.Context(), "", 2,
		time.Now().UTC(), time.Nanosecond, 1)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	corruptPath := filepath.Join(vault.root.Name(), "blobs", "packs",
		candidates[0].Usage.PackID[:2], candidates[0].Usage.PackID+packstore.PackExt)
	require.NoError(t, os.Truncate(corruptPath, 1))

	report, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
		MaxObjects: 8, MaxBytes: 1,
	}, MinAge: time.Nanosecond, MinDeadBytes: 1})
	require.Error(t, err)
	assert.Equal(t, 1, report.PacksRewritten,
		"automatic repack preserves Kit's source-independent failure behavior")
	assert.True(t, report.More)
	require.NotEmpty(t, report.NextCursor,
		"the explicit dead-phase cursor retries the failed lowest canonical hash")
}

func TestRepackPrunesMappingsWithinBudgetWithoutPhysicalPack(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	db, err := vault.metadata.SQLiteDriver().Open(filepath.Join(vault.root.Name(), "docbank.db"),
		docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	packID := pack.NewPackID()
	hash := fmt.Sprintf("%064x", 99)
	primary := maintenancePrimaryStoreID(t, vault)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO blob_packs (store_id, pack_id, entry_count, stored_bytes, created_at)
		VALUES (?, ?, 1, 20, ?)`,
		primary, packID, "2026-01-01T00:00:00.000000000Z")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO blob_pack_entries
			(blob_hash, store_id, pack_id, pack_offset, stored_len, raw_len, flags, crc32c)
		VALUES (?, ?, ?, ?, 1, 1, 0, 0)`,
		hash, primary, packID, pack.MinEntryOffset)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	report, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{MaxObjects: 1}})
	require.NoError(t, err)
	assert.Equal(t, int64(1), report.MappingsPruned)
	assert.Zero(t, report.PacksSelected)
	assert.True(t, report.More)
	require.NotEmpty(t, report.NextCursor)
	indexed, err := store.NewPackCatalog(vault.metadata).ListIndexed(t.Context())
	require.NoError(t, err)
	assert.Empty(t, indexed)
}

func TestRepackPrunesMappingForPresentPackBeforePhysicalWork(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	created := putMaintenanceFiles(t, vault, 1)
	packed, err := vault.Pack(t.Context(), PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.BlobsPacked)
	records, err := store.NewPackCatalog(vault.metadata).ListPackRecords(t.Context())
	require.NoError(t, err)
	require.Len(t, records, 1)
	packPath := filepath.Join(vault.root.Name(), "blobs", "packs", records[0].PackID[:2],
		records[0].PackID+packstore.PackExt)
	require.FileExists(t, packPath)
	trashMaintenanceFiles(t, vault, created)
	db, err := vault.metadata.SQLiteDriver().Open(filepath.Join(vault.root.Name(), "docbank.db"),
		docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM blobs WHERE hash=?`, created[0].Node.BlobHash)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	report, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{MaxObjects: 1}})
	require.NoError(t, err)
	assert.Equal(t, int64(1), report.MappingsPruned)
	assert.Zero(t, report.PacksSelected)
	assert.True(t, report.More)
	assert.FileExists(t, packPath, "mapping reconciliation consumes the finite page before retirement")
}

func TestRepackStopsAfterNonSourceFailureBeforeLaterPackMutation(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	createSparseMaintenancePacks(t, vault, 2)
	candidates, _, err := vault.metadata.SparseRepackPage(t.Context(), "", 2,
		time.Now().UTC(), time.Nanosecond, 1)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	sentinel := errors.New("catalog unavailable")
	catalog := &repackFaultCatalog{Catalog: store.NewPackCatalog(vault.metadata),
		failListPack: candidates[0].Usage.PackID, laterPack: candidates[1].Usage.PackID,
		listErr: sentinel}

	report, err := maintenance.Repack(t.Context(), vault.metadata, vault.blobs,
		maintenance.RepackOptions{Budget: maintenance.MaintenanceBudget{
			MaxObjects: 8, MaxBytes: 1,
		}, MinAge: time.Nanosecond, MinDeadBytes: 1, Catalog: catalog})
	require.ErrorIs(t, err, sentinel)
	assert.Zero(t, report.PacksRewritten)
	assert.False(t, catalog.laterRead, "a catalog failure must stop before opening the later source")
}

func TestRepackProbesWorkAfterPostRewriteRetirementError(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	createSparseMaintenancePacks(t, vault, 2)
	candidates, _, err := vault.metadata.SparseRepackPage(t.Context(), "", 2,
		time.Now().UTC(), time.Nanosecond, 1)
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	sentinel := errors.New("retirement acknowledgement lost")
	catalog := &repackFaultCatalog{Catalog: store.NewPackCatalog(vault.metadata),
		retirePack: candidates[1].Usage.PackID, retireThenErr: sentinel}

	report, err := maintenance.Repack(t.Context(), vault.metadata, vault.blobs,
		maintenance.RepackOptions{Budget: maintenance.MaintenanceBudget{MaxObjects: 8},
			MinAge: time.Nanosecond, MinDeadBytes: 1, Catalog: catalog})
	require.ErrorIs(t, err, sentinel)
	assert.Positive(t, report.BytesRepacked)
	assert.Equal(t, 2, report.PacksRewritten, "the first canonical candidate completed before the fault")
	assert.True(t, report.More, "the replacement summary still needs bounded selection scanning")
	require.NotEmpty(t, report.NextCursor)

	resumed, resumeErr := maintenance.Repack(t.Context(), vault.metadata, vault.blobs,
		maintenance.RepackOptions{Budget: maintenance.MaintenanceBudget{
			MaxObjects: 2, Cursor: report.NextCursor,
		}, MinAge: time.Nanosecond, MinDeadBytes: 1})
	require.NoError(t, resumeErr)
	assert.False(t, resumed.More)
}

func TestRepackIneligibleOnlyScanAdvancesCursor(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	for i := range 9 { // MaxObjects 1 examines eight summaries per deterministic scan window.
		putMaintenanceFilesAt(t, vault, 1200+i, 1)
		packed, err := vault.Pack(t.Context(), PackOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, packed.BlobsPacked)
	}

	first, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{MaxObjects: 10},
		MinAge: time.Nanosecond, MinDeadBytes: 1})
	require.NoError(t, err)
	assert.Zero(t, first.PacksSelected)
	require.True(t, first.More)
	require.NotEmpty(t, first.NextCursor)

	second, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
		MaxObjects: 1, Cursor: first.NextCursor,
	}, MinAge: time.Nanosecond, MinDeadBytes: 1})
	require.NoError(t, err)
	assert.Zero(t, second.PacksSelected)
	assert.False(t, second.More)
}

func TestRepackMappingScanAdvancesAcrossLiveOnlyWindow(t *testing.T) {
	t.Parallel()
	for _, test := range maintenanceDrivers() {
		t.Run(test.name, func(t *testing.T) {
			vault := newMaintenanceVault(t, test.driver)
			putMaintenanceFilesAt(t, vault, 7200, 1)
			packed, err := vault.Pack(t.Context(), PackOptions{})
			require.NoError(t, err)
			require.Equal(t, 1, packed.BlobsPacked)
			indexed, err := store.NewPackCatalog(vault.metadata).ListIndexed(t.Context())
			require.NoError(t, err)
			require.Len(t, indexed, 1)
			packID := indexed[0].PackID
			for i := range 8 {
				hash := fmt.Sprintf("0-live-mapping-%03d", i)
				_, err = vault.metadata.CreateFile(t.Context(), vault.metadata.RootID(),
					fmt.Sprintf("live-mapping-%03d", i), hash, 1, "application/octet-stream")
				require.NoError(t, err)
				insertDanglingMaintenanceMapping(t, vault, hash, packID)
			}
			dangling := "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			insertDanglingMaintenanceMapping(t, vault, dangling, packID)

			first, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
				MaxObjects: 4,
			}})
			require.NoError(t, err)
			assert.Zero(t, first.MappingsPruned)
			require.True(t, first.More)
			require.NotEmpty(t, first.NextCursor,
				"a live-only raw mapping window still makes resumable scan progress")

			cursor := first.NextCursor
			var pruned int64
			for range 3 {
				page, pageErr := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
					MaxObjects: 4, Cursor: cursor,
				}})
				require.NoError(t, pageErr)
				pruned += page.MappingsPruned
				if !page.More {
					break
				}
				require.NotEmpty(t, page.NextCursor)
				cursor = page.NextCursor
			}
			assert.Equal(t, int64(1), pruned)
		})
	}
}

func TestRepackMappingCursorAcceptsEmptyRawHighWater(t *testing.T) {
	t.Parallel()
	for _, test := range maintenanceDrivers() {
		t.Run(test.name, func(t *testing.T) {
			vault := newMaintenanceVault(t, test.driver)
			db, err := vault.metadata.SQLiteDriver().Open(
				filepath.Join(vault.root.Name(), "docbank.db"), docsqlite.OpenOptions{
					Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
				})
			require.NoError(t, err)
			packID := pack.NewPackID()
			primary := maintenancePrimaryStoreID(t, vault)
			_, err = db.ExecContext(t.Context(), `
				INSERT INTO blob_packs (store_id, pack_id, entry_count, stored_bytes, created_at)
				VALUES (?, ?, 2, 10, ?)`,
				primary, packID, "2026-01-01T00:00:00.000000000Z")
			require.NoError(t, err)
			for i, hash := range []string{
				"",
				"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			} {
				_, err = db.ExecContext(t.Context(), `
					INSERT INTO blob_pack_entries
						(blob_hash, store_id, pack_id, pack_offset, stored_len, raw_len, flags, crc32c)
					VALUES (?, ?, ?, ?, 5, 1, 0, 0)`, hash, primary, packID,
					pack.MinEntryOffset+int64(i)*32)
				require.NoError(t, err)
			}
			require.NoError(t, db.Close())

			first, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
				MaxObjects: 1,
			}})
			require.NoError(t, err)
			assert.Equal(t, int64(1), first.MappingsPruned)
			require.True(t, first.More)
			require.NotEmpty(t, first.NextCursor)

			second, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
				MaxObjects: 1, Cursor: first.NextCursor,
			}})
			require.NoError(t, err)
			assert.Equal(t, int64(1), second.MappingsPruned)
			require.True(t, second.More)
			require.NotEmpty(t, second.NextCursor)
			assert.NotEqual(t, first.NextCursor, second.NextCursor)
		})
	}
}

func TestRepackSparseCursorSkipsDeadWorkAddedBetweenCalls(t *testing.T) {
	t.Parallel()
	for _, test := range maintenanceDrivers() {
		t.Run(test.name, func(t *testing.T) {
			vault := newMaintenanceVault(t, test.driver)
			createSparseMaintenancePacks(t, vault, 2)

			var first RepackReport
			var cursor string
			for range 20 {
				page, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
					MaxObjects: 1, Cursor: cursor,
				}, MinAge: time.Nanosecond, MinDeadBytes: 1})
				require.NoError(t, err)
				if page.PacksRewritten > 0 {
					first = page
					break
				}
				require.True(t, page.More)
				require.NotEmpty(t, page.NextCursor)
				cursor = page.NextCursor
			}
			assert.Equal(t, 1, first.PacksRewritten)
			require.True(t, first.More)
			require.NotEmpty(t, first.NextCursor)

			createDeadMaintenancePacks(t, vault, 1)
			newDead, _, err := vault.metadata.DeadPackUsagePage(t.Context(), 10)
			require.NoError(t, err)
			require.NotEmpty(t, newDead)
			resumed, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
				MaxObjects: 10, Cursor: first.NextCursor,
			}, MinAge: time.Nanosecond, MinDeadBytes: 1})
			require.NoError(t, err)
			assert.Positive(t, resumed.PacksRewritten,
				"the sparse continuation still advances later sparse work")
			records, err := store.NewPackCatalog(vault.metadata).ListPackRecords(t.Context())
			require.NoError(t, err)
			remainingIDs := make(map[string]bool, len(records))
			for _, record := range records {
				remainingIDs[record.PackID] = true
			}
			for _, dead := range newDead {
				assert.True(t, remainingIDs[dead.PackID],
					"a sparse continuation must not re-enter the completed dead phase")
			}

			fresh, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
				MaxObjects: 10,
			}, MinAge: time.Nanosecond, MinDeadBytes: 1})
			require.NoError(t, err)
			assert.Positive(t, fresh.PacksRemoved,
				"a new empty-cursor cycle admits dead work created after the sparse cursor")
			records, err = store.NewPackCatalog(vault.metadata).ListPackRecords(t.Context())
			require.NoError(t, err)
			remainingIDs = make(map[string]bool, len(records))
			for _, record := range records {
				remainingIDs[record.PackID] = true
			}
			for _, dead := range newDead {
				assert.False(t, remainingIDs[dead.PackID])
			}
		})
	}
}

func TestRepackPreservesMappingHighWaterAcrossDeadPackPages(t *testing.T) {
	t.Parallel()
	for _, test := range maintenanceDrivers() {
		t.Run(test.name, func(t *testing.T) {
			vault := newMaintenanceVault(t, test.driver)
			createDeadMaintenancePacks(t, vault, 2)
			createSparseMaintenancePacks(t, vault, 1)
			putMaintenanceFilesAt(t, vault, 900, 2)
			packed, err := vault.Pack(t.Context(), PackOptions{})
			require.NoError(t, err)
			require.Equal(t, 2, packed.BlobsPacked)

			dead, _, err := vault.metadata.DeadPackUsagePage(t.Context(), 10)
			require.NoError(t, err)
			require.Len(t, dead, 2)
			sparse, _, err := vault.metadata.SparseRepackPage(t.Context(), "", 10,
				time.Now().UTC(), time.Nanosecond, 1)
			require.NoError(t, err)
			require.Len(t, sparse, 1)
			records, err := store.NewPackCatalog(vault.metadata).ListPackRecords(t.Context())
			require.NoError(t, err)
			excluded := map[string]bool{sparse[0].Usage.PackID: true}
			for _, usage := range dead {
				excluded[usage.PackID] = true
			}
			var stablePackID string
			for _, record := range records {
				if !excluded[record.PackID] {
					stablePackID = record.PackID
				}
			}
			require.NotEmpty(t, stablePackID)

			highHash := "fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe"
			insertDanglingMaintenanceMapping(t, vault, highHash, dead[0].PackID)
			indexed, err := store.NewPackCatalog(vault.metadata).ListIndexed(t.Context())
			require.NoError(t, err)
			first, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
				MaxObjects: len(indexed) + 1,
			},
				MinAge: time.Nanosecond, MinDeadBytes: 1})
			require.NoError(t, err)
			assert.Equal(t, int64(1), first.MappingsPruned)
			assert.Equal(t, 1, first.PacksRemoved)
			assert.True(t, first.More)
			require.NotEmpty(t, first.NextCursor,
				"dead-pack paging must retain the completed mapping phase's high-water mark")

			lowHash := "0000000000000000000000000000000000000000000000000000000000000001"
			insertDanglingMaintenanceMapping(t, vault, lowHash, stablePackID)
			second, err := vault.Repack(t.Context(), RepackOptions{Budget: WorkBudget{
				MaxObjects: 10, Cursor: first.NextCursor,
			}, MinAge: time.Nanosecond, MinDeadBytes: 1})
			require.NoError(t, err)
			assert.Zero(t, second.MappingsPruned,
				"a newly inserted lower mapping waits for the next empty-cursor cycle")
			assert.False(t, second.More)
			indexed, err = store.NewPackCatalog(vault.metadata).ListIndexed(t.Context())
			require.NoError(t, err)
			var lowerMappingPresent bool
			for _, entry := range indexed {
				lowerMappingPresent = lowerMappingPresent || entry.Hash.String() == lowHash
			}
			assert.True(t, lowerMappingPresent)
		})
	}
}

func TestMaintenanceRejectsClosedVault(t *testing.T) {
	t.Parallel()
	vault, err := New(t.Context(), Config{Root: t.TempDir()})
	require.NoError(t, err)
	require.NoError(t, vault.Close())
	_, err = vault.GarbageCollect(t.Context(), GCOptions{})
	require.ErrorIs(t, err, ErrClosed)
	_, err = vault.Verify(t.Context(), VerifyOptions{})
	require.ErrorIs(t, err, ErrClosed)
	_, err = vault.Repack(t.Context(), RepackOptions{})
	require.ErrorIs(t, err, ErrClosed)
}

type maintenanceDriver struct {
	name   string
	driver docsqlite.Driver
}

func maintenanceDrivers() []maintenanceDriver {
	return []maintenanceDriver{{name: "build default"}, {name: "pure Go", driver: modernc.Driver{}}}
}

func newMaintenanceVault(t *testing.T, driver docsqlite.Driver) *Vault {
	t.Helper()
	return OpenTestVault(t, Config{Root: t.TempDir(), SQLite: driver})
}

func putMaintenanceFiles(t *testing.T, vault *Vault, count int) []PutReceipt {
	t.Helper()
	return putMaintenanceFilesAt(t, vault, 0, count)
}

func putMaintenanceFilesAt(t *testing.T, vault *Vault, start, count int) []PutReceipt {
	t.Helper()
	result := make([]PutReceipt, 0, count)
	for i := range count {
		index := start + i
		created, err := vault.Put(t.Context(), fmt.Sprintf("/maintenance-%03d", index),
			strings.NewReader(fmt.Sprintf("maintenance-content-%03d", index)), PutOptions{})
		require.NoError(t, err)
		result = append(result, created)
	}
	return result
}

func trashMaintenanceFiles(t *testing.T, vault *Vault, files []PutReceipt) {
	t.Helper()
	for _, file := range files {
		_, err := vault.TrashPath(t.Context(), "/"+file.Node.Name, RevisionOptions{})
		require.NoError(t, err)
	}
	for {
		report, err := vault.EmptyTrash(t.Context(), TrashEmptyOptions{MaxRoots: 3})
		require.NoError(t, err)
		if !report.More {
			return
		}
	}
}

func createDeadMaintenancePacks(t *testing.T, vault *Vault, count int) {
	t.Helper()
	for i := range count {
		created := putMaintenanceFilesAt(t, vault, 100+i, 1)
		packed, err := vault.Pack(t.Context(), PackOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, packed.BlobsPacked)
		trashMaintenanceFiles(t, vault, created)
		collected, err := vault.GarbageCollect(t.Context(), GCOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, collected.RemovedBlobs)
	}
}

func createSparseMaintenancePacks(t *testing.T, vault *Vault, count int) {
	t.Helper()
	var dead []PutReceipt
	for batch := range count {
		items := putMaintenanceFilesAt(t, vault, 500+batch*3, 3)
		dead = append(dead, items[:2]...)
		packed, err := vault.Pack(t.Context(), PackOptions{})
		require.NoError(t, err)
		require.Equal(t, 3, packed.BlobsPacked)
	}
	ageMaintenancePacks(t, vault)
	trashMaintenanceFiles(t, vault, dead)
	collected, err := vault.GarbageCollect(t.Context(), GCOptions{})
	require.NoError(t, err)
	require.Equal(t, len(dead), collected.RemovedBlobs)
}

func ageMaintenancePacks(t *testing.T, vault *Vault) {
	t.Helper()
	// Repack fixtures must stay eligible across wall-clock adjustments.
	db, err := vault.metadata.SQLiteDriver().Open(filepath.Join(vault.root.Name(), "docbank.db"),
		docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE blob_packs SET created_at='2000-01-01T00:00:00.000000000Z'`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
}

func insertDanglingMaintenanceMapping(t *testing.T, vault *Vault, hash, packID string) {
	t.Helper()
	db, err := vault.metadata.SQLiteDriver().Open(filepath.Join(vault.root.Name(), "docbank.db"),
		docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	primary := maintenancePrimaryStoreID(t, vault)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO blob_pack_entries
			(blob_hash, store_id, pack_id, pack_offset, stored_len, raw_len, flags, crc32c)
		VALUES (?, ?, ?, ?, 1, 1, 0, 0)`,
		hash, primary, packID, pack.MinEntryOffset)
	require.NoError(t, err)
	require.NoError(t, db.Close())
}

func maintenancePrimaryStoreID(t *testing.T, vault *Vault) string {
	t.Helper()
	primary, err := vault.metadata.PrimaryBlobStore(t.Context())
	require.NoError(t, err)
	return primary.ID
}

type repackFaultCatalog struct {
	packstore.Catalog

	failListPack  string
	laterPack     string
	listErr       error
	retirePack    string
	retireThenErr error
	laterRead     bool
}

func (c *repackFaultCatalog) ListLivePackEntries(
	ctx context.Context, packID string,
) ([]packstore.IndexEntry, error) {
	if packID == c.laterPack {
		c.laterRead = true
	}
	if packID == c.failListPack {
		return nil, c.listErr
	}
	entries, err := c.Catalog.ListLivePackEntries(ctx, packID)
	if err != nil {
		return nil, fmt.Errorf("listing live entries through fault catalog: %w", err)
	}
	return entries, nil
}

func (c *repackFaultCatalog) DeleteEmptyPackRecord(ctx context.Context, packID string) (bool, error) {
	deleted, err := c.Catalog.DeleteEmptyPackRecord(ctx, packID)
	if err != nil {
		return deleted, fmt.Errorf("deleting empty pack through fault catalog: %w", err)
	}
	if packID != c.retirePack {
		return deleted, nil
	}
	return deleted, c.retireThenErr
}

func TestMaintenanceNegativeBudgetsAreRejected(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	_, err := vault.Verify(t.Context(), VerifyOptions{Budget: WorkBudget{MaxObjects: -1}})
	require.Error(t, err)
	_, err = vault.GarbageCollect(t.Context(), GCOptions{Budget: WorkBudget{MaxBytes: -1}})
	require.Error(t, err)
	_, err = vault.Repack(t.Context(), RepackOptions{MinAge: -time.Second})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrClosed)
}

func TestMaintenanceOversizedObjectBudgetsAreRejected(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, nil)
	oversized := WorkBudget{MaxObjects: MaxMaintenanceObjects + 1}
	_, err := vault.Verify(t.Context(), VerifyOptions{Budget: oversized})
	require.Error(t, err)
	_, err = vault.GarbageCollect(t.Context(), GCOptions{Budget: oversized})
	require.Error(t, err)
	_, err = vault.Repack(t.Context(), RepackOptions{Budget: oversized})
	require.Error(t, err)
}

// trashDocumentWithText puts a document with extracted text in the trash.
func trashDocumentWithText(t *testing.T, vault *Vault) {
	t.Helper()
	created, err := vault.Put(t.Context(), "/scan.pdf",
		bytes.NewReader(storetest.CatalogBlobContents[storetest.CatalogSourceHash]), PutOptions{})
	require.NoError(t, err)
	for _, hash := range []string{storetest.CatalogEvidenceBlobHash, storetest.CatalogMarkdownBlobHash} {
		_, _, err := vault.blobs.WriteContext(t.Context(), bytes.NewReader(storetest.CatalogBlobContents[hash]))
		require.NoError(t, err)
	}
	storetest.SeedRenditionCatalogArtifactBlobs(t, vault.metadata)
	storetest.PublishCatalogHead(t, vault.metadata, created.Node.CurrentVersionID,
		storetest.CatalogProcessingProfile(t, false), storetest.TestSHA256([]byte("first index")))
	_, err = vault.TrashPath(t.Context(), "/scan.pdf", RevisionOptions{})
	require.NoError(t, err)
}

// Extracted text names its document's bytes, so an embedded vault that kept it
// would copy a deleted document into every later backup.
func TestMaintenanceRemovesDeletedDocumentsText(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"empty trash", "garbage collect", "interrupted"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			vault := newMaintenanceVault(t, modernc.Driver{})
			trashDocumentWithText(t, vault)
			var err error

			unattached := func() int {
				t.Helper()
				count, err := vault.metadata.UnattachedRenditionBuilds(t.Context())
				require.NoError(t, err)
				return count
			}
			switch step {
			case "empty trash":
				_, err = vault.EmptyTrash(t.Context(), TrashEmptyOptions{})
				require.NoError(t, err)
				require.Zero(t, unattached())
			case "interrupted":
				// The catalog forgot the text, but its files were not deleted yet.
				_, err = vault.metadata.TrashEmpty(t.Context(), 0, true)
				require.NoError(t, err)
				_, err = vault.metadata.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{Operator: true})
				require.NoError(t, err)
				require.Zero(t, unattached())
			case "garbage collect":
				// An earlier release emptied the trash and left the text behind.
				_, err = vault.metadata.TrashEmpty(t.Context(), 0, true)
				require.NoError(t, err)
				require.Equal(t, 1, unattached())
				_, err = vault.GarbageCollect(t.Context(), GCOptions{DryRun: true})
				require.NoError(t, err)
				require.Equal(t, 1, unattached(), "a dry run removes nothing")
				_, err = vault.GarbageCollect(t.Context(), GCOptions{Budget: WorkBudget{MaxObjects: -1}})
				require.Error(t, err)
				require.Equal(t, 1, unattached(), "a refused pass removes nothing")
			}
			_, err = vault.GarbageCollect(t.Context(), GCOptions{})
			require.NoError(t, err)
			require.Zero(t, unattached())
			for hash := range storetest.CatalogBlobContents {
				found, err := vault.metadata.HasBlob(t.Context(), hash)
				require.NoError(t, err)
				require.False(t, found, hash)
			}
		})
	}
}

// A file that garbage collection could not delete must neither stop later
// deletions nor be counted against them.
func TestEmptyTrashLeavesFailedDeletionsToGarbageCollection(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, modernc.Driver{})
	created, err := vault.Put(t.Context(), "/stuck.txt", strings.NewReader("stuck"), PutOptions{})
	require.NoError(t, err)
	_, err = vault.TrashPath(t.Context(), "/stuck.txt", RevisionOptions{})
	require.NoError(t, err)
	_, err = vault.EmptyTrash(t.Context(), TrashEmptyOptions{})
	require.NoError(t, err)
	stuck := filepath.Join(vault.root.Name(), "blobs", created.Node.BlobHash[:2], created.Node.BlobHash)
	require.NoError(t, os.Remove(stuck))
	require.NoError(t, os.MkdirAll(filepath.Join(stuck, "in the way"), 0o700))
	_, err = vault.GarbageCollect(t.Context(), GCOptions{})
	require.Error(t, err)

	trashDocumentWithText(t, vault)
	_, err = vault.EmptyTrash(t.Context(), TrashEmptyOptions{})
	require.NoError(t, err)
	count, err := vault.metadata.UnattachedRenditionBuilds(t.Context())
	require.NoError(t, err)
	require.Zero(t, count)
}

// Removing text rebuilds the search index, so only the last batch does it.
func TestEmptyTrashInBatchesForgetsTextOnce(t *testing.T) {
	t.Parallel()
	vault := newMaintenanceVault(t, modernc.Driver{})
	trashDocumentWithText(t, vault)
	_, err := vault.Put(t.Context(), "/other.txt", strings.NewReader("other"), PutOptions{})
	require.NoError(t, err)
	_, err = vault.TrashPath(t.Context(), "/other.txt", RevisionOptions{})
	require.NoError(t, err)

	for _, step := range []struct {
		dryRun, more bool
		unattached   int
	}{{false, true, 1}, {true, false, 1}, {false, false, 0}} {
		report, err := vault.EmptyTrash(t.Context(), TrashEmptyOptions{MaxRoots: 1, DryRun: step.dryRun})
		require.NoError(t, err)
		require.Equal(t, step.more, report.More)
		count, err := vault.metadata.UnattachedRenditionBuilds(t.Context())
		require.NoError(t, err)
		require.Equal(t, step.unattached, count)
	}
}
