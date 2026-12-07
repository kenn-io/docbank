package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerDiscoverPublishesSupportedProtocols(t *testing.T) {
	response := exchangeRaw(t, newTestServer(), fixture(t, "discover.json"))

	var wire struct {
		Result struct {
			ResultType        string                     `json:"resultType"`
			Meta              map[string]json.RawMessage `json:"_meta"`
			TTLMs             int                        `json:"ttlMs"`
			CacheScope        string                     `json:"cacheScope"`
			SupportedVersions []string                   `json:"supportedVersions"`
			Capabilities      map[string]json.RawMessage `json:"capabilities"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(response, &wire))
	assert.Equal(t, "complete", wire.Result.ResultType)
	assert.Positive(t, wire.Result.TTLMs)
	assert.Equal(t, "public", wire.Result.CacheScope)
	assert.Equal(t, supportedProtocolVersions, wire.Result.SupportedVersions)
	assert.Equal(t, ProtocolVersion, wire.Result.SupportedVersions[0])
	assert.JSONEq(t, `{}`, string(wire.Result.Capabilities["tools"]))
	assert.JSONEq(t, `{}`, string(wire.Result.Capabilities["resources"]))
	for _, absent := range []string{"prompts", "roots", "sampling", "elicitation", "tasks", "progress", "logging"} {
		assert.NotContains(t, wire.Result.Capabilities, absent)
	}

	assertMCPServerInfo(t, wire.Result.Meta[sdkmcp.MetaKeyServerInfo])
}

func TestIngressRejectsInvalidProtocolRequestsBeforeSDKDispatch(t *testing.T) {
	tests := []struct {
		name      string
		request   []byte
		wantCode  int64
		requested string
	}{
		{
			name:      "unsupported future version",
			request:   requestWithVersion(t, fixture(t, "discover.json"), "2099-01-01"),
			wantCode:  sdkmcp.CodeUnsupportedProtocolVersion,
			requested: "2099-01-01",
		},
		{
			name:     "discover without metadata",
			request:  fixture(t, "missing-metadata.json"),
			wantCode: jsonrpc.CodeMethodNotFound,
		},
		{
			name:     "discover with legacy version",
			request:  fixture(t, "wrong-version.json"),
			wantCode: jsonrpc.CodeMethodNotFound,
		},
		{
			name:     "initialize under current protocol",
			request:  []byte(`{"jsonrpc":"2.0","id":8,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"synthetic","version":"1.0.0"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`),
			wantCode: jsonrpc.CodeMethodNotFound,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer()
			var dispatched atomic.Int64
			server.sdk.AddReceivingMiddleware(func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
				return func(ctx context.Context, method string, request sdkmcp.Request) (sdkmcp.Result, error) {
					dispatched.Add(1)
					return next(ctx, method, request)
				}
			})

			response := exchangeRaw(t, server, test.request)
			wireErr := decodeWireError(t, response)
			assert.Equal(t, test.wantCode, wireErr.Code)
			assert.Equal(t, int64(0), dispatched.Load(), "rejected request reached SDK middleware")
			if test.requested != "" {
				var data struct {
					Supported []string `json:"supported"`
					Requested string   `json:"requested"`
				}
				require.NoError(t, json.Unmarshal(wireErr.Data, &data))
				assert.Equal(t, supportedProtocolVersions, data.Supported)
				assert.Equal(t, test.requested, data.Requested)
			}
		})
	}
}

func TestIngressRejectsUninitializedLegacyCallBeforeSDKDispatch(t *testing.T) {
	server := newTestServer()
	var dispatched atomic.Int64
	server.sdk.AddReceivingMiddleware(func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, request sdkmcp.Request) (sdkmcp.Result, error) {
			dispatched.Add(1)
			return next(ctx, method, request)
		}
	})

	wireErr := decodeWireError(t, exchangeRaw(t, server, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)))
	assert.Contains(t, wireErr.Message, "session initialization")
	assert.Equal(t, int64(0), dispatched.Load())
}

func TestIngressRejectsMissingClientCapabilities(t *testing.T) {
	wireErr := decodeWireError(t, exchangeRaw(t, newTestServer(), fixture(t, "missing-client-capabilities.json")))
	assert.Equal(t, int64(jsonrpc.CodeInvalidParams), wireErr.Code)
	assert.Contains(t, wireErr.Message, sdkmcp.MetaKeyClientCapabilities)
}

func TestIngressLeavesUnknownCurrentProtocolMethodForSDK(t *testing.T) {
	wireErr := decodeWireError(t, exchangeRaw(t, newTestServer(), fixture(t, "unknown-method.json")))
	assert.Equal(t, int64(jsonrpc.CodeMethodNotFound), wireErr.Code)
}

func TestLegacyInitializeNegotiatesSupportedVersionsOverStdio(t *testing.T) {
	server := newTestServer()
	currentTools := connectAndListToolNames(t, server, ProtocolVersion)
	require.Contains(t, currentTools, "docbank_skills")
	require.Contains(t, currentTools, "get_vault_info")

	for _, version := range supportedProtocolVersions[1:] {
		t.Run(version, func(t *testing.T) {
			clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- server.Run(ctx, serverTransport)
			}()
			t.Cleanup(func() {
				cancel()
				t.Logf("MCP server returned %v", <-done)
			})

			session, err := sdkmcp.NewClient(testImplementation(), nil).Connect(ctx, clientTransport, &sdkmcp.ClientSessionOptions{
				ProtocolVersion: version,
			})
			require.NoError(t, err)
			defer func() { _ = session.Close() }()

			initResult := session.InitializeResult()
			require.NotNil(t, initResult)
			assert.Equal(t, version, initResult.ProtocolVersion)
			assert.NotNil(t, initResult.Capabilities.Tools)
			assert.NotNil(t, initResult.Capabilities.Resources)
			assert.Nil(t, initResult.Capabilities.Prompts)
			rawCaps, err := json.Marshal(initResult.Capabilities)
			require.NoError(t, err)
			assert.NotContains(t, string(rawCaps), `"logging"`)
			rawServerInfo, err := json.Marshal(initResult.ServerInfo)
			require.NoError(t, err)
			assertMCPServerInfo(t, rawServerInfo)

			listed, err := session.ListTools(ctx, nil)
			require.NoError(t, err)
			names := make([]string, 0, len(listed.Tools))
			for _, tool := range listed.Tools {
				names = append(names, tool.Name)
			}
			assert.Equal(t, currentTools, names)

			skills, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
				Name:      "docbank_skills",
				Arguments: map[string]any{},
			})
			require.NoError(t, err)
			assert.False(t, skills.IsError)
			assert.NotEmpty(t, skills.Content)
			assert.NotContains(t, skills.Meta, sdkmcp.MetaKeyServerInfo)

			templates, err := session.ListResourceTemplates(ctx, nil)
			require.NoError(t, err)
			require.Len(t, templates.ResourceTemplates, 1)
			assert.Equal(t, renditionResourceTemplate, templates.ResourceTemplates[0].URITemplate)

			require.NoError(t, session.Ping(ctx, nil))
		})
	}
}

func TestLegacyInitializeNegotiatesFallbackVersion(t *testing.T) {
	tests := []struct {
		name      string
		requested string
		want      string
	}{
		{name: "older unknown version falls back to newest legacy", requested: "2024-01-01", want: "2025-11-25"},
		{name: "current version in legacy initialize caps at newest legacy", requested: ProtocolVersion, want: "2025-11-25"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "initialize",
				"params": map[string]any{
					"protocolVersion": test.requested,
					"capabilities":    map[string]any{},
					"clientInfo":      map[string]any{"name": "synthetic", "version": "1.0.0"},
				},
			})
			require.NoError(t, err)
			response := exchangeRaw(t, newTestServer(), body)
			var wire struct {
				Result struct {
					ProtocolVersion string `json:"protocolVersion"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal(response, &wire))
			assert.Equal(t, test.want, wire.Result.ProtocolVersion)
		})
	}
}

