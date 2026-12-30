package corestore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
)

func TestCreateFile(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	f := storetest.MustFile(t, s, s.RootID(), "report.pdf", storetest.FakeHash("a1"), 1234, "application/pdf")
	assert.Equal(t, "file", f.Kind)
	assert.Equal(t, storetest.FakeHash("a1"), f.BlobHash)
	assert.Equal(t, int64(1234), f.Size)
	assert.Equal(t, "application/pdf", f.MimeType)
	require.NoError(t, corestore.ValidateUUIDv4(f.CurrentVersionID))
	versions, total, err := s.ContentVersions(ctx, f.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, versions, 1)
	assert.Equal(t, f.CurrentVersionID, versions[0].ID)
	assert.Equal(t, f.BlobHash, versions[0].BlobHash)
	assert.Equal(t, int64(1), versions[0].NodeRevision)
	assert.Equal(t, "content_create", versions[0].TransitionKind)
	require.NoError(t, corestore.ValidateUUIDv4(versions[0].IntroducedOperationID))
	_, err = s.DB.ExecContext(t.Context(), `UPDATE content_versions SET transition_kind='content_replace' WHERE version_id=?`,
		f.CurrentVersionID)
	require.Error(t, err, "revision one must remain the content_create transition")

	// Blob row exists.
	var size int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT size FROM blobs WHERE hash = ?`, storetest.FakeHash("a1")).Scan(&size))
	assert.Equal(t, int64(1234), size)

	// Collision is strict.
	_, err = s.CreateFile(ctx, s.RootID(), "report.pdf", storetest.FakeHash("b2"), 99, "application/pdf")
	require.ErrorIs(t, err, corestore.ErrExists)

	// Same blob twice under different names: one blob row, two nodes.
	copyNode := storetest.MustFile(t, s, s.RootID(), "copy.pdf", storetest.FakeHash("a1"), 1234, "application/pdf")
	assert.NotEqual(t, f.CurrentVersionID, copyNode.CurrentVersionID,
		"deduplicated bytes still belong to distinct document versions")
	var blobCount int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM blobs`).Scan(&blobCount))
	assert.Equal(t, 1, blobCount)
}

func TestCreateFileRejectsBlobSizeMismatch(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("a1"), 10, "text/plain")

	_, err := s.CreateFile(ctx, s.RootID(), "b.txt", storetest.FakeHash("a1"), 11, "text/plain")
	require.ErrorContains(t, err, "does not match")
}

func TestCreateFileRejectsFileParent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	f := storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("a1"), 1, "text/plain")
	_, err := s.CreateFile(ctx, f.ID, "b.txt", storetest.FakeHash("b2"), 1, "text/plain")
	assert.ErrorIs(t, err, corestore.ErrNotDir)
}

func TestCurrentVersionMustBelongToItsNode(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", storetest.FakeHash("a1"), 1, "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", storetest.FakeHash("b2"), 1, "text/plain")

	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, updateErr := tx.ExecContext(t.Context(), `UPDATE nodes SET current_version_id = ? WHERE id = ?`,
			second.CurrentVersionID, first.ID)
		return updateErr
	})
	require.Error(t, err)

	unchanged := storetest.MustNode(t, s, first.ID)
	assert.Equal(t, first.CurrentVersionID, unchanged.CurrentVersionID)
}

