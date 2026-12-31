package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/hostedvault"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/maintenance"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/reporting"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/telemetry"
	"go.kenn.io/docbank/internal/version"
	"go.kenn.io/docbank/report"
)

const kitPingPath = kitdaemon.DefaultPingPath

// VerifyPageFunc performs one bounded content-verification page. The optional
// dependency lets embedders test legacy route error reporting at this boundary.
type VerifyPageFunc func(
	context.Context, *store.Store, *blob.Store, maintenance.VerifyOptions,
) (maintenance.VerifyReport, error)

// RepackPageFunc performs one bounded packed-maintenance page. The optional
// dependency lets embedders exercise legacy route continuation behavior.
type RepackPageFunc func(
	context.Context, *store.Store, *blob.Store, maintenance.RepackOptions,
) (maintenance.RepackReport, error)

// EnsureEmailFunc builds and publishes one version's verified email metadata.
// Keeping the processor behind this dependency preserves the API package as a
// transport boundary instead of making processing depend on its own HTTP API.
type EnsureEmailFunc func(
	context.Context, *store.Store, *blob.Store, string, peoplestore.EmailTarget,
) (photostore.EmailMetadataView, error)

type PublishEmailDocumentsFunc func(context.Context, *store.Store, *blob.Store, document.EmailDocumentPublicationRequest) (document.EmailDocumentPublicationReceipt, error)

// Deps assembles everything a Server needs to build its routes.
type Deps struct {
	Settings              *LiveSettings
	LocalTextStatus       func(context.Context) (LocalTextStatus, error)
	RestartForSettings    func(ctx context.Context, openWindow bool) (string, error)
	LocalText             *processing.LocalTextSetup
	Faces                 *processing.FaceSetup
	ImageReader           *processing.ImageReaderSetup
	PDFReader             *processing.ImageReaderSetup
	ImageReaderSource     ImageReaderSource
	PDFReaderSource       ImageReaderSource
	FaceDownloadBytes     func(context.Context) (int64, error)
	TextDownloadBytes     func(ctx context.Context, models ...string) (int64, error)
	MissLog               *MissLogService
	Store                 *store.Store
	Blobs                 *blob.Store
	VaultRoot             string // live vault root; backup restore must remain disjoint
	Cfg                   config.Config
	Logger                *slog.Logger // nil → slog.Default()
	StartedAt             time.Time
	ShutdownToken         string // "" disables the shutdown route
	Shutdown              func(restart bool)
	Stopping              <-chan struct{}  // closed before the daemon drains hosted MCP
	Tracker               *ActivityTracker // nil → no idle tracking
	BackupScheduleWake    chan struct{}    // shared one-slot signal for committed schedule changes
	Jobs                  *jobs.Supervisor // nil → no registered background jobs
	Gate                  *OperationGate   // nil → a server-private gate
	VerifyPage            VerifyPageFunc   // nil → shared bounded maintenance service
	RepackPage            RepackPageFunc   // nil → shared bounded maintenance service
	EnsureEmail           EnsureEmailFunc  // required only by POST /versions/{id}/email
	WebLoginEnabled       bool             // true only for a configured API key
	APIAddress            string           // concrete loopback backend authority
	WebURL                string           // fresh per-daemon loopback origin; empty disables browser sessions
	BlobRegistry          *blob.Registry   // nil keeps storage-registry routes read-only to the primary
	PhotoGroupBodyBytes   int64            // 0 → the 16 MiB bound that fits a full Cull run
	Processing            *processing.Service
	PDFText               *processing.PDFTextRunner
	ScannedPDF            *processing.PDFTextRunner // nil without a scanned PDF reader
	RequestEmailPDF       func(context.Context, document.EmailPDFRequest) (document.EmailPDFJob, error)
	PublishEmailDocuments PublishEmailDocumentsFunc

	EmailPDFUnavailableReason string
	// EmailPDFStatus, when set, dynamically resolves the current email PDF
	// submitter and unavailability reason while background qualification runs.
	EmailPDFStatus func() (func(context.Context, document.EmailPDFRequest) (document.EmailPDFJob, error), string)

	// DocumentCursorKey and DocumentCursorNow are
	// deterministic-test seams. Production leaves them unset for process-private
	// randomness and the wall clock.
	DocumentCursorKey []byte
	DocumentCursorNow func() time.Time
	PageRuntime       *pagerender.Runtime // nil reports optional page rendering unavailable
	// PageRuntimeProvider, when set, dynamically resolves the current page
	// runtime while background qualification runs.
	PageRuntimeProvider func(context.Context) *pagerender.Runtime
	// CommitUpload, when set, runs the commit of every upload. See
	// VaultServiceDeps.CommitUpload.
	CommitUpload func(ctx context.Context, commit func() error) error
	// RemoveUncommittedUpload, when set, deletes the stored bytes of an upload
	// that did not commit. See VaultServiceDeps.RemoveUncommittedUpload.
	RemoveUncommittedUpload func(ctx context.Context, hash string) error
	Exports                 *processing.ExportWorker
	TelemetryCapture        telemetry.CaptureEndpoint // nil leaves POST /api/daemon/telemetry/events unregistered

	// Hosted serves vaults a hosting service holds, below hostedvault.Prefix.
	// It is behind the same sign-in as the API. Nil serves none.
	Hosted http.Handler

	// EnforceLocalWebListener restricts browser hosted-vault endpoints to
	// requests arriving through Server.LocalWebHandler() so reverse proxies
	// reaching the API listener cannot claim local browser authority.
	EnforceLocalWebListener bool

	// HostedStagingDir overrides the parent directory for hosted download
	// staging files. Empty uses os.TempDir(), outside VaultRoot.
	HostedStagingDir string
	// HostedStagingMaxBytes overrides the staged-byte budget for hosted
	// downloads. Non-positive uses the default budget.
	HostedStagingMaxBytes int64
}

