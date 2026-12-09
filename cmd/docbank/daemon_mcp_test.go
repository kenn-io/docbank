package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	docmcp "go.kenn.io/docbank/internal/mcp"
	"go.kenn.io/kit/safefileio"
)

func daemonMCPEnvironment(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DOCBANK_API_PORT", "0")
	t.Setenv("DOCBANK_BIND_ADDR", "127.0.0.1")
	for _, name := range []string{"DOCBANK_API_KEY", "DOCBANK_API_KEY_FILE", "DOCBANK_ALLOWED_HOSTS",
		"DOCBANK_MCP_HTTP_ENABLED", "DOCBANK_MCP_HTTP_PORT", "DOCBANK_MCP_HTTP_TOKEN", "DOCBANK_MCP_HTTP_TOKEN_FILE",
		"DOCBANK_MCP_HTTP_ALLOWED_HOSTS"} {
		t.Setenv(name, "")
	}
	return root
}

func unusedMCPAddress(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
}

func assertDaemonMCPCleanedUp(t *testing.T, root string, addresses ...string) {
	t.Helper()
	for _, address := range addresses {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
		require.NoError(t, err, "released listener %s", address)
		require.NoError(t, listener.Close())
	}
	records, err := daemonconn.RuntimeStore(root).List()
	require.NoError(t, err)
	assert.Empty(t, records)
	layout := home.Layout{Root: root}
	heldRoot, lock, err := layout.OpenAndLockExclusive()
	require.NoError(t, err, "vault ownership must be released")
	require.NoError(t, lock.Release())
	require.NoError(t, heldRoot.Close())
}

