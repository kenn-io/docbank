package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
)

func TestPrepareWindowSettingsEditAndPublish(t *testing.T) {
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

	root = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("backup = { keep_last = 3 }\nweb = { enabled = true }\n"), 0o600))
	folder = filepath.Join(t.TempDir(), "backup")
	data, err = PrepareWindowSettings(root, &folder, &zone)
	require.NoError(t, err)
	require.NotContains(t, string(data), "backup.repo =")
	require.NotContains(t, string(data), "web.timeline_timezone =")
	parsed, err = parseBytes(root, data)
	require.NoError(t, err)
	require.Equal(t, folder, parsed.Backup.Repo)
	require.Equal(t, zone, parsed.Web.TimelineTimezone)
}

func TestWatchSettingsEditSections(t *testing.T) {
	t.Parallel()
	t.Run("preserve configuration", func(t *testing.T) {
		root := t.TempDir()
		original := `[[watch]]
name = "inbox"
source = "/tmp/inbox"
destination = "/Inbox"
settle_time = "2m"
# keep this rule
exclude = ["cache"]
[watch.profiles]
# profile route

[web]
enabled = true
`
		source := filepath.Join(t.TempDir(), "inbox")
		original = strings.ReplaceAll(original, `"/tmp/inbox"`, strconv.Quote(source))
		require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(original), 0o600))
		edit := WatchSettings{Name: "inbox", Source: source, Destination: "/New", Tags: []string{}, Exclude: []string{"cache"}, ExcludePatterns: []string{}, DefaultExcludes: true}
		candidate, cfg, err := PrepareWatchSettings(root, "update", "inbox", edit)
		require.NoError(t, err)
		require.Contains(t, string(candidate), "# keep this rule")
		require.Contains(t, string(candidate), "# profile route")
		require.Equal(t, "/New", cfg.Watches[0].Destination)
		require.Equal(t, "2m0s", cfg.Watches[0].SettleTime.Std().String())
		require.NoError(t, PublishWindowSettings(root, candidate))
		edit.Exclude = []string{}
		candidate, cfg, err = PrepareWatchSettings(root, "update", "inbox", edit)
		require.NoError(t, err)
		require.Empty(t, cfg.Watches[0].Exclude)
		require.NoError(t, PublishWindowSettings(root, candidate))
		candidate, cfg, err = PrepareWatchSettings(root, "remove", "inbox", edit)
		require.NoError(t, err)
		require.Empty(t, cfg.Watches)
		require.Contains(t, string(candidate), "[web]")
	})
	t.Run("case insensitive keys", func(t *testing.T) {
		original := "[[Watch]]\nName = \"one\"\nSource = \"/tmp/one\"\nDestination = \"/One\"\n[[Watch]]\nName = \"two\"\nSource = \"/tmp/two\"\nDestination = \"/Two\"\n"
		root := t.TempDir()
		one, two := filepath.Join(root, "one"), filepath.Join(root, "two")
		original = strings.ReplaceAll(original, `"/tmp/one"`, strconv.Quote(one))
		original = strings.ReplaceAll(original, `"/tmp/two"`, strconv.Quote(two))
		require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(original), 0o600))
		edit := WatchSettings{Source: two, Destination: "/Changed", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true}
		candidate, cfg, err := PrepareWatchSettings(root, "update", "two", edit)
		require.NoError(t, err)
		require.Equal(t, "/One", cfg.Watches[0].Destination)
		require.Equal(t, "/Changed", cfg.Watches[1].Destination)
		require.NoError(t, PublishWindowSettings(root, candidate))
		_, cfg, err = PrepareWatchSettings(root, "remove", "two", edit)
		require.NoError(t, err)
		require.Len(t, cfg.Watches, 1)
		require.Equal(t, "one", cfg.Watches[0].Name)
	})
	t.Run("separated subtable", func(t *testing.T) {
		root := t.TempDir()
		one, two, three := filepath.Join(root, "one"), filepath.Join(root, "two"), filepath.Join(root, "three")
		original := "[[watch]]\nname = \"one\"\nsource = " + strconv.Quote(one) + "\ndestination = \"/One\"\n" +
			"[[watch]]\nname = \"two\"\nsource = " + strconv.Quote(two) + "\ndestination = \"/Two\"\n" +
			"[web]\nenabled = true\n[watch.profiles]\n[[watch]]\nname = \"three\"\nsource = " + strconv.Quote(three) + "\ndestination = \"/Three\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(original), 0o600))
		_, cfg, err := PrepareWatchSettings(root, "remove", "two", WatchSettings{Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}})
		require.NoError(t, err)
		require.Len(t, cfg.Watches, 2)
		require.Equal(t, "one", cfg.Watches[0].Name)
		require.Nil(t, cfg.Watches[0].Profiles)
		require.Equal(t, "three", cfg.Watches[1].Name)
		require.True(t, cfg.Web.Enabled)
	})
}

