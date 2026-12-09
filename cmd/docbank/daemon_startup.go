package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/lifecycle"
	"go.kenn.io/kit/telemetry/posthog"
	"go.uber.org/fx"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/components"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/hostedvault"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/pdfstamp"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/telemetry"
)

var (
	prepareReleasedSchemaUpgradeFunc = func(ctx context.Context, path string) error {
		return store.PrepareReleasedSchemaUpgrade(ctx, path, store.DefaultSQLiteDriver())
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

type daemonStartupStatus struct {
	mu     sync.RWMutex
	failed bool
	code   string
	detail string
}

func (s *daemonStartupStatus) Fail(code string, err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = true
	s.code = code
	s.detail = err.Error()
}

func (s *daemonStartupStatus) State() (bool, string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.failed, s.code, s.detail
}

// daemonVault is the opened vault as the daemon runs it: its API server, the
// background jobs it declares, and the durable work to resume.
type daemonVault struct {
	srv         *api.Server
	pendingIdle func(context.Context) (bool, error)
	jobs        []jobs.Job
	resume      vaultResume
}

// daemonVaultHost is the vault as the daemon serves it. A store with a
// current schema is opened while the daemon is built. A store that needs a
// released-schema upgrade is upgraded and opened by a job once the daemon is
// ready, and until then the startup server answers with the upgrade's state.
//
// The vault is its own fx application because it cannot be built before the
// upgrade has run. The host supplies it with what the daemon already holds,
// starts its jobs through the daemon's supervisor, and stops it after those
// jobs are joined.
type daemonVaultHost struct {
	api, web *swappableHandler
	supplied fx.Option
	logger   *slog.Logger
	jobs     *jobs.Supervisor
	// upgrade is the state the startup server reports. It is nil when the
	// vault was opened while the daemon was built.
	upgrade *daemonStartupStatus

	mu      sync.Mutex
	app     *lifecycle.App
	vault   *daemonVault
	startup *api.Server
}

type daemonVaultHostParams struct {
	fx.In

	Lifecycle  fx.Lifecycle
	Life       *components.Lifetime
	Upgrade    store.ReleasedSchemaUpgradeStatus
	Dir        daemonVaultDir
	Root       components.Root
	Spool      components.Spool
	Config     config.Config
	Logger     *slog.Logger
	Telemetry  *telemetry.Reporter
	Supervisor *jobs.Supervisor
	Tracker    *api.ActivityTracker
	Serving    daemonServing
}

func provideDaemonVaultHost(p daemonVaultHostParams) (*daemonVaultHost, error) {
	host := &daemonVaultHost{
		api: &swappableHandler{}, web: &swappableHandler{}, logger: p.Logger, jobs: p.Supervisor,
		supplied: daemonVaultSupply(p),
	}
	// A detached daemon has no terminal left, so the log records a vault that
	// did not release.
	p.Lifecycle.Append(fx.StopHook(func(ctx context.Context) error {
		err := host.release(ctx)
		if err != nil {
			p.Logger.Error("docbank daemon did not stop cleanly", "error", err)
		}
		return err
	}))
	if !p.Upgrade.Needed {
		if err := host.open(p.Life); err != nil {
			return nil, err
		}
		host.publish()
		return host, nil
	}
	host.upgrade = &daemonStartupStatus{}
	host.startup = api.NewStartupServer(api.StartupDeps{
		Cfg:             p.Config,
		Logger:          p.Logger,
		StartedAt:       p.Serving.startedAt,
		ShutdownToken:   p.Serving.shutdownToken,
		Shutdown:        p.Serving.stop,
		Tracker:         p.Tracker,
		Jobs:            p.Supervisor,
		WebURL:          p.Serving.webURL,
		WebLoginEnabled: p.Serving.webLoginEnabled,
		APIAddress:      p.Serving.apiAddress,
		Status:          host.upgrade.State,
	})
	host.api.Store(host.startup.Handler())
	host.web.Store(host.startup.Handler())
	return host, nil
}

// daemonVaultSupply is what the vault is built from beside its Lifetime: the
// parts of the daemon that exist before the vault and outlive it.
func daemonVaultSupply(p daemonVaultHostParams) fx.Option {
	return fx.Supply(
		p.Dir, p.Root, p.Spool, daemonLoadedConfig{p.Config}, p.Logger, p.Telemetry,
		p.Supervisor, p.Tracker, p.Serving,
	)
}

// open builds the vault. life bounds the build and is what the vault's
// components run under.
func (h *daemonVaultHost) open(life *components.Lifetime) error {
	var vault *daemonVault
	app, err := lifecycle.New(life.Build, h.logger,
		fx.StopTimeout(daemonconn.ShutdownTimeout),
		fx.Supply(life), h.supplied,
		daemonVaultComponents,
		fx.Populate(&vault),
	)
	if err != nil {
		return err //nolint:wrapcheck // the failed constructor's own error, which names what failed
	}
	h.mu.Lock()
	h.app, h.vault = app, vault
	h.mu.Unlock()
	return nil
}

// publish routes requests to the opened vault.
func (h *daemonVaultHost) publish() {
	h.api.Store(h.vault.srv.Handler())
	h.web.Store(h.vault.srv.LocalWebHandler())
}

// startJobs resumes the opened vault's durable work and then starts its
// declared jobs. Resuming writes to the catalog, so it finishes first: store
// maintenance is a declared job that can hold the SQLite writer for as long as
// an index build takes. A failure leaves the jobs that did start to the
// daemon's shutdown, which joins them before it releases the vault.
func (h *daemonVaultHost) startJobs(ctx context.Context) error {
	if err := h.vault.resume(ctx, h.jobs); err != nil {
		return err
	}
	return h.jobs.StartJobs(h.vault.jobs)
}

// startJobsAtReady starts the jobs of a vault that was opened while the
// daemon was built. A vault that waits for a schema upgrade starts its jobs
// when the upgrade job has opened it.
func (h *daemonVaultHost) startJobsAtReady(ctx context.Context) error {
	if h.upgrade != nil {
		return nil
	}
	return h.startJobs(ctx)
}

func (h *daemonVaultHost) opened() *daemonVault {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.vault
}

func (h *daemonVaultHost) pendingIdle(ctx context.Context) (bool, error) {
	vault := h.opened()
	if vault == nil {
		return false, nil
	}
	return vault.pendingIdle(ctx)
}

// stopStreams ends the API's open-ended response streams.
func (h *daemonVaultHost) stopStreams() {
	if vault := h.opened(); vault != nil {
		vault.srv.StopStreams()
	}
}

// shutdownAPI ends what the API holds open beside its HTTP requests: browser
// sessions, upload connections, and processing operations.
func (h *daemonVaultHost) shutdownAPI(ctx context.Context) error {
	var err error
	if vault := h.opened(); vault != nil {
		err = vault.srv.Shutdown(ctx)
	}
	if h.startup != nil {
		err = errors.Join(err, h.startup.Shutdown(ctx))
	}
	return err
}

// release stops the vault. The daemon has joined its jobs by now, the upgrade
// job among them, so the vault is either open or was never opened.
func (h *daemonVaultHost) release(ctx context.Context) error {
	h.mu.Lock()
	app := h.app
	h.mu.Unlock()
	var err error
	if app != nil {
		err = app.Stop(ctx)
	}
	if h.startup != nil {
		err = errors.Join(err, h.startup.Shutdown(ctx))
	}
	return err
}

// newSchemaUpgradeJobs declares the job that upgrades a released schema and
// then opens the vault. It is empty when the store needs no upgrade.
func newSchemaUpgradeJobs(
	status store.ReleasedSchemaUpgradeStatus, host *daemonVaultHost, dir daemonVaultDir,
	failures *daemonStartupFailures, serving daemonServing, logger *slog.Logger,
) []jobs.Job {
	if !status.Needed {
		return nil
	}
	fail := func(ctx context.Context, code string, err error) error {
		if ctx.Err() == nil {
			host.upgrade.Fail(code, err)
			failures.record(err)
			serving.stop()
		}
		return err
	}
	return []jobs.Job{jobs.Worker("maintenance:schema-upgrade", func(ctx context.Context) error {
		logger.Info("starting background released-schema database upgrade",
			"source_version", status.SourceVersion,
			"source_release", status.SourceRelease,
			"interrupted_recovery", status.Interrupted,
		)
		if err := prepareReleasedSchemaUpgradeFunc(ctx, dir.DBPath()); err != nil {
			return fail(ctx, "vault_upgrade_failed", err)
		}
		// The vault is built by this job and runs under its context, which
		// the supervisor ends when the daemon stops.
		life := &components.Lifetime{Build: ctx, Run: ctx, Cancel: func() {}}
		if err := host.open(life); err != nil {
			return fail(ctx, "vault_startup_failed", err)
		}
		if err := host.startJobs(ctx); err != nil && !errors.Is(err, jobs.ErrClosed) {
			return fail(ctx, "vault_startup_failed", err)
		}
		host.publish()
		logger.Info("background released-schema database upgrade completed")
		return nil
	})}
}

// daemonLoadedConfig is the configuration as loaded. The vault's own
// config.Config is this one with the saved local text selection projected
// onto its processing profiles.
type daemonLoadedConfig struct {
	config.Config
}

var daemonVaultComponents = fx.Module("vault",
	fx.Provide(
		provideVaultCatalogOpener,
		components.OpenCatalog,
		provideVaultBlobConfig,
		components.OpenBlobs,
		api.NewOperationGate,
		provideVaultHost,
		components.RecoverSpool,
		provideVaultExports,
		provideVaultPageRuntime,
		provideVaultEmailPDF,
		provideVaultProfiles,
		processing.NewRenditionRuntimeRegistry,
		provideVaultMediaOrigins,
		provideVaultProcessing,
		provideVaultLocalText,
		provideVaultPDFText,
		provideVaultFaces,
		provideVaultSettings,
		provideVaultHostedVaults,
		provideVaultServer,
		provideVaultResume,
		provideDaemonVault,
	),
	// The jobs the embedded vault runs too.
	components.ProcessingJobs,
	fx.Provide(
		components.Job(newExportJob),
		components.JobList(newPageRuntimeJobs),
		components.JobList(newEmailPDFJobs),
		components.Job(newPDFTextJob),
		components.JobList(newLocalTextJobs),
		components.JobList(newWatchEmbeddingJobs),
		components.JobList(newPhotoProcessingJobs),
		components.JobList(newMediaOriginJobs),
		components.JobList(newDerivationJobs),
		components.JobList(newStoreMaintenanceJobs),
		components.JobList(newCheckoutStoreWaitJobs),
		components.JobList(newWatchJobs),
		components.JobList(newPackJobs),
		components.JobList(newTelemetryJobs),
	),
	// The supervised PDF worker is process-wide state that the API server
	// uses. Configuring it first registers its reset before the server's
	// stop hook, so the reset runs after the server has stopped.
	fx.Invoke(configurePDFWorker),
)

func configurePDFWorker(lc fx.Lifecycle) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolving supervised PDF worker: %w", err)
	}
	pdfstamp.ConfigureWorker(executable)
	lc.Append(fx.StopHook(func() { pdfstamp.ConfigureWorker("") }))
	return nil
}

