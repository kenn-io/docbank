//go:build windows

package daemonserver_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func createUnremovableBlobStagingEntry(t *testing.T, stuck string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(stuck), 0o700))
	require.NoError(t, os.WriteFile(stuck, []byte("partial"), 0o600))
	name, err := windows.UTF16PtrFromString(stuck)
	require.NoError(t, err)
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, windows.CloseHandle(handle)) })
}