func TestStdioAcceptsLegacyInitializeAndToolCall(t *testing.T) {
	input, clientWriter := io.Pipe()
	clientReader, output := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- ServeStdio(t.Context(), newTestServer(), input, output, nil)
	}()
	reader := bufio.NewReader(clientReader)

	var compact bytes.Buffer
	require.NoError(t, json.Compact(&compact, fixture(t, "initialize.json")))
	compact.WriteByte('\n')
	_, err := clientWriter.Write(compact.Bytes())
	require.NoError(t, err)

	initFrame, err := reader.ReadBytes('\n')
	require.NoError(t, err)
	var initResp struct {
		Result struct {
			ProtocolVersion string          `json:"protocolVersion"`
			ServerInfo      json.RawMessage `json:"serverInfo"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(initFrame, &initResp))
	assert.Equal(t, "2025-11-25", initResp.Result.ProtocolVersion)
	assertMCPServerInfo(t, initResp.Result.ServerInfo)

	_, err = io.WriteString(clientWriter, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	require.NoError(t, err)
	_, err = io.WriteString(clientWriter, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"docbank_skills","arguments":{}}}`+"\n")
	require.NoError(t, err)

	callFrame, err := reader.ReadBytes('\n')
	require.NoError(t, err)
	var callResp struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(callFrame, &callResp))
	assert.False(t, callResp.Result.IsError)
	assert.NotEmpty(t, callResp.Result.StructuredContent["skills"])

	require.NoError(t, clientWriter.Close())
	require.NoError(t, <-done)
	require.NoError(t, clientReader.Close())
}

