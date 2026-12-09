package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	kitdaemon "go.kenn.io/kit/daemon"
	kitlogging "go.kenn.io/kit/logging"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/components"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	docweb "go.kenn.io/docbank/internal/web"
)

var daemonRunCmd = &cobra.Command{
	Example: `  docbank daemon run # foreground, logs to stderr; DOCBANK_LOG_LEVEL=debug`,
	Use:     "run",
	Short:   "Run the daemon in the foreground",
	Long: "Run the daemon in the foreground. Usually invoked by `docbank daemon start`\n" +
		"in the background; useful directly for debugging.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		err := runServe(cmd.Context())
		if err != nil && os.Getenv(daemonconn.EnvBackgroundDaemon) == "1" {
			_ = daemonconn.WriteDaemonStartProblem(cmd.ErrOrStderr(), err)
		}
		return err
	},
}

func settingsRestartLauncher(root string, start func(context.Context, kitdaemon.StartDetachedOptions) error) func(context.Context) (string, error) {
	var started atomic.Bool
	return func(ctx context.Context) (string, error) {
		if !started.CompareAndSwap(false, true) {
			return "", nil
		}
		err := start(ctx, kitdaemon.StartDetachedOptions{
			Args: []string{"daemon", "restart", "--open-web"},
			Env:  append(os.Environ(), "DOCBANK_HOME="+root), Stderr: os.Stderr,
			Exited: func(error) { started.Store(false) },
		})
		if err != nil {
			started.Store(false)
		}
		return "", err
	}
}

func removeWebBootstrap(root string) {
	if err := docweb.RemoveBootstrap(root); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}

func runServe(ctx context.Context) error {
	return serveDaemon(ctx, nil)
}

// listenLocalDiscovery ensures CLI and MCP requests use a loopback peer so
// server-path imports remain available locally without weakening their guard.
// Wildcard listeners already accept loopback; concrete network binds need a
// separate listener served by the same authenticated handler.
func listenLocalDiscovery(ctx context.Context, listener net.Listener) (net.Listener, string, error) {
	addr := listener.Addr().String()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, "", fmt.Errorf("splitting API listener address: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, "", fmt.Errorf("API listener address is not an IP: %q", host)
	}
	if ip.IsLoopback() {
		return nil, addr, nil
	}
	localHost := "127.0.0.1"
	if ip.To4() == nil {
		localHost = "::1"
	}
	if ip.IsUnspecified() {
		return nil, net.JoinHostPort(localHost, port), nil
	}
	local, err := kitdaemon.Listen(ctx, kitdaemon.Endpoint{
		Network: kitdaemon.NetworkTCP,
		Address: net.JoinHostPort(localHost, "0"),
	})
	if err != nil {
		return nil, "", fmt.Errorf("listening on loopback: %w", err)
	}
	return local, local.Addr().String(), nil
}

// repackNow is the time a daemon repack measures pack ages at; nil means the
// current time. In-process tests move it ahead so a pack they wrote moments
// earlier is already older than a tiny --min-age.
var repackNow func() time.Time

func daemonRepackPage(
	ctx context.Context, s *store.Store, blobs *blob.Store, opts processing.RepackOptions,
) (processing.RepackReport, error) {
	if repackNow != nil {
		opts.Now = repackNow()
	}
	return processing.Repack(ctx, s, blobs, opts)
}

// renditionWorkerClock is the rendition workers' clock; nil means the current
// time. In-process tests hold it still so a provider retry the worker schedules
// never becomes due while the test reads the recorded failure.
var renditionWorkerClock func() time.Time

