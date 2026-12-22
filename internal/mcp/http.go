package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
)

const (
	maxHTTPRequestBytes      = 1 << 20
	maxHTTPHeaderBytes       = 32 << 10
	maxHTTPHeaderFields      = 128
	maxHTTPBearerBytes       = 4096
	maxHTTPResponseBytes     = maxToolResponseBytes + 64<<10
	httpResponseTooLargeBody = "MCP response too large\n"

	defaultHTTPConcurrentRequests = 32
	defaultHTTPRequestTimeout     = 2 * time.Minute
	defaultHTTPShutdownTimeout    = 10 * time.Second
)

var (
	errHTTPConfiguration    = errors.New("invalid MCP HTTP configuration")
	errHTTPResponseTooLarge = errors.New("MCP HTTP response exceeds the configured limit")
)

// httpLimits bounds every resource controlled by an inbound MCP HTTP request.
// Zero fields receive the package defaults.
type httpLimits struct {
	MaxRequestBytes       int
	MaxHeaderBytes        int
	MaxHeaderFields       int
	MaxConcurrentRequests int
	MaxResponseBytes      int
	RequestTimeout        time.Duration
}

// HTTPOptions configures the authenticated stateless HTTP boundary. The bearer
// value must already have been resolved from the named config binding.
type HTTPOptions struct {
	BearerToken  string
	AllowedHosts []string
	PublicOrigin string
	Logger       *slog.Logger
	listenHost   string
	limits       httpLimits
}

// ValidateHTTPListenAddress requires an explicit IP and port. Authentication
// is mandatory for every listener; choosing a network IP opts into plain HTTP.
func ValidateHTTPListenAddress(address string) error {
	host, portText, err := net.SplitHostPort(address)
	if err != nil || host == "" || portText == "" {
		return errors.New("MCP HTTP listen address must be an explicit IP and port")
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" {
		return errors.New("MCP HTTP listen address must use an explicit IP")
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return errors.New("MCP HTTP listen address has an invalid port")
	}
	_ = port // Port zero remains useful for explicitly requested test listeners.
	return nil
}

// HTTPTransportHandler wraps the official stateless SDK handler in Docbank's
// local origin, authentication, resource, cancellation, and telemetry gates.
func (server *Server) HTTPTransportHandler(options HTTPOptions) (http.Handler, error) {
	if server == nil {
		return nil, errHTTPConfiguration
	}
	// SDK diagnostics can contain transport internals. Docbank owns the stable,
	// redacted telemetry outside this handler instead.
	// The outer guard owns explicit Host validation, including Docker service
	// names on loopback connections. Keep the public protocol handler protected.
	inner := server.httpHandler(true)
	protected, err := wrapHTTPTransport(inner, options, http.HandlerFunc(server.relayOriginalDownload))
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/icon.png", "/favicon.ico":
			serveIcon(w, r)
		default:
			protected.ServeHTTP(w, r)
		}
	}), nil
}

// prepareHTTP binds one opaque credential-exclusion policy to the daemon lease
// before acquiring the initial ownership-proven client. Every later lease
// acquisition and replacement remains subject to the same policy.
func (server *Server) prepareHTTP(ctx context.Context, bearer string) error {
	if server == nil || !ValidHTTPBearerToken(bearer) {
		return errHTTPConfiguration
	}
	policy := daemonconn.NewAPIKeyExclusionPolicy(bearer)
	if err := server.daemon.bindAPIKeyExclusion(policy); err != nil {
		return err
	}
	// A daemon that hosts MCP itself checks its named keys at startup.
	if server.daemon.suppliedConnection == nil {
		server.daemon.refuseAcceptedKey(bearer)
	}
	_, err := server.daemon.acquire(ctx)
	return err
}

