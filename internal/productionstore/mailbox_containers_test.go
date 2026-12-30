package productionstore_test

import (
	"bytes"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/storetest"
)

// An authenticated upload cannot replace accepted bytes, evade its absolute
// lifetime or seal a source with missing ordered chunks.
func TestMailboxContainerSessions(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	req := productionstore.MailboxContainerRequest{ID: "container-one", Owner: "owner-one", SHA256: storetest.FakeHash("aa"), Size: 3, Format: "mbox"}
	c, err := s.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "uploading", c.State)
	_, err = s.MailboxContainer(ctx, "other-owner", c.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.SealMailboxContainer(ctx, req.Owner, req.ID, req.SHA256, 3)
	require.Error(t, err)
	require.NoError(t, s.RecordRenditionBlob(ctx, req.SHA256, 3, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 3, PackEligible: true, Created: true}))
	require.NoError(t, s.PutMailboxChunk(ctx, req.Owner, req.ID, productionstore.MailboxChunk{Index: 0, SHA256: req.SHA256, Size: 3}))
	require.NoError(t, s.PutMailboxChunk(ctx, req.Owner, req.ID, productionstore.MailboxChunk{Index: 0, SHA256: req.SHA256, Size: 3}))
	require.Error(t, s.PutMailboxChunk(ctx, req.Owner, req.ID, productionstore.MailboxChunk{Index: 0, SHA256: storetest.FakeHash("bb"), Size: 3}))
	sealed, err := s.SealMailboxContainer(ctx, req.Owner, req.ID, req.SHA256, 3)
	require.NoError(t, err)
	require.Equal(t, "sealed", sealed.State)
	require.Len(t, sealed.Chunks, 1)
	require.Error(t, s.AbortMailboxContainer(ctx, req.Owner, req.ID))
	storetest.MustExec(t, s.DB, `UPDATE mailbox_containers SET created_at=?`, time.Now().Add(-48*time.Hour).UTC().Format(corestore.TimestampLayout))
	require.NoError(t, s.CleanupMailboxContainers(ctx))
	_, err = s.MailboxContainer(ctx, req.Owner, req.ID)
	require.NoError(t, err)
	var backup bytes.Buffer
	snapshot, err := s.BeginMetadataSnapshot(ctx)
	require.NoError(t, err)
	require.NoError(t, snapshot.ExportBackup(ctx, &backup))
	require.NoError(t, snapshot.Close())
	restored := storetest.RestoreMetadata(t, backup.Bytes())
	got, err := restored.MailboxContainer(ctx, req.Owner, req.ID)
	require.NoError(t, err)
	require.Equal(t, sealed.Chunks, got.Chunks)
	require.NoError(t, restored.ValidateMetadata(ctx))
}

// Unknown persisted policy values must be rejected by reads and integrity
// validation, not hidden by the query that exports only sealed containers.
func TestMailboxContainerPolicyValidationWithoutSchemaEnums(t *testing.T) {
	t.Parallel()
	for _, update := range []string{
		`UPDATE mailbox_containers SET state='unsupported-state'`,
		`UPDATE mailbox_containers SET format='unsupported-format'`,
		`UPDATE mailbox_containers SET size=274877906945`,
		`UPDATE mailbox_chunks SET chunk_index=4096`,
		`UPDATE mailbox_chunks SET size=67108865`,
	} {
		t.Run(update, func(t *testing.T) {
			s := storetest.New(t)
			request := productionstore.MailboxContainerRequest{ID: "synthetic-policy", Owner: "owner", SHA256: storetest.FakeHash("aa"), Size: 1, Format: "mbox"}
			_, err := s.BeginMailboxContainer(t.Context(), request)
			require.NoError(t, err)
			require.NoError(t, s.RecordRenditionBlob(t.Context(), request.SHA256, 1, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 1, PackEligible: true, Created: true}))
			require.NoError(t, s.PutMailboxChunk(t.Context(), request.Owner, request.ID, productionstore.MailboxChunk{Index: 0, SHA256: request.SHA256, Size: 1}))
			storetest.MustExec(t, s.DB, update)
			_, err = s.MailboxContainer(t.Context(), request.Owner, request.ID)
			require.ErrorIs(t, err, productionstore.ErrMailboxInvalid)
			require.ErrorIs(t, s.ValidateMetadata(t.Context()), productionstore.ErrMailboxInvalid)
		})
	}
}