// provideVaultCatalogOpener opens the store without the maintenance that can
// wait: the daemon runs index builds and data migrations as jobs once it is
// ready, and the released-schema upgrade has its own job.
func provideVaultCatalogOpener(dir daemonVaultDir) components.CatalogOpener {
	return func(ctx context.Context) (*store.Store, error) {
		return store.OpenWithOptions(ctx, dir.DBPath(), store.OpenOptions{
			DeferBackgroundMaintenance: true,
			SkipReleasedSchemaUpgrade:  true,
		})
	}
}

// provideVaultBlobConfig validates the configured watches and checkouts
// against the catalog's stores before blob storage attaches them.
func provideVaultBlobConfig(dir daemonVaultDir, cfg daemonLoadedConfig, catalog *store.Store) components.BlobConfig {
	return components.BlobConfig{
		Dir: dir.BlobsDir(), Options: blob.ManagedOptions(), Bindings: cfg.StoreBindings,
		Specs: func(ctx context.Context, stores []store.BlobStore) ([]blob.StoreSpec, error) {
			if err := validateConfiguredWatchStores(ctx, cfg.Config, stores); err != nil {
				return nil, err
			}
			watchNames := make([]string, 0, len(cfg.Watches))
			for _, watch := range cfg.Watches {
				watchNames = append(watchNames, watch.Name)
			}
			if err := catalog.DeleteWatchSourceAbsencesExcept(ctx, watchNames); err != nil {
				return nil, err
			}
			return validateConfiguredCheckoutStartup(ctx, cfg.Config, stores, func(ctx context.Context, binding config.StoreBindingConfig) error {
				return validateCheckoutBinding(ctx, catalog, binding)
			})
		},
	}
}

