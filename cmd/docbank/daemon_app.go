package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/lifecycle"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/components"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/jobs"
	docmcp "go.kenn.io/docbank/internal/mcp"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/telemetry"
	"go.kenn.io/docbank/internal/version"
	docweb "go.kenn.io/docbank/internal/web"
)

// The daemon is an fx application. Every component below is a constructor
// that takes what it uses, and each one that owns a resource registers the
// release next to the acquisition. The components then stop in reverse
// dependency order: the listeners close after the servers that use them, and
// the vault root is released after everything opened under it.
//
// Startup has two phases. Building the components takes the vault lock, binds
// the listeners, opens the store, and does everything else that can fail,
// without starting a goroutine that uses them. Only then do the start hooks
// run: write the runtime record and serve, then start the background jobs.
// A daemon that fails to start has run no job.
//
// Shutdown runs under one deadline, daemonconn.ShutdownTimeout. The first
// stop hook stops the jobs and drains the HTTP requests, the next joins the
// jobs, and the rest release resources. A handler or job still running at the
// deadline is named in the error and no later hook runs, because it may still
// be using the store or the lock.

// serveReady describes a daemon that is ready to serve. In-process tests use
// it to wait for background work and to check idle shutdown without polling.
type serveReady struct {
	tracker *api.ActivityTracker
	jobs    *jobs.Supervisor
}

// daemonTestHooks is what an in-process test observes. ready runs once the
// daemon serves and its background jobs have started.
type daemonTestHooks struct {
	ready func(serveReady)
}

// serveDaemon runs the daemon until ctx ends, a signal arrives, or a shutdown
// request does.
func serveDaemon(ctx context.Context, ready func(serveReady)) error {
	sigCtx, sigCancel := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer sigCancel()
	lifetime, cancel := context.WithCancel(sigCtx)
	defer cancel()
	events := &daemonBuildEvents{}
	failures := &daemonStartupFailures{}
	app, err := lifecycle.New(ctx, nil,
		fx.WithLogger(func() fxevent.Logger { return events }),
		fx.StopTimeout(daemonconn.ShutdownTimeout),
		fx.Supply(
			daemonTestHooks{ready: ready}, events, failures,
			&components.Lifetime{Build: lifetime, Run: lifetime, Cancel: cancel},
		),
		daemonComponents,
	)
	if err != nil {
		return stoppedWhileBuilding(sigCtx, err)
	}
	return errors.Join(app.Run(sigCtx), failures.first())
}

// stoppedWhileBuilding reports a clean exit for a daemon that a signal
// stopped while it was being built, as a signal during the start hooks is.
// The failure is then the canceled step and not a fault of the daemon.
//
// lifecycle.New joins what the unwinding reported onto that failure. A
// resource that failed to close, or a release that ran out of time, is such a
// part, and the daemon still fails with it. Only the parts lifecycle.New
// joined are looked at: a constructor's own error is one canceled step,
// however it is wrapped.
func stoppedWhileBuilding(sigCtx context.Context, err error) error {
	if sigCtx.Err() == nil || !errors.Is(err, context.Canceled) {
		return err
	}

	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, part := range joined.Unwrap() {
			if !errors.Is(part, context.Canceled) {
				return err
			}
		}
	}
	return nil
}

var daemonComponents = fx.Module("daemon",
	fx.Provide(
		home.Resolve,
		provideDaemonHome,
		provideDaemonConfig,
		provideDaemonLogger,
		provideDaemonSpoolConfig,
		components.LockSpool,
		provideDaemonUpgradeStatus,
		provideDaemonTelemetry,
		provideDaemonSupervisor,
		provideDaemonListeners,
		provideDaemonMCP,
		api.NewActivityTracker,
		provideDaemonServing,
		provideDaemonVaultHost,
		provideDaemonIdle,
		components.JobList(newDaemonIdleJobs),
		components.JobList(newSchemaUpgradeJobs),
		provideDaemonRuntimeRecord,
		provideDaemonHTTP,
	),
	fx.Invoke(runDaemon),
)