func TestReplaceContentCreatesImmutableHead(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	created := storetest.MustFile(t, s, s.RootID(), "report.txt", storetest.FakeHash("a1"), 3, "text/plain")

	updated, replacement := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.FakeHash("b2"), 4, "text/markdown")
	assert.Equal(t, created.ID, updated.ID)
	assert.Equal(t, created.Revision+1, updated.Revision)
	assert.Equal(t, replacement.ID, updated.CurrentVersionID)
	assert.Equal(t, storetest.FakeHash("b2"), updated.BlobHash)
	assert.Equal(t, int64(4), updated.Size)
	assert.Equal(t, "text/markdown", updated.MimeType)
	assert.Equal(t, updated.Revision, replacement.NodeRevision)
	assert.Equal(t, "content_replace", replacement.TransitionKind)
	assert.Nil(t, replacement.SourceVersionID)
	require.NoError(t, corestore.ValidateUUIDv4(replacement.ID))
	require.NoError(t, corestore.ValidateUUIDv4(replacement.IntroducedOperationID))

	versions, total, err := s.ContentVersions(ctx, created.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, versions, 2)
	assert.Equal(t, replacement.ID, versions[0].ID)
	assert.Equal(t, created.CurrentVersionID, versions[1].ID)
	assert.Equal(t, storetest.FakeHash("a1"), versions[1].BlobHash,
		"replacement must retain the prior immutable version")

	// Replacing with the same bytes is still an explicit versioned mutation;
	// storage deduplicates the blob while history records the operation.
	sameBytes, sameVersion := storetest.MustReplace(t, s, updated.ID, updated.Revision, updated.BlobHash, updated.Size, updated.MimeType)
	assert.NotEqual(t, replacement.ID, sameVersion.ID)
	assert.Equal(t, replacement.BlobHash, sameVersion.BlobHash)
	assert.Equal(t, updated.Revision+1, sameBytes.Revision)
	var blobCount int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM blobs`).Scan(&blobCount))
	assert.Equal(t, 2, blobCount)
}

func TestReplaceContentRejectsInvalidTargetAndStaleRevision(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	file := storetest.MustFile(t, s, s.RootID(), "report.txt", storetest.FakeHash("a1"), 3, "text/plain")
	dir := storetest.MustDir(t, s, s.RootID(), "folder")

	_, _, err := s.ReplaceContent(ctx, file.ID, file.Revision+1, storetest.FakeHash("b2"), 4, "text/plain")
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, _, err = s.ReplaceContent(ctx, dir.ID, dir.Revision, storetest.FakeHash("b2"), 4, "text/plain")
	require.ErrorIs(t, err, corestore.ErrNotFile)
	trashed := storetest.MustTrash(t, s, file.ID, file.Revision)
	_, _, err = s.ReplaceContent(ctx, trashed.ID, trashed.Revision, storetest.FakeHash("b2"), 4, "text/plain")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	versions, total, err := s.ContentVersions(ctx, file.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, versions, 1)
	assert.Equal(t, file.CurrentVersionID, versions[0].ID)
	var candidateBlobs int
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM blobs WHERE hash = ?`, storetest.FakeHash("b2")).Scan(&candidateBlobs))
	assert.Zero(t, candidateBlobs, "failed replacements must not grant blob authority")
}

func TestRevertContentCreatesNewHeadFromPriorAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	created := storetest.MustFile(t, s, s.RootID(), "report.txt", storetest.FakeHash("a1"), 3, "text/plain")
	replaced, replacement := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.FakeHash("b2"), 4, "text/markdown")

	reverted, revertVersion, source, err := s.RevertContent(
		ctx, created.ID, replaced.Revision, created.CurrentVersionID,
	)
	require.NoError(t, err)
	assert.Equal(t, created.CurrentVersionID, source.ID)
	assert.Equal(t, created.BlobHash, revertVersion.BlobHash)
	assert.Equal(t, created.Size, revertVersion.Size)
	assert.Equal(t, created.MimeType, revertVersion.MimeType)
	assert.Equal(t, "content_revert", revertVersion.TransitionKind)
	require.NotNil(t, revertVersion.SourceVersionID)
	assert.Equal(t, source.ID, *revertVersion.SourceVersionID)
	assert.Equal(t, revertVersion.ID, reverted.CurrentVersionID)
	assert.Equal(t, replaced.Revision+1, reverted.Revision)

	// Repeating the same historical choice is another explicit operation. The
	// current reversion row is distinct from its immutable source identity.
	repeated, repeatedVersion, _, err := s.RevertContent(
		ctx, created.ID, reverted.Revision, created.CurrentVersionID,
	)
	require.NoError(t, err)
	assert.NotEqual(t, revertVersion.ID, repeatedVersion.ID)
	assert.Equal(t, created.BlobHash, repeatedVersion.BlobHash)
	assert.Equal(t, reverted.Revision+1, repeated.Revision)

	versions, total, err := s.ContentVersions(ctx, created.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 4, total)
	require.Len(t, versions, 4)
	assert.Equal(t, repeatedVersion.ID, versions[0].ID)
	assert.Equal(t, revertVersion.ID, versions[1].ID)
	assert.Equal(t, replacement.ID, versions[2].ID)
	assert.Equal(t, created.CurrentVersionID, versions[3].ID)
	var blobCount int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM blobs`).Scan(&blobCount))
	assert.Equal(t, 2, blobCount, "reversion must not create or copy a blob")
}

func TestRevertContentAcceptsSecondaryOnlyAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	oldHash := storetest.FakeHash("a2")
	created := storetest.MustFile(t, s, s.RootID(), "report.txt", oldHash, 3, "text/plain")
	replaced, _ := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.FakeHash("b3"), 4, "text/markdown")
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES(?,?,?,'loose','raw',3,1)`,
		oldHash, secondary.ID, "30000000-0000-4000-8000-000000000001",
	)
	storetest.MustExec(t, s.DB, `DELETE FROM blob_locations WHERE blob_hash=? AND store_id=?`,
		oldHash, s.PrimaryStoreID,
	)

	reverted, version, _, err := s.RevertContent(
		ctx, created.ID, replaced.Revision, created.CurrentVersionID,
	)
	require.NoError(t, err)
	assert.Equal(t, oldHash, reverted.BlobHash)
	assert.Equal(t, oldHash, version.BlobHash)
}

