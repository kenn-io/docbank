package config

import (
	"os"
	"path/filepath"
	"testing"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
)

func TestPrepareWindowSettingsDoesNotWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	original := "[web]\n# keep\ntimeline_timezone = \"UTC\"\nenabled = true\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	folder := filepath.Join(t.TempDir(), "backup")
	zone := "Asia/Tokyo"
	candidate, err := PrepareWindowSettings(root, &folder, &zone)
	require.NoError(t, err)
	require.Contains(t, string(candidate), "[web]")
	require.Contains(t, string(candidate), "# keep")
	require.Contains(t, string(candidate), "enabled = true")
	require.Contains(t, string(candidate), `timeline_timezone = "Asia/Tokyo"`)
	parsed, err := parseBytes(root, candidate)
	require.NoError(t, err)
	require.Equal(t, folder, parsed.Backup.Repo)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, string(data))
	require.NoError(t, PublishWindowSettings(root, candidate))
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, candidate, data)

	invalid := "Invalid/Timezone"
	_, err = PrepareWindowSettings(root, &folder, &invalid)
	require.Error(t, err)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, candidate, data)
}

func TestPrepareWindowSettingsInlineTables(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("backup = { keep_last = 3 }\nweb = { enabled = true }\n"), 0o600))
	folder := filepath.Join(t.TempDir(), "backup")
	zone := "Asia/Tokyo"
	data, err := PrepareWindowSettings(root, &folder, &zone)
	require.NoError(t, err)
	require.NotContains(t, string(data), "backup.repo =")
	require.NotContains(t, string(data), "web.timeline_timezone =")
	parsed, err := parseBytes(root, data)
	require.NoError(t, err)
	require.Equal(t, folder, parsed.Backup.Repo)
	require.Equal(t, zone, parsed.Web.TimelineTimezone)
}
