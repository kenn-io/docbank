package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/config"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
)

func namedKeyConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, safefileio.EnsurePrivateDir(root))
	for name, secret := range map[string]string{"notes.key": "synthetic-notes", "scan.key": "synthetic-scan"} {
		file, err := safefileio.CreatePrivateFile(filepath.Join(root, name))
		require.NoError(t, err)
		_, err = file.WriteString(secret)
		require.NoError(t, err)
		require.NoError(t, file.Close())
	}
	cfg := config.Default()
	cfg.Server.APIKey = "synthetic-master"
	cfg.Server.Clients = []config.ServerClientConfig{
		{Name: "notes-job", APIKeyFile: "notes.key"},
		{Name: "scanner", APIKeyFile: "scan.key"},
	}
	_, err := cfg.ResolveClientKeys(root)
	require.NoError(t, err)
	return cfg
}

func TestRequestLogNamedAPIKeys(t *testing.T) {
	t.Parallel()
	cfg := namedKeyConfig(t)
	sessions := newWebSessionRegistry(nil)
	token, _, err := sessions.issue()
	require.NoError(t, err)
	defer sessions.revoke(token)
	var out bytes.Buffer
	logger := newRequestLogger(slog.New(slog.NewJSONHandler(&out, nil)))
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authExempt(r.URL.Path) && !browserSessionRequest(r.Context()) {
			assert.Equal(t, "master", r.Context().Value(authenticationContextKey{}))
			owner, ok := workspaceSnapshotOwner(r.Context())
			assert.True(t, ok)
			assert.Equal(t, "master-owner", owner)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	handler := logMiddleware(authMiddleware(next, cfg.Server, sessions, "master-owner"), logger)
	const search = "/api/v1/search?q=private-query"
	cases := []struct {
		path, header, value, client string
		status                      int
	}{
		{search, "X-Api-Key", "synthetic-notes", "notes-job", http.StatusNoContent},
		{search, "Authorization", "Bearer synthetic-scan", "scanner", http.StatusNoContent},
		{search, "X-Api-Key", "synthetic-master", "", http.StatusNoContent},
		{search, "X-Api-Key", "synthetic-wrong", "", http.StatusUnauthorized},
		{search, WebSessionHeader, token, "", http.StatusNoContent},
		{search, "X-Client", "notes-job", "", http.StatusUnauthorized},
		{kitPingPath, "X-Api-Key", "synthetic-notes", "", http.StatusNoContent},
	}
	for _, tc := range cases {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
		req.Header.Set(tc.header, tc.value)
		req.Header.Set("X-Client-Name", "spoofed")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, tc.status, w.Code)
	}
	logger.shutdown(t.Context())
	for _, private := range []string{"synthetic-", "private-query", "spoofed", token} {
		assert.NotContains(t, out.String(), private)
	}
	lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
	require.Len(t, lines, len(cases))
	for i, tc := range cases {
		var entry map[string]any
		require.NoError(t, json.Unmarshal(lines[i], &entry))
		path, _, _ := strings.Cut(tc.path, "?")
		assert.Equal(t, path, entry["path"])
		if tc.client == "" {
			assert.NotContains(t, entry, "client")
		} else {
			assert.Equal(t, tc.client, entry["client"])
		}
	}
}

