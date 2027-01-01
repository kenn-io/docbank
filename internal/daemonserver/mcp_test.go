package daemonserver_test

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
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	docmcp "go.kenn.io/docbank/internal/mcp"
	"go.kenn.io/kit/safefileio"
)

func unusedMCPAddress(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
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

func TestDaemonMCPHTTPReadsWithoutNetworkAccessToAPI(t *testing.T) {
	daemonservertest.MCPEnvironment(t)
	address := unusedMCPAddress(t)
	_, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	t.Setenv("DOCBANK_MCP_HTTP_ENABLED", "true")
	t.Setenv("DOCBANK_MCP_HTTP_PORT", port)
	t.Setenv("DOCBANK_MCP_HTTP_TOKEN", "synthetic-mcp-bearer")

	// Only the test client's request to MCP may use the network.
	old := http.DefaultTransport
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != address {
			return nil, net.ErrClosed
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	http.DefaultTransport = transport
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		http.DefaultTransport = old
	})
	daemonservertest.StartReady(t)
	status, data := postDaemonMCP(t, "http://"+address+"/mcp", address, "synthetic-mcp-bearer", "tools/call")
	require.Equal(t, http.StatusOK, status, data)
	require.Contains(t, data, `"vault_id"`)
}

func TestDaemonMCPHTTPReadsSameVaultAndShutsDown(t *testing.T) {
	for _, test := range []struct {
		name     string
		separate bool
	}{{name: "shared API port"}, {name: "separate port", separate: true}} {
		t.Run(test.name, func(t *testing.T) {
			root := daemonservertest.MCPEnvironment(t)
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
			stop, daemon := daemonservertest.StartReady(t)
			record := daemonservertest.WaitFor(t, root)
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
			daemonservertest.AssertMCPCleanedUp(t, root, daemon.Listeners...)
		})
	}
}

func TestDaemonMCPHTTPNotHostedWithoutUsableCredentialOrWhenDisabled(t *testing.T) {
	for _, test := range []struct{ name, enabled, tokenFile, token string }{
		{name: "default with unreadable credential", tokenFile: "missing"},
		{name: "explicitly disabled", enabled: "false", token: "synthetic-mcp-bearer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := daemonservertest.MCPEnvironment(t)
			t.Setenv("DOCBANK_MCP_HTTP_ENABLED", test.enabled)
			t.Setenv("DOCBANK_MCP_HTTP_TOKEN", test.token)
			if test.tokenFile != "" {
				t.Setenv("DOCBANK_MCP_HTTP_TOKEN_FILE", filepath.Join(root, test.tokenFile))
			}
			stop, daemon := daemonservertest.StartReady(t)
			record := daemonservertest.WaitFor(t, root)
			status, data := postDaemonMCP(t, "http://"+record.Address+"/mcp", record.Address, "synthetic-mcp-bearer", "tools/call")
			assert.Equal(t, http.StatusUnauthorized, status, data)
			stop()
			daemonservertest.AssertMCPCleanedUp(t, root, daemon.Listeners...)
		})
	}
}

func TestDaemonMCPHTTPUsesEnvironmentOverriddenPort(t *testing.T) {
	root := daemonservertest.MCPEnvironment(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[mcp.http]\nport = 70000\n"), 0o600))
	t.Setenv("DOCBANK_MCP_HTTP_PORT", "0")
	t.Setenv("DOCBANK_MCP_HTTP_ENABLED", "true")
	t.Setenv("DOCBANK_MCP_HTTP_TOKEN", "synthetic-mcp-bearer")
	stop, daemon := daemonservertest.StartReady(t)
	record := daemonservertest.WaitFor(t, root)
	status, data := postDaemonMCP(t, "http://"+record.Address+"/mcp", record.Address, "synthetic-mcp-bearer", "tools/call")
	assert.Equal(t, http.StatusOK, status, data)
	stop()
	daemonservertest.AssertMCPCleanedUp(t, root, daemon.Listeners...)
}

func TestDaemonMCPHTTPDisablesBackgroundIdleTimeout(t *testing.T) {
	root := daemonservertest.MCPEnvironment(t)
	t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
	t.Setenv("DOCBANK_MCP_HTTP_TOKEN", "synthetic-mcp-bearer")
	stop, daemon := daemonservertest.StartReady(t)
	daemonservertest.WaitFor(t, root)
	for _, job := range daemon.Jobs.Snapshot() {
		assert.NotEqual(t, daemonservertest.IdleTimeoutJob, job.Name, "hosted MCP must keep a background daemon alive")
	}
	stop()
	daemonservertest.AssertMCPCleanedUp(t, root, daemon.Listeners...)
}

func TestDaemonMCPHTTPTOMLPortSelectsMountedBinding(t *testing.T) {
	root := daemonservertest.MCPEnvironment(t)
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
	stop, daemon := daemonservertest.StartReady(t)
	daemonservertest.WaitFor(t, root)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address+"/mcp", strings.NewReader("{}"))
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
	stop()
	daemonservertest.AssertMCPCleanedUp(t, root, daemon.Listeners...)
}
