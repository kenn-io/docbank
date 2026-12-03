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
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
	kitlogging "go.kenn.io/kit/logging"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/kit/telemetry/posthog"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/emailpdf"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/hostedvault"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/mailbox"
	docmcp "go.kenn.io/docbank/internal/mcp"
	"go.kenn.io/docbank/internal/pdfstamp"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/telemetry"
	"go.kenn.io/docbank/internal/version"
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

type embeddingRuntimeReadiness interface{ Ready() bool }

type embeddingJobRunner interface {
	Run(ctx context.Context) error
}

type embeddingJobStarter interface {
	StartWorker(name string, run func(context.Context) error) error
}

// startEmbeddingWorkerIfReady preserves the daemon's normal supervisor-owned
// cancellation and drain lifecycle. An empty runtime registry leaves durable
// work untouched. A ready runtime must provide a real worker; configuration
// failures are not converted into a no-op polling loop.
func startEmbeddingWorkerIfReady(starter embeddingJobStarter, readiness embeddingRuntimeReadiness,
	build func() (embeddingJobRunner, error),
) error {
	if readiness == nil || !readiness.Ready() {
		return nil
	}
	worker, err := build()
	if err != nil {
		return err
	}
	if worker == nil {
		return errors.New("embedding worker builder returned nil")
	}
	return starter.StartWorker("process:embeddings", worker.Run)
}

func startVectorIndexWorker(starter embeddingJobStarter,
	build func() (embeddingJobRunner, error),
) error {
	worker, err := build()
	if err != nil {
		return err
	}
	if worker == nil {
		return errors.New("vector index worker builder returned nil")
	}
	return starter.StartWorker("process:vector-indexes", worker.Run)
}