// newDerivationJobs declares the daemon jobs that derive data from stored
// originals.
func newDerivationJobs(
	s *store.Store, blobs *blob.Store, spool components.RecoveredSpool, gate *api.OperationGate, logger *slog.Logger,
) ([]jobs.Job, error) {
	spoolParent := spool.Directory
	checksums := &processing.Backfill[store.BlobChecksumTarget]{
		Name: "auxiliary-checksums", Page: 100, IdleDelay: time.Second, DrainOnce: true,
		List:   s.MissingBlobChecksumTargetsAfter,
		Key:    func(target store.BlobChecksumTarget) string { return target.BlobSHA256 },
		Mutate: gate.MutateContext,
		Logger: logger,
		Process: func(ctx context.Context, target store.BlobChecksumTarget) error {
			_, err := processing.BackfillAuxiliaryChecksumTargets(
				ctx, s, blobs, []store.BlobChecksumTarget{target})
			return err
		},
	}
	metadata := &processing.Backfill[store.SourceMetadataTarget]{
		Name: "source-metadata", Page: 10, IdleDelay: time.Second,
		WriteRevision: s.WriteRevision,
		List: func(ctx context.Context, after string, limit int) ([]store.SourceMetadataTarget, error) {
			return s.MissingSourceMetadataTargetsAfter(
				ctx, processing.SourceMetadataExtractorFingerprint, after, limit)
		},
		Key:    func(target store.SourceMetadataTarget) string { return target.SourceSHA256 },
		Mutate: gate.MutateContext,
		Logger: logger,
		Process: func(ctx context.Context, target store.SourceMetadataTarget) error {
			_, err := processing.BackfillSourceMetadataTargets(
				ctx, s, blobs, spoolParent, []store.SourceMetadataTarget{target})
			return err
		},
	}
	previews, err := newVisualPreviewBackfill(s, blobs, gate, logger)
	if err != nil {
		return nil, err
	}
	quality := &processing.Backfill[store.PhotoVisualPreviewTarget]{
		Name: "photo-quality", Page: 10, IdleDelay: time.Second,
		WriteRevision: s.WriteRevision,
		List:          s.MissingPhotoQualityTargetsAfter,
		Key:           func(target store.PhotoVisualPreviewTarget) string { return target.VersionID },
		Mutate:        gate.MutateContext, Logger: logger,
		Process: func(ctx context.Context, target store.PhotoVisualPreviewTarget) error {
			return processing.EvaluatePhotoQuality(ctx, s, blobs, target)
		},
	}
	emailFingerprint, err := processing.EmailDecoderFingerprint()
	if err != nil {
		return nil, fmt.Errorf("fingerprinting email decoder: %w", err)
	}
	emailBodyProfileFingerprint, err := processing.EmailBodyProfileFingerprint()
	if err != nil {
		return nil, fmt.Errorf("fingerprinting email body profile: %w", err)
	}
	email := &processing.Backfill[store.EmailTarget]{
		Name: "email", Page: 10, IdleDelay: time.Second,
		WriteRevision: s.WriteRevision,
		List: func(ctx context.Context, after string, limit int) ([]store.EmailTarget, error) {
			return s.MissingEmailTargetsAfter(
				ctx, emailFingerprint, emailBodyProfileFingerprint, after, limit,
			)
		},
		Key:    func(target store.EmailTarget) string { return target.Version.ID },
		Mutate: gate.MutateContext,
		Logger: logger,
		Process: func(ctx context.Context, target store.EmailTarget) error {
			_, processErr := processing.BackfillEmailTargets(
				ctx, s, blobs, spoolParent, []store.EmailTarget{target},
			)
			return processErr
		},
	}
	documentEvents := processing.NewDocumentEventBackfill(s, gate.MutateContext, logger)
	documentEvents.WriteRevision = s.WriteRevision
	documentPeople := processing.NewDocumentPeopleBackfill(s, gate.MutateContext, logger)
	documentPeople.WriteRevision = s.WriteRevision
	return []jobs.Job{
		jobs.Worker("maintenance:auxiliary-checksums", checksums.Run),
		jobs.Worker("extract:source-metadata", metadata.Run),
		jobs.Worker("extract:photo-sidecars", newPhotoSidecarBackfill(s, blobs, gate, logger)),
		jobs.Worker(store.VisualPreviewLane, previews.Run),
		jobs.Worker("derive:photo-quality", quality.Run),
		jobs.Worker("extract:email", email.Run),
		jobs.Worker("derive:document-events", documentEvents.Run),
		jobs.Worker("derive:document-people", documentPeople.Run),
		newRetentionJob(s, gate, logger),
	}, nil
}

