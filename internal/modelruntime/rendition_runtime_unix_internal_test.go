//go:build !windows

package modelruntime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPDFPasswordsRevisionFollowsParentRepair(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	require.NoError(t, os.Chmod(base, 0o700))
	dir := filepath.Join(base, "secrets")
	require.NoError(t, os.Mkdir(dir, 0o700))
	path := filepath.Join(dir, "passwords")
	require.NoError(t, os.WriteFile(path, []byte("synthetic\n"), 0o600))
	require.NoError(t, os.Chmod(dir, 0o770))
	provider := &PDFTextPasswordsProvider{PasswordFile: path}

	_, err := provider.PDFPasswordsRevision()
	require.Error(t, err)

	require.NoError(t, os.Chmod(dir, 0o700))
	info, err := provider.PDFPasswordsRevision()
	require.NoError(t, err)
	require.NotNil(t, info)
}
