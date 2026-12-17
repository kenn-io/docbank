package api

import (
	"context"
	"crypto/subtle"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/hostedvault"
)

const requestTimeout = 60 * time.Second

type responseControllerContextKey struct{}

// processingPlansPath applies requestTimeout in its handler, because only the
// handler can tell whether the plan must stream a large audio source.
const processingPlansPath = "/api/v1/processing/plans"

// clearRequestReadDeadline removes Huma's request-body socket deadline once a
// handler commits to long-running work. Left in place, its expiry makes the
// connection's background read cancel the request.
func clearRequestReadDeadline(ctx context.Context) error {
	controller, ok := ctx.Value(responseControllerContextKey{}).(*http.ResponseController)
	if !ok {
		return errors.New("clearing request read deadline: response controller is unavailable")
	}
	if err := controller.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("clearing request read deadline: %w", err)
	}
	return nil
}

type authenticationContextKey struct{}
type remoteAddressContextKey struct{}
type workspaceSnapshotOwnerContextKey struct{}

func workspaceSnapshotOwner(ctx context.Context) (string, bool) {
	owner, ok := ctx.Value(workspaceSnapshotOwnerContextKey{}).(string)
	return owner, ok && owner != ""
}

func browserSessionRequest(ctx context.Context) bool {
	authentication, _ := ctx.Value(authenticationContextKey{}).(string)
	return authentication == "browser"
}

// timeout-exempt: long-running maintenance, integrity reads, bulk ingest, and
// export preparation.
func timeoutExempt(method, path string) bool {
	if path == redactionPreviewsPath && method == http.MethodPost {
		return true
	}
	if strings.HasPrefix(path, redactionPreviewsPath+"/") && method == http.MethodGet && (strings.Contains(path, "/pages/") || strings.HasSuffix(path, "/text") || strings.HasSuffix(path, "/bundle")) {
		return true
	}
	if method == http.MethodGet && (path == photoEventsPath || path == changesPath) || packageContainerTimeoutExempt(method, path) {
		return true
	}
	switch path {
	case "/api/v1/redaction/render":
		return method == http.MethodPost
	case "/api/v1/push/uploads":
		return method == http.MethodPost
	case "/api/v1/ingest", "/api/v1/ingest/stream", "/api/v1/ingest/preflight", "/api/v1/packages/preflights", "/api/v1/packages/exports", "/api/v1/gc", "/api/v1/verify", "/api/v1/audit/verify", "/api/v1/trash/empty",
		"/api/v1/processing/jobs", "/api/v1/processing/local/setup", "/api/v1/processing/faces/setup", "/api/v1/derivatives/purge-jobs",
		"/api/v1/exports/sources", "/api/v1/exports/plans", "/api/v1/bates/allocations", "/api/v1/bates/exports",
		"/api/v1/storage/pack", "/api/v1/storage/repack", "/api/v1/uploads",
		"/api/v1/backup/snapshots", "/api/v1/backup/snapshots/stream",
		"/api/v1/backup/forget", "/api/v1/backup/prune", "/api/v1/backup/claim",
		"/api/v1/backup/verify", "/api/v1/backup/verify/stream",
		"/api/v1/backup/restore", "/api/v1/backup/restore/stream",
		webDownloadPreparePath, webDownloadFilePath, webUploadSocketPath:
		return true
	}
	if strings.HasPrefix(path, "/api/v1/mailbox/") {
		return mailboxTimeoutExempt(method, path)
	}
	if method == http.MethodGet {
		if rest, ok := strings.CutPrefix(path, "/api/v1/search-exports/"); ok {
			id, format, found := strings.Cut(rest, "/")
			return found && id != "" && (format == "csv" || format == "bundle")
		}
	}
	if method == http.MethodPost {
		if rest, ok := strings.CutPrefix(path, "/api/v1/photos/checkouts/"); ok {
			id, action, found := strings.Cut(rest, "/")
			if found && (id == "{id}" || validPageJobPathID(id)) && (action == "scan" || action == "rebind" || action == "commit") {
				return true
			}
		}
		if path == "/api/v1/photos/rejects/trash" || path == "/api/v1/photos/rejects/preflight" {
			return true
		}
		if id, ok := strings.CutPrefix(path, "/api/v1/exports/jobs/"); ok {
			if id, ok := strings.CutSuffix(id, "/download"); ok && (id == "{id}" || validPageJobPathID(id)) {
				return true
			}
		}
	}
	if rest, ok := strings.CutPrefix(path, "/api/v1/bates/exports/"); ok {
		id, action, found := strings.Cut(rest, "/")
		if found && (id == "{id}" || validPageJobPathID(id)) &&
			(method == http.MethodGet && action == "content" || method == http.MethodPost && action == "download") {
			return true
		}
	}
	if strings.HasPrefix(path, "/api/v1/nodes/") &&
		(strings.HasSuffix(path, "/verify") || strings.HasSuffix(path, "/content")) {
		return true
	}
	if strings.HasPrefix(path, "/api/v1/exports/sources/") && strings.HasSuffix(path, "/seal") {
		return true
	}
	return strings.HasPrefix(path, "/api/v1/renditions/") ||
		(strings.HasPrefix(path, "/api/v1/versions/") && strings.HasSuffix(path, "/content")) ||
		isEmailPartPath(path)
}

