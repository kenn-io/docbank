package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	var arrayKV *parser.KeyValue
	if doc.Global != nil {
		for _, item := range doc.Global.Items {
			if kv, ok := item.(*parser.KeyValue); ok && watchKey(kv.Name) {
				arrayKV = kv
			}
		}
	}
	index, found := -1, -1
	for i, section := range doc.Sections {
		if section.IsArray && watchKey(section.TableName()) {
			index++
			if index < len(original.Watches) && original.Watches[index].Name == name {
				found = i
				break
			}
		}
	}
	if action == "update" {
		// Settings displays resolved paths, but an unchanged source should keep
		// the portable spelling from the file.
		resolved := original.Watches[watchIndex]
		cfg := Config{Watches: []WatchConfig{resolved}}
		if err := resolveWatches(&cfg); err != nil {
			return nil, Config{}, err
		}
		if value.Source == cfg.Watches[0].Source {
			value.Source = original.Watches[watchIndex].Source
		}
	}
	if action == "remove" && arrayKV != nil {
		array, ok := arrayKV.Value.X.(parser.Array)
		if !ok {
			return nil, Config{}, errors.New("watch must be an array")
		}
		index := 0
		for i, item := range array {
			if _, ok := item.(parser.Value); ok {
				if index == watchIndex {
					array = append(array[:i], array[i+1:]...)
					arrayKV.Value.X = array
					break
				}
				index++
			}
		}
	} else if action == "remove" {
		end := found + 1
		for end < len(doc.Sections) && !(doc.Sections[end].IsArray && watchKey(doc.Sections[end].TableName())) {
			end++
		}
		for i := end - 1; i >= found; i-- {
			key := doc.Sections[i].TableName()
			if i == found || len(key) > 1 && strings.EqualFold(key[0], "watch") {
				doc.Sections = append(doc.Sections[:i], doc.Sections[i+1:]...)
			}
		}
	} else {
		value.Name = name
		if value.Tags == nil {
			value.Tags = []string{}
		}
		if value.Exclude == nil {
			value.Exclude = []string{}
		}
		if value.ExcludePatterns == nil {
			value.ExcludePatterns = []string{}
		}
		var buf bytes.Buffer
		if err := toml.NewEncoder(&buf).Encode(map[string]any{"watch": []WatchSettings{value}}); err != nil {
			return nil, Config{}, fmt.Errorf("encode watch settings: %w", err)
		}
		encoded, err := tomledit.Parse(&buf)
		if err != nil {
			return nil, Config{}, fmt.Errorf("parse encoded watch settings: %w", err)
		}
		if arrayKV != nil {
			array, ok := arrayKV.Value.X.(parser.Array)
			if !ok {
				return nil, Config{}, errors.New("watch must be an array")
			}
			fields := parser.Inline{}
			for _, item := range encoded.Sections[0].Items {
				if kv, ok := item.(*parser.KeyValue); ok {
					fields = append(fields, kv)
				}
			}
			if action == "add" {
				array = append(array, parser.Value{X: fields})
				arrayKV.Value.X = array
			} else {
				index := 0
				for i, item := range array {
					v, ok := item.(parser.Value)
					if !ok {
						continue
					}
					if index == watchIndex {
						old, ok := v.X.(parser.Inline)
						if !ok {
							return nil, Config{}, errors.New("watch entry must be an inline table")
						}
						for _, field := range fields {
							matched := false
							for _, existing := range old {
								if sameWatchKey(existing.Name, field.Name) {
									existing.Value.X = field.Value.X
									matched = true
									break
								}
							}
							if !matched {
								old = append(old, field)
							}
						}
						v.X = old
						array[i] = v
						break
					}
					index++
				}
				arrayKV.Value.X = array
			}
		} else if action == "add" {
			doc.Sections = append(doc.Sections, encoded.Sections[0])
		} else {
			section := doc.Sections[found]
			for _, item := range encoded.Sections[0].Items {
				kv, ok := item.(*parser.KeyValue)
				if !ok {
					continue
				}
				updated := false
				for _, old := range section.Items {
					if existing, ok := old.(*parser.KeyValue); ok && sameWatchKey(existing.Name, kv.Name) {
						existing.Value.X = kv.Value.X
						updated = true
						break
					}
				}
				if !updated {
					section.Items = append(section.Items, kv)
				}
			}
		}
	}
	var out bytes.Buffer
	if err := tomledit.Format(&out, doc); err != nil {
		return nil, Config{}, fmt.Errorf("format config: %w", err)
	}
	candidate, err := parseBytes(root, out.Bytes())
	if err != nil {
		return nil, Config{}, err
	}
	candidate, err = resolveConfig(root, candidate)
	if err != nil {
		return nil, Config{}, err
	}
	candidate, err = applyEnvironment(candidate)
	if err != nil {
		return nil, Config{}, err
	}
	if err = candidate.Validate(); err != nil {
		return nil, Config{}, err
	}
	return out.Bytes(), candidate, nil
}

func watchKey(key parser.Key) bool {
	return len(key) == 1 && strings.EqualFold(key[0], "watch")
}

func sameWatchKey(a, b parser.Key) bool {
	return len(a) == 1 && len(b) == 1 && strings.EqualFold(a[0], b[0])
}