func connectAndListToolNames(t *testing.T, server *Server, version string) []string {
	t.Helper()
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, serverTransport)
	}()
	t.Cleanup(func() {
		cancel()
		t.Logf("MCP server returned %v", <-done)
	})

	session, err := sdkmcp.NewClient(testImplementation(), nil).Connect(ctx, clientTransport, &sdkmcp.ClientSessionOptions{
		ProtocolVersion: version,
	})
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	listed, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestHTTPIngressEnforcesHeadersAndAcceptBeforeSDKDispatch(t *testing.T) {
	tests := []struct {
		name        string
		fixture     string
		headers     http.Header
		wantStatus  int
		wantCode    int64
		wantMessage string
	}{
		{
			name:       "valid discovery",
			fixture:    "discover.json",
			headers:    protocolHeaders("server/discover", ""),
			wantStatus: http.StatusOK,
		},
		{
			name:       "combined JSON and SSE accept",
			fixture:    "discover.json",
			headers:    headersWith(protocolHeaders("server/discover", ""), "Accept", "application/json, text/event-stream"),
			wantStatus: http.StatusOK,
		},
		{
			name:        "missing protocol version",
			fixture:     "discover.json",
			headers:     headersWithout(protocolHeaders("server/discover", ""), "Mcp-Protocol-Version"),
			wantStatus:  http.StatusBadRequest,
			wantCode:    sdkmcp.CodeHeaderMismatch,
			wantMessage: "Mcp-Protocol-Version",
		},
		{
			name:        "mismatched protocol version",
			fixture:     "discover.json",
			headers:     headersWith(protocolHeaders("server/discover", ""), "Mcp-Protocol-Version", "2025-11-25"),
			wantStatus:  http.StatusBadRequest,
			wantCode:    sdkmcp.CodeHeaderMismatch,
			wantMessage: "Mcp-Protocol-Version",
		},
		{
			name:        "missing method",
			fixture:     "discover.json",
			headers:     headersWithout(protocolHeaders("server/discover", ""), "Mcp-Method"),
			wantStatus:  http.StatusBadRequest,
			wantCode:    sdkmcp.CodeHeaderMismatch,
			wantMessage: "Mcp-Method",
		},
		{
			name:        "mismatched method",
			fixture:     "discover.json",
			headers:     headersWith(protocolHeaders("server/discover", ""), "Mcp-Method", "tools/list"),
			wantStatus:  http.StatusBadRequest,
			wantCode:    sdkmcp.CodeHeaderMismatch,
			wantMessage: "Mcp-Method",
		},
		{
			name:        "missing required name",
			fixture:     "read-resource.json",
			headers:     protocolHeaders("resources/read", ""),
			wantStatus:  http.StatusBadRequest,
			wantCode:    sdkmcp.CodeHeaderMismatch,
			wantMessage: "Mcp-Name",
		},
		{
			name:        "mismatched required name",
			fixture:     "read-resource.json",
			headers:     protocolHeaders("resources/read", "docbank://synthetic/other"),
			wantStatus:  http.StatusBadRequest,
			wantCode:    sdkmcp.CodeHeaderMismatch,
			wantMessage: "Mcp-Name",
		},
		{
			name:        "JSON alone is insufficient",
			fixture:     "discover.json",
			headers:     headersWith(protocolHeaders("server/discover", ""), "Accept", "application/json"),
			wantStatus:  http.StatusBadRequest,
			wantMessage: "both 'application/json' and 'text/event-stream'",
		},
		{
			name:        "SSE alone is insufficient",
			fixture:     "discover.json",
			headers:     headersWith(protocolHeaders("server/discover", ""), "Accept", "text/event-stream"),
			wantStatus:  http.StatusBadRequest,
			wantMessage: "both 'application/json' and 'text/event-stream'",
		},
	}

	handler := newTestServer().HTTPHandler()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp", bytes.NewReader(fixture(t, test.fixture)))
			request.Header = test.headers.Clone()
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, test.wantStatus, recorder.Code)
			assert.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
			if test.wantCode != 0 {
				wireErr := decodeWireError(t, recorder.Body.Bytes())
				assert.Equal(t, test.wantCode, wireErr.Code)
				assert.Contains(t, wireErr.Message, test.wantMessage)
			} else if test.wantMessage != "" {
				assert.Contains(t, recorder.Body.String(), test.wantMessage)
			}
		})
	}
}