func TestEnsureBlobTxAdoptsVerifiedPrimaryForSecondaryOnlyBlob(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("a3")
	storetest.MustFile(t, s, s.RootID(), "report.txt", hash, 3, "text/plain")
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES(?,?,?,'loose','raw',3,1)`,
		hash, secondary.ID, "30000000-0000-4000-8000-000000000002",
	)
	storetest.MustExec(t, s.DB, `DELETE FROM blob_locations WHERE blob_hash=? AND store_id=?`,
		hash, s.PrimaryStoreID,
	)

	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, hash, 3, corestore.BlobPhysical{
			Encoding: corestore.LooseEncodingRaw, StoredBytes: 3,
			PackEligible: true, Created: true,
		})
	})
	require.NoError(t, err)
	resolution, err := s.ResolveBlobLocations(ctx, packstore.Hash(hash))
	require.NoError(t, err)
	require.Len(t, resolution.Candidates, 2)
	assert.Equal(t, packstore.StoreID(s.PrimaryStoreID), resolution.Candidates[0].StoreID)
}

func TestEnsureBlobTxPreservesSecondaryAuthorityForDeduplicatedPrimary(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("a4")
	storetest.MustFile(t, s, s.RootID(), "report.txt", hash, 3, "text/plain")
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES(?,?,?,'loose','raw',3,1)`,
		hash, secondary.ID, "30000000-0000-4000-8000-000000000003",
	)
	storetest.MustExec(t, s.DB, `DELETE FROM blob_locations WHERE blob_hash=? AND store_id=?`,
		hash, s.PrimaryStoreID,
	)

	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, hash, 3, corestore.BlobPhysical{
			Encoding: corestore.LooseEncodingRaw, StoredBytes: 3,
			PackEligible: true, Created: false,
		})
	})
	require.NoError(t, err)
	resolution, err := s.ResolveBlobLocations(ctx, packstore.Hash(hash))
	require.NoError(t, err)
	require.Len(t, resolution.Candidates, 1)
	assert.Equal(t, packstore.StoreID(secondary.ID), resolution.Candidates[0].StoreID)
}

func TestReplaceContentReceiptAcceptsDeduplicatedSecondaryAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	target := storetest.MustFile(t, s, s.RootID(), "target.txt", storetest.FakeHash("a5"), 3, "text/plain")
	remoteHash := storetest.FakeHash("b5")
	storetest.MustFile(t, s, s.RootID(), "remote.txt", remoteHash, 4, "text/plain")
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES(?,?,?,'loose','raw',4,1)`,
		remoteHash, secondary.ID, "30000000-0000-4000-8000-000000000004",
	)
	storetest.MustExec(t, s.DB, `DELETE FROM blob_locations WHERE blob_hash=? AND store_id=?`,
		remoteHash, s.PrimaryStoreID,
	)

	receipt, err := s.ReplaceContentWithReceipt(
		ctx, target.ID, target.Revision, remoteHash, 4, "text/plain",
		corestore.BlobPhysical{
			Encoding: corestore.LooseEncodingRaw, StoredBytes: 4,
			PackEligible: true, Created: false,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, remoteHash, receipt.Node.BlobHash)
	assert.Equal(t, corestore.PhysicalContent{
		Kind: "loose", Encoding: corestore.LooseEncodingRaw,
		LogicalBytes: 4, StoredBytes: 4, PackEligible: true,
	}, receipt.Physical)
}

func TestEnsureBlobTxRetiresDeadPackMappingBeforeLooseReingest(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("a5")
	packID := pack.NewPackID()
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_packs(
			store_id,pack_id,entry_count,stored_bytes,created_at
		) VALUES(?,?,1,32,?)`,
		s.PrimaryStoreID, packID, corestore.NowRFC3339(),
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_pack_entries(
			blob_hash,store_id,pack_id,pack_offset,stored_len,raw_len,flags,crc32c
		) VALUES(?,?,?,?,3,3,0,0)`,
		hash, s.PrimaryStoreID, packID, pack.MinEntryOffset,
	)

	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, hash, 3, corestore.BlobPhysical{
			Encoding: corestore.LooseEncodingRaw, StoredBytes: 3,
			PackEligible: true, Created: true,
		})
	})
	require.NoError(t, err)
	var mappings int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM blob_pack_entries
		WHERE blob_hash=? AND store_id=?`,
		hash, s.PrimaryStoreID,
	).Scan(&mappings))
	assert.Zero(t, mappings)
	physical, err := s.PhysicalContent(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, "loose", physical.Kind)
}