// daemonBuildEvents holds fx's build events until the daemon's logger exists,
// then logs them at debug level. The logger is itself a component: it writes
// under the vault root, which must be locked first.
type daemonBuildEvents struct {
	mu     sync.Mutex
	held   []fxevent.Event
	logger fxevent.Logger
}

func (e *daemonBuildEvents) LogEvent(event fxevent.Event) {
	e.mu.Lock()
	logger := e.logger
	if logger == nil {
		e.held = append(e.held, event)
	}
	e.mu.Unlock()
	if logger != nil {
		logger.LogEvent(event)
	}
}

func (e *daemonBuildEvents) attach(logger *slog.Logger) {
	events := &fxevent.SlogLogger{Logger: logger}
	// The daemon reports every failure once, where it returns it.
	events.UseLogLevel(slog.LevelDebug)
	events.UseErrorLevel(slog.LevelDebug)
	e.mu.Lock()
	held := e.held
	e.held, e.logger = nil, events
	e.mu.Unlock()
	for _, event := range held {
		events.LogEvent(event)
	}
}

// daemonStartupFailures keeps the first failure of work that finishes
// startup in the background, for the daemon to return when it exits.
type daemonStartupFailures struct {
	mu  sync.Mutex
	err error
}

func (f *daemonStartupFailures) record(err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	f.mu.Lock()
	if f.err == nil {
		f.err = err
	}
	f.mu.Unlock()
}

func (f *daemonStartupFailures) first() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// daemonVaultDir is the vault's directory layout once this daemon owns it:
// the root is locked, an interrupted backup handoff is recovered, and the
// directories exist.
type daemonVaultDir struct {
	home.Layout
}

// daemonRuntimeFile is the runtime record this daemon wrote. path is empty
// until the daemon is ready.
type daemonRuntimeFile struct {
	path string
}

// provideDaemonHome takes the vault. The runtime record's removal is
// registered before the root is opened, so the record goes only after
// storage, the lock, and the held root are released: a client that finds no
// record can take the vault.
func provideDaemonHome(layout home.Layout, life *components.Lifetime, lc fx.Lifecycle) (components.Root, daemonVaultDir, *daemonRuntimeFile, error) {
	record := &daemonRuntimeFile{}
	lc.Append(fx.StopHook(func() {
		if record.path != "" {
			_ = os.Remove(record.path)
		}
	}))
	root, err := components.OpenRoot(layout.OpenAndLockExclusive, lc)
	if err != nil {
		return components.Root{}, daemonVaultDir{}, nil, err
	}
	if err := docweb.RemoveBootstrap(layout.Root); err != nil {
		return components.Root{}, daemonVaultDir{}, nil, err
	}
	lc.Append(fx.StopHook(func() { removeWebBootstrap(layout.Root) }))
	// A handoff that stopped halfway leaves the store between two states. A
	// signal must not stop its recovery halfway too.
	if err := backupapp.RecoverInterruptedPrimaryHandoff(
		context.WithoutCancel(life.Build), layout.Root, store.DefaultSQLiteDriver(),
	); err != nil {
		return components.Root{}, daemonVaultDir{}, nil, err
	}
	if err := layout.Ensure(); err != nil {
		return components.Root{}, daemonVaultDir{}, nil, err
	}
	return root, daemonVaultDir{layout}, record, nil
}

// daemonAccess is how clients authenticate to this run of the daemon.
type daemonAccess struct {
	shutdownToken   string
	webLoginEnabled bool
	// mcpToken is empty when the daemon does not host MCP. mcpSkipped says
	// why when the default enable found no credential.
	mcpToken   string
	mcpSkipped error
}