func (d Deps) pageRuntime(ctx context.Context) *pagerender.Runtime {
	if d.PageRuntimeProvider != nil {
		return d.PageRuntimeProvider(ctx)
	}
	return d.PageRuntime
}

func (d Deps) emailPDFSubmitter() (func(context.Context, document.EmailPDFRequest) (document.EmailPDFJob, error), string) {
	if d.EmailPDFStatus != nil {
		return d.EmailPDFStatus()
	}
	return d.RequestEmailPDF, d.EmailPDFUnavailableReason
}

// Server is docbank's HTTP API: a huma-described /api/v1 surface plus a
// handful of plain http.Handler routes (health, ping, shutdown, web).
type Server struct {
	deps          Deps
	stopping      atomic.Bool
	handler       http.Handler
	api           huma.API
	auditPreviews *auditPreviewRegistry
	webSessions   *webSessionRegistry
	webDownloads  *webDownloadRegistry
	hostedStaging *hostedDownloadStaging
	snapshots     *querystore.QuerySnapshotService
	termReports   *reporting.ReportCache
	reportBudget  report.Budget
	requestLog    *requestLogger
	masterOwner   string

	stopPhotoEvents context.CancelFunc
	stopMissLog     func()
}

// newHumaConfig returns the Huma settings every Docbank API shares: its schema
// names, error body, and JSON codec.
func newHumaConfig() huma.Config {
	cfg := huma.DefaultConfig("docbank", version.Version)
	cfg.Components.Schemas = newAPISchemaRegistry()
	cfg.Components.Schemas.RegisterTypeAlias(reflect.TypeFor[huma.ErrorModel](), reflect.TypeFor[Error]())
	cfg.Transformers = append(cfg.Transformers, transformHumaError)
	jsonFormat := huma.Format{
		Marshal: func(w io.Writer, value any) error {
			return json.MarshalWrite(w, value)
		},
		Unmarshal: func(data []byte, value any) error {
			return json.Unmarshal(data, value)
		},
	}
	cfg.Formats = map[string]huma.Format{
		"application/json": jsonFormat,
		"json":             jsonFormat,
	}
	return cfg
}