func postDaemonMCP(t *testing.T, url, host, bearer, method string) (int, string) {
	t.Helper()
	params := map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion":    docmcp.ProtocolVersion,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}}
	if method == "tools/call" {
		params["name"] = "get_vault_info"
		params["arguments"] = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	request.Host = host
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Protocol-Version", docmcp.ProtocolVersion)
	request.Header.Set("Mcp-Method", method)
	if method == "tools/call" {
		request.Header.Set("Mcp-Name", "get_vault_info")
	}
	request.Header.Set("Authorization", "Bearer "+bearer)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(data)
}

func TestDaemonMCPHTTPReadsSameVaultAndShutsDown(t *testing.T) {
	for _, test := range []struct {
		name     string
		separate bool
	}{{name: "shared API port"}, {name: "separate port", separate: true}} {
		t.Run(test.name, func(t *testing.T) {
			root := daemonMCPEnvironment(t)
			separate := ""
			if test.separate {
				separate = unusedMCPAddress(t)
				_, port, err := net.SplitHostPort(separate)
				require.NoError(t, err)
				t.Setenv("DOCBANK_MCP_HTTP_PORT", port)
			}
			// Hosting is on by default for a loopback API once the token resolves.
			t.Setenv("DOCBANK_MCP_HTTP_TOKEN", "synthetic-mcp-bearer")
			t.Setenv("DOCBANK_MCP_HTTP_ALLOWED_HOSTS", "docbank:7341")
			if test.separate {
				t.Setenv("DOCBANK_MCP_HTTP_ENABLED", "true")
			}
			stop := startServe(t)
			record := waitForDaemon(t, root)
			connection := daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
			info, err := connection.API().VaultInfo(t.Context())
			require.NoError(t, err)
			mcpAddress := record.Address
			if test.separate {
				mcpAddress = separate
			}
			status, data := postDaemonMCP(t, "http://"+mcpAddress+"/mcp", "docbank:7341", "synthetic-mcp-bearer", "server/discover")
			require.Equal(t, http.StatusOK, status, data)
			var discovery struct {
				Result struct {
					Meta map[string]sdkmcp.Implementation `json:"_meta"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal([]byte(data), &discovery))
			declared := discovery.Result.Meta[sdkmcp.MetaKeyServerInfo]
			assert.Equal(t, "https://docbank.ai", declared.WebsiteURL)
			require.Len(t, declared.Icons, 1)
			const prefix = "data:image/png;base64,"
			require.True(t, strings.HasPrefix(declared.Icons[0].Source, prefix))
			declaredIcon, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(declared.Icons[0].Source, prefix))
			require.NoError(t, err)
			for _, call := range []struct {
				name, bearer, host string
				status             int
			}{
				{"valid", "synthetic-mcp-bearer", "docbank:7341", http.StatusOK},
				{"missing token", "", "docbank:7341", http.StatusUnauthorized},
				{"API key", record.Metadata["api_key"], "docbank:7341", http.StatusUnauthorized},
				{"unlisted Host", "synthetic-mcp-bearer", "unlisted.example", http.StatusForbidden},
			} {
				status, data := postDaemonMCP(t, "http://"+mcpAddress+"/mcp", call.host, call.bearer, "tools/call")
				require.Equal(t, call.status, status, "%s: %s", call.name, data)
				if call.status == http.StatusOK {
					var wire struct {
						Result struct {
							Meta    map[string]sdkmcp.Implementation `json:"_meta"`
							IsError bool                             `json:"isError"`
							Content struct {
								VaultID string `json:"vault_id"`
							} `json:"structuredContent"`
						} `json:"result"`
					}
					require.NoError(t, json.Unmarshal([]byte(data), &wire))
					assert.False(t, wire.Result.IsError, data)
					assert.Equal(t, info.VaultID, wire.Result.Content.VaultID, data)
					identity := wire.Result.Meta[sdkmcp.MetaKeyServerInfo]
					assert.Equal(t, "docbank", identity.Name)
					assert.Equal(t, "Docbank", identity.Title)
					assert.Equal(t, declared.Version, identity.Version)
					assert.Empty(t, identity.WebsiteURL)
					assert.Empty(t, identity.Icons)
				}
			}
			image, err := png.Decode(bytes.NewReader(declaredIcon))
			require.NoError(t, err)
			assert.Equal(t, 256, image.Bounds().Dx())
			assert.Equal(t, 256, image.Bounds().Dy())
			for _, path := range []string{"/icon.png", "/favicon.ico"} {
				request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+mcpAddress+path, nil)
				require.NoError(t, err)
				response, err := http.DefaultClient.Do(request)
				require.NoError(t, err)
				data, err := io.ReadAll(response.Body)
				require.NoError(t, response.Body.Close())
				require.NoError(t, err)
				assert.Equal(t, http.StatusOK, response.StatusCode)
				assert.Equal(t, "image/png", response.Header.Get("Content-Type"))
				assert.Equal(t, declaredIcon, data)
			}
			// Legacy 2025-11-25 clients can initialize and call tools over the same
			// authenticated stateless endpoint.
			legacyInitReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+mcpAddress+"/mcp",
				strings.NewReader(`{"jsonrpc":"2.0","id":10,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"synthetic-legacy","version":"1.0.0"}}}`))
			require.NoError(t, err)
			legacyInitReq.Host = "docbank:7341"
			legacyInitReq.Header.Set("Content-Type", "application/json")
			legacyInitReq.Header.Set("Accept", "application/json, text/event-stream")
			legacyInitReq.Header.Set("Authorization", "Bearer synthetic-mcp-bearer")
			legacyInitResp, err := http.DefaultClient.Do(legacyInitReq)
			require.NoError(t, err)
			legacyInitBody, err := io.ReadAll(legacyInitResp.Body)
			require.NoError(t, legacyInitResp.Body.Close())
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, legacyInitResp.StatusCode, string(legacyInitBody))
			assert.Empty(t, legacyInitResp.Header.Get("Mcp-Session-Id"))
			var legacyInit struct {
				Result struct {
					ProtocolVersion string `json:"protocolVersion"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal(legacyInitBody, &legacyInit))
			assert.Equal(t, "2025-11-25", legacyInit.Result.ProtocolVersion)

			legacyCallReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+mcpAddress+"/mcp",
				strings.NewReader(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"get_vault_info","arguments":{}}}`))
			require.NoError(t, err)
			legacyCallReq.Host = "docbank:7341"
			legacyCallReq.Header.Set("Content-Type", "application/json")
			legacyCallReq.Header.Set("Accept", "application/json, text/event-stream")
			legacyCallReq.Header.Set("Mcp-Protocol-Version", "2025-11-25")
			legacyCallReq.Header.Set("Authorization", "Bearer synthetic-mcp-bearer")
			legacyCallResp, err := http.DefaultClient.Do(legacyCallReq)
			require.NoError(t, err)
			legacyCallBody, err := io.ReadAll(legacyCallResp.Body)
			require.NoError(t, legacyCallResp.Body.Close())
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, legacyCallResp.StatusCode, string(legacyCallBody))
			var legacyCall struct {
				Result struct {
					IsError bool `json:"isError"`
					Content struct {
						VaultID string `json:"vault_id"`
					} `json:"structuredContent"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal(legacyCallBody, &legacyCall))
			assert.False(t, legacyCall.Result.IsError, string(legacyCallBody))
			assert.Equal(t, info.VaultID, legacyCall.Result.Content.VaultID, string(legacyCallBody))

			// The MCP bearer never authorizes the API beside it.
			_, err = daemonconn.New("http://"+record.Address, "synthetic-mcp-bearer").API().VaultInfo(t.Context())
			require.Error(t, err)
			stop()
			addresses := []string{record.Address}
			if test.separate {
				addresses = append(addresses, separate)
			}
			assertDaemonMCPCleanedUp(t, root, addresses...)
		})
	}
}