// provideDaemonConfig loads the configuration and settles the credentials of
// this run. The returned configuration always carries an API key.
func provideDaemonConfig(dir daemonVaultDir) (config.Config, daemonAccess, error) {
	cfg, err := config.Load(dir.Root)
	if err != nil {
		return config.Config{}, daemonAccess{}, fmt.Errorf("%w: %w", daemonconn.ErrDaemonConfigInvalid, err)
	}
	if err := cfg.Validate(); err != nil {
		return config.Config{}, daemonAccess{}, fmt.Errorf("%w: %w", daemonconn.ErrDaemonConfigInvalid, err)
	}
	var access daemonAccess
	// An explicit enable requires the credential. The default enable hosts MCP
	// only when the credential resolves and otherwise starts without it.
	mcpEnabled := cfg.MCP.HTTP.Enabled != nil && *cfg.MCP.HTTP.Enabled
	if mcpEnabled || cfg.MCPHTTPDefaultOn() {
		// Resolve from the loaded config so environment overrides still apply.
		access.mcpToken, err = resolveMCPHTTPBearer(cfg)
		if err != nil && mcpEnabled {
			return config.Config{}, daemonAccess{}, fmt.Errorf("%w: %w", daemonconn.ErrDaemonConfigInvalid, err)
		}
		access.mcpSkipped = err
	}
	access.shutdownToken, err = randomHex32()
	if err != nil {
		return config.Config{}, daemonAccess{}, fmt.Errorf("generating shutdown token: %w", err)
	}
	// The daemon always requires an API key. A configured key is used as-is;
	// otherwise a fresh per-run key is generated and published only to
	// same-user clients via the runtime record inside owner-private DOCBANK_HOME
	// — never over the network, never logged.
	access.webLoginEnabled = cfg.Server.APIKey != ""
	if cfg.Server.APIKey == "" {
		cfg.Server.APIKey, err = randomHex32()
		if err != nil {
			return config.Config{}, daemonAccess{}, fmt.Errorf("generating ephemeral API key: %w", err)
		}
	}
	return cfg, access, nil
}

func daemonInBackground() bool { return os.Getenv(daemonconn.EnvBackgroundDaemon) == "1" }

func provideDaemonLogger(dir daemonVaultDir, events *daemonBuildEvents, lc fx.Lifecycle) (*slog.Logger, error) {
	logger, closeLogger, err := buildServeLogger(dir.Layout, daemonInBackground())
	if err != nil {
		return nil, err
	}
	lc.Append(fx.StopHook(func(ctx context.Context) error {
		// Buffered stderr logs get a moment to drain and never the rest of
		// the shutdown deadline: the pipe may be wedged.
		drainCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return closeLogger(drainCtx)
	}))
	events.attach(logger)
	return logger, nil
}

// provideDaemonSpoolConfig selects the daemon's processing upload directory.
// An embedded vault can select the same directory without owning this root,
// so the daemon owns it before it opens or upgrades the store.
func provideDaemonSpoolConfig(dir daemonVaultDir) components.SpoolConfig {
	return components.SpoolConfig{Directory: dir.BlobTmpDir(), EmailParent: dir.BlobTmpDir()}
}

func provideDaemonUpgradeStatus(life *components.Lifetime, dir daemonVaultDir) (store.ReleasedSchemaUpgradeStatus, error) {
	return inspectReleasedSchemaUpgradeFunc(life.Build, dir.DBPath())
}

// provideDaemonTelemetry closes the reporter after the jobs are joined, so
// the heartbeat job has finished its last send.
func provideDaemonTelemetry(dir daemonVaultDir, logger *slog.Logger, lc fx.Lifecycle) *telemetry.Reporter {
	reporter := telemetry.New(telemetry.Options{Dir: dir.Root, Version: version.Version, Commit: version.Commit, Logger: logger})
	lc.Append(fx.StopHook(func() {
		if err := reporter.Close(); err != nil {
			logger.Warn("telemetry close failed", "error", err)
		}
	}))
	return reporter
}

// provideDaemonSupervisor owns every background job. runDaemon starts the
// declared jobs once the daemon is ready and joins all of them at shutdown.
func provideDaemonSupervisor(life *components.Lifetime, logger *slog.Logger) *jobs.Supervisor {
	return jobs.New(life.Run, logger)
}

// daemonListeners are the sockets the daemon serves. local is nil unless the
// API binds a concrete non-loopback address, and web is nil when this build
// or configuration has no web application.
type daemonListeners struct {
	api   net.Listener
	local net.Listener
	// address is the loopback address local clients reach the API at.
	address string
	web     net.Listener
	webURL  string
}

