package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"

	"go.kenn.io/docbank/internal/blob"
)

const (
	maxPreflightFindings  = 100
	maxPreflightFileTypes = 50
)

// Options controls source selection for both preflight and the real import.
// Patterns use path.Match syntax over source-relative slash paths. A pattern
// without a slash matches a basename anywhere; exclusions take precedence.
type Options struct {
	Include         []string
	Exclude         []string
	CollectionLabel *string
	// Replace versions the live file already at a source's destination path
	// instead of importing the source under an auto-suffixed name. Preflight
	// ignores it because it never resolves a destination.
	Replace bool
	// Progress receives bounded updates while a real ingest reads and commits
	// files. Preflight ignores it because it never opens file content.
	Progress func(ProgressEvent)
}

// SizeClass summarizes one physical-policy outcome.
type SizeClass struct {
	Files int64
	Bytes int64
}

// FileType summarizes regular files by lowercase extension. Extension is
// empty for names without an extension.
type FileType struct {
	Extension string
	Files     int64
	Bytes     int64
}

// PreflightFinding is a bounded sample of an exclusion, skipped non-regular
// entry, or filesystem error. Counts in PreflightReport remain authoritative
// when more than maxPreflightFindings findings exist.
type PreflightFinding struct {
	Path   string
	Kind   string
	Detail string
}

// PreflightReport is a metadata-only inventory. It never opens regular-file
// content and never touches the vault store.
type PreflightReport struct {
	Files        int64
	Directories  int64
	LogicalBytes int64

	PackEligible SizeClass
	LooseOnly    SizeClass
	Rejected     SizeClass

	// CloudPlaceholders counts regular files whose bytes are not present
	// locally (macOS dataless files from iCloud Drive, Google Drive for
	// Desktop, and similar). Preflight never opens them; a real ingest will
	// either hydrate each one through the provider at network speed or, for a
	// daemon the provider will not serve, fail that file. They are also
	// counted in the size classes above.
	CloudPlaceholders SizeClass

	Excluded int64
	Skipped  int64
	Errors   int64

	FileTypes          []FileType
	OtherFileTypes     SizeClass
	FileTypesTruncated bool
	Findings           []PreflightFinding
	FindingsTruncated  bool
}

// exclusionRule keeps watched-inbox exclude entries literal. Glob exclude_patterns
// use the same compiled source rules as docbank add.
type exclusionRule struct {
	name string
	path string
}

type exclusions struct {
	rules    []exclusionRule
	patterns []sourceRule
}

func compileExclusions(values, patterns []string) (exclusions, error) {
	compiled, err := compileSourceRules("exclude pattern", patterns)
	if err != nil {
		return exclusions{}, err
	}
	result := exclusions{rules: make([]exclusionRule, 0, len(values)), patterns: compiled}
	for _, raw := range values {
		if raw == "" {
			return exclusions{}, errors.New("exclude rule must not be empty")
		}
		converted := norm.NFC.String(filepath.FromSlash(raw))
		if !filepath.IsLocal(converted) {
			return exclusions{}, fmt.Errorf("exclude rule %q must be relative", raw)
		}
		if slices.Contains(strings.Split(converted, string(filepath.Separator)), "..") {
			return exclusions{}, fmt.Errorf("exclude rule %q must not contain parent traversal", raw)
		}
		pathForm := strings.ContainsRune(converted, filepath.Separator)
		clean := filepath.Clean(converted)
		if clean == "." {
			return exclusions{}, fmt.Errorf("exclude rule %q must name an entry within each source", raw)
		}
		rule := exclusionRule{}
		if pathForm {
			rule.path = clean
		} else {
			rule.name = clean
		}
		result.rules = append(result.rules, rule)
	}
	return result, nil
}

func (e exclusions) match(sourceRoot, sourcePath string) bool {
	rel, err := filepath.Rel(sourceRoot, sourcePath)
	if err != nil {
		return false
	}
	return e.matchNameAndRelative(filepath.Base(sourcePath), rel)
}

func (e exclusions) matchRelative(rel string) bool {
	rel = filepath.Clean(rel)
	return e.matchNameAndRelative(filepath.Base(rel), rel)
}

