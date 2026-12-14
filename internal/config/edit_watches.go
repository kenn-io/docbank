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
	"github.com/creachadair/tomledit"
	"github.com/creachadair/tomledit/parser"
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

// PrepareWatchSettings edits only one array entry and validates the whole file.
func PrepareWatchSettings(root, action, name string, value WatchSettings) ([]byte, Config, error) {
	data, err := os.ReadFile(filepath.Join(root, "config.toml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, Config{}, err
	}
	original, err := parseBytes(root, data)
	if err != nil {
		return nil, Config{}, err
	}
	doc, err := tomledit.Parse(bytes.NewReader(data))
	if err != nil {
		return nil, Config{}, fmt.Errorf("parse config for editing: %w", err)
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
	if watchIndex >= 0 && original.Watches[watchIndex].Memory != "" {
		return nil, Config{}, fmt.Errorf("edit Memory watch %q in config.toml", name)
	}
	// A file holds either one inline array or [[watch]] sections. position is the
	// edited watch's place among the array items, which include comments, or sections.
	var arrayKV *parser.KeyValue
	var array parser.Array
	position, index := -1, -1
	if doc.Global != nil {
		for _, item := range doc.Global.Items {
			if kv, ok := item.(*parser.KeyValue); ok && watchKey(kv.Name) {
				arrayKV = kv
			}
		}
	}
	if arrayKV != nil {
		var ok bool
		if array, ok = arrayKV.Value.X.(parser.Array); !ok {
			return nil, Config{}, errors.New("watch must be an array")
		}
		for i, item := range array {
			if _, ok := item.(parser.Value); ok {
				index++
				if index == watchIndex {
					position = i
				}
			}
		}
	}
	for i, section := range doc.Sections {
		if section.IsArray && watchKey(section.TableName()) {
			index++
			if index == watchIndex {
				position = i
			}
		}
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
	if action == "remove" {
		if arrayKV != nil {
			arrayKV.Value.X = slices.Delete(array, position, position+1)
			return renderSettings(root, doc)
		}
		end := position + 1
		for end < len(doc.Sections) && (!doc.Sections[end].IsArray || !watchKey(doc.Sections[end].TableName())) {
			end++
		}
		for i := end - 1; i >= position; i-- {
			key := doc.Sections[i].TableName()
			if i == position || len(key) > 1 && strings.EqualFold(key[0], "watch") {
				doc.Sections = append(doc.Sections[:i], doc.Sections[i+1:]...)
			}
		}
		return renderSettings(root, doc)
	}
	value.Name = name
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(map[string]any{"watch": []WatchSettings{value}}); err != nil {
		return nil, Config{}, fmt.Errorf("encode watch settings: %w", err)
	}
	encoded, err := tomledit.Parse(&buf)
	if err != nil {
		return nil, Config{}, fmt.Errorf("parse encoded watch settings: %w", err)
	}
	fields := keyValues(encoded.Sections[0].Items)
	switch {
	case arrayKV != nil && action == "add":
		array = append(array, parser.Value{X: parser.Inline(fields)})
		arrayKV.Value.X = array
	case arrayKV != nil:
		entry, _ := array[position].(parser.Value)
		old, ok := entry.X.(parser.Inline)
		if !ok {
			return nil, Config{}, errors.New("watch entry must be an inline table")
		}
		for _, field := range fields {
			if !replaceField(old, field) {
				old = append(old, field)
			}
		}
		entry.X = old
		array[position] = entry
	case action == "add":
		doc.Sections = append(doc.Sections, encoded.Sections[0])
	default:
		section := doc.Sections[position]
		old := keyValues(section.Items)
		for _, field := range fields {
			if !replaceField(old, field) {
				section.Items = append(section.Items, field)
			}
		}
	}
	return renderSettings(root, doc)
}

func keyValues(items []parser.Item) []*parser.KeyValue {
	var out []*parser.KeyValue
	for _, item := range items {
		if kv, ok := item.(*parser.KeyValue); ok {
			out = append(out, kv)
		}
	}
	return out
}

func replaceField(old []*parser.KeyValue, field *parser.KeyValue) bool {
	for _, kv := range old {
		if len(kv.Name) == 1 && strings.EqualFold(kv.Name[0], field.Name[0]) {
			kv.Value.X = field.Value.X
			return true
		}
	}
	return false
}

func watchKey(key parser.Key) bool {
	return len(key) == 1 && strings.EqualFold(key[0], "watch")
}
