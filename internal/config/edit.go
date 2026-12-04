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
	"go.kenn.io/kit/atomicfile"
)

// ResolveWindowBackupFolder expands a home-relative folder and requires an absolute path.
func ResolveWindowBackupFolder(root, folder string) (string, error) {
	folder = strings.TrimSpace(folder)
	if folder != "~" && !strings.HasPrefix(folder, "~/") && !strings.HasPrefix(folder, `~\`) && !filepath.IsAbs(folder) {
		return "", errors.New("backup folder must be an absolute path")
	}
	cfg := BackupConfig{Repo: folder}
	if err := resolveBackupRepo(root, &cfg); err != nil {
		return "", err
	}
	return cfg.Repo, nil
}

// PrepareWindowSettings validates the edited file without publishing it.
func PrepareWindowSettings(root string, backupRepo, timelineTimezone *string) ([]byte, error) {
	path := filepath.Join(root, "config.toml")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	doc, err := tomledit.Parse(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("parsing settings: %w", err)
	}
	for _, edit := range []struct {
		table, key string
		value      *string
	}{{"backup", "repo", backupRepo}, {"web", "timeline_timezone", timelineTimezone}} {
		if edit.value == nil {
			continue
		}
		var encoded bytes.Buffer
		if err := toml.NewEncoder(&encoded).Encode(map[string]string{"value": *edit.value}); err != nil {
			return nil, fmt.Errorf("encoding setting: %w", err)
		}
		parsed, err := tomledit.Parse(&encoded)
		if err != nil {
			return nil, fmt.Errorf("parsing encoded setting: %w", err)
		}
		value := parsed.First("value").Value
		if entry := doc.First(edit.table, edit.key); entry != nil {
			entry.Value.X = value.X
		} else if table := doc.First(edit.table); table != nil && table.IsMapping() {
			fields, ok := table.Value.X.(parser.Inline)
			if !ok {
				return nil, fmt.Errorf("%s is not an inline table", edit.table)
			}
			fields = append(fields, &parser.KeyValue{Name: parser.Key{edit.key}, Value: value})
			table.Value.X = fields
		} else if table != nil && table.IsSection() {
			table.Items = append(table.Items, &parser.KeyValue{Name: parser.Key{edit.key}, Value: value})
		} else {
			doc.Global.Items = append(doc.Global.Items, &parser.KeyValue{Name: parser.Key{edit.table, edit.key}, Value: value})
		}
	}
	data, _, err = renderSettings(root, doc)
	return data, err
}

// renderSettings formats an edited file and validates the configuration it holds.
func renderSettings(root string, doc *tomledit.Document) ([]byte, Config, error) {
	var out bytes.Buffer
	if err := tomledit.Format(&out, doc); err != nil {
		return nil, Config{}, fmt.Errorf("formatting settings: %w", err)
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
	if err := candidate.Validate(); err != nil {
		return nil, Config{}, fmt.Errorf("validating settings: %w", err)
	}
	return out.Bytes(), candidate, nil
}

// PublishWindowSettings atomically publishes a prepared settings file.
func PublishWindowSettings(root string, data []byte) error {
	path := filepath.Join(root, "config.toml")
	if err := atomicfile.WriteFile(path, data, atomicfile.WithPrivate()); err != nil && !errors.Is(err, atomicfile.ErrPublished) {
		return err
	}
	return nil
}