func wrapHTTPTransport(inner http.Handler, options HTTPOptions, originalDownload http.Handler) (http.Handler, error) {
	if inner == nil || !ValidHTTPBearerToken(options.BearerToken) {
		return nil, errHTTPConfiguration
	}
	if err := config.ValidateAllowedHosts(options.AllowedHosts); err != nil {
		return nil, err
	}
	publicOrigin := ""
	if options.PublicOrigin != "" {
		var err error
		publicOrigin, err = config.CanonicalWebOrigin(options.PublicOrigin)
		if err != nil {
			return nil, err
		}
	}
	limits, err := normalizeHTTPLimits(options.limits)
	if err != nil {
		return nil, err
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	guard := &httpTransportGuard{
		inner: inner, tokenHash: sha256.Sum256([]byte(options.BearerToken)),
		logger: logger, limits: limits,
		listenHost: options.listenHost, allowedHosts: append([]string(nil), options.AllowedHosts...),
		publicOrigin: publicOrigin, originalDownload: originalDownload,
	}
	return guard, nil
}

// ValidHTTPBearerToken accepts a bounded bearer value without whitespace or controls.
func ValidHTTPBearerToken(token string) bool {
	if token == "" || len(token) > maxHTTPBearerBytes {
		return false
	}
	for _, value := range []byte(token) {
		if value <= ' ' || value == 0x7f {
			return false
		}
	}
	return true
}

func normalizeHTTPLimits(limits httpLimits) (httpLimits, error) {
	defaults := httpLimits{
		MaxRequestBytes: maxHTTPRequestBytes, MaxHeaderBytes: maxHTTPHeaderBytes,
		MaxHeaderFields: maxHTTPHeaderFields, MaxConcurrentRequests: defaultHTTPConcurrentRequests,
		MaxResponseBytes: maxHTTPResponseBytes, RequestTimeout: defaultHTTPRequestTimeout,
	}
	if limits.MaxRequestBytes == 0 {
		limits.MaxRequestBytes = defaults.MaxRequestBytes
	}
	if limits.MaxHeaderBytes == 0 {
		limits.MaxHeaderBytes = defaults.MaxHeaderBytes
	}
	if limits.MaxHeaderFields == 0 {
		limits.MaxHeaderFields = defaults.MaxHeaderFields
	}
	if limits.MaxConcurrentRequests == 0 {
		limits.MaxConcurrentRequests = defaults.MaxConcurrentRequests
	}
	if limits.MaxResponseBytes == 0 {
		limits.MaxResponseBytes = defaults.MaxResponseBytes
	}
	if limits.RequestTimeout == 0 {
		limits.RequestTimeout = defaults.RequestTimeout
	}
	if limits.MaxRequestBytes < 1 || limits.MaxRequestBytes > maxHTTPRequestBytes ||
		limits.MaxHeaderBytes < 1 || limits.MaxHeaderBytes > maxHTTPHeaderBytes ||
		limits.MaxHeaderFields < 1 || limits.MaxHeaderFields > maxHTTPHeaderFields ||
		limits.MaxConcurrentRequests < 1 ||
		limits.MaxResponseBytes < len(httpResponseTooLargeBody) ||
		limits.MaxResponseBytes > maxHTTPResponseBytes ||
		limits.RequestTimeout < time.Millisecond || limits.RequestTimeout > 5*time.Minute {
		return httpLimits{}, errHTTPConfiguration
	}
	return limits, nil
}

type httpTransportGuard struct {
	listenHost       string
	publicOrigin     string
	allowedHosts     []string
	inner            http.Handler
	originalDownload http.Handler
	tokenHash        [sha256.Size]byte
	logger           *slog.Logger
	limits           httpLimits

	activityMu      sync.Mutex
	activeTotal     int
	activeDownloads int
}

func (guard *httpTransportGuard) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	started := time.Now()
	observed := &observedResponseWriter{ResponseWriter: response}
	observed.Header().Set("Cache-Control", "no-store")
	errorCode := "ok"
	defer func() {
		guard.logger.Info("MCP HTTP request",
			"request_count", 1,
			"latency_ms", time.Since(started).Milliseconds(),
			"response_bytes", observed.bytes,
			"error_code", errorCode,
		)
	}()

	if !headersWithin(request.Header, guard.limits.MaxHeaderFields, guard.limits.MaxHeaderBytes) {
		errorCode = "headers_too_large"
		http.Error(observed, "request headers too large", http.StatusRequestHeaderFieldsTooLarge)
		return
	}
	origin, ok := guard.validatedOrigin(request)
	if !ok {
		errorCode = "origin_forbidden"
		http.Error(observed, "forbidden origin", http.StatusForbidden)
		return
	}
	if request.URL.Path == OriginalDownloadPath {
		if request.Method != http.MethodGet {
			errorCode = "method_not_allowed"
			observed.Header().Set("Allow", http.MethodGet)
			http.Error(observed, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		errorCode = guard.serveOriginalDownload(observed, request)
		return
	}
	request = request.WithContext(context.WithValue(request.Context(), validatedMCPOriginKey{}, origin))
	if request.Method != http.MethodPost {
		errorCode = "method_not_allowed"
		observed.Header().Set("Allow", http.MethodPost)
		http.Error(observed, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if headerPresent(request.Header, "Mcp-Session-Id") || headerPresent(request.Header, "Last-Event-ID") {
		errorCode = "state_not_supported"
		http.Error(observed, "HTTP sessions and resumption are not supported", http.StatusBadRequest)
		return
	}
	if !guard.authenticated(request.Header) {
		errorCode = "unauthorized"
		observed.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(observed, "unauthorized", http.StatusUnauthorized)
		return
	}
	if request.ContentLength > int64(guard.limits.MaxRequestBytes) {
		errorCode = "request_too_large"
		http.Error(observed, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !guard.acquire() {
		errorCode = "activity_limited"
		http.Error(observed, "too many active requests", http.StatusTooManyRequests)
		return
	}
	defer guard.release()

	deadline := time.Now().Add(guard.limits.RequestTimeout)
	controller := http.NewResponseController(response)
	readDeadlineSet, err := setHTTPDeadline(controller.SetReadDeadline, deadline)
	if err != nil {
		errorCode = "transport_failure"
		http.Error(observed, "request transport unavailable", http.StatusInternalServerError)
		return
	}
	writeDeadlineSet, err := setHTTPDeadline(controller.SetWriteDeadline, deadline)
	if err != nil {
		if readDeadlineSet {
			_ = controller.SetReadDeadline(time.Time{})
		}
		errorCode = "transport_failure"
		http.Error(observed, "request transport unavailable", http.StatusInternalServerError)
		return
	}
	defer func() {
		if readDeadlineSet {
			_ = controller.SetReadDeadline(time.Time{})
		}
		if writeDeadlineSet {
			_ = controller.SetWriteDeadline(time.Time{})
		}
	}()

	ctx, cancel := context.WithDeadline(request.Context(), deadline)
	defer cancel()
	request = request.WithContext(ctx)
	request.Body = http.MaxBytesReader(observed, request.Body, int64(guard.limits.MaxRequestBytes))
	bounded := &boundedResponseWriter{
		ResponseWriter: observed, limit: guard.limits.MaxResponseBytes, cancel: cancel,
	}
	guard.inner.ServeHTTP(bounded, request)
	writeErr := bounded.finish()
	if bounded.exceeded {
		errorCode = "response_too_large"
	} else if ctx.Err() != nil || writeErr != nil {
		errorCode = "request_cancelled"
	} else if observed.status >= http.StatusBadRequest {
		errorCode = stableHTTPStatusCode(observed.status)
	}
}

func setHTTPDeadline(set func(time.Time) error, deadline time.Time) (bool, error) {
	err := set(deadline)
	if errors.Is(err, http.ErrNotSupported) {
		return false, nil
	}
	return err == nil, err
}

func headerPresent(header http.Header, key string) bool {
	for name := range header {
		if strings.EqualFold(name, key) {
			return true
		}
	}
	return false
}

func headersWithin(header http.Header, maxFields, maxBytes int) bool {
	fields := 0
	total := 0
	for name, values := range header {
		fields += len(values)
		total += len(name)
		for _, value := range values {
			total += len(value)
		}
		if fields > maxFields || total > maxBytes {
			return false
		}
	}
	return true
}

func (guard *httpTransportGuard) validatedOrigin(request *http.Request) (string, bool) {
	scheme := "http"
	if request.TLS != nil {
		scheme = "https"
	}
	origin := scheme + "://" + request.Host
	publicMatch := false
	if guard.publicOrigin != "" {
		public, _ := url.Parse(guard.publicOrigin)
		candidate, err := config.CanonicalWebOrigin(public.Scheme + "://" + request.Host)
		publicMatch = err == nil && candidate == guard.publicOrigin
		if publicMatch {
			origin = guard.publicOrigin
		}
	}
	if !publicMatch && !config.HTTPAuthorityAllowed(request.Host, guard.listenHost, guard.allowedHosts) {
		return "", false
	}
	values := request.Header.Values("Origin")
	if len(values) == 0 {
		return origin, true
	}
	if len(values) != 1 {
		return "", false
	}
	if publicMatch {
		requested, err := config.CanonicalWebOrigin(values[0])
		return origin, err == nil && requested == origin
	}
	requested, err := url.Parse(values[0])
	return origin, err == nil && requested.Scheme == scheme && requested.User == nil &&
		requested.Host != "" && requested.Path == "" && requested.RawPath == "" && requested.RawQuery == "" &&
		!requested.ForceQuery && requested.Fragment == "" && requested.Opaque == "" && !strings.Contains(values[0], "#") &&
		config.SameHTTPAuthority(requested.Host, request.Host)
}

func (guard *httpTransportGuard) authenticated(header http.Header) bool {
	values := header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	candidate, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok || !ValidHTTPBearerToken(candidate) {
		return false
	}
	candidateHash := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(candidateHash[:], guard.tokenHash[:]) == 1
}

func (guard *httpTransportGuard) serveOriginalDownload(w *observedResponseWriter, r *http.Request) string {
	tickets := r.URL.Query()["ticket"]
	if len(tickets) != 1 {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"title":"Not Found","status":404,"detail":"the browser download is missing, expired, or already used","code":"download_not_found"}`)
		return "not_found"
	}
	guard.activityMu.Lock()
	if guard.activeDownloads >= guard.limits.MaxConcurrentRequests {
		guard.activityMu.Unlock()
		http.Error(w, "too many active downloads", http.StatusTooManyRequests)
		return "activity_limited"
	}
	guard.activeDownloads++
	guard.activityMu.Unlock()
	defer func() {
		guard.activityMu.Lock()
		guard.activeDownloads--
		guard.activityMu.Unlock()
	}()
	guard.originalDownload.ServeHTTP(&downloadResponseWriter{ResponseWriter: w}, r)
	if r.Context().Err() != nil {
		return "request_cancelled"
	}
	if w.status >= http.StatusBadRequest {
		return stableHTTPStatusCode(w.status)
	}
	return "ok"
}

func (guard *httpTransportGuard) acquire() bool {
	guard.activityMu.Lock()
	defer guard.activityMu.Unlock()
	if guard.activeTotal >= guard.limits.MaxConcurrentRequests {
		return false
	}
	guard.activeTotal++
	return true
}

func (guard *httpTransportGuard) release() {
	guard.activityMu.Lock()
	defer guard.activityMu.Unlock()
	guard.activeTotal--
}

func stableHTTPStatusCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "activity_limited"
	default:
		return "http_error"
	}
}

type observedResponseWriter struct {
	http.ResponseWriter

	status int
	bytes  int
}

func (writer *observedResponseWriter) WriteHeader(status int) {
	if writer.status != 0 {
		return
	}
	writer.status = status
	writer.ResponseWriter.WriteHeader(status)
}

type downloadResponseWriter struct{ http.ResponseWriter }

func (w *downloadResponseWriter) withDeadline(write func() error) error {
	controller := http.NewResponseController(w.ResponseWriter)
	set, err := setHTTPDeadline(controller.SetWriteDeadline, time.Now().Add(originalDownloadIdleTimeout))
	if err != nil {
		return err
	}
	if set {
		defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	}
	return write()
}

func (w *downloadResponseWriter) Write(p []byte) (n int, err error) {
	err = w.withDeadline(func() error {
		n, err = w.ResponseWriter.Write(p)
		return err
	})
	return n, err
}

func (w *downloadResponseWriter) FlushError() error {
	return w.withDeadline(func() error { return http.NewResponseController(w.ResponseWriter).Flush() })
}

func (w *downloadResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (writer *observedResponseWriter) Write(body []byte) (int, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	written, err := writer.ResponseWriter.Write(body)
	writer.bytes += written
	return written, err
}

func (writer *observedResponseWriter) Unwrap() http.ResponseWriter { return writer.ResponseWriter }

func (writer *observedResponseWriter) Flush() {
	_ = http.NewResponseController(writer.ResponseWriter).Flush()
}

type boundedResponseWriter struct {
	http.ResponseWriter

	limit     int
	cancel    context.CancelFunc
	status    int
	buffer    bytes.Buffer
	pending   []byte
	emitted   int
	streaming bool
	committed bool
	exceeded  bool
}

func (writer *boundedResponseWriter) WriteHeader(status int) {
	if writer.status != 0 {
		return
	}
	writer.status = status
	writer.streaming = isSSEContentType(writer.Header().Get("Content-Type"))
}

func (writer *boundedResponseWriter) Write(body []byte) (int, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	if writer.streaming || isSSEContentType(writer.Header().Get("Content-Type")) {
		writer.streaming = true
		return writer.writeSSE(body)
	}
	if writer.buffer.Len()+len(body) > writer.limit {
		writer.exceeded = true
		writer.cancel()
		return 0, errHTTPResponseTooLarge
	}
	_, _ = writer.buffer.Write(body)
	return len(body), nil
}

func (writer *boundedResponseWriter) writeSSE(body []byte) (int, error) {
	originalLength := len(body)
	for len(body) > 0 {
		remaining := writer.limit - writer.emitted - len(writer.pending)
		accepted := min(len(body), remaining+1)
		writer.pending = append(writer.pending, body[:accepted]...)
		body = body[accepted:]
		for {
			eventEnd := completeSSEEventEnd(writer.pending)
			if eventEnd == 0 {
				break
			}
			if writer.emitted+eventEnd > writer.limit {
				writer.pending = writer.pending[:0]
				writer.exceeded = true
				writer.cancel()
				return originalLength, errHTTPResponseTooLarge
			}
			writer.commit()
			written, err := writer.ResponseWriter.Write(writer.pending[:eventEnd])
			writer.emitted += written
			writer.pending = writer.pending[eventEnd:]
			if err != nil || written != eventEnd {
				writer.cancel()
				if err == nil {
					err = io.ErrShortWrite
				}
				return originalLength, err
			}
		}
		if writer.emitted+len(writer.pending) > writer.limit {
			writer.pending = writer.pending[:0]
			writer.exceeded = true
			writer.cancel()
			return originalLength, errHTTPResponseTooLarge
		}
	}
	return originalLength, nil
}

func completeSSEEventEnd(body []byte) int {
	lf := bytes.Index(body, []byte("\n\n"))
	crlf := bytes.Index(body, []byte("\r\n\r\n"))
	switch {
	case lf < 0 && crlf < 0:
		return 0
	case lf < 0:
		return crlf + 4
	case crlf < 0:
		return lf + 2
	case lf < crlf:
		return lf + 2
	default:
		return crlf + 4
	}
}

func isSSEContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	return err == nil && strings.EqualFold(mediaType, "text/event-stream")
}

func (writer *boundedResponseWriter) commit() {
	if writer.committed {
		return
	}
	writer.committed = true
	writer.Header().Set("Cache-Control", "no-store")
	status := writer.status
	if status == 0 {
		status = http.StatusOK
	}
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *boundedResponseWriter) finish() error {
	if writer.streaming {
		if len(writer.pending) != 0 {
			writer.pending = writer.pending[:0]
			writer.exceeded = true
			writer.cancel()
			return errHTTPResponseTooLarge
		}
		writer.commit()
		return nil
	}
	if writer.exceeded {
		clearHTTPResponseHeaders(writer.Header())
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writer.status = http.StatusInternalServerError
		writer.commit()
		_, err := writer.ResponseWriter.Write([]byte(httpResponseTooLargeBody))
		return err
	}
	writer.commit()
	_, err := writer.ResponseWriter.Write(writer.buffer.Bytes())
	return err
}

func clearHTTPResponseHeaders(header http.Header) {
	for name := range header {
		header.Del(name)
	}
}

func (writer *boundedResponseWriter) Unwrap() http.ResponseWriter { return writer.ResponseWriter }

func (writer *boundedResponseWriter) Flush() {
	if isSSEContentType(writer.Header().Get("Content-Type")) {
		writer.streaming = true
		writer.commit()
		_ = http.NewResponseController(writer.ResponseWriter).Flush()
	}
}

// LocalOnlyHTTP reports whether an MCP HTTP listener serves only direct
// loopback callers without a configured public origin or extra Host allowlist.
func LocalOnlyHTTP(listenHost string, allowedHosts []string, publicOrigin string) bool {
	if publicOrigin != "" || len(allowedHosts) > 0 {
		return false
	}
	if strings.EqualFold(listenHost, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(listenHost)
	return err == nil && ip.IsLoopback()
}

// PrepareHTTPHandler binds the credential policy and returns the authenticated
// transport for a listener on listenHost, for callers that serve it on an
// existing listener.
func PrepareHTTPHandler(ctx context.Context, server *Server, listenHost string, options HTTPOptions) (http.Handler, error) {
	if server != nil && server.hostedVaults && !LocalOnlyHTTP(listenHost, options.AllowedHosts, options.PublicOrigin) {
		return nil, errHTTPConfiguration
	}
	options.listenHost = listenHost
	if err := server.prepareHTTP(ctx, options.BearerToken); err != nil {
		return nil, err
	}
	return server.HTTPTransportHandler(options)
}

// ListenHTTP validates and binds an authenticated MCP transport. The caller owns
// serving, draining, and closing the returned server and listener.
func ListenHTTP(ctx context.Context, server *Server, address string, options HTTPOptions) (*http.Server, net.Listener, error) {
	if err := ValidateHTTPListenAddress(address); err != nil {
		return nil, nil, err
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, nil, fmt.Errorf("splitting MCP HTTP listen address: %w", err)
	}
	handler, err := PrepareHTTPHandler(ctx, server, host, options)
	if err != nil {
		return nil, nil, err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return nil, nil, fmt.Errorf("listen for MCP HTTP: %w", err)
	}
	httpServer := &http.Server{
		Handler: handler, ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: maxHTTPHeaderBytes,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	return httpServer, listener, nil
}

// ServeHTTP listens on one explicitly selected address until ctx is cancelled.
func ServeHTTP(ctx context.Context, server *Server, address string, options HTTPOptions) error {
	httpServer, listener, err := ListenHTTP(ctx, server, address, options)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	serveDone := make(chan error, 1)
	go func() { serveDone <- httpServer.Serve(listener) }()
	select {
	case err := <-serveDone:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve MCP HTTP: %w", err)
	case <-ctx.Done():
		// The bounded drain runs after ctx ends, so it must not inherit that cancellation.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultHTTPShutdownTimeout)
		defer cancel()
		shutdownErr := httpServer.Shutdown(shutdownCtx)
		serveErr := <-serveDone
		if shutdownErr != nil {
			return fmt.Errorf("shut down MCP HTTP: %w", shutdownErr)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return fmt.Errorf("serve MCP HTTP: %w", serveErr)
		}
		return nil
	}
}
