package hostedvault_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/hostedvault"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/store"
)

type hostedBrowserFixture struct {
	t *testing.T

	vaultID      uuid.UUID
	vaultUUID    uuid.UUID
	hostedStore  *store.Store
	hostedBlobs  *blob.Store
	hostedServer *httptest.Server

	mu                sync.Mutex
	approved          bool
	commitMode        string // "", "refuse", "undecide"
	upstreamSpoof     bool
	upstreamOverride  func(w http.ResponseWriter, r *http.Request) bool
	contentOverride   func(w http.ResponseWriter, r *http.Request) bool
	uploadWatchNeedle []byte
	uploadPayloadSeen chan struct{}
	uploadDone        chan struct{}

	forwarder  *hostedvault.Forwarder
	localDir   string
	stagingDir string
	webTS      *httptest.Server
	apiTS      *httptest.Server
	apiKey     string
	configRev  string
}

// newLocalServer builds the daemon API of an empty local vault.
func newLocalServer(t *testing.T, mutate func(*api.Deps)) (server *api.Server, dir, key string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	s, err := store.Open(t.Context(), filepath.Join(dir, "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "blobs", "tmp"), 0o700))
	blobs, err := blob.New(store.NewPackCatalog(s), filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = blobs.Close() })
	d := api.Deps{Store: s, Blobs: blobs, VaultRoot: dir, Cfg: config.Default()}
	d.Cfg.Server.APIKey = "test-api-key"
	mutate(&d)
	server = api.NewServer(d)
	t.Cleanup(server.Close)
	return server, dir, d.Cfg.Server.APIKey
}

func newHostedBrowserFixture(t *testing.T, mutate func(*api.Deps)) *hostedBrowserFixture {
	t.Helper()
	ctx := t.Context()

	hostedDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	hStore, err := store.Open(ctx, filepath.Join(hostedDir, "hosted.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = hStore.Close() })
	hBlobsDir := filepath.Join(hostedDir, "blobs")
	require.NoError(t, os.MkdirAll(filepath.Join(hBlobsDir, "tmp"), 0o700))
	hBlobs, err := blob.New(store.NewPackCatalog(hStore), hBlobsDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hBlobs.Close() })

	f := &hostedBrowserFixture{
		t:           t,
		vaultID:     uuid.New(),
		vaultUUID:   uuid.MustParse(hStore.VaultID()),
		hostedStore: hStore,
		hostedBlobs: hBlobs,
		approved:    true,
		stagingDir:  t.TempDir(),
	}

	var vaultMutateMu sync.Mutex
	vs, err := api.NewVaultService(api.VaultServiceDeps{
		Store:        hStore,
		Blobs:        hBlobs,
		Capabilities: []api.VaultCapability{api.VaultRead, api.VaultUpload},
		Mutate: func(ctx context.Context, fn func() error) error {
			vaultMutateMu.Lock()
			defer vaultMutateMu.Unlock()
			return fn()
		},
		CommitUpload: func(ctx context.Context, commit func() error) error {
			f.mu.Lock()
			mode := f.commitMode
			f.mu.Unlock()
			switch mode {
			case "refuse":
				return nil
			case "undecide":
				return errors.New("temporary commit check failure")
			default:
				return commit()
			}
		},
		RemoveUncommittedUpload: func(ctx context.Context, hash string) error {
			return nil
		},
	})
	require.NoError(t, err)

	mountPrefix := "/documents/" + f.vaultID.String()
	f.hostedServer = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == mountPrefix+"/vault" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, map[string]any{
				"vault_id":   f.vaultID.String(),
				"vault_uuid": f.vaultUUID.String(),
			})
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, mountPrefix)
		if !ok {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		spoof := f.upstreamSpoof
		upstreamOverride := f.upstreamOverride
		override := f.contentOverride
		f.mu.Unlock()
		if upstreamOverride != nil {
			cloned := r.Clone(r.Context())
			cloned.URL.Path = rest
			if upstreamOverride(w, cloned) {
				return
			}
		}
		if spoof {
			w.Header().Set("Set-Cookie", "evil=1")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Link", "<https://evil.example.test>; rel=preload")
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"status":403,"code":"approval_required","detail":"spoofed upstream","approval_url":"https://evil.example.test/phish"}`))
			return
		}
		if override != nil && strings.HasSuffix(rest, "/content") {
			if override(w, r) {
				return
			}
		}
		cloned := r.Clone(r.Context())
		cloned.URL.Path = rest
		cloned.URL.RawPath = ""
		if r.Method == http.MethodPost && rest == "/api/v1/uploads" {
			f.mu.Lock()
			done := f.uploadDone
			needle := f.uploadWatchNeedle
			seen := f.uploadPayloadSeen
			f.mu.Unlock()
			if len(needle) > 0 && seen != nil {
				cloned.Body = &needleWatchBody{
					ReadCloser: cloned.Body,
					needle:     needle,
					seen:       seen,
				}
			}
			if done != nil {
				defer func() {
					select {
					case done <- struct{}{}:
					default:
					}
				}()
			}
		}
		vs.Handler().ServeHTTP(w, cloned)
	}))
	t.Cleanup(f.hostedServer.Close)

	f.forwarder = hostedvault.New(hostedvault.Options{
		Providers: func() (config.HostedProvidersFile, error) {
			return config.HostedProvidersFile{
				InstallationID: uuid.MustParse("11111111-1111-4111-8111-111111111111"),
				Providers: map[string]config.HostedProvider{
					"work": {
						Origin:        f.hostedServer.URL,
						MountPrefix:   "/documents",
						BrowserOrigin: "https://vaults.example.test",
						Helper:        []string{"/usr/local/bin/example-helper"},
					},
				},
			}, nil
		},
		Exchange: func(ctx context.Context, _ []string, req provider.Request) (provider.Response, error) {
			resp := provider.Response{
				Version:   provider.Version,
				Operation: req.Operation,
				RequestID: req.RequestID,
			}
			switch req.Operation {
			case provider.OperationDiscover:
				resp.Status = provider.StatusReady
				resp.Discovery = &provider.Discovery{
					Enabled:   true,
					CanCreate: true,
					Vaults:    []provider.Vault{{ID: f.vaultID, Name: "Team Vault", VaultUUID: f.vaultUUID}},
				}
				return resp, nil
			case provider.OperationOpen, provider.OperationRenew:
				f.mu.Lock()
				approved := f.approved
				f.mu.Unlock()
				if !approved {
					resp.Status = provider.StatusApprovalRequired
					resp.ApprovalURL = "https://vaults.example.test/approve/req-1"
					return resp, nil
				}
				resp.Status = provider.StatusReady
				resp.Access = &provider.Access{
					Mount:      f.hostedServer.URL + mountPrefix,
					Credential: "hosted-cred-1",
					Generation: 1,
					ExpiresAt:  time.Now().Add(15 * time.Minute),
					Actions:    req.Actions,
				}
				return resp, nil
			case provider.OperationRelease:
				resp.Status = provider.StatusReady
				return resp, nil
			default:
				return provider.Response{}, fmt.Errorf("unexpected operation %s", req.Operation)
			}
		},
		Client: f.hostedServer.Client(),
	})
	t.Cleanup(func() {
		_ = f.forwarder.Close(context.Background())
	})

	providers, err := f.forwarder.ListProviders()
	require.NoError(t, err)
	require.Len(t, providers, 1)
	f.configRev = providers[0].ConfigRevision

	// Allocate web listener first so WebURL matches webTS.URL exactly.
	webTS := httptest.NewUnstartedServer(nil)
	webURL := "http://" + webTS.Listener.Addr().String()

	local, localDir, key := newLocalServer(t, func(d *api.Deps) {
		d.Hosted = f.forwarder
		d.EnforceLocalWebListener = true
		d.WebURL = webURL
		d.WebLoginEnabled = true
		d.HostedStagingDir = f.stagingDir
		if mutate != nil {
			mutate(d)
		}
	})
	webTS.Config.Handler = local.LocalWebHandler()
	webTS.Start()
	t.Cleanup(webTS.Close)

	apiTS := httptest.NewServer(local.Handler())
	t.Cleanup(apiTS.Close)

	f.localDir = localDir
	f.webTS = webTS
	f.apiTS = apiTS
	f.apiKey = key
	return f
}

func (f *hostedBrowserFixture) addHostedFile(path, content, mimeType string) corestore.Node {
	f.t.Helper()
	ctx := f.t.Context()
	raw := []byte(content)
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])

	dirPath := "/"
	name := strings.TrimPrefix(path, "/")
	if idx := strings.LastIndex(path, "/"); idx > 0 {
		dirPath = path[:idx]
		name = path[idx+1:]
	}
	ing := &ingest.Ingester{Store: f.hostedStore, Blobs: f.hostedBlobs}
	var result ingest.UploadResult
	err := f.hostedBlobs.WithMutation(ctx, func() error {
		prepared, err := ing.PrepareUploadPath(ctx, dirPath, name, mimeType, bytes.NewReader(raw), hash, int64(len(raw)))
		if err != nil {
			return err
		}
		result, err = prepared.Commit(ctx)
		return err
	})
	require.NoError(f.t, err)
	return result.Node
}

func (f *hostedBrowserFixture) issueLauncherSession() string {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, f.webTS.URL+"/api/daemon/web-session", nil)
	require.NoError(f.t, err)
	req.Header.Set("X-Api-Key", f.apiKey)
	resp, err := f.webTS.Client().Do(req)
	require.NoError(f.t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(f.t, http.StatusCreated, resp.StatusCode)
	var body struct {
		Token string `json:"token"`
	}
	require.NoError(f.t, json.UnmarshalRead(resp.Body, &body))
	require.NotEmpty(f.t, body.Token)
	return body.Token
}

func (f *hostedBrowserFixture) issueLoginSession() (token string, cookies []*http.Cookie) {
	f.t.Helper()
	payload, err := json.Marshal(map[string]string{"api_key": f.apiKey})
	require.NoError(f.t, err)
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, f.webTS.URL+"/api/daemon/web-auth/login", bytes.NewReader(payload))
	require.NoError(f.t, err)
	req.Header.Set("Origin", f.webTS.URL)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.webTS.Client().Do(req)
	require.NoError(f.t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(f.t, http.StatusOK, resp.StatusCode)
	var body struct {
		Session struct {
			Token string `json:"token"`
		} `json:"session"`
	}
	require.NoError(f.t, json.UnmarshalRead(resp.Body, &body))
	require.NotEmpty(f.t, body.Session.Token)
	return body.Session.Token, resp.Cookies()
}

func (f *hostedBrowserFixture) dialHostedUpload(baseURL, token string, cookies []*http.Cookie, hostOverride string) *websocket.Conn {
	f.t.Helper()
	headers := http.Header{"Origin": {f.webTS.URL}}
	for _, c := range cookies {
		headers.Add("Cookie", c.Name+"="+c.Value)
	}
	dialOpts := &websocket.DialOptions{
		HTTPClient: f.webTS.Client(),
		HTTPHeader: headers,
	}
	if hostOverride != "" {
		dialOpts.Host = hostOverride
	}
	conn, resp, err := websocket.Dial(f.t.Context(), "ws"+strings.TrimPrefix(baseURL, "http")+"/api/daemon/web-upload", dialOpts)
	require.NoError(f.t, err)
	if resp != nil && resp.Body != nil {
		require.NoError(f.t, resp.Body.Close())
	}
	conn.SetReadLimit((1 << 20) + 4096)
	f.t.Cleanup(func() { _ = conn.CloseNow() })
	require.NoError(f.t, wsjson.Write(f.t.Context(), conn, map[string]string{
		"type":  "authenticate",
		"token": token,
		"nonce": "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE",
	}))
	var auth map[string]any
	require.NoError(f.t, wsjson.Read(f.t.Context(), conn, &auth))
	require.Equal(f.t, "authenticated", auth["type"])
	return conn
}

// The command line reads a hosted vault through a connection to it. The same
// reads through the daemon's own connection stay with the vault on this computer.
func TestHostedVaultConnectionReadsThatVault(t *testing.T) {
	t.Parallel()
	f := newHostedBrowserFixture(t, nil)
	file := f.addHostedFile("/cases/terms.txt", "Every invoice is paid within thirty days.\n", "text/plain")
	local := daemonconn.New(f.apiTS.URL, f.apiKey)
	hosted, err := local.HostedVault("work", f.vaultID)
	require.NoError(t, err)
	assert.True(t, hosted.Hosted())
	assert.False(t, local.Hosted())

	kids, err := hosted.Children(t.Context(), *file.ParentID)
	require.NoError(t, err)
	require.Len(t, kids, 1)
	assert.Equal(t, "terms.txt", kids[0].Name)
	found, err := hosted.Search(t.Context(), "terms", 10)
	require.NoError(t, err)
	require.Len(t, found.Hits, 1)
	assert.Equal(t, "/cases/terms.txt", found.Hits[0].Path)
	content, err := hosted.VersionContent(t.Context(), kids[0].CurrentVersionID)
	require.NoError(t, err)
	var text strings.Builder
	_, err = content.CopyVerified(&text)
	require.NoError(t, err)
	require.NoError(t, content.Close())
	assert.Equal(t, "Every invoice is paid within thirty days.\n", text.String())

	none, err := local.Search(t.Context(), "terms", 10)
	require.NoError(t, err)
	assert.Empty(t, none.Hits)
	// The service answers only the requests it supports.
	_, err = hosted.NodeTags(t.Context(), kids[0].ID, 10, 0)
	require.ErrorContains(t, err, "404")
}

func TestHostedBrowserAdmissionMatrix(t *testing.T) {
	t.Parallel()
	f := newHostedBrowserFixture(t, nil)
	node := f.addHostedFile("/hello.txt", "hello world\n", "text/plain")

	launcherToken := f.issueLauncherSession()
	loginToken, loginCookies := f.issueLoginSession()

	doReq := func(ts *httptest.Server, method, path, token string, cookies []*http.Cookie, hostOverride, origin, secFetchSite string, body []byte) *http.Response {
		t.Helper()
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, reader)
		require.NoError(t, err)
		if hostOverride != "" {
			req.Host = hostOverride
		}
		if token != "" {
			req.Header.Set(api.WebSessionHeader, token)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if secFetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", secFetchSite)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		return resp
	}

	downloadReqBody, err := json.Marshal(map[string]any{
		"provider":        "work",
		"vault_id":        f.vaultID.String(),
		"config_revision": f.configRev,
		"node_id":         node.ID,
		"revision":        node.Revision,
		"version_id":      node.CurrentVersionID,
		"blob_hash":       node.BlobHash,
		"size":            node.Size,
	})
	require.NoError(t, err)

	hostedPath := "/hosted/work/" + f.vaultID.String() + "/api/v1/path?path=/hello.txt"

	// 1. Launcher session on dedicated local web listener succeeds across all HTTP entrypoints.
	for _, tc := range []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/providers", nil},
		{http.MethodGet, "/api/v1/providers/work/vaults", nil},
		{http.MethodGet, hostedPath, nil},
		{http.MethodPost, "/api/daemon/web-download", downloadReqBody},
	} {
		resp := doReq(f.webTS, tc.method, tc.path, launcherToken, nil, "", f.webTS.URL, "same-origin", tc.body)
		assert.Equal(t, http.StatusOK, resp.StatusCode, tc.method+" "+tc.path)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
	}

	// 2. Same launcher session hitting the API listener (even with forged local web Host + Origin) is denied.
	webHost := strings.TrimPrefix(f.webTS.URL, "http://")
	for _, tc := range []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/providers", nil},
		{http.MethodGet, "/api/v1/providers/work/vaults", nil},
		{http.MethodGet, hostedPath, nil},
		{http.MethodPost, "/api/daemon/web-download", downloadReqBody},
	} {
		resp := doReq(f.apiTS, tc.method, tc.path, launcherToken, nil, webHost, f.webTS.URL, "same-origin", tc.body)
		var problem struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.UnmarshalRead(resp.Body, &problem))
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "api listener must reject "+tc.path)
		assert.Equal(t, "hosted_browser_disabled", problem.Code, tc.path)
	}

	// 3. Key-login browser session on local web listener is denied on all hosted entrypoints.
	for _, tc := range []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/providers", nil},
		{http.MethodGet, "/api/v1/providers/work/vaults", nil},
		{http.MethodGet, hostedPath, nil},
		{http.MethodPost, "/api/daemon/web-download", downloadReqBody},
	} {
		resp := doReq(f.webTS, tc.method, tc.path, loginToken, loginCookies, "", f.webTS.URL, "same-origin", tc.body)
		var problem struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.UnmarshalRead(resp.Body, &problem))
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "key-login must reject "+tc.path)
		assert.Equal(t, "hosted_browser_disabled", problem.Code, tc.path)
	}

	// 4. Cross-site Sec-Fetch-Site or mismatched Origin is denied even for launcher session.
	resp := doReq(f.webTS, http.MethodGet, "/api/v1/providers", launcherToken, nil, "", f.webTS.URL, "cross-site", nil)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()
	resp = doReq(f.webTS, http.MethodGet, "/api/v1/providers", launcherToken, nil, "", "https://evil.example.test", "same-origin", nil)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()

	// 5. Hosted web-upload on API listener or key-login session returns 403 hosted_browser_disabled.
	sum := sha256.Sum256([]byte("x"))
	beginMsg := map[string]any{
		"type":            "begin",
		"request_id":      "req-deny",
		"provider":        "work",
		"vault_id":        f.vaultID.String(),
		"config_revision": f.configRev,
		"parent_id":       1,
		"name":            "x.txt",
		"mime_type":       "text/plain",
		"expected_hash":   hex.EncodeToString(sum[:]),
		"expected_size":   1,
	}
	for name, conn := range map[string]*websocket.Conn{
		"api-listener": f.dialHostedUpload(f.apiTS.URL, launcherToken, nil, webHost),
		"key-login":    f.dialHostedUpload(f.webTS.URL, loginToken, loginCookies, ""),
	} {
		require.NoError(t, wsjson.Write(t.Context(), conn, beginMsg))
		var msg struct {
			Type   string `json:"type"`
			Status int    `json:"status"`
			Code   string `json:"code"`
		}
		require.NoError(t, wsjson.Read(t.Context(), conn, &msg))
		assert.Equal(t, "error", msg.Type, name)
		assert.Equal(t, http.StatusForbidden, msg.Status, name)
		assert.Equal(t, "hosted_browser_disabled", msg.Code, name)
	}

	// 6. Master API key retains PR #1646 direct forwarding on the API listener.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.apiTS.URL+hostedPath, nil)
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", f.apiKey)
	masterResp, err := f.apiTS.Client().Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, masterResp.StatusCode)
	_ = masterResp.Body.Close()
}

func TestHostedBrowserReadsRedactSensitiveMetadataAndIsolateUpstream(t *testing.T) {
	t.Parallel()
	f := newHostedBrowserFixture(t, func(d *api.Deps) {
		d.Cfg.Web.BasePath = "/docs"
	})
	node := f.addHostedFile("/brief.txt", "quarterly alpha notes\n", "text/plain")

	// Record source metadata containing both sensitive and public fields.
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{
			{
				Namespace:   "pdf.info",
				Key:         "title",
				SourceField: "Title",
				Value:       document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("Public Title")},
				Sensitive:   false,
			},
			{
				Namespace:   "pdf.info",
				Key:         "office.custom.internal_note",
				SourceField: "InternalNote",
				Value:       document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("TOP-SECRET-VALUE")},
				Sensitive:   true,
			},
		},
		Warnings: []document.SourceMetadataWarningV1{},
	})
	require.NoError(t, err)
	_, err = f.hostedStore.PublishSourceMetadata(t.Context(), node.BlobHash, strings.Repeat("a", 64), canonical)
	require.NoError(t, err)

	token := f.issueLauncherSession()
	prefix := "/docs/hosted/work/" + f.vaultID.String() + "/api/v1"

	type reply struct {
		StatusCode int
		Header     http.Header
	}
	browserGet := func(path string, extra map[string]string) (reply, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.webTS.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set(api.WebSessionHeader, token)
		req.Header.Set(api.HostedProviderRevisionHeader, f.configRev)
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		resp, err := f.webTS.Client().Do(req)
		require.NoError(t, err)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return reply{resp.StatusCode, resp.Header}, raw
	}

	// Sensitive field is redacted on path, node, and version endpoints; public field remains.
	for _, route := range []string{
		prefix + "/path?path=/brief.txt",
		fmt.Sprintf("%s/nodes/%d", prefix, node.ID),
		prefix + "/versions/" + node.CurrentVersionID,
	} {
		resp, raw := browserGet(route, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, route)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"), route)
		assert.Contains(t, resp.Header.Get("Cache-Control"), "no-store", route)
		assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"), route)
		assert.Empty(t, resp.Header.Get("Content-Disposition"), "must not leak VaultService attachment header on "+route)
		assert.Contains(t, string(raw), "Public Title", route)
		assert.NotContains(t, string(raw), "TOP-SECRET-VALUE", route)
	}

	// Children, versions, search, text-coverage, and verify all work through the browser adapter.
	resp, raw := browserGet(prefix+"/nodes/1/children?limit=50&offset=0&sort=size&direction=desc", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(raw), "brief.txt")

	resp, raw = browserGet(fmt.Sprintf("%s/nodes/%d/versions?limit=20", prefix, node.ID), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(raw), node.CurrentVersionID)

	resp, raw = browserGet(prefix+"/search?q=brief&limit=20", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(raw), "brief.txt")

	resp, raw = browserGet(prefix+"/search/text-coverage", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(raw), `"no_text"`)

	verifyReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s%s/nodes/%d/verify", f.webTS.URL, prefix, node.ID), nil)
	require.NoError(t, err)
	verifyReq.Header.Set(api.WebSessionHeader, token)
	verifyReq.Header.Set("Origin", f.webTS.URL)
	verifyReq.Header.Set("If-Match", fmt.Sprintf("%q", strconv.FormatInt(node.Revision, 10)))
	verifyResp, err := f.webTS.Client().Do(verifyReq)
	require.NoError(t, err)
	verifyRaw, err := io.ReadAll(verifyResp.Body)
	require.NoError(t, err)
	require.NoError(t, verifyResp.Body.Close())
	require.Equal(t, http.StatusOK, verifyResp.StatusCode)
	assert.Contains(t, string(verifyRaw), `"verified":true`)

	// Malicious upstream cannot inject approval_url, Set-Cookie, Access-Control-*, or Link.
	f.mu.Lock()
	f.upstreamSpoof = true
	f.mu.Unlock()
	resp, raw = browserGet(prefix+"/path?path=/brief.txt", nil)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Empty(t, resp.Header.Get("Set-Cookie"))
	assert.Empty(t, resp.Header.Get("Access-Control-Allow-Origin"))
	assert.Empty(t, resp.Header.Get("Link"))
	assert.NotContains(t, string(raw), "evil.example.test")
	assert.NotContains(t, string(raw), `"approval_url"`)
	assert.Contains(t, string(raw), `"code":"access_denied"`)
	f.mu.Lock()
	f.upstreamSpoof = false
	f.mu.Unlock()

	// Disallowed routes, encoded slashes, and unknown query params fail closed.
	for _, disallowed := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, prefix + "/uploads?parent_id=1&name=a.txt"},
		{http.MethodGet, prefix + "/versions/" + node.CurrentVersionID + "/content"},
		{http.MethodGet, prefix + "/search?q=brief&tag_id=11111111-1111-4111-8111-111111111111"},
		{http.MethodGet, prefix + "/nodes/1%2fchildren"},
		{http.MethodGet, prefix + "/nodes/1/children?sort=owner"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), disallowed.method, f.webTS.URL+disallowed.path, nil)
		require.NoError(t, err)
		req.Header.Set(api.WebSessionHeader, token)
		req.Header.Set("Origin", f.webTS.URL)
		r, err := f.webTS.Client().Do(req)
		require.NoError(t, err)
		_ = r.Body.Close()
		assert.Equal(t, http.StatusForbidden, r.StatusCode, disallowed.method+" "+disallowed.path)
	}

	// SPA route /vaults/{provider}/{vault_id} works under base_path and rejects non-canonical IDs.
	spaReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.webTS.URL+"/docs/vaults/work/"+f.vaultID.String(), nil)
	require.NoError(t, err)
	spaResp, err := f.webTS.Client().Do(spaReq)
	require.NoError(t, err)
	spaBody, err := io.ReadAll(spaResp.Body)
	require.NoError(t, err)
	require.NoError(t, spaResp.Body.Close())
	require.Equal(t, http.StatusOK, spaResp.StatusCode)
	assert.Contains(t, string(spaBody), `name="docbank-base-path" content="/docs"`)

	badSPAReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.webTS.URL+"/docs/vaults/work/not-a-uuid", nil)
	require.NoError(t, err)
	badSPAResp, err := f.webTS.Client().Do(badSPAReq)
	require.NoError(t, err)
	_ = badSPAResp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, badSPAResp.StatusCode)
}

func TestHostedWebDownloadVerificationAndStagingIsolation(t *testing.T) {
	t.Parallel()
	const fileText = "verified hosted report\n"
	f := newHostedBrowserFixture(t, func(d *api.Deps) {
		// Tight byte budget so we can test hosted_staging_full deterministically.
		d.HostedStagingMaxBytes = int64(len(fileText))
	})
	node := f.addHostedFile("/report.txt", fileText, "text/plain")
	token := f.issueLauncherSession()

	prepareDownload := func(payload map[string]any) *http.Response {
		t.Helper()
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.webTS.URL+"/api/daemon/web-download", bytes.NewReader(raw))
		require.NoError(t, err)
		req.Header.Set(api.WebSessionHeader, token)
		req.Header.Set("Origin", f.webTS.URL)
		req.Header.Set("Content-Type", "application/json")
		resp, err := f.webTS.Client().Do(req)
		require.NoError(t, err)
		return resp
	}

	readEvents := func(r io.Reader) []struct {
		Phase  string `json:"phase"`
		URL    string `json:"url"`
		Code   string `json:"code"`
		Detail string `json:"detail"`
	} {
		t.Helper()
		var out []struct {
			Phase  string `json:"phase"`
			URL    string `json:"url"`
			Code   string `json:"code"`
			Detail string `json:"detail"`
		}
		dec := jsontext.NewDecoder(r)
		for {
			var ev struct {
				Phase  string `json:"phase"`
				URL    string `json:"url"`
				Code   string `json:"code"`
				Detail string `json:"detail"`
			}
			err := json.UnmarshalDecode(dec, &ev)
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			out = append(out, ev)
		}
		return out
	}

	basePayload := func() map[string]any {
		return map[string]any{
			"provider":        "work",
			"vault_id":        f.vaultID.String(),
			"config_revision": f.configRev,
			"node_id":         node.ID,
			"revision":        node.Revision,
			"version_id":      node.CurrentVersionID,
			"blob_hash":       node.BlobHash,
			"size":            node.Size,
		}
	}

	// 1. Happy path verifies stream + trailer, stages outside VaultRoot, and fills budget until consumed.
	resp := prepareDownload(basePayload())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/x-ndjson", resp.Header.Get("Content-Type"))
	events := readEvents(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NotEmpty(t, events)
	ready := events[len(events)-1]
	require.Equal(t, "ready", ready.Phase)
	require.Contains(t, ready.URL, "?ticket=")

	// Verify VaultRoot contains NO web-downloads directory.
	_, err := os.Stat(filepath.Join(f.localDir, "web-downloads"))
	require.ErrorIs(t, err, os.ErrNotExist)

	// While ticket holds the entire budget, a second hosted download is rejected cleanly.
	busyResp := prepareDownload(basePayload())
	assert.Equal(t, http.StatusServiceUnavailable, busyResp.StatusCode)
	var busyProblem struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.UnmarshalRead(busyResp.Body, &busyProblem))
	require.NoError(t, busyResp.Body.Close())
	assert.Equal(t, "hosted_staging_full", busyProblem.Code)

	// Consuming the ticket returns exact bytes and releases the staging budget.
	dlReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.webTS.URL+ready.URL, nil)
	require.NoError(t, err)
	dlResp, err := f.webTS.Client().Do(dlReq)
	require.NoError(t, err)
	dlBody, err := io.ReadAll(dlResp.Body)
	require.NoError(t, err)
	require.NoError(t, dlResp.Body.Close())
	require.Equal(t, http.StatusOK, dlResp.StatusCode)
	assert.Equal(t, fileText, string(dlBody))

	// 2. Stale revision returns 409 problem JSON before NDJSON.
	stale := basePayload()
	stale["revision"] = node.Revision + 99
	staleResp := prepareDownload(stale)
	assert.Equal(t, http.StatusConflict, staleResp.StatusCode)
	assert.Equal(t, "application/problem+json", staleResp.Header.Get("Content-Type"))
	_ = staleResp.Body.Close()

	// 3. Upstream 206 Partial Content is rejected before NDJSON.
	f.mu.Lock()
	f.contentOverride = func(w http.ResponseWriter, r *http.Request) bool {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("partial"))
		return true
	}
	f.mu.Unlock()
	partialResp := prepareDownload(basePayload())
	assert.Equal(t, http.StatusBadGateway, partialResp.StatusCode)
	_ = partialResp.Body.Close()

	// 4. Upstream omitting Content-Digest trailer fails verification (no ticket issued).
	f.mu.Lock()
	f.contentOverride = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set(api.ContentVersionHeader, node.CurrentVersionID)
		w.Header().Set(api.BlobHashHeader, node.BlobHash)
		w.Header().Set(api.BlobSizeHeader, strconv.FormatInt(node.Size, 10))
		w.Header().Set("Trailer", "Content-Digest")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(fileText))
		// Deliberately omit Content-Digest trailer.
		return true
	}
	f.mu.Unlock()
	missingTrailerResp := prepareDownload(basePayload())
	require.Equal(t, http.StatusOK, missingTrailerResp.StatusCode)
	missingEvents := readEvents(missingTrailerResp.Body)
	require.NoError(t, missingTrailerResp.Body.Close())
	require.NotEmpty(t, missingEvents)
	last := missingEvents[len(missingEvents)-1]
	assert.Equal(t, "error", last.Phase)
	assert.Equal(t, "content_verification_failed", last.Code)
	assert.Empty(t, last.URL)
	f.mu.Lock()
	f.contentOverride = nil
	f.mu.Unlock()

	// 4b. Corrupt PNG fails staged image preview validation (no ticket issued).
	corruptPNG := f.addHostedFile("/bad.png", "not a png", "image/png")
	corruptResp := prepareDownload(map[string]any{
		"provider":        "work",
		"vault_id":        f.vaultID.String(),
		"config_revision": f.configRev,
		"node_id":         corruptPNG.ID,
		"revision":        corruptPNG.Revision,
		"version_id":      corruptPNG.CurrentVersionID,
		"blob_hash":       corruptPNG.BlobHash,
		"size":            corruptPNG.Size,
		"purpose":         "preview",
	})
	require.Equal(t, http.StatusOK, corruptResp.StatusCode)
	corruptEvents := readEvents(corruptResp.Body)
	require.NoError(t, corruptResp.Body.Close())
	require.NotEmpty(t, corruptEvents)
	assert.Equal(t, "error", corruptEvents[len(corruptEvents)-1].Phase)
	assert.Equal(t, "preview_unsupported", corruptEvents[len(corruptEvents)-1].Code)
	assert.Empty(t, corruptEvents[len(corruptEvents)-1].URL)

	// 5. Pending approval returns 403 problem JSON with approval_url BEFORE NDJSON.
	f2 := newHostedBrowserFixture(t, nil)
	node2 := f2.addHostedFile("/gated.txt", "gated", "text/plain")
	f2.mu.Lock()
	f2.approved = false
	f2.mu.Unlock()
	token2 := f2.issueLauncherSession()
	raw2, err := json.Marshal(map[string]any{
		"provider":        "work",
		"vault_id":        f2.vaultID.String(),
		"config_revision": f2.configRev,
		"node_id":         node2.ID,
		"revision":        node2.Revision,
		"version_id":      node2.CurrentVersionID,
		"blob_hash":       node2.BlobHash,
		"size":            node2.Size,
	})
	require.NoError(t, err)
	req2, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f2.webTS.URL+"/api/daemon/web-download", bytes.NewReader(raw2))
	require.NoError(t, err)
	req2.Header.Set(api.WebSessionHeader, token2)
	req2.Header.Set("Origin", f2.webTS.URL)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := f2.webTS.Client().Do(req2)
	require.NoError(t, err)
	var approvalProblem struct {
		Code        string `json:"code"`
		ApprovalURL string `json:"approval_url"`
	}
	require.NoError(t, json.UnmarshalRead(resp2.Body, &approvalProblem))
	require.NoError(t, resp2.Body.Close())
	assert.Equal(t, http.StatusForbidden, resp2.StatusCode)
	assert.Equal(t, "approval_required", approvalProblem.Code)
	assert.Equal(t, "https://vaults.example.test/approve/req-1", approvalProblem.ApprovalURL)
}

func TestHostedWebUploadLifecycleAndIsolation(t *testing.T) {
	t.Parallel()
	gate := api.NewOperationGate()
	f := newHostedBrowserFixture(t, func(d *api.Deps) {
		d.Gate = gate
	})
	f.mu.Lock()
	f.approved = false
	f.mu.Unlock()

	token := f.issueLauncherSession()
	conn := f.dialHostedUpload(f.webTS.URL, token, nil, "")

	type wsResp struct {
		Type         string             `json:"type"`
		RequestID    string             `json:"request_id"`
		VerifiedSize int64              `json:"verified_size"`
		Status       int                `json:"status"`
		Code         string             `json:"code"`
		Detail       string             `json:"detail"`
		ApprovalURL  string             `json:"approval_url"`
		Receipt      *api.UploadReceipt `json:"receipt"`
	}
	readTerminal := func(reqID string) wsResp {
		t.Helper()
		var lastForwarded int64
		for {
			var out wsResp
			require.NoError(t, wsjson.Read(t.Context(), conn, &out))
			if out.Type == "upload_progress" {
				assert.Equal(t, reqID, out.RequestID)
				assert.Greater(t, out.VerifiedSize, lastForwarded)
				lastForwarded = out.VerifiedSize
				continue
			}
			return out
		}
	}

	content := []byte("hosted upload payload\n")
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])

	// 1. Preflight approval_required returns type: "error" WITH approval_url before ready.
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
		"type":            "begin",
		"request_id":      "req-approval",
		"provider":        "work",
		"vault_id":        f.vaultID.String(),
		"config_revision": f.configRev,
		"parent_id":       1,
		"name":            "plan.txt",
		"mime_type":       "text/plain",
		"expected_hash":   hash,
		"expected_size":   len(content),
	}))
	var msg wsResp
	require.NoError(t, wsjson.Read(t.Context(), conn, &msg))
	assert.Equal(t, "error", msg.Type)
	assert.Equal(t, http.StatusForbidden, msg.Status)
	assert.Equal(t, "approval_required", msg.Code)
	assert.Equal(t, "https://vaults.example.test/approve/req-1", msg.ApprovalURL)

	// 2. Explicit cancel-upload returns 204.
	cancelReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		f.webTS.URL+"/api/v1/providers/work/vaults/"+f.vaultID.String()+"/cancel-upload", nil)
	require.NoError(t, err)
	cancelReq.Header.Set(api.WebSessionHeader, token)
	cancelReq.Header.Set("Origin", f.webTS.URL)
	cancelResp, err := f.webTS.Client().Do(cancelReq)
	require.NoError(t, err)
	require.NoError(t, cancelResp.Body.Close())
	assert.Equal(t, http.StatusNoContent, cancelResp.StatusCode)

	// 3. Approve and hold local maintenance gate; hosted upload must NOT wait on local gate.
	f.mu.Lock()
	f.approved = true
	f.mu.Unlock()
	held := make(chan struct{})
	release := make(chan struct{})
	maintDone := make(chan error, 1)
	go func() {
		maintDone <- gate.MaintainContext(t.Context(), func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		assert.NoError(t, <-maintDone)
	})

	// 4. Direct parent_id upload commits ("added"), and retry converges ("skipped").
	for i, wantStatus := range []string{"added", "skipped"} {
		reqID := fmt.Sprintf("req-direct-%d", i)
		require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
			"type":            "begin",
			"request_id":      reqID,
			"provider":        "work",
			"vault_id":        f.vaultID.String(),
			"config_revision": f.configRev,
			"parent_id":       1,
			"name":            "plan.txt",
			"mime_type":       "text/plain",
			"expected_hash":   hash,
			"expected_size":   len(content),
			"modified_time":   int64(1580637600000),
		}))
		require.NoError(t, wsjson.Read(t.Context(), conn, &msg))
		require.Equal(t, "ready", msg.Type)
		require.NoError(t, conn.Write(t.Context(), websocket.MessageBinary, content))
		require.NoError(t, wsjson.Write(t.Context(), conn, map[string]string{"type": "end", "request_id": reqID}))
		msg = readTerminal(reqID)
		require.Equal(t, "receipt", msg.Type)
		require.NotNil(t, msg.Receipt)
		assert.Equal(t, wantStatus, msg.Receipt.Status)
		assert.Equal(t, hash, msg.Receipt.ComputedHash)
		assert.Equal(t, "plan.txt", msg.Receipt.Node.Name)
		// The hosted vault keeps the file's own date.
		page, err := f.hostedStore.NodeProvenance(t.Context(), msg.Receipt.Node.ID, 1, 0)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		assert.Equal(t, new("2020-02-02T10:00:00Z"), page.Items[0].OriginalMTime)
	}

	// 5. Nested folder upload via parent_path creates missing directories on hosted vault.
	nestedContent := []byte("nested note\n")
	nestedSum := sha256.Sum256(nestedContent)
	nestedHash := hex.EncodeToString(nestedSum[:])
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
		"type":            "begin",
		"request_id":      "req-nested",
		"provider":        "work",
		"vault_id":        f.vaultID.String(),
		"config_revision": f.configRev,
		"parent_path":     "/Projects/Q4",
		"name":            "summary.md",
		"mime_type":       "text/markdown",
		"expected_hash":   nestedHash,
		"expected_size":   len(nestedContent),
		"modified_time":   int64(1580637600000),
	}))
	require.NoError(t, wsjson.Read(t.Context(), conn, &msg))
	require.Equal(t, "ready", msg.Type)
	require.NoError(t, conn.Write(t.Context(), websocket.MessageBinary, nestedContent))
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]string{"type": "end", "request_id": "req-nested"}))
	msg = readTerminal("req-nested")
	require.Equal(t, "receipt", msg.Type)
	require.NotNil(t, msg.Receipt)
	assert.Equal(t, "added", msg.Receipt.Status)
	assert.Equal(t, "summary.md", msg.Receipt.Node.Name)
	resolved, err := f.hostedStore.NodeByPath(t.Context(), "/Projects/Q4/summary.md")
	require.NoError(t, err)
	assert.Equal(t, msg.Receipt.Node.ID, resolved.ID)
	nested, err := f.hostedStore.NodeProvenance(t.Context(), resolved.ID, 1, 0)
	require.NoError(t, err)
	require.Len(t, nested.Items, 1)
	assert.Equal(t, new("2020-02-02T10:00:00Z"), nested.Items[0].OriginalMTime)

	// 6. Config revision mismatch fails closed with 409 provider_reconfigured before ready.
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
		"type":            "begin",
		"request_id":      "req-rev",
		"provider":        "work",
		"vault_id":        f.vaultID.String(),
		"config_revision": strings.Repeat("0", 64),
		"parent_id":       1,
		"name":            "stale.txt",
		"mime_type":       "text/plain",
		"expected_hash":   hash,
		"expected_size":   len(content),
	}))
	require.NoError(t, wsjson.Read(t.Context(), conn, &msg))
	assert.Equal(t, "error", msg.Type)
	assert.Equal(t, http.StatusConflict, msg.Status)
	assert.Equal(t, "provider_reconfigured", msg.Code)

	// 7. CommitUpload refusal (403 upload_refused) vs undecided (503 upload_undecided).
	for _, tc := range []struct {
		mode       string
		wantStatus int
		wantCode   string
	}{
		{"refuse", http.StatusForbidden, "upload_refused"},
		{"undecide", http.StatusServiceUnavailable, "upload_undecided"},
	} {
		f.mu.Lock()
		f.commitMode = tc.mode
		f.mu.Unlock()
		payload := []byte("payload-" + tc.mode)
		s := sha256.Sum256(payload)
		reqID := "req-" + tc.mode
		require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
			"type":            "begin",
			"request_id":      reqID,
			"provider":        "work",
			"vault_id":        f.vaultID.String(),
			"config_revision": f.configRev,
			"parent_id":       1,
			"name":            tc.mode + ".txt",
			"mime_type":       "text/plain",
			"expected_hash":   hex.EncodeToString(s[:]),
			"expected_size":   len(payload),
		}))
		require.NoError(t, wsjson.Read(t.Context(), conn, &msg))
		require.Equal(t, "ready", msg.Type)
		require.NoError(t, conn.Write(t.Context(), websocket.MessageBinary, payload))
		require.NoError(t, wsjson.Write(t.Context(), conn, map[string]string{"type": "end", "request_id": reqID}))
		msg = readTerminal(reqID)
		assert.Equal(t, "error", msg.Type, tc.mode)
		assert.Equal(t, tc.wantStatus, msg.Status, tc.mode)
		assert.Equal(t, tc.wantCode, msg.Code, tc.mode)
	}
	f.mu.Lock()
	f.commitMode = ""
	f.mu.Unlock()

	// 8. Complete payload disconnected without an end frame never commits on the hosted vault.
	aborted := []byte("never-commit-me")
	uploadPayloadSeen := make(chan struct{}, 1)
	uploadDone := make(chan struct{}, 1)
	f.mu.Lock()
	f.uploadWatchNeedle = aborted
	f.uploadPayloadSeen = uploadPayloadSeen
	f.uploadDone = uploadDone
	f.mu.Unlock()
	abortedSum := sha256.Sum256(aborted)
	require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
		"type":            "begin",
		"request_id":      "req-abort",
		"provider":        "work",
		"vault_id":        f.vaultID.String(),
		"config_revision": f.configRev,
		"parent_id":       1,
		"name":            "aborted.txt",
		"mime_type":       "text/plain",
		"expected_hash":   hex.EncodeToString(abortedSum[:]),
		"expected_size":   len(aborted),
	}))
	require.NoError(t, wsjson.Read(t.Context(), conn, &msg))
	require.Equal(t, "ready", msg.Type)
	// Send every valid byte and wait for the upstream upload handler to receive
	// them so only the missing terminal "end" frame prevents commit.
	require.NoError(t, conn.Write(t.Context(), websocket.MessageBinary, aborted))
	select {
	case <-uploadPayloadSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for upstream upload handler to receive aborted payload")
	}
	require.NoError(t, conn.CloseNow())

	// Synchronize on the upstream upload handler finishing before checking the store.
	select {
	case <-uploadDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for aborted upstream upload handler to exit")
	}
	f.mu.Lock()
	f.uploadWatchNeedle = nil
	f.uploadPayloadSeen = nil
	f.uploadDone = nil
	f.mu.Unlock()

	_, err = f.hostedStore.NodeByPath(t.Context(), "/aborted.txt")
	assert.ErrorIs(t, err, corestore.ErrNotFound)
}

type needleWatchBody struct {
	io.ReadCloser

	needle   []byte
	seen     chan struct{}
	buf      []byte
	signaled bool
}

func (b *needleWatchBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && !b.signaled {
		b.buf = append(b.buf, p[:n]...)
		if bytes.Contains(b.buf, b.needle) {
			b.signaled = true
			select {
			case b.seen <- struct{}{}:
			default:
			}
		}
	}
	return n, err
}

func TestHostedWebUploadCollisionSuffixedAndRenamedReceipts(t *testing.T) {
	t.Parallel()
	f := newHostedBrowserFixture(t, nil)

	// Seed an existing /report.txt with different content.
	f.addHostedFile("/report.txt", "original-report-content", "text/plain")

	token := f.issueLauncherSession()
	conn := f.dialHostedUpload(f.webTS.URL, token, nil, "")

	// 1. Uploading different bytes under the same name commits a collision-suffixed file.
	second := []byte("second-report-content")
	secondSum := sha256.Sum256(second)
	secondHash := hex.EncodeToString(secondSum[:])

	sendUpload := func(reqID string) struct {
		Type    string             `json:"type"`
		Status  int                `json:"status"`
		Code    string             `json:"code"`
		Detail  string             `json:"detail"`
		Receipt *api.UploadReceipt `json:"receipt"`
	} {
		t.Helper()
		require.NoError(t, wsjson.Write(t.Context(), conn, map[string]any{
			"type":            "begin",
			"request_id":      reqID,
			"provider":        "work",
			"vault_id":        f.vaultID.String(),
			"config_revision": f.configRev,
			"parent_id":       1,
			"name":            "report.txt",
			"mime_type":       "text/plain",
			"expected_hash":   secondHash,
			"expected_size":   len(second),
		}))
		var ready struct {
			Type string `json:"type"`
		}
		require.NoError(t, wsjson.Read(t.Context(), conn, &ready))
		require.Equal(t, "ready", ready.Type)
		require.NoError(t, conn.Write(t.Context(), websocket.MessageBinary, second))
		require.NoError(t, wsjson.Write(t.Context(), conn, map[string]string{"type": "end", "request_id": reqID}))
		var out struct {
			Type         string             `json:"type"`
			RequestID    string             `json:"request_id"`
			VerifiedSize int64              `json:"verified_size"`
			Status       int                `json:"status"`
			Code         string             `json:"code"`
			Detail       string             `json:"detail"`
			Receipt      *api.UploadReceipt `json:"receipt"`
		}
		var lastForwarded int64
		for {
			out = struct {
				Type         string             `json:"type"`
				RequestID    string             `json:"request_id"`
				VerifiedSize int64              `json:"verified_size"`
				Status       int                `json:"status"`
				Code         string             `json:"code"`
				Detail       string             `json:"detail"`
				Receipt      *api.UploadReceipt `json:"receipt"`
			}{}
			require.NoError(t, wsjson.Read(t.Context(), conn, &out))
			if out.Type == "upload_progress" {
				assert.Equal(t, reqID, out.RequestID)
				assert.Greater(t, out.VerifiedSize, lastForwarded)
				lastForwarded = out.VerifiedSize
				continue
			}
			break
		}
		return struct {
			Type    string             `json:"type"`
			Status  int                `json:"status"`
			Code    string             `json:"code"`
			Detail  string             `json:"detail"`
			Receipt *api.UploadReceipt `json:"receipt"`
		}{
			Type:    out.Type,
			Status:  out.Status,
			Code:    out.Code,
			Detail:  out.Detail,
			Receipt: out.Receipt,
		}
	}

	added := sendUpload("req-collide-1")
	require.Equal(t, "receipt", added.Type, added.Detail)
	require.NotNil(t, added.Receipt)
	assert.Equal(t, "added", added.Receipt.Status)
	assert.Equal(t, "report (2).txt", added.Receipt.Node.Name)

	// 2. Retrying the same bytes under the original name accepts the skipped suffixed receipt.
	skipped := sendUpload("req-collide-2")
	require.Equal(t, "receipt", skipped.Type, skipped.Detail)
	require.NotNil(t, skipped.Receipt)
	assert.Equal(t, "skipped", skipped.Receipt.Status)
	assert.Equal(t, "report (2).txt", skipped.Receipt.Node.Name)
}

func TestHostedWebDownloadRejectsFileOverStagingLimit(t *testing.T) {
	t.Parallel()
	const fileText = "this file is deliberately longer than the 32-byte staging cap configured for this test"
	f := newHostedBrowserFixture(t, func(d *api.Deps) {
		d.HostedStagingMaxBytes = 32
	})
	node := f.addHostedFile("/oversized.txt", fileText, "text/plain")
	token := f.issueLauncherSession()

	body, err := json.Marshal(map[string]any{
		"provider":        "work",
		"vault_id":        f.vaultID.String(),
		"config_revision": f.configRev,
		"node_id":         node.ID,
		"version_id":      node.CurrentVersionID,
		"revision":        node.Revision,
		"blob_hash":       node.BlobHash,
		"size":            node.Size,
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.webTS.URL+"/api/daemon/web-download", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set(api.WebSessionHeader, token)
	req.Header.Set("Origin", f.webTS.URL)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.webTS.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	var problem struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.UnmarshalRead(resp.Body, &problem))
	assert.Equal(t, "hosted_download_too_large", problem.Code)
}

func TestHostedDownloadStagingSweepProtectsLiveAndSymlinkLocks(t *testing.T) {
	t.Parallel()
	f := newHostedBrowserFixture(t, nil)
	node := f.addHostedFile("/sweep.txt", "sweep-trigger", "text/plain")
	token := f.issueLauncherSession()

	// 1. Abandoned directory with regular unlocked .lock -> should be swept.
	abandoned := filepath.Join(f.stagingDir, "docbank-hosted-dl-999999-abandoned")
	require.NoError(t, os.MkdirAll(abandoned, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(abandoned, ".lock"), nil, 0o600))

	// 2. Live directory with actively held .lock -> must survive.
	live := filepath.Join(f.stagingDir, "docbank-hosted-dl-999999-live")
	require.NoError(t, os.MkdirAll(live, 0o700))
	liveLock := flock.New(filepath.Join(live, ".lock"))
	locked, err := liveLock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { _ = liveLock.Unlock() })

	// 3. Directory with symlinked .lock -> must not follow or sweep.
	outsideTarget := filepath.Join(t.TempDir(), "outside-target")
	symlinkDir := filepath.Join(f.stagingDir, "docbank-hosted-dl-999999-symlink")
	require.NoError(t, os.MkdirAll(symlinkDir, 0o700))
	symlinkCreated := os.Symlink(outsideTarget, filepath.Join(symlinkDir, ".lock")) == nil

	body, err := json.Marshal(map[string]any{
		"provider":        "work",
		"vault_id":        f.vaultID.String(),
		"config_revision": f.configRev,
		"node_id":         node.ID,
		"version_id":      node.CurrentVersionID,
		"revision":        node.Revision,
		"blob_hash":       node.BlobHash,
		"size":            node.Size,
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.webTS.URL+"/api/daemon/web-download", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set(api.WebSessionHeader, token)
	req.Header.Set("Origin", f.webTS.URL)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.webTS.Client().Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)

	_, err = os.Stat(abandoned)
	require.ErrorIs(t, err, os.ErrNotExist, "abandoned staging directory should be swept")
	_, err = os.Stat(live)
	require.NoError(t, err, "actively locked staging directory must stay intact")
	if symlinkCreated {
		_, err = os.Stat(symlinkDir)
		require.NoError(t, err, "directory with symlinked .lock must not be swept")
		_, err = os.Stat(outsideTarget)
		require.ErrorIs(t, err, os.ErrNotExist, "symlink target outside staging must never be created")
	}
}

func TestHostedUpstreamProblemMultibyteTruncationProducesValidJSON(t *testing.T) {
	t.Parallel()
	f := newHostedBrowserFixture(t, nil)
	token := f.issueLauncherSession()

	// "a" + 600 two-byte UTF-8 runes puts byte offset 1024 in the middle of a rune.
	longDetail := "a" + strings.Repeat("é", 600)
	f.mu.Lock()
	f.upstreamOverride = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/v1/path" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.MarshalWrite(w, map[string]any{
				"status": 422,
				"code":   "validation",
				"detail": longDetail,
			})
			return true
		}
		return false
	}
	f.mu.Unlock()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.webTS.URL+"/hosted/work/"+f.vaultID.String()+"/api/v1/path?path=/", nil)
	require.NoError(t, err)
	req.Header.Set(api.WebSessionHeader, token)
	resp, err := f.webTS.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)

	var problem struct {
		Status int    `json:"status"`
		Code   string `json:"code"`
		Detail string `json:"detail"`
	}
	require.NoError(t, json.UnmarshalRead(resp.Body, &problem))
	assert.Equal(t, "validation", problem.Code)
	assert.NotEmpty(t, problem.Detail)
	assert.LessOrEqual(t, len(problem.Detail), 1024)
	assert.True(t, utf8.ValidString(problem.Detail))
}