// newPhotoSidecarBackfill processes originals whose live inputs differ from their receipt.
func newPhotoSidecarBackfill(s *store.Store, blobs *blob.Store, gate *api.OperationGate, logger *slog.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		lane := &processing.Backfill[store.PhotoSidecarTarget]{Name: "photo-sidecars", Page: 10, IdleDelay: time.Second, List: func(ctx context.Context, after string, limit int) ([]store.PhotoSidecarTarget, error) {
			attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return s.PhotoXMPTargetsAfter(attempt, after, limit)
		}, Key: store.PhotoSidecarTarget.Cursor, Mutate: gate.MutateContext, Logger: logger, Process: func(ctx context.Context, t store.PhotoSidecarTarget) error {
			attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return processing.SyncPhotoXMPBackground(attempt, &ingest.Ingester{Store: s, Blobs: blobs}, t.FileID)
		}}
		return lane.Run(ctx)
	}
}

func newVisualPreviewBackfill(
	s *store.Store, blobs *blob.Store, gate *api.OperationGate, logger *slog.Logger,
) (*processing.Backfill[store.PhotoVisualPreviewTarget], error) {
	gridRecipe, err := processing.VisualPreviewRecipeForSize("grid")
	if err != nil {
		return nil, err
	}
	_, gridFingerprint, err := document.MarshalVisualPreviewRecipeV1(gridRecipe)
	if err != nil {
		return nil, err
	}
	return &processing.Backfill[store.PhotoVisualPreviewTarget]{
		Name: "visual-previews", Page: 10, IdleDelay: time.Second,
		WriteRevision: s.WriteRevision,
		Control: func(ctx context.Context) (store.LaneControl, error) {
			return s.LaneControl(ctx, store.VisualPreviewLane)
		},
		List: func(ctx context.Context, after string, limit int) ([]store.PhotoVisualPreviewTarget, error) {
			return s.MissingPhotoVisualPreviewTargetsAfter(ctx, gridFingerprint, after, limit)
		},
		Key:    func(target store.PhotoVisualPreviewTarget) string { return target.VersionID },
		Mutate: gate.MutateContext, Logger: logger,
		Process: func(ctx context.Context, target store.PhotoVisualPreviewTarget) error {
			eligible, err := s.PhotoVisualPreviewTargetEligible(ctx, target, gridFingerprint)
			if err != nil || !eligible {
				return err
			}
			_, err = processing.EnsureVisualPreview(ctx, s, blobs, target.VersionID, gridRecipe)
			return err
		},
	}, nil
}

// newRetentionJob expires package preflights and storage operations hourly.
func newRetentionJob(s *store.Store, gate *api.OperationGate, logger *slog.Logger) jobs.Job {
	return jobs.Worker("maintenance:retention", func(ctx context.Context) error {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			jobs.ReportBusy(ctx, true)
			var removed int64
			if err := gate.MutateContext(ctx, func() error {
				preflights, preflightErr := s.ExpirePackagePreflights(ctx, "")
				storage, storageErr := s.PruneExpiredStorageOperations(ctx, time.Now())
				removed = preflights + storage
				return errors.Join(preflightErr, storageErr)
			}); err != nil && !errors.Is(err, context.Canceled) {
				logger.Warn("retention maintenance failed", "error", err)
			}
			jobs.ReportIdle(ctx, removed > 0)
			// The pass reported busy, so it parks without a found flag.
			settle, resume := jobs.Park(ctx, false)
			select {
			case <-ctx.Done():
				resume()
				return nil
			case <-ticker.C:
			case <-settle:
			}
			resume()
		}
	})
}

var errCheckoutPathOverlap = errors.New("configured path overlaps a checkout")