func TestMailboxContainerMaximumOrderedManifest(t *testing.T) {
	t.Parallel()
	const maxChunks = 16
	s := storetest.New(t)
	s.MailboxMaxChunks = maxChunks
	ctx := t.Context()
	totalSize := int64(maxChunks) * productionstore.MailboxChunkBytes
	c := productionstore.MailboxContainerRequest{ID: "maximum", Owner: "one", SHA256: storetest.FakeHash("aa"), Size: totalSize, Format: "zip"}
	_, err := s.BeginMailboxContainer(ctx, c)
	require.NoError(t, err)
	hash := storetest.FakeHash("bb")
	require.NoError(t, s.RecordRenditionBlob(ctx, hash, productionstore.MailboxChunkBytes, corestore.BlobPhysical{Encoding: "raw", StoredBytes: productionstore.MailboxChunkBytes, PackEligible: true, Created: true}))
	// Seed a catalog-only repeated-chunk boundary fixture, not physical bytes.
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		statement, err := tx.PrepareContext(ctx, `INSERT INTO mailbox_chunks(container_id,chunk_index,blob_hash,size) VALUES(?,?,?,?)`)
		if err != nil {
			return err
		}
		defer func() { _ = statement.Close() }()
		for index := range maxChunks - 1 {
			if _, err = statement.ExecContext(ctx, c.ID, index, hash, productionstore.MailboxChunkBytes); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, s.PutMailboxChunk(ctx, c.Owner, c.ID, productionstore.MailboxChunk{Index: maxChunks - 1, SHA256: hash, Size: productionstore.MailboxChunkBytes}))
	sealed, err := s.SealMailboxContainer(ctx, c.Owner, c.ID, c.SHA256, c.Size)
	require.NoError(t, err)
	require.Len(t, sealed.Chunks, maxChunks)
	require.Equal(t, totalSize, sealed.Size)
	out := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, out)
	got, err := restored.MailboxContainer(ctx, c.Owner, c.ID)
	require.NoError(t, err)
	require.Equal(t, sealed.ManifestSHA256, got.ManifestSHA256)

	// One byte past the maximum needs a chunk at index maxChunks. The byte
	// layout accepts that chunk, so only the chunk-count limit rejects it.
	over := productionstore.MailboxContainerRequest{ID: "over", Owner: "one", SHA256: storetest.FakeHash("cc"), Size: totalSize + 1, Format: "zip"}
	_, err = s.BeginMailboxContainer(ctx, over)
	require.NoError(t, err)
	tail := storetest.FakeHash("dd")
	require.NoError(t, s.RecordRenditionBlob(ctx, tail, 1, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 1, PackEligible: true, Created: true}))
	require.ErrorIs(t, s.PutMailboxChunk(ctx, over.Owner, over.ID, productionstore.MailboxChunk{Index: maxChunks, SHA256: tail, Size: 1}), productionstore.ErrMailboxInvalid)
}

func TestMailboxContainerQuotaExpiryAndCapacity(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	req := productionstore.MailboxContainerRequest{ID: "a", Owner: "one", SHA256: storetest.FakeHash("aa"), Size: 256 << 30, Format: "zip"}
	_, err := s.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	req.ID = "b"
	_, err = s.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	req.ID = "c"
	_, err = s.BeginMailboxContainer(ctx, req)
	require.ErrorIs(t, err, productionstore.ErrMailboxLimit)
	require.ErrorContains(t, err, `"a"`)
	require.ErrorContains(t, err, `"b"`)
	other := productionstore.MailboxContainerRequest{ID: "other", Owner: "two", SHA256: storetest.FakeHash("bb"), Size: 1, Format: "mbox"}
	_, err = s.BeginMailboxContainer(ctx, other)
	require.NoError(t, err)
	listed := func() []string {
		t.Helper()
		uploads, err := s.UnfinishedMailboxContainers(ctx, "one")
		require.NoError(t, err)
		ids := []string{}
		for _, upload := range uploads {
			ids = append(ids, upload.ID)
		}
		return ids
	}
	require.ElementsMatch(t, []string{"a", "b"}, listed())
	require.NoError(t, s.AbortMailboxContainer(ctx, "one", "a"))
	_, err = s.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE mailbox_containers SET created_at=?`, time.Now().Add(-25*time.Hour).UTC().Format(corestore.TimestampLayout))
	_, err = s.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	require.Equal(t, []string{"c"}, listed())
	sealed := productionstore.MailboxContainerRequest{ID: "sealed", Owner: "one", SHA256: storetest.FakeHash("cc"), Size: 1, Format: "mbox"}
	_, err = s.BeginMailboxContainer(ctx, sealed)
	require.NoError(t, err)
	require.NoError(t, s.RecordRenditionBlob(ctx, sealed.SHA256, 1, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 1, PackEligible: true, Created: true}))
	require.NoError(t, s.PutMailboxChunk(ctx, sealed.Owner, sealed.ID, productionstore.MailboxChunk{Index: 0, SHA256: sealed.SHA256, Size: 1}))
	_, err = s.SealMailboxContainer(ctx, sealed.Owner, sealed.ID, sealed.SHA256, 1)
	require.NoError(t, err)
	require.Equal(t, []string{"c"}, listed())
	storetest.MustExec(t, s.DB, `UPDATE mailbox_containers SET created_at=? WHERE id='c'`, time.Now().Add(-25*time.Hour).UTC().Format(corestore.TimestampLayout))
	require.Empty(t, listed())
	req.ID = "d"
	req.Size++
	_, err = s.BeginMailboxContainer(ctx, req)
	require.Error(t, err)
	require.NoError(t, s.AbortMailboxContainer(ctx, "one", "c"))
}

// URL normalization strips "." and ".." path segments, so an upload created
// under either ID could never be discarded.
func TestMailboxContainerRefusesDotSegmentIDs(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for _, id := range []string{".", ".."} {
		_, err := s.BeginMailboxContainer(t.Context(), productionstore.MailboxContainerRequest{ID: id, Owner: "owner", SHA256: storetest.FakeHash("aa"), Size: 3, Format: "mbox"})
		require.ErrorIs(t, err, productionstore.ErrMailboxInvalid, "ID %q", id)
	}
}