func TestWatchSettingsInlineArray(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	original := "Watch = [\n  # keep sibling\n  {Name = \"one\", Source = \"/tmp/one\", Destination = \"/One\"},\n  {Name = \"two\", Source = \"/tmp/two\", Destination = \"/Two\", settle_time = \"2m\", profiles = {}},\n]\n"
	one, two, three := filepath.Join(root, "one"), filepath.Join(root, "two"), filepath.Join(root, "three")
	original = strings.ReplaceAll(original, `"/tmp/one"`, strconv.Quote(one))
	original = strings.ReplaceAll(original, `"/tmp/two"`, strconv.Quote(two))
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	edit := WatchSettings{Source: two, Destination: "/Changed", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true}
	candidate, cfg, err := PrepareWatchSettings(root, "update", "two", edit)
	require.NoError(t, err)
	require.Equal(t, "/Changed", cfg.Watches[1].Destination)
	require.Contains(t, string(candidate), "settle_time")
	require.Contains(t, string(candidate), "profiles")
	require.Contains(t, string(candidate), "# keep sibling")
	require.NoError(t, PublishWindowSettings(root, candidate))
	for _, action := range []string{"update", "remove"} {
		_, _, err = PrepareWatchSettings(root, action, "missing", edit)
		require.Error(t, err)
	}
	invalid := edit
	invalid.Source = ""
	_, _, err = PrepareWatchSettings(root, "update", "two", invalid)
	require.Error(t, err)
	third := edit
	third.Source = three
	candidate, cfg, err = PrepareWatchSettings(root, "add", "three", third)
	require.NoError(t, err)
	require.Len(t, cfg.Watches, 3)
	require.Equal(t, "two", cfg.Watches[1].Name)
	require.Contains(t, string(candidate), "# keep sibling")
	require.NoError(t, PublishWindowSettings(root, candidate))
	candidate, _, err = PrepareWatchSettings(root, "remove", "three", edit)
	require.NoError(t, err)
	require.NoError(t, PublishWindowSettings(root, candidate))
	candidate, _, err = PrepareWatchSettings(root, "remove", "one", edit)
	require.NoError(t, err)
	require.NoError(t, PublishWindowSettings(root, candidate))
	candidate, _, err = PrepareWatchSettings(root, "remove", "two", edit)
	require.NoError(t, err)
	require.NoError(t, PublishWindowSettings(root, candidate))
	candidate, cfg, err = PrepareWatchSettings(root, "add", "three", edit)
	require.NoError(t, err)
	require.Equal(t, "three", cfg.Watches[0].Name)
	require.Contains(t, string(candidate), "Watch = [")
}

func TestWatchSettingsPreservePortableSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	original := "[[watch]]\nname = \"inbox\"\nsource = \"~/imports\"\ndestination = \"/Inbox\"\n"
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(original), 0o600))
	edit := WatchSettings{Source: filepath.Join(home, "imports"), Destination: "/Changed", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true}
	candidate, cfg, err := PrepareWatchSettings(root, "update", "inbox", edit)
	require.NoError(t, err)
	parsed, err := parseBytes(root, candidate)
	require.NoError(t, err)
	require.Equal(t, "~/imports", parsed.Watches[0].Source)
	require.Equal(t, filepath.Join(home, "imports"), cfg.Watches[0].Source)
	require.NoError(t, PublishWindowSettings(root, candidate))
	edit.Source = `"` + filepath.Join(home, "imports") + `"`
	candidate, _, err = PrepareWatchSettings(root, "update", "inbox", edit)
	require.NoError(t, err)
	parsed, err = parseBytes(root, candidate)
	require.NoError(t, err)
	require.Equal(t, "~/imports", parsed.Watches[0].Source)
	edit.Source = filepath.Join(home, "other")
	candidate, _, err = PrepareWatchSettings(root, "update", "inbox", edit)
	require.NoError(t, err)
	parsed, err = parseBytes(root, candidate)
	require.NoError(t, err)
	require.Equal(t, edit.Source, parsed.Watches[0].Source)
}

func TestWatchSettingsQuotedSource(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), nil, 0o600))
	source := filepath.Join(t.TempDir(), "my scans")
	edit := WatchSettings{Source: " \t\"" + source + "\"\r\n", Destination: "/Inbox", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true}
	candidate, cfg, err := PrepareWatchSettings(root, "add", "scans", edit)
	require.NoError(t, err)
	require.Equal(t, source, cfg.Watches[0].Source)
	parsed, err := parseBytes(root, candidate)
	require.NoError(t, err)
	require.Equal(t, source, parsed.Watches[0].Source)
}

func TestWatchSettingsUnquotedSourceKeepsWhitespace(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), nil, 0o600))
	source := filepath.Join(t.TempDir(), "scans") + " "
	edit := WatchSettings{Source: source, Destination: "/Inbox", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true}
	candidate, cfg, err := PrepareWatchSettings(root, "add", "scans", edit)
	require.NoError(t, err)
	require.Equal(t, source, cfg.Watches[0].Source)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), candidate, 0o600))
	edit.Destination = "/Other"
	candidate, cfg, err = PrepareWatchSettings(root, "update", "scans", edit)
	require.NoError(t, err)
	require.Equal(t, source, cfg.Watches[0].Source)
	parsed, err := parseBytes(root, candidate)
	require.NoError(t, err)
	require.Equal(t, source, parsed.Watches[0].Source)
}