// Only affected stores wait; catalog errors still fail startup. Watches check
// separation when they start. The registry receives an unavailable spec for
// each pending store so an ordinary ownership refresh cannot attach it.
func validateConfiguredCheckoutStartup(ctx context.Context, cfg config.Config, stores []store.BlobStore, check func(context.Context, config.StoreBindingConfig) error) ([]blob.StoreSpec, error) {
	pending, err := validateConfiguredCheckouts(ctx, cfg, stores, check)
	if err != nil {
		return nil, err
	}
	specs, err := components.SecondaryStores(ctx, stores)
	if err != nil {
		return nil, err
	}
	for i := range specs {
		if reason := pending[specs[i].ID]; reason != nil {
			specs[i].UnavailableReason = reason.Error()
		}
	}
	return specs, nil
}

// newCheckoutStoreWaitJobs declares one job for each checkout store whose
// startup validation is still pending. The job attaches the store once its
// path validates.
func newCheckoutStoreWaitJobs(stores components.BlobStores, cfg config.Config, catalog *store.Store, logger *slog.Logger) []jobs.Job {
	var declared []jobs.Job
	for _, spec := range stores.Attached {
		if spec.UnavailableReason == "" {
			continue
		}
		declared = append(declared, jobs.Job{Name: "checkout:startup:" + spec.ID, Run: func(ctx context.Context) error {
			if err := waitForCheckoutValidation(ctx, func(ctx context.Context) error {
				binding := cfg.StoreBindings[spec.Binding]
				if _, err := os.Stat(binding.Path); err != nil {
					return err
				}
				return validateCheckoutBinding(ctx, catalog, binding)
			}, logger); err != nil {
				return err
			}
			stores.Registry.CompleteStartupCheck(ctx, spec.ID)
			return nil
		}})
	}
	return declared
}

func checkoutValidationPending(ctx context.Context, err error) bool {
	_, pathError := errors.AsType[*os.PathError](err)
	return ctx.Err() == nil && (pathError || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errCheckoutPathOverlap))
}

func validateCheckoutPathSnapshot(ctx context.Context, checkouts []store.PhotoCheckout, pathname string) error {
	id, overlap, err := ingest.CheckoutPathOverlap(ctx, checkouts, pathname)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			if id == "" {
				ids := make([]string, 0, len(checkouts))
				for _, checkout := range checkouts {
					ids = append(ids, checkout.ID)
				}
				id = strings.Join(ids, ", ")
			}
			return fmt.Errorf("checking separation from checkout %s: %w", id, err)
		}
		return fmt.Errorf("checking configured path against checkout %s: %w", id, err)
	}
	if overlap {
		return fmt.Errorf("%w: path \"%s\", checkout %s", errCheckoutPathOverlap, pathname, id)
	}
	return nil
}

func validateCheckoutBinding(ctx context.Context, catalog *store.Store, binding config.StoreBindingConfig) error {
	if binding.Kind != "filesystem" {
		return nil
	}
	checkouts, err := catalog.ListPhotoCheckouts(ctx)
	if err != nil {
		return err
	}
	if err := validateCheckoutPathSnapshot(ctx, checkouts, binding.Path); err != nil {
		return err
	}
	return ingest.ReleaseClearedCheckoutDestinations(ctx, catalog, checkouts, binding.Path)
}

func waitForCheckoutValidation(ctx context.Context, check func(context.Context) error, logger *slog.Logger) error {
	jobs.ReportBusy(ctx, false)
	return ingest.WaitForCheckoutSeparation(ctx, func(ctx context.Context) error {
		jobs.ReportBusy(ctx, true)
		err := check(ctx)
		jobs.ReportIdle(ctx, err == nil)
		return err
	}, func(err error) {
		logger.Warn("checkout path validation is waiting", "error", err)
	})
}

const (
	checkoutStartupTimeout = 5 * time.Second
	checkoutAbandonGrace   = time.Second
)

