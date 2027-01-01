package daemonserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/kit/atomicfile"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/telemetry/posthog"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/hostedvault"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/localmodels"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/maintenance"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/pdfstamp"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/telemetry"
)

var (
	PrepareReleasedSchemaUpgradeFunc = func(ctx context.Context, path string) error {
		return store.PrepareReleasedSchemaUpgrade(ctx, path, corestore.DefaultSQLiteDriver())
	}
	inspectReleasedSchemaUpgradeFunc = store.InspectReleasedSchemaUpgrade
)

type swappableHandler struct {
	current atomic.Pointer[http.Handler]
}

func (h *swappableHandler) Store(next http.Handler) {
	h.current.Store(&next)
}

func (h *swappableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if current := h.current.Load(); current != nil && *current != nil {
		(*current).ServeHTTP(w, r)
		return
	}
	http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
}

type DaemonStartupStatus struct {
	mu     sync.RWMutex
	failed bool
	code   string
	detail string
}

func (s *DaemonStartupStatus) Fail(code string, err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = true
	s.code = code
	s.detail = "the vault upgrade did not finish; check the daemon logs for the cause: " + err.Error()
}

func (s *DaemonStartupStatus) State() (bool, string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.failed, s.code, s.detail
}

type daemonVault struct {
	srv              *api.Server
	pendingIdle      func(context.Context) (bool, error)
	startMaintenance func() error
	close            func(context.Context)
}

type daemonVaultParams struct {
	rootCtx           context.Context
	sigCtx            context.Context
	layout            home.Layout
	cfg               config.Config
	logger            *slog.Logger
	telemetryReporter *telemetry.Reporter
	jobSupervisor     *jobs.Supervisor
	tracker           *api.ActivityTracker
	startedAt         time.Time
	shutdownToken     string
	stop              func(bool)
	stopping          <-chan struct{}
	webURL            string
	webLoginEnabled   bool
	apiAddr           string
	// registerVault transfers vault cleanup ownership to Serve right
	// before supervised jobs start, so jobSupervisor.Shutdown always drains
	// workers before storage or server resources close.
	registerVault func(*daemonVault)
}

var EnsureNonUniqueIndexesFunc = (*store.Store).EnsureNonUniqueIndexes

