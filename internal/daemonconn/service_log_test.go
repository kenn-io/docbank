package daemonconn

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/home"
)

func TestNewestServiceLogSkipsOtherFiles(t *testing.T) {
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, os.Mkdir(layout.LogsDir(), 0o700))
	for _, name := range []string{"docbank-2026-01-01.log", "docbank-2026-01-02.log", "docbank-2026-01-02.log.1"} {
		require.NoError(t, os.WriteFile(filepath.Join(layout.LogsDir(), name), nil, 0o600))
	}
	assert.Equal(t, filepath.Join(layout.LogsDir(), "docbank-2026-01-02.log"), NewestServiceLog(layout))
}

func TestRunFailureLogNeedsAnUnownedVaultWithLogs(t *testing.T) {
	layout := home.Layout{Root: t.TempDir()}
	t.Setenv("DOCBANK_HOME", layout.Root)
	failure := errors.New("synthetic start failure")

	LogRunFailure(failure)
	assert.NoDirExists(t, layout.LogsDir())

	require.NoError(t, os.Mkdir(layout.LogsDir(), 0o700))
	lock, err := layout.TryLockExclusive()
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Release() })
	LogRunFailure(failure)
	assert.Empty(t, NewestServiceLog(layout))

	require.NoError(t, lock.Release())
	LogRunFailure(failure)
	logged, err := os.ReadFile(NewestServiceLog(layout))
	require.NoError(t, err)
	assert.Contains(t, string(logged), failure.Error())
}