func packageContainerTimeoutExempt(method, path string) bool {
	path, ok := strings.CutPrefix(path, "/api/v1/packages/containers/")
	if !ok {
		return false
	}
	parts := strings.Split(path, "/")
	return len(parts) == 2 && parts[0] != "" && method == http.MethodPost && (parts[1] == "seal" || parts[1] == "preflight") ||
		len(parts) == 3 && parts[0] != "" && method == http.MethodPut && parts[1] == "chunks" && parts[2] != ""
}

// Split before unescaping so IDs containing an encoded slash remain one segment,
// as they do in ServeMux routing. OpenAPI template paths use the same matcher.
func mailboxTimeoutExempt(method, path string) bool {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, part := range parts {
		var err error
		parts[i], err = url.PathUnescape(part)
		if err != nil {
			return false
		}
	}
	if len(parts) < 4 || parts[0] != "api" || parts[1] != "v1" || parts[2] != "mailbox" {
		return false
	}
	parts = parts[3:]
	switch len(parts) {
	case 1:
		return method == http.MethodPost && parts[0] == "transfers"
	case 3:
		return parts[1] != "" &&
			((method == http.MethodPost && parts[0] == "containers" && parts[2] == "seal") ||
				(method == http.MethodGet && parts[0] == "jobs" && parts[2] == "events"))
	case 4:
		return method == http.MethodPut && parts[0] == "containers" && parts[1] != "" && parts[2] == "chunks" && parts[3] != ""
	}
	return false
}

func timeoutExemptRequest(r *http.Request) bool {
	if rest, ok := hostedvault.APIPath(r.URL.Path); ok {
		// A hosted vault request may run as long as the same request to the
		// daemon's own vault.
		native := r.Clone(r.Context())
		native.URL.Path, native.URL.RawPath = rest, ""
		return timeoutExemptRequest(native)
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/mailbox/") {
		return mailboxTimeoutExempt(r.Method, r.URL.EscapedPath())
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/packages/containers/") {
		return packageContainerTimeoutExempt(r.Method, r.URL.EscapedPath())
	}
	if timeoutExempt(r.Method, r.URL.Path) {
		return true
	}
	if r.Method != http.MethodPost {
		return false
	}
	if r.URL.Path == "/api/v1/media/sources" {
		return true
	}
	if rest, found := strings.CutPrefix(r.URL.Path, "/api/v1/media/sources/"); found {
		sourceID, action, _ := strings.Cut(rest, "/")
		return sourceID != "" && (action == "artifacts" || action == "retry")
	}
	rest, found := strings.CutPrefix(r.URL.Path, "/api/v1/versions/")
	if !found {
		return false
	}
	segments := strings.Split(rest, "/")
	return len(segments) == 2 && segments[0] != "" && segments[1] == "email"
}