func validateConfiguredCheckouts(ctx context.Context, cfg config.Config, stores []store.BlobStore, check func(context.Context, config.StoreBindingConfig) error) (map[string]error, error) {
	checkCtx, cancel := context.WithTimeout(ctx, checkoutStartupTimeout)
	defer cancel()
	type result struct {
		id  string
		err error
	}
	// The buffer lets checks abandoned at the deadline finish without a reader.
	results := make(chan result, len(stores))
	outstanding := make(map[string]bool)
	pending := make(map[string]error)
	for _, item := range stores {
		if item.Role == "primary" || item.Lifecycle == "detached" || item.Kind != "filesystem" {
			continue
		}
		binding, ok := cfg.StoreBindings[item.Binding]
		if !ok {
			continue
		}
		outstanding[item.ID] = true
		go func() {
			if _, err := os.Stat(binding.Path); errors.Is(err, fs.ErrNotExist) {
				results <- result{item.ID, err}
				return
			}
			results <- result{item.ID, check(checkCtx, binding)}
		}()
	}
	var failure error
	record := func(result result) {
		delete(outstanding, result.id)
		if result.err != nil && !checkoutValidationPending(ctx, result.err) {
			failure = errors.Join(failure, result.err)
		} else if result.err != nil {
			pending[result.id] = result.err
		}
	}
	deadline := checkCtx.Done()
	var abandon <-chan time.Time
	for len(outstanding) > 0 {
		select {
		case result := <-results:
			record(result)
		case <-deadline:
			// Checks that honor cancellation report their own reason. A
			// filesystem call on a hung network mount does not; the store's
			// background wait finishes that check instead.
			deadline = nil
			abandon = time.After(checkoutAbandonGrace)
		case <-abandon:
			for id := range outstanding {
				pending[id] = fmt.Errorf("checking separation from checkouts: %w", checkCtx.Err())
			}
			clear(outstanding)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return pending, failure
}

func validateConfiguredWatchStores(
	ctx context.Context,
	cfg config.Config, stores []store.BlobStore,
) error {
	for _, item := range stores {
		if item.Role == "primary" || item.Lifecycle == "detached" ||
			item.Kind != "filesystem" {
			continue
		}
		binding, ok := cfg.StoreBindings[item.Binding]
		if !ok {
			continue
		}
		watchName, overlap, err := ingest.WatchBindingOverlap(ctx, cfg.Watches, binding)
		if err != nil {
			return fmt.Errorf(
				"checking watch sources against filesystem store %q: %w", item.Name, err,
			)
		}
		if overlap {
			return fmt.Errorf(
				"watch %q source overlaps filesystem store %q binding %q",
				watchName, item.Name, item.Binding,
			)
		}
	}
	return nil
}

func listenWebOrigin(ctx context.Context, enabled bool) (net.Listener, string, error) {
	if !enabled {
		return nil, "", nil
	}
	identity, err := randomHex32()
	if err != nil {
		return nil, "", fmt.Errorf("generating web origin identity: %w", err)
	}
	return listenWebOriginWithIdentity(ctx, identity[:32])
}

func listenWebOriginWithIdentity(
	ctx context.Context, identity string,
) (net.Listener, string, error) {
	listener, err := kitdaemon.Listen(ctx, kitdaemon.Endpoint{
		Network: kitdaemon.NetworkTCP,
		Address: net.JoinHostPort("127.0.0.1", "0"),
	})
	if err != nil {
		return nil, "", fmt.Errorf("binding web listener: %w", err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		_ = listener.Close()
		return nil, "", fmt.Errorf("reading web listener address: %w", err)
	}
	origin := url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort("docbank-"+identity+".docbank.localhost", port),
		Path:   "/",
	}
	return listener, origin.String(), nil
}

// idleWatch exits an auto-started daemon after a fully quiet window so
// spawned daemons don't accumulate. Foreground `daemon run` never idles out.
func idleWatch(ctx context.Context, t *api.ActivityTracker, timeout time.Duration,
	logger *slog.Logger, pending func(context.Context) (bool, error), workIdleFor func() time.Duration, stop func()) {
	jobs.ReportBusy(ctx, false)
	// Clamp the poll interval: NewTicker panics on a non-positive duration,
	// and a pathologically small configured timeout must not spin.
	interval := max(timeout/10, 50*time.Millisecond)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if t.IdleFor() >= timeout && localTextIdle(ctx, t, timeout, pending, logger) && workIdleFor() >= timeout {
				logger.Info("idle timeout reached, shutting down", "idle", timeout.String())
				stop()
				return
			}
		}
	}
}

const serveStderrBufferBytes = 256 << 10

