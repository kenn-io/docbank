package backupapp_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/backupapp"
)

// macOS adds "._vault.lock" as soon as the lock exists on an exFAT drive.
func TestRestoreTargetIgnoresLockCompanion(t *testing.T) {
	target := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(target, "._vault.lock"), []byte("attributes"), 0o600))
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	coordinator := backupapp.NewRestoreTargetCoordinator(target, t.TempDir(), "", nil, false)
	require.NoError(t, coordinator.Prepare(t.Context()))
	t.Cleanup(func() { require.NoError(t, coordinator.ReleasePreparation()) })
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.NoError(t, err)
	require.NoError(t, lease.Release())
}