func vectorIndexRetryPolicy() func(error) bool {
	return func(err error) bool {
		if errors.Is(err, packstore.ErrPhysicalCorrupt) || errors.Is(err, packstore.ErrStoreFenced) {
			return false
		}
		return true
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

// serveReady describes a daemon that is ready to serve. In-process tests use
// it to wait for background work and to check idle shutdown without polling.
type serveReady struct {
	tracker *api.ActivityTracker
	jobs    *jobs.Supervisor
}

// serveDaemon runs the daemon until ctx ends or a shutdown request arrives.
// A non-nil ready runs once the runtime record, listeners, and supervised jobs
// are in place, just before the HTTP servers start.
func serveDaemon(ctx context.Context, ready func(serveReady)) (retErr error) {
	layout, err := home.Resolve()
	if err != nil {
		return err
	}
	root, lock, err := layout.OpenAndLockExclusive()
	if err != nil {
		return err
	}
	// This is deliberately the first cleanup registered after acquiring the
	// vault. LIFO execution removes the runtime record only after supervised
	// jobs, storage, the lock, and the held root have all finished cleanup.
	var recPath string
	defer func() {
		if recPath != "" {
			_ = os.Remove(recPath)
		}
	}()
	defer func() { _ = root.Close() }()
	defer func() { _ = lock.Release() }()
	if err := docweb.RemoveBootstrap(layout.Root); err != nil {
		return err
	}
	defer removeWebBootstrap(layout.Root)

	if err := backupapp.RecoverInterruptedPrimaryHandoff(
		ctx, layout.Root, store.DefaultSQLiteDriver(),
	); err != nil {
		return err
	}
	if err := layout.Ensure(); err != nil {
		return err
	}
	cfg, err := config.Load(layout.Root)
	if err != nil {
		return fmt.Errorf("%w: %w", daemonconn.ErrDaemonConfigInvalid, err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("%w: %w", daemonconn.ErrDaemonConfigInvalid, err)
	}

	// An explicit enable requires the credential. The default enable hosts MCP
	// only when the credential resolves and otherwise starts without it.
	var mcpToken string
	var mcpSkipped error
	mcpEnabled := cfg.MCP.HTTP.Enabled != nil && *cfg.MCP.HTTP.Enabled
	if mcpEnabled || cfg.MCPHTTPDefaultOn() {
		// Resolve from the loaded config so environment overrides still apply.
		mcpToken, err = resolveMCPHTTPBearer(cfg)
		if err != nil && mcpEnabled {
			return fmt.Errorf("%w: %w", daemonconn.ErrDaemonConfigInvalid, err)
		}
		mcpSkipped = err
	}

	background := os.Getenv(daemonconn.EnvBackgroundDaemon) == "1"
	logger, closeLogger, err := buildServeLogger(layout, background)
	if err != nil {
		return err
	}
	defer func() {
		// Drain buffered stderr logs briefly without hanging shutdown on a wedged pipe.
		drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		retErr = errors.Join(retErr, closeLogger(drainCtx))
	}()
	sigCtx, sigCancel := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer sigCancel()

	s, err := store.Open(sigCtx, layout.DBPath())
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	catalogStores, err := s.BlobStores(sigCtx)
	if err != nil {
		return err
	}
	if err := validateConfiguredWatchStores(sigCtx, cfg, catalogStores); err != nil {
		return err
	}
	watchNames := make([]string, 0, len(cfg.Watches))
	for _, watch := range cfg.Watches {
		watchNames = append(watchNames, watch.Name)
	}
	if err := s.DeleteWatchSourceAbsencesExcept(sigCtx, watchNames); err != nil {
		return err
	}
	storeSpecs, err := validateConfiguredCheckoutStartup(sigCtx, cfg, catalogStores, func(ctx context.Context, binding config.StoreBindingConfig) error {
		return validateCheckoutBinding(ctx, s, binding)
	})
	if err != nil {
		return err
	}
	blobRegistry := blob.NewRegistry(sigCtx, s.VaultID(), cfg.StoreBindings, storeSpecs)
	blobOptions := blob.ManagedOptions()
	blobOptions.Registry = blobRegistry
	blobs, err := blob.NewWithOptions(
		store.NewPackCatalog(s), layout.BlobsDir(), blobOptions,
	)
	if err != nil {
		_ = blobRegistry.Close()
		return err
	}
	defer func() { _ = blobs.Close() }()
	// Embedded vaults can select this upload directory without owning our root.
	spoolLock, err := home.TryLockProcessingSpool(layout.BlobTmpDir())
	if err != nil {
		return fmt.Errorf("owning processing upload directory: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, spoolLock.Release()) }()
	if err := recoverEmbeddingRuntimeSpool(sigCtx, layout.BlobTmpDir()); err != nil {
		return err
	}
	if _, err := emailmime.RecoverStale(sigCtx, layout.BlobTmpDir()); err != nil {
		return fmt.Errorf("recovering email decoder spool: %w", err)
	}
	if err := processing.RecoverNativePDFSpool(sigCtx, layout.BlobTmpDir()); err != nil {
		return fmt.Errorf("recovering native PDF staging: %w", err)
	}
	if cfg.EmailPDF != nil && runtime.GOOS == "linux" {
		if err := emailpdf.RecoverStale(sigCtx, layout.EmailPDFSpoolDir()); err != nil {
			logger.Warn("email PDF staging retained; recovery will retry on the next start", "error", err)
		}
	}
	retained, err := blobs.CleanTmp()
	if err != nil {
		return err
	}
	if retained != nil {
		logger.Warn("blob staging file retained; cleanup will retry on the next start", "error", strings.ReplaceAll(retained.Error(), "\n", "; "))
	}
	telemetryReporter := telemetry.New(telemetry.Options{Dir: layout.Root, Version: version.Version, Commit: version.Commit, Logger: logger})
	// Registered before the supervisor's drain defer so it runs after the heartbeat has finished.
	defer func() {
		if err := telemetryReporter.Close(); err != nil {
			logger.Warn("telemetry close failed", "error", err)
		}
	}()
	jobSupervisor := jobs.New(sigCtx, logger)
	defer func() {
		// The bounded drain runs after sigCtx ends, so it must not inherit that cancellation.
		shutdownCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), daemonconn.JobDrainTimeout)
		defer cancel()
		if err := jobSupervisor.Shutdown(shutdownCtx); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()
	if err := startCheckoutStoreWaits(jobSupervisor, blobRegistry, storeSpecs, cfg, s, logger); err != nil {
		return err
	}
	operationGate := api.NewOperationGate()
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolving supervised PDF worker: %w", err)
	}
	pdfstamp.ConfigureWorker(executable)
	defer pdfstamp.ConfigureWorker("")
	exportWorker, err := startExportWorker(jobSupervisor, s, blobs, layout.Root, operationGate)
	if err != nil {
		return err
	}
	pageRuntime, err := startPageRuntime(sigCtx, cfg, jobSupervisor, s, blobs, operationGate, logger)
	if err != nil {
		return err
	}
	if err := startMailboxJobs(sigCtx, jobSupervisor, s, blobs, layout.BlobTmpDir(), operationGate, logger); err != nil {
		return err
	}
	runtimeRegistry := processing.NewRenditionRuntimeRegistry()
	emailPDFRuntime, err := configureEmailPDF(sigCtx, cfg, s, blobs, layout.BlobTmpDir(), layout.EmailPDFSpoolDir(), runtimeRegistry)
	var emailPDFUnavailableReason string
	if errors.Is(err, emailpdf.ErrUnavailable) {
		emailPDFUnavailableReason = err.Error()
		logger.Warn("email PDF rendering unavailable; retained downloads remain available", "error", err)
	} else if err != nil {
		return err
	}
	var requestEmailPDF func(context.Context, document.EmailPDFRequest) (document.EmailPDFJob, error)
	if emailPDFRuntime != nil {
		requestEmailPDF = emailPDFRuntime.Submit
	}
	embeddingRuntimes, err := configureEmbeddingRuntimeBundle(cfg)
	if err != nil {
		return fmt.Errorf("configuring embedding runtimes: %w", err)
	}
	processingProfiles, err := executableProcessingProfiles(cfg, embeddingRuntimes)
	if err != nil {
		return fmt.Errorf("configuring executable processing profiles: %w", err)
	}

	choice, err := readLocalText(layout.Root)
	if err != nil {
		if choice.Targets != nil {
			return fmt.Errorf("read embedding server selection: %w", err)
		}
		logger.Warn("read local text selection; indexing remains inactive", "error", err)
		choice = config.LocalTextConfig{}
	}
	inherited := false
	if err == nil && choice.Profile == "" && choice.Targets == nil {
		choice, err = inheritedLocalText(processingProfiles)
		if err != nil {
			logger.Warn("read shared search by meaning choice; indexing remains inactive", "error", err)
		}
		inherited = choice.Profile != ""
	}
	baseConfig := cfg
	candidateProfiles := func(mode, name string) (map[string]processing.ProfileConfig, config.Config, error) {
		candidate, err := localTextCandidate(baseConfig, mode, name)
		if err != nil {
			return nil, candidate, err
		}
		bundle, err := configureEmbeddingRuntimeBundle(candidate)
		if err != nil {
			return nil, candidate, err
		}
		profiles, err := executableProcessingProfiles(candidate, bundle)
		return profiles, candidate, err
	}
	serverCandidateProfiles := func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []string, error) {
		candidate, retained, err := localTextServerCandidateWithRetainedMedia(baseConfig, choice, target, name)
		if err != nil {
			return nil, candidate, retained, err
		}
		bundle, err := configureEmbeddingRuntimeBundle(candidate)
		if err != nil {
			return nil, candidate, retained, err
		}
		profiles, err := executableProcessingProfiles(candidate, bundle)
		return profiles, candidate, retained, err
	}
	var selectedProfiles []string
	if choice.Targets != nil {
		cfg, selectedProfiles = restoreLocalTextTargets(cfg, processingProfiles, choice, serverCandidateProfiles, logger)
	} else if choice.Profile != "" {
		selected, candidate, err := candidateProfiles(choice.Server, choice.Profile)
		if err == nil && selected[choice.Profile].RenditionProvider == nil {
			err = processing.ErrProfileNotConfigured
		}
		if err == nil {
			cfg, err = projectLocalTextProfile(cfg, processingProfiles, candidate, choice.Profile, selected[choice.Profile])
		}
		if err != nil {
			logger.Warn("restore local text selection; indexing remains inactive", "profile", choice.Profile, "error", err)
			choice = config.LocalTextConfig{}
		}
	}

	for _, watch := range cfg.Watches {
		for _, name := range watchProfileNames([]config.WatchConfig{watch}) {
			if _, ok := processingProfiles[name]; !ok {
				return fmt.Errorf("watch %q profile %q has no executable runtime", watch.Name, name)
			}
		}
	}
	pdfName, pdfProfile, err := processing.NewPDFTextProfile()
	if err != nil {
		return fmt.Errorf("configuring PDF text profile: %w", err)
	}
	if _, exists := processingProfiles[pdfName]; exists {
		return fmt.Errorf("configured processing profile %q conflicts with the built-in PDF text profile", pdfName)
	}
	processingProfiles[pdfName] = pdfProfile
	suppliedName, suppliedProfile, err := processing.NewSuppliedMediaProfile(s, blobs, "daemon:operator")
	if err != nil {
		return fmt.Errorf("configuring supplied media profile: %w", err)
	}
	if _, exists := processingProfiles[suppliedName]; exists {
		return fmt.Errorf("configured processing profile %q conflicts with the built-in media profile", suppliedName)
	}
	processingProfiles[suppliedName] = suppliedProfile
	faceProfile, err := localFaceProfile()
	if err != nil {
		return fmt.Errorf("configure local faces: %w", err)
	}
	processingProfiles[config.LocalFacesProfile] = faceProfile
	captionName, captionProfile, err := processing.NewSuppliedCaptionProfile(s, blobs, "daemon:operator")
	if err != nil {
		return fmt.Errorf("configuring supplied caption profile: %w", err)
	}
	if _, exists := processingProfiles[captionName]; exists {
		return fmt.Errorf("configured processing profile %q conflicts with the built-in media profile", captionName)
	}
	processingProfiles[captionName] = captionProfile
	var mediaTokenKey [32]byte
	if _, err := rand.Read(mediaTokenKey[:]); err != nil {
		return fmt.Errorf("generating daemon media token key: %w", err)
	}
	mediaOrigins, mediaOriginProbes, err := configureMediaOrigins(cfg)
	if err != nil {
		return fmt.Errorf("configuring media origins: %w", err)
	}
	watchProfiles := watchProfileNames(cfg.Watches)
	processingService, err := processing.NewService(sigCtx, processing.ServiceConfig{
		Catalog: s, Blobs: blobs, Gate: operationGate, Profiles: processingProfiles,
		WatchProfiles:     watchProfiles,
		RenditionRuntimes: runtimeRegistry,
		Principal:         "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir(),
		Lifecycle:     sigCtx,
		MediaMaxBytes: cfg.Media.MaxSourceBytes,
		MediaOrigins:  mediaOrigins, MediaOriginProbes: mediaOriginProbes, MediaTokenKey: mediaTokenKey,
	})
	if err != nil {
		return fmt.Errorf("configuring processing service: %w", err)
	}

	tracker := api.NewActivityTracker()
	var restartPending, inheritedReady atomic.Bool
	localText := &processing.LocalTextSetup{Service: processingService, Selected: choice.Profile,
		ActivityBegin: tracker.Begin, ActivityEnd: tracker.End,
		Startup: localTextStartup,
		Save:    localTextSave(layout.Root, &restartPending, saveLocalText, logger),
		CheckLocal: func() error {
			current, err := readLocalText(layout.Root)
			if err != nil {
				return err
			}
			if current.Targets != nil {
				return processing.ErrRemoteEmbeddingSelected
			}
			return nil
		},
	}
	localText.Candidate = func(mode, name string) (*processing.Service, error) {
		profiles, _, err := candidateProfiles(mode, name)
		if err != nil {
			return nil, err
		}
		service, err := processing.NewService(sigCtx, processing.ServiceConfig{Catalog: s, Blobs: blobs, Gate: operationGate, Profiles: profiles,
			MediaMaxBytes: cfg.Media.MaxSourceBytes,
			Principal:     "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir(), Lifecycle: sigCtx})
		return service, err
	}
	localText.SaveTarget = localTextSaveTarget(layout.Root, &restartPending, saveLocalText, func(target processing.LocalTextTarget, name string) (config.Config, []string, error) {
		return localTextServerCandidateWithRetainedMedia(baseConfig, choice, target, name)
	})
	localText.RestartPending = restartPending.Load
	localText.CandidateTarget = func(target processing.LocalTextTarget, name string) (*processing.Service, []string, error) {
		profiles, _, retained, err := serverCandidateProfiles(target, name)
		if err != nil {
			return nil, retained, err
		}
		service, err := processing.NewService(sigCtx, processing.ServiceConfig{Catalog: s, Blobs: blobs, Gate: operationGate, Profiles: profiles,
			MediaMaxBytes: cfg.Media.MaxSourceBytes, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir(), Lifecycle: sigCtx})
		return service, retained, err
	}
	lanes := []*processing.LocalTextSetup{localText}
	for _, name := range selectedProfiles {
		lanes = append(lanes, &processing.LocalTextSetup{Service: processingService, Selected: name, ActivityBegin: tracker.Begin, ActivityEnd: tracker.End})
	}
	for _, name := range watchProfiles {
		coveredByLocalText := name == choice.Profile || slices.Contains(selectedProfiles, name)
		if setup := processingService.WatchEmbeddings(name, cfg.Watches, coveredByLocalText); setup != nil {
			if err := jobSupervisor.StartWorker("embed:watch:"+name, func(ctx context.Context) error { return setup.Backfill(ctx, logger) }); err != nil {
				return err
			}
		}
	}
	pdfText := &processing.PDFTextRunner{Service: processingService}
	if err := pdfText.Initialize(sigCtx); err != nil {
		return fmt.Errorf("initializing automatic PDF text: %w", err)
	}
	if err := jobSupervisor.StartWorker("text:pdf", func(ctx context.Context) error { return pdfText.Backfill(ctx, logger) }); err != nil {
		return err
	}
	embeddingRuntimeRegistry := processingService.EmbeddingRuntimes()
	runtimeRegistry.Seal()
	renditionWorkers := 1
	if emailPDFRuntime != nil {
		renditionWorkers = 2
	}
	if err := startProcessingJobs(
		jobSupervisor, s, blobs, layout.BlobTmpDir(), runtimeRegistry, renditionWorkers, operationGate, logger,
	); err != nil {
		return err
	}
	mediaContinuations := &processing.Backfill[store.MediaPublicationReceipt]{
		Name: "media-continuations", Page: 50, IdleDelay: time.Second,
		WriteRevision: s.WriteRevision,
		List:          processingService.MediaProcessingTargets,
		Key:           func(receipt store.MediaPublicationReceipt) string { return receipt.OperationID },
		Process:       processingService.ContinueMediaProcessing,
		Logger:        logger,
	}
	if err := jobSupervisor.StartWorker("process:media-continuations", mediaContinuations.Run); err != nil {
		return fmt.Errorf("starting media processing continuations: %w", err)
	}
	if len(mediaOriginProbes) > 0 {
		if err := jobSupervisor.Start("probe:media-origins", processingService.ProbeMediaOrigins); err != nil {
			return fmt.Errorf("starting media origin probes: %w", err)
		}
	}
	if processingService.HasPhotoDescriptionProfiles() {
		if err := jobSupervisor.StartWorker("process:photo-descriptions", func(ctx context.Context) error {
			return processingService.PhotoDescriptionBackfill(ctx, logger, renditionWorkers)
		}); err != nil {
			return fmt.Errorf("starting photo descriptions: %w", err)
		}
	}

	faces := &processing.FaceSetup{Service: processingService,
		Startup: func(ctx context.Context) error {
			_, err := localEmbeddingOrigin(ctx, embedlocal.FaceModel, nil)
			return err
		},
		OnEnabled: func() error {
			err := jobSupervisor.StartWorker("process:face-suggestions", func(ctx context.Context) error { return processingService.FaceSuggestionBackfill(ctx, logger) })
			if err != nil && !errors.Is(err, jobs.ErrDuplicate) {
				return fmt.Errorf("starting face suggestions: %w", err)
			}
			return nil
		},
	}
	enabled, err := faces.IsEnabled(sigCtx)
	if err != nil {
		return fmt.Errorf("checking face suggestions consent: %w", err)
	}
	heads, err := s.HasFaceVectorHeads(sigCtx)
	if err != nil {
		return fmt.Errorf("checking face vector heads: %w", err)
	}
	if enabled || heads {
		if err := faces.OnEnabled(); err != nil {
			return err
		}
	}
	if processingService.HasPhotoFaceDetectionProfiles() {
		if err := jobSupervisor.StartWorker("process:photo-face-detection", func(ctx context.Context) error {
			return processingService.PhotoFaceDetectionBackfill(ctx, logger, renditionWorkers)
		}); err != nil {
			return fmt.Errorf("starting photo face detection: %w", err)
		}
	}
	if err := startEmbeddingWorkerIfReady(jobSupervisor, embeddingRuntimeRegistry,
		func() (embeddingJobRunner, error) {
			worker, workerErr := processing.NewEmbeddingWorker(processing.EmbeddingWorkerConfig{
				Catalog: s, Authority: s, Blobs: blobs, GenerationBlobs: blobs, Runtime: embeddingRuntimeRegistry,
				Gate: operationGate, Owner: "daemon-embedding-worker",
				LeaseDuration: 5 * time.Minute, IdleDelay: time.Second,
				RetryLimit: 3, RetryBaseDelay: time.Second, MaxRetryDelay: 30 * time.Second,
				AttemptLifetime: 30 * time.Minute, MaxRows: 100_000,
				MaxDimensions: 1_048_576, MaxVectorBlobBytes: 64 << 20,
				DescriptorFingerprints: embeddingRuntimeRegistry.Fingerprints(),
			})
			if workerErr != nil {
				return nil, fmt.Errorf("configuring embedding worker: %w", workerErr)
			}
			return worker, nil
		}); err != nil {
		return err
	}
	if err := startVectorIndexWorker(jobSupervisor, func() (embeddingJobRunner, error) {
		worker, workerErr := processing.NewIndexWorker(processing.IndexWorkerConfig{
			Mutate:    operationGate.MutateContext,
			Retryable: vectorIndexRetryPolicy(),
			ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
				return s.ReadVectorIndexVectorSet(ctx, blobs, member)
			},
			Catalog: s, Owner: "daemon-vector-index-worker", BuildLease: 30 * time.Minute,
			ReaderLease: 5 * time.Minute, IdleDelay: time.Second,
		})
		if workerErr != nil {
			return nil, fmt.Errorf("configuring vector index worker: %w", workerErr)
		}
		return worker, nil
	}); err != nil {
		return err
	}
	placementRunner := blob.PlacementRunner{
		Metadata: s, Blobs: blobs, Commit: operationGate.PhysicalMutate,
	}
	if err := placementRunner.Resume(sigCtx, jobSupervisor); err != nil {
		return fmt.Errorf("resuming durable storage operations: %w", err)
	}

	listener, err := kitdaemon.Listen(ctx, kitdaemon.Endpoint{
		Network: kitdaemon.NetworkTCP,
		Address: net.JoinHostPort(cfg.Server.BindAddr, strconv.Itoa(cfg.Server.APIPort)),
	})
	if err != nil {
		return fmt.Errorf("binding API listener: %w", err)
	}
	defer func() { _ = listener.Close() }()
	localListener, addr, err := listenLocalDiscovery(ctx, listener)
	if err != nil {
		return fmt.Errorf("binding local API listener: %w", err)
	}
	if localListener != nil {
		defer func() { _ = localListener.Close() }()
	}

	webListener, webURL, err := listenWebOrigin(
		ctx, cfg.Web.Enabled && docweb.Available(),
	)
	if err != nil {
		return err
	}
	if webListener != nil {
		defer func() { _ = webListener.Close() }()
	}
	if cfg.Web.PublicOrigin != "" && webURL == "" {
		logger.Warn("[web] public_origin ignored: this build has no web application assets; "+
			"browser sign-in and the Host allowlist are disabled", "public_origin", cfg.Web.PublicOrigin)
	}

	shutdownToken, err := randomHex32()
	if err != nil {
		return fmt.Errorf("generating shutdown token: %w", err)
	}

	// The daemon always requires an API key. A configured key is used as-is;
	// otherwise a fresh per-run key is generated and published only to
	// same-user clients via the runtime record inside owner-private DOCBANK_HOME
	// — never over the network, never logged.
	webLoginEnabled := cfg.Server.APIKey != ""
	apiKey := cfg.Server.APIKey
	if apiKey == "" {
		apiKey, err = randomHex32()
		if err != nil {
			return fmt.Errorf("generating ephemeral API key: %w", err)
		}
	}
	cfg.Server.APIKey = apiKey

	// Hosted MCP is served at /mcp on the API listener, or on its own loopback
	// listener when [mcp.http] port differs from the API port.
	var mcpHTTP *http.Server
	var mcpListener net.Listener
	var mcpHandler http.Handler
	var drainMCP func(context.Context) error
	mcpURL := ""
	if mcpSkipped != nil {
		if errors.Is(mcpSkipped, errMCPHTTPCredentialUnset) || errors.Is(mcpSkipped, errMCPHTTPCredentialUnavailable) {
			logger.Info("docbank MCP HTTP not hosted; no MCP credential is set")
		} else {
			logger.Warn("docbank MCP HTTP not hosted", "error", mcpSkipped)
		}
	}
	if mcpToken != "" {
		connection := daemonconn.New("http://"+addr, apiKey)
		defer func() { _ = connection.Close() }()
		mcpServer := docmcp.NewServerWithConnection(connection, docmcp.ServerOptions{Logger: logger})
		options := docmcp.HTTPOptions{
			BearerToken: mcpToken, AllowedHosts: cfg.MCP.HTTP.AllowedHosts, PublicOrigin: cfg.MCP.HTTP.PublicOrigin, Logger: logger,
		}
		if cfg.MCPHTTPSharesAPIListener() {
			handler, err := docmcp.PrepareHTTPHandler(context.WithoutCancel(ctx), mcpServer, cfg.Server.BindAddr, options)
			if err != nil {
				return fmt.Errorf("starting daemon MCP HTTP: %w", err)
			}
			gate := docmcp.NewRequestGate()
			mcpHandler, drainMCP = gate.Wrap(handler), gate.Shutdown
			mcpURL = "http://" + listener.Addr().String() + mcpHTTPPath
		} else {
			mcpHTTP, mcpListener, err = docmcp.ListenHTTP(context.WithoutCancel(ctx), mcpServer,
				cfg.MCPHTTPListenAddr(), options)
			if err != nil {
				return fmt.Errorf("starting daemon MCP HTTP: %w", err)
			}
			defer func() { _ = mcpListener.Close() }()
			drainMCP = drainHTTPServer(mcpHTTP)
			mcpURL = "http://" + mcpListener.Addr().String() + mcpHTTPPath
		}
	}

	persistent := os.Getenv(daemonconn.EnvPersistentDaemon) == "true"
	var idleTimeout time.Duration
	if background && !persistent && cfg.Server.IdleTimeout.Std() > 0 && len(cfg.Watches) == 0 && cfg.Storage.PackInterval.Std() == 0 && drainMCP == nil {
		idleTimeout = cfg.Server.IdleTimeout.Std()
	}
	rtStore := daemonconn.RuntimeStore(layout.Root)
	webAddress := ""
	if webListener != nil {
		webAddress = webListener.Addr().String()
	}
	record := daemonconn.NewRecord(addr, apiKey, shutdownToken, webAddress)
	if background {
		record.Metadata[daemonconn.MetaIdleTimeout] = idleTimeout.String()
	}
	record.Metadata[daemonconn.MetaExplicitStart] = strconv.FormatBool(persistent)
	if localListener != nil {
		record.Metadata["network_address"] = listener.Addr().String()
	}
	recPath, err = rtStore.Write(record)
	if err != nil {
		return fmt.Errorf("writing daemon runtime record: %w", err)
	}
	for _, watchConfig := range cfg.Watches {
		watcher, err := ingest.NewWatcher(
			&ingest.Ingester{Store: s, Blobs: blobs}, layout.Root, watchConfig,
			operationGate.MutateContext, logger,
		)
		if err != nil {
			return fmt.Errorf("configuring watch %q: %w", watchConfig.Name, err)
		}
		watcher.AfterImport = watchImportAdmission(watchConfig, processingService.AdmitImportedRendition)
		if err := jobSupervisor.StartWorker("watch:"+watchConfig.Name, watcher.Run); err != nil {
			return fmt.Errorf("starting watch %q: %w", watchConfig.Name, err)
		}
	}
	textWorker, err := processing.NewTextExtractWorker(s, blobs, operationGate.MutateContext)
	if err != nil {
		return fmt.Errorf("configuring text extraction: %w", err)
	}
	if err := jobSupervisor.StartWorker("extract:plain-text", textWorker.Run); err != nil {
		return fmt.Errorf("starting text extraction: %w", err)
	}
	packageMailbox := mailbox.Service{Store: s, Blobs: blobs}
	packageWorker, err := processing.NewPackageImportWorker(processing.PackageImportConfig{
		Catalog: s, Blobs: blobs, Mutate: operationGate.MutateContext,
		Owner: "daemon-package-import-worker", LeaseDuration: 5 * time.Minute,
		IdleDelay: time.Second, OpenContainer: func(ctx context.Context, owner, id string) (io.ReaderAt, int64, error) {
			container, err := s.MailboxContainer(ctx, owner, id)
			if err != nil {
				return nil, 0, err
			}
			if container.Format != "zip" || container.State != "sealed" {
				return nil, 0, store.ErrMailboxConflict
			}
			reader, err := packageMailbox.ReaderAt(ctx, container)
			return reader, container.Size, err
		},
	})
	if err != nil {
		return fmt.Errorf("configuring package import worker: %w", err)
	}
	if err := jobSupervisor.StartWorker("import:packages", packageWorker.Run); err != nil {
		return fmt.Errorf("starting package import worker: %w", err)
	}
	if cfg.Storage.PackInterval.Std() > 0 {
		packRun := api.ScheduledPackRunner(operationGate, s, blobs, cfg.Storage.PackMaxBytes, logger)
		if err := jobSupervisor.StartWorker("storage:pack", func(ctx context.Context) error {
			return processing.RunPackSchedule(
				ctx, cfg.Storage.PackInterval.Std(), packRun, logger)
		}); err != nil {
			return fmt.Errorf("starting automatic packing: %w", err)
		}
	}

	backupScheduleWake := make(chan struct{}, 1)
	if err := api.StartBackupSchedule(ctx, api.Deps{Store: s, Blobs: blobs, VaultRoot: layout.Root, Cfg: cfg, Gate: operationGate, Logger: logger, Jobs: jobSupervisor, Tracker: tracker, BackupScheduleWake: backupScheduleWake}); err != nil {
		return fmt.Errorf("starting scheduled backups: %w", err)
	}

	var stopOnce sync.Once
	stopCh := make(chan struct{})
	stop := func() { stopOnce.Do(func() { close(stopCh) }) }

	photoImports := api.NewPhotoImportRunner(api.Deps{Store: s, Blobs: blobs, Gate: operationGate, Tracker: tracker})
	if err := photoImports.Resume(sigCtx, jobSupervisor); err != nil {
		return err
	}
	photoCheckouts := api.NewPhotoCheckoutService(api.Deps{Store: s, Blobs: blobs, VaultRoot: layout.Root, Cfg: cfg, Gate: operationGate, Tracker: tracker})
	if err := photoCheckouts.Resume(sigCtx, jobSupervisor); err != nil {
		return err
	}
	if telemetryReporter.Enabled() {
		if err := jobSupervisor.Start(telemetry.HeartbeatJobName, func(ctx context.Context) error {
			jobs.ReportBusy(ctx, false)
			posthog.RunHeartbeat(ctx, telemetryReporter, logger)
			return nil
		}); err != nil {
			logger.Warn("telemetry heartbeat not started", "error", err)
		}
	}
	hostedVaults := hostedvault.New(hostedvault.Options{Providers: loadProviders, Logger: logger})
	// Ends every hosted vault open after the last request has finished.
	defer func() {
		// Runs after sigCtx ends, so it must not inherit that cancellation.
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), daemonconn.HostedReleaseTimeout)
		defer cancel()
		if err := hostedVaults.Close(releaseCtx); err != nil {
			logger.Warn("hosted vault opens were not all ended", "error", err)
		}
	}()
	srv := api.NewServer(api.Deps{
		Hosted: hostedVaults,
		Store:  s, Blobs: blobs, VaultRoot: layout.Root, Cfg: cfg, Logger: logger,
		RequestEmailPDF:           requestEmailPDF,
		EmailPDFUnavailableReason: emailPDFUnavailableReason,
		StartedAt:                 time.Now(), ShutdownToken: shutdownToken, Shutdown: stop, Tracker: tracker,
		BackupScheduleWake: backupScheduleWake,
		Jobs:               jobSupervisor, Gate: operationGate, WebURL: webURL, BlobRegistry: blobRegistry,
		WebLoginEnabled: webLoginEnabled, APIAddress: addr,
		Processing: processingService, LocalText: localText, PDFText: pdfText, Faces: faces,
		LocalTextStatus: func(ctx context.Context) (api.LocalTextStatus, error) {
			return localTextStatus(ctx, processingProfiles, processingService, restartPending.Load(), inherited, inheritedReady.Load())
		}, EnsureEmail: processing.EnsureEmailTarget,
		PublishEmailDocuments: processing.PublishEmailDocuments,
		PageRuntime:           pageRuntime,
		Exports:               exportWorker,
		TelemetryCapture:      telemetry.CaptureHandler(telemetryReporter, layout.Root),
		RepackPage:            daemonRepackPage,
	})
	defer srv.Close()
	newHTTPServer := func(handler http.Handler) *http.Server {
		return &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
		}
	}
	mainHandler := srv.Handler()
	if mcpHandler != nil {
		mainHandler = withMCPRoute(mainHandler, mcpHandler)
	}
	servers := []servingHTTP{{name: "API", server: newHTTPServer(mainHandler), listener: listener}}
	if localListener != nil {
		servers = append(servers,
			servingHTTP{name: "local API", server: newHTTPServer(srv.Handler()), listener: localListener})
	}
	if webListener != nil {
		servers = append(servers,
			servingHTTP{name: "web", server: newHTTPServer(srv.Handler()), listener: webListener})
	}

	if mcpHTTP != nil {
		servers = append(servers, servingHTTP{name: "MCP HTTP", server: mcpHTTP, listener: mcpListener, drainedFirst: true})
	}

	if idleTimeout > 0 {
		if err := jobSupervisor.Start("daemon.idle-timeout", func(ctx context.Context) error {
			idleWatch(ctx, tracker, idleTimeout, logger, func(ctx context.Context) (bool, error) {
				for _, lane := range lanes {
					pending, err := lane.Pending(ctx)
					if pending || err != nil {
						return pending, err
					}
				}
				return pdfText.Pending(ctx)
			}, stop)
			return nil
		}); err != nil {
			return fmt.Errorf("starting idle-timeout job: %w", err)
		}
	}

	logger.Info("docbank daemon listening", "addr", listener.Addr().String(), "local_addr", addr, "pid", os.Getpid(), "background", background)
	if webListener != nil {
		logger.Info("docbank web application listening", "addr", webListener.Addr().String())
	}

	if mcpURL != "" {
		logger.Info("docbank MCP HTTP listening", "url", mcpURL)
	}
	if choice.Profile != "" {
		if err := jobSupervisor.StartWorker("embed:local-text", func(ctx context.Context) error {
			return runLocalText(ctx, localText, inherited, &inheritedReady, logger)
		}); err != nil {
			return err
		}
	}
	for _, lane := range lanes[1:] {
		if err := jobSupervisor.StartWorker("embed:local-text:"+lane.Selected, func(ctx context.Context) error {
			return lane.Backfill(ctx, logger)
		}); err != nil {
			return err
		}
	}
	if ready != nil {
		ready(serveReady{tracker: tracker, jobs: jobSupervisor})
	}

	return serveDaemonHTTP(sigCtx, stopCh, servers, drainMCP, func() {
		logger.Info("docbank daemon shutting down")
		jobSupervisor.Stop()
	}, srv.Shutdown)
}

