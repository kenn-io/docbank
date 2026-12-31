//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
)

func TestServeConfigFileDiagnostic(t *testing.T) {
	for _, name := range []string{"config.toml", "blobs"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			path := filepath.Join(root, name)
			require.NoError(t, os.WriteFile(path, nil, 0o600))
			require.NoError(t, os.Chmod(path, 0o660))
			err := runServe(t.Context())
			require.Error(t, err)
			hint := commandErrorHint(daemonRunCmd, err, exitGeneral, true)
			if name == "blobs" {
				require.NotErrorIs(t, err, daemonconn.ErrDaemonConfigInvalid)
				require.NotContains(t, hint, "config.toml")
				return
			}
			require.ErrorIs(t, err, daemonconn.ErrDaemonConfigInvalid)
			require.Contains(t, hint, "fix $DOCBANK_HOME/config.toml")
		})
	}
}