// serveStderr overrides os.Stderr for buildServeLogger in tests.
var serveStderr io.Writer

// nonBlockingWriter buffers writes up to maxBytes and drains them to dst on an
// on-demand goroutine so a stalled stderr pipe (such as a full anonymous pipe
// under a paused log reader) cannot stall daemon HTTP handlers, workers, or
// shutdown. Whole writes past the budget are dropped so line-delimited JSON
// output stays well-formed.
type nonBlockingWriter struct {
	dst      io.Writer
	maxBytes int

	mu     sync.Mutex
	queue  [][]byte
	queued int
	active bool
	closed bool
	done   chan struct{}
}

func newNonBlockingWriter(dst io.Writer, maxBytes int) *nonBlockingWriter {
	return &nonBlockingWriter{dst: dst, maxBytes: maxBytes}
}

func (w *nonBlockingWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	if w.closed || w.queued+len(p) > w.maxBytes {
		w.mu.Unlock()
		return len(p), nil
	}
	chunk := bytes.Clone(p)
	w.queue = append(w.queue, chunk)
	w.queued += len(chunk)
	if !w.active {
		w.active = true
		w.done = make(chan struct{})
		go w.drain()
	}
	w.mu.Unlock()
	return len(p), nil
}

func (w *nonBlockingWriter) drain() {
	for {
		w.mu.Lock()
		if len(w.queue) == 0 {
			w.active = false
			close(w.done)
			w.mu.Unlock()
			return
		}
		chunk := w.queue[0]
		w.queue[0] = nil
		w.queue = w.queue[1:]
		if len(w.queue) == 0 {
			w.queue = nil
		}
		w.queued -= len(chunk)
		w.mu.Unlock()
		_, _ = w.dst.Write(chunk)
	}
}

func (w *nonBlockingWriter) Close(ctx context.Context) {
	w.mu.Lock()
	w.closed = true
	if !w.active {
		w.mu.Unlock()
		return
	}
	done := w.done
	w.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func buildServeLogger(
	layout home.Layout, background bool,
) (*slog.Logger, func(context.Context) error, error) {
	rawStderr := serveStderr
	if rawStderr == nil {
		rawStderr = os.Stderr
	}
	stderrWriter := newNonBlockingWriter(rawStderr, serveStderrBufferBytes)
	logger, result, err := kitlogging.NewLogger(kitlogging.Options{
		Stderr:      stderrWriter,
		IsTerminal:  func(io.Writer) bool { return kitlogging.IsTerminalWriter(rawStderr) },
		EnvLevelVar: "DOCBANK_LOG_LEVEL",
		File: kitlogging.FileOptions{
			Enabled:         background,
			Dir:             layout.LogsDir(),
			DailyFilePrefix: "docbank",
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("building daemon logger: %w", err)
	}
	closeLogger := func(ctx context.Context) error {
		stderrWriter.Close(ctx)
		return result.Close()
	}
	return logger, closeLogger, nil
}

// randomHex32 returns a fresh 32-byte value hex-encoded, used for both the
// shutdown token and an ephemeral API key.
func randomHex32() (string, error) {
	b, err := randomKey32()
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func randomKey32() ([32]byte, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return b, fmt.Errorf("reading random bytes: %w", err)
	}
	return b, nil
}

// localTextIdle closes the gap between the last lane sweep and idle shutdown.
func localTextIdle(ctx context.Context, tracker *api.ActivityTracker, timeout time.Duration, pending func(context.Context) (bool, error), logger *slog.Logger) bool {
	busy, err := pending(ctx)
	if err != nil {
		logger.Warn("check local text work before idle shutdown", "error", err)
		return false
	}
	if busy {
		tracker.Begin()
		tracker.End()
		return false
	}
	return tracker.IdleFor() >= timeout
}

func watchImportAdmission(watch config.WatchConfig, admit func(context.Context, store.Node, string) error) func(context.Context, store.Node) error {
	return func(ctx context.Context, node store.Node) error {
		name := watch.ProcessingProfileFor(node.MimeType, node.Name)
		if name == "" {
			return nil
		}
		return admit(ctx, node, name)
	}
}
