//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func createUnremovableBlobStagingEntry(t *testing.T, stuck string) func() {
	t.Helper()
	require.NoError(t, os.MkdirAll(stuck, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stuck, "inner"), []byte("partial"), 0o600))
	return nil
}
