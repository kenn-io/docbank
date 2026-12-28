package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// WatchOutcome describes what one stable watched-file observation changed.
type WatchOutcome string

const (
	WatchAdded   WatchOutcome = "added"
	WatchUpdated WatchOutcome = "updated"
	WatchSkipped WatchOutcome = "skipped"
)

// WatchResult binds one watched source to the stable node it created, updated,
// or confirmed unchanged.
type WatchResult struct {
	Node    corestore.Node
	Outcome WatchOutcome
}

func (ing *Ingester) recordWatchedFile(ctx context.Context, watchName, destination, sourceRef string, content localFileContent, tags []string, queue bool) (result WatchResult, err error) {
	existing, _, changed, err := ing.Store.SyncWatchedContent(
		ctx, watchName, sourceRef,
		content.hash, content.size, content.mimeType, queue, content.physical,
	)
	switch {
	case err == nil:
		if !changed {
			result.Node, result.Outcome = existing, WatchSkipped
			return result, nil
		}
		result.Node = existing
		result.Outcome = WatchUpdated
		return result, nil
	case !errors.Is(err, corestore.ErrNotFound):
		return result, err
	}

	parentPath := path.Join(destination, path.Dir(sourceRef))
	parent, err := ing.Store.MkdirAll(ctx, parentPath)
	if err != nil {
		return result, fmt.Errorf("creating watched destination %q: %w", parentPath, err)
	}
	run, err := ing.Store.BeginIngest(ctx, "watch", watchName)
	if err != nil {
		return result, err
	}
	result.Node, err = ing.Store.IngestFileExactTagged(
		ctx, run, parent.ID, path.Base(sourceRef), content.hash, content.size,
		content.mimeType, sourceRef, content.mtime, tags, queue, content.physical,
	)
	if err != nil {
		return result, fmt.Errorf("recording watched source %q: %w", sourceRef, err)
	}
	result.Outcome = WatchAdded
	return result, nil
}

// admitWatchedSource validates a watched file's target. A source the watch has
// not recorded must have its tags before any bytes are published; recorded
// sources whose file is still live keep recording edits. The import transaction checks tags again.
func (ing *Ingester) admitWatchedSource(
	ctx context.Context, watchName, destination, sourceRef string, tags []string,
) (corestore.WatchedTarget, error) {
	sourceRef = filepath.ToSlash(sourceRef)
	if sourceRef == "." || sourceRef == "" || path.IsAbs(sourceRef) ||
		sourceRef == ".." || strings.HasPrefix(sourceRef, "../") ||
		path.Clean(sourceRef) != sourceRef {
		return corestore.WatchedTarget{}, fmt.Errorf("invalid watched source reference %q", sourceRef)
	}
	if err := validateSourcePath(sourceRef); err != nil {
		return corestore.WatchedTarget{}, err
	}
	if err := validateVirtualDestination(destination); err != nil {
		return corestore.WatchedTarget{}, err
	}
	target, err := ing.Store.WatchTarget(ctx, watchName, sourceRef)
	if !errors.Is(err, corestore.ErrNotFound) {
		return target, err
	}
	for _, name := range tags {
		if _, err := ing.Store.ResolveWatchTag(ctx, name); err != nil {
			return corestore.WatchedTarget{}, err
		}
	}
	return corestore.WatchedTarget{Name: path.Base(sourceRef)}, nil
}

func validateVirtualDestination(destination string) error {
	if !strings.HasPrefix(destination, "/") {
		return fmt.Errorf("watched destination %q must be an absolute virtual path", destination)
	}
	for segment := range strings.SplitSeq(destination, "/") {
		if segment == "" {
			continue
		}
		if _, err := vaultrecord.NormalizeName(segment); err != nil {
			return fmt.Errorf("watched destination %q: %w", destination, err)
		}
	}
	return nil
}

type watchFingerprint = localFileFingerprint

type watchObservation struct {
	fingerprint         watchFingerprint
	stableSince         time.Time
	retryAt             time.Time
	processed           bool
	digest              string
	accepted            *watchAcceptedSource
	settlingInterrupted bool
}

type watchRoot struct {
	path     string
	root     *os.Root
	identity fs.FileInfo
}

func (root *watchRoot) Close() error { return root.root.Close() }

func (root *watchRoot) verify() error {
	info, err := os.Lstat(root.path)
	if err != nil {
		return fmt.Errorf("checking watched root %q: %w",
			root.path, errors.Join(ErrSourceChanged, err))
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() ||
		!os.SameFile(info, root.identity) {
		return fmt.Errorf("watched root %q was replaced: %w", root.path, ErrSourceChanged)
	}
	return nil
}

func openWatchDirectory(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if before.Mode()&fs.ModeSymlink != 0 || !before.IsDir() {
		return nil, ErrSourceChanged
	}
	childRoot, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = childRoot.Close()
		}
	}()
	opened, err := childRoot.Stat(".")
	if err != nil {
		return nil, err
	}
	after, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if after.Mode()&fs.ModeSymlink != 0 || !after.IsDir() ||
		!os.SameFile(before, opened) || !os.SameFile(after, opened) {
		return nil, ErrSourceChanged
	}
	success = true
	return childRoot, nil
}

type watchSource struct {
	root *watchRoot
	ref  string
}