func TestHTTPUnknownMethodReturnsNotFoundJSONRPCError(t *testing.T) {
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp", bytes.NewReader(fixture(t, "unknown-method.json")))
	request.Header = protocolHeaders("docbank/unknown", "")
	recorder := httptest.NewRecorder()

	newTestServer().HTTPHandler().ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusNotFound, recorder.Code)
	assert.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	assert.Equal(t, int64(jsonrpc.CodeMethodNotFound), decodeWireError(t, recorder.Body.Bytes()).Code)
}

func TestHTTPIngressAcceptsLegacyStatelessLifecycle(t *testing.T) {
	handler := newTestServer().HTTPHandler()

	initReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp", bytes.NewReader(fixture(t, "initialize.json")))
	initReq.Header = transportHeaders()
	initRec := httptest.NewRecorder()
	handler.ServeHTTP(initRec, initReq)

	require.Equal(t, http.StatusOK, initRec.Code, initRec.Body.String())
	assert.Equal(t, "no-store", initRec.Header().Get("Cache-Control"))
	assert.Empty(t, initRec.Header().Get("Mcp-Session-Id"))
	var initResp struct {
		Result struct {
			ProtocolVersion string                     `json:"protocolVersion"`
			Capabilities    map[string]json.RawMessage `json:"capabilities"`
			ServerInfo      json.RawMessage            `json:"serverInfo"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(initRec.Body.Bytes(), &initResp))
	assert.Equal(t, "2025-11-25", initResp.Result.ProtocolVersion)
	assert.JSONEq(t, `{}`, string(initResp.Result.Capabilities["tools"]))
	assert.JSONEq(t, `{}`, string(initResp.Result.Capabilities["resources"]))
	assertMCPServerInfo(t, initResp.Result.ServerInfo)

	notifyReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp",
		bytes.NewBufferString(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifyReq.Header = headersWith(transportHeaders(), "Mcp-Protocol-Version", "2025-11-25")
	notifyRec := httptest.NewRecorder()
	handler.ServeHTTP(notifyRec, notifyReq)
	assert.Equal(t, http.StatusAccepted, notifyRec.Code)
	assert.Equal(t, "no-store", notifyRec.Header().Get("Cache-Control"))
	assert.Empty(t, notifyRec.Header().Get("Mcp-Session-Id"))

	callReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp",
		bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"docbank_skills","arguments":{}}}`))
	callReq.Header = headersWith(transportHeaders(), "Mcp-Protocol-Version", "2025-11-25")
	callRec := httptest.NewRecorder()
	handler.ServeHTTP(callRec, callReq)
	require.Equal(t, http.StatusOK, callRec.Code, callRec.Body.String())
	assert.Equal(t, "no-store", callRec.Header().Get("Cache-Control"))
	assert.Empty(t, callRec.Header().Get("Mcp-Session-Id"))
	assert.Contains(t, callRec.Body.String(), `"workflow"`)
}