func provideDaemonListeners(life *components.Lifetime, cfg config.Config, logger *slog.Logger, lc fx.Lifecycle) (daemonListeners, error) {
	// A socket bound just before a signal still has to be released, which the
	// stop hooks do; the bind itself does not wait on anything.
	ctx := context.WithoutCancel(life.Build)
	closeOnStop := func(listener net.Listener) {
		// Shutdown has usually closed the listener already.
		lc.Append(fx.StopHook(func() { _ = listener.Close() }))
	}
	var listeners daemonListeners
	var err error
	listeners.api, err = kitdaemon.Listen(ctx, kitdaemon.Endpoint{
		Network: kitdaemon.NetworkTCP,
		Address: net.JoinHostPort(cfg.Server.BindAddr, strconv.Itoa(cfg.Server.APIPort)),
	})
	if err != nil {
		return daemonListeners{}, fmt.Errorf("binding API listener: %w", err)
	}
	closeOnStop(listeners.api)
	listeners.local, listeners.address, err = listenLocalDiscovery(ctx, listeners.api)
	if err != nil {
		return daemonListeners{}, fmt.Errorf("binding local API listener: %w", err)
	}
	if listeners.local != nil {
		closeOnStop(listeners.local)
	}
	listeners.web, listeners.webURL, err = listenWebOrigin(ctx, cfg.Web.Enabled && docweb.Available())
	if err != nil {
		return daemonListeners{}, err
	}
	if listeners.web != nil {
		closeOnStop(listeners.web)
	}
	if cfg.Web.PublicOrigin != "" && listeners.webURL == "" {
		logger.Warn("[web] public_origin ignored: this build has no web application assets; "+
			"browser sign-in and the Host allowlist are disabled", "public_origin", cfg.Web.PublicOrigin)
	}
	return listeners, nil
}

// daemonMCP is hosted MCP: at /mcp on the API listener, or on its own
// loopback listener when [mcp.http] port differs from the API port. Every
// field is zero when the daemon does not host MCP.
type daemonMCP struct {
	// handler serves MCP on the API listener.
	handler http.Handler
	// server and listener are the dedicated MCP server.
	server   *http.Server
	listener net.Listener
	drain    func(context.Context) error
	url      string
}

func provideDaemonMCP(life *components.Lifetime, cfg config.Config, access daemonAccess, listeners daemonListeners, logger *slog.Logger, lc fx.Lifecycle) (daemonMCP, error) {
	if access.mcpSkipped != nil {
		if errors.Is(access.mcpSkipped, errMCPHTTPCredentialUnset) || errors.Is(access.mcpSkipped, errMCPHTTPCredentialUnavailable) {
			logger.Info("docbank MCP HTTP not hosted; no MCP credential is set")
		} else {
			logger.Warn("docbank MCP HTTP not hosted", "error", access.mcpSkipped)
		}
	}
	if access.mcpToken == "" {
		return daemonMCP{}, nil
	}
	connection := daemonconn.New("http://"+listeners.address, cfg.Server.APIKey)
	lc.Append(fx.StopHook(func() { _ = connection.Close() }))
	server := docmcp.NewServerWithConnection(connection, docmcp.ServerOptions{Logger: logger})
	options := docmcp.HTTPOptions{
		BearerToken: access.mcpToken, AllowedHosts: cfg.MCP.HTTP.AllowedHosts, PublicOrigin: cfg.MCP.HTTP.PublicOrigin, Logger: logger,
	}
	// MCP sessions end when their requests are drained, not when a signal
	// arrives.
	ctx := context.WithoutCancel(life.Build)
	if cfg.MCPHTTPSharesAPIListener() {
		handler, err := docmcp.PrepareHTTPHandler(ctx, server, cfg.Server.BindAddr, options)
		if err != nil {
			return daemonMCP{}, fmt.Errorf("starting daemon MCP HTTP: %w", err)
		}
		gate := docmcp.NewRequestGate()
		return daemonMCP{
			handler: gate.Wrap(handler), drain: gate.Shutdown,
			url: "http://" + listeners.api.Addr().String() + mcpHTTPPath,
		}, nil
	}
	mcpHTTP, mcpListener, err := docmcp.ListenHTTP(ctx, server, cfg.MCPHTTPListenAddr(), options)
	if err != nil {
		return daemonMCP{}, fmt.Errorf("starting daemon MCP HTTP: %w", err)
	}
	lc.Append(fx.StopHook(func() { _ = mcpListener.Close() }))
	return daemonMCP{
		server: mcpHTTP, listener: mcpListener, drain: drainHTTPServer(mcpHTTP),
		url: "http://" + mcpListener.Addr().String() + mcpHTTPPath,
	}, nil
}

