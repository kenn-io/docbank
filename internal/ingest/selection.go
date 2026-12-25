package ingest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// sourceSelection is the request-scoped source matcher. Its patterns use
// path.Match syntax and are evaluated against source-root-relative slash paths.
type sourceSelection struct {
	include []sourceRule
	exclude []sourceRule
	vault   fs.FileInfo
}

// Selection is the request-scoped compiled include and exclude matcher.
type Selection = sourceSelection

// CompileSelection validates and compiles one request's selection rules.
func CompileSelection(opts Options) (Selection, error) {
	return compileSourceSelection(opts)
}

// KeepOut returns the selection with one vault left out. A vault holds its own
// API key, so importing it would let every reader of the documents take over.
func (s sourceSelection) KeepOut(vaultRoot string) (Selection, error) {
	info, err := os.Stat(vaultRoot)
	if err != nil {
		return s, fmt.Errorf("checking the vault folder: %w", err)
	}
	s.vault = info
	return s, nil
}

// isVault compares file identity, so a link or another spelling is caught too.
func (s sourceSelection) isVault(folder string) bool {
	if s.vault == nil {
		return false
	}
	info, err := os.Stat(folder)
	return err == nil && os.SameFile(info, s.vault)
}

// checkSource refuses a source that is the vault or lies inside it.
func (s sourceSelection) checkSource(source string) error {
	resolved, err := filepath.EvalSymlinks(source)
	if err != nil || s.vault == nil {
		return nil //nolint:nilerr // The import reports an unreadable source itself.
	}
	for folder := resolved; ; folder = filepath.Dir(folder) {
		if s.isVault(folder) {
			return errVaultSource
		}
		if folder == filepath.Dir(folder) {
			return nil
		}
	}
}

var errVaultSource = errors.New("this is the vault's own storage; it can't be imported")

// isDirectory reports whether info describes the directory now at path.
func isDirectory(info fs.FileInfo, path string) bool {
	if path == "" {
		return false
	}
	current, err := os.Stat(path)
	return err == nil && os.SameFile(info, current)
}

type sourceRule struct {
	pattern  string
	basename bool
}

func compileSourceSelection(opts Options) (sourceSelection, error) {
	include, err := compileSourceRules("include", opts.Include)
	if err != nil {
		return sourceSelection{}, err
	}
	exclude, err := compileSourceRules("exclude", opts.Exclude)
	if err != nil {
		return sourceSelection{}, err
	}
	return sourceSelection{include: include, exclude: exclude}, nil
}

func compileSourceRules(kind string, values []string) ([]sourceRule, error) {
	rules := make([]sourceRule, 0, len(values))
	for _, raw := range values {
		if raw == "" {
			return nil, fmt.Errorf("%s rule must not be empty", kind)
		}
		if strings.ContainsRune(raw, '\\') {
			return nil, fmt.Errorf("%s rule %q must use '/' separators", kind, raw)
		}
		normalized := norm.NFC.String(filepath.ToSlash(raw))
		if !filepath.IsLocal(filepath.FromSlash(normalized)) {
			return nil, fmt.Errorf("%s rule %q must be relative", kind, raw)
		}
		segments := strings.Split(normalized, "/")
		if slices.Contains(segments, "..") {
			return nil, fmt.Errorf("%s rule %q must not contain parent traversal", kind, raw)
		}
		pattern := path.Clean(normalized)
		if pattern == "." {
			return nil, fmt.Errorf("%s rule %q must name an entry within each source", kind, raw)
		}
		if _, err := path.Match(pattern, ""); err != nil {
			return nil, fmt.Errorf("%s rule %q is invalid: %w", kind, raw, err)
		}
		rules = append(rules, sourceRule{
			pattern:  pattern,
			basename: !strings.ContainsRune(normalized, '/'),
		})
	}
	return rules, nil
}

func (s sourceSelection) excluded(sourceRoot, sourcePath string) bool {
	return s.matches(sourceRoot, sourcePath, s.exclude)
}

func (s sourceSelection) included(sourceRoot, sourcePath string) bool {
	if len(s.include) == 0 {
		return true
	}
	return s.matches(sourceRoot, sourcePath, s.include)
}

func (s sourceSelection) matches(sourceRoot, sourcePath string, rules []sourceRule) bool {
	rel, err := filepath.Rel(sourceRoot, sourcePath)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		rel = ""
	}
	return matchesRelative(rel, filepath.Base(sourcePath), rules)
}

// matchesRelative ignores which of its two Unicode forms an accented name uses.
func matchesRelative(rel, name string, rules []sourceRule) bool {
	rel, name = norm.NFC.String(rel), norm.NFC.String(name)
	for _, rule := range rules {
		subject := rel
		if rule.basename {
			subject = name
		}
		matched, err := path.Match(rule.pattern, subject)
		if err == nil && matched {
			return true
		}
	}
	return false
}