// NewServer wires all routes and middleware onto a fresh mux. The handler
// is safe to mount under httptest; nothing here binds a socket.
func NewServer(d Deps) *Server {
	if d.Settings == nil {
		d.Settings = NewLiveSettings(d.Cfg)
	}
	if d.Cfg.Server.APIKey == "" {
		// A serving daemon always has an effective key (configured or
		// ephemeral; see cmd/docbank/daemon.go). An empty key here means
		// a caller forgot to set one — the one sanctioned exception is
		// OpenAPIYAML's offline document render, which supplies a
		// placeholder key precisely to avoid tripping this check.
		panic("api: NewServer requires a non-empty Cfg.Server.APIKey")
	}
	if d.Store != nil && d.VaultRoot == "" {
		panic("api: NewServer requires VaultRoot when serving a store")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.StartedAt.IsZero() {
		d.StartedAt = time.Now()
	}
	if d.MissLog == nil && d.Store != nil && d.VaultRoot != "" {
		// The miss log belongs to the server lifetime rather than a request.
		d.MissLog = NewMissLogService(context.Background(), d.VaultRoot, d.Cfg.MissLog, d.Logger)
	}
	mux := http.NewServeMux()
	cfg := newHumaConfig()
	// Every /api/v1 operation sits behind authMiddleware; the document-level
	// security requirement tells generated clients that credentials are
	// mandatory (either header form works, see the middleware).
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"apiKey": {Type: "apiKey", In: "header", Name: "X-Api-Key",
			Description: "The daemon's API key: configured `api_key`, or the " +
				"ephemeral per-run key published in the runtime record."},
		"bearer": {Type: "http", Scheme: "bearer",
			Description: "The same API key as a bearer token."},
	}
	cfg.Security = []map[string][]string{{"apiKey": {}}, {"bearer": {}}}
	humaAPI := humago.New(mux, cfg)
	// Middlewares bind at registration, so this precedes every route.
	humaAPI.UseMiddleware(rejectDeclaredOversizeBodies(humaAPI, d.Logger))
	masterOwner := randomSnapshotOwner()
	var snapshots *querystore.QuerySnapshotService
	if d.Store != nil {
		snapshots = querystore.NewQuerySnapshotService(d.Store.Query)
	}
	s := &Server{
		deps: d, api: humaAPI, auditPreviews: newAuditPreviewRegistry(),
		snapshots: snapshots, masterOwner: masterOwner,
		webDownloads:  newWebDownloadRegistry(d.VaultRoot),
		hostedStaging: newHostedDownloadStaging(d.HostedStagingDir, hostedDownloadMaxConcurrent, d.HostedStagingMaxBytes),
	}
	if d.MissLog != nil {
		// Periodic retention cleanup belongs to the server lifetime, not a request.
		s.stopMissLog = d.MissLog.StartPruner(context.Background(), missLogPruneInterval)
	}
	if d.Store != nil {
		s.reportBudget = report.NewBudget(report.DefaultBudgetBytes)
		s.termReports = reporting.NewReportCache(corestore.Now, s.reportBudget)
	}
	g := d.Gate
	if g == nil {
		g = NewOperationGate()
	}
	s.webSessions = newWebSessionRegistry(func(owner string) {
		if d.Exports != nil {
			d.Exports.CancelOwner(owner)
		}
		if s.snapshots != nil {
			s.snapshots.Revoke(owner)
		}
		if s.termReports != nil {
			s.termReports.Revoke(owner)
		}
		s.webDownloads.revokeOwner(owner)
		d.Processing.RevokeRedactionPreviews(owner)
		d.Processing.RevokeRecipientPackages(owner)
		if d.Store != nil {
			// Hidden unlocks are vault-wide, so ending any browser session locks Hidden.
			if err := d.Store.LockPhotoHidden(context.Background()); err != nil {
				d.Logger.Error("lock hidden photos after browser session ended", "error", err)
			}
			// The credential is already revoked and active streams interrupted.
			// Do not abandon its durable cancellation behind a maintenance barrier.
			ctx := context.Background()
			if err := g.MutateContext(ctx, func() error { return d.Store.RevokeExportOwner(ctx, owner) }); err != nil {
				d.Logger.Error("cancel revoked browser exports", "error", err)
			}
			if d.Exports != nil {
				if _, err := d.Exports.ReleaseBrowserExports(ctx, owner, 0); err != nil {
					d.Logger.Error("release revoked browser exports", "error", err)
				}
			}
			if err := g.MutateContext(ctx, func() error { return d.Store.RevokePackageImportOwner(ctx, owner) }); err != nil {
				d.Logger.Error("cancel revoked browser package imports", "error", err)
			}
		}
	})

	s.webSessions.login = newWebLoginPolicy(d)

	registerMissLogRoutes(humaAPI, d)
	registerReadRoutes(humaAPI, d) // Task 5 (stat-by-id lands in this task)
	zipEntries := newZIPDirectories(d.Blobs)
	registerZIPRoutes(humaAPI, d, zipEntries)
	registerCollectionRoutes(humaAPI, d, g)
	registerPeopleRebuildRoutes(humaAPI, d, g)
	registerCollectionQualityRoutes(humaAPI, d)
	registerDuplicateRoutes(humaAPI, d)
	cursorService := newDocumentQueryService(d)
	registerDocumentQueryRoute(humaAPI, cursorService)
	registerInfoRoute(humaAPI, d)
	registerKataRoutes(humaAPI, d, g)
	registerFormatRoutes(humaAPI, d)
	registerMutateRoutes(humaAPI, d, g) // Task 6
	registerOpsRoutes(humaAPI, d, g)    // Task 7
	registerStorageRegistryRoutes(humaAPI, d, g)
	registerStoragePlacementRoutes(humaAPI, d, g)
	registerBackupRoutes(humaAPI, d, g)
	registerSettingsRoutes(humaAPI, d)
	registerJobRoutes(humaAPI, d)
	registerWatchRoutes(humaAPI, d)
	registerHostedProviderRoutes(mux, d)
	if d.Hosted != nil {
		mux.Handle(hostedvault.Prefix+"/", hostedRouteHandler(d))
	}
	registerUploadRoute(mux, humaAPI, d, g)
	registerMailboxRoutes(mux, humaAPI, d, g)
	registerContentWriteRoute(mux, humaAPI, d, g)
	registerRedactionRoutes(mux, humaAPI, d)
	s.registerRedactionPreviews(mux)
	s.registerRecipientPackages(mux)
	registerContentRevertRoute(humaAPI, d, g)
	registerContentPruneRoute(humaAPI, d, g)
	registerProvenanceRoutes(humaAPI, d, g)
	registerSupersessionRoutes(humaAPI, d, g)
	registerTagRoutes(humaAPI, d, g)
	registerBatchTagRoutes(humaAPI, d, g)
	registerSavedQueryRoutes(humaAPI, d, g, s.snapshots)
	registerQueryCompileRoutes(humaAPI, d)
	registerRenditionTextRoutes(humaAPI, d, g)
	registerPageRoutes(humaAPI, d, g)
	registerExportRoutes(mux, humaAPI, d, g, s.snapshots, s.webDownloads, s.webSessions)
	registerWorkspaceQueryRoutes(humaAPI, d, s.snapshots)
	registerTermReportRoutes(humaAPI, d, g, s.termReports, s.webDownloads, s.webSessions)
	registerAuditRoutes(humaAPI, d, g, s.auditPreviews)
	registerProcessingRoutes(humaAPI, d)
	registerEmailRoutes(mux, humaAPI, d, g)
	registerTimelineRoutes(humaAPI, d, g)
	registerDocumentFactsRoutes(humaAPI, d)
	registerMediaRoutes(mux, humaAPI, d, g)
	registerPackageRoutes(mux, humaAPI, d, g, s.webDownloads, s.webSessions)
	registerBatesRoutes(mux, humaAPI, d, g, s.webDownloads, s.webSessions, cursorService)
	// Photo event streams belong to the server and end at Close.
	photoEventsContext, stopPhotoEvents := context.WithCancel(context.Background())
	s.stopPhotoEvents = stopPhotoEvents
	registerPhotoEvents(photoEventsContext, mux, humaAPI, d)
	registerChanges(photoEventsContext, mux, humaAPI, d)
	registerPhotoRoutes(humaAPI, d, g)
	registerPhotoFaceRoutes(humaAPI, d, g)
	registerPhotoFaceDecisionRoutes(humaAPI, d, g)
	registerPhotoRejectRoutes(humaAPI, d, g)
	registerPhotoAuthoredRoutes(humaAPI, d, g)
	registerPhotoSuggestionRoutes(humaAPI, d, g)
	registerPhotoHiddenRoutes(humaAPI, d, g)
	registerPhotoSetRoutes(humaAPI, d, g, s.snapshots)
	registerPhotoQueryRoutes(humaAPI, d, cursorService, g, snapshots)
	registerPhotoTimelineRoute(humaAPI, s.snapshots)
	registerPeopleRoutes(humaAPI, d, g)
	registerPhotoImportRoutes(humaAPI, d, g)
	registerPhotoCheckoutRoutes(humaAPI, d, g)
	clearLongRunningBodyReadDeadlines(humaAPI)
	markRevisionPreconditionsRequired(humaAPI)
	registerDaemonOpenAPI(humaAPI)
	s.registerHealth(mux)
	mux.Handle("GET "+kitPingPath, kitdaemon.NewPingHandler(kitdaemon.PingHandlerOptions{
		Service: "docbank", Version: version.Version, PID: os.Getpid(),
	}))
	s.registerChallenge(mux)
	s.registerKeyChallenge(mux)
	s.registerShutdown(mux)
	webLoginOrigin := ""
	if s.webSessions.login != nil {
		webLoginOrigin = s.webSessions.login.origin
	}
	registerWeb(mux, d.Cfg.Web.Enabled, d.WebURL, webLoginOrigin, d.Cfg.Web.BasePath, d.Cfg.Web.MapTiles, d.Logger)
	registerWebSession(mux, d.Cfg.Web.Enabled, webLaunchURL(d.WebURL, d.Cfg.Web.BasePath), s.webSessions, d.TelemetryCapture, d.Logger)
	registerWebSignIn(mux, s.webSessions)
	registerWebSignInOpenAPI(humaAPI)
	registerPhotoImportCheckpoint(mux, humaAPI, d)
	registerTelemetryEvents(mux, d.TelemetryCapture)
	registerPromoNotice(mux, d)
	registerWebUpload(mux, d.Cfg.Web.Enabled, d.WebURL, d, g, s.webSessions)
	registerOriginalDownload(humaAPI, d, s.webDownloads)
	registerWebDownload(mux, d.Cfg.Web.Enabled, d, s.webDownloads, s.hostedStaging, s.webSessions, s.termReports, zipEntries)

	queryHandler := photoHiddenMiddleware(http.Handler(mux))
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, zone := d.Settings.values(d.Cfg)
		queryHandler.ServeHTTP(w, r.WithContext(querystore.WithQueryDefaultTimezone(r.Context(), zone)))
	})
	h = authMiddleware(h, d.Cfg.Server.APIKey, s.webSessions, s.masterOwner)
	h = webHostMiddleware(h, s.webSessions.login)
	h = loopbackMiddleware(h)
	h = timeoutMiddleware(h)
	h = webBasePathMiddleware(h, d.Cfg.Web.BasePath)
	h = hostMiddleware(h, d.Cfg.Server, d.WebURL, s.webSessions.login.signInHosts())
	s.requestLog = newRequestLogger(d.Logger)
	h = recoverMiddleware(h, d.Logger)
	h = logMiddleware(h, s.requestLog)
	h = trackMiddleware(h, d.Tracker)
	s.handler = h
	return s
}