func isEmailPartPath(path string) bool {
	rest, found := strings.CutPrefix(path, "/api/v1/versions/")
	if !found {
		return false
	}
	segments := strings.Split(rest, "/")
	return len(segments) == 7 && segments[0] != "" && segments[1] == "email" &&
		segments[2] == "generations" && segments[3] != "" && segments[4] == "parts" &&
		segments[5] != "" && segments[6] != ""
}

// clearLongRunningBodyReadDeadlines keeps Huma's request-body deadline in
// lockstep with Docbank's handler timeout policy. Retaining that five-second
// socket deadline after decoding can only cancel valid long-running handler
// work.
func clearLongRunningBodyReadDeadlines(api huma.API) {
	for path, item := range api.OpenAPI().Paths {
		for _, operation := range []*huma.Operation{
			item.Get, item.Put, item.Post, item.Delete,
			item.Options, item.Head, item.Patch, item.Trace,
		} {
			if operation != nil && timeoutExempt(operation.Method, path) {
				operation.BodyReadTimeout = -1
			}
		}
	}
}

// rejectDeclaredOversizeBodies answers 413 from Content-Length before Huma
// reads the body. Huma enforces MaxBodyBytes only by reading up to the limit
// under its five-second body-read deadline, so a declared-oversize body sent
// slowly drew 408 after the server had read it in full.
func rejectDeclaredOversizeBodies(api huma.API, logger *slog.Logger) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		limit := ctx.Operation().MaxBodyBytes
		r, _ := humago.Unwrap(ctx)
		if limit <= 0 || r.ContentLength <= limit {
			next(ctx)
			return
		}
		if err := huma.WriteErr(api, ctx, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body is too large limit=%d bytes", limit)); err != nil {
			logger.Debug("write oversize body rejection", "path", r.URL.Path, "error", err)
		}
	}
}

// auth-exempt: discovery, credential-free ownership proof, docs, and static
// web assets carry no vault data. Everything else requires the key —
// the daemon always has one; see NewServer.
func authExempt(path string) bool {
	if slices.Contains(documentPages, path) {
		return true
	}
	if isPhotoAlbumPage(path) || isPhotoMapPage(path) || isHostedVaultPage(path) {
		return true
	}
	switch path {
	case webAuthPath, webLoginPath, "/", "/photos", "/photos/hidden", "/photos/map", "/photos/people", "/health", kitPingPath, config.DaemonChallengePath, config.DaemonKeyChallengePath,
		webDownloadFilePath, webUploadSocketPath:
		return true
	}
	return strings.HasPrefix(path, "/docs") ||
		strings.HasPrefix(path, "/openapi") ||
		strings.HasPrefix(path, "/schemas") ||
		strings.HasPrefix(path, "/assets/")
}

func writeError(w http.ResponseWriter, e *Error) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(e.Status)
	// Status and headers are already committed; there is nothing left to do
	// if encoding this fixed-shape struct somehow fails.
	_ = json.MarshalWrite(w, e)
}

