package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/filepublish"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"golang.org/x/text/unicode/norm"
)

const receiptPathLimit = 100

type CheckoutScanPath struct {
	Path  string `json:"path"`
	State string `json:"state"`
}

type CheckoutScanResult struct {
	Results     map[string]int64   `json:"checkout_results,omitempty"`
	HashedBytes int64              `json:"hashed_bytes"`
	TotalBytes  int64              `json:"total_bytes"`
	Files       int64              `json:"files"`
	Paths       []CheckoutScanPath `json:"paths"`
	Untracked   []string           `json:"untracked"`
}

func verifyRootIdentity(root *os.Root, want string) error {
	identity, err := rootIdentity(root)
	if err != nil {
		return err
	}
	if identity == "" || identity != want {
		return fmt.Errorf("%w: destination identity changed; rebind the verified folder", photostore.ErrInvalidPhotoCheckout)
	}
	return nil
}

func rootIdentity(root *os.Root) (string, error) {
	file, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	return home.FileIdentity(file)
}

func (s PhotoCheckoutService) settlement() time.Duration {
	if s.settleTime > 0 {
		return s.settleTime
	}
	return 2 * time.Second
}

func openCheckoutRoot(c photostore.PhotoCheckout) (*os.Root, error) {
	if c.Destination == "" || c.RetiredAt != nil || c.State == "unbound" {
		return nil, fmt.Errorf("%w: checkout is retired or unbound", photostore.ErrInvalidPhotoCheckout)
	}
	root, err := os.OpenRoot(c.Destination)
	if err != nil {
		return nil, err
	}
	if err := verifyRootIdentity(root, c.DestinationIdentity); err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

type scanHooks struct {
	root     *os.Root
	before   func(context.Context, string) error
	progress func(context.Context, int64, bool) error
	only     map[string]bool
	finalize func(context.Context) error
}

func lookupTrackedEntry(tracked, normalized map[string]photostore.PhotoCheckoutEntry, ref string, lstat func(string) (os.FileInfo, error), readDir func(string) ([]os.DirEntry, error)) (photostore.PhotoCheckoutEntry, bool) {
	if entry, ok := tracked[ref]; ok {
		return entry, true
	}
	entry := normalized[norm.NFC.String(ref)]
	if entry.Path == "" {
		return photostore.PhotoCheckoutEntry{}, false
	}
	want, err := lstat(filepath.FromSlash(entry.Path))
	if err != nil {
		return photostore.PhotoCheckoutEntry{}, false
	}
	actual, err := lstat(filepath.FromSlash(ref))
	if err != nil || !os.SameFile(want, actual) {
		return photostore.PhotoCheckoutEntry{}, false
	}
	listing, err := readDir(filepath.ToSlash(filepath.Dir(filepath.FromSlash(ref))))
	if err != nil {
		return photostore.PhotoCheckoutEntry{}, false
	}
	for _, child := range listing {
		if child.Name() == filepath.Base(filepath.FromSlash(entry.Path)) {
			return photostore.PhotoCheckoutEntry{}, false
		}
	}
	return entry, true
}

// isMacCompanion reports a "._" file that macOS keeps beside another file on
// drives such as exFAT. It holds that file's attributes, not a new photo.
func isMacCompanion(ref string, lstat func(string) (os.FileInfo, error)) bool {
	name, ok := strings.CutPrefix(path.Base(ref), "._")
	if !ok {
		return false
	}
	_, err := lstat(filepath.FromSlash(path.Join(path.Dir(ref), name)))
	return err == nil
}

func (s PhotoCheckoutService) scanWorking(ctx context.Context, c photostore.PhotoCheckout, process func(context.Context, ingest.FolderFile, photostore.PhotoCheckoutEntry) error, save func([]photostore.PhotoCheckoutObservation) error, hooks scanHooks) (CheckoutScanResult, error) {
	result := CheckoutScanResult{Results: make(map[string]int64), Paths: []CheckoutScanPath{}, Untracked: []string{}}
	root := hooks.root
	if root == nil {
		var err error
		root, err = openCheckoutRoot(c)
		if err != nil {
			return result, err
		}
		defer func() { _ = root.Close() }()
	}
	entries, err := s.Store.PhotoCheckoutEntries(ctx, c.ID)
	if err != nil {
		return result, err
	}
	tracked := make(map[string]photostore.PhotoCheckoutEntry, len(entries))
	normalized := make(map[string]photostore.PhotoCheckoutEntry, len(entries))
	resolved := make(map[string]photostore.PhotoCheckoutEntry, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if prior, exists := tracked[entry.Path]; exists {
			return result, fmt.Errorf("%w: checkout path %q is shared by files %s and %s", photostore.ErrInvalidPhotoCheckout, entry.Path, prior.FileID, entry.FileID)
		}
		tracked[entry.Path] = entry
		key := norm.NFC.String(entry.Path)
		if _, exists := normalized[key]; exists {
			normalized[key] = photostore.PhotoCheckoutEntry{} // Ambiguous spellings never alias.
		} else {
			normalized[key] = entry
		}
	}
	var observations []photostore.PhotoCheckoutObservation
	observationByID := make(map[string]int, len(entries))
	scanner, err := ingest.NewFolderScanner(config.WatchConfig{Name: "photo-checkout", Source: c.Destination, Destination: "/", SettleTime: config.Duration(s.settlement()), ScanInterval: config.Duration(time.Second)}, func(ctx context.Context, file ingest.FolderFile) error {
		ref := filepath.ToSlash(file.Ref)
		entry := resolved[ref]
		seen[entry.Path] = true
		if hooks.only != nil && !hooks.only[entry.FileID] {
			return nil
		}
		file.Progress = func(n int64) error {
			if hooks.progress != nil {
				return hooks.progress(ctx, n, false)
			}
			return nil
		}
		hash, err := file.Digest(ctx)
		if err != nil {
			return err
		}
		identity, err := home.FileIdentity(file.File)
		if err != nil {
			return err
		}
		mtime := file.Info.ModTime().UTC().Format(time.RFC3339Nano)
		now := corestore.Now().UTC()
		since := now
		if entry.ObservedIdentity == identity && entry.ObservedHash == hash && entry.ObservedSize == file.Info.Size() && entry.ObservedMtime == mtime {
			if prior, err := time.Parse(time.RFC3339Nano, entry.ObservedSince); err == nil {
				since = prior
			}
		}
		state := "pending"
		if hash == entry.Hash && file.Info.Size() == entry.Size {
			state = "clean"
		} else if file.Info.Size() == 0 {
			// Never an edit: publication on a drive without hard links can
			// leave an empty file here if it is interrupted.
			state = "pending"
		} else if now.Sub(since) >= s.settlement() {
			state = "edited"
		}
		observation := photostore.PhotoCheckoutObservation{FileID: entry.FileID, Identity: identity, Hash: hash, Size: file.Info.Size(), Mtime: mtime, Since: since.Format(time.RFC3339Nano), State: state}
		observationIndex := len(observations)
		observations = append(observations, observation)
		observationByID[entry.FileID] = observationIndex
		if process != nil && state == "edited" {
			entry.ObservedIdentity, entry.ObservedHash, entry.ObservedSize, entry.ObservedMtime = identity, hash, file.Info.Size(), mtime
			if err := process(ctx, file, entry); err != nil {
				if errors.Is(err, corestore.ErrStaleRevision) {
					observations[observationIndex].State = "conflict"
				} else {
					return err
				}
			}
		}
		if hooks.progress != nil {
			return hooks.progress(ctx, 0, true)
		}
		return nil
	}, func(_ context.Context, ref string, err error) error {
		return fmt.Errorf("checkout path %q: %w", ref, err)
	})
	if err != nil {
		return result, err
	}
	scanner.VerifyRoot = func(opened *os.Root) error {
		return verifyRootIdentity(opened, c.DestinationIdentity)
	}
	scanner.BeforeFile = func(ctx context.Context, ref string) error {
		ref = filepath.ToSlash(ref)
		if filepublish.IsRootStagePath(ref) {
			return filepath.SkipDir
		}
		entry, ok := lookupTrackedEntry(tracked, normalized, ref, root.Lstat, func(parent string) ([]os.DirEntry, error) {
			return fs.ReadDir(root.FS(), parent)
		})
		if !ok {
			if isMacCompanion(ref, root.Lstat) {
				return filepath.SkipDir
			}
			result.Results["untracked"]++
			if len(result.Untracked) < receiptPathLimit {
				result.Untracked = append(result.Untracked, ref)
			}
			return filepath.SkipDir
		}
		resolved[ref] = entry
		if hooks.before != nil && (hooks.only == nil || hooks.only[entry.FileID]) {
			return hooks.before(ctx, ref)
		}
		return nil
	}
	scanner.SourceChanged = func(_ context.Context, ref string) error {
		ref = filepath.ToSlash(ref)
		entry, ok := resolved[ref]
		if !ok {
			return nil
		}
		seen[entry.Path] = true
		pending := photostore.PhotoCheckoutObservation{FileID: entry.FileID, Since: corestore.Now().UTC().Format(time.RFC3339Nano), State: "pending"}
		if i, ok := observationByID[entry.FileID]; ok {
			observations[i] = pending
		} else {
			observationByID[entry.FileID] = len(observations)
			observations = append(observations, pending)
		}
		return nil
	}
	scanner.Excluded = func(_ context.Context, ref string) error {
		ref = filepath.ToSlash(ref)
		for name := range tracked {
			if name == ref || strings.HasPrefix(name, ref+"/") {
				return fmt.Errorf("checkout path %q is excluded by scanner", ref)
			}
		}
		return nil
	}
	scanErr := scanner.ScanOnce(ctx, 1)
	if scanErr == nil {
		scanErr = checkDestinationIdentity(root, c.Destination)
	}
	if scanErr == nil {
		for _, entry := range entries {
			if seen[entry.Path] || hooks.only != nil && !hooks.only[entry.FileID] {
				continue
			}
			info, err := root.Lstat(filepath.FromSlash(entry.Path))
			if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
				if err == nil {
					err = errors.New("tracked path was excluded or is not a regular file")
				}
				return result, fmt.Errorf("checkout path %q: %w", entry.Path, err)
			}
			// A case-only rename can still resolve through the recorded spelling.
			// Unmatched regular files remain untracked; the recorded path is missing.
			observations = append(observations, photostore.PhotoCheckoutObservation{FileID: entry.FileID, State: "missing"})
		}
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if save != nil && scanErr != nil {
		return result, scanErr
	}
	if hooks.finalize != nil && scanErr == nil {
		if err := hooks.finalize(ctx); err != nil {
			return result, err
		}
	}
	if save == nil {
		save = func(observations []photostore.PhotoCheckoutObservation) error {
			return s.mutateCheckout(ctx, func() error {
				return s.Store.ObservePhotoCheckoutEntries(ctx, c.ID, c.DestinationIdentity, observations)
			})
		}
	}
	if err := save(observations); err != nil {
		return result, errors.Join(scanErr, err)
	}
	err = result.summarize(ctx, s.Store, c.ID)
	return result, errors.Join(scanErr, err)
}

func (s PhotoCheckoutService) rebind(ctx context.Context, id, destination, operationID string, root *os.Root, hooks scanHooks) (CheckoutScanResult, error) {
	c, err := s.Store.PhotoCheckout(ctx, id)
	if err != nil {
		return CheckoutScanResult{}, err
	}
	proof, err := s.checkRootProtection(ctx, root, destination, id)
	if err != nil {
		return CheckoutScanResult{}, err
	}
	identity, err := rootIdentity(root)
	if err != nil {
		return CheckoutScanResult{}, err
	}
	c.Destination, c.DestinationIdentity, c.State = destination, identity, "completed"
	hooks.root = root
	return s.scanWorking(ctx, c, nil, func(observations []photostore.PhotoCheckoutObservation) error {
		present := false
		for _, o := range observations {
			if o.Identity != "" {
				present = true
			} else if o.State != "missing" {
				return ingest.ErrSourceChanged
			}
		}
		if !present {
			return fmt.Errorf("%w: folder contains no tracked regular files", photostore.ErrInvalidPhotoCheckout)
		}
		lock := s.creationLockOrDefault()
		if err := lock.Acquire(ctx, 1); err != nil {
			return fmt.Errorf("waiting for checkout creation: %w", err)
		}
		defer lock.Release(1)
		if err := s.validateRootOverlap(ctx, destination, id); err != nil {
			return err
		}
		checked, err := s.Store.PhotoCheckout(ctx, id)
		if err != nil {
			return err
		}
		if err := photostore.ValidatePhotoCheckoutRebindDestination(checked, identity); err != nil {
			return err
		}
		return s.mutateCheckout(ctx, func() error {
			latest, err := s.Store.PhotoCheckout(ctx, id)
			if err != nil {
				return err
			}
			if latest.Destination != checked.Destination || latest.DestinationIdentity != checked.DestinationIdentity {
				return photostore.ErrPhotoCheckoutConflict
			}
			if err := s.recheckRootProtection(ctx, root, destination, id, proof); err != nil {
				return err
			}
			return s.Store.BindPhotoCheckout(ctx, id, destination, identity, operationID, observations)
		})
	}, hooks)
}

func (r *CheckoutScanResult) summarize(ctx context.Context, catalog *store.Store, id string) error {
	counts, entries, err := catalog.PhotoCheckoutWorkingSummary(ctx, id, receiptPathLimit)
	if err != nil {
		return err
	}
	for state, count := range counts {
		r.Results[state] += count
	}
	for _, e := range entries {
		r.Paths = append(r.Paths, CheckoutScanPath{Path: e.Path, State: e.WorkingState})
	}
	return nil
}
