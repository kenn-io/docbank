//go:build !windows

package daemonserver_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func createUnremovableBlobStagingEntry(t *testing.T, stuck string) {
	t.Helper()
	// A non-empty directory stands in for a file held open on Windows.
	require.NoError(t, os.MkdirAll(stuck, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stuck, "inner"), []byte("partial"), 0o600))
}
