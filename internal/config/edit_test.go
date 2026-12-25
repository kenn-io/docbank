package config

import (
	"net/url"
	"os"
	"path/filepath"
	"runtime"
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
	candidate, err := PrepareWindowSettings(root, &folder, &zone, nil)
	require.NoError(t, err)
	require.Contains(t, string(candidate), "[web]")
	require.Contains(t, string(candidate), "# keep")
	require.Contains(t, string(candidate), "enabled = true")
	require.Contains(t, string(candidate), "timeline_timezone = 'Asia/Tokyo'")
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
	_, err = PrepareWindowSettings(root, &folder, &invalid, nil)
	require.Error(t, err)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, candidate, data)

	root = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("backup = { keep_last = 3 }\nweb = { enabled = true }\n"), 0o600))
	folder = filepath.Join(t.TempDir(), "backup")
	data, err = PrepareWindowSettings(root, &folder, &zone, nil)
	require.NoError(t, err)
	require.NotContains(t, string(data), "backup.repo =")
	require.NotContains(t, string(data), "web.timeline_timezone =")
	parsed, err = parseBytes(root, data)
	require.NoError(t, err)
	require.Equal(t, folder, parsed.Backup.Repo)
	require.Equal(t, zone, parsed.Web.TimelineTimezone)
}

func TestSettingsKeepOtherLines(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	source := func(name string) string { return filepath.Join(root, name) }
	watch := func(name, destination string) string {
		return "[[Watch]] # " + name + "\nName        = \"" + name + "\"\nSource      = " + strconv.Quote(source(name)) +
			"\nDestination = \"" + destination + "\" # where\n"
	}
	web := "\n\n[Web]\nEnabled           = true\nTimeline_Timezone = "
	original := watch("one", "/One") + "\n" + watch("two", "/Two") + web + "\"UTC\"\n"
	publish := func(data []byte, want string) {
		t.Helper()
		require.Equal(t, want, string(data))
		require.NoError(t, PublishWindowSettings(root, data))
	}
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	zone := "Asia/Tokyo"
	data, err := PrepareWindowSettings(root, nil, &zone, nil)
	require.NoError(t, err)
	saved := web + "'Asia/Tokyo'\n"
	publish(data, watch("one", "/One")+"\n"+watch("two", "/Two")+saved)

	edit := WatchSettings{Source: source("two"), Destination: "/New", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true}
	data, _, err = PrepareWatchSettings(root, "update", "two", edit)
	require.NoError(t, err)
	changed := watch("one", "/One") + "\n" + strings.Replace(watch("two", "/Two"), `"/Two"`, `'/New'`, 1)
	publish(data, changed+saved)

	edit.Source = source("three")
	data, cfg, err := PrepareWatchSettings(root, "add", "three", edit)
	require.NoError(t, err)
	require.Len(t, cfg.Watches, 3)
	added := "[[Watch]]\ndefault_excludes = true\ndestination = '/New'\nexclude = []\nexclude_patterns = []\n" +
		"name = 'three'\nsource = '" + source("three") + "'\ntags = []\n"
	publish(data, changed+"\n"+added+saved)

	data, _, err = PrepareWatchSettings(root, "remove", "three", edit)
	require.NoError(t, err)
	publish(data, changed+"\n"+saved)
}

func TestPrepareWindowSettingsMapTiles(t *testing.T) {
	t.Parallel()
	tiles, err := MapTilesForProvider("geoapify", "made-up&key")
	require.NoError(t, err)
	const custom = "tile_url = \"https://tiles.example.org/{z}/{x}/{y}.png\"\nattribution = \"Example\"\n"
	for _, tc := range []struct {
		name, original string
		keeps, omits   string
	}{
		{name: "empty file"},
		{name: "web section", original: "[web]\n# keep\nenabled = true\n", keeps: "# keep"},
		{name: "existing section", original: "[web.map_tiles]\n# keep\n" + custom + "max_zoom = 7\n", keeps: "# keep"},
		{name: "mixed case section", original: "[Web.Map_Tiles]\nTile_URL = \"https://tiles.example.org/{z}/{x}/{y}.png\"\nAttribution = \"Example\"\nMax_Zoom = 7\n"},
		{name: "case-distinct sections", original: "[web.map_tiles]\ntile_url = \"https://one.example.org/{z}/{x}/{y}.png\"\nattribution = \"One\"\nmax_zoom = 7\n[Web.Map_Tiles]\nTile_URL = \"https://two.example.org/{z}/{x}/{y}.png\"\nAttribution = \"Two\"\nMax_Zoom = 8\n"},
		{name: "mixed case dotted", original: "Web.Map_Tiles.Max_Zoom = 7\n"},
		{name: "mixed case inline", original: "Web = { Map_Tiles = { Max_Zoom = 7 } }\n"},
		{name: "inline map_tiles", original: "[web]\nmap_tiles = { max_zoom = 7 }\n", omits: "[web.map_tiles]"},
		{name: "inline map_tiles in inline web", original: "web = { map_tiles = { max_zoom = 7 } }\n", omits: "[web.map_tiles]"},
		{name: "inline web", original: "web = { enabled = true }\n", omits: "[web.map_tiles]"},
		{name: "dotted max_zoom under web", original: "[web]\nmap_tiles.max_zoom = 7\n", omits: "[web.map_tiles]"},
		{name: "dotted max_zoom at top", original: "web.map_tiles.max_zoom = 7\n", omits: "[web.map_tiles]"},
		{name: "dotted address under web", original: "[web]\nmap_tiles.tile_url = \"https://tiles.example.org/{z}/{x}/{y}.png\"\nmap_tiles.attribution = \"Example\"\n", omits: "[web.map_tiles]"},
		{name: "dotted address at top", original: "web.map_tiles.tile_url = \"https://tiles.example.org/{z}/{x}/{y}.png\"\nweb.map_tiles.attribution = \"Example\"\n", omits: "[web.map_tiles]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(tc.original), 0o600))
			data, err := PrepareWindowSettings(root, nil, nil, &tiles)
			require.NoError(t, err)
			require.Contains(t, string(data), tc.keeps)
			if tc.omits != "" {
				require.NotContains(t, string(data), tc.omits)
			}
			require.NoError(t, PublishWindowSettings(root, data))
			cfg, err := Load(root)
			require.NoError(t, err)
			require.Equal(t, tiles, cfg.Web.MapTiles)

			off, err := MapTilesForProvider("off", "")
			require.NoError(t, err)
			data, err = PrepareWindowSettings(root, nil, nil, &off)
			require.NoError(t, err)
			if tc.omits != "" {
				require.NotContains(t, string(data), tc.omits)
			}
			require.NoError(t, PublishWindowSettings(root, data))
			cfg, err = Load(root)
			require.NoError(t, err)
			require.Equal(t, MapTilesConfig{MaxZoom: 19}, cfg.Web.MapTiles)
		})
	}
}

