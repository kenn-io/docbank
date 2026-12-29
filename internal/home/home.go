// Package home resolves the docbank data directory layout.
package home

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Layout describes the on-disk data directory rooted at Root.
type Layout struct {
	Root string
}

// Resolve returns the layout rooted at $DOCBANK_HOME, defaulting to
// ~/.docbank when unset or empty.
func Resolve() (Layout, error) {
	if root := os.Getenv("DOCBANK_HOME"); root != "" {
		return resolveLayout(root)
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return Layout{}, fmt.Errorf("resolving home directory: %w", err)
	}
	return resolveLayout(filepath.Join(userHome, ".docbank"))
}

func resolveLayout(root string) (Layout, error) {
	canonical, err := CanonicalRoot(root)
	if err != nil {
		return Layout{}, err
	}
	return Layout{Root: canonical}, nil
}

// CanonicalRoot returns an absolute vault path with every existing component
// resolved. Missing final components retain their spelling beneath the
// resolved existing ancestor, so discovery and a subsequently launched daemon
// agree before and after first creation.
func CanonicalRoot(root string) (string, error) {
	target := root
	if !filepath.IsAbs(target) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolving vault root %s: %w", root, err)
		}
		target = cwd + string(os.PathSeparator) + target
	}
	current := strings.TrimRight(target, string(os.PathSeparator))
	if current == "" {
		current = string(os.PathSeparator)
	}
	var missing []string
	for {
		_, err := os.Lstat(current) //nolint:gosec // user-selected vault path is the intended lookup target
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("checking vault root %s: %w", target, err)
		}
		parent, component := rawPathParent(current)
		if parent == current {
			return "", fmt.Errorf("vault root has no existing ancestor: %s", target)
		}
		if component == "." || component == ".." {
			return "", fmt.Errorf(
				"vault root traverses %q after a missing component: %s", component, target)
		}
		missing = append(missing, component)
		current = parent
	}
	resolved, err := filepath.EvalSymlinks(current)
	if err != nil {
		return "", fmt.Errorf("resolving vault root %s: %w", target, err)
	}
	slices.Reverse(missing)
	return filepath.Join(append([]string{resolved}, missing...)...), nil
}

func rawPathParent(path string) (string, string) {
	volume := filepath.VolumeName(path)
	rest := path[len(volume):]
	rest = strings.TrimRight(rest, string(os.PathSeparator))
	index := strings.LastIndex(rest, string(os.PathSeparator))
	if index < 0 {
		return path, ""
	}
	component := rest[index+1:]
	parentRest := strings.TrimRight(rest[:index], string(os.PathSeparator))
	if parentRest == "" {
		parentRest = string(os.PathSeparator)
	}
	return volume + parentRest, component
}

func (l Layout) DBPath() string           { return filepath.Join(l.Root, "docbank.db") }
func (l Layout) BlobsDir() string         { return filepath.Join(l.Root, "blobs") }
func (l Layout) BlobTmpDir() string       { return filepath.Join(l.Root, "blobs", "tmp") }
func (l Layout) EmailPDFSpoolDir() string { return filepath.Join(l.Root, "email-pdf-spool") }
func (l Layout) LogsDir() string          { return filepath.Join(l.Root, "logs") }

// ContainsDirectory reports whether dir resolves to the vault root or a
// descendant. File identities also account for case-insensitive spellings.
func (l Layout) ContainsDirectory(dir string) (bool, error) {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false, err
	}
	rootInfo, err := os.Stat(l.Root)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return containsFileIdentity(rootInfo, dir, false)
}

func containsFileIdentity(rootInfo os.FileInfo, dir string, allowMissing bool) (bool, error) {
	for {
		info, err := os.Stat(dir)
		if err != nil && (!allowMissing || !errors.Is(err, os.ErrNotExist)) {
			if allowMissing {
				return false, fmt.Errorf("checking path ancestor %s: %w", dir, err)
			}
			return false, err
		}
		if err == nil && os.SameFile(info, rootInfo) {
			return true, nil
		}
		up := filepath.Dir(dir)
		if up == dir {
			return false, nil
		}
		dir = up
	}
}

// Ensure creates the directory layout if missing and enforces owner-private
// storage: Unix uses 0700 directories and a 0600 database; Windows applies an
// owner-restricted DACL. MkdirAll alone would trust a pre-existing public root.
// Pre-creating the private database also makes SQLite's WAL and SHM siblings
// inherit the vault's protection.
func (l Layout) Ensure() error {
	if err := l.EnsureWithoutDatabase(); err != nil {
		return err
	}
	db, err := os.OpenFile(l.DBPath(), os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return fmt.Errorf("creating %s: %w", l.DBPath(), err)
	}
	_ = db.Close()
	return SecureDatabaseFile(l.DBPath())
}

// SecureDatabaseFile applies the vault's permissions before SQLite creates sidecars.
func SecureDatabaseFile(path string) error {
	return enforceMode(path, 0o600)
}

// EnsureWithoutDatabase secures the layout while upgrade recovery owns the database path.
func (l Layout) EnsureWithoutDatabase() error {
	if err := l.EnsureDirectories(); err != nil {
		return err
	}
	return secureOptionalConfig(filepath.Join(l.Root, "config.toml"))
}

// EnsureDirectories creates the owner-private vault and working directories.
// On Windows, files moved into a directory with the expected DACL keep their existing permissions.
func (l Layout) EnsureDirectories() error {
	for _, dir := range []string{l.Root, l.BlobsDir(), l.BlobTmpDir(), l.EmailPDFSpoolDir(), l.LogsDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
		if err := enforceMode(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}