type servingHTTP struct {
	name     string
	server   *http.Server
	listener net.Listener
	// drainedFirst marks the dedicated MCP server, which drainMCP shuts down.
	drainedFirst bool
}

const mcpHTTPPath = "/mcp"

// drainHTTPServer shuts server down, force-closing it when ctx ends first so
// stalled handlers see their request contexts canceled.
func drainHTTPServer(server *http.Server) func(context.Context) error {
	return func(ctx context.Context) error {
		err := server.Shutdown(ctx)
		if err != nil {
			_ = server.Close()
		}
		return err
	}
}

// withMCPRoute serves hosted MCP and its public icon aliases ahead of the API
// middleware. The MCP transport applies its own bearer, Host, and Origin checks.
func withMCPRoute(api, mcp http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case mcpHTTPPath, docmcp.OriginalDownloadPath, "/icon.png", "/favicon.ico":
			mcp.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
}

// mcpDrainTimeout caps the MCP drain so API shutdown keeps the rest of the
// shared drain deadline for processing, sessions, and its own listeners.
const mcpDrainTimeout = daemonconn.HTTPDrainTimeout / 2

// serveDaemonHTTP keeps the local API available until MCP reads have drained
// or their share of the drain deadline expires. drainMCP is nil when the
// daemon does not host MCP. All listeners share one deadline, including
// session cleanup and forced closes.
func serveDaemonHTTP(ctx context.Context, stopCh <-chan struct{}, servers []servingHTTP,
	drainMCP func(context.Context) error, stopJobs func(), shutdownAPI func(context.Context) error,
) error {
	type serveResult struct {
		name string
		err  error
	}
	errCh := make(chan serveResult, len(servers))
	for _, running := range servers {
		go func() {
			errCh <- serveResult{name: running.name, err: running.server.Serve(running.listener)}
		}()
	}

	var serveErr error
	select {
	case result := <-errCh:
		if !errors.Is(result.err, http.ErrServerClosed) {
			serveErr = fmt.Errorf("daemon %s server: %w", result.name, result.err)
		}
	case <-ctx.Done():
	case <-stopCh:
	}
	stopJobs()
	// The bounded drain runs after ctx ends, so it must not inherit that cancellation.
	shutdownCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), daemonconn.HTTPDrainTimeout)
	defer cancel()
	// Drain MCP while its API-backed reads can still complete against the API.
	// A stalled read has its request context canceled.
	var shutdownErr error
	if drainMCP != nil {
		mcpCtx, cancelMCP := context.WithTimeout(shutdownCtx, mcpDrainTimeout)
		err := drainMCP(mcpCtx)
		cancelMCP()
		if err != nil {
			shutdownErr = fmt.Errorf("draining daemon MCP HTTP requests: %w", err)
		}
	}
	shutdownErr = errors.Join(shutdownErr, shutdownAPI(shutdownCtx))
	for _, running := range servers {
		if running.drainedFirst {
			continue
		}
		if err := running.server.Shutdown(shutdownCtx); err != nil {
			_ = running.server.Close()
			shutdownErr = errors.Join(shutdownErr,
				fmt.Errorf("draining daemon %s requests: %w", running.name, err))
		}
	}
	if shutdownErr != nil {
		// A timed-out drain means handlers may still be running. Force-close
		// their connections before the deferred store close and lock release,
		// and report the shutdown as unclean rather than pretending success.
		return errors.Join(serveErr, shutdownErr)
	}
	return serveErr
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