func (source watchSource) open() (*os.File, error) {
	if err := source.root.verify(); err != nil {
		return nil, err
	}
	f, err := openWatchFile(source.root.root, source.ref)
	if err != nil {
		return nil, err
	}
	if err := source.root.verify(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

var errWatchFileDenied = errors.New("cannot read file")

func openWatchFile(root *os.Root, ref string) (*os.File, error) {
	parts := strings.Split(ref, "/")
	dir := root
	owned := false
	defer func() {
		if owned {
			_ = dir.Close()
		}
	}()
	for _, component := range parts[:len(parts)-1] {
		child, err := openWatchDirectory(dir, component)
		if err != nil {
			return nil, err
		}
		if owned {
			_ = dir.Close()
		}
		dir, owned = child, true
	}
	name := parts[len(parts)-1]
	before, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if before.Mode()&fs.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return nil, ErrSourceChanged
	}
	f, err := openWatchLeaf(dir, name)
	if errors.Is(err, fs.ErrPermission) && !errors.Is(err, ErrSourceChanged) {
		return nil, fmt.Errorf("%w: %w", errWatchFileDenied, err)
	}
	if err != nil {
		return nil, err
	}
	opened, statErr := f.Stat()
	after, pathErr := dir.Lstat(name)
	if statErr != nil || pathErr != nil || after.Mode()&fs.ModeSymlink != 0 ||
		!after.Mode().IsRegular() || !os.SameFile(before, opened) ||
		!os.SameFile(after, opened) {
		_ = f.Close()
		return nil, errors.Join(ErrSourceChanged, statErr, pathErr)
	}
	return f, nil
}

func (source watchSource) observe(withChange bool) (watchFileState, error) {
	f, err := source.open()
	if err != nil {
		return watchFileState{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return watchFileState{}, err
	}
	mount, identity, err := watchMetadataForFile(f, info)
	if err != nil {
		return watchFileState{}, err
	}
	fingerprint := fingerprintOpenFile(f, info, withChange)
	return watchFileState{fingerprint: fingerprint, mount: mount, identity: identity, info: info}, nil
}

func watchMountForRoot(root *os.Root) (watchMount, error) {
	var noMount watchMount
	f, err := root.Open(".")
	if err != nil {
		return noMount, err
	}
	defer func() { _ = f.Close() }()
	return watchMountForFile(f)
}

// Watcher scans one configured local inbox. Settled observations are in memory,
// so a restart begins a new settle window. Prompt mode skips that delay.
type Watcher struct {
	// QueueImport decides whether to persist a pending admission with this version.
	QueueImport func(context.Context, string, string) bool
	// AfterImport runs outside the mutation gate after a committed add or update.
	// Failed admissions are retried on subsequent reconciliation scans.
	AfterImport      func(context.Context, corestore.Node) error
	process          func(context.Context, string, *watchObservation, localFileOpener) error
	reject           func(context.Context, string, error) error
	excluded         func(context.Context, string) error
	sourceChanged    func(context.Context, string, error) error
	beforeFile       func(context.Context, string) error
	rejected         map[string]struct{}
	immediate        bool
	accessSettled    bool
	ing              *Ingester
	vaultRoot        string
	vaultDirs        []fs.FileInfo
	skipDir          string
	config           config.WatchConfig
	excludes         exclusions
	mutate           func(context.Context, func() error) error
	logger           *slog.Logger
	now              func() time.Time
	beforeDescend    func(string)
	beforeObserve    func(string)
	observeFile      func(watchSource, bool) (watchFileState, error)
	beforeRebind     func(string)
	sourceMount      watchMount
	observations     map[string]watchObservation
	admissions       map[int64]pendingAdmission
	newNotifications func(string, exclusions) (watchNotificationSource, error)
	notifications    watchNotificationSource
	notificationErr  error
	// scanFailure is the fatal scan cause held while admissions remain pending.
	scanFailure error
	// tagHold is why new files were held for an unavailable tag. It stays until
	// every configured tag resolves.
	tagHold error
	// worked records that a scan changed the vault since the worker last
	// parked between scans.
	worked bool
}

type pendingAdmission struct {
	node  corestore.Node
	err   error
	next  time.Time
	delay time.Duration
}

const admissionSummary = "Processing couldn't be queued; retrying automatically."

func (w *Watcher) reportAdmission(ctx context.Context, causes ...error) {
	scanErr := errors.Join(causes...)
	jobs.ReportRetryPending(ctx, len(w.admissions) > 0)
	if len(w.admissions) > 0 {
		summary := admissionSummary
		if scanErr != nil {
			summary = "Watch scan has errors; processing couldn't be queued and will retry automatically."
			if safe := scanSummary(causes); safe != "" {
				summary = safe + " " + admissionSummary
			}
		}
		errs := []error{scanErr}
		for _, id := range slices.Sorted(maps.Keys(w.admissions)) {
			errs = append(errs, w.admissions[id].err)
		}
		jobs.ReportErrorSummary(ctx, errors.Join(errs...), summary)
		return
	}
	jobs.ReportErrorSummary(ctx, scanErr, scanSummary(causes))
}

const otherFailureSummary = "Another watch error occurred; inspect with the Docbank CLI for details."

// scanSummary joins the browser-safe summaries the scan causes carry.
func scanSummary(causes []error) string {
	var summaries []string
	for _, cause := range causes {
		if safe, ok := errors.AsType[*jobs.SummaryError](cause); ok {
			summaries = append(summaries, safe.Summary)
		}
	}
	return strings.Join(noteUnsummarized(summaries, causes), " ")
}

// noteUnsummarized mentions a cause with no browser-safe summary, so it doesn't
// vanish beside the causes that have one.
func noteUnsummarized(summaries []string, causes []error) []string {
	unsummarized := func(cause error) bool {
		_, safe := errors.AsType[*jobs.SummaryError](cause)
		return cause != nil && !safe
	}
	if len(summaries) != 0 && slices.ContainsFunc(causes, unsummarized) {
		return append(summaries, otherFailureSummary)
	}
	return summaries
}

// holdForTag records why new files are held.
func (w *Watcher) holdForTag(tagErr *corestore.TagResolutionError) {
	// The name is already public in the watch's tag_error, so browsers may see it.
	w.tagHold = jobs.WithSummary(tagErr, "New files are held: "+tagErr.Error()+".")
}

// resolveTags returns why the first unresolvable configured tag can't be used.
func (w *Watcher) resolveTags(ctx context.Context) error {
	for _, name := range w.config.Tags {
		if _, err := w.ing.Store.ResolveWatchTag(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// clearTagHold ends a tag hold once every configured tag resolves, and until
// then names a tag that is still unavailable.
func (w *Watcher) clearTagHold(ctx context.Context) {
	if w.tagHold == nil {
		return
	}
	err := w.resolveTags(ctx)
	if tagErr, ok := errors.AsType[*corestore.TagResolutionError](err); ok {
		w.holdForTag(tagErr)
	} else if err == nil {
		w.tagHold = nil
	}
}

// reportWork marks the job busy and records that this scan did work.
func (w *Watcher) reportWork(ctx context.Context) {
	jobs.ReportBusy(ctx, true)
	w.worked = true
}

// NewWatcher validates the non-filesystem portion of one watched inbox.
func NewWatcher(
	ing *Ingester, vaultRoot string, cfg config.WatchConfig,
	mutate func(context.Context, func() error) error, logger *slog.Logger,
) (*Watcher, error) {
	if ing == nil || ing.Store == nil || ing.Blobs == nil {
		return nil, errors.New("watched inbox requires an ingester")
	}
	if mutate == nil {
		return nil, errors.New("watched inbox requires the daemon mutation gate")
	}
	if logger == nil {
		logger = slog.Default()
	}
	excludes, err := validateWatchSettings(cfg)
	if err != nil {
		return nil, err
	}
	return &Watcher{
		ing: ing, vaultRoot: vaultRoot, config: cfg, excludes: excludes, mutate: mutate,
		logger: logger, now: time.Now, observations: make(map[string]watchObservation),
	}, nil
}

// ValidateWatchSettings checks the destination and exclusion rules used by a watcher.
func ValidateWatchSettings(cfg config.WatchConfig) error {
	_, err := validateWatchSettings(cfg)
	return err
}

func validateWatchSettings(cfg config.WatchConfig) (exclusions, error) {
	if err := validateVirtualDestination(cfg.Destination); err != nil {
		return exclusions{}, err
	}
	excludes, err := compileExclusions(cfg.Exclude, cfg.EffectiveExcludePatterns())
	if err != nil {
		return exclusions{}, fmt.Errorf("watch %q exclusions: %w", cfg.Name, err)
	}
	return excludes, nil
}

const watchAccessHint = "Docbank can't read part of this watched folder. Allow access to it (on macOS: System Settings > Privacy & Security > Files & Folders), then restart Docbank to resume the watch."

func (w *Watcher) sourceDenied(err error) error {
	if w.process == nil && errors.Is(err, fs.ErrPermission) {
		return jobs.WithSummary(fmt.Errorf("%w. %s", err, watchAccessHint), watchAccessHint)
	}
	return err
}

// sourceUnopened adds guidance for a source folder that is missing or denied.
func (w *Watcher) sourceUnopened(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return jobs.WithSummary(err, "Source folder not found. Check the path or reconnect the drive, then restart Docbank.")
	}
	return w.sourceDenied(err)
}

// ingestDenied adds the watched-folder guidance unless the vault refused the
// write, which a watched-folder permission change can't fix. A source read
// that failed while feeding a vault write still gets the guidance.
func (w *Watcher) ingestDenied(err error) error {
	_, vault := errors.AsType[vaultWriteError](err)
	_, source := errors.AsType[*SourceAccessError](err)
	if vault && !source {
		return err
	}
	return w.sourceDenied(err)
}

// mutateVault runs fn through the mutation gate and marks a gate failure, which
// fn did not return, as a vault error.
func (w *Watcher) mutateVault(ctx context.Context, fn func() error) error {
	var inner error
	err := w.mutate(ctx, func() error {
		inner = fn()
		return inner
	})
	if err != nil && (inner == nil || !errors.Is(err, inner)) {
		return vaultWriteError{err}
	}
	return err
}

// Run scans immediately, then at the configured interval until cancellation.
func (w *Watcher) Run(ctx context.Context) error {
	jobs.ReportBusy(ctx, false)
	if w.process == nil && w.AfterImport != nil {
		nodes, err := w.ing.Store.PendingWatchImports(ctx, w.config.Name)
		if err != nil {
			return fmt.Errorf("loading pending watch imports: %w", err)
		}
		for _, node := range nodes {
			if w.admissions == nil {
				w.admissions = make(map[int64]pendingAdmission)
			}
			w.admissions[node.ID] = pendingAdmission{node: node}
		}
		if err := w.retryAdmissions(ctx, false); err != nil {
			return err
		}
	}
	jobs.ReportChecking(ctx, true)
	root, err := w.openRoot(ctx)
	jobs.ReportChecking(ctx, false)
	if err != nil {
		for {
			w.reportAdmission(ctx, err)
			if len(w.admissions) == 0 {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-w.nextAdmissionRetry():
				if retryErr := w.retryAdmissions(ctx, false); retryErr != nil {
					return retryErr
				}
			}
		}
	}
	defer func() { _ = root.Close() }()
	return w.run(ctx, root, nil)
}

// run serializes startup, periodic reconciliation, and event-hint scans. The
// collector only records bounded hints; it never starts ingestion work.
func (w *Watcher) run(ctx context.Context, root *watchRoot, beforeScan func()) error {
	var source watchNotificationSource
	degraded := false
	blocked := false
	var notificationFailure, inventoryFailure error
	report := func() {
		w.clearTagHold(ctx)
		w.reportAdmission(ctx, w.tagHold, notificationFailure, inventoryFailure, w.scanFailure)
	}
	retryEnrollment := w.config.CaptureOnChange
	reportFailure := func(err error) {
		if !degraded {
			w.logger.Warn("watch notifications unavailable; polling continues", "watch", w.config.Name, "error", err)
		}
		degraded = true
		notificationFailure = err
		report()
	}
	disable := func(err error) {
		if source != nil {
			_ = source.Close()
			source = nil
			w.notifications = nil
		}
		retryEnrollment = errors.Is(err, fs.ErrNotExist)
		reportFailure(fmt.Errorf("watch %q notifications: %w", w.config.Name, err))
	}
	enroll := func() {
		if !retryEnrollment {
			return
		}
		factory := w.newNotifications
		if factory == nil {
			factory = func(root string, excludes exclusions) (watchNotificationSource, error) {
				return newWatchNotifications(root, excludes)
			}
		}
		candidate, err := factory(root.path, w.excludes)
		if err != nil {
			disable(err)
			return
		}
		source, w.notifications = candidate, candidate
	}
	scan := func(hints watchScanHints) error {
		if beforeScan != nil {
			beforeScan()
		}
		complete, err := w.scanWithHints(ctx, root, hints)
		failure := w.notificationErr
		w.notificationErr = nil
		if failure != nil {
			disable(failure)
		}
		w.scanFailure = nil
		if errors.Is(err, errWatchBlocked) || (err == nil && !complete) {
			if err == nil {
				err = fmt.Errorf("watch %q source inventory incomplete; reconciliation deferred", w.config.Name)
			}
			if !blocked {
				w.logger.Warn("watch source blocks reconciliation; polling continues", "watch", w.config.Name, "error", err)
			}
			blocked = true
			inventoryFailure = err
			report()
			return nil
		}
		if err != nil {
			return w.holdScanFailure(ctx, err, report)
		}
		if complete && blocked {
			w.logger.Info("watch source reconciliation restored", "watch", w.config.Name)
			blocked = false
			inventoryFailure = nil
		}
		if complete && source != nil && degraded {
			w.logger.Info("watch notifications restored", "watch", w.config.Name)
			degraded = false
			notificationFailure = nil
		}
		report()
		return nil
	}
	enroll()
	if err := scan(watchScanHints{Reconcile: true}); err != nil {
		if source != nil {
			_ = source.Close()
			w.notifications = nil
		}
		return err
	}
	ticker := time.NewTicker(w.config.ScanInterval.Std())
	defer ticker.Stop()
	defer func() {
		if source != nil {
			_ = source.Close()
			w.notifications = nil
		}
	}()
	reconcile := func() error {
		if source == nil {
			enroll()
		}
		hints := watchScanHints{Reconcile: true}
		if source != nil {
			hints.Dirty = source.Drain().Dirty
		}
		return scan(hints)
	}
	for {
		var wake <-chan struct{}
		var failures <-chan error
		if source != nil {
			wake, failures = source.Wake(), source.Errors()
		}
		// Settle can ask for a reconciliation scan before the next tick.
		settle, resume := jobs.Park(ctx, w.worked)
		select {
		case <-ctx.Done():
			resume()
			return ctx.Err()
		case <-ticker.C:
			resume()
			w.worked = false
			if err := reconcile(); err != nil {
				return err
			}
		case <-settle:
			resume()
			w.worked = false
			if err := reconcile(); err != nil {
				return err
			}
		case <-wake:
			resume()
			w.worked = false
			hints := source.Drain()
			if err := scan(hints); err != nil {
				return err
			}
		case err := <-failures:
			// Not a scan, so the next park keeps the work already recorded.
			disable(err)
		case <-w.nextAdmissionRetry():
			resume()
			if err := w.retryAdmissions(ctx, false); err != nil {
				return err
			}
			report()
		}
	}
}

// holdScanFailure keeps the watcher alive while admissions remain pending so
// their retry timer can fire; it reports the scan cause beside the admission
// errors. With nothing pending, or once ctx is done, the scan error is fatal.
func (w *Watcher) holdScanFailure(ctx context.Context, err error, report func()) error {
	if len(w.admissions) == 0 || ctx.Err() != nil {
		return err
	}
	w.scanFailure = err
	report()
	return nil
}

var errWatchCheckoutOverlap = errors.New("watch source overlaps checkout destination")

func (w *Watcher) waitForCheckoutSeparation(ctx context.Context, root string) ([]photostore.PhotoCheckout, error) {
	var checkouts []photostore.PhotoCheckout
	err := WaitForCheckoutSeparation(ctx, func(ctx context.Context) error {
		jobs.ReportChecking(ctx, true)
		var err error
		checkouts, err = w.ing.Store.ListPhotoCheckouts(ctx)
		if err != nil {
			return backoff.Permanent(err)
		}
		id, overlaps, err := CheckoutPathOverlap(ctx, checkouts, root)
		var sourceErr *SourceAccessError
		if w.process == nil && errors.As(err, &sourceErr) && errors.Is(sourceErr, fs.ErrPermission) {
			return backoff.Permanent(w.sourceDenied(err))
		}
		if err != nil || overlaps {
			jobs.ReportChecking(ctx, false)
			destination := ""
			for _, checkout := range checkouts {
				if checkout.ID == id {
					destination = checkout.Destination
					break
				}
			}
			return fmt.Errorf("waiting for checkout %s folder \"%s\"; clear or move its copies from the released folder to start watch %q: %w", id, destination, w.config.Name, errors.Join(err, errWatchCheckoutOverlap))
		}
		return nil
	}, func(err error) {
		jobs.ReportError(ctx, err)
		w.logger.Warn("watch is waiting for checkout separation", "watch", w.config.Name, "path", root, "error", err)
	})
	jobs.ReportError(ctx, nil)
	return checkouts, err
}

func (w *Watcher) openRoot(ctx context.Context) (*watchRoot, error) {
	root, err := filepath.EvalSymlinks(w.config.Source)
	if err != nil {
		return nil, fmt.Errorf("opening watch %q source %q: %w",
			w.config.Name, w.config.Source, w.sourceUnopened(err))
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolving watch %q source: %w", w.config.Name, err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("checking watch %q source: %w", w.config.Name, w.sourceUnopened(err))
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("watch %q source %q is not a directory", w.config.Name, root)
	}
	vaultRoot, err := filepath.EvalSymlinks(w.vaultRoot)
	if err != nil {
		return nil, fmt.Errorf("resolving vault root for watch %q: %w", w.config.Name, err)
	}
	overlaps, err := PathsOverlap(ctx, root, vaultRoot)
	if err != nil {
		return nil, fmt.Errorf("checking watch %q source against the vault: %w", w.config.Name, err)
	}
	if overlaps {
		return nil, fmt.Errorf("watch %q source %q overlaps the vault root %q",
			w.config.Name, root, vaultRoot)
	}
	checkouts, err := w.waitForCheckoutSeparation(ctx, root)
	if err != nil {
		return nil, err
	}
	if err := ReleaseClearedCheckoutDestinations(ctx, w.ing.Store, checkouts, root); err != nil {
		return nil, err
	}
	vaultInfo, err := os.Stat(vaultRoot)
	if err != nil {
		return nil, fmt.Errorf("checking vault root for watch %q: %w", w.config.Name, err)
	}
	if !vaultInfo.IsDir() {
		return nil, fmt.Errorf("vault root for watch %q is not a directory", w.config.Name)
	}
	vaultDescriptor, err := os.OpenRoot(vaultRoot)
	if err != nil {
		return nil, fmt.Errorf("pinning vault hierarchy for watch %q: %w", w.config.Name, err)
	}
	vaultDirs, identityErr := watchDirectoryIdentities(ctx, vaultDescriptor)
	closeErr := vaultDescriptor.Close()
	if identityErr != nil || closeErr != nil {
		return nil, fmt.Errorf("reading vault hierarchy for watch %q: %w",
			w.config.Name, errors.Join(identityErr, closeErr))
	}
	descriptor, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("pinning watch %q source: %w", w.config.Name, w.sourceDenied(err))
	}
	success := false
	defer func() {
		if !success {
			_ = descriptor.Close()
		}
	}()
	opened, err := descriptor.Stat(".")
	if err != nil {
		return nil, fmt.Errorf("checking pinned watch %q source: %w", w.config.Name, err)
	}
	current, err := os.Lstat(root)
	if err != nil {
		return nil, fmt.Errorf("rechecking watch %q source: %w", w.config.Name, err)
	}
	if current.Mode()&fs.ModeSymlink != 0 || !current.IsDir() ||
		!os.SameFile(info, opened) || !os.SameFile(current, opened) {
		return nil, fmt.Errorf("watch %q source changed while opening", w.config.Name)
	}
	w.sourceMount, err = watchMountForRoot(descriptor)
	if err != nil {
		return nil, fmt.Errorf("identifying watch %q source mount: %w", w.config.Name, err)
	}
	containsVault, err := watchTreeContainsAnyDirectory(
		ctx, descriptor, w.sourceMount, vaultDirs, w.excludes, "", w.beforeDescend,
	)
	if err != nil {
		return nil, fmt.Errorf("checking watch %q backing hierarchy: %w", w.config.Name, w.sourceDenied(err))
	}
	if containsVault {
		return nil, fmt.Errorf("watch %q source %q contains vault storage through a filesystem alias",
			w.config.Name, root)
	}
	w.vaultDirs = vaultDirs
	success = true
	return &watchRoot{
		path: filepath.Clean(root), root: descriptor, identity: opened,
	}, nil
}

// watchTreeContainsAnyDirectory resolves directory identity through pinned
// handles rather than pathname ancestry. Bind mounts can present any part of
// the vault under an unrelated lexical path, so this check runs before the
// first source file can be ingested. Cross-mount directories are checked for
// an exact vault alias and otherwise remain outside watcher traversal.
func watchTreeContainsAnyDirectory(
	ctx context.Context, dir *os.Root, sourceMount watchMount, targets []fs.FileInfo,
	excludes exclusions, relDir string, beforeDescend func(string),
) (bool, error) {
	info, err := dir.Stat(".")
	if err != nil {
		return false, err
	}
	if matchesWatchDirectory(info, targets) {
		return true, nil
	}
	f, err := dir.Open(".")
	if err != nil {
		return false, err
	}
	entries, readErr := f.ReadDir(-1)
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return false, errors.Join(readErr, closeErr)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		rel := filepath.Join(relDir, entry.Name())
		if excludes.matchRelative(rel) {
			continue
		}
		if !entry.IsDir() {
			continue
		}
		if beforeDescend != nil {
			beforeDescend(rel)
		}
		entryInfo, err := dir.Lstat(entry.Name())
		if err != nil {
			if transientWatchTraversalError(err) {
				continue
			}
			return false, err
		}
		if entryInfo.Mode()&fs.ModeSymlink != 0 || !entryInfo.IsDir() {
			continue
		}
		child, err := openWatchDirectory(dir, entry.Name())
		if err != nil {
			if transientWatchTraversalError(err) {
				continue
			}
			return false, err
		}
		childInfo, err := child.Stat(".")
		if err != nil {
			_ = child.Close()
			if transientWatchTraversalError(err) {
				continue
			}
			return false, err
		}
		if matchesWatchDirectory(childInfo, targets) {
			_ = child.Close()
			return true, nil
		}
		childMount, err := watchMountForRoot(child)
		if err != nil {
			_ = child.Close()
			if transientWatchTraversalError(err) {
				continue
			}
			return false, err
		}
		if sourceMount.same(childMount) {
			contains, childErr := watchTreeContainsAnyDirectory(
				ctx, child, sourceMount, targets, excludes, rel, beforeDescend,
			)
			_ = child.Close()
			if childErr != nil {
				if transientWatchTraversalError(childErr) {
					continue
				}
				return false, childErr
			}
			if contains {
				return true, nil
			}
			continue
		}
		_ = child.Close()
	}
	return false, nil
}

func transientWatchTraversalError(err error) bool {
	return errors.Is(err, ErrSourceChanged) || transientWatchObservationError(err)
}

func matchesWatchDirectory(info fs.FileInfo, targets []fs.FileInfo) bool {
	for _, target := range targets {
		if os.SameFile(info, target) {
			return true
		}
	}
	return false
}

func watchDirectoryIdentities(ctx context.Context, dir *os.Root) ([]fs.FileInfo, error) {
	return collectWatchDirectoryIdentities(ctx, dir, "", nil)
}

// collectWatchDirectoryIdentities snapshots real directory identities under a
// live vault root. Non-directory entries (such as atomic runtime-record or
// staging temp files) are skipped without statting, and directories that
// disappear concurrently are ignored so transient vault activity cannot abort
// watch startup.
func collectWatchDirectoryIdentities(
	ctx context.Context, dir *os.Root, relDir string, beforeEntry func(string),
) ([]fs.FileInfo, error) {
	info, err := dir.Stat(".")
	if err != nil {
		return nil, err
	}
	result := []fs.FileInfo{info}
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	entries, readErr := f.ReadDir(-1)
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rel := path.Join(relDir, entry.Name())
		if beforeEntry != nil {
			beforeEntry(rel)
		}
		if !entry.IsDir() {
			continue
		}
		entryInfo, err := dir.Lstat(entry.Name())
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if entryInfo.Mode()&fs.ModeSymlink != 0 || !entryInfo.IsDir() {
			continue
		}
		child, err := openWatchDirectory(dir, entry.Name())
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		children, childErr := collectWatchDirectoryIdentities(ctx, child, rel, beforeEntry)
		closeErr := child.Close()
		if childErr != nil {
			if errors.Is(childErr, fs.ErrNotExist) {
				if closeErr != nil {
					return nil, closeErr
				}
				continue
			}
			return nil, errors.Join(childErr, closeErr)
		}
		if closeErr != nil {
			return nil, closeErr
		}
		result = append(result, children...)
	}
	return result, nil
}

// PathsOverlap reports lexical or filesystem-identity ancestry. Storage and
// watched-inbox admission share this check so an aliased vault directory
// cannot become its own input or secondary namespace.
func PathsOverlap(ctx context.Context, left, right string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if pathContains(left, right) || pathContains(right, left) {
		return true, nil
	}
	resolvedLeft, err := resolveExistingPathPrefixContext(ctx, left)
	if err != nil {
		return false, fmt.Errorf("resolving path %q: %w", left, err)
	}
	resolvedRight, err := resolveExistingPathPrefixContext(ctx, right)
	if err != nil {
		return false, fmt.Errorf("resolving path %q: %w", right, err)
	}
	if pathContains(resolvedLeft, resolvedRight) ||
		pathContains(resolvedRight, resolvedLeft) {
		return true, nil
	}
	var missingErr error
	for _, pair := range [][2]string{{left, right}, {right, left}} {
		overlaps, err := existingAncestorMatchesContext(ctx, pair[0], pair[1])
		if CheckoutPathMissing(err) {
			if missingErr == nil {
				missingErr = err
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if overlaps {
			return true, nil
		}
	}
	return false, missingErr
}

// resolveExistingPathPrefix resolves aliases in the nearest existing prefix
// while retaining any missing suffix for containment comparisons.
func resolveExistingPathPrefixContext(ctx context.Context, pathname string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	resolved, err := pathresolve.EvalSymlinksAllowMissing(pathname)
	if err != nil {
		return "", fmt.Errorf("resolving existing path prefix: %w", err)
	}
	return resolved, nil
}

// WatchBindingOverlap reports whether one filesystem store binding can expose
// its managed objects through a configured watched inbox.
func WatchBindingOverlap(ctx context.Context, watches []config.WatchConfig, binding config.StoreBindingConfig) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if binding.Kind != "filesystem" {
		return "", false, nil
	}
	for _, watch := range watches {
		overlap, err := PathsOverlap(ctx, watch.Source, binding.Path)
		if err != nil && !CheckoutPathMissing(err) {
			return watch.Name, false, err
		}
		if !overlap {
			overlap, err = existingPathPrefixMatchesWatch(ctx, binding.Path, watch)
			if err != nil {
				var pathErr *os.PathError
				if errors.As(err, &pathErr) && pathErr.Op == "open" && pathErr.Path == watch.Source && CheckoutPathMissing(err) {
					continue
				}
				return watch.Name, false, err
			}
		}
		if overlap {
			return watch.Name, true, nil
		}
	}
	return "", false, nil
}

// existingPathPrefixMatchesWatch catches mount aliases that pathname
// resolution cannot expose. It uses the watcher's confined traversal so an
// unrelated mounted tree is not recursively searched. The whole configured
// watch root remains protected even when an exclusion currently hides part of
// it; removing an exclusion must not turn an existing store into watcher input.
func existingPathPrefixMatchesWatch(ctx context.Context, pathname string, watch config.WatchConfig) (bool, error) {
	prefix, ok, err := existingDirectoryPrefix(ctx, pathname)
	if err != nil || !ok {
		return false, err
	}
	return watchTreeContainsAny(ctx, watch, []fs.FileInfo{prefix})
}

// existingDirectoryPrefix returns the identity of pathname's nearest existing
// prefix. It reports false when that prefix is not a directory or no prefix
// exists.
func existingDirectoryPrefix(ctx context.Context, pathname string) (fs.FileInfo, bool, error) {
	current, err := filepath.Abs(pathname)
	if err != nil {
		return nil, false, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		info, err := os.Stat(current)
		if err == nil {
			return info, info.IsDir(), nil
		}
		if !CheckoutPathMissing(err) {
			return nil, false, fmt.Errorf("checking path prefix \"%s\": %w", current, err)
		}
		parent := filepath.Dir(current)
		if parent == current {
			// Windows drive and UNC roots can be unavailable while their
			// configured stores remain active but offline. With no observable
			// prefix, there is no filesystem identity to compare to the watch.
			return nil, false, nil
		}
		current = parent
	}
}

// watchTreeContainsAny reports whether any target directory appears in the
// watch source's confined traversal.
func watchTreeContainsAny(ctx context.Context, watch config.WatchConfig, targets []fs.FileInfo) (bool, error) {
	root, err := os.OpenRoot(watch.Source)
	if err != nil {
		return false, fmt.Errorf("opening watch %q source %q: %w", watch.Name, watch.Source, err)
	}
	mount, mountErr := watchMountForRoot(root)
	if mountErr != nil {
		_ = root.Close()
		return false, fmt.Errorf("identifying watch %q source mount: %w", watch.Name, mountErr)
	}
	contains, traversalErr := watchTreeContainsAnyDirectory(
		ctx, root, mount, targets, exclusions{}, "", nil,
	)
	closeErr := root.Close()
	if traversalErr != nil || closeErr != nil {
		return false, fmt.Errorf("reading watch %q source tree: %w",
			watch.Name, errors.Join(traversalErr, closeErr))
	}
	return contains, nil
}

// existingAncestorMatches supplements filepath.Rel with filesystem identity.
// It catches case, normalization, and mount aliases whose lexical paths do
// not reveal that one directory is inside the other.
func existingAncestorMatchesContext(ctx context.Context, pathname, protected string) (bool, error) {
	protectedInfo, err := os.Stat(protected)
	if err != nil {
		return false, fmt.Errorf("checking protected path %q: %w", protected, err)
	}
	current := pathname
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		info, statErr := os.Stat(current)
		if statErr == nil && os.SameFile(info, protectedInfo) {
			return true, nil
		}
		if statErr != nil && !CheckoutPathMissing(statErr) {
			return false, fmt.Errorf("checking path ancestor %q: %w", current, statErr)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false, nil
		}
		current = parent
	}
}

func pathContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && (rel == "." ||
		(rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

func (w *Watcher) scan(ctx context.Context, root *watchRoot) error {
	_, err := w.scanWithHints(ctx, root, watchScanHints{Reconcile: true})
	return err
}

func admissionSettled(err error) bool {
	return err == nil || errors.Is(err, processingstore.ErrRenditionJobTerminal) || errors.Is(err, processingstore.ErrRenditionJobOperatorRequired)
}

func (w *Watcher) clearAdmissions(ctx context.Context, nodes []corestore.Node) {
	if len(nodes) == 0 {
		return
	}
	if err := w.mutate(ctx, func() error { return w.ing.Store.ClearPendingWatchImports(ctx, nodes) }); err != nil {
		w.logger.Warn("clearing pending watch imports", "watch", w.config.Name, "error", err)
	}
}

func (w *Watcher) retryAdmissions(ctx context.Context, scan bool) error {
	if len(w.admissions) == 0 {
		return nil
	}
	now := w.now()
	busy := false
	var settled []corestore.Node
	for id, pending := range w.admissions {
		if now.Before(pending.next) && (!scan || pending.delay != 0) {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if !busy {
			jobs.ReportBusy(ctx, true)
			busy = true
		}
		err := w.AfterImport(ctx, pending.node)
		if !admissionSettled(err) {
			pending.err = err
			if pending.delay == 0 {
				pending.delay = 5 * time.Second
			} else {
				pending.delay = min(pending.delay*2, 10*time.Minute)
			}
			pending.next = w.now().Add(pending.delay)
			w.admissions[id] = pending
		} else {
			delete(w.admissions, id)
			settled = append(settled, pending.node)
			w.worked = true
		}
	}
	// Record completed retries even if shutdown interrupted the pass.
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), jobs.DrainTimeout)
	defer cancel()
	w.clearAdmissions(drain, settled)
	if busy {
		jobs.ReportBusy(ctx, false)
	}
	return ctx.Err()
}

func (w *Watcher) nextAdmissionRetry() <-chan time.Time {
	var next time.Time
	for _, pending := range w.admissions {
		if !pending.next.IsZero() && (next.IsZero() || pending.next.Before(next)) {
			next = pending.next
		}
	}
	if next.IsZero() {
		return nil
	}
	return time.After(max(0, next.Sub(w.now())))
}

// scanChecking scans the tree, reporting checking until one scan has read the
// folder without error. Later scans are routine and stay quiet.
func (w *Watcher) scanChecking(ctx context.Context, root *watchRoot, seen map[string]struct{}, hints watchScanHints, inventory *watchInventory) error {
	if !w.accessSettled {
		jobs.ReportChecking(ctx, true)
		defer jobs.ReportChecking(ctx, false)
	}
	err := w.scanDirectory(ctx, root, root.root, "", seen, hints, inventory)
	w.accessSettled = w.accessSettled || err == nil
	return err
}

func (w *Watcher) scanWithHints(ctx context.Context, root *watchRoot, hints watchScanHints) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := w.retryAdmissions(ctx, true); err != nil {
		return false, err
	}
	if w.notifications != nil {
		w.notifications.BeginScan()
	}
	seen := make(map[string]struct{}, len(w.observations))
	var inventory *watchInventory
	if w.process == nil {
		inventory = &watchInventory{files: make(map[string]watchInventoryEntry), present: make(map[string]struct{}), complete: true,
			listed: make(map[string]struct{}), skipped: make(map[string]struct{}),
			known: make(map[string]struct{}), knownDirs: make(map[string]struct{})}
		for rel, observation := range w.observations {
			inventory.known[rel] = struct{}{}
			for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
				inventory.known[dir] = struct{}{}
				inventory.knownDirs[dir] = struct{}{}
			}
			if hints.matches(rel) {
				observation.processed = false
				w.observations[rel] = observation
			}
		}
	}
	if err := w.scanChecking(ctx, root, seen, hints, inventory); err != nil {
		return false, fmt.Errorf("scanning watch %q: %w", w.config.Name, err)
	}
	retained := make(map[string]struct{})
	if inventory != nil {
		// A complete inventory settles renames before importing. An incomplete
		// one still imports settled files, but holds back new paths that could
		// be renames of accepted sources it did not see.
		var deferred map[string]struct{}
		if inventory.complete {
			var err error
			deferred, retained, err = w.rebindCandidates(ctx, root, inventory)
			if err != nil {
				return false, err
			}
			if err := w.reconcileSourcePresence(ctx, inventory, deferred, retained); err != nil {
				if errors.Is(err, ErrRetryLater) {
					return false, nil
				}
				return false, err
			}
		} else {
			deferred = possibleRenameTargets(w.observations, inventory)
		}
		var pending []pendingWatch
		for _, rel := range inventory.order {
			if _, skip := deferred[rel]; skip {
				continue
			}
			entry := inventory.files[rel]
			source := watchSource{root: root, ref: rel}
			observation, ready, err := w.settleObservation(ctx, source, entry.state, entry.observedAt, seen, hints)
			if ready {
				pending = append(pending, pendingWatch{source: source, state: entry.state, observation: observation})
			}
			if len(pending) == localBatchSize || err != nil {
				if flushErr := w.flushWatch(ctx, pending, seen, inventory); flushErr != nil {
					return false, flushErr
				}
				pending = pending[:0]
			}
			if err != nil {
				if err := w.finishObservation(ctx, rel, entry.state, observation, seen, WatchResult{}, err); err != nil {
					return false, err
				}
			}
		}
		if err := w.flushWatch(ctx, pending, seen, inventory); err != nil {
			return false, err
		}
		if !inventory.complete {
			// Unseen paths may only be unreadable: keep their accepted evidence
			// and subscriptions until a complete pass, but time unseen must not
			// count toward settling.
			for rel := range w.observations {
				if _, observed := inventory.files[rel]; !observed {
					w.interruptSettling(rel)
				}
			}
			if len(inventory.blocked) != 0 {
				return false, fmt.Errorf("scanning watch %q: %w", w.config.Name, errors.Join(inventory.blocked...))
			}
			return false, nil
		}
	}
	if w.notifications != nil && w.notificationErr == nil {
		w.notificationErr = w.notifications.EndScan()
	}
	for rel := range w.observations {
		if _, exists := seen[rel]; !exists {
			if _, keep := retained[rel]; !keep {
				delete(w.observations, rel)
			}
		}
	}
	for rel := range w.rejected {
		if _, exists := seen[rel]; !exists {
			delete(w.rejected, rel)
		}
	}
	return true, nil
}