// provideVaultHost is what the shared components need to know about the
// daemon: it logs what its jobs report, admits their mutations through the
// operation gate, and starts with a staging file it could not remove.
func provideVaultHost(gate *api.OperationGate, logger *slog.Logger) components.Host {
	return components.Host{
		Logger: logger, Gate: gate, IdleDelay: time.Second, Clock: renditionWorkerClock,
		Owners: components.Owners{
			Renditions:     daemonRenditionOwner(0),
			Embeddings:     "daemon-embedding-worker",
			PackageImports: "daemon-package-import-worker",
			VectorIndexes:  "daemon-vector-index-worker",
		},
		RetainedStaging: func(retained error) {
			logger.Warn("blob staging file retained; cleanup will retry on the next start",
				"error", strings.ReplaceAll(retained.Error(), "\n", "; "))
		},
	}
}

func daemonRenditionOwner(index int) string {
	return fmt.Sprintf("daemon-rendition-worker-%d", index)
}

// provideVaultExports also cancels the exports that browser sessions of the
// preceding process left queued or running, because those sessions can no
// longer authorize them. It does so here, before the API takes a request: the
// catalog cannot tell such an export from one a new session has just queued.
//
// An export record that cannot be canceled does not keep the vault closed: the
// daemon still serves documents. The export worker stops on a record it cannot
// read, so exports may not run until that record is gone.
func provideVaultExports(life *components.Lifetime, catalog *store.Store, blobs *blob.Store, dir daemonVaultDir, gate *api.OperationGate, logger *slog.Logger) (*processing.ExportWorker, error) {
	if err := catalog.RevokeAbandonedExportSessions(life.Build); err != nil {
		if life.Build.Err() != nil {
			return nil, fmt.Errorf("canceling the exports of ended browser sessions: %w", err)
		}
		logger.Warn("could not cancel the exports of ended browser sessions; new exports may not run", "error", err)
	}
	return processing.NewExportWorker(catalog, blobs, dir.Root, gate)
}

func newExportJob(worker *processing.ExportWorker) jobs.Job {
	return jobs.Worker("exports:write", worker.Run)
}

// vaultProfiles are the processing profiles the daemon can execute, with the
// saved local text selection applied.
type vaultProfiles struct {
	// all maps every executable profile, the built-in ones included.
	all map[string]processing.ProfileConfig
	// choice is the saved local text selection that is in effect.
	choice config.LocalTextConfig
	// inherited reports that the selection follows the shared search by
	// meaning choice, and inheritedServer that the choice names a server.
	inherited, inheritedServer bool
	// lanes are the profiles that follow an embedding server selection.
	lanes []string
	// candidate builds the profiles a local text selection would run with,
	// and serverCandidate the ones an embedding server selection would.
	candidate       func(mode, name string) (map[string]processing.ProfileConfig, config.Config, error)
	serverCandidate func(processing.LocalTextTarget, string) (map[string]processing.ProfileConfig, config.Config, []processing.LocalTextRetained, error)
	// base is the configuration the candidates start from.
	base config.Config
}

