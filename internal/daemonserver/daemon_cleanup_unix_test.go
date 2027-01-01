//go:build !windows

package daemonserver

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
)

func TestServeConfigDiagnosticExcludesBootstrapCleanup(t *testing.T) {
	root := filepath.Join(t.TempDir(), "vault")
	require.NoError(t, os.Mkdir(root, 0o700))
	t.Setenv("DOCBANK_HOME", root)
	data := []byte("[credential_bindings.\"bad\\nname\"]\nenvironment_variable = 'TOKEN'\n")
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), data, 0o600))

	stderr, writer, err := os.Pipe()
	require.NoError(t, err)
	previous := os.Stderr
	os.Stderr = writer
	t.Cleanup(func() { os.Stderr = previous; _ = writer.Close(); _ = stderr.Close() })

	// Replace the root after loading the regular file so only the deferred
	// bootstrap removal fails.
	load := func(path string) (config.Config, error) {
		cfg, err := config.Load(path)
		require.NoError(t, os.Rename(root, root+"-moved"))
		require.NoError(t, os.WriteFile(root, nil, 0o600))
		return cfg, err
	}
	var recPath string
	err = serveOnce(t.Context(), nil, false, &recPath, nil, load)
	require.ErrorIs(t, err, daemonconn.ErrDaemonConfigInvalid)
	require.NotContains(t, err.Error(), "removing web bootstrap")
	require.NoError(t, writer.Close())
	output, err := io.ReadAll(stderr)
	require.NoError(t, err)
	require.Contains(t, string(output), "removing web bootstrap")
}
