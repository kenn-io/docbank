//go:build windows

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/store"
	"golang.org/x/sys/windows"
)

func createUnremovableBlobStagingEntry(t *testing.T, stuck string) func() {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(stuck), 0o700))
	require.NoError(t, os.WriteFile(stuck, []byte("partial"), 0o600))
	name, err := windows.UTF16PtrFromString(stuck)
	require.NoError(t, err)
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		if handle != windows.InvalidHandle {
			assert.NoError(t, windows.CloseHandle(handle))
		}
	})
	return func() {
		require.NoError(t, windows.CloseHandle(handle))
		handle = windows.InvalidHandle
	}
}

func TestConfiguredWatchStoresAllowUnavailableSecondaryDrive(t *testing.T) {
	var unavailableRoot string
	for drive := 'Z'; drive >= 'A'; drive-- {
		candidate := string(drive) + `:\`
		if _, err := os.Stat(candidate); errors.Is(err, fs.ErrNotExist) {
			unavailableRoot = candidate
			break
		}
	}
	if unavailableRoot == "" {
		t.Skip("all Windows drive letters are available")
	}

	cfg := config.Default()
	cfg.Watches = []config.WatchConfig{{
		Name: "inbox", Source: t.TempDir(), Destination: "/inbox",
	}}
	cfg.StoreBindings = map[string]config.StoreBindingConfig{
		"archive": {Kind: "filesystem", Path: filepath.Join(unavailableRoot, "archive")},
	}
	stores := []store.BlobStore{{
		ID:   "10000000-0000-4000-8000-000000000001",
		Name: "archive", Kind: "filesystem", Role: "secondary",
		Lifecycle: "active", Binding: "archive",
	}}

	require.NoError(t, validateConfiguredWatchStores(t.Context(), cfg, stores))
}

func TestConfiguredCheckoutStartupDefersInaccessibleDestination(t *testing.T) {
	catalog, checkoutID, operationID, destination := newCheckoutReservationFixture(t)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	err := catalog.FinishPhotoCheckout(t.Context(), checkoutID, operationID, store.StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour))
	require.NoError(t, err)
	name, err := windows.UTF16PtrFromString(destination)
	require.NoError(t, err)
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		if handle != windows.InvalidHandle {
			require.NoError(t, windows.CloseHandle(handle))
		}
	})
	cfg := config.Default()
	cfg.Watches = []config.WatchConfig{{Name: "inbox", Source: t.TempDir()}}
	cfg.StoreBindings = map[string]config.StoreBindingConfig{"archive": {Kind: "filesystem", Path: t.TempDir()}}
	stores := []store.BlobStore{{Name: "archive", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "archive"}}
	check := func(ctx context.Context, binding config.StoreBindingConfig) error {
		return validateCheckoutBinding(ctx, catalog, binding)
	}
	pending, err := validateConfiguredCheckoutStartup(t.Context(), cfg, stores, check)
	require.NoError(t, err, "uncertain paths must not prevent daemon startup")
	require.NotEmpty(t, pending[0].UnavailableReason)
	require.NoError(t, windows.CloseHandle(handle))
	handle = windows.InvalidHandle
	pending, err = validateConfiguredCheckoutStartup(t.Context(), cfg, stores, check)
	require.NoError(t, err)
	require.Empty(t, pending[0].UnavailableReason)
}