// provideVaultProfiles builds the executable processing profiles. It returns
// the vault's configuration: the loaded one with the saved local text
// selection projected onto its profiles.
func provideVaultProfiles(
	dir daemonVaultDir, loaded daemonLoadedConfig, catalog *store.Store, blobs *blob.Store, logger *slog.Logger,
) (vaultProfiles, config.Config, error) {
	cfg := loaded.Config
	embeddingRuntimes, err := configureEmbeddingRuntimeBundle(cfg)
	if err != nil {
		return vaultProfiles{}, cfg, fmt.Errorf("configuring embedding runtimes: %w", err)
	}
	processingProfiles, err := executableProcessingProfiles(cfg, embeddingRuntimes)
	if err != nil {
		return vaultProfiles{}, cfg, fmt.Errorf("configuring executable processing profiles: %w", err)
	}

	choice, err := readLocalText(dir.Root)
	if err != nil {
		if choice.Targets != nil {
			return vaultProfiles{}, cfg, fmt.Errorf("read embedding server selection: %w", err)
		}
		logger.Warn("read local text selection; indexing remains inactive", "error", err)
		choice = config.LocalTextConfig{}
	}
	inherited, inheritedServer := false, false
	if err == nil && choice.Profile == "" && choice.Targets == nil {
		choice, err = inheritedLocalText(processingProfiles)
		if err != nil {
			logger.Warn("read shared search by meaning choice; indexing remains inactive", "error", err)
		}
		inherited, inheritedServer = choice.Profile != "" || choice.Targets != nil, choice.Targets != nil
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
	// choice is read when a candidate is built: while the saved selection is
	// restored below, and afterwards with the selection that took effect.
	serverCandidateProfiles := func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []processing.LocalTextRetained, error) {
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
		if inheritedServer {
			// The shared server runs in the inherited lane, and saves start from no file.
			choice = config.LocalTextConfig{}
			if len(selectedProfiles) != 0 {
				choice.Profile, selectedProfiles = config.LocalTextProfile, nil
			}
		}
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
				return vaultProfiles{}, cfg, fmt.Errorf("watch %q profile %q has no executable runtime", watch.Name, name)
			}
		}
	}
	pdfName, pdfProfile, err := processing.NewPDFTextProfile()
	if err != nil {
		return vaultProfiles{}, cfg, fmt.Errorf("configuring PDF text profile: %w", err)
	}
	if _, exists := processingProfiles[pdfName]; exists {
		return vaultProfiles{}, cfg, fmt.Errorf("configured processing profile %q conflicts with the built-in PDF text profile", pdfName)
	}
	pdfProfile.RenditionProvider = &pdfTextPasswordsProvider{RenditionProvider: pdfProfile.RenditionProvider, passwordFile: cfg.Media.PDFPasswordsFile}
	processingProfiles[pdfName] = pdfProfile
	suppliedName, suppliedProfile, err := processing.NewSuppliedMediaProfile(catalog, blobs, "daemon:operator")
	if err != nil {
		return vaultProfiles{}, cfg, fmt.Errorf("configuring supplied media profile: %w", err)
	}
	suppliedProfile, err = processing.ComposeSuppliedMediaEmbeddings(suppliedProfile, processingProfiles, cfg.SuppliedMediaEmbeddingProfile)
	if err != nil {
		return vaultProfiles{}, cfg, fmt.Errorf("configuring supplied media embeddings: %w", err)
	}
	if _, exists := processingProfiles[suppliedName]; exists {
		return vaultProfiles{}, cfg, fmt.Errorf("configured processing profile %q conflicts with the built-in media profile", suppliedName)
	}
	processingProfiles[suppliedName] = suppliedProfile
	faceProfile, err := localFaceProfile()
	if err != nil {
		return vaultProfiles{}, cfg, fmt.Errorf("configure local faces: %w", err)
	}
	processingProfiles[config.LocalFacesProfile] = faceProfile
	captionName, captionProfile, err := processing.NewSuppliedCaptionProfile(catalog, blobs, "daemon:operator")
	if err != nil {
		return vaultProfiles{}, cfg, fmt.Errorf("configuring supplied caption profile: %w", err)
	}
	if _, exists := processingProfiles[captionName]; exists {
		return vaultProfiles{}, cfg, fmt.Errorf("configured processing profile %q conflicts with the built-in media profile", captionName)
	}
	processingProfiles[captionName] = captionProfile
	return vaultProfiles{
		all: processingProfiles, choice: choice, inherited: inherited, inheritedServer: inheritedServer,
		lanes: selectedProfiles, candidate: candidateProfiles, serverCandidate: serverCandidateProfiles, base: baseConfig,
	}, cfg, nil
}

// vaultMediaOrigins are the configured media origins and the probes that
// check them.
type vaultMediaOrigins struct {
	origins map[string]processing.MediaOriginPolicy
	probes  map[string]processing.MediaOriginProbe
}