func randomSnapshotOwner() string {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("api: cannot generate query snapshot owner: " + err.Error())
	}
	return hex.EncodeToString(raw[:])
}

func (s *Server) Handler() http.Handler { return s.handler }

// LocalWebHandler wraps Handler so hosted-vault browser endpoints know the
// request arrived on the daemon's dedicated local web listener.
func (s *Server) LocalWebHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), localWebListenerContextKey{}, true)
		s.handler.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) API() huma.API { return s.api }

// Close revokes daemon-lifetime browser credentials and closes their
// hijacked upload connections. net/http shutdown does not own WebSockets, so
// Close also waits for their handlers and accepted processing jobs to release
// mutation and storage resources before returning.
func (s *Server) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		s.deps.Logger.Error("API shutdown did not drain", "err", err)
		// Owner revocation includes durable export and package-import
		// cancellation. Keep the store open until an already-started callback
		// has finished, even when the HTTP shutdown deadline has expired.
		if s.webSessions != nil {
			s.webSessions.waitRevocations()
		}
		if s.deps.Processing != nil {
			// Storage must remain open until cancelled providers finish cleanup,
			// even when the HTTP shutdown deadline has expired.
			_ = s.deps.Processing.Shutdown(context.Background())
		}
		if s.termReports != nil {
			_ = s.termReports.Shutdown(context.Background())
		}
	}
}

