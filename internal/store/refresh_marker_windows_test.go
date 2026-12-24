package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestCR2RefreshMarkerDuringReplacement(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, cr2RefreshFile)
	require.NoError(t, os.WriteFile(path, []byte("incarnation"), 0600))
	name, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err)
	// Atomic replacement opens its source with DELETE access. After the rename,
	// this handle briefly remains open at the marker's new name.
	handle, err := windows.CreateFile(name, windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, windows.CloseHandle(handle)) })
	s := &Store{vaultDir: dir}
	marked, err := s.cr2RefreshMarked(t.Context(), "incarnation")
	require.NoError(t, err)
	require.True(t, marked)
	marked, err = s.cr2RefreshMarked(t.Context(), "other-incarnation")
	require.NoError(t, err)
	require.False(t, marked)
}