func provideVaultMediaOrigins(cfg config.Config) (vaultMediaOrigins, error) {
	origins, probes, err := configureMediaOrigins(cfg)
	if err != nil {
		return vaultMediaOrigins{}, fmt.Errorf("configuring media origins: %w", err)
	}
	return vaultMediaOrigins{origins: origins, probes: probes}, nil
}

type vaultProcessingParams struct {
	fx.In

	Life     *components.Lifetime
	Config   config.Config
	Profiles vaultProfiles
	Catalog  *store.Store
	Blobs    *blob.Store
	Gate     *api.OperationGate
	Runtimes *processing.RenditionRuntimeRegistry
	Origins  vaultMediaOrigins
	Spool    components.RecoveredSpool
}

func provideVaultProcessing(p vaultProcessingParams) (*processing.Service, error) {
	mediaTokenKey, err := randomKey32()
	if err != nil {
		return nil, fmt.Errorf("generating daemon media token key: %w", err)
	}
	service, err := processing.NewService(p.Life.Build, processing.ServiceConfig{
		Catalog: p.Catalog, Blobs: p.Blobs, Gate: p.Gate, Profiles: p.Profiles.all,
		WatchProfiles:     watchProfileNames(p.Config.Watches),
		RenditionRuntimes: p.Runtimes,
		Principal:         "daemon:operator", Scope: "document-processing", SpoolDirectory: p.Spool.Directory,
		Lifecycle:     p.Life.Run,
		MediaMaxBytes: p.Config.Media.MaxSourceBytes,
		MediaOrigins:  p.Origins.origins, MediaOriginProbes: p.Origins.probes, MediaTokenKey: mediaTokenKey,
	})
	if err != nil {
		return nil, fmt.Errorf("configuring processing service: %w", err)
	}
	return service, nil
}

func newMediaOriginJobs(origins vaultMediaOrigins, service *processing.Service) []jobs.Job {
	if len(origins.probes) == 0 {
		return nil
	}
	return []jobs.Job{{Name: "probe:media-origins", Run: service.ProbeMediaOrigins}}
}

// vaultLocalText is local text indexing as this daemon runs it: the setup the
// saved selection drives and one lane for each embedding server selection.
type vaultLocalText struct {
	setup *processing.LocalTextSetup
	lanes []*processing.LocalTextSetup
	// restartPending is set once a saved selection needs a daemon restart,
	// and inheritedReady once the inherited lane's server is running.
	restartPending, inheritedReady *atomic.Bool
}

type vaultLocalTextParams struct {
	fx.In

	Life     *components.Lifetime
	Dir      daemonVaultDir
	Config   config.Config
	Profiles vaultProfiles
	Service  *processing.Service
	Catalog  *store.Store
	Blobs    *blob.Store
	Gate     *api.OperationGate
	Tracker  *api.ActivityTracker
	Spool    components.RecoveredSpool
	Logger   *slog.Logger
}

func provideVaultLocalText(p vaultLocalTextParams) vaultLocalText {
	profiles := p.Profiles
	local := vaultLocalText{restartPending: new(atomic.Bool), inheritedReady: new(atomic.Bool)}
	candidateService := func(candidate map[string]processing.ProfileConfig) (*processing.Service, error) {
		return processing.NewService(p.Life.Build, processing.ServiceConfig{
			Catalog: p.Catalog, Blobs: p.Blobs, Gate: p.Gate, Profiles: candidate,
			EmbeddingHoldsFrom: p.Service,
			MediaMaxBytes:      p.Config.Media.MaxSourceBytes,
			Principal:          "daemon:operator", Scope: "document-processing", SpoolDirectory: p.Spool.Directory, Lifecycle: p.Life.Run,
		})
	}
	local.setup = &processing.LocalTextSetup{Service: p.Service, Selected: profiles.choice.Profile,
		ActivityBegin: p.Tracker.Begin, ActivityEnd: p.Tracker.End,
		Startup: localTextStartup,
		Save:    localTextSave(p.Dir.Root, local.restartPending, saveLocalText, p.Logger),
		CheckLocal: func() error {
			current, err := readLocalText(p.Dir.Root)
			if err != nil {
				return err
			}
			if current.Targets != nil {
				return processing.ErrRemoteEmbeddingSelected
			}
			return nil
		},
	}
	local.setup.Candidate = func(mode, name string) (*processing.Service, error) {
		candidate, _, err := profiles.candidate(mode, name)
		if err != nil {
			return nil, err
		}
		return candidateService(candidate)
	}
	local.setup.SaveTarget = localTextSaveTarget(p.Dir.Root, local.restartPending, saveLocalText, func(target processing.LocalTextTarget, name string) (config.Config, []processing.LocalTextRetained, error) {
		return localTextServerCandidateWithRetainedMedia(profiles.base, profiles.choice, target, name)
	})
	local.setup.RestartPending = local.restartPending.Load
	local.setup.CandidateTarget = func(target processing.LocalTextTarget, name string) (*processing.Service, []processing.LocalTextRetained, error) {
		candidate, _, retained, err := profiles.serverCandidate(target, name)
		if err != nil {
			return nil, retained, err
		}
		service, err := candidateService(candidate)
		return service, retained, err
	}
	local.lanes = []*processing.LocalTextSetup{local.setup}
	for _, name := range profiles.lanes {
		local.lanes = append(local.lanes, &processing.LocalTextSetup{Service: p.Service, Selected: name, ActivityBegin: p.Tracker.Begin, ActivityEnd: p.Tracker.End})
	}
	return local
}