// Both server constructors require a nonempty master key. Named keys share
// its authority and workspace owner, differing only in request attribution.
func authMiddleware(next http.Handler, server config.ServerConfig, sessions *webSessionRegistry, masterOwner string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, facts := versionFactsPath(r.URL.Path); facts {
			setHiddenReadCacheHeaders(w)
		}
		if authExempt(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		got := r.Header.Get("X-Api-Key")
		if got == "" {
			got = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		master := subtle.ConstantTimeCompare([]byte(got), []byte(server.APIKey)) == 1
		var client string
		if !master {
			client = server.ClientName(got)
		}
		if master || client != "" {
			if log, ok := r.Context().Value(requestLogContextKey{}).(*requestLogClient); ok {
				log.name = client
			}
			ctx := context.WithValue(r.Context(), authenticationContextKey{}, "master")
			ctx = context.WithValue(ctx, workspaceSnapshotOwnerContextKey{}, masterOwner)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		webToken := r.Header.Get(WebSessionHeader)
		if owner, sessionCtx, ok := sessions.authenticate(webToken); sessions != nil && ok {
			if !sessions.authorizeBrowser(r, webToken) {
				writeError(w, NewError(http.StatusForbidden, "web_browser", "browser cookie, Host or Origin rejected"))
				return
			}
			if !webSessionRequestAllowed(r) {
				writeError(w, NewError(http.StatusForbidden, "web_session_read_only",
					"browser sessions cannot use this endpoint"))
				return
			}
			ctx, cancel := context.WithCancel(r.Context())
			stop := context.AfterFunc(sessionCtx, cancel)
			defer stop()
			defer cancel()
			ctx = context.WithValue(ctx, authenticationContextKey{}, "browser")
			ctx = context.WithValue(ctx, browserSessionLoginContextKey{}, sessions.isLoginSession(webToken))
			ctx = context.WithValue(ctx, workspaceSnapshotOwnerContextKey{}, owner)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		writeError(w, NewError(http.StatusUnauthorized, "unauthorized",
			"missing or invalid API key or browser session"))
	})
}

// loopbackMiddleware fences endpoints that grant local-filesystem
// capability (ingest and package preflight) to loopback peers, regardless of
// bind address or key.
func loopbackMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), remoteAddressContextKey{}, r.RemoteAddr))
		if r.Method == http.MethodPost && isServerPathIngestRoute(r.URL.Path) && !isLoopbackRemote(r.RemoteAddr) {
			message := "server-side path ingest is loopback-only; remote clients use POST /api/v1/uploads"
			if r.URL.Path == "/api/v1/photos/checkouts" || strings.HasPrefix(r.URL.Path, "/api/v1/photos/checkouts/") && strings.HasSuffix(r.URL.Path, "/rebind") {
				message = "photo checkout folder binding is loopback-only; run this command on the daemon's computer"
			}
			writeError(w, NewError(http.StatusForbidden, "loopback_only",
				message))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isServerPathIngestRoute(path string) bool {
	return path == "/api/v1/ingest" || path == "/api/v1/ingest/stream" || path == "/api/v1/ingest/preflight" ||
		path == "/api/v1/packages/preflights" || path == "/api/v1/photos/imports" || path == "/api/v1/photos/checkouts" || strings.HasPrefix(path, "/api/v1/photos/checkouts/") && strings.HasSuffix(path, "/rebind")
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackContext(ctx context.Context) bool {
	remoteAddr, _ := ctx.Value(remoteAddressContextKey{}).(string)
	return isLoopbackRemote(remoteAddr)
}

func timeoutMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && (r.URL.Path == redactionPublicationsPath || r.URL.Path == recipientPackagesPath) {
			ctx, cancel := redactionPublicationContext(w, r)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if timeoutExemptRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		if r.Method == http.MethodPost {
			switch r.URL.Path {
			case processingPlansPath, kataCitePath, kataContextPath, "/api/v1/redaction/prepare", "/api/v1/redaction/resolve", "/api/v1/redaction/reservations":
				ctx = context.WithValue(ctx, responseControllerContextKey{}, http.NewResponseController(w))
			}
			if r.URL.Path == processingPlansPath {
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func trackMiddleware(next http.Handler, t *ActivityTracker) http.Handler {
	if t == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Begin()
		defer t.End()
		next.ServeHTTP(w, r)
	})
}

const maxPendingRequestLogs = 256

// Auth runs inside logMiddleware, so it cannot pass a derived context back
// to the logger. Only the verified name crosses this request-local boundary.
type requestLogContextKey struct{}
type requestLogClient struct{ name string }

type requestLogEntry struct {
	when     time.Time
	method   string
	path     string
	remote   string
	client   string
	duration time.Duration
}

// requestLogger decouples HTTP access logging from ServeHTTP so a backpressured
// log sink (such as a full stderr pipe or slow log rotation) cannot delay
// net/http's finishRequest flush of buffered responses.
type requestLogger struct {
	logger  *slog.Logger
	mu      sync.Mutex
	buf     []requestLogEntry
	head    int
	count   int
	dropped int64
	active  bool
	closed  bool
	done    chan struct{}
}

func newRequestLogger(logger *slog.Logger) *requestLogger {
	return &requestLogger{logger: logger}
}

func (l *requestLogger) enabled(ctx context.Context) bool {
	return l != nil && l.logger.Enabled(ctx, slog.LevelInfo)
}

func (l *requestLogger) enqueue(entry requestLogEntry) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	if l.buf == nil {
		l.buf = make([]requestLogEntry, maxPendingRequestLogs)
	}
	if l.count >= len(l.buf) {
		l.dropped++
		l.mu.Unlock()
		return
	}
	l.buf[(l.head+l.count)%len(l.buf)] = entry
	l.count++
	if !l.active {
		l.active = true
		l.done = make(chan struct{})
		go l.drain()
	}
	l.mu.Unlock()
}

func (l *requestLogger) drain() {
	// Owner lifetime outlives individual HTTP requests.
	ctx := context.Background()
	for {
		l.mu.Lock()
		if l.count == 0 && l.dropped == 0 {
			l.active = false
			close(l.done)
			l.mu.Unlock()
			return
		}
		var (
			hasEntry bool
			entry    requestLogEntry
			dropped  int64
		)
		if l.count > 0 {
			entry = l.buf[l.head]
			l.buf[l.head] = requestLogEntry{}
			l.head = (l.head + 1) % len(l.buf)
			l.count--
			hasEntry = true
		} else {
			dropped = l.dropped
			l.dropped = 0
		}
		l.mu.Unlock()
		if hasEntry {
			rec := slog.NewRecord(entry.when, slog.LevelInfo, "request", 0)
			rec.AddAttrs(
				slog.String("method", entry.method),
				slog.String("path", entry.path),
				slog.String("remote", entry.remote),
				slog.Duration("duration", entry.duration),
			)
			if entry.client != "" {
				rec.AddAttrs(slog.String("client", entry.client))
			}
			_ = l.logger.Handler().Handle(ctx, rec)
		} else if dropped > 0 {
			l.logger.WarnContext(ctx, "request log queue full; dropped request logs", "dropped", dropped)
		}
	}
}

func (l *requestLogger) shutdown(ctx context.Context) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.closed = true
	if !l.active {
		l.mu.Unlock()
		return
	}
	done := l.done
	l.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func logMiddleware(next http.Handler, logger *requestLogger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		client := &requestLogClient{}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestLogContextKey{}, client)))
		if !logger.enabled(r.Context()) {
			return
		}
		now := time.Now()
		logger.enqueue(requestLogEntry{
			when:     now,
			method:   r.Method,
			path:     r.URL.Path,
			remote:   r.RemoteAddr,
			client:   client.name,
			duration: now.Sub(start),
		})
	})
}

func recoverMiddleware(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(v)
				}
				logger.Error("panic in handler", "path", r.URL.Path, "panic", v)
				writeError(w, NewError(http.StatusInternalServerError, "internal", "internal server error"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// hostMiddleware rejects unconfigured authorities before authentication. The
// daemon's dedicated browser origin remains available to local web sessions,
// and signInHosts admits the configured browser sign-in authorities.
func hostMiddleware(next http.Handler, cfg config.ServerConfig, webURL string, signInHosts []string) http.Handler {
	hosts := append(append([]string(nil), cfg.AllowedHosts...), signInHosts...)
	if web, err := url.Parse(webURL); err == nil && web.Host != "" {
		hosts = append(hosts, web.Host)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !config.HTTPAuthorityAllowed(r.Host, cfg.BindAddr, hosts) {
			writeError(w, NewError(http.StatusForbidden, "host_forbidden", "request Host is not configured"))
			return
		}
		next.ServeHTTP(w, r)
	})
}