func TestDaemonMCPHTTPStartupFailuresReleaseOwnership(t *testing.T) {
	for _, test := range []struct{ name, config, token, port, message string }{
		{name: "invalid port", port: "70000", message: "DOCBANK_MCP_HTTP_PORT"},
		{name: "unknown config", config: "[mcp.http]\nbogus=true\n", message: "unknown key"},
		{name: "missing binding", message: "credential_binding is required"},
		{name: "equal API key", token: "synthetic-api-key", message: "must differ"},
		{name: "occupied port", token: "synthetic-mcp-bearer", message: "listen for MCP HTTP"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := daemonMCPEnvironment(t)
			t.Setenv("DOCBANK_API_KEY", "synthetic-api-key")
			t.Setenv("DOCBANK_MCP_HTTP_ENABLED", "true")
			if test.name == "occupied port" {
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
				require.NoError(t, err)
				t.Cleanup(func() { _ = listener.Close() })
				_, test.port, err = net.SplitHostPort(listener.Addr().String())
				require.NoError(t, err)
			}
			t.Setenv("DOCBANK_MCP_HTTP_PORT", test.port)
			t.Setenv("DOCBANK_MCP_HTTP_TOKEN", test.token)
			if test.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(test.config), 0o600))
			}
			err := runServe(t.Context())
			require.ErrorContains(t, err, test.message)
			assert.NotContains(t, err.Error(), "synthetic-api-key")
			assert.NotContains(t, err.Error(), "synthetic-mcp-bearer")
			assertDaemonMCPCleanedUp(t, root)
		})
	}
}

func TestDaemonMCPHTTPNotHostedWithoutUsableCredentialOrWhenDisabled(t *testing.T) {
	for _, test := range []struct{ name, enabled, tokenFile, token string }{
		{name: "default with unreadable credential", tokenFile: "missing"},
		{name: "explicitly disabled", enabled: "false", token: "synthetic-mcp-bearer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := daemonMCPEnvironment(t)
			t.Setenv("DOCBANK_MCP_HTTP_ENABLED", test.enabled)
			t.Setenv("DOCBANK_MCP_HTTP_TOKEN", test.token)
			if test.tokenFile != "" {
				t.Setenv("DOCBANK_MCP_HTTP_TOKEN_FILE", filepath.Join(root, test.tokenFile))
			}
			stop := startServe(t)
			record := waitForDaemon(t, root)
			status, data := postDaemonMCP(t, "http://"+record.Address+"/mcp", record.Address, "synthetic-mcp-bearer", "tools/call")
			assert.Equal(t, http.StatusUnauthorized, status, data)
			stop()
			assertDaemonMCPCleanedUp(t, root, record.Address)
		})
	}
}