func newLocalTextJobs(local vaultLocalText, profiles vaultProfiles, logger *slog.Logger) []jobs.Job {
	var declared []jobs.Job
	if profiles.choice.Profile != "" {
		declared = append(declared, jobs.Worker("embed:local-text", func(ctx context.Context) error {
			return runLocalText(ctx, local.setup, profiles.inherited, !profiles.inheritedServer, local.inheritedReady, logger)
		}))
	}
	for _, lane := range local.lanes[1:] {
		declared = append(declared, jobs.Worker("embed:local-text:"+lane.Selected, func(ctx context.Context) error {
			return lane.Backfill(ctx, logger)
		}))
	}
	return declared
}

// newWatchEmbeddingJobs declares the embedding of text that the watches
// import, for each watch profile the local text lanes do not already embed.
func newWatchEmbeddingJobs(cfg config.Config, profiles vaultProfiles, service *processing.Service, logger *slog.Logger) []jobs.Job {
	var declared []jobs.Job
	for _, name := range watchProfileNames(cfg.Watches) {
		coveredByLocalText := name == profiles.choice.Profile || slices.Contains(profiles.lanes, name)
		if setup := service.WatchEmbeddings(name, cfg.Watches, coveredByLocalText); setup != nil {
			declared = append(declared, jobs.Worker("embed:watch:"+name, func(ctx context.Context) error {
				return setup.Backfill(ctx, logger)
			}))
		}
	}
	return declared
}

// provideVaultPDFText grants the built-in PDF text profile its local consent
// when no decision exists. The API reads that consent from its first request.
func provideVaultPDFText(life *components.Lifetime, service *processing.Service) (*processing.PDFTextRunner, error) {
	pdfText := &processing.PDFTextRunner{Service: service}
	if err := pdfText.Initialize(life.Build); err != nil {
		return nil, fmt.Errorf("initializing automatic PDF text: %w", err)
	}
	return pdfText, nil
}

func newPDFTextJob(pdfText *processing.PDFTextRunner, logger *slog.Logger) jobs.Job {
	return jobs.Worker("text:pdf", func(ctx context.Context) error { return pdfText.Backfill(ctx, logger) })
}

const faceSuggestionsJob = "process:face-suggestions"

// provideVaultFaces starts face suggestions when a request enables them. A
// vault that already enabled them starts the job in resumeFaceSuggestions.
func provideVaultFaces(service *processing.Service, supervisor *jobs.Supervisor, logger *slog.Logger) *processing.FaceSetup {
	return &processing.FaceSetup{Service: service,
		Startup: faceSetupStartup(localEmbeddingOrigin, stopOldEmbeddingServer),
		OnEnabled: func() error {
			err := supervisor.StartWorker(faceSuggestionsJob, func(ctx context.Context) error { return service.FaceSuggestionBackfill(ctx, logger) })
			if err != nil && !errors.Is(err, jobs.ErrDuplicate) {
				return fmt.Errorf("starting face suggestions: %w", err)
			}
			return nil
		},
	}
}

// resumeFaceSuggestions starts face suggestions for a vault that consented to
// them or already holds face vectors. The daemon serves before its jobs
// start, so a request may have enabled them and started the job first: the
// job is started the way that request starts it, which leaves a running one
// alone.
func resumeFaceSuggestions(ctx context.Context, faces *processing.FaceSetup, catalog *store.Store) error {
	enabled, err := faces.IsEnabled(ctx)
	if err != nil {
		return fmt.Errorf("checking face suggestions consent: %w", err)
	}
	heads, err := catalog.HasFaceVectorHeads(ctx)
	if err != nil {
		return fmt.Errorf("checking face vector heads: %w", err)
	}
	if !enabled && !heads {
		return nil
	}
	return faces.OnEnabled()
}

func newPhotoProcessingJobs(service *processing.Service, logger *slog.Logger) []jobs.Job {
	var declared []jobs.Job
	if service.HasPhotoDescriptionProfiles() {
		declared = append(declared, jobs.Worker("process:photo-descriptions", func(ctx context.Context) error {
			return service.PhotoDescriptionBackfill(ctx, logger, 1)
		}))
	}
	if service.HasPhotoFaceDetectionProfiles() {
		declared = append(declared, jobs.Worker("process:photo-face-detection", func(ctx context.Context) error {
			return service.PhotoFaceDetectionBackfill(ctx, logger, 1)
		}))
	}
	return declared
}

func newWatchJobs(
	dir daemonVaultDir, cfg config.Config, catalog *store.Store, blobs *blob.Store,
	gate *api.OperationGate, service *processing.Service, logger *slog.Logger,
) ([]jobs.Job, error) {
	declared := make([]jobs.Job, 0, len(cfg.Watches))
	for _, watchConfig := range cfg.Watches {
		watcher, err := ingest.NewWatcher(
			&ingest.Ingester{Store: catalog, Blobs: blobs}, dir.Root, watchConfig,
			gate.MutateContext, logger,
		)
		if err != nil {
			return nil, fmt.Errorf("configuring watch %q: %w", watchConfig.Name, err)
		}
		watcher.AfterImport = watchImportAdmission(watchConfig, service.AdmitImportedRendition)
		declared = append(declared, jobs.Worker("watch:"+watchConfig.Name, watcher.Run))
	}
	return declared, nil
}

