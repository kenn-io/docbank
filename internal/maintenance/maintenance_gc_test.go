package maintenance

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func TestExactDerivativeErasureRejectsSecondaryPackedLocations(t *testing.T) {
	t.Parallel()
	err := validateUnreachablePackLocations("primary", packstore.Resolution{
		Member: true,
		Candidates: []packstore.ReadLocation{
			{StoreID: "primary", Pack: &packstore.IndexEntry{}},
			{StoreID: "secondary", Pack: &packstore.IndexEntry{}},
		},
	})
	require.ErrorIs(t, err, packstore.ErrStoreUnavailable)
	require.ErrorContains(t, err, "secondary")
}

func TestDerivativePackSelectionDetectsConcurrentRetirement(t *testing.T) {
	t.Parallel()
	selected := []packstore.PackUsage{{
		PackID: "pack-a", EntryCount: 3,
		LiveEntries: 2,
	}}
	assert.False(t, derivativePackSelectionChanged(selected, append([]packstore.PackUsage(nil), selected...)))
	changed := append([]packstore.PackUsage(nil), selected...)
	changed[0].LiveEntries = 0
	assert.True(t, derivativePackSelectionChanged(selected, changed))
	assert.True(t, derivativePackSelectionChanged(selected, nil))
}

func TestPurgeDerivativesRetiresPackedDerivativeBytes(t *testing.T) {
	t.Parallel()
	// Mutation caught: catalog GC alone marks a packed derivative dead while its
	// sensitive bytes remain recoverable from a dense live immutable pack file.
	root := t.TempDir()
	metadata := mustOpenStore(t, filepath.Join(root, "metadata.db"))
	t.Cleanup(func() { require.NoError(t, metadata.Close()) })
	blobRoot := filepath.Join(root, "blobs")
	blobs := mustBlobs(t, store.NewPackCatalog(metadata), blobRoot)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	var originals []blob.WriteReceipt
	for index, payload := range []string{
		"first retained synthetic original",
		"second retained synthetic original",
	} {
		receipt, writeErr := blobs.WriteDetailedContext(
			t.Context(), bytes.NewReader([]byte(payload)))
		require.NoError(t, writeErr)
		encoding, encodingErr := receipt.EncodingName()
		require.NoError(t, encodingErr)
		_, createErr := metadata.CreateFile(t.Context(), metadata.RootID(),
			fmt.Sprintf("original-%d.txt", index), receipt.Hash, receipt.Size, "text/plain",
			corestore.BlobPhysical{Encoding: encoding, StoredBytes: receipt.StoredSize,
				PackEligible: receipt.PackEligible, Created: receipt.Created})
		require.NoError(t, createErr)
		originals = append(originals, receipt)
	}
	written := mustWriteBlob(t, blobs, bytes.NewReader([]byte("packed synthetic sensitive derivative payload")))
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	require.NoError(t, metadata.RecordRenditionBlob(t.Context(), written.Hash, written.Size,
		corestore.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize,
			PackEligible: written.PackEligible, Created: written.Created}))
	packed, err := blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.PacksSealed)
	records, err := store.NewPackCatalog(metadata).ListPackRecords(t.Context())
	require.NoError(t, err)
	require.Len(t, records, 1)
	oldPackPath := filepath.Join(blobRoot, "packs", records[0].PackID[:2],
		records[0].PackID+packstore.PackExt)
	require.FileExists(t, oldPackPath)

	report, err := PurgeDerivatives(t.Context(), metadata, blobs, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Physical.PendingPackedBlobs)
	assert.Equal(t, 1, report.Repack.PacksRewritten)
	assert.Equal(t, 1, report.Repack.PacksRemoved)
	assert.NoFileExists(t, oldPackPath)
	records, err = store.NewPackCatalog(metadata).ListPackRecords(t.Context())
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, int64(2), records[0].EntryCount)
	_, err = blobs.OpenContext(t.Context(), written.Hash)
	require.ErrorIs(t, err, os.ErrNotExist)
	for _, original := range originals {
		reader, openErr := blobs.OpenContext(t.Context(), original.Hash)
		require.NoError(t, openErr)
		require.NoError(t, reader.Close())
	}
	assert.True(t, report.Purge.ImmutableBackupCopiesUntouched)
}