func TestDaemonMCPHTTPUsesEnvironmentOverriddenPort(t *testing.T) {
	root := daemonMCPEnvironment(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[mcp.http]\nport = 70000\n"), 0o600))
	t.Setenv("DOCBANK_MCP_HTTP_PORT", "0")
	t.Setenv("DOCBANK_MCP_HTTP_ENABLED", "true")
	t.Setenv("DOCBANK_MCP_HTTP_TOKEN", "synthetic-mcp-bearer")
	stop := startServe(t)
	record := waitForDaemon(t, root)
	status, data := postDaemonMCP(t, "http://"+record.Address+"/mcp", record.Address, "synthetic-mcp-bearer", "tools/call")
	assert.Equal(t, http.StatusOK, status, data)
	stop()
	assertDaemonMCPCleanedUp(t, root, record.Address)
}

func TestDaemonMCPHTTPDisablesBackgroundIdleTimeout(t *testing.T) {
	root := daemonMCPEnvironment(t)
	t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
	t.Setenv("DOCBANK_MCP_HTTP_TOKEN", "synthetic-mcp-bearer")
	stop, daemon := startServeReady(t)
	record := waitForDaemon(t, root)
	for _, job := range daemon.jobs.Snapshot() {
		assert.NotEqual(t, idleTimeoutJob, job.Name, "hosted MCP must keep a background daemon alive")
	}
	stop()
	assertDaemonMCPCleanedUp(t, root, record.Address)
}

// The drain tests serve over in-memory listeners inside synctest bubbles, so
// the drain deadlines run on fake time.

// runDaemonHTTP serves until stop closes, a listener fails, or ctx ends, and
// then drains under the daemon's shutdown deadline, as the daemon's start and
// stop hooks do.
func runDaemonHTTP(ctx context.Context, stop <-chan struct{}, servers []servingHTTP,
	drainMCP func(context.Context) error, stopJobs func(), shutdownAPI func(context.Context) error,
) error {
	serving := newDaemonHTTP(servers, drainMCP, stopJobs, shutdownAPI)
	failed := make(chan struct{})
	serving.serve(sync.OnceFunc(func() { close(failed) }))
	select {
	case <-stop:
	case <-failed:
	case <-ctx.Done():
	}
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), daemonconn.ShutdownTimeout)
	defer cancel()
	return serving.drain(drainCtx)
}

func TestDaemonMCPHTTPDrainKeepsAPIAvailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		apiListener, mcpListener := newMemListener(), newMemListener()
		apiClient, mcpClient := apiListener.client(), mcpListener.client()
		apiHTTP := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("synthetic-vault")) })}
		started, release := make(chan struct{}), make(chan struct{})
		releaseRead := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseRead)
		mcpHTTP := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			request, requestErr := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://api/", nil)
			if requestErr != nil {
				http.Error(w, "request failed", http.StatusInternalServerError)
				return
			}
			response, requestErr := apiClient.Do(request)
			if requestErr != nil {
				http.Error(w, "API unavailable", http.StatusInternalServerError)
				return
			}
			defer func() { _ = response.Body.Close() }()
			_, _ = io.Copy(w, response.Body)
		})}
		stop, done := make(chan struct{}), make(chan error, 1)
		go func() {
			done <- runDaemonHTTP(t.Context(), stop, []servingHTTP{
				{name: "API", server: apiHTTP, listener: apiListener},
				{name: "MCP HTTP", server: mcpHTTP, listener: mcpListener, drainedFirst: true},
			}, drainHTTPServer(mcpHTTP), func() {}, func(context.Context) error { return nil })
		}()
		t.Cleanup(func() {
			_ = mcpHTTP.Close()
			_ = apiHTTP.Close()
			apiClient.CloseIdleConnections()
			mcpClient.CloseIdleConnections()
		})
		result := make(chan string, 1)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://mcp/", nil)
		require.NoError(t, err)
		go func() {
			response, err := mcpClient.Do(request)
			if err != nil {
				result <- err.Error()
				return
			}
			defer func() { _ = response.Body.Close() }()
			data, _ := io.ReadAll(response.Body)
			result <- string(data)
		}()
		<-started
		close(stop)
		// The drain blocks on the pending read, after Shutdown closed the MCP
		// listener.
		synctest.Wait()
		require.True(t, mcpListener.isClosed(), "the MCP drain must close its listener first")
		require.False(t, apiListener.isClosed(), "the API stays open while MCP drains")
		releaseRead()
		assert.Equal(t, "synthetic-vault", <-result)
		require.NoError(t, <-done)
	})
}