// Shutdown revokes browser credentials, closes every accepted upload
// connection, cancels processing, and waits for their executions to return.
func (s *Server) Shutdown(ctx context.Context) error {
	s.stopping.Store(true)
	if s.stopMissLog != nil {
		s.stopMissLog()
	}
	if s.stopPhotoEvents != nil {
		s.stopPhotoEvents()
	}
	if s.deps.Processing != nil {
		s.deps.Processing.Stop()
	}
	if s.webDownloads != nil {
		s.webDownloads.revokeOwner("master")
		s.webDownloads.revokeOwner(s.masterOwner)
	}
	if s.snapshots != nil {
		s.snapshots.Stop()
	}
	if s.termReports != nil {
		s.termReports.InvalidateAll()
	}
	sessionErr := s.webSessions.closeAll(ctx)
	if s.hostedStaging != nil {
		s.hostedStaging.close()
	}
	if s.deps.Processing != nil {
		sessionErr = errors.Join(sessionErr, s.deps.Processing.Shutdown(ctx))
	}
	if s.termReports != nil {
		sessionErr = errors.Join(sessionErr, s.termReports.Shutdown(ctx), s.reportBudget.Close())
	}
	if s.snapshots != nil {
		sessionErr = errors.Join(sessionErr, s.snapshots.Shutdown(ctx))
	}
	if s.requestLog != nil {
		s.requestLog.shutdown(ctx)
	}
	return sessionErr
}