func TestRevertContentRejectsInvalidSourceAndTarget(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", storetest.FakeHash("a1"), 3, "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", storetest.FakeHash("b2"), 4, "text/plain")
	dir := storetest.MustDir(t, s, s.RootID(), "folder")

	rejectedNode, rejectedVersion, rejectedSource, err := s.RevertContent(
		ctx, first.ID, first.Revision, first.CurrentVersionID,
	)
	require.ErrorIs(t, err, corestore.ErrVersionAlreadyCurrent)
	assert.Equal(t, corestore.Node{}, rejectedNode)
	assert.Equal(t, corestore.ContentVersion{}, rejectedVersion)
	assert.Equal(t, corestore.ContentVersion{}, rejectedSource)
	wrongNode, wrongVersion, wrongSource, err := s.RevertContent(
		ctx, first.ID, first.Revision, second.CurrentVersionID,
	)
	require.ErrorIs(t, err, corestore.ErrVersionNodeMismatch)
	assert.Equal(t, corestore.Node{}, wrongNode)
	assert.Equal(t, corestore.ContentVersion{}, wrongVersion)
	assert.Equal(t, corestore.ContentVersion{}, wrongSource)
	staleNode, staleVersion, staleSource, err := s.RevertContent(
		ctx, first.ID, first.Revision+1, second.CurrentVersionID,
	)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	assert.Equal(t, corestore.Node{}, staleNode)
	assert.Equal(t, corestore.ContentVersion{}, staleVersion)
	assert.Equal(t, corestore.ContentVersion{}, staleSource)
	dirNode, dirVersion, dirSource, err := s.RevertContent(
		ctx, dir.ID, dir.Revision, first.CurrentVersionID,
	)
	require.ErrorIs(t, err, corestore.ErrNotFile)
	assert.Equal(t, corestore.Node{}, dirNode)
	assert.Equal(t, corestore.ContentVersion{}, dirVersion)
	assert.Equal(t, corestore.ContentVersion{}, dirSource)
	missingNode, missingVersion, missingSource, err := s.RevertContent(ctx, first.ID, first.Revision,
		"11111111-1111-4111-8111-111111111111")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	assert.Equal(t, corestore.Node{}, missingNode)
	assert.Equal(t, corestore.ContentVersion{}, missingVersion)
	assert.Equal(t, corestore.ContentVersion{}, missingSource)

	versions, total, err := s.ContentVersions(ctx, first.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, versions, 1)
}

func TestContentVersionsRequiresBoundedPage(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	file := storetest.MustFile(t, s, s.RootID(), "bounded.txt", storetest.FakeHash("a1"), 1, "text/plain")

	_, _, err := s.ContentVersions(t.Context(), file.ID, 0, 0)
	require.ErrorContains(t, err, "between 1 and 1000")
	_, _, err = s.ContentVersions(t.Context(), file.ID, 1001, 0)
	require.ErrorContains(t, err, "between 1 and 1000")
	_, _, err = s.ContentVersions(t.Context(), file.ID, 1, -1)
	require.ErrorContains(t, err, "must not be negative")
	versions, total, err := s.ContentVersions(t.Context(), file.ID, 1, 1)
	require.NoError(t, err)
	assert.Empty(t, versions)
	assert.Equal(t, 1, total, "an exhausted page still reports its snapshot's total")
	_, _, err = s.ContentVersions(t.Context(), s.RootID(), 1, 0)
	require.ErrorIs(t, err, corestore.ErrNotFile)
	_, _, err = s.ContentVersions(t.Context(), file.ID+1000, 1, 0)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