func TestDaemonMCPHTTPSharedDrainKeepsAPIAvailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMemListener()
		client := listener.client()
		const base = "http://daemon"
		api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("synthetic-vault")) })
		started, release := make(chan struct{}), make(chan struct{})
		releaseRead := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseRead)
		var once sync.Once
		gate := docmcp.NewRequestGate()
		mcp := gate.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fixture := false
			once.Do(func() { fixture = true; close(started) })
			if !fixture {
				// A probe admitted before the drain started returns at once.
				w.WriteHeader(http.StatusAccepted)
				return
			}
			<-release
			request, requestErr := http.NewRequestWithContext(r.Context(), http.MethodGet, base+"/api", nil)
			if requestErr != nil {
				http.Error(w, "request failed", http.StatusInternalServerError)
				return
			}
			response, requestErr := client.Do(request)
			if requestErr != nil {
				http.Error(w, "API unavailable", http.StatusInternalServerError)
				return
			}
			defer func() { _ = response.Body.Close() }()
			_, _ = io.Copy(w, response.Body)
		}))
		server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: withMCPRoute(api, mcp)}
		t.Cleanup(func() { _ = server.Close(); client.CloseIdleConnections() })
		stop, done := make(chan struct{}), make(chan error, 1)
		go func() {
			done <- runDaemonHTTP(t.Context(), stop, []servingHTTP{{name: "API", server: server, listener: listener}},
				gate.Shutdown, func() {}, func(context.Context) error { return nil })
		}()
		result := make(chan string, 1)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/mcp", strings.NewReader("{}"))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		go func() {
			response, err := client.Do(request)
			if err != nil {
				result <- err.Error()
				return
			}
			defer func() { _ = response.Body.Close() }()
			data, _ := io.ReadAll(response.Body)
			result <- string(data)
		}()
		<-started
		close(stop)
		// Once the drain starts, new MCP requests are refused on the shared port.
		synctest.Wait()
		request, err = http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/mcp", strings.NewReader("{}"))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		require.NoError(t, err)
		_ = response.Body.Close()
		assert.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
		releaseRead()
		assert.Equal(t, "synthetic-vault", <-result)
		require.NoError(t, <-done)
	})
}

func TestDaemonMCPHTTPSharedDrainIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMemListener()
		client := listener.client()
		started, canceled := make(chan struct{}), make(chan struct{})
		gate := docmcp.NewRequestGate()
		mcp := gate.Wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(canceled)
		}))
		server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: withMCPRoute(http.NotFoundHandler(), mcp)}
		t.Cleanup(func() { _ = server.Close(); client.CloseIdleConnections() })
		stop, done := make(chan struct{}), make(chan error, 1)
		var apiShutdownErr error
		go func() {
			done <- runDaemonHTTP(t.Context(), stop, []servingHTTP{{name: "API", server: server, listener: listener}},
				gate.Shutdown, func() {}, func(ctx context.Context) error {
					// The gate must cancel the stalled read before the API deadline.
					select {
					case <-canceled:
					case <-ctx.Done():
					}
					apiShutdownErr = ctx.Err()
					return nil
				})
		}()
		requestDone := make(chan struct{})
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://daemon/mcp", strings.NewReader("{}"))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		go func() {
			defer close(requestDone)
			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()
			}
		}()
		<-started
		begun := time.Now()
		close(stop)
		err = <-done
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "draining daemon MCP HTTP requests")
		require.NoError(t, apiShutdownErr)
		assert.Less(t, time.Since(begun), daemonconn.HTTPDrainTimeout, "the MCP drain gives up within the daemon's drain budget")
		<-requestDone
	})
}

func TestDaemonMCPHTTPDrainIsBoundedAndClosesActiveRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMemListener()
		client := listener.client()
		started, canceled, jobsStopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
		jobsStoppedBeforeCancel := false
		server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			select {
			case <-jobsStopped:
				jobsStoppedBeforeCancel = true
			default:
			}
			close(canceled)
		})}
		t.Cleanup(func() { _ = server.Close(); client.CloseIdleConnections() })
		stop, done := make(chan struct{}), make(chan error, 1)
		var apiShutdownErr error
		go func() {
			done <- runDaemonHTTP(t.Context(), stop,
				[]servingHTTP{{name: "MCP HTTP", server: server, listener: listener, drainedFirst: true}},
				drainHTTPServer(server), func() { close(jobsStopped) },
				func(ctx context.Context) error { apiShutdownErr = ctx.Err(); return nil })
		}()
		requestDone := make(chan struct{})
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://mcp/", nil)
		require.NoError(t, err)
		go func() {
			defer close(requestDone)
			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()
			}
		}()
		<-started
		close(stop)
		require.ErrorIs(t, <-done, context.DeadlineExceeded)
		// A stalled MCP read must leave the API its own share of the deadline.
		require.NoError(t, apiShutdownErr)
		<-canceled
		assert.True(t, jobsStoppedBeforeCancel, "jobs stop before the MCP drain")
		<-requestDone
	})
}