func TestHTTPTransportStreamableClientSupportsCurrentAndLegacyProtocols(t *testing.T) {
	server := newTestServer()
	handler, err := server.HTTPTransportHandler(HTTPOptions{BearerToken: testMCPBearer})
	require.NoError(t, err)
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)

	currentTools := connectAndListToolNames(t, server, ProtocolVersion)
	for _, test := range []struct {
		name      string
		requested string
		want      string
	}{
		{name: "auto negotiates current protocol", requested: "", want: ProtocolVersion},
		{name: "explicit current protocol", requested: ProtocolVersion, want: ProtocolVersion},
		{name: "legacy 2025-11-25", requested: "2025-11-25", want: "2025-11-25"},
		{name: "legacy 2025-06-18", requested: "2025-06-18", want: "2025-06-18"},
		{name: "legacy 2025-03-26", requested: "2025-03-26", want: "2025-03-26"},
	} {
		t.Run(test.name, func(t *testing.T) {
			httpClient := httpServer.Client()
			baseTransport := httpClient.Transport
			httpClient.Transport = bearerRoundTripper{base: baseTransport, token: testMCPBearer}
			transport := &sdkmcp.StreamableClientTransport{
				Endpoint:   httpServer.URL + "/mcp",
				HTTPClient: httpClient,
			}
			session, err := sdkmcp.NewClient(testImplementation(), nil).Connect(t.Context(), transport, &sdkmcp.ClientSessionOptions{
				ProtocolVersion: test.requested,
			})
			require.NoError(t, err)
			defer func() { _ = session.Close() }()

			assert.Equal(t, test.want, session.InitializeResult().ProtocolVersion)

			listed, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)
			names := make([]string, 0, len(listed.Tools))
			for _, tool := range listed.Tools {
				names = append(names, tool.Name)
			}
			assert.Equal(t, currentTools, names)

			skills, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
				Name:      "docbank_skills",
				Arguments: map[string]any{},
			})
			require.NoError(t, err)
			assert.False(t, skills.IsError)
			assert.NotEmpty(t, skills.Content)
		})
	}
}

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (rt bearerRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.Header.Set("Authorization", "Bearer "+rt.token)
	return rt.base.RoundTrip(clone)
}

func TestHTTPIngressRejectsInvalidProtocolRequests(t *testing.T) {
	tests := []struct {
		name      string
		body      []byte
		headers   http.Header
		wantCode  int64
		requested string
	}{
		{
			name:      "unsupported future version",
			body:      requestWithVersion(t, fixture(t, "discover.json"), "2099-01-01"),
			headers:   headersWith(protocolHeaders("server/discover", ""), "Mcp-Protocol-Version", "2099-01-01"),
			wantCode:  sdkmcp.CodeUnsupportedProtocolVersion,
			requested: "2099-01-01",
		},
		{
			name:     "missing request metadata under current protocol",
			body:     fixture(t, "missing-metadata.json"),
			headers:  protocolHeaders("server/discover", ""),
			wantCode: jsonrpc.CodeInvalidParams,
		},
		{
			name:    "unsupported legacy version header",
			body:    fixture(t, "initialize.json"),
			headers: headersWith(transportHeaders(), "Mcp-Protocol-Version", "2020-01-01"),
		},
	}

	handler := newTestServer().HTTPHandler()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp", bytes.NewReader(test.body))
			request.Header = test.headers.Clone()
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, http.StatusBadRequest, recorder.Code)
			assert.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
			if test.wantCode == 0 {
				assert.Contains(t, recorder.Body.String(), "Unsupported protocol version")
				return
			}
			wireErr := decodeWireError(t, recorder.Body.Bytes())
			assert.Equal(t, test.wantCode, wireErr.Code)
			if test.requested != "" {
				var data struct {
					Supported []string `json:"supported"`
					Requested string   `json:"requested"`
				}
				require.NoError(t, json.Unmarshal(wireErr.Data, &data))
				assert.Equal(t, supportedProtocolVersions, data.Supported)
				assert.Equal(t, test.requested, data.Requested)
			}
		})
	}
}