// markRevisionPreconditionsRequired keeps Huma's runtime parser permissive
// enough for parseIfMatch to return Docbank's structured 428 response while
// making the actual wire requirement unambiguous to generated clients.
func markRevisionPreconditionsRequired(api huma.API) {
	for _, route := range []struct{ path, method string }{
		{"/api/v1/nodes/{id}", http.MethodPatch},
		{"/api/v1/collections/{id}/label", http.MethodPut},
		{"/api/v1/jobs/lanes/{lane}", http.MethodPut},
		{"/api/v1/nodes/{id}/trash", http.MethodPost},
		{"/api/v1/nodes/{id}/restore", http.MethodPost},
		{"/api/v1/nodes/{id}/verify", http.MethodPost},
		{"/api/v1/nodes/{id}/revert", http.MethodPost},
		{"/api/v1/nodes/{id}/versions/prune", http.MethodPost},
		{"/api/v1/nodes/{id}/provenance", http.MethodPost},
		{supersessionPath, http.MethodPut},
		{supersessionPath, http.MethodDelete},
		{"/api/v1/nodes/{id}/effective-window", http.MethodPut},
		{"/api/v1/nodes/{id}/effective-window", http.MethodDelete},
		{"/api/v1/nodes/{id}/tags/{tag_id}", http.MethodPut},
		{"/api/v1/nodes/{id}/tags/{tag_id}", http.MethodDelete},
		{"/api/v1/tags/{tag_id}", http.MethodPatch},
		{"/api/v1/tags/{tag_id}", http.MethodDelete},
		{"/api/v1/saved-queries/{saved_query_id}", http.MethodPatch},
		{"/api/v1/saved-queries/{saved_query_id}", http.MethodDelete},
		{"/api/v1/saved-queries/{saved_query_id}/runs", http.MethodPost},
		{"/api/v1/photos/assets/{asset_id}/files", http.MethodPost},
		{"/api/v1/photos/assets/{asset_id}/files/{file_id}", http.MethodDelete},
		{"/api/v1/photos/assets/{asset_id}/exclude", http.MethodPost},
		{"/api/v1/photos/assets/{asset_id}/hide", http.MethodPost},
		{"/api/v1/photos/assets/{asset_id}/unhide", http.MethodPost},
		{"/api/v1/photos/assets/{asset_id}/trash", http.MethodPost},
		{"/api/v1/photos/assets/{asset_id}/display", http.MethodPut},
		{"/api/v1/photos/albums/{set_id}", http.MethodPut},
		{"/api/v1/photos/albums/{set_id}", http.MethodDelete},
		{"/api/v1/photos/albums/{set_id}/cover", http.MethodPut},
		{"/api/v1/photos/albums/{set_id}/duplicate", http.MethodPost},
		{"/api/v1/photos/albums/{set_id}/members/add", http.MethodPost},
		{"/api/v1/photos/albums/{set_id}/members/remove", http.MethodPost},
		{"/api/v1/photos/settings", http.MethodPut},
		{"/api/v1/backup/schedule", http.MethodPut},
		{"/api/v1/people/by-id/{person_id}", http.MethodPatch},
		{"/api/v1/people/by-id/{person_id}/retire", http.MethodPost},
		{"/api/v1/people/by-id/{person_id}/merge", http.MethodPost},
		{"/api/v1/people/by-id/{person_id}/split", http.MethodPost},
	} {
		markDocumentedHeaderRequired(api, route.path, route.method, "If-Match")
	}
}

