//go:build windows

package api

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/filepublish"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/photostore"
	"golang.org/x/sys/windows"
)

func TestCheckoutRecoveryRetriesInaccessiblePaths(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		root   bool
		cancel bool
		stage  bool
	}{
		{"file", false, false, false},
		{"root", true, false, false},
		{"cancel while root inaccessible", true, true, false},
		{"stage", false, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := checkoutService(t)
				ctx := t.Context()
				asset := checkoutPhoto(t, s, "photo.jpg", "verified bytes")
				checkout, op, _, root, err := s.Prepare(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, t.TempDir(), 0)
				require.NoError(t, err)
				require.NoError(t, s.Store.ClaimPhotoCheckout(ctx, checkout.ID, op.ID))
				entries, err := s.Store.PhotoCheckoutEntries(ctx, checkout.ID)
				require.NoError(t, err)
				// Model a crash after install but before its publication record is committed.
				require.NoError(t, s.Store.AdvanceStorageOperation(ctx, op.ID, entries[0].FileID, 0, 0, 0, "{}"))
				require.NoError(t, root.MkdirAll(filepath.Dir(filepath.FromSlash(entries[0].Path)), 0o700))
				require.NoError(t, root.WriteFile(filepath.FromSlash(entries[0].Path), []byte("verified bytes"), 0o600))
				lockedPath := filepath.Join(checkout.Destination, filepath.FromSlash(entries[0].Path))
				if test.stage {
					stage, err := filepublish.CreateRootStage(root)
					require.NoError(t, err)
					lockedPath = filepath.Join(checkout.Destination, filepath.Base(stage.File.Name()))
					require.NoError(t, stage.File.Close())
				}
				require.NoError(t, root.Close())
				flags := uint32(windows.FILE_ATTRIBUTE_NORMAL)
				if test.root {
					lockedPath = checkout.Destination
					flags = windows.FILE_FLAG_BACKUP_SEMANTICS
				}
				name, err := windows.UTF16PtrFromString(lockedPath)
				require.NoError(t, err)
				handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, flags, 0)
				require.NoError(t, err)
				t.Cleanup(func() {
					if handle != windows.InvalidHandle {
						require.NoError(t, windows.CloseHandle(handle))
					}
				})
				supervisor := jobs.New(ctx, nil)
				defer func() { require.NoError(t, supervisor.Shutdown(context.Background())) }()
				require.NoError(t, s.Resume(ctx, supervisor))
				advanceUntil(t, func() bool {
					operation, err := s.Store.StorageOperation(ctx, op.ID)
					require.NoError(t, err)
					return operation.State == photostore.StorageOperationQueued && operation.Error != ""
				})
				operation, err := s.Store.StorageOperation(ctx, op.ID)
				require.NoError(t, err)
				require.Equal(t, photostore.StorageOperationQueued, operation.State)
				require.Nil(t, operation.FinishedAt)
				if test.cancel {
					require.NoError(t, s.Store.RequestStorageOperationCancel(ctx, op.ID))
				}
				if !test.cancel {
					require.NoError(t, windows.CloseHandle(handle))
					handle = windows.InvalidHandle
				}
				advanceUntil(t, func() bool {
					operation, err := s.Store.StorageOperation(ctx, op.ID)
					require.NoError(t, err)
					return operation.FinishedAt != nil
				})
				operation, err = s.Store.StorageOperation(ctx, op.ID)
				require.NoError(t, err)
				wantState := "failed"
				if test.cancel {
					wantState = "cancelled"
				}
				require.Equal(t, photostore.StorageOperationState(wantState), operation.State)
				if test.stage && !test.cancel {
					_, err := os.Stat(lockedPath)
					require.ErrorIs(t, err, os.ErrNotExist)
				}
			})
		})
	}
}