func TestPurgeDerivativesRetriesDurablePackedErasureAfterInterruption(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	databasePath := filepath.Join(root, "metadata.db")
	blobRoot := filepath.Join(root, "blobs")
	metadata := mustOpenStore(t, databasePath)
	blobs := mustBlobs(t, store.NewPackCatalog(metadata), blobRoot)

	original := mustWriteBlob(t, blobs, bytes.NewReader([]byte("retained synthetic original")))
	originalEncoding, err := original.EncodingName()
	require.NoError(t, err)
	mustFile(t, metadata, metadata.RootID(), "original.txt",
		original.Hash, original.Size, corestore.BlobPhysical{
			Encoding: originalEncoding, StoredBytes: original.StoredSize,
			PackEligible: original.PackEligible, Created: original.Created,
		})
	derivative := mustWriteBlob(t, blobs, bytes.NewReader([]byte("purged synthetic derivative")))
	derivativeEncoding, err := derivative.EncodingName()
	require.NoError(t, err)
	require.NoError(t, metadata.RecordRenditionBlob(t.Context(), derivative.Hash, derivative.Size,
		corestore.BlobPhysical{Encoding: derivativeEncoding, StoredBytes: derivative.StoredSize,
			PackEligible: derivative.PackEligible, Created: derivative.Created}))
	packed, err := blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.PacksSealed)
	records, err := store.NewPackCatalog(metadata).ListPackRecords(t.Context())
	require.NoError(t, err)
	require.Len(t, records, 1)
	oldPackPath := filepath.Join(blobRoot, "packs", records[0].PackID[:2],
		records[0].PackID+packstore.PackExt)

	logical, err := metadata.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	ordinaryCandidates, err := metadata.UnreachableBlobs(t.Context())
	require.NoError(t, err)
	assert.Empty(t, ordinaryCandidates,
		"the unpaged ordinary GC inventory must also preserve exact purge receipts")
	ordinary, err := GarbageCollect(t.Context(), metadata, blobs, GCOptions{})
	require.NoError(t, err)
	assert.Zero(t, ordinary.RemovedBlobs,
		"ordinary GC must leave exact derivative erasure receipts for the purge retry")
	hasDerivative, err := metadata.HasBlob(t.Context(), derivative.Hash)
	require.NoError(t, err)
	assert.True(t, hasDerivative)
	physical, err := collectExactUnreachableBlobs(
		t.Context(), metadata, blobs, logical.PhysicalDerivativeBlobsPendingGC, true)
	require.NoError(t, err)
	require.Equal(t, 1, physical.PendingPackedBlobs)
	require.FileExists(t, oldPackPath,
		"the interruption occurs after durable logical deletion but before pack rewrite")
	pending, err := metadata.PendingDerivativePackRetirements(t.Context(), 10, nil)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NoError(t, blobs.Close())
	require.NoError(t, metadata.Close())

	metadata = mustOpenStore(t, databasePath)
	t.Cleanup(func() { require.NoError(t, metadata.Close()) })
	blobs = mustBlobs(t, store.NewPackCatalog(metadata), blobRoot)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	_, err = PurgeDerivatives(t.Context(), metadata, blobs, processingstore.PurgeRequest{BuildIDs: []string{fmt.Sprintf("%064x", 42)}})
	require.NoError(t, err)
	require.FileExists(t, oldPackPath, "a different selected purge must leave prior pending cleanup for GC")
	report, err := PurgeDerivatives(t.Context(), metadata, blobs, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Repack.PacksRewritten)
	assert.NoFileExists(t, oldPackPath)
	pending, err = metadata.PendingDerivativePackRetirements(t.Context(), 10, nil)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func TestPurgeDerivativesRetriesDurableLooseErasureAfterInterruption(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	databasePath := filepath.Join(root, "metadata.db")
	blobRoot := filepath.Join(root, "blobs")
	metadata := mustOpenStore(t, databasePath)
	blobs := mustBlobs(t, store.NewPackCatalog(metadata), blobRoot)

	derivative := mustWriteBlob(t, blobs, bytes.NewReader([]byte("purged synthetic loose derivative")))
	derivativeEncoding, err := derivative.EncodingName()
	require.NoError(t, err)
	require.NoError(t, metadata.RecordRenditionBlob(t.Context(), derivative.Hash, derivative.Size,
		corestore.BlobPhysical{Encoding: derivativeEncoding, StoredBytes: derivative.StoredSize,
			PackEligible: derivative.PackEligible, Created: derivative.Created}))
	path := filepath.Join(blobRoot, derivative.Hash[:2], derivative.Hash)
	require.FileExists(t, path)

	logical, err := metadata.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{derivative.Hash}, logical.PhysicalDerivativeBlobsPendingGC)
	parsed, err := packstore.ParseHash(derivative.Hash)
	require.NoError(t, err)
	require.NoError(t, metadata.DeleteBlobRowsWithGCRetirements(
		t.Context(), logical.PhysicalDerivativeBlobsPendingGC,
		[]store.GCLooseRetirement{{
			StoreID: metadata.PrimaryBlobStoreID(), Hash: parsed,
			Encoding: derivative.Encoding,
		}}, nil,
	))
	require.FileExists(t, path,
		"the interruption occurs after durable logical deletion but before loose-file removal")
	pending, err := metadata.PendingGCLooseRetirements(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NoError(t, blobs.Close())
	require.NoError(t, metadata.Close())

	metadata = mustOpenStore(t, databasePath)
	t.Cleanup(func() { require.NoError(t, metadata.Close()) })
	blobs = mustBlobs(t, store.NewPackCatalog(metadata), blobRoot)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	_, err = PurgeDerivatives(t.Context(), metadata, blobs, processingstore.PurgeRequest{BuildIDs: []string{fmt.Sprintf("%064x", 42)}})
	require.NoError(t, err)
	require.FileExists(t, path, "a different selected purge must leave prior pending cleanup for GC")
	report, err := PurgeDerivatives(t.Context(), metadata, blobs, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Physical.ReclaimedFiles)
	assert.NoFileExists(t, path)
	pending, err = metadata.PendingGCLooseRetirements(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func TestPurgeDerivativesRunsLocationAwarePhysicalGC(t *testing.T) {
	t.Parallel()
	// Mutation caught: stopping after catalog-manifest deletion leaves sensitive
	// loose provider output in the live vault instead of completing physical GC.
	root := t.TempDir()
	metadata := mustOpenStore(t, filepath.Join(root, "metadata.db"))
	t.Cleanup(func() { require.NoError(t, metadata.Close()) })
	blobRoot := filepath.Join(root, "blobs")
	blobs := mustBlobs(t, store.NewPackCatalog(metadata), blobRoot)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	original := mustWriteBlob(t, blobs, bytes.NewReader([]byte("ordinary pruned original in regret window")))
	node := mustFile(t, metadata, metadata.RootID(), "ordinary.txt",
		original.Hash, original.Size)
	replacement := mustWriteBlob(t, blobs, bytes.NewReader([]byte("current ordinary replacement")))
	node, _ = mustReplace(t, metadata, node.ID, node.Revision,
		replacement.Hash, replacement.Size, "text/plain")
	_, err := metadata.PruneContentVersions(t.Context(), node.ID, node.Revision,
		store.VersionPruneSelector{AllPrior: true}, true)
	require.NoError(t, err)
	originalPath := filepath.Join(blobRoot, original.Hash[:2], original.Hash)
	require.FileExists(t, originalPath)
	written := mustWriteBlob(t, blobs, bytes.NewReader([]byte("abandoned synthetic provider output")))
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	require.NoError(t, metadata.RecordRenditionBlob(t.Context(), written.Hash, written.Size,
		corestore.BlobPhysical{
			Encoding: encoding, StoredBytes: written.StoredSize,
			PackEligible: written.PackEligible, Created: written.Created,
		}))
	path := filepath.Join(blobRoot, written.Hash[:2], written.Hash)
	require.FileExists(t, path)
	logical, err := metadata.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{written.Hash}, logical.PhysicalDerivativeBlobsPendingGC,
		"the logical transaction durably records its physical erasure target")

	report, err := PurgeDerivatives(t.Context(), metadata, blobs, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Physical.CandidateBlobs)
	assert.Equal(t, 1, report.Physical.ReclaimedFiles)
	assert.Equal(t, 1, report.Physical.RemovedBlobs)
	assert.True(t, report.Purge.ImmutableBackupCopiesUntouched)
	assert.NoFileExists(t, path)
	recorded, err := metadata.HasBlob(t.Context(), written.Hash)
	require.NoError(t, err)
	assert.False(t, recorded)
	assert.FileExists(t, originalPath,
		"derivative purge must not run vault-wide GC over ordinary regret-window blobs")
	recorded, err = metadata.HasBlob(t.Context(), original.Hash)
	require.NoError(t, err)
	assert.True(t, recorded)
}

func TestGCLooseRetirementSyncsEachFolderOnceAndRetriesMissingFiles(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	metadata := mustOpenStore(t, filepath.Join(root, "metadata.db"))
	t.Cleanup(func() { require.NoError(t, metadata.Close()) })
	blobRoot := filepath.Join(root, "blobs")
	blobs := mustBlobs(t, store.NewPackCatalog(metadata), blobRoot)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	kept := mustWriteBlob(t, blobs, bytes.NewBufferString("keep me"))
	mustFile(t, metadata, metadata.RootID(), "kept.txt", kept.Hash, kept.Size)

	primary := metadata.PrimaryBlobStoreID()
	var items []store.GCLooseRetirement
	var hashes, paths []string
	// The first three payloads hash to shard 12.
	for _, payload := range []string{"delete 163", "delete 492", "delete 817", "delete another"} {
		w := mustWriteBlob(t, blobs, bytes.NewBufferString(payload))
		encoding, err := w.EncodingName()
		require.NoError(t, err)
		require.NoError(t, metadata.RecordRenditionBlob(ctx, w.Hash, w.Size, corestore.BlobPhysical{
			Encoding: encoding, StoredBytes: w.StoredSize, PackEligible: w.PackEligible, Created: w.Created,
		}))
		hashes = append(hashes, w.Hash)
		paths = append(paths, filepath.Join(blobRoot, w.Hash[:2], w.Hash))
		require.FileExists(t, paths[len(paths)-1])
		items = append(items, store.GCLooseRetirement{StoreID: primary, Hash: packstore.Hash(w.Hash), Encoding: w.Encoding})
	}
	_, err := metadata.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	require.NoError(t, metadata.DeleteBlobRowsWithGCRetirements(ctx, hashes, items, nil))

	first, second := filepath.Dir(paths[0]), filepath.Dir(paths[3])
	require.NotEqual(t, first, second)
	syncDir := pack.SyncDir
	t.Cleanup(func() { pack.SyncDir = syncDir })
	var synced []string
	pending := func() []store.GCLooseRetirement {
		left, err := metadata.PendingGCLooseRetirements(ctx, 10)
		require.NoError(t, err)
		return left
	}
	retry := false
	pack.SyncDir = func(dir string) error {
		synced = append(synced, dir)
		for _, path := range paths {
			if filepath.Dir(path) == dir {
				assert.NoFileExists(t, path)
			}
		}
		if retry {
			assert.Equal(t, items[3:], pending())
		} else if dir == second {
			return os.ErrPermission
		}
		return syncDir(dir)
	}
	count, err := retireGCLooseItems(ctx, metadata, blobs, primary, items)
	require.ErrorIs(t, err, os.ErrPermission)
	assert.Equal(t, 3, count)
	assert.Equal(t, []string{first, second}, synced)
	left := pending()
	require.Equal(t, items[3:], left)
	require.NoFileExists(t, paths[3])

	retry = true
	synced = nil
	count, err = retireGCLooseItems(ctx, metadata, blobs, primary, left)
	require.NoError(t, err)
	assert.Zero(t, count)
	assert.Equal(t, []string{second}, synced)
	assert.Empty(t, pending())
	reader, err := blobs.OpenContext(ctx, kept.Hash)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, reader.Close())
	require.NoError(t, err)
	assert.Equal(t, "keep me", string(data))
}