func newPackJobs(cfg config.Config, catalog *store.Store, blobs *blob.Store, gate *api.OperationGate, logger *slog.Logger) []jobs.Job {
	interval := cfg.Storage.PackInterval.Std()
	if interval <= 0 {
		return nil
	}
	packRun := api.ScheduledPackRunner(gate, catalog, blobs, cfg.Storage.PackMaxBytes, logger)
	return []jobs.Job{jobs.Worker("storage:pack", func(ctx context.Context) error {
		return processing.RunPackSchedule(ctx, interval, packRun, logger)
	})}
}

func newTelemetryJobs(reporter *telemetry.Reporter, logger *slog.Logger) []jobs.Job {
	if !reporter.Enabled() {
		return nil
	}
	return []jobs.Job{{Name: telemetry.HeartbeatJobName, Run: func(ctx context.Context) error {
		jobs.ReportBusy(ctx, false)
		posthog.RunHeartbeat(ctx, reporter, logger)
		return nil
	}}}
}

// vaultSettings are the settings a request can change while the daemon runs.
type vaultSettings struct {
	live *api.LiveSettings
	// backupWake tells the backup schedule that its settings changed.
	backupWake chan struct{}
}

func provideVaultSettings(cfg config.Config) vaultSettings {
	return vaultSettings{live: api.NewLiveSettings(cfg), backupWake: make(chan struct{}, 1)}
}

// provideVaultHostedVaults ends every hosted vault open when the vault stops,
// after the last request has finished. Ending them calls other machines, so
// it gets a share of the shutdown deadline and never all of it.
func provideVaultHostedVaults(logger *slog.Logger, lc fx.Lifecycle) *hostedvault.Forwarder {
	hosted := hostedvault.New(hostedvault.Options{Providers: loadProviders, Logger: logger})
	lc.Append(fx.StopHook(func(ctx context.Context) {
		releaseCtx, cancel := context.WithTimeout(ctx, daemonconn.HostedReleaseTimeout)
		defer cancel()
		if err := hosted.Close(releaseCtx); err != nil {
			logger.Warn("hosted vault opens were not all ended", "error", err)
		}
	}))
	return hosted
}

type vaultServerParams struct {
	fx.In

	Lifecycle  fx.Lifecycle
	Dir        daemonVaultDir
	Config     config.Config
	Logger     *slog.Logger
	Catalog    *store.Store
	Blobs      *blob.Store
	Stores     components.BlobStores
	Gate       *api.OperationGate
	Supervisor *jobs.Supervisor
	Tracker    *api.ActivityTracker
	Telemetry  *telemetry.Reporter
	Serving    daemonServing
	Settings   vaultSettings
	Hosted     *hostedvault.Forwarder
	Profiles   vaultProfiles
	Service    *processing.Service
	LocalText  vaultLocalText
	PDFText    *processing.PDFTextRunner
	Faces      *processing.FaceSetup
	EmailPDF   *emailPDFState
	Pages      *pageRuntimeHolder
	Exports    *processing.ExportWorker
}

// provideVaultServer builds the API server. Its stop hook ends what the
// server holds open and waits for it under the shutdown deadline, so the
// store stays open for as long as a request's cleanup still runs.
func provideVaultServer(p vaultServerParams) *api.Server {
	srv := api.NewServer(api.Deps{
		Hosted: p.Hosted, EnforceLocalWebListener: true,
		Store: p.Catalog, Blobs: p.Blobs, VaultRoot: p.Dir.Root, Cfg: p.Config, Logger: p.Logger,
		Settings:           p.Settings.live,
		RestartForSettings: settingsRestartLauncher(p.Dir.Root, kitdaemon.StartDetached),
		FaceDownloadBytes:  faceDownloadBytes,
		EmailPDFStatus:     p.EmailPDF.status,
		StartedAt:          p.Serving.startedAt,
		ShutdownToken:      p.Serving.shutdownToken,
		Shutdown:           p.Serving.stop,
		Tracker:            p.Tracker,
		BackupScheduleWake: p.Settings.backupWake,
		Jobs:               p.Supervisor, Gate: p.Gate, WebURL: p.Serving.webURL, BlobRegistry: p.Stores.Registry,
		WebLoginEnabled: p.Serving.webLoginEnabled, APIAddress: p.Serving.apiAddress,
		Processing: p.Service, LocalText: p.LocalText.setup, PDFText: p.PDFText, Faces: p.Faces,
		LocalTextStatus: func(ctx context.Context) (api.LocalTextStatus, error) {
			return localTextStatus(ctx, p.Profiles.all, p.Service, p.LocalText.restartPending.Load(), p.Profiles.inherited, p.LocalText.inheritedReady.Load())
		}, EnsureEmail: processing.EnsureEmailTarget,
		PublishEmailDocuments: processing.PublishEmailDocuments,
		PageRuntimeProvider:   p.Pages.Wait,
		Exports:               p.Exports,
		TelemetryCapture:      telemetry.CaptureHandler(p.Telemetry, p.Dir.Root),
		RepackPage:            daemonRepackPage,
	})
	p.Lifecycle.Append(fx.StopHook(srv.Shutdown))
	return srv
}

