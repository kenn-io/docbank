//go:build windows

package blob

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/testutil"
	"go.kenn.io/kit/safefileio"
)

func TestFilesystemBackendSecuresExistingNamespaceDirectories(t *testing.T) {
	root := t.TempDir()
	shard := filepath.Join(root, "aa")
	require.NoError(t, safefileio.EnsurePrivateDir(shard))
	makeFilesystemNamespaceInsecure(t, root, shard)

	_, err := NewFilesystemBackend(root, nil)
	require.Error(t, err)
	require.NoError(t, EnsureFilesystemNamespace(root))
	backend, err := NewFilesystemBackend(root, nil)
	require.NoError(t, err)
	require.NoError(t, backend.Close())
	require.NoError(t, safefileio.ValidatePrivateDir(root))
	require.NoError(t, safefileio.ValidatePrivateDir(shard))
}

func makeFilesystemNamespaceInsecure(t *testing.T, paths ...string) {
	t.Helper()
	testutil.SetEveryoneDACL(t, paths...)
}
