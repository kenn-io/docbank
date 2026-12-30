package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
)

func idleMailboxFixture(t *testing.T) (*store.Store, *mailbox.Service, productionstore.MailboxContainerRequest, productionstore.MailboxJobRequest) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	catalog, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, catalog.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, blobs.Close()) })
	service := &mailbox.Service{Store: catalog, Blobs: blobs, Spool: root}
	raw := []byte("From sender@example.org Sat Jan  1 00:00:00 2022\nSubject: First\n\nBody\n")
	hash := sha256.Sum256(raw)
	container := productionstore.MailboxContainerRequest{ID: "source", Owner: "owner", SHA256: hex.EncodeToString(hash[:]), Size: int64(len(raw)), Format: "mbox"}
	_, err = catalog.BeginMailboxContainer(t.Context(), container)
	require.NoError(t, err)
	require.NoError(t, service.UploadChunk(t.Context(), container.Owner, container.ID, 0, container.SHA256, container.Size, bytes.NewReader(raw)))
	_, err = service.Seal(t.Context(), container.Owner, container.ID)
	require.NoError(t, err)
	request := productionstore.MailboxJobRequest{ID: "job", ContainerID: container.ID, ContainerSHA256: container.SHA256, Settings: productionstore.MailboxSettings{DestinationID: catalog.RootID()}}
	return catalog, service, container, request
}

func TestMailboxImportReportsWorkIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog, service, container, request := idleMailboxFixture(t)
		release, held := make(chan struct{}), make(chan struct{})
		var once sync.Once
		service.Mutate = func(ctx context.Context, fn func() error) error {
			job, err := catalog.MailboxJob(ctx, container.Owner, request.ID)
			if err == nil && job.State == "running" {
				once.Do(func() { close(held) })
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return fn()
		}
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.New(t.Context(), logger)
		defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context()))) }()
		require.NoError(t, supervisor.StartWorker("import:mailbox", service.RunWorker))
		_, err := catalog.BeginMailboxJob(t.Context(), container.Owner, request)
		require.NoError(t, err)
		<-held
		require.Zero(t, supervisor.WorkIdleFor())
		close(release)
		synctest.Wait()
		job, err := catalog.MailboxJob(t.Context(), container.Owner, request.ID)
		require.NoError(t, err)
		require.Equal(t, "complete", job.State)
		require.Less(t, supervisor.WorkIdleFor(), time.Second)
	})
}
