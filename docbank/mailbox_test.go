package docbank

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
	"io"
	"path/filepath"
	"testing"
	"testing/synctest"
)

func TestVaultMailboxTransferRevisionAndTombstone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	v, err := New(ctx, Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, v.Close()) })
	require.NoError(t, v.RegisterMailboxArchive(ctx, "synthetic-export", "Explicit exported email"))
	raw := []byte("Subject: First\nContent-Type: text/plain\n\nSynthetic body.\n")
	h := sha256.Sum256(raw)
	request := MailboxTransferRequest{ArchiveID: "synthetic-export", Reference: "message-one", SHA256: hex.EncodeToString(h[:]), Size: int64(len(raw)), Settings: "mime-v1", DestinationID: v.metadata.RootID(), Name: "message.eml"}
	first, err := v.TransferEML(ctx, request, bytes.NewReader(raw))
	require.NoError(t, err)
	retry, err := v.TransferEML(ctx, request, bytes.NewReader(raw))
	require.NoError(t, err)
	require.Equal(t, first, retry)
	changed := []byte("Subject: Second\nContent-Type: text/plain\n\nChanged synthetic body.\n")
	h = sha256.Sum256(changed)
	request.SHA256 = hex.EncodeToString(h[:])
	request.Size = int64(len(changed))
	_, err = v.TransferEML(ctx, request, bytes.NewReader(changed))
	require.ErrorIs(t, err, ErrMailboxConflict)
	request.ExpectedRevision = &first.TargetRevision
	request.Name = "remapped.eml"
	_, err = v.TransferEML(ctx, request, bytes.NewReader(changed))
	require.ErrorIs(t, err, ErrMailboxConflict)
	request.Name = "message.eml"
	second, err := v.TransferEML(ctx, request, bytes.NewReader(changed))
	require.NoError(t, err)
	require.Equal(t, first.Target.NodeID, second.Target.NodeID)
	require.NotEqual(t, first.Target.VersionID, second.Target.VersionID)
	_, _, err = v.metadata.Trash(ctx, second.Target.NodeID, second.TargetRevision)
	require.NoError(t, err)
	tombstone, err := v.TransferEML(ctx, request, bytes.NewReader(changed))
	require.NoError(t, err)
	require.Equal(t, "tombstone", tombstone.Outcome)
	require.Equal(t, second.ID, tombstone.ID)
	require.NoError(t, v.metadata.ValidateMetadata(ctx))
}

func TestVaultMailboxTransferNewestReceiptSurvivesRestore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	v, err := New(ctx, Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, v.Close()) })
	const archive, reference = "synthetic-restore", "message-one"
	require.NoError(t, v.RegisterMailboxArchive(ctx, archive, "Synthetic restore order"))
	request := MailboxTransferRequest{ArchiveID: archive, Reference: reference, Settings: "mime-v1", DestinationID: v.metadata.RootID(), Name: "message.eml"}
	var newest MailboxTransferReceipt
	var largestID string
	for attempt := range 64 {
		raw := []byte(fmt.Sprintf("Subject: Revision %d\nContent-Type: text/plain\n\nSynthetic body %d.\n", attempt, attempt))
		digest := sha256.Sum256(raw)
		request.SHA256, request.Size = hex.EncodeToString(digest[:]), int64(len(raw))
		if attempt > 0 {
			request.ExpectedRevision = new(newest.TargetRevision)
		}
		newest, err = v.TransferEML(ctx, request, bytes.NewReader(raw))
		require.NoError(t, err)
		if newest.ID < largestID {
			break
		}
		largestID = newest.ID
	}
	require.Less(t, newest.ID, largestID, "the newest receipt must precede an older receipt in UUID order")
	var exported bytes.Buffer
	require.NoError(t, v.metadata.ExportMetadata(ctx, &exported))
	restored, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "restored.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportMetadata(ctx, &exported))
	for _, source := range []*store.Store{v.metadata, restored} {
		selected, err := source.MailboxTransfer(ctx, "vault:"+v.metadata.VaultID(), archive, reference)
		require.NoError(t, err)
		require.Equal(t, newest, selected)
	}
}

type blockingMailboxReader struct {
	reader  *bytes.Reader
	entered chan struct{}
	release chan struct{}
}

func (r *blockingMailboxReader) Read(p []byte) (int, error) {
	if r.entered != nil {
		entered := r.entered
		r.entered = nil
		close(entered)
		<-r.release
	}
	return r.reader.Read(p)
}