func TestMapProviders(t *testing.T) {
	t.Parallel()
	tiles, err := MapTilesForProvider("geoapify", " made-up&key ")
	require.NoError(t, err)
	require.NoError(t, tiles.Validate())
	require.Equal(t, "geoapify", tiles.Provider())
	address, err := url.Parse(tiles.TileURL)
	require.NoError(t, err)
	require.Equal(t, url.Values{"apiKey": {"made-up&key"}}, address.Query())

	tiles, err = MapTilesForProvider("usgs", "")
	require.NoError(t, err)
	require.NoError(t, tiles.Validate())
	require.Equal(t, "usgs", tiles.Provider())

	geo, err := MapTilesForProvider("geoapify", "made-up-key")
	require.NoError(t, err)
	custom := geo
	custom.MaxZoom = 12
	require.Equal(t, "custom", custom.Provider())
	custom = geo
	custom.Attribution = "Example credit"
	require.Equal(t, "custom", custom.Provider())
	custom = geo
	custom.TileURL += "&style=dark"
	require.Equal(t, "custom", custom.Provider())

	require.Equal(t, "off", MapTilesConfig{MaxZoom: 7}.Provider())
	require.Equal(t, "custom", MapTilesConfig{TileURL: "https://tiles.example.org/{z}/{x}/{y}.png"}.Provider())
	_, err = MapTilesForProvider("geoapify", " ")
	require.Error(t, err)
	_, err = MapTilesForProvider("unknown", "made-up-key")
	require.Error(t, err)
}

func TestWatchSettingsEditSections(t *testing.T) {
	t.Parallel()
	t.Run("preserve configuration", func(t *testing.T) {
		root := t.TempDir()
		original := `[[watch]] # scanner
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
		require.Contains(t, string(candidate), "[[watch]] # scanner")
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
	t.Run("two spellings of watch", func(t *testing.T) {
		root := t.TempDir()
		source := strconv.Quote(filepath.Join(root, "one"))
		original := "[[Watch]]\nname = \"one\"\nsource = " + source + "\ndestination = \"/One\"\n" +
			"[[watch]]\nname = \"two\"\nsource = " + source + "\ndestination = \"/Two\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(original), 0o600))
		loaded, err := parseBytes(root, []byte(original))
		require.NoError(t, err)
		require.Len(t, loaded.Watches, 1)
		edit := WatchSettings{Source: filepath.Join(root, "new"), Destination: "/New"}
		for action, name := range map[string]string{"add": "three", "update": loaded.Watches[0].Name, "remove": loaded.Watches[0].Name} {
			_, _, err := PrepareWatchSettings(root, action, name, edit)
			require.ErrorContains(t, err, "one spelling of watch", action)
		}
	})
	t.Run("two spellings of a field", func(t *testing.T) {
		root := t.TempDir()
		source := filepath.Join(root, "one")
		original := "[[watch]]\nname = \"one\"\nsource = " + strconv.Quote(source) + "\nDestination = \"/Old\"\ndestination = \"/Active\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(original), 0o600))
		edit := WatchSettings{Source: source, Destination: "/Changed", DefaultExcludes: true}
		candidate, cfg, err := PrepareWatchSettings(root, "update", "one", edit)
		require.NoError(t, err)
		require.Equal(t, "/Changed", cfg.Watches[0].Destination)
		require.NotContains(t, string(candidate), "/Old")
		require.NotContains(t, string(candidate), "/Active")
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
	require.Contains(t, string(candidate), "[[watch]]")
	require.Contains(t, string(candidate), "# keep sibling")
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
	edit := WatchSettings{Source: "  \"" + source + "\"  ", Destination: "/Inbox", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true}
	_, cfg, err := PrepareWatchSettings(root, "add", "scans", edit)
	require.NoError(t, err)
	require.Equal(t, source, cfg.Watches[0].Source)

	// A multi-select paste is not one folder and must not save as one source.
	edit.Source = "\"" + source + "\" \"" + source + "2\""
	_, _, err = PrepareWatchSettings(root, "add", "multi", edit)
	require.ErrorContains(t, err, "must be absolute")

	if runtime.GOOS == "windows" {
		return // Windows drops trailing spaces from path names.
	}
	spaced := filepath.Join(t.TempDir(), "trailing") + " "
	edit.Source = spaced
	_, cfg, err = PrepareWatchSettings(root, "add", "trailing", edit)
	require.NoError(t, err)
	require.Equal(t, spaced, cfg.Watches[0].Source)
}