func (e exclusions) matchNameAndRelative(name, rel string) bool {
	name, rel = norm.NFC.String(name), norm.NFC.String(rel)
	for _, rule := range e.rules {
		if rule.name != "" && name == rule.name {
			return true
		}
		if rule.path != "" && (rel == rule.path || strings.HasPrefix(rel, rule.path+string(filepath.Separator))) {
			return true
		}
	}
	return matchesRelative(filepath.ToSlash(rel), name, e.patterns)
}

// ValidateOptions checks source-selection rules without touching the
// filesystem. API handlers use it to return a validation error before work.
func ValidateOptions(opts Options) error {
	_, err := compileSourceSelection(opts)
	return err
}

// Preflight inventories sources using the same root-symlink and exclusion
// semantics as AddPathsWithOptions. It uses directory metadata only: cloud
// placeholders are not opened or hydrated merely to estimate an import.
func Preflight(ctx context.Context, sources []string, opts Options) (PreflightReport, error) {
	selection, err := CompileSelection(opts)
	if err != nil {
		return PreflightReport{}, err
	}
	return PreflightWithSelection(ctx, sources, selection)
}

// PreflightWithSelection inventories sources using a previously compiled
// request selection, so callers can share it with the real import.
func PreflightWithSelection(ctx context.Context, sources []string, selection Selection) (PreflightReport, error) {
	var report PreflightReport
	types := make(map[string]FileType)
	for _, rawSource := range sources {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if err := validateSourcePath(rawSource); err != nil {
			report.addFinding(rawSource, "error", err.Error())
			continue
		}
		source := filepath.Clean(rawSource)
		info, err := os.Lstat(source)
		if err != nil {
			report.addFinding(source, "error", err.Error())
			continue
		}
		if selection.excluded(source, source) {
			report.addFinding(source, "excluded", "matched an exclusion rule")
			continue
		}
		if err := selection.checkSource(source); err != nil {
			report.addFinding(source, "error", err.Error())
			continue
		}
		walkRoot := source
		if info.Mode()&fs.ModeSymlink != 0 {
			walkRoot, err = filepath.EvalSymlinks(source)
			if err != nil {
				if !selection.included(source, source) {
					report.addFinding(source, "excluded", "did not match an include pattern")
					continue
				}
				report.addFinding(source, "error", "resolving explicitly named directory symlink: "+err.Error())
				continue
			}
			info, err = os.Stat(walkRoot)
			if err != nil {
				if !selection.included(source, source) {
					report.addFinding(source, "excluded", "did not match an include pattern")
					continue
				}
				report.addFinding(source, "error", "checking explicitly named directory symlink: "+err.Error())
				continue
			}
			if !info.IsDir() {
				if !selection.included(source, source) {
					report.addFinding(source, "excluded", "did not match an include pattern")
					continue
				}
				report.addFinding(source, "skipped", "explicit symlink source does not resolve to a directory")
				continue
			}
		}
		if info.Mode().IsRegular() {
			if !selection.included(source, source) {
				report.addFinding(source, "excluded", "did not match an include pattern")
				continue
			}
			report.addFile(source, info.Size(), isCloudPlaceholder(info), types)
			continue
		}
		if !info.IsDir() {
			if !selection.included(source, source) {
				report.addFinding(source, "excluded", "did not match an include pattern")
				continue
			}
			report.addFinding(source, "skipped", "not a regular file or directory")
			continue
		}
		if err := preflightTree(ctx, &report, types, selection, source, walkRoot); err != nil {
			return report, err
		}
	}
	report.FileTypes, report.OtherFileTypes, report.FileTypesTruncated = sortedFileTypes(types)
	return report, nil
}