func markDocumentedHeaderRequired(api huma.API, path, method, header string) {
	item := api.OpenAPI().Paths[path]
	var operation *huma.Operation
	switch method {
	case http.MethodPost:
		operation = item.Post
	case http.MethodPut:
		operation = item.Put
	case http.MethodPatch:
		operation = item.Patch
	case http.MethodDelete:
		operation = item.Delete
	default:
		panic("unsupported documented header method " + method)
	}
	for index, parameter := range operation.Parameters {
		if parameter.In == "header" && parameter.Name == header {
			documentedParameter := *parameter
			documentedParameter.Required = true
			operation.Parameters[index] = &documentedParameter
			return
		}
	}
	panic("route lacks documented header " + header)
}

func (s *Server) registerHealth(mux *http.ServeMux) {
	type health struct {
		Status        string `json:"status"`
		Version       string `json:"version"`
		UptimeSeconds int64  `json:"uptime_seconds"`
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, health{
			Status: "ok", Version: version.Version,
			UptimeSeconds: int64(time.Since(s.deps.StartedAt).Seconds()),
		})
	})
}

// registerChallenge proves that the process answering public ping owns the
// owner-private runtime record. The token never crosses the socket: the client
// supplies a fresh nonce and verifies this HMAC before sending API credentials.
func (s *Server) registerChallenge(mux *http.ServeMux) {
	if s.deps.ShutdownToken == "" {
		return
	}
	mux.HandleFunc("GET "+config.DaemonChallengePath, func(w http.ResponseWriter, r *http.Request) {
		if isLocalWebListener(r.Context()) {
			http.NotFound(w, r)
			return
		}
		select {
		case <-s.deps.Stopping:
			s.stopping.Store(true)
		default:
		}
		if s.stopping.Load() {
			http.Error(w, "daemon stopping", http.StatusServiceUnavailable)
			return
		}
		nonce, err := hex.DecodeString(r.URL.Query().Get("nonce"))
		if err != nil || len(nonce) != config.DaemonAuthNonceBytes {
			writeError(w, NewError(http.StatusBadRequest, "invalid_challenge",
				"nonce must be 32 bytes encoded as hexadecimal"))
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Proof string `json:"proof"`
		}{Proof: config.DaemonAuthProof(s.deps.ShutdownToken, nonce)})
	})
}

// registerKeyChallenge lets a remote push client check that this endpoint
// holds the API key before the client sends that key or any document bytes.
// The proof is domain-separated from the key itself and from ownership proofs.
func (s *Server) registerKeyChallenge(mux *http.ServeMux) {
	mux.HandleFunc("GET "+config.DaemonKeyChallengePath, func(w http.ResponseWriter, r *http.Request) {
		nonce, err := hex.DecodeString(r.URL.Query().Get("nonce"))
		if err != nil || len(nonce) != config.DaemonAuthNonceBytes {
			writeError(w, NewError(http.StatusBadRequest, "invalid_challenge",
				"nonce must be 32 bytes encoded as hexadecimal"))
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Proof string `json:"proof"`
		}{Proof: config.DaemonKeyProof(s.deps.Cfg.Server.APIKey, nonce)})
	})
}

// registerShutdown adds the hidden token-gated endpoint daemon stop uses.
// Not in the OpenAPI document: it is lifecycle plumbing, not agent surface.
func (s *Server) registerShutdown(mux *http.ServeMux) {
	if s.deps.ShutdownToken == "" {
		return
	}
	mux.HandleFunc("POST /api/daemon/shutdown", func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Docbank-Daemon-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.deps.ShutdownToken)) != 1 {
			writeError(w, NewError(http.StatusUnauthorized, "unauthorized", "bad shutdown token"))
			return
		}
		s.stopping.Store(true)
		w.WriteHeader(http.StatusAccepted)
		if s.deps.Shutdown != nil {
			go s.deps.Shutdown(r.URL.Query().Get("restart") == "true")
		}
	})
}

// writeJSON encodes v as the response body with the given status code.
// Status and headers are already committed by the time Encode runs; every
// caller in this package passes a fixed, JSON-safe struct, so there is
// nothing actionable to do if encoding somehow fails.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v) //nolint:errchkjson // the status is already sent, so a failed body write has nowhere to go
}
