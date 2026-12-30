package mailbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/maintenance"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func hashBytes(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func mailboxFixture(t *testing.T, drivers ...docsqlite.Driver) *Service {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	s, err := store.Open(t.Context(), filepath.Join(dir, "docbank.db"), drivers...)
	require.NoError(t, err)
	return mailboxFixtureWithStore(t, s, dir)
}

func mailboxFixtureWithStore(t *testing.T, s *store.Store, dir string) *Service {
	t.Helper()
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	b, err := blob.NewWithOptions(store.NewPackCatalog(s), filepath.Join(dir, "blobs"), blob.ManagedOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	return &Service{Store: s, Blobs: b, Spool: dir}
}
func TestContainerVerifiesPayloadBeforeSealAndRandomAccess(t *testing.T) {
	checkContainerVerifiesPayloadBeforeSealAndRandomAccess(t, mailboxFixture(t))
}

func checkContainerVerifiesPayloadBeforeSealAndRandomAccess(t *testing.T, f *Service) {
	t.Helper()
	ctx := t.Context()
	raw := []byte("synthetic mailbox source")
	req := productionstore.MailboxContainerRequest{ID: "container", Owner: "one", SHA256: hashBytes(raw), Size: int64(len(raw)), Format: "mbox"}
	_, err := f.Store.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	err = f.UploadChunk(ctx, "one", req.ID, 0, req.SHA256, req.Size, bytes.NewReader([]byte("wrong")))
	require.Error(t, err)
	c, err := f.Store.MailboxContainer(ctx, "one", req.ID)
	require.NoError(t, err)
	require.Empty(t, c.Chunks)
	require.NoError(t, f.UploadChunk(ctx, "one", req.ID, 0, req.SHA256, req.Size, bytes.NewReader(raw)))
	c, err = f.Seal(ctx, "one", req.ID)
	require.NoError(t, err)
	r, err := f.ReaderAt(ctx, c)
	require.NoError(t, err)
	small := make([]byte, 4)
	n, err := r.ReadAt(small, 10)
	require.NoError(t, err)
	require.Equal(t, 4, n)
	require.Equal(t, "mail", string(small))
	n, err = r.ReadAt(small, req.Size-2)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 2, n)
	_, err = r.ReadAt(small, -1)
	require.Error(t, err)
	c.SHA256 = hashBytes([]byte("changed"))
	_, err = f.ReaderAt(ctx, c)
	require.Error(t, err)
}

func TestAbandonedMailboxChunksAreCollected(t *testing.T) {
	for _, mode := range []string{"mismatch", "abort", "expire"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := mailboxFixture(t)
				ctx := t.Context()
				raw := []byte("synthetic abandoned chunk")
				c := productionstore.MailboxContainerRequest{ID: "container", Owner: "one", SHA256: hashBytes(raw), Size: int64(len(raw)), Format: "mbox"}
				_, err := f.Store.BeginMailboxContainer(ctx, c)
				require.NoError(t, err)
				declared := c.SHA256
				if mode == "mismatch" {
					declared = hashBytes([]byte("different declaration"))
				}
				err = f.UploadChunk(ctx, c.Owner, c.ID, 0, declared, c.Size, bytes.NewReader(raw))
				if mode == "mismatch" {
					require.ErrorIs(t, err, corestore.ErrMailboxConflict)
				} else {
					require.NoError(t, err)
					if mode == "abort" {
						require.NoError(t, f.Store.AbortMailboxContainer(ctx, c.Owner, c.ID))
					} else {
						time.Sleep(25 * time.Hour)
						require.NoError(t, f.Store.CleanupMailboxContainers(ctx))
					}
				}
				var report maintenance.GCReport
				require.NoError(t, f.Blobs.WithMaintenance(ctx, func() error {
					report, err = maintenance.GarbageCollect(ctx, f.Store, f.Blobs, maintenance.GCOptions{})
					return err
				}))
				require.Equal(t, 1, report.RemovedBlobs)
				physical, err := f.Blobs.ListDetailed(t.Context())
				require.NoError(t, err)
				require.NotContains(t, physical, c.SHA256)
			})
		})
	}
}