func TestVaultMailboxTransferAllowsConcurrentWrite(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		v, err := New(ctx, Config{Root: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, v.Close()) })
		require.NoError(t, v.RegisterMailboxArchive(ctx, "synthetic-export", "Synthetic export"))
		raw := []byte("Subject: Test\r\n\r\nSynthetic body")
		digest := sha256.Sum256(raw)
		request := MailboxTransferRequest{ArchiveID: "synthetic-export", Reference: "message-one", SHA256: hex.EncodeToString(digest[:]), Size: int64(len(raw)), Settings: "mime-v1", DestinationID: v.metadata.RootID(), Name: "message.eml"}
		entered, release := make(chan struct{}), make(chan struct{})
		reader := io.MultiReader(bytes.NewReader(raw[:10]), &blockingMailboxReader{reader: bytes.NewReader(raw[10:]), entered: entered, release: release})
		type result struct {
			receipt MailboxTransferReceipt
			err     error
		}
		transfer := make(chan result, 1)
		go func() { receipt, err := v.TransferEML(ctx, request, reader); transfer <- result{receipt, err} }()
		<-entered
		write := make(chan error, 1)
		go func() { _, err := v.MkdirPath(ctx, "/concurrent"); write <- err }()
		synctest.Wait()
		select {
		case err := <-write:
			require.NoError(t, err)
		default:
			close(release)
			<-transfer
			<-write
			t.Fatal("write waited for transfer input")
		}
		close(release)
		got := <-transfer
		require.NoError(t, got.err)
		require.NotEmpty(t, got.receipt.ID)
	})
}

func TestVaultMailboxTransferCanceledWaitingForPublication(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		v, err := New(ctx, Config{Root: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, v.Close()) })
		require.NoError(t, v.RegisterMailboxArchive(ctx, "synthetic-export", "Synthetic export"))
		raw := []byte("Subject: Test\r\n\r\nSynthetic body")
		digest := sha256.Sum256(raw)
		request := MailboxTransferRequest{ArchiveID: "synthetic-export", Reference: "message-one", SHA256: hex.EncodeToString(digest[:]), Size: int64(len(raw)), Settings: "mime-v1", DestinationID: v.metadata.RootID(), Name: "message.eml"}
		require.NoError(t, v.mutation.Lock(ctx))
		transferCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		entered, release := make(chan struct{}), make(chan struct{})
		close(release)
		reader := &blockingMailboxReader{reader: bytes.NewReader(raw), entered: entered, release: release}
		go func() { _, err := v.TransferEML(transferCtx, request, reader); done <- err }()
		<-entered
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		v.mutation.Unlock()
		_, err = v.metadata.MailboxTransfer(ctx, "vault:"+v.metadata.VaultID(), request.ArchiveID, request.Reference)
		require.ErrorIs(t, err, store.ErrNotFound)
		first, err := v.TransferEML(ctx, request, bytes.NewReader(raw))
		require.NoError(t, err)
		retry, err := v.TransferEML(ctx, request, bytes.NewReader(raw))
		require.NoError(t, err)
		require.Equal(t, first, retry)
	})
}

func TestVaultMailboxTransferConcurrentRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		v, err := New(ctx, Config{Root: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, v.Close()) })
		require.NoError(t, v.RegisterMailboxArchive(ctx, "synthetic-export", "Synthetic export"))
		raw := []byte("Subject: Test\r\n\r\nSynthetic body")
		digest := sha256.Sum256(raw)
		request := MailboxTransferRequest{ArchiveID: "synthetic-export", Reference: "message-one", SHA256: hex.EncodeToString(digest[:]), Size: int64(len(raw)), Settings: "mime-v1", DestinationID: v.metadata.RootID(), Name: "message.eml"}
		entered, release := make(chan struct{}), make(chan struct{})
		type result struct {
			receipt MailboxTransferReceipt
			err     error
		}
		first := make(chan result, 1)
		go func() {
			receipt, err := v.TransferEML(ctx, request, &blockingMailboxReader{reader: bytes.NewReader(raw), entered: entered, release: release})
			first <- result{receipt, err}
		}()
		<-entered
		second := make(chan result, 1)
		go func() {
			receipt, err := v.TransferEML(ctx, request, bytes.NewReader(raw))
			second <- result{receipt, err}
		}()
		synctest.Wait()
		var published result
		select {
		case published = <-second:
		default:
			close(release)
			<-first
			<-second
			t.Fatal("second transfer waited for the first reader")
		}
		close(release)
		retried := <-first
		require.NoError(t, published.err)
		require.NoError(t, retried.err)
		require.NotEmpty(t, published.receipt.ID)
		require.Equal(t, published.receipt, retried.receipt)
		stored, err := v.metadata.MailboxTransfer(ctx, "vault:"+v.metadata.VaultID(), request.ArchiveID, request.Reference)
		require.NoError(t, err)
		require.Equal(t, published.receipt, stored)
	})
}
