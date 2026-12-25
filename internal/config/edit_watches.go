package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/configedit"
)

// WatchSettings contains the fields editable in Settings.
type WatchSettings struct {
	Name            string   `json:"name" toml:"name"`
	Source          string   `json:"source" toml:"source"`
	Destination     string   `json:"destination" toml:"destination"`
	Tags            []string `json:"tags" toml:"tags"`
	Exclude         []string `json:"exclude" toml:"exclude"`
	ExcludePatterns []string `json:"exclude_patterns" toml:"exclude_patterns"`
	DefaultExcludes bool     `json:"default_excludes" toml:"default_excludes"`
}

func EditableWatch(w WatchConfig) WatchSettings {
	return WatchSettings{Name: w.Name, Source: w.Source, Destination: w.Destination, Tags: append([]string{}, w.Tags...), Exclude: append([]string{}, w.Exclude...), ExcludePatterns: append([]string{}, w.ExcludePatterns...), DefaultExcludes: w.DefaultExcludes == nil || *w.DefaultExcludes}
}

// PrepareWatchSettings edits only one watched folder and validates the whole file.
func PrepareWatchSettings(root, action, name string, value WatchSettings) ([]byte, Config, error) {
	data, err := os.ReadFile(filepath.Join(root, "config.toml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, Config{}, err
	}
	original, err := parseBytes(root, data)
	if err != nil {
		return nil, Config{}, err
	}
	watchIndex := -1
	for i, watch := range original.Watches {
		if watch.Name == name {
			watchIndex = i
			break
		}
	}
	if action == "add" && watchIndex >= 0 {
		return nil, Config{}, fmt.Errorf("watch %q already exists", name)
	}
	if action != "add" && watchIndex < 0 {
		return nil, Config{}, fmt.Errorf("watch %q does not exist", name)
	}
	// Explorer's "Copy as path" wraps the folder in quotes.
	if s := strings.TrimSpace(value.Source); strings.Count(s, `"`) == 2 && strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		value.Source = s[1 : len(s)-1]
	}
	if action == "update" {
		// Settings displays resolved paths, but an unchanged source should keep
		// the portable spelling from the file.
		cfg := Config{Watches: []WatchConfig{original.Watches[watchIndex]}}
		if err := resolveWatches(&cfg); err != nil {
			return nil, Config{}, err
		}
		if value.Source == cfg.Watches[0].Source {
			value.Source = original.Watches[watchIndex].Source
		}
	}
	value.Name = name
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(value); err != nil {
		return nil, Config{}, fmt.Errorf("encode watch settings: %w", err)
	}
	var fields map[string]any
	if _, err := toml.NewDecoder(&buf).Decode(&fields); err != nil {
		return nil, Config{}, fmt.Errorf("decode watch settings: %w", err)
	}
	// configedit needs the list's spelling to update a changed row in place.
	// Edit shares this map, so the callback can fill it in.
	rowKeys := map[string][]string{}
	data, err = configedit.Edit(data, configedit.Rules{RowKeys: rowKeys}, func(doc map[string]any) error {
		key := foldKey(doc, "watch")
		// A file that spells the list two ways loads only one of them, so an
		// edit could land in the one that's ignored.
		for other := range doc {
			if other != key && strings.EqualFold(other, key) {
				return errors.New("watched folders must use one spelling of watch")
			}
		}
		rows, _ := doc[key].([]map[string]any)
		i := slices.IndexFunc(rows, func(row map[string]any) bool { return row[foldKey(row, "name")] == name })
		if action != "add" && i < 0 {
			return errors.New("a watched folder must use one spelling of name")
		}
		switch action {
		case "add":
			doc[key] = append(rows, fields)
		case "remove":
			doc[key] = slices.Delete(rows, i, i+1)
		default:
			row := rows[i]
			rowKeys[key] = []string{foldKey(row, "name")}
			for field, v := range fields {
				// Leave out a default the file doesn't spell out.
				list, isList := v.([]any)
				if _, ok := row[foldKey(row, field)]; !ok && (v == true || isList && len(list) == 0) {
					continue
				}
				setFold(row, v, field)
			}
		}
		return nil
	})
	if err != nil {
		return nil, Config{}, fmt.Errorf("edit watch settings: %w", err)
	}
	candidate, err := checkSettings(root, data)
	if err != nil {
		return nil, Config{}, err
	}
	return data, candidate, nil
}