// reconcileSourcePresence records which watched sources a complete inventory
// proves gone or present. Unsettled rename candidates and skipped paths keep
// their prior marks. An unchanged inventory takes no mutation gate or write lock.
func (w *Watcher) reconcileSourcePresence(ctx context.Context, inventory *watchInventory, deferred, retained map[string]struct{}) error {
	unsettled := slices.Collect(maps.Keys(deferred))
	unsettled = append(unsettled, slices.Collect(maps.Keys(retained))...)
	unsettled = append(unsettled, slices.Collect(maps.Keys(inventory.skipped))...)
	presence := store.WatchPresenceScan{
		RegularFiles:  slices.Collect(maps.Keys(inventory.files)),
		ListedDirs:    slices.Collect(maps.Keys(inventory.listed)),
		ListedEntries: slices.Collect(maps.Keys(inventory.present)),
		Unsettled:     unsettled, Excluded: w.excludes.matchRelative,
	}
	changed, err := w.ing.Store.WatchSourcePresenceChanged(ctx, w.config.Name, presence)
	if err != nil || !changed {
		return err
	}
	w.reportWork(ctx)
	defer jobs.ReportBusy(ctx, false)
	return w.mutate(ctx, func() error {
		// Files settle against real mtimes, but absence is a vault timestamp.
		return w.ing.Store.ReconcileWatchSourcePresence(ctx, w.config.Name, presence, corestore.Now())
	})
}