// daemonServing is what both the vault's API server and the startup server
// that stands in for it during a schema upgrade are built from.
type daemonServing struct {
	startedAt       time.Time
	shutdownToken   string
	stop            func()
	webURL          string
	webLoginEnabled bool
	apiAddress      string
}

func provideDaemonServing(access daemonAccess, listeners daemonListeners, shutdown fx.Shutdowner) daemonServing {
	return daemonServing{
		startedAt: time.Now(), shutdownToken: access.shutdownToken,
		stop:   func() { _ = shutdown.Shutdown() },
		webURL: listeners.webURL, webLoginEnabled: access.webLoginEnabled, apiAddress: listeners.address,
	}
}

// daemonIdle is how long an automatically started daemon may sit idle before
// it exits. Zero means it does not exit on idle.
type daemonIdle struct {
	timeout time.Duration
}

func provideDaemonIdle(cfg config.Config, mcp daemonMCP) daemonIdle {
	persistent := os.Getenv(daemonconn.EnvPersistentDaemon) == "true"
	if !daemonInBackground() || persistent || len(cfg.Watches) != 0 ||
		cfg.Storage.PackInterval.Std() != 0 || mcp.drain != nil {
		return daemonIdle{}
	}
	return daemonIdle{timeout: max(cfg.Server.IdleTimeout.Std(), 0)}
}

func newDaemonIdleJobs(
	idle daemonIdle, tracker *api.ActivityTracker, supervisor *jobs.Supervisor, vault *daemonVaultHost,
	serving daemonServing, logger *slog.Logger,
) []jobs.Job {
	if idle.timeout <= 0 {
		return nil
	}
	return []jobs.Job{{Name: "daemon.idle-timeout", Run: func(ctx context.Context) error {
		idleWatch(ctx, tracker, idle.timeout, logger, func(ctx context.Context) (bool, error) {
			if startupMaintenanceRunning(supervisor) {
				return true, nil
			}
			return vault.pendingIdle(ctx)
		}, supervisor.WorkIdleFor, serving.stop)
		return nil
	}}}
}

func provideDaemonRuntimeRecord(cfg config.Config, access daemonAccess, listeners daemonListeners, idle daemonIdle) kitdaemon.RuntimeRecord {
	webAddress := ""
	if listeners.web != nil {
		webAddress = listeners.web.Addr().String()
	}
	record := daemonconn.NewRecord(listeners.address, cfg.Server.APIKey, access.shutdownToken, webAddress)
	if daemonInBackground() {
		record.Metadata[daemonconn.MetaIdleTimeout] = idle.timeout.String()
	}
	record.Metadata[daemonconn.MetaExplicitStart] = strconv.FormatBool(os.Getenv(daemonconn.EnvPersistentDaemon) == "true")
	if listeners.local != nil {
		record.Metadata["network_address"] = listeners.api.Addr().String()
	}
	return record
}

func provideDaemonHTTP(listeners daemonListeners, mcp daemonMCP, vault *daemonVaultHost, supervisor *jobs.Supervisor, logger *slog.Logger) *daemonHTTP {
	var mainHandler http.Handler = vault.api
	if mcp.handler != nil {
		mainHandler = withMCPRoute(mainHandler, mcp.handler)
	}
	servers := []servingHTTP{{name: "API", server: newDaemonHTTPServer(mainHandler), listener: listeners.api}}
	if listeners.local != nil {
		servers = append(servers,
			servingHTTP{name: "local API", server: newDaemonHTTPServer(vault.api), listener: listeners.local})
	}
	if listeners.web != nil {
		servers = append(servers,
			servingHTTP{name: "web", server: newDaemonHTTPServer(vault.web), listener: listeners.web})
	}
	if mcp.server != nil {
		servers = append(servers, servingHTTP{name: "MCP HTTP", server: mcp.server, listener: mcp.listener, drainedFirst: true})
	}
	return newDaemonHTTP(servers, mcp.drain, func() {
		logger.Info("docbank daemon shutting down")
		supervisor.Stop()
		// Before the MCP drain, which can take half of the grace period.
		vault.stopStreams()
	}, vault.shutdownAPI)
}