func TestHTTPHeaderMismatchStopsBeforeSDKDispatch(t *testing.T) {
	server := newTestServer()
	var dispatched atomic.Int64
	server.sdk.AddReceivingMiddleware(func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, request sdkmcp.Request) (sdkmcp.Result, error) {
			dispatched.Add(1)
			return next(ctx, method, request)
		}
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/mcp", bytes.NewReader(fixture(t, "discover.json")))
	request.Header = headersWithout(protocolHeaders("server/discover", ""), "Mcp-Method")
	recorder := httptest.NewRecorder()

	server.HTTPHandler().ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Equal(t, int64(0), dispatched.Load())
}

type runner interface {
	Run(ctx context.Context, transport sdkmcp.Transport) error
}

func exchangeRaw(t *testing.T, server *Server, request []byte) []byte {
	t.Helper()
	return exchangeRunnerRaw(t, server, request)
}

func exchangeRunnerRaw(t *testing.T, server runner, request []byte) []byte {
	t.Helper()
	serverReader, clientWriter := io.Pipe()
	clientReader, serverWriter := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, &sdkmcp.IOTransport{Reader: serverReader, Writer: serverWriter})
	}()
	t.Cleanup(func() {
		cancel()
		_ = clientWriter.Close()
		_ = clientReader.Close()
		select {
		case err := <-done:
			t.Logf("MCP server returned %v", err)
		default:
		}
	})

	compact := new(bytes.Buffer)
	require.NoError(t, json.Compact(compact, request))
	compact.WriteByte('\n')
	_, err := clientWriter.Write(compact.Bytes())
	require.NoError(t, err)
	response, err := bufio.NewReader(clientReader).ReadBytes('\n')
	require.NoError(t, err)
	return bytes.TrimSpace(response)
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return data
}

func requestWithVersion(t *testing.T, request []byte, version string) []byte {
	t.Helper()
	var wire map[string]any
	require.NoError(t, json.Unmarshal(request, &wire))
	params, ok := wire["params"].(map[string]any)
	require.True(t, ok)
	meta, ok := params["_meta"].(map[string]any)
	require.True(t, ok)
	meta[sdkmcp.MetaKeyProtocolVersion] = version
	result, err := json.Marshal(wire)
	require.NoError(t, err)
	return result
}

func decodeWireError(t *testing.T, response []byte) *jsonrpc.Error {
	t.Helper()
	var wire struct {
		Error *jsonrpc.Error `json:"error"`
	}
	require.NoError(t, json.Unmarshal(response, &wire))
	require.NotNil(t, wire.Error, "response did not contain a JSON-RPC error: %s", response)
	return wire.Error
}

func testImplementation() *sdkmcp.Implementation {
	return &sdkmcp.Implementation{
		Name:        "docbank",
		Title:       "Docbank",
		Description: "Self-sovereign document system",
		Version:     "test-version",
	}
}

func newTestServer() *Server {
	return NewServer()
}

func protocolHeaders(method, name string) http.Header {
	header := transportHeaders()
	header["Mcp-Protocol-Version"] = []string{ProtocolVersion}
	header["Mcp-Method"] = []string{method}
	if name != "" {
		header.Set("Mcp-Name", name)
	}
	return header
}

func transportHeaders() http.Header {
	return http.Header{
		"Content-Type": {"application/json"},
		"Accept":       {"application/json", "text/event-stream"},
	}
}

func headersWithout(header http.Header, key string) http.Header {
	clone := header.Clone()
	clone.Del(key)
	return clone
}

func headersWith(header http.Header, key, value string) http.Header {
	clone := header.Clone()
	clone.Set(key, value)
	return clone
}