// unreadableDirectoryError marks a directory whose own entries could not be
// listed, as opposed to a failure somewhere below it.
type unreadableDirectoryError struct{ err error }

func (e *unreadableDirectoryError) Error() string { return "listing directory: " + e.err.Error() }
func (e *unreadableDirectoryError) Unwrap() error { return e.err }

// reportsHeldEntry reports whether a transient observation failure must be
// reported rather than skipped. A one-shot push never scans again, so an entry
// another program holds open, such as a Windows sharing or lock violation,
// would otherwise be left out silently. A watch scan retries it later, and an
// entry that disappeared needs no report.
func (w *Watcher) reportsHeldEntry(err error) bool {
	return w.immediate && w.reject != nil && !errors.Is(err, fs.ErrNotExist)
}

// rejectEntry reports an unreadable file or directory once, until it becomes
// readable or disappears, and lets the scan continue with its siblings.
func (w *Watcher) rejectEntry(ctx context.Context, rel string, err error, seen map[string]struct{}) error {
	seen[rel] = struct{}{}
	delete(w.observations, rel)
	if _, reported := w.rejected[rel]; reported {
		return nil
	}
	w.rejected[rel] = struct{}{}
	return w.reject(ctx, rel, err)
}

var errWatchBlocked = errors.New("other files are still imported, but renames and deletions wait until this is fixed")

