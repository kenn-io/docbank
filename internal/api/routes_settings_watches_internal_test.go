package api

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
)

func TestWatchSettingsResultRestartsForRuntimeChanges(t *testing.T) {
	t.Parallel()
	running := config.Config{Watches: []config.WatchConfig{{Name: "inbox", Source: "/source", Destination: "/inbox"}}}
	for _, tc := range []struct {
		name   string
		change func(*config.WatchConfig)
	}{
		{"settle time", func(w *config.WatchConfig) { w.SettleTime = config.Duration(time.Minute) }},
		{"minimum age", func(w *config.WatchConfig) { w.MinimumAge = config.Duration(time.Minute) }},
		{"scan interval", func(w *config.WatchConfig) { w.ScanInterval = config.Duration(time.Minute) }},
		{"capture on change", func(w *config.WatchConfig) { w.CaptureOnChange = true }},
		{"profile", func(w *config.WatchConfig) { w.Profile = "document" }},
		{"profiles", func(w *config.WatchConfig) { w.Profiles = config.WatchProfiles{"document": "document"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			saved := config.Config{Watches: []config.WatchConfig{running.Watches[0]}}
			tc.change(&saved.Watches[0])
			result := watchSettingsResult(saved, running)
			require.True(t, result.RestartRequired)
			require.Equal(t, watchSettingsResult(running, running).Revision, result.Revision)
		})
	}
	saved := config.Config{Watches: []config.WatchConfig{running.Watches[0]}}
	saved.Watches[0].Tags = []string{}
	saved.Watches[0].Exclude = []string{}
	saved.Watches[0].ExcludePatterns = []string{}
	saved.Watches[0].Profiles = config.WatchProfiles{}
	saved.Watches[0].DefaultExcludes = new(true)
	require.False(t, watchSettingsResult(saved, running).RestartRequired)
	saved.Watches[0].DefaultExcludes = new(false)
	require.True(t, watchSettingsResult(saved, running).RestartRequired)
}

func TestWatchSettingsOmitReadOnlyPreviews(t *testing.T) {
	t.Parallel()
	saved := config.Config{Watches: []config.WatchConfig{{Name: "notes", Memory: "preview"}, {Name: "archive"}}}
	result := watchSettingsResult(saved, saved)
	require.Len(t, result.Items, 1)
	require.Equal(t, "archive", result.Items[0].Name)
	require.False(t, result.RestartRequired)
}