func TestNamedAPIKeyServerBoundaries(t *testing.T) {
	t.Parallel()
	cfg := namedKeyConfig(t)
	const origin = "http://localhost:7777"
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	startup := NewStartupServer(StartupDeps{Cfg: cfg, Logger: logger})
	defer startup.Close()
	srv := NewServer(Deps{Cfg: cfg, Logger: logger, WebLoginEnabled: true, WebURL: origin + "/"})
	defer srv.Close()
	for server, path := range map[*Server]string{startup: "/api/v1/jobs", srv: webAuthSessionsPath} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, origin+path, nil)
		req.Header.Set("X-Api-Key", "synthetic-notes")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, origin+path, nil)
		req.Header.Set("X-Api-Key", "synthetic-master")
		w = httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	}
	login := httptest.NewRequestWithContext(t.Context(), http.MethodPost, origin+webLoginPath,
		strings.NewReader(`{"api_key":"synthetic-notes"}`))
	login.Header.Set("Content-Type", "application/json")
	login.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, login)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	assert.NotContains(t, w.Body.String(), "synthetic-notes")

	nonce := bytes.Repeat([]byte{0x24}, config.DaemonAuthNonceBytes)
	challenge := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		origin+config.DaemonKeyChallengePath+"?nonce="+hex.EncodeToString(nonce), nil)
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, challenge)
	require.Equal(t, http.StatusOK, w.Code)
	var result struct {
		Proof string `json:"proof"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	assert.True(t, config.VerifyDaemonKeyProof(cfg.Server.APIKey, nonce, result.Proof))
	assert.False(t, config.VerifyDaemonKeyProof("synthetic-notes", nonce, result.Proof))
	startup.Close()
	srv.Close()
	assert.Equal(t, 2, strings.Count(logs.String(), `"client":"notes-job"`))
	assert.Equal(t, 2, strings.Count(logs.String(), `"client":`))
	assert.NotContains(t, logs.String(), "synthetic-notes")
}

type blockingLogWriter struct {
	entered     chan struct{}
	enterOnce   sync.Once
	release     chan struct{}
	releaseOnce sync.Once

	mu  sync.Mutex
	buf bytes.Buffer
}

func newBlockingLogWriter() *blockingLogWriter {
	return &blockingLogWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *blockingLogWriter) Write(p []byte) (int, error) {
	w.enterOnce.Do(func() { close(w.entered) })
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.buf.Write(p)
	return len(p), nil
}

func (w *blockingLogWriter) Release() {
	w.releaseOnce.Do(func() { close(w.release) })
}

func (w *blockingLogWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestLogMiddlewareDoesNotBlockResponseFlush(t *testing.T) {
	t.Parallel()
	const shutdownToken = "synthetic-shutdown-token"

	bw := newBlockingLogWriter()
	t.Cleanup(bw.Release)

	cfg := config.Default()
	cfg.Server.APIKey = "synthetic-api-key"
	srv := NewServer(Deps{
		Cfg:           cfg,
		Logger:        slog.New(slog.NewJSONHandler(bw, nil)),
		ShutdownToken: shutdownToken,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		bw.Release()
		ts.Close()
		srv.Close()
	})

	client := ts.Client()

	// First request triggers the log sink and blocks it before any log bytes are written.
	// Its buffered (<2 KiB) response must still flush immediately to the client.
	pingReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+kitPingPath, nil)
	require.NoError(t, err)
	pingResp, err := client.Do(pingReq)
	require.NoError(t, err)
	var ping kitdaemon.PingInfo
	require.NoError(t, json.UnmarshalRead(pingResp.Body, &ping))
	require.NoError(t, pingResp.Body.Close())
	require.Equal(t, http.StatusOK, pingResp.StatusCode)
	assert.True(t, ping.OK)

	<-bw.entered

	// Ownership challenge must also flush its small JSON proof while the log sink stays blocked.
	nonce := make([]byte, config.DaemonAuthNonceBytes)
	_, err = rand.Read(nonce)
	require.NoError(t, err)
	challengeReq, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		ts.URL+config.DaemonChallengePath+"?nonce="+hex.EncodeToString(nonce),
		nil,
	)
	require.NoError(t, err)
	challengeResp, err := client.Do(challengeReq)
	require.NoError(t, err)
	var challenge struct {
		Proof string `json:"proof"`
	}
	require.NoError(t, json.UnmarshalRead(challengeResp.Body, &challenge))
	require.NoError(t, challengeResp.Body.Close())
	require.Equal(t, http.StatusOK, challengeResp.StatusCode)
	assert.True(t, config.VerifyDaemonAuthProof(shutdownToken, nonce, challenge.Proof))

	// Overflowing the bounded request-log queue must keep serving without blocking.
	const overflow = 5
	for range maxPendingRequestLogs + overflow {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+kitPingPath, nil)
		require.NoError(t, reqErr)
		resp, doErr := client.Do(req)
		require.NoError(t, doErr)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
	}

	bw.Release()
	require.NoError(t, srv.Shutdown(t.Context()))

	logged := bw.String()
	assert.Contains(t, logged, `"path":"/api/ping"`)
	assert.Contains(t, logged, `"path":"/api/daemon/challenge"`)
	assert.Contains(t, logged, `"msg":"request log queue full; dropped request logs"`)
}

func TestRequestLoggerShutdownRespectsCanceledContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		bw := newBlockingLogWriter()
		logger := newRequestLogger(slog.New(slog.NewJSONHandler(bw, nil)))

		logger.enqueue(requestLogEntry{
			method: http.MethodGet,
			path:   kitPingPath,
			remote: "127.0.0.1:1234",
		})
		<-bw.entered

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		logger.shutdown(canceled)

		// Unblock the drain goroutine before the synctest bubble exits.
		bw.Release()
		synctest.Wait()
		assert.Contains(t, bw.String(), `"path":"/api/ping"`)
	})
}