const watchBlockedFilesSummary = "Docbank can't read one or more files. Other files are still imported. Give Docbank read access, or rename files or folders whose names it can't read, and it will retry automatically. Run docbank watch list to see them."

func (inventory *watchInventory) blockDeniedFile(rel string, err error) bool {
	if inventory == nil || !errors.Is(err, errWatchFileDenied) {
		return false
	}
	inventory.blockFile(rel, "can't open the file", "Give Docbank read access, and it will retry automatically.")
	return true
}

func (inventory *watchInventory) blockFile(rel, problem, fix string) {
	inventory.complete = false
	err := fmt.Errorf("%s %q: %w. %s", problem, rel, errWatchBlocked, fix)
	inventory.blocked = append(inventory.blocked, jobs.WithSummary(err, watchBlockedFilesSummary))
}

// blockWatchPath skips a known path whose structure changed and defers
// reconciliation until it is restored. Time spent hidden behind the change
// must not count toward settling anything below rel.
func (w *Watcher) blockWatchPath(inventory *watchInventory, rel, reason string) {
	w.interruptSettlingTree(rel)
	inventory.complete = false
	inventory.blocked = append(inventory.blocked, fmt.Errorf("watched source %q %s: %w", rel, reason, errWatchBlocked))
}

// Only hold files for missing tags, trashed documents, or taken names. A joined
// rollback or cleanup failure must still fail the scan.
func onlyHeldWatchErrors(err error) bool {
	if err == corestore.ErrWatchSourceTrashed || err == corestore.ErrExists { //nolint:errorlint // Inspect each joined cause separately.
		return true
	}
	if _, ok := err.(*corestore.TagResolutionError); ok { //nolint:errorlint // errors.As would also match a tag failure joined with others.
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if cause != nil && !onlyHeldWatchErrors(cause) {
				return false
			}
		}
		return len(causes) != 0
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyHeldWatchErrors(cause)
	}
	return false
}

