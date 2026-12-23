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
	"github.com/creachadair/tomledit/scanner"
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

// PrepareWindowSettings validates the edited file without publishing it. Nil
// values stay unchanged.
func PrepareWindowSettings(root string, backupRepo, timelineTimezone *string, mapTiles *MapTilesConfig) ([]byte, error) {
	path := filepath.Join(root, "config.toml")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	doc, err := parseSettings(data)
	if err != nil {
		return nil, fmt.Errorf("parsing settings: %w", err)
	}
	type setting struct {
		key   parser.Key
		value any
	}
	var edits []setting
	if backupRepo != nil {
		edits = append(edits, setting{parser.Key{"backup", "repo"}, *backupRepo})
	}
	if timelineTimezone != nil {
		edits = append(edits, setting{parser.Key{"web", "timeline_timezone"}, *timelineTimezone})
	}
	if mapTiles != nil {
		edits = append(edits,
			setting{parser.Key{"web", "map_tiles", "tile_url"}, mapTiles.TileURL},
			setting{parser.Key{"web", "map_tiles", "attribution"}, mapTiles.Attribution},
			setting{parser.Key{"web", "map_tiles", "max_zoom"}, mapTiles.MaxZoom})
	}
	for _, edit := range edits {
		var encoded bytes.Buffer
		if err := toml.NewEncoder(&encoded).Encode(map[string]any{"value": edit.value}); err != nil {
			return nil, fmt.Errorf("encoding setting: %w", err)
		}
		parsed, err := tomledit.Parse(&encoded)
		if err != nil {
			return nil, fmt.Errorf("parsing encoded setting: %w", err)
		}
		value := parsed.First("value").Value
		if setFold(doc, edit.key, value) {
			continue
		}
		// Add the key to the deepest table the file already has.
		n := len(edit.key) - 1
		for n > 0 && firstFold(doc, edit.key[:n]) == nil {
			n--
		}
		var table *tomledit.Entry
		if n > 0 {
			table = firstFold(doc, edit.key[:n])
		}
		added := &parser.KeyValue{Name: edit.key[n:], Value: value}
		switch {
		case table != nil && table.IsMapping():
			fields, ok := table.Value.X.(parser.Inline)
			if !ok {
				return nil, fmt.Errorf("%s is not an inline table", edit.key[:n])
			}
			fields = append(fields, added)
			table.Value.X = fields
		case table != nil && table.IsSection():
			table.Items = append(table.Items, added)
		default:
			added.Name = edit.key
			doc.Global.Items = append(doc.Global.Items, added)
		}
	}
	data, _, err = renderSettings(root, doc)
	return data, err
}

// parseSettings parses a config file for editing. tomledit drops the comment
// that ends a [[...]] heading line, so this reads those comments back from the
// tokens. Its line numbers cannot locate them: they skip multi-line strings.
func parseSettings(data []byte) (*tomledit.Document, error) {
	doc, err := tomledit.Parse(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("reading TOML: %w", err)
	}
	var arrays []*tomledit.Section
	for _, section := range doc.Sections {
		if section.IsArray {
			arrays = append(arrays, section)
		}
	}
	// first and second are the tokens that start the current top-level line.
	var first, second scanner.Token
	next, depth := 0, 0
	tokens := scanner.New(bytes.NewReader(data))
	for tokens.Next() == nil {
		token := tokens.Token()
		switch token {
		case scanner.Newline, scanner.Comment: // A comment takes its line break.
			if depth == 0 {
				if first == scanner.LBracket && second == scanner.LBracket {
					if token == scanner.Comment {
						arrays[next].Trailer = string(tokens.Text())
					}
					next++
				}
				first, second = scanner.Invalid, scanner.Invalid
			}
			continue
		case scanner.LBracket, scanner.LInline:
			depth++
		case scanner.RBracket, scanner.RInline:
			depth--
		default:
		}
		if first == scanner.Invalid {
			first = token
		} else if second == scanner.Invalid {
			second = token
		}
	}
	return doc, nil
}

// firstFold finds the first entry with key, matching names the way the
// loader does, without regard to case.
func firstFold(doc *tomledit.Document, key parser.Key) *tomledit.Entry {
	var first *tomledit.Entry
	doc.Scan(func(full parser.Key, e *tomledit.Entry) bool {
		if len(full) == len(key) && slices.EqualFunc(full, key, strings.EqualFold) {
			first = e
		}
		return first == nil
	})
	return first
}

// setFold sets every entry with key, matching names without regard to case,
// and reports whether any matched.
func setFold(doc *tomledit.Document, key parser.Key, value parser.Value) bool {
	var found bool
	doc.Scan(func(full parser.Key, e *tomledit.Entry) bool {
		if len(full) == len(key) && slices.EqualFunc(full, key, strings.EqualFold) {
			e.Value.X = value.X
			found = true
		}
		return true
	})
	return found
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