func TestAbortedMailboxUploadPreservesSharedBlob(t *testing.T) {
	for _, retainedBy := range []string{"upload", "rendition"} {
		t.Run(retainedBy, func(t *testing.T) {
			f := mailboxFixture(t)
			ctx := t.Context()
			raw := []byte("synthetic shared chunk")
			c := productionstore.MailboxContainerRequest{ID: "retained", Owner: "one", SHA256: hashBytes(raw), Size: int64(len(raw)), Format: "mbox"}
			if retainedBy == "upload" {
				_, err := f.Store.BeginMailboxContainer(ctx, c)
				require.NoError(t, err)
				require.NoError(t, f.UploadChunk(ctx, c.Owner, c.ID, 0, c.SHA256, c.Size, bytes.NewReader(raw)))
			} else {
				require.NoError(t, f.Blobs.WithMutation(ctx, func() error {
					written, err := f.Blobs.WriteDetailedContext(ctx, bytes.NewReader(raw))
					if err != nil {
						return err
					}
					encoding, err := written.EncodingName()
					if err != nil {
						return err
					}
					return f.Store.RecordRenditionBlob(ctx, written.Hash, written.Size, corestore.BlobPhysical{
						Encoding: encoding, StoredBytes: written.StoredSize, PackEligible: written.PackEligible, Created: written.Created,
					})
				}))
			}
			c.ID = "aborted"
			_, err := f.Store.BeginMailboxContainer(ctx, c)
			require.NoError(t, err)
			require.NoError(t, f.UploadChunk(ctx, c.Owner, c.ID, 0, c.SHA256, c.Size, bytes.NewReader(raw)))
			require.NoError(t, f.Store.AbortMailboxContainer(ctx, c.Owner, c.ID))
			var report maintenance.GCReport
			require.NoError(t, f.Blobs.WithMaintenance(ctx, func() error {
				report, err = maintenance.GarbageCollect(ctx, f.Store, f.Blobs, maintenance.GCOptions{})
				return err
			}))
			require.Zero(t, report.RemovedBlobs)
			reader, _, err := f.Blobs.OpenStreamContext(ctx, c.SHA256)
			require.NoError(t, err)
			got, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.NoError(t, reader.Close())
			require.Equal(t, raw, got)
		})
	}
}

func TestStageMessageStoresAllBatches(t *testing.T) {
	f := mailboxFixture(t)
	ctx := t.Context()
	var msg bytes.Buffer
	msg.WriteString("Subject: Many attachments\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n")
	for i := range 10 {
		fmt.Fprintf(&msg, "--m\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=sample.bin\r\n\r\nAttachment %d\r\n", i)
	}
	msg.WriteString("--m--\r\n")
	raw := msg.Bytes()
	request := productionstore.MailboxTransferRequest{SHA256: hashBytes(raw), Size: int64(len(raw))}
	decoded, err := emailmime.Decode(ctx, request.SHA256, request.Size, bytes.NewReader(raw), f.Spool)
	require.NoError(t, err)
	defer func() { require.NoError(t, decoded.Close()) }()
	hashes := map[string]bool{request.SHA256: true}
	var parts []photostore.EmailPartArtifactRecord
	for _, a := range decoded.Artifacts() {
		hashes[a.Reference.SHA256] = true
		parts = append(parts, photostore.EmailPartArtifactRecord{PartPath: a.PartPath, Role: string(a.Reference.Role), BlobSHA256: a.Reference.SHA256, Size: a.Reference.Size})
	}
	require.Greater(t, len(hashes), 8)
	require.NoError(t, f.Blobs.WithMutation(ctx, func() error {
		return f.stageMessage(ctx, bytes.NewReader(raw), decoded, request, parts)
	}))
	for hash := range hashes {
		_, err := f.Store.HeldPhysical(ctx, hash)
		require.NoError(t, err, hash)
	}
}

func TestStageMessageRecordsSiblingAfterWriteFailure(t *testing.T) {
	f := mailboxFixture(t)
	ctx := t.Context()
	raw := []byte("Subject: Synthetic failure\r\n\r\nBody.\r\n")
	request := productionstore.MailboxTransferRequest{SHA256: hashBytes(raw), Size: int64(len(raw))}
	decoded, err := emailmime.Decode(ctx, request.SHA256, request.Size, bytes.NewReader(raw), f.Spool)
	require.NoError(t, err)
	defer func() { require.NoError(t, decoded.Close()) }()
	a := decoded.Artifacts()[0]
	parts := []photostore.EmailPartArtifactRecord{
		{PartPath: a.PartPath, Role: "missing", BlobSHA256: hashBytes([]byte("missing"))},
		{PartPath: a.PartPath, Role: string(a.Reference.Role), BlobSHA256: a.Reference.SHA256, Size: a.Reference.Size},
	}
	err = f.Blobs.WithMutation(ctx, func() error {
		return f.stageMessage(ctx, iotest.ErrReader(io.ErrUnexpectedEOF), decoded, request, parts)
	})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, err = f.Store.HeldPhysical(ctx, a.Reference.SHA256)
	require.NoError(t, err)
}

func TestFailedMailboxTransferIsCollected(t *testing.T) {
	checkFailedMailboxTransferIsCollected(t, mailboxFixture(t))
}

func checkFailedMailboxTransferIsCollected(t *testing.T, f *Service) {
	t.Helper()
	ctx := t.Context()
	// Repeated attachments must remain collectible after staging.
	const attachment = "--m\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=sample.bin\r\n\r\nRepeated bytes.\r\n"
	raw := []byte("Subject: Synthetic failure\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n" + strings.Repeat(attachment, 10) + "--m--\r\n")
	_, err := f.Transfer(ctx, "one", productionstore.MailboxTransferRequest{
		ArchiveID: "unregistered", Reference: "message-1", SHA256: hashBytes(raw), Size: int64(len(raw)),
		Settings: "synthetic", DestinationID: f.Store.RootID(), Name: "message.eml",
	}, bytes.NewReader(raw))
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.NoError(t, f.Blobs.WithMaintenance(ctx, func() error {
		_, err := maintenance.GarbageCollect(ctx, f.Store, f.Blobs, maintenance.GCOptions{})
		return err
	}))
	physical, err := f.Blobs.ListDetailed(t.Context())
	require.NoError(t, err)
	require.Empty(t, physical)
}
