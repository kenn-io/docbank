package ingest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// MaxMemoryPreviewBytes bounds the complete JSON response.
const MaxMemoryPreviewBytes = 8 << 20

// ErrMemoryPreviewTooLarge indicates that the caller must narrow the watch.
var ErrMemoryPreviewTooLarge = errors.New("watch preview exceeds the response limit")

// MemoryPreview describes relative names and the notification cost of watching them.
type MemoryPreview struct {
	Destination     string   `json:"destination"`
	Included        []string `json:"included"`
	Excluded        []string `json:"excluded"`
	EntryUnits      int      `json:"entry_units"`
	EntryLimit      int      `json:"entry_limit"`
	PollingExpected bool     `json:"polling_expected"`
}

// ProtectMemoryPaths registers other configured roots before the daemon
// publishes the watcher. Each preview checks their current identities.
func (w *Watcher) ProtectMemoryPaths(paths ...string) {
	w.memoryProtected = append(w.memoryProtected, paths...)
}

// PreviewMemory inspects directory entries only. Each request owns its root
// handles and traversal state, even when several previews run concurrently.
func (w *Watcher) PreviewMemory(ctx context.Context) (MemoryPreview, error) {
	if w.config.Memory != "preview" {
		return MemoryPreview{}, errors.New("watch is not configured for Memory preview")
	}
	if err := checkMemoryPath(ctx, w.config.Source); err != nil {
		return MemoryPreview{}, err
	}
	reader := &Watcher{ing: w.ing, config: w.config, vaultRoot: w.vaultRoot,
		excludes: w.excludes, beforeDescend: w.beforeDescend}
	root, err := reader.openRoot(ctx)
	if err != nil {
		return MemoryPreview{}, err
	}
	defer func() { _ = root.Close() }()
	// Recheck the configured spelling, even if an ancestor was substituted
	// while openRoot was resolving links.
	root.path = w.config.Source
	if err := root.verify(); err != nil {
		return MemoryPreview{}, err
	}
	if err := reader.checkPreviewRoots(ctx, root, w.memoryProtected); err != nil {
		return MemoryPreview{}, err
	}
	p := memoryInventory{
		Destination: w.config.Destination, EntryLimit: maxWatchEntryUnits,
		Included: []string{}, Excluded: []string{},
		// Leave room for the schema URL, field names and integer values.
		remaining: MaxMemoryPreviewBytes - 4096,
	}
	if err := p.charge(p.Destination); err != nil {
		return MemoryPreview{}, err
	}
	if err := reader.previewDirectory(ctx, root.root, "", &p); err != nil {
		return MemoryPreview{}, err
	}
	if err := checkMemoryPath(ctx, w.config.Source); err != nil {
		return MemoryPreview{}, err
	}
	if err := root.verify(); err != nil {
		return MemoryPreview{}, err
	}
	slices.Sort(p.Included)
	slices.Sort(p.Excluded)
	p.PollingExpected = p.EntryUnits > p.EntryLimit
	return p.MemoryPreview, nil
}

func checkMemoryPath(ctx context.Context, source string) error {
	if !filepath.IsAbs(source) || filepath.Clean(source) != source {
		return errors.New("source path for Memory must be canonical and absolute")
	}
	for p := source; ; p = filepath.Dir(p) {
		if err := ctx.Err(); err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("source path for Memory contains a symlink or non-directory: %w", ErrSourceChanged)
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}

// Unlike a runner, a preview must neither wait for a checkout nor release
// its destination. Check aliases under the source in the preview walk itself.
func (w *Watcher) checkPreviewRoots(ctx context.Context, root *watchRoot, protected []string) error {
	checkouts, err := w.ing.Store.ListPhotoCheckouts(ctx)
	if err != nil {
		return err
	}
	// CheckoutPathOverlap also scans the source without exclusions. Instead
	// compare protected identities as the preview visits eligible directories.
	paths := slices.Clone(protected)
	for _, checkout := range checkouts {
		if checkoutPathProtection(checkout, root.path) {
			paths = append(paths, checkout.Destination)
		}
	}
	for _, other := range paths {
		if other == "" {
			continue
		}
		overlap, err := previewRootsOverlap(ctx, root.path, other)
		if err != nil && !CheckoutPathMissing(err) {
			return err
		}
		if overlap {
			return errors.New("preview source overlaps another configured root")
		}
		prefix, ok, err := existingDirectoryPrefix(ctx, other)
		if err != nil {
			return err
		}
		if ok {
			w.vaultDirs = append(w.vaultDirs, prefix)
		}
	}
	if matchesWatchDirectory(root.identity, w.vaultDirs) {
		return errors.New("preview source aliases protected storage")
	}
	return nil
}

type memoryInventory struct {
	MemoryPreview

	remaining int
}

func (p *memoryInventory) charge(name string) error {
	if len(name) > p.remaining {
		return ErrMemoryPreviewTooLarge
	}
	encoded, err := json.Marshal(name, jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
	if err != nil {
		return err
	}
	p.remaining -= len(encoded) + 1 // quoted path and separator
	if p.remaining < 0 {
		return ErrMemoryPreviewTooLarge
	}
	return nil
}

func (w *Watcher) previewDirectory(ctx context.Context, dir *os.Root, parent string, p *memoryInventory) error {
	f, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	// The notifier charges one subscription and every immediate entry,
	// including entries that are later excluded.
	p.EntryUnits++
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := f.Readdirnames(128)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		p.EntryUnits += len(names)
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !utf8.ValidString(name) {
				return errors.New("path names must be valid UTF-8 for Memory preview")
			}
			ref := path.Join(parent, name)
			if err := w.previewEntry(ctx, dir, f, name, ref, p); err != nil {
				return err
			}
		}
	}
}

// Ancestors already passed these checks before descent.
func (w *Watcher) previewEntry(ctx context.Context, dir *os.Root, f *os.File, name, ref string, p *memoryInventory) error {
	lower := strings.ToLower(name)
	excluded := strings.ContainsAny(name, "\\:") || !filepath.IsLocal(name) ||
		name[0] == '.' || name[0] == '~' || name[0] == '#' ||
		strings.HasSuffix(name, "~") || strings.HasSuffix(name, "#") ||
		strings.HasSuffix(lower, ".tmp.md") || strings.HasSuffix(lower, ".bak.md") ||
		w.excludes.matchRelative(filepath.FromSlash(ref))
	include := false
	if !excluded {
		info, err := dir.Lstat(name)
		if err != nil {
			return err
		}
		switch {
		case info.IsDir() && info.Mode()&fs.ModeSymlink == 0:
			if w.beforeDescend != nil {
				w.beforeDescend(ref)
			}
			child, err := openWatchDirectory(dir, name)
			if err != nil {
				return err
			}
			defer func() { _ = child.Close() }()
			opened, err := child.Stat(".")
			if err != nil {
				return err
			}
			if !os.SameFile(info, opened) || matchesWatchDirectory(opened, w.vaultDirs) {
				return ErrSourceChanged
			}
			mount, err := watchMountForRoot(child)
			if err != nil {
				return err
			}
			if w.sourceMount.same(mount) {
				return w.previewDirectory(ctx, child, ref, p)
			}
		case info.Mode().IsRegular() && strings.EqualFold(path.Ext(name), ".md"):
			include, err = memoryLeafOnMount(ctx, f, name, info, w.sourceMount)
			if err != nil {
				return err
			}
		}
	}
	if err := p.charge(ref); err != nil {
		return err
	}
	if include {
		p.Included = append(p.Included, ref)
	} else {
		p.Excluded = append(p.Excluded, ref)
	}
	return nil
}