func startStoreMaintenanceJobs(
	supervisor *jobs.Supervisor, s *store.Store, gate *api.OperationGate, logger *slog.Logger,
) error {
	if err := supervisor.StartWorker("maintenance:indexes", func(ctx context.Context) error {
		jobs.ReportBusy(ctx, false)
		if err := s.CleanupStaleUpgradeFiles(); err != nil {
			logger.Warn("cleaning stale upgrade staging files failed", "error", err)
		}
		missing, err := s.MissingNonUniqueIndexes(ctx)
		if err != nil || len(missing) == 0 {
			return err
		}
		jobs.ReportBusy(ctx, true)
		defer jobs.ReportBusy(ctx, false)
		created, err := EnsureNonUniqueIndexesFunc(s, ctx, gate.MutateContext)
		if err != nil {
			return err
		}
		if created > 0 {
			logger.Info("built missing SQLite indexes in background", "count", created)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("starting index maintenance: %w", err)
	}
	if err := supervisor.StartWorker("maintenance:legacy-plain-text", func(ctx context.Context) error {
		jobs.ReportBusy(ctx, false)
		pending, err := s.LegacyPlainTextPending(ctx)
		if err != nil || !pending {
			return err
		}
		jobs.ReportBusy(ctx, true)
		defer jobs.ReportBusy(ctx, false)
		return gate.MutateContext(ctx, func() error {
			_, err := s.MigrateLegacyPlainText(ctx)
			return err
		})
	}); err != nil {
		return fmt.Errorf("starting legacy plain-text migration: %w", err)
	}
	if err := supervisor.StartWorker("maintenance:photo-metadata", func(ctx context.Context) error {
		jobs.ReportBusy(ctx, false)
		needed, err := s.PhotoTechnicalMetadataNeedsRefresh(ctx)
		if err != nil || !needed {
			return err
		}
		jobs.ReportBusy(ctx, true)
		defer jobs.ReportBusy(ctx, false)
		return s.RefreshPhotoTechnicalMetadata(ctx, gate.MutateContext)
	}); err != nil {
		return fmt.Errorf("starting photo metadata projection refresh: %w", err)
	}
	return nil
}

func startupMaintenanceRunning(supervisor *jobs.Supervisor) bool {
	if supervisor == nil {
		return false
	}
	for _, snap := range supervisor.Snapshot() {
		if snap.Status != jobs.StatusRunning {
			continue
		}
		switch snap.Name {
		case "maintenance:schema-upgrade",
			"maintenance:indexes",
			"maintenance:legacy-plain-text",
			"maintenance:photo-metadata",
			"probe:email-pdf",
			"probe:page-runtime":
			return true
		}
	}
	return false
}

func initializeDaemonVault(p daemonVaultParams) (_ *daemonVault, retErr error) {
	sigCtx := p.sigCtx
	cfg := p.cfg
	layout := p.layout
	logger := p.logger
	jobSupervisor := p.jobSupervisor
	tracker := p.tracker

	var cleanups []func(context.Context)
	addCleanup := func(fn func(context.Context)) {
		cleanups = append(cleanups, fn)
	}
	runCleanups := func(ctx context.Context) {
		for _, cleanup := range slices.Backward(cleanups) {
			cleanup(ctx)
		}
	}
	cleanupOwnedByCaller := false
	defer func() {
		if retErr != nil && !cleanupOwnedByCaller {
			runCleanups(context.WithoutCancel(p.rootCtx))
		}
	}()

	// Phase 1: open storage, validate all configuration, and construct workers
	// and the API server before launching any background goroutine.
	s, err := store.OpenWithOptions(sigCtx, layout.DBPath(), store.OpenOptions{
		DeferBackgroundMaintenance: true,
		SkipReleasedSchemaUpgrade:  true,
	})
	if err != nil {
		return nil, err
	}
	addCleanup(func(context.Context) { _ = s.Close() })
	if err := s.ExpireInterruptedRenditionLeases(sigCtx, time.Now()); err != nil {
		return nil, fmt.Errorf("recovering interrupted rendition jobs: %w", err)
	}

	catalogStores, err := s.BlobStores(sigCtx)
	if err != nil {
		return nil, err
	}
	if err := validateConfiguredWatchStores(sigCtx, cfg, catalogStores); err != nil {
		return nil, err
	}
	watchNames := make([]string, 0, len(cfg.Watches))
	for _, watch := range cfg.Watches {
		watchNames = append(watchNames, watch.Name)
	}
	if err := s.DeleteWatchSourceAbsencesExcept(sigCtx, watchNames); err != nil {
		return nil, err
	}
	storeSpecs, err := validateConfiguredCheckoutStartup(sigCtx, cfg, catalogStores, func(ctx context.Context, binding config.StoreBindingConfig) error {
		return validateCheckoutBinding(ctx, s, binding)
	})
	if err != nil {
		return nil, err
	}
	blobRegistry := blob.NewRegistry(sigCtx, s.VaultID(), cfg.StoreBindings, storeSpecs)
	blobOptions := blob.ManagedOptions()
	blobOptions.Registry = blobRegistry
	blobs, err := blob.NewWithOptions(
		store.NewPackCatalog(s), layout.BlobsDir(), blobOptions,
	)
	if err != nil {
		_ = blobRegistry.Close()
		return nil, err
	}
	addCleanup(func(context.Context) { _ = blobs.Close() })

	if err := modelruntime.RecoverEmbeddingRuntimeSpool(sigCtx, layout.BlobTmpDir()); err != nil {
		return nil, err
	}
	if _, err := emailmime.RecoverStale(sigCtx, layout.BlobTmpDir()); err != nil {
		return nil, fmt.Errorf("recovering email decoder spool: %w", err)
	}
	if err := processing.RecoverNativePDFSpool(sigCtx, layout.BlobTmpDir()); err != nil {
		return nil, fmt.Errorf("recovering native PDF staging: %w", err)
	}
	retained, err := blobs.CleanTmp()
	if err != nil {
		return nil, err
	}
	if retained != nil {
		logger.Warn("blob staging file retained; cleanup will retry on the next start", "error", strings.ReplaceAll(retained.Error(), "\n", "; "))
	}

	operationGate := api.NewOperationGate()
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolving supervised PDF worker: %w", err)
	}
	pdfstamp.ConfigureWorker(executable)
	addCleanup(func(context.Context) { pdfstamp.ConfigureWorker("") })

	exportWorker, err := processing.NewExportWorker(s, blobs, layout.Root, operationGate)
	if err != nil {
		return nil, err
	}
	pageRuntime := newPageRuntimeHolder(cfg.PageRuntime != nil)
	emailPDF, err := prepareEmailPDFState(cfg, logger)
	if err != nil {
		return nil, err
	}

	runtimeRegistry := processing.NewRenditionRuntimeRegistry()
	embeddingRuntimes, err := modelruntime.ConfigureEmbeddingRuntimeBundle(cfg)
	if err != nil {
		return nil, fmt.Errorf("configuring embedding runtimes: %w", err)
	}
	// A managing app supplies a reader only when no reader is configured.
	var ownReaders []string
	for name, profile := range cfg.RenditionProfiles {
		if profile.DescriptorID == vision.ProviderID {
			ownReaders = append(ownReaders, name)
		}
	}
	slices.Sort(ownReaders)
	managedReader := ""
	if reader := cfg.ImageReader; reader != nil && len(ownReaders) == 0 {
		withReader, readerErr := cfg.WithImageReader(*reader)
		if readerErr == nil && reader.CredentialEnv != "" && !config.ValidSecret(os.Getenv(reader.CredentialEnv)) {
			readerErr = fmt.Errorf("environment variable %s must contain 1-4096 bytes without whitespace or control bytes", reader.CredentialEnv)
		}
		if readerErr != nil {
			logger.Warn("image reader from the managing app is not used", "error", readerErr)
		} else {
			cfg, managedReader = withReader, config.ImageReaderProfile
		}
	}
	pdfReaderName := configuredScanReader(cfg, logger)
	if pdfReaderName != "" {
		runtimeRegistry.ScanReader = cfg.RenditionProfiles[cfg.ProcessingProfiles[pdfReaderName].Rendition].DescriptorFingerprint
	}
	if pdfReaderName == "" {
		readers := ownReaders
		if managedReader != "" {
			readers = []string{managedReader}
		}
		for _, reader := range readers {
			withPDF, readerErr := cfg.WithPDFReader(reader)
			if readerErr != nil {
				logger.Warn("scanned PDF reader is not used", "reader", reader, "error", readerErr)
			} else {
				cfg, pdfReaderName = withPDF, reader+"-pdf-pages"
				break
			}
		}
	}
	cfg, embeddingsOff, err := turnOffOutdatedPDFText(cfg, logger)
	if err != nil {
		return nil, err
	}
	processingProfiles, err := modelruntime.ExecutableProcessingProfiles(cfg, embeddingRuntimes)
	if err != nil {
		return nil, fmt.Errorf("configuring executable processing profiles: %w", err)
	}

	configured := localmodels.HasTextEmbedding(processingProfiles)
	choice, err := localmodels.ReadTextChoice(layout.Root)
	if err != nil {
		if choice.Targets != nil {
			return nil, fmt.Errorf("read embedding server selection: %w", err)
		}
		logger.Warn("read local text selection; indexing remains inactive", "error", err)
		choice = config.LocalTextConfig{}
	}
	startupChoice := choice
	inherited, inheritedServer := false, false
	// A profile that is off for now must not hand its text to another provider.
	if err == nil && choice.Profile == "" && choice.Targets == nil && !embeddingsOff {
		choice, err = localmodels.InheritedTextChoice(processingProfiles)
		if err != nil {
			logger.Warn("read shared search by meaning choice; indexing remains inactive", "error", err)
		}
		inherited, inheritedServer = choice.Profile != "" || choice.Targets != nil, choice.Targets != nil
	}
	// A saved setup already works, so it reads as ready before the helper starts.
	saved := !inherited && err == nil && choice.Profile == config.LocalTextProfile && choice.Targets == nil
	inherited = inherited || saved
	baseConfig := cfg
	candidateProfiles := func(mode, name, model string) (map[string]processing.ProfileConfig, config.Config, error) {
		candidate, err := localmodels.TextCandidate(baseConfig, mode, name, model)
		if err != nil {
			return nil, candidate, err
		}
		bundle, err := modelruntime.ConfigureEmbeddingRuntimeBundle(candidate)
		if err != nil {
			return nil, candidate, err
		}
		profiles, err := modelruntime.ExecutableProcessingProfiles(candidate, bundle)
		return profiles, candidate, err
	}
	serverCandidateProfiles := func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []processing.LocalTextRetained, error) {
		candidate, retained, err := localmodels.TextServerCandidate(baseConfig, choice, target, name)
		if err != nil {
			return nil, candidate, retained, err
		}
		bundle, err := modelruntime.ConfigureEmbeddingRuntimeBundle(candidate)
		if err != nil {
			return nil, candidate, retained, err
		}
		profiles, err := modelruntime.ExecutableProcessingProfiles(candidate, bundle)
		return profiles, candidate, retained, err
	}
	var selectedProfiles []string
	if choice.Targets != nil {
		cfg, selectedProfiles = localmodels.RestoreTextTargets(cfg, processingProfiles, choice, serverCandidateProfiles, logger)
		if inheritedServer {
			// The shared server runs in the inherited lane, and saves start from no file.
			choice = config.LocalTextConfig{}
			if len(selectedProfiles) != 0 {
				choice.Profile, selectedProfiles = config.LocalTextProfile, nil
			}
		}
	} else if choice.Profile != "" {
		selected, candidate, err := candidateProfiles(choice.Server, choice.Profile, embedlocal.Granite30MModel)
		if err == nil && selected[choice.Profile].RenditionProvider == nil {
			err = processing.ErrProfileNotConfigured
		}
		if err == nil {
			cfg, err = localmodels.ProjectTextProfile(cfg, processingProfiles, candidate, choice.Profile, selected[choice.Profile])
		}
		if err != nil {
			logger.Warn("restore local text selection; indexing remains inactive", "profile", choice.Profile, "error", err)
			choice = config.LocalTextConfig{}
		}
	}

	for _, watch := range cfg.Watches {
		for _, name := range watchProfileNames([]config.WatchConfig{watch}) {
			if _, ok := processingProfiles[name]; !ok {
				return nil, fmt.Errorf("watch %q profile %q has no executable runtime", watch.Name, name)
			}
		}
	}
	pdfName, pdfProfile, err := processing.NewPDFTextProfile()
	if err != nil {
		return nil, fmt.Errorf("configuring PDF text profile: %w", err)
	}
	if _, exists := processingProfiles[pdfName]; exists {
		return nil, fmt.Errorf("configured processing profile %q conflicts with the built-in PDF text profile", pdfName)
	}
	pdfProfile.RenditionProvider = &modelruntime.PDFTextPasswordsProvider{RenditionProvider: pdfProfile.RenditionProvider, PasswordFile: cfg.Media.PDFPasswordsFile}
	processingProfiles[pdfName] = pdfProfile
	webName, webProfile, err := processing.NewWebPageTextProfile()
	if err != nil {
		return nil, fmt.Errorf("configuring web page text profile: %w", err)
	}
	if _, exists := processingProfiles[webName]; exists {
		return nil, fmt.Errorf("configured processing profile %q conflicts with the built-in web page text profile", webName)
	}
	processingProfiles[webName] = webProfile
	suppliedName, suppliedProfile, err := processing.NewSuppliedMediaProfile(s, blobs, "daemon:operator")
	if err != nil {
		return nil, fmt.Errorf("configuring supplied media profile: %w", err)
	}
	suppliedProfile, err = processing.ComposeSuppliedMediaEmbeddings(suppliedProfile, processingProfiles, cfg.SuppliedMediaEmbeddingProfile)
	if err != nil {
		return nil, fmt.Errorf("configuring supplied media embeddings: %w", err)
	}
	if _, exists := processingProfiles[suppliedName]; exists {
		return nil, fmt.Errorf("configured processing profile %q conflicts with the built-in media profile", suppliedName)
	}
	processingProfiles[suppliedName] = suppliedProfile
	faceProfile, err := localmodels.FaceProfile()
	if err != nil {
		return nil, fmt.Errorf("configure local faces: %w", err)
	}
	processingProfiles[config.LocalFacesProfile] = faceProfile
	var photoModels *localmodels.PhotoSetup
	var photoEmbeddingWorker atomic.Pointer[processing.EmbeddingWorker]
	if !startupChoice.Off && (inherited || len(selectedProfiles) > 0 || localmodels.HasTextEmbedding(processingProfiles)) && !localmodels.HasImageQueryBinding(processingProfiles) {
		photoProfile, err := localmodels.PhotoProfile()
		if err != nil {
			return nil, fmt.Errorf("configure local photos: %w", err)
		}
		processingProfiles[config.LocalPhotosProfile] = photoProfile
		photoModels = &localmodels.PhotoSetup{Jobs: jobSupervisor}
	}
	captionName, captionProfile, err := processing.NewSuppliedCaptionProfile(s, blobs, "daemon:operator")
	if err != nil {
		return nil, fmt.Errorf("configuring supplied caption profile: %w", err)
	}
	if _, exists := processingProfiles[captionName]; exists {
		return nil, fmt.Errorf("configured processing profile %q conflicts with the built-in media profile", captionName)
	}
	processingProfiles[captionName] = captionProfile
	mediaTokenKey, err := randomKey32()
	if err != nil {
		return nil, fmt.Errorf("generating daemon media token key: %w", err)
	}
	mediaOrigins, mediaOriginProbes, err := configureMediaOrigins(cfg)
	if err != nil {
		return nil, fmt.Errorf("configuring media origins: %w", err)
	}
	watchProfiles := watchProfileNames(cfg.Watches)
	processingService, err := processing.NewService(sigCtx, processing.ServiceConfig{
		Catalog: s, Blobs: blobs, Gate: operationGate, Logger: logger, Profiles: processingProfiles,
		MeaningOff:        startupChoice.Off,
		Clock:             ProcessingServiceClock,
		WatchProfiles:     watchProfiles,
		RenditionRuntimes: runtimeRegistry,
		Principal:         "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir(),
		Lifecycle:     sigCtx,
		MediaMaxBytes: cfg.Media.MaxSourceBytes,
		MediaOrigins:  mediaOrigins, MediaOriginProbes: mediaOriginProbes, MediaTokenKey: mediaTokenKey,
		StartPhotoSetup: func(ctx context.Context) string {
			return photoModels.Start(ctx)
		},
		PhotoSetupStatus: photoModels.Status,
	})
	if err != nil {
		return nil, fmt.Errorf("configuring processing service: %w", err)
	}
	if photoModels != nil {
		setup := &processing.LocalTextSetup{Service: processingService, Selected: config.LocalPhotosProfile, Startup: photoModels.StartModels, ActivityBegin: tracker.Begin, ActivityEnd: tracker.End, PhotoTextConsent: func(ctx context.Context) (bool, *time.Time, error) {
			return localmodels.HasConsentedTextQuery(ctx, s, processingProfiles)
		}}
		photoModels.Eligible = setup.InheritedConsentEligible
		photoModels.Active = func(ctx context.Context) (bool, error) {
			return processingService.ProfileConsentActive(ctx, config.LocalPhotosProfile)
		}
		photoModels.Initialize = func(ctx context.Context) (bool, error) {
			active, err := setup.InitializeInherited(ctx, true)
			if active && err == nil {
				if worker := photoEmbeddingWorker.Load(); worker != nil {
					worker.RequestReconciliation()
				}
			}
			return active, err
		}
		active, err := processingService.ProfileConsentActive(sigCtx, config.LocalPhotosProfile)
		if err != nil {
			return nil, err
		}
		if active {
			photoModels.Start(sigCtx)
		}
	}

	var restartPending atomic.Bool
	var phase atomic.Int32
	if saved {
		phase.Store(int32(localmodels.PhaseReady))
	}
	if inherited && choice.Profile == "" {
		phase.Store(int32(localmodels.PhaseFailed))
	}
	localText := &processing.LocalTextSetup{Service: processingService, Selected: choice.Profile,
		ActivityBegin: tracker.Begin, ActivityEnd: tracker.End,
		Startup: localmodels.TextStartup(modelruntime.LocalEmbeddingOrigin, localmodels.StopOldEmbeddingServer),
		Switch:  localmodels.TextSwitch(layout.Root, &restartPending, localmodels.SaveTextChoice),
		Save:    localmodels.TextSaver(layout.Root, &restartPending, localmodels.SaveTextChoice, logger),
		CheckLocal: func() error {
			current, err := localmodels.ReadTextChoice(layout.Root)
			if err != nil {
				return err
			}
			if current.Targets != nil {
				return processing.ErrRemoteEmbeddingSelected
			}
			return nil
		},
	}
	if inherited && !inheritedServer && choice.Profile == config.LocalTextProfile {
		previousProfiles, _, err := candidateProfiles(choice.Server, choice.Profile, embedlocal.TextModel)
		if err != nil {
			return nil, fmt.Errorf("configuring previous local text profile: %w", err)
		}
		previous, err := processing.NewService(sigCtx, processing.ServiceConfig{Catalog: s, Blobs: blobs, Gate: operationGate, Logger: logger, Profiles: previousProfiles,
			EmbeddingHoldsFrom: processingService, MediaMaxBytes: cfg.Media.MaxSourceBytes,
			Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir(), Lifecycle: sigCtx})
		if err != nil {
			return nil, fmt.Errorf("configuring previous local text service: %w", err)
		}
		localText.Previous = previous
		addCleanup(func(context.Context) { previous.Stop() })
	}
	localText.Candidate = func(mode, name string) (*processing.Service, error) {
		profiles, _, err := candidateProfiles(mode, name, embedlocal.Granite30MModel)
		if err != nil {
			return nil, err
		}
		service, err := processing.NewService(sigCtx, processing.ServiceConfig{Catalog: s, Blobs: blobs, Gate: operationGate, Logger: logger, Profiles: profiles,
			EmbeddingHoldsFrom: processingService,
			MediaMaxBytes:      cfg.Media.MaxSourceBytes,
			Principal:          "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir(), Lifecycle: sigCtx})
		return service, err
	}
	localText.SaveTarget = localmodels.TextTargetSaver(layout.Root, &restartPending, localmodels.SaveTextChoice, func(target processing.LocalTextTarget, name string) (config.Config, []processing.LocalTextRetained, error) {
		return localmodels.TextServerCandidate(baseConfig, choice, target, name)
	})
	localText.RestartPending = restartPending.Load
	localText.CandidateTarget = func(target processing.LocalTextTarget, name string) (*processing.Service, []processing.LocalTextRetained, error) {
		profiles, _, retained, err := serverCandidateProfiles(target, name)
		if err != nil {
			return nil, retained, err
		}
		service, err := processing.NewService(sigCtx, processing.ServiceConfig{Catalog: s, Blobs: blobs, Gate: operationGate, Logger: logger, Profiles: profiles,
			EmbeddingHoldsFrom: processingService,
			MediaMaxBytes:      cfg.Media.MaxSourceBytes, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir(), Lifecycle: sigCtx})
		return service, retained, err
	}
	lanes := []*processing.LocalTextSetup{localText}
	for _, name := range selectedProfiles {
		lanes = append(lanes, &processing.LocalTextSetup{Service: processingService, Selected: name, ActivityBegin: tracker.Begin, ActivityEnd: tracker.End})
	}
	pdfText := &processing.PDFTextRunner{Service: processingService}
	if err := pdfText.Initialize(sigCtx); err != nil {
		return nil, fmt.Errorf("initializing automatic PDF text: %w", err)
	}

	webText := &processing.PDFTextRunner{Service: processingService, Profile: webName}
	if err := webText.Initialize(sigCtx); err != nil {
		return nil, fmt.Errorf("initializing automatic web page text: %w", err)
	}

	faces := &processing.FaceSetup{Service: processingService,
		Startup: localmodels.FaceStartup(modelruntime.LocalEmbeddingOrigin, localmodels.StopOldEmbeddingServer),
		OnEnabled: func() error {
			err := jobSupervisor.StartWorker("process:face-suggestions", func(ctx context.Context) error { return processingService.FaceSuggestionBackfill(ctx, logger) })
			if err != nil && !errors.Is(err, jobs.ErrDuplicate) {
				return fmt.Errorf("starting face suggestions: %w", err)
			}
			return nil
		},
	}
	var imageReaderSource, pdfReaderSource api.ImageReaderSource
	var imageReader *processing.ImageReaderSetup
	var pdfReader *processing.ImageReaderSetup
	var scannedPDF *processing.PDFTextRunner
	if pdfReaderName != "" {
		pdfReader = &processing.ImageReaderSetup{Service: processingService, Profile: pdfReaderName}
		scannedPDF = &processing.PDFTextRunner{Service: processingService, Profile: pdfReaderName}
		profile := cfg.RenditionProfiles[cfg.ProcessingProfiles[pdfReaderName].Rendition]
		endpoint, _ := url.Parse(profile.Runtime.Endpoint)
		if endpoint != nil {
			pdfReaderSource.Provider = endpoint.Host
		}
		pdfReaderSource.Model = profile.Model
	}
	if managedReader != "" {
		imageReader = &processing.ImageReaderSetup{Service: processingService, Profile: managedReader}
		imageReaderSource.Manager, imageReaderSource.Provider, imageReaderSource.Model = cfg.ImageReader.Manager, cfg.ImageReader.Provider, cfg.ImageReader.Model
		if runtimeRegistry.ScanReader == "" {
			pdfReaderSource = imageReaderSource
		}
	}
	facesEnabled, err := faces.IsEnabled(sigCtx)
	if err != nil {
		return nil, fmt.Errorf("checking face suggestions consent: %w", err)
	}
	faceHeads, err := s.HasFaceVectorHeads(sigCtx)
	if err != nil {
		return nil, fmt.Errorf("checking face vector heads: %w", err)
	}

	type configuredWatch struct {
		name    string
		watcher *ingest.Watcher
	}
	configuredWatches := make([]configuredWatch, 0, len(cfg.Watches))
	for _, watchConfig := range cfg.Watches {
		watcher, err := ingest.NewWatcher(
			&ingest.Ingester{Store: s, Blobs: blobs}, layout.Root, watchConfig,
			operationGate.MutateContext, logger,
		)
		if err != nil {
			return nil, fmt.Errorf("configuring watch %q: %w", watchConfig.Name, err)
		}
		watcher.QueueImport = watchImportQueue(watchConfig, processingService.RenditionConsentState, logger)
		watcher.AfterImport = watchImportAdmission(watchConfig, processingService.AdmitImportedRendition)
		configuredWatches = append(configuredWatches, configuredWatch{name: watchConfig.Name, watcher: watcher})
	}
	textWorker, err := processing.NewTextExtractWorker(s, blobs, operationGate.MutateContext)
	if err != nil {
		return nil, fmt.Errorf("configuring text extraction: %w", err)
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
				return nil, 0, corestore.ErrMailboxConflict
			}
			reader, err := packageMailbox.ReaderAt(ctx, container)
			return reader, container.Size, err
		},
	})
	if err != nil {
		return nil, fmt.Errorf("configuring package import worker: %w", err)
	}

	backupScheduleWake := make(chan struct{}, 1)
	liveSettings := api.NewLiveSettings(cfg)
	hostedVaults := hostedvault.New(hostedvault.Options{Providers: LoadProviders, Logger: logger})
	// Ends every hosted vault open after the last request has finished.
	addCleanup(func(ctx context.Context) {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), daemonconn.HostedReleaseTimeout)
		defer cancel()
		if err := hostedVaults.Close(releaseCtx); err != nil {
			logger.Warn("hosted vault opens were not all ended", "error", err)
		}
	})
	restartForSettings := settingsRestartLauncher(layout.Root, kitdaemon.StartDetached)
	srv := api.NewServer(api.Deps{
		Hosted: hostedVaults, EnforceLocalWebListener: true,
		Store: s, Blobs: blobs, VaultRoot: layout.Root, Cfg: cfg, Logger: logger,
		Settings:           liveSettings,
		RestartForSettings: restartForSettings,
		FaceDownloadBytes:  localmodels.FaceDownloadBytes,
		TextDownloadBytes:  localmodels.TextDownloadBytes,
		EmailPDFStatus:     emailPDF.status,
		StartedAt:          p.startedAt,
		ShutdownToken:      p.shutdownToken,
		Stopping:           p.stopping,
		Shutdown:           p.stop,
		Tracker:            tracker,
		BackupScheduleWake: backupScheduleWake,
		Jobs:               jobSupervisor, Gate: operationGate, WebURL: p.webURL, BlobRegistry: blobRegistry,
		WebLoginEnabled: p.webLoginEnabled, APIAddress: p.apiAddr,
		Processing: processingService, LocalText: localText, PDFText: pdfText, ScannedPDF: scannedPDF, Faces: faces,
		ImageReader: imageReader, PDFReader: pdfReader, ImageReaderSource: imageReaderSource, PDFReaderSource: pdfReaderSource,
		LocalTextStatus: func(ctx context.Context) (api.LocalTextStatus, error) {
			status, err := localmodels.TextStatus(ctx, processingProfiles, processingService, localText, layout.Root, startupChoice, restartPending.Load(), configured, inherited, localmodels.InheritedPhase(phase.Load()))
			status.PhotoSetup = photoModels.Status()
			return status, err
		}, EnsureEmail: processing.EnsureEmailTarget,
		PublishEmailDocuments: processing.PublishEmailDocuments,
		PageRuntimeProvider:   pageRuntime.Wait,
		Exports:               exportWorker,
		TelemetryCapture:      telemetry.CaptureHandler(p.telemetryReporter, layout.Root),
		RepackPage:            daemonRepackPage,
	})
	addCleanup(func(context.Context) { srv.Close() })

	embeddingRuntimeRegistry := processingService.EmbeddingRuntimes()
	vault := &daemonVault{
		srv: srv,
		pendingIdle: func(ctx context.Context) (bool, error) {
			if pending, err := pendingMailboxJobs(ctx, jobSupervisor, s); pending || err != nil {
				return pending, err
			}
			if processingService.PendingEmbeddingRetries() {
				return true, nil
			}
			for _, lane := range lanes {
				pending, err := lane.Pending(ctx)
				if pending || err != nil {
					return pending, err
				}
			}
			if pending, err := webText.Pending(ctx); pending || err != nil {
				return pending, err
			}
			pending, err := pdfText.Pending(ctx)
			if pending || err != nil {
				return pending, err
			}
			if scannedPDF != nil {
				if pending, err := scannedPDF.Pending(ctx); pending || err != nil {
					return pending, err
				}
			}
			return s.EmbeddingProviderRetryPending(ctx, embeddingRuntimeRegistry.Fingerprints())
		},
		startMaintenance: func() error {
			return startStoreMaintenanceJobs(jobSupervisor, s, operationGate, logger)
		},
		close: runCleanups,
	}

	// Transfer cleanup ownership before Phase 2 starts supervised workers so
	// Serve's defer drains jobSupervisor.Shutdown before closing storage.
	if p.registerVault != nil {
		p.registerVault(vault)
		cleanupOwnedByCaller = true
	}

	// Phase 2: start supervised background jobs. Store maintenance jobs are
	// launched by Serve after synchronous initialization and runtime
	// record publication so heavy DDL/migrations cannot contend for the SQLite
	// writer connection ahead of readiness.
	if err := startCheckoutStoreWaits(jobSupervisor, blobRegistry, storeSpecs, cfg, s, logger); err != nil {
		return nil, err
	}
	if err := startExportWorker(jobSupervisor, exportWorker); err != nil {
		return nil, err
	}
	if err := startPageRuntimeWorker(pageRuntime, cfg, jobSupervisor, s, blobs, operationGate, logger); err != nil {
		return nil, err
	}
	if err := startMailboxJobs(sigCtx, jobSupervisor, s, blobs, layout.BlobTmpDir(), operationGate, logger); err != nil {
		return nil, err
	}
	if err := jobSupervisor.StartWorker("text:web-page", func(ctx context.Context) error { return webText.Backfill(ctx, logger) }); err != nil {
		return nil, err
	}
	if err := jobSupervisor.StartWorker("text:pdf", func(ctx context.Context) error { return pdfText.Backfill(ctx, logger) }); err != nil {
		return nil, err
	}
	if scannedPDF != nil {
		if err := jobSupervisor.StartWorker("text:scanned-pdf", func(ctx context.Context) error { return scannedPDF.Backfill(ctx, logger) }); err != nil {
			return nil, err
		}
	}
	if err := startEmailPDFRuntime(
		emailPDF, cfg, jobSupervisor, s, blobs, layout.BlobTmpDir(), layout.EmailPDFSpoolDir(),
		runtimeRegistry, operationGate, logger,
	); err != nil {
		return nil, err
	}
	if err := startProcessingJobs(
		jobSupervisor, s, blobs, layout.BlobTmpDir(), runtimeRegistry, operationGate, logger,
	); err != nil {
		return nil, err
	}
	if runtimeRegistry.ScanReader != "" {
		// Leave a worker for photos while a long scan runs. Email PDF owns index 1.
		if err := startRenditionWorker(jobSupervisor, s, blobs, runtimeRegistry, nonScanWorker, operationGate, logger); err != nil {
			return nil, err
		}
	}
	mediaContinuations := &processing.Backfill[processingstore.MediaPublicationReceipt]{
		Name: "media-continuations", Page: 50, IdleDelay: time.Second,
		WriteRevision: s.WriteRevision,
		List:          processingService.MediaProcessingTargets,
		Key:           func(receipt processingstore.MediaPublicationReceipt) string { return receipt.OperationID },
		Process:       processingService.ContinueMediaProcessing,
		Logger:        logger,
	}
	if err := jobSupervisor.StartWorker("process:media-continuations", mediaContinuations.Run); err != nil {
		return nil, fmt.Errorf("starting media processing continuations: %w", err)
	}
	if len(mediaOriginProbes) > 0 {
		if err := jobSupervisor.Start("probe:media-origins", processingService.ProbeMediaOrigins); err != nil {
			return nil, fmt.Errorf("starting media origin probes: %w", err)
		}
	}
	if processingService.HasPhotoDescriptionProfiles() {
		if err := jobSupervisor.StartWorker("process:photo-descriptions", func(ctx context.Context) error {
			return processingService.PhotoDescriptionBackfill(ctx, logger, 1)
		}); err != nil {
			return nil, fmt.Errorf("starting photo descriptions: %w", err)
		}
	}
	if facesEnabled || faceHeads {
		if err := faces.OnEnabled(); err != nil {
			return nil, err
		}
	}
	if processingService.HasPhotoFaceDetectionProfiles() {
		if err := jobSupervisor.StartWorker("process:photo-face-detection", func(ctx context.Context) error {
			return processingService.PhotoFaceDetectionBackfill(ctx, logger, 1)
		}); err != nil {
			return nil, fmt.Errorf("starting photo face detection: %w", err)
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
			photoEmbeddingWorker.Store(worker)
			return worker, nil
		}); err != nil {
		return nil, err
	}
	if err := startVectorIndexWorker(jobSupervisor, func() (embeddingJobRunner, error) {
		worker, workerErr := processing.NewIndexWorker(processing.IndexWorkerConfig{
			Mutate:    operationGate.MutateContext,
			Retryable: vectorIndexRetryPolicy(),
			Transient: vectorIndexTransientError(s.SQLiteDriver().IsBusy),
			ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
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
		return nil, err
	}
	placementRunner := blob.PlacementRunner{
		Metadata: s, Blobs: blobs, Commit: operationGate.PhysicalMutate,
	}
	if err := placementRunner.Resume(sigCtx, jobSupervisor); err != nil {
		return nil, fmt.Errorf("resuming durable storage operations: %w", err)
	}
	for _, watch := range configuredWatches {
		if err := jobSupervisor.StartWorker("watch:"+watch.name, watch.watcher.Run); err != nil {
			return nil, fmt.Errorf("starting watch %q: %w", watch.name, err)
		}
	}
	if err := jobSupervisor.StartWorker("extract:plain-text", textWorker.Run); err != nil {
		return nil, fmt.Errorf("starting text extraction: %w", err)
	}
	if err := jobSupervisor.StartWorker("import:packages", packageWorker.Run); err != nil {
		return nil, fmt.Errorf("starting package import worker: %w", err)
	}
	if cfg.Storage.PackInterval.Std() > 0 {
		packRun := api.ScheduledPackRunner(operationGate, s, blobs, cfg.Storage.PackMaxBytes, logger)
		if err := jobSupervisor.StartWorker("storage:pack", func(ctx context.Context) error {
			return maintenance.RunPackSchedule(
				ctx, cfg.Storage.PackInterval.Std(), packRun, logger)
		}); err != nil {
			return nil, fmt.Errorf("starting automatic packing: %w", err)
		}
	}
	if err := api.StartBackupSchedule(p.rootCtx, api.Deps{Store: s, Blobs: blobs, VaultRoot: layout.Root, Cfg: cfg, Settings: liveSettings, Gate: operationGate, Logger: logger, Jobs: jobSupervisor, Tracker: tracker, BackupScheduleWake: backupScheduleWake}); err != nil {
		return nil, fmt.Errorf("starting scheduled backups: %w", err)
	}
	photoImports := api.NewPhotoImportRunner(api.Deps{Store: s, Blobs: blobs, Gate: operationGate, Tracker: tracker})
	if err := photoImports.Resume(sigCtx, jobSupervisor); err != nil {
		return nil, err
	}
	photoCheckouts := api.NewPhotoCheckoutService(api.Deps{Store: s, Blobs: blobs, VaultRoot: layout.Root, Cfg: cfg, Gate: operationGate, Tracker: tracker})
	if err := photoCheckouts.Resume(sigCtx, jobSupervisor); err != nil {
		return nil, err
	}
	if p.telemetryReporter.Enabled() {
		if err := jobSupervisor.Start(telemetry.HeartbeatJobName, func(ctx context.Context) error {
			jobs.ReportBusy(ctx, false)
			posthog.RunHeartbeat(ctx, p.telemetryReporter, logger)
			return nil
		}); err != nil {
			logger.Warn("telemetry heartbeat not started", "error", err)
		}
	}
	if startupChoice.Off && choice.Profile != "" {
		if err := jobSupervisor.StartWorker("embed:local-text", func(ctx context.Context) error {
			return localText.Backfill(ctx, logger)
		}); err != nil {
			return nil, err
		}
	} else if choice.Profile != "" {
		if choice.Profile == config.LocalTextProfile && choice.Targets == nil && !inheritedServer {
			for _, profile := range processingService.Profiles() {
				if profile.Name == config.LocalTextProfile {
					covered, _ := os.ReadFile(filepath.Join(layout.Root, "local-text.covered"))
					processingService.SetBuilding(string(covered) != profile.Fingerprint)
				}
			}
			localText.OnCovered = func(fingerprint string) error {
				return atomicfile.WriteFile(filepath.Join(layout.Root, "local-text.covered"), []byte(fingerprint))
			}
		}
		if !inherited {
			// A saved custom recipe must use its own existing consent.
			if err := jobSupervisor.StartWorker("model:local-text", localText.StartWhenConsented); err != nil {
				return nil, err
			}
		}
		if inherited && !saved {
			phase.Store(int32(localmodels.PhaseStarting))
		}
		if err := jobSupervisor.StartWorker("embed:local-text", func(ctx context.Context) error {
			return localmodels.RunText(ctx, localText, inherited, saved, !inheritedServer, &phase, logger)
		}); err != nil {
			return nil, err
		}
	}
	for _, lane := range lanes[1:] {
		if err := jobSupervisor.StartWorker("embed:local-text:"+lane.Selected, func(ctx context.Context) error {
			return lane.Backfill(ctx, logger)
		}); err != nil {
			return nil, err
		}
	}
	for _, name := range watchProfiles {
		coveredByLocalText := name == choice.Profile || slices.Contains(selectedProfiles, name)
		if setup := processingService.WatchEmbeddings(name, cfg.Watches, coveredByLocalText); setup != nil {
			if err := jobSupervisor.StartWorker("embed:watch:"+name, func(ctx context.Context) error { return setup.Backfill(ctx, logger) }); err != nil {
				return nil, err
			}
		}
	}

	return vault, nil
}

func configuredScanReader(cfg config.Config, logger *slog.Logger) string {
	for _, name := range slices.Sorted(maps.Keys(cfg.ProcessingProfiles)) {
		candidate := cfg.ProcessingProfiles[name]
		profile := cfg.RenditionProfiles[candidate.Rendition]
		if profile.DescriptorID != document.PDFPagesProviderID || profile.Runtime == nil || !vision.IsGLMOCR(profile.Model) {
			continue
		}
		if len(candidate.Embeddings) != 0 || candidate.Reranking != nil {
			logger.Warn("Scanned PDFs requires a reader without embeddings or reranking", "profile", name)
			continue
		}
		return name
	}
	return ""
}

const nonScanWorker = 2

func startRenditionWorker(
	supervisor *jobs.Supervisor, s *store.Store, blobs *blob.Store,
	runtimes *processing.RenditionRuntimeRegistry, index int, gate *api.OperationGate, logger *slog.Logger,
) error {
	name := "process:renditions"
	if index > 0 {
		name += ":" + strconv.Itoa(index)
	}
	var skipDescriptor string
	if index == nonScanWorker {
		skipDescriptor = runtimes.ScanReader
	}
	worker, err := processing.NewRenditionWorker(processing.RenditionWorkerConfig{
		SkipDescriptor: skipDescriptor,
		Catalog:        s, Blobs: blobs, Runtime: runtimes, Gate: gate,
		Owner: fmt.Sprintf("daemon-rendition-worker-%d", index), LeaseDuration: 5 * time.Minute,
		Wake: s.RenditionQueued(), IdleDelay: time.Second, Logger: logger, Clock: RenditionWorkerClock,
	})
	if err != nil {
		return fmt.Errorf("configuring rendition worker: %w", err)
	}
	if err := supervisor.StartWorker(name, worker.Run); err != nil {
		return fmt.Errorf("starting rendition worker: %w", err)
	}
	return nil
}

// watchProfileNames returns the effective routed profiles once, in stable order.
// turnOffOutdatedPDFText warns about PDF text profiles from an earlier version
// and removes the watch and media settings that need them, so the rest of the
// daemon can start. It reports whether such a profile also has embeddings.
func turnOffOutdatedPDFText(cfg config.Config, logger *slog.Logger) (config.Config, bool, error) {
	outdated, err := modelruntime.OutdatedPDFTextProfiles(cfg)
	if err != nil {
		return cfg, false, err
	}
	for _, name := range slices.Sorted(maps.Keys(outdated)) {
		logger.Warn("PDF text profile is off because this version reads PDFs differently; set its descriptor_fingerprint to the value here and restart",
			"rendition_profile", name, "descriptor_fingerprint", outdated[name])
	}
	embeddings := false
	off := make(map[string]bool)
	for name, profile := range cfg.ProcessingProfiles {
		if _, ok := outdated[profile.Rendition]; ok {
			off[name] = true
			embeddings = embeddings || len(profile.Embeddings) != 0
		}
	}
	cfg.Watches = slices.Clone(cfg.Watches)
	for i := range cfg.Watches {
		watch := &cfg.Watches[i]
		if off[watch.Profile] {
			watch.Profile = ""
		}
		watch.Profiles = maps.Clone(watch.Profiles)
		maps.DeleteFunc(watch.Profiles, func(_, name string) bool { return off[name] })
	}
	if off[cfg.SuppliedMediaEmbeddingProfile] {
		cfg.SuppliedMediaEmbeddingProfile = ""
	}
	return cfg, embeddings, nil
}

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
