package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMemorySettingsGuard(t *testing.T) {
	root := t.TempDir()
	data := fmt.Sprintf("[[watch]]\nname='notes'\nsource=%q\ndestination='/notes'\nmemory='preview'\n", filepath.Join(root, "notes"))
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(data), 0600))
	cfg, err := Load(root)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	w := cfg.Watches[0]
	require.Equal(t, "preview", w.Memory)
	w.Memory = "active"
	require.ErrorContains(t, validateWatch(w), "memory must be preview")
	w.Memory = "preview"
	w.DefaultExcludes = new(false)
	require.ErrorContains(t, validateWatch(w), "default exclusions")
	for _, action := range []string{"remove", "update"} {
		_, _, err := PrepareWatchSettings(root, action, "notes", WatchSettings{})
		require.ErrorContains(t, err, "Memory")
	}
}
