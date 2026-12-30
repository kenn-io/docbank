//go:build screenshots

package ingest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func TestScreenshotImportCheckpoint(t *testing.T) {
	previous := importCheckpoint
	t.Cleanup(func() { importCheckpoint = previous })
	t.Setenv("DOCBANK_SCREENSHOT_IMPORT_CHECKPOINT", "2")
	configureImportCheckpoint()
	synctest.Test(t, func(t *testing.T) {
		ing := newTestIngester(t)
		root := t.TempDir()
		for i := range 3 {
			name := fmt.Sprintf("photo-%d.JPG", i)
			require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
		}
		op, err := ing.Store.CreateLocalOperation(t.Context(), processingstore.StorageOperationKindPhotoImport, fmt.Sprintf(`{"source_root":%q,"destination":"/photos"}`, root))
		require.NoError(t, err)
		runner := PhotoImportRunner{Ingester: ing}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx, op.ID) }()
		synctest.Wait()
		progress, err := ing.Store.StorageOperation(ctx, op.ID)
		require.NoError(t, err)
		require.Equal(t, int64(2), progress.CompletedObjects)
		require.NoError(t, ing.Store.RequestStorageOperationCancel(ctx, op.ID))
		time.Sleep(jobs.LanePollInterval)
		require.NoError(t, <-done)
		progress, err = ing.Store.StorageOperation(ctx, op.ID)
		require.NoError(t, err)
		require.Equal(t, store.StorageOperationCancelled, progress.State)
		require.Equal(t, int64(2), progress.CompletedObjects)
	})
}