func retryableWatchCollectionError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// A confirmed replacement remains retryable when Windows also reports
	// access denied while opening the new directory. Permission failures without
	// this source-change evidence remain permanent collection failures.
	if errors.Is(err, ErrSourceChanged) {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if cause != nil && !retryableWatchCollectionError(cause) {
				return false
			}
		}
		return true
	}
	if cause := errors.Unwrap(err); cause != nil {
		return retryableWatchCollectionError(cause)
	}
	return errors.Is(err, ErrSourceChanged) || transientWatchObservationError(err)
}

func (w *Watcher) scanDirectory(
	ctx context.Context, root *watchRoot, dir *os.Root, relDir string,
	seen map[string]struct{}, hints watchScanHints, inventory *watchInventory,
) error {
	if err := root.verify(); err != nil {
		return err
	}
	f, err := dir.Open(".")
	if err != nil {
		failure := &unreadableDirectoryError{err: w.sourceDenied(err)}
		if inventory != nil && retryableWatchCollectionError(failure) {
			w.interruptSettlingTree(relDir)
		}
		return failure
	}
	entries, readErr := f.ReadDir(-1)
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		failure := &unreadableDirectoryError{err: w.sourceDenied(errors.Join(readErr, closeErr))}
		if inventory != nil && retryableWatchCollectionError(failure) {
			w.interruptSettlingTree(relDir)
		}
		return failure
	}
	if inventory != nil {
		inventory.listed[relDir] = struct{}{}
	}
	if w.notifications != nil && w.notificationErr == nil {
		w.notificationErr = w.notifications.AddDirectory(relDir, len(entries))
	}
	slices.SortFunc(entries, func(left, right os.DirEntry) int {
		return strings.Compare(left.Name(), right.Name())
	})
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel := path.Join(relDir, entry.Name())
		if inventory != nil {
			inventory.present[rel] = struct{}{}
		}
		filePath := filepath.Join(root.path, filepath.FromSlash(rel))
		if w.excludes.match(root.path, filePath) {
			if inventory != nil {
				inventory.skipped[rel] = struct{}{}
				if _, known := inventory.known[rel]; known {
					w.blockWatchPath(inventory, rel, "became excluded")
					continue
				}
			}
			if w.excluded != nil {
				if err := w.excluded(ctx, rel); err != nil {
					return err
				}
			}
			continue
		}
		info, err := dir.Lstat(entry.Name())
		if err != nil {
			if inventory != nil {
				if retryableWatchCollectionError(err) {
					w.interruptSettlingTree(rel)
					inventory.complete = false
					continue
				}
				return fmt.Errorf("checking entry %q: %w", rel, err)
			}
			if transientWatchObservationError(err) && !w.reportsHeldEntry(err) {
				continue
			}
			if w.reject != nil {
				if err := w.rejectEntry(ctx, rel, err, seen); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("checking entry %q: %w", rel, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if inventory != nil {
				if _, known := inventory.knownDirs[rel]; known {
					w.blockWatchPath(inventory, rel, "became a symlink")
					continue
				}
			}
			if w.excluded != nil {
				if err := w.excluded(ctx, rel); err != nil {
					return err
				}
			}
			continue
		}
		nameErr := validateSourcePath(rel)
		if inventory != nil && nameErr != nil && (info.IsDir() || info.Mode().IsRegular()) {
			inventory.blockFile(rel, "can't read the file or folder name", "Rename the file or folder, and Docbank will retry automatically.")
			continue
		}
		if info.IsDir() {
			if w.beforeDescend != nil {
				w.beforeDescend(rel)
			}
			child, err := openWatchDirectory(dir, entry.Name())
			err = w.sourceDenied(err)
			if err != nil {
				if inventory != nil {
					if retryableWatchCollectionError(err) {
						w.interruptSettlingTree(rel)
						inventory.complete = false
						continue
					}
					return fmt.Errorf("opening directory %q: %w", rel, err)
				}
				if errors.Is(err, ErrSourceChanged) ||
					(transientWatchObservationError(err) && !w.reportsHeldEntry(err)) {
					continue
				}
				if w.reject != nil {
					if err := w.rejectEntry(ctx, rel, err, seen); err != nil {
						return err
					}
					continue
				}
				return fmt.Errorf("opening directory %q: %w", rel, err)
			}
			childInfo, infoErr := child.Stat(".")
			if infoErr != nil {
				_ = child.Close()
				if inventory != nil && retryableWatchCollectionError(infoErr) {
					w.interruptSettlingTree(rel)
					inventory.complete = false
					continue
				}
				return fmt.Errorf("checking directory %q identity: %w", rel, infoErr)
			}
			if isDirectory(childInfo, w.skipDir) {
				_ = child.Close()
				if w.excluded != nil {
					if err := w.excluded(ctx, rel); err != nil {
						return err
					}
				}
				continue
			}
			if matchesWatchDirectory(childInfo, w.vaultDirs) {
				_ = child.Close()
				return fmt.Errorf("directory %q is vault storage through a filesystem alias", rel)
			}
			childMount, mountErr := watchMountForRoot(child)
			if mountErr != nil {
				_ = child.Close()
				if inventory != nil && retryableWatchCollectionError(mountErr) {
					w.interruptSettlingTree(rel)
					inventory.complete = false
					continue
				}
				return fmt.Errorf("checking directory %q filesystem boundary: %w", rel, mountErr)
			}
			if !w.sourceMount.same(childMount) {
				if inventory != nil {
					inventory.skipped[rel] = struct{}{}
					if _, known := inventory.known[rel]; known {
						_ = child.Close()
						w.blockWatchPath(inventory, rel, "crossed a filesystem boundary")
						continue
					}
				}
				_ = child.Close()
				if w.excluded != nil {
					if err := w.excluded(ctx, rel); err != nil {
						return err
					}
				}
				continue
			}
			scanErr := w.scanDirectory(ctx, root, child, rel, seen, hints, inventory)
			_ = child.Close()
			if scanErr != nil {
				if inventory != nil {
					if retryableWatchCollectionError(scanErr) {
						w.interruptSettlingTree(rel)
						inventory.complete = false
						continue
					}
					return fmt.Errorf("scanning directory %q: %w", rel, scanErr)
				}
				if errors.Is(scanErr, ErrSourceChanged) && !w.immediate {
					continue
				}
				if unreadable, ok := errors.AsType[*unreadableDirectoryError](scanErr); ok && w.reject != nil {
					if err := w.rejectEntry(ctx, rel, unreadable.err, seen); err != nil {
						return err
					}
					continue
				}
				return scanErr
			}
			if inventory == nil {
				delete(w.rejected, rel)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			if inventory != nil {
				if _, known := inventory.known[rel]; known {
					w.blockWatchPath(inventory, rel, "became nonregular")
					continue
				}
			}
			if w.excluded != nil {
				if err := w.excluded(ctx, rel); err != nil {
					return err
				}
			}
			continue
		}
		if inventory != nil {
			if _, wasDir := inventory.knownDirs[rel]; wasDir {
				w.blockWatchPath(inventory, rel, "became a file")
				continue
			}
		}
		if nameErr != nil {
			if w.reject != nil {
				if err := w.rejectEntry(ctx, rel, nameErr, seen); err != nil {
					return err
				}
				continue
			}
			return nameErr
		}
		if w.beforeFile != nil {
			if err := w.beforeFile(ctx, rel); err != nil {
				if errors.Is(err, filepath.SkipDir) {
					continue
				}
				return err
			}
		}
		source := watchSource{root: root, ref: rel}
		if w.beforeObserve != nil {
			w.beforeObserve(rel)
		}
		observe := source.observe
		if w.observeFile != nil {
			observe = func(withChange bool) (watchFileState, error) { return w.observeFile(source, withChange) }
		}
		state, err := observe(w.process == nil || !w.immediate)
		if inventory.blockDeniedFile(rel, err) {
			continue
		}
		if err != nil {
			err = w.sourceDenied(err)
			if inventory != nil {
				if retryableWatchCollectionError(err) {
					w.interruptSettling(rel)
					inventory.complete = false
					continue
				}
				return fmt.Errorf("observing entry %q: %w", rel, err)
			}
			if errors.Is(err, ErrSourceChanged) {
				if w.immediate && w.sourceChanged != nil {
					if changeErr := w.sourceChanged(ctx, rel, err); changeErr != nil {
						return changeErr
					}
					seen[rel] = struct{}{}
					continue
				}
				w.interruptSettling(rel)
				if w.immediate {
					return err
				}
				continue
			}
			if transientWatchObservationError(err) && !w.reportsHeldEntry(err) {
				w.interruptSettling(rel)
				continue
			}
			if w.reject != nil {
				if err := w.rejectEntry(ctx, rel, err, seen); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("checking entry %q: %w", rel, err)
		}
		if !w.sourceMount.same(state.mount) {
			if inventory != nil {
				inventory.skipped[rel] = struct{}{}
				if _, known := inventory.known[rel]; known {
					w.blockWatchPath(inventory, rel, "crossed a filesystem boundary")
					continue
				}
			}
			if w.excluded != nil {
				if err := w.excluded(ctx, rel); err != nil {
					return err
				}
			}
			continue
		}
		observedAt := w.now()
		if inventory != nil {
			inventory.files[rel] = watchInventoryEntry{state: state, observedAt: observedAt}
			inventory.order = append(inventory.order, rel)
			continue
		}
		if err := w.processObservation(ctx, source, state, observedAt, seen, hints); err != nil {
			return err
		}
	}
	return nil
}

func (w *Watcher) settleObservation(ctx context.Context, source watchSource, state watchFileState, observedAt time.Time, seen map[string]struct{}, hints watchScanHints) (watchObservation, bool, error) {
	rel := source.ref
	fingerprint := state.fingerprint
	var err error
	seen[rel] = struct{}{}
	observation, exists := w.observations[rel]
	fingerprintChanged := !exists || !observation.fingerprint.matches(fingerprint)
	if fingerprintChanged || observation.settlingInterrupted {
		observation = watchObservation{
			fingerprint: fingerprint, stableSince: observedAt, digest: observation.digest, accepted: observation.accepted,
		}
		w.observations[rel] = observation
	}
	if hints.matches(rel) && exists {
		observation.processed = false
	}
	// A matching native change time vouches for the bytes between periodic scans.
	if observation.digest != "" && (hints.matches(rel) || fingerprintChanged || (hints.Reconcile && fingerprint.change == 0)) {
		var digest string
		digest, err = source.digest(ctx, fingerprint)
		if err == nil && digest != observation.digest {
			observation = watchObservation{
				fingerprint: fingerprint, stableSince: observedAt, digest: digest, accepted: observation.accepted,
			}
			w.observations[rel] = observation
		}
	}

	if err == nil {
		minimumAge := w.config.MinimumAge.Std()
		if observation.processed || observedAt.Before(observation.retryAt) {
			return observation, false, nil
		}
		if (!w.immediate && !w.config.CaptureOnChange && observedAt.Sub(observation.stableSince) < w.config.SettleTime.Std()) ||
			(minimumAge > 0 && observedAt.Sub(time.Unix(0, fingerprint.modTime)) < minimumAge) {
			return observation, false, nil
		}
	}
	return observation, err == nil, err
}

func (w *Watcher) processObservation(ctx context.Context, source watchSource, state watchFileState, observedAt time.Time, seen map[string]struct{}, hints watchScanHints) error {
	observation, ready, err := w.settleObservation(ctx, source, state, observedAt, seen, hints)
	if ready {
		w.reportWork(ctx)
		defer jobs.ReportBusy(ctx, false)
		err = w.process(ctx, source.ref, &observation, source.open)
	} else if err == nil {
		return nil
	}
	return w.finishObservation(ctx, source.ref, state, observation, seen, WatchResult{}, err)
}

type pendingWatch struct {
	target      corestore.WatchedTarget
	queue       bool
	source      watchSource
	state       watchFileState
	observation watchObservation
	result      WatchResult
}

func (w *Watcher) flushWatch(ctx context.Context, batch []pendingWatch, seen map[string]struct{}, inventory *watchInventory) error {
	if len(batch) == 0 {
		return nil
	}
	w.reportWork(ctx)
	defer jobs.ReportBusy(ctx, false)
	cfg := w.config
	pending := make([]pendingLocalFile, len(batch))
	recorded := false
	err := w.mutateVault(ctx, func() error {
		return w.ing.Blobs.WithMutation(ctx, func() error {
			prepareBatch(pending, func(i int) (localFileContent, error) {
				f := &batch[i]
				target, err := w.ing.admitWatchedSource(ctx, cfg.Name, cfg.Destination, f.source.ref, cfg.Tags)
				if err != nil {
					return localFileContent{}, err
				}
				f.target = target
				return w.ing.prepareLocalFileWith(ctx, f.source.open, f.source.ref, nil, &f.state.fingerprint)
			})
			for i := range batch {
				file := &pending[i]
				if file.err == nil {
					f, content := &batch[i], file.content
					f.queue = w.QueueImport != nil && !f.target.Matches(content.hash, content.size) && w.QueueImport(ctx, content.mimeType, f.target.Name)
					f.result, file.err = w.ing.recordWatchedFile(ctx, cfg.Name, cfg.Destination, f.source.ref, content, cfg.Tags, f.queue)
				}
				if file.content.hash != "" {
					file.err = mutationCleanupResult(file.err, w.ing.cleanupLoose(ctx, file.content.hash))
				}
			}
			recorded = true
			return nil
		})
	})
	if !recorded {
		batch = batch[:1]
		pending[0].err = err
	}
	if firstErr := w.finishBatch(ctx, batch, pending, seen, inventory); firstErr != nil || !recorded {
		return firstErr
	}
	return err
}

func (w *Watcher) finishBatch(ctx context.Context, batch []pendingWatch, pending []pendingLocalFile, seen map[string]struct{}, inventory *watchInventory) error {
	// Give all committed files one drain window after releasing the mutation gate.
	admission, cancel := context.WithTimeout(context.WithoutCancel(ctx), jobs.DrainTimeout)
	defer cancel()
	var settled []corestore.Node
	var firstErr error
	for i, f := range batch {
		finishCtx, fileErr := ctx, pending[i].err
		inventory.blockDeniedFile(f.source.ref, fileErr)
		if fileErr == nil {
			finishCtx = admission
		}
		if tagErr, ok := errors.AsType[*corestore.TagResolutionError](fileErr); ok && onlyHeldWatchErrors(fileErr) {
			if w.tagHold == nil {
				w.logger.Warn("watch is holding new files for an unavailable tag", "watch", w.config.Name, "error", tagErr)
			}
			w.holdForTag(tagErr)
		}
		if errors.Is(fileErr, corestore.ErrExists) && onlyHeldWatchErrors(fileErr) {
			w.logger.Warn("skipping this watched file because its name is taken in Docbank", "watch", w.config.Name, "source", f.source.ref, "error", fileErr)
			f.observation.processed, f.observation.accepted, f.observation.retryAt = true, nil, time.Time{}
			w.observations[f.source.ref] = f.observation
			continue
		}
		if errors.Is(fileErr, corestore.ErrWatchSourceTrashed) && onlyHeldWatchErrors(fileErr) {
			if f.observation.retryAt.IsZero() {
				w.logger.Warn("skipping this watched file while its document is in trash; restore the document to resume", "watch", w.config.Name, "source", f.source.ref, "error", fileErr)
			}
			fileErr = &RetryAfterError{After: max(w.config.SettleTime.Std(), time.Second), Err: fileErr}
		}
		err := w.finishObservation(finishCtx, f.source.ref, f.state, f.observation, seen, f.result, fileErr)
		if err != nil && firstErr == nil && !onlyHeldWatchErrors(err) {
			firstErr = err
		}
		if pending[i].err != nil || f.result.Outcome == WatchSkipped || w.AfterImport == nil {
			continue
		}
		node := f.result.Node
		if err := w.AfterImport(admission, node); !admissionSettled(err) {
			if w.admissions == nil {
				w.admissions = make(map[int64]pendingAdmission)
			}
			w.admissions[node.ID] = pendingAdmission{node: node, err: err, next: w.now().Add(5 * time.Second)}
			w.logger.Warn("watched inbox processing admission failed", "watch", w.config.Name, "node_id", node.ID, "error", err)
		} else {
			delete(w.admissions, node.ID)
			if f.queue {
				settled = append(settled, node)
			}
		}
	}
	w.clearAdmissions(admission, settled)
	return firstErr
}

func retryWatchObservation(err error) bool {
	return errors.Is(err, ErrSourceChanged) || errors.Is(err, errWatchFileDenied) || errors.Is(err, ErrRetryLater) || transientWatchObservationError(err)
}

func (w *Watcher) finishObservation(ctx context.Context, rel string, state watchFileState, observation watchObservation, seen map[string]struct{}, result WatchResult, err error) error {
	if access, ok := errors.AsType[*SourceAccessError](err); ok && w.reject != nil &&
		!errors.Is(err, ErrSourceChanged) &&
		(!transientWatchObservationError(err) || w.reportsHeldEntry(err)) {
		if err := w.rejectEntry(ctx, rel, access.Err, seen); err != nil {
			return err
		}
		return nil
	}
	if errors.Is(err, ErrSourceChanged) && w.immediate && w.sourceChanged != nil {
		if changeErr := w.sourceChanged(ctx, rel, err); changeErr != nil {
			return changeErr
		}
		return nil
	}
	if retry, ok := errors.AsType[*RetryAfterError](err); ok && !w.immediate {
		observation.retryAt = w.now().Add(retry.After)
		w.observations[rel] = observation
		return nil
	}
	if retryWatchObservation(err) {
		if w.immediate {
			return err
		}
		if observation.digest == "" && observation.accepted == nil {
			delete(w.observations, rel)
		} else {
			observation.processed = false
			observation.stableSince = w.now()
			w.observations[rel] = observation
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("ingesting %q: %w", rel, w.ingestDenied(err))
	}
	delete(w.rejected, rel)
	observation.processed, observation.retryAt = true, time.Time{}
	if w.process == nil {
		observation.accepted = &watchAcceptedSource{nodeID: result.Node.ID, identity: state.identity, info: state.info}
	}
	w.observations[rel] = observation
	if w.process == nil {
		w.logger.Info("watched inbox file processed", "watch", w.config.Name,
			"source", rel, "node_id", result.Node.ID, "outcome", result.Outcome)
	}
	return nil
}

func (w *Watcher) interruptSettling(rel string) {
	observation, exists := w.observations[rel]
	if !exists {
		return
	}
	if observation.digest == "" && observation.accepted == nil {
		delete(w.observations, rel)
		return
	}
	observation.processed = false
	observation.settlingInterrupted = true
	w.observations[rel] = observation
}

func (w *Watcher) interruptSettlingTree(rel string) {
	prefix := rel + "/"
	for ref := range w.observations {
		if rel == "" || ref == rel || strings.HasPrefix(ref, prefix) {
			w.interruptSettling(ref)
		}
	}
}