// vaultResume starts the jobs that durable state calls for: face suggestions,
// the mailbox workers, and the storage operations, photo imports, photo
// checkouts and scheduled backups that an earlier run left unfinished or
// enabled. Each one tolerates a job that a request started first.
type vaultResume func(context.Context, *jobs.Supervisor) error

type vaultResumeParams struct {
	fx.In

	Dir      daemonVaultDir
	Config   config.Config
	Logger   *slog.Logger
	Catalog  *store.Store
	Blobs    *blob.Store
	Gate     *api.OperationGate
	Tracker  *api.ActivityTracker
	Settings vaultSettings
	Spool    components.RecoveredSpool
	Faces    *processing.FaceSetup
}

func provideVaultResume(p vaultResumeParams) vaultResume {
	return func(ctx context.Context, supervisor *jobs.Supervisor) error {
		if err := resumeFaceSuggestions(ctx, p.Faces, p.Catalog); err != nil {
			return err
		}
		if err := startMailboxJobs(ctx, supervisor, p.Catalog, p.Blobs, p.Spool.Directory, p.Gate, p.Logger); err != nil {
			return err
		}
		placements := blob.PlacementRunner{Metadata: p.Catalog, Blobs: p.Blobs, Commit: p.Gate.PhysicalMutate}
		if err := placements.Resume(ctx, supervisor); err != nil {
			return fmt.Errorf("resuming durable storage operations: %w", err)
		}
		if err := api.StartBackupSchedule(ctx, api.Deps{
			Store: p.Catalog, Blobs: p.Blobs, VaultRoot: p.Dir.Root, Cfg: p.Config, Settings: p.Settings.live,
			Gate: p.Gate, Logger: p.Logger, Jobs: supervisor, Tracker: p.Tracker, BackupScheduleWake: p.Settings.backupWake,
		}); err != nil {
			return fmt.Errorf("starting scheduled backups: %w", err)
		}
		photoImports := api.NewPhotoImportRunner(api.Deps{Store: p.Catalog, Blobs: p.Blobs, Gate: p.Gate, Tracker: p.Tracker})
		if err := photoImports.Resume(ctx, supervisor); err != nil {
			return err
		}
		photoCheckouts := api.NewPhotoCheckoutService(api.Deps{Store: p.Catalog, Blobs: p.Blobs, VaultRoot: p.Dir.Root, Cfg: p.Config, Gate: p.Gate, Tracker: p.Tracker})
		return photoCheckouts.Resume(ctx, supervisor)
	}
}

type daemonVaultParams struct {
	fx.In

	Server     *api.Server
	Jobs       components.Jobs
	Resume     vaultResume
	Supervisor *jobs.Supervisor
	Catalog    *store.Store
	Service    *processing.Service
	LocalText  vaultLocalText
	PDFText    *processing.PDFTextRunner
}

func provideDaemonVault(p daemonVaultParams) *daemonVault {
	embeddings := p.Service.EmbeddingRuntimes()
	return &daemonVault{
		srv: p.Server, jobs: p.Jobs.All, resume: p.Resume,
		pendingIdle: func(ctx context.Context) (bool, error) {
			if pending, err := pendingMailboxJobs(ctx, p.Supervisor, p.Catalog); pending || err != nil {
				return pending, err
			}
			if p.Service.PendingEmbeddingRetries() {
				return true, nil
			}
			for _, lane := range p.LocalText.lanes {
				pending, err := lane.Pending(ctx)
				if pending || err != nil {
					return pending, err
				}
			}
			pending, err := p.PDFText.Pending(ctx)
			if pending || err != nil {
				return pending, err
			}
			return p.Catalog.EmbeddingProviderRetryPending(ctx, embeddings.Fingerprints())
		},
	}
}

var ensureNonUniqueIndexesFunc = (*store.Store).EnsureNonUniqueIndexes

// newStoreMaintenanceJobs declares the index builds and data migrations that
// the store defers at open. They run once the daemon is ready, so heavy DDL
// never holds the SQLite writer ahead of the first request.
func newStoreMaintenanceJobs(s *store.Store, gate *api.OperationGate, logger *slog.Logger) []jobs.Job {
	return []jobs.Job{
		jobs.Worker("maintenance:indexes", func(ctx context.Context) error {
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
			created, err := ensureNonUniqueIndexesFunc(s, ctx, gate.MutateContext)
			if err != nil {
				return err
			}
			if created > 0 {
				logger.Info("built missing SQLite indexes in background", "count", created)
			}
			return nil
		}),
		jobs.Worker("maintenance:legacy-plain-text", func(ctx context.Context) error {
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
		}),
		jobs.Worker("maintenance:photo-metadata", func(ctx context.Context) error {
			jobs.ReportBusy(ctx, false)
			needed, err := s.PhotoTechnicalMetadataNeedsRefresh(ctx)
			if err != nil || !needed {
				return err
			}
			jobs.ReportBusy(ctx, true)
			defer jobs.ReportBusy(ctx, false)
			return s.RefreshPhotoTechnicalMetadata(ctx, gate.MutateContext)
		}),
	}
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