func preflightTree(
	ctx context.Context,
	report *PreflightReport,
	types map[string]FileType,
	selection sourceSelection,
	sourceRoot, walkRoot string,
) error {
	sourceRoot, err := filepath.Abs(sourceRoot)
	if err != nil {
		return fmt.Errorf("resolving source %s: %w", sourceRoot, err)
	}
	walkRoot, err = filepath.Abs(walkRoot)
	if err != nil {
		return fmt.Errorf("resolving traversal root %s: %w", walkRoot, err)
	}
	if filepath.Base(sourceRoot) == string(filepath.Separator) || filepath.Base(walkRoot) == string(filepath.Separator) {
		return fmt.Errorf("cannot scan filesystem root %q", sourceRoot)
	}
	materializedDirs := make(map[string]struct{})
	return filepath.WalkDir(walkRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		sourcePath := sourceTreePath(sourceRoot, walkRoot, path)
		if walkErr != nil {
			report.addFinding(sourcePath, "error", walkErr.Error())
			return nil
		}
		if err := validateSourcePath(sourcePath); err != nil {
			report.addFinding(sourcePath, "error", err.Error())
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if selection.excluded(sourceRoot, sourcePath) {
			report.addFinding(sourcePath, "excluded", "matched an exclusion rule")
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() && selection.isVault(path) {
			report.addFinding(sourcePath, "excluded", "vault storage")
			return fs.SkipDir
		}
		switch {
		case entry.IsDir():
			if len(selection.include) == 0 {
				report.Directories++
			}
		case entry.Type().IsRegular():
			if !selection.included(sourceRoot, sourcePath) {
				report.Excluded++
				return nil
			}
			if len(selection.include) > 0 {
				for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
					if _, seen := materializedDirs[dir]; !seen {
						materializedDirs[dir] = struct{}{}
						report.Directories++
					}
					if dir == walkRoot {
						break
					}
					parent := filepath.Dir(dir)
					if parent == dir {
						break
					}
				}
			}
			info, err := entry.Info()
			if err != nil {
				report.addFinding(sourcePath, "error", err.Error())
				return nil
			}
			report.addFile(sourcePath, info.Size(), isCloudPlaceholder(info), types)
		default:
			if !selection.included(sourceRoot, sourcePath) {
				report.Excluded++
				return nil
			}
			report.addFinding(sourcePath, "skipped", "not a regular file (symlinks are skipped)")
		}
		return nil
	})
}

func (r *PreflightReport) addFile(path string, size int64, placeholder bool, types map[string]FileType) {
	r.Files++
	r.LogicalBytes += size
	if placeholder {
		r.CloudPlaceholders.Files++
		r.CloudPlaceholders.Bytes += size
	}
	switch {
	case size <= blob.MaxPackedBlobBytes:
		r.PackEligible.Files++
		r.PackEligible.Bytes += size
	case size <= blob.MaxIngestBytes:
		r.LooseOnly.Files++
		r.LooseOnly.Bytes += size
	default:
		r.Rejected.Files++
		r.Rejected.Bytes += size
	}
	ext := strings.ToLower(filepath.Ext(path))
	item := types[ext]
	item.Extension = ext
	item.Files++
	item.Bytes += size
	types[ext] = item
}

func (r *PreflightReport) addFinding(path, kind, detail string) {
	switch kind {
	case "excluded":
		r.Excluded++
	case "skipped":
		r.Skipped++
	case "error":
		r.Errors++
	}
	if len(r.Findings) < maxPreflightFindings {
		r.Findings = append(r.Findings, PreflightFinding{Path: reportPath(path), Kind: kind, Detail: detail})
	} else {
		r.FindingsTruncated = true
	}
}

func sortedFileTypes(types map[string]FileType) ([]FileType, SizeClass, bool) {
	result := make([]FileType, 0, len(types))
	for _, item := range types {
		result = append(result, item)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Bytes != result[j].Bytes {
			return result[i].Bytes > result[j].Bytes
		}
		if result[i].Files != result[j].Files {
			return result[i].Files > result[j].Files
		}
		return result[i].Extension < result[j].Extension
	})
	if len(result) <= maxPreflightFileTypes {
		return result, SizeClass{}, false
	}
	var other SizeClass
	for _, item := range result[maxPreflightFileTypes:] {
		other.Files += item.Files
		other.Bytes += item.Bytes
	}
	return result[:maxPreflightFileTypes], other, true
}
