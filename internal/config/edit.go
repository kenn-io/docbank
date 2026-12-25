package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/configedit"
	"go.kenn.io/kit/fsname"
)

// ResolveWindowBackupFolder expands a home-relative folder and requires an absolute path.
// On Windows it also accepts the quotes that "Copy as path" adds.
func ResolveWindowBackupFolder(root, folder string) (string, error) {
	folder = strings.TrimSpace(folder)
	// More than one pair means several pasted paths, which stay invalid.
	if strings.Count(folder, `"`) == 2 {
		folder = fsname.UnquoteWindowsPath(folder)
	}
	if folder != "~" && !strings.HasPrefix(folder, "~/") && !strings.HasPrefix(folder, `~\`) && !filepath.IsAbs(folder) {
		return "", errors.New("backup folder must be an absolute path")
	}
	cfg := BackupConfig{Repo: folder}
	if err := resolveBackupRepo(root, &cfg); err != nil {
		return "", err
	}
	return cfg.Repo, nil
}

// PrepareWindowSettings validates the edited file without publishing it. Nil
// values stay unchanged.
func PrepareWindowSettings(root string, backupRepo, timelineTimezone *string, mapTiles *MapTilesConfig) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(root, "config.toml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	data, err = configedit.Edit(data, configedit.Rules{}, func(doc map[string]any) error {
		if backupRepo != nil {
			setFold(doc, *backupRepo, "backup", "repo")
		}
		if timelineTimezone != nil {
			setFold(doc, *timelineTimezone, "web", "timeline_timezone")
		}
		if mapTiles != nil {
			setFold(doc, mapTiles.TileURL, "web", "map_tiles", "tile_url")
			setFold(doc, mapTiles.Attribution, "web", "map_tiles", "attribution")
			setFold(doc, mapTiles.MaxZoom, "web", "map_tiles", "max_zoom")
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("editing settings: %w", err)
	}
	if _, err := checkSettings(root, data); err != nil {
		return nil, err
	}
	return data, nil
}

// foldKey returns how table spells name, matching the way the loader does,
// without regard to case. It returns name if the table doesn't have it.
func foldKey(table map[string]any, name string) string {
	for _, key := range slices.Sorted(maps.Keys(table)) {
		if strings.EqualFold(key, name) {
			return key
		}
	}
	return name
}

// setFold sets every setting at path, matching names without regard to case,
// or adds it to the tables the file already has.
func setFold(table map[string]any, value any, path ...string) {
	if replaceFold(table, value, path) {
		return
	}
	for ; len(path) > 1; path = path[1:] {
		name := foldKey(table, path[0])
		next, ok := table[name].(map[string]any)
		if !ok {
			if table[name] != nil {
				return // Not a table, which the loader rejects.
			}
			next = map[string]any{}
			table[name] = next
		}
		table = next
	}
	table[path[0]] = value
}

func replaceFold(table map[string]any, value any, path []string) bool {
	var found bool
	for name, current := range table {
		if !strings.EqualFold(name, path[0]) {
			continue
		}
		if len(path) == 1 {
			table[name], found = value, true
		} else if next, ok := current.(map[string]any); ok {
			found = replaceFold(next, value, path[1:]) || found
		}
	}
	return found
}

// checkSettings validates the configuration an edited file holds.
func checkSettings(root string, data []byte) (Config, error) {
	candidate, err := parseBytes(root, data)
	if err != nil {
		return Config{}, err
	}
	candidate, err = resolveConfig(root, candidate)
	if err != nil {
		return Config{}, err
	}
	candidate, err = applyEnvironment(candidate)
	if err != nil {
		return Config{}, err
	}
	if err := candidate.Validate(); err != nil {
		return Config{}, fmt.Errorf("validating settings: %w", err)
	}
	return candidate, nil
}

// PublishWindowSettings atomically publishes a prepared settings file.
func PublishWindowSettings(root string, data []byte) error {
	path := filepath.Join(root, "config.toml")
	if err := atomicfile.WriteFile(path, data, atomicfile.WithPrivate()); err != nil && !errors.Is(err, atomicfile.ErrPublished) {
		return err
	}
	return nil
}