type daemonRunParams struct {
	fx.In

	Lifecycle  fx.Lifecycle
	Hooks      daemonTestHooks
	Life       *components.Lifetime
	Dir        daemonVaultDir
	Logger     *slog.Logger
	Listeners  daemonListeners
	MCP        daemonMCP
	Record     kitdaemon.RuntimeRecord
	RecordFile *daemonRuntimeFile
	HTTP       *daemonHTTP
	Supervisor *jobs.Supervisor
	Jobs       components.Jobs
	Vault      *daemonVaultHost
	Tracker    *api.ActivityTracker
	Serving    daemonServing
}

// stoppedWhileStartingJobs reports whether err is the stop request reaching
// the jobs as they start. One signal ends both the daemon's lifetime and the
// context its run watches, and the lifetime can end first: the jobs then
// refuse to start, or a resume fails on its canceled context, before the run
// has seen the stop. That is a daemon being stopped. The stop hooks join
// whatever did start.
func stoppedWhileStartingJobs(lifetime context.Context, err error) bool {
	return lifetime.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, jobs.ErrClosed))
}

// runDaemon registers the hooks that start and stop the daemon. It is the
// last thing built, so its start hooks follow every component and its stop
// hooks run before any of theirs.
//
// Start: publish the runtime record and serve, then start the background
// jobs. The record comes first so that a client that got a response can rely
// on it being there.
//
// Stop, in the order the hooks run: stop the jobs and drain the requests,
// then join the jobs. Both finish before any component they use is released.
func runDaemon(p daemonRunParams) {
	// The daemon returns a stop that failed, and a foreground daemon prints
	// it. A detached daemon has no terminal left, so the log also records
	// which requests or jobs did not stop.
	logged := func(stop func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error {
			err := stop(ctx)
			if err != nil {
				p.Logger.Error("docbank daemon did not stop cleanly", "error", err)
			}
			return err
		}
	}
	p.Lifecycle.Append(fx.StartHook(func() error {
		path, err := daemonconn.RuntimeStore(p.Dir.Root).Write(p.Record)
		if err != nil {
			return fmt.Errorf("writing daemon runtime record: %w", err)
		}
		p.RecordFile.path = path
		p.HTTP.serve(p.Serving.stop)
		p.Logger.Info("docbank daemon listening", "addr", p.Listeners.api.Addr().String(),
			"local_addr", p.Listeners.address, "pid", os.Getpid(), "background", daemonInBackground())
		if p.Listeners.web != nil {
			p.Logger.Info("docbank web application listening", "addr", p.Listeners.web.Addr().String())
		}
		if p.MCP.url != "" {
			p.Logger.Info("docbank MCP HTTP listening", "url", p.MCP.url)
		}
		return nil
	}))
	p.Lifecycle.Append(fx.StartStopHook(
		func() error {
			err := p.Supervisor.StartJobs(p.Jobs.All)
			if err == nil {
				err = p.Vault.startJobsAtReady(p.Life.Run)
			}
			if stoppedWhileStartingJobs(p.Life.Run, err) {
				return nil
			}
			return err
		},
		logged(p.Supervisor.Shutdown),
	))
	if p.Hooks.ready != nil {
		p.Lifecycle.Append(fx.StartHook(func() {
			p.Hooks.ready(serveReady{tracker: p.Tracker, jobs: p.Supervisor})
		}))
	}
	p.Lifecycle.Append(fx.StopHook(logged(func(ctx context.Context) error {
		err := p.HTTP.drain(ctx)
		// A shutdown request leaves the lifetime running through the request
		// grace period, as a signal does not. It ends here either way.
		p.Life.Cancel()
		return err
	})))
}