// startProcessingJobs registers the daemon jobs that derive data from stored
// originals. The rendition worker starts only when a provider adapter is
// bound, so `docbank jobs` never reports rendition work that cannot happen.
func startProcessingJobs(
	supervisor *jobs.Supervisor, s *store.Store, blobs *blob.Store,
	spoolParent string,
	runtimes *processing.RenditionRuntimeRegistry, renditionWorkers int, gate *api.OperationGate, logger *slog.Logger,
) error {
	if runtimes.Ready() {
		for index := range renditionWorkers {
			name := "process:renditions"
			if index > 0 {
				name += ":" + strconv.Itoa(index)
			}
			worker, err := processing.NewRenditionWorker(processing.RenditionWorkerConfig{
				Catalog: s, Blobs: blobs, Runtime: runtimes, Gate: gate,
				Owner: fmt.Sprintf("daemon-rendition-worker-%d", index), LeaseDuration: 5 * time.Minute,
				IdleDelay: time.Second, Logger: logger, Clock: renditionWorkerClock,
			})
			if err != nil {
				return fmt.Errorf("configuring rendition worker: %w", err)
			}
			if err := supervisor.StartWorker(name, worker.Run); err != nil {
				return fmt.Errorf("starting rendition worker: %w", err)
			}
		}
	}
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
	if err := supervisor.StartWorker("maintenance:auxiliary-checksums", checksums.Run); err != nil {
		return fmt.Errorf("starting auxiliary checksum backfill: %w", err)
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
	if err := supervisor.StartWorker("extract:source-metadata", metadata.Run); err != nil {
		return fmt.Errorf("starting source metadata backfill: %w", err)
	}
	if err := supervisor.StartWorker("extract:photo-sidecars", newPhotoSidecarBackfill(s, blobs, gate, logger)); err != nil {
		return fmt.Errorf("starting photo sidecar backfill: %w", err)
	}
	previews, err := newVisualPreviewBackfill(s, blobs, gate, logger)
	if err != nil {
		return err
	}
	if err := supervisor.StartWorker(store.VisualPreviewLane, previews.Run); err != nil {
		return fmt.Errorf("starting visual preview backfill: %w", err)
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
	if err := supervisor.StartWorker("derive:photo-quality", quality.Run); err != nil {
		return fmt.Errorf("starting photo quality backfill: %w", err)
	}
	emailFingerprint, err := processing.EmailDecoderFingerprint()
	if err != nil {
		return fmt.Errorf("fingerprinting email decoder: %w", err)
	}
	emailBodyProfileFingerprint, err := processing.EmailBodyProfileFingerprint()
	if err != nil {
		return fmt.Errorf("fingerprinting email body profile: %w", err)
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
	if err := supervisor.StartWorker("extract:email", email.Run); err != nil {
		return fmt.Errorf("starting email backfill: %w", err)
	}
	documentEvents := processing.NewDocumentEventBackfill(s, gate.MutateContext, logger)
	documentEvents.WriteRevision = s.WriteRevision
	if err := supervisor.StartWorker("derive:document-events", documentEvents.Run); err != nil {
		return fmt.Errorf("starting document event backfill: %w", err)
	}
	documentPeople := processing.NewDocumentPeopleBackfill(s, gate.MutateContext, logger)
	documentPeople.WriteRevision = s.WriteRevision
	if err := supervisor.StartWorker("derive:document-people", documentPeople.Run); err != nil {
		return fmt.Errorf("starting document people derivation: %w", err)
	}
	return startRetentionMaintenance(supervisor, s, gate, logger)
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

func startRetentionMaintenance(
	supervisor *jobs.Supervisor, s *store.Store, gate *api.OperationGate, logger *slog.Logger,
) error {
	pruneRetention := func(ctx context.Context) error {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			jobs.ReportBusy(ctx, true)
			if err := gate.MutateContext(ctx, func() error {
				_, preflightErr := s.ExpirePackagePreflights(ctx, "")
				_, storageErr := s.PruneExpiredStorageOperations(ctx, time.Now())
				return errors.Join(preflightErr, storageErr)
			}); err != nil && !errors.Is(err, context.Canceled) {
				logger.Warn("retention maintenance failed", "error", err)
			}
			jobs.ReportBusy(ctx, false)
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
	}
	if err := supervisor.StartWorker("maintenance:retention", pruneRetention); err != nil {
		return fmt.Errorf("starting retention maintenance: %w", err)
	}
	return nil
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
	specs := make([]blob.StoreSpec, 0, len(stores))
	for _, item := range stores {
		if item.Role == "primary" {
			continue
		}
		spec := blob.StoreSpec{ID: item.ID, Kind: item.Kind, Role: item.Role, Lifecycle: item.Lifecycle, Binding: item.Binding, OwnershipEpoch: item.OwnershipEpoch}
		if reason := pending[item.ID]; reason != nil {
			spec.UnavailableReason = reason.Error()
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

func startCheckoutStoreWaits(supervisor *jobs.Supervisor, registry *blob.Registry, specs []blob.StoreSpec, cfg config.Config, catalog *store.Store, logger *slog.Logger) error {
	for _, spec := range specs {
		if spec.UnavailableReason == "" {
			continue
		}
		if err := supervisor.Start("checkout:startup:"+spec.ID, func(ctx context.Context) error {
			if err := waitForCheckoutValidation(ctx, func(ctx context.Context) error {
				binding := cfg.StoreBindings[spec.Binding]
				if _, err := os.Stat(binding.Path); err != nil {
					return err
				}
				return validateCheckoutBinding(ctx, catalog, binding)
			}, logger); err != nil {
				return err
			}
			registry.CompleteStartupCheck(ctx, spec.ID)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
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
		defer jobs.ReportBusy(ctx, false)
		return check(ctx)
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
	logger *slog.Logger, pending func(context.Context) (bool, error), stop func()) {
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
			if t.IdleFor() >= timeout && localTextIdle(ctx, t, timeout, pending, logger) {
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
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("reading random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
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

// watchProfileNames returns the effective routed profiles once, in stable order.
func watchProfileNames(watches []config.WatchConfig) []string {
	names := make(map[string]bool)
	for _, watch := range watches {
		if watch.Profile != "" {
			names[watch.Profile] = true
		}
		for _, name := range watch.Profiles {
			if name != "" {
				names[name] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
}