func TestGarbageCollectCancellationLeavesRetirementsForRetry(t *testing.T) {
	root := t.TempDir()
	metadata := mustOpenStore(t, filepath.Join(root, "metadata.db"))
	t.Cleanup(func() { require.NoError(t, metadata.Close()) })
	blobs := mustBlobs(t, store.NewPackCatalog(metadata), filepath.Join(root, "blobs"))
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, name := range []string{"one.txt", "two.txt"} {
		w := mustWriteBlob(t, blobs, bytes.NewBufferString(name))
		node := mustFile(t, metadata, metadata.RootID(), name, w.Hash, w.Size)
		_, _, err := metadata.Trash(ctx, node.ID, node.Revision)
		require.NoError(t, err)
	}
	_, err := metadata.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)

	syncDir := pack.SyncDir
	t.Cleanup(func() { pack.SyncDir = syncDir })
	pack.SyncDir = func(dir string) error {
		cancel()
		return syncDir(dir)
	}
	report, err := GarbageCollect(ctx, metadata, blobs, GCOptions{})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 2, report.ReclaimedFiles)
	pending, err := metadata.PendingGCLooseRetirements(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 2)

	pack.SyncDir = syncDir
	report, err = GarbageCollect(t.Context(), metadata, blobs, GCOptions{})
	require.NoError(t, err)
	assert.Zero(t, report.ReclaimedFiles)
	pending, err = metadata.PendingGCLooseRetirements(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
}