func TestDaemonMCPHTTPServeFailurePropagatesAndDrainsAPI(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener, apiListener := newMemListener(), newMemListener()
		require.NoError(t, listener.Close())
		mcpHTTP, apiHTTP := &http.Server{ReadHeaderTimeout: 10 * time.Second}, &http.Server{ReadHeaderTimeout: 10 * time.Second}
		err := runDaemonHTTP(t.Context(), nil, []servingHTTP{
			{name: "API", server: apiHTTP, listener: apiListener},
			{name: "MCP HTTP", server: mcpHTTP, listener: listener, drainedFirst: true},
		}, drainHTTPServer(mcpHTTP), func() {}, func(context.Context) error { return nil })
		require.ErrorIs(t, err, net.ErrClosed)
		require.ErrorContains(t, err, "daemon MCP HTTP server")
		// Shutdown can precede the API goroutine's entry into Serve, which then
		// closes the listener as it returns.
		synctest.Wait()
		assert.True(t, apiListener.isClosed(), "the API listener must be released")
	})
}

func TestDaemonMCPHTTPTOMLPortSelectsMountedBinding(t *testing.T) {
	root := daemonMCPEnvironment(t)
	address := unusedMCPAddress(t)
	_, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	secret := filepath.Join(root, "mcp-bearer")
	file, err := safefileio.CreatePrivateFile(secret)
	require.NoError(t, err)
	_, err = file.WriteString("synthetic-mounted-bearer\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	t.Setenv("SYNTHETIC_MCP_BEARER_FILE", secret)
	t.Setenv("SYNTHETIC_MCP_BEARER", "")
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(`[mcp.http]
enabled = true
port = `+port+`
credential_binding = "credential:inbound"
[credential_bindings.inbound]
environment_variable = "SYNTHETIC_MCP_BEARER"
`), 0o600))
	stop := startServe(t)
	record := waitForDaemon(t, root)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address+"/mcp", strings.NewReader("{}"))
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
	stop()
	assertDaemonMCPCleanedUp(t, root, record.Address, address)
}

func TestDaemonHTTPDrainCancelsAndJoinsHandlersTheServerNoLongerTracks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMemListener()
		client := listener.client()
		started, returned := make(chan struct{}), make(chan struct{})
		// net/http stops waiting for a hijacked connection, so Shutdown returns
		// while this handler still runs.
		server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if !assert.NoError(t, err) {
				return
			}
			defer func() { _ = conn.Close() }()
			close(started)
			<-r.Context().Done()
			close(returned)
		})}
		t.Cleanup(func() { _ = server.Close(); client.CloseIdleConnections() })
		stop, done := make(chan struct{}), make(chan error, 1)
		go func() {
			done <- runDaemonHTTP(t.Context(), stop, []servingHTTP{{name: "API", server: server, listener: listener}},
				nil, func() {}, func(context.Context) error { return nil })
		}()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://daemon/", nil)
		require.NoError(t, err)
		go func() {
			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()
			}
		}()
		<-started
		close(stop)
		require.NoError(t, <-done)
		select {
		case <-returned:
		default:
			require.FailNow(t, "drain returned while a request handler was still running")
		}
	})
}

func TestDaemonHTTPDrainNamesAHandlerThatOutlivesTheShutdownDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMemListener()
		client := listener.client()
		started, release := make(chan struct{}), make(chan struct{})
		server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(started)
			// The handler ignores its canceled context.
			<-release
		})}
		t.Cleanup(func() { _ = server.Close(); client.CloseIdleConnections() })
		stop, done := make(chan struct{}), make(chan error, 1)
		go func() {
			done <- runDaemonHTTP(t.Context(), stop, []servingHTTP{{name: "API", server: server, listener: listener}},
				nil, func() {}, func(context.Context) error { return nil })
		}()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://daemon/", nil)
		require.NoError(t, err)
		go func() {
			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()
			}
		}()
		<-started
		begun := time.Now()
		close(stop)
		err = <-done
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "daemon request handlers did not stop: API")
		assert.Equal(t, daemonconn.ShutdownTimeout, time.Since(begun), "the drain waits for the handler until the shutdown deadline, not only the request grace period")
		close(release)
	})
}
