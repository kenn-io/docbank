package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/querystore"
)

func TestListDocumentsPathPrefixOverStdio(t *testing.T) {
	var requests atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/api/v1/documents":
			query, err := querystore.NormalizeDocumentCatalogQuery(querystore.DocumentCatalogQuery{PathPrefix: r.URL.Query().Get("path_prefix")})
			if !assert.NoError(t, err) {
				http.Error(w, "invalid query", http.StatusUnprocessableEntity)
				return
			}
			writeDaemonJSON(t, w, api.DocumentPage{PathPrefix: query.PathPrefix, Sort: "path", Direction: "asc", PageSize: 50, Items: []api.DocumentSummary{}})
		case "/api/v1/vault":
			writeDaemonJSON(t, w, api.VaultIdentity{VaultID: testVaultID})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	server := NewServerWithConnection(daemonconn.New(daemon.URL, "synthetic-key"), ServerOptions{})
	input, clientWriter := io.Pipe()
	clientReader, output := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- ServeStdio(t.Context(), server, input, output, nil) }()
	t.Cleanup(func() {
		_ = clientWriter.Close()
		_ = clientReader.Close()
		_ = output.Close()
		if err := <-done; err != nil {
			assert.ErrorIs(t, err, context.Canceled)
		}
	})
	reader := bufio.NewReader(clientReader)
	var initialize map[string]any
	require.NoError(t, json.Unmarshal(fixture(t, "initialize.json"), &initialize))
	writeStdioJSON(t, clientWriter, initialize)
	_, err := reader.ReadBytes('\n')
	require.NoError(t, err)
	_, err = io.WriteString(clientWriter, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	require.NoError(t, err)
	for _, prefix := range []string{"/pack/./", "/pack/../other", strings.Repeat("/a", 257)} {
		writeStdioJSON(t, clientWriter, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{
			"name": "list_documents", "arguments": map[string]any{"path_prefix": prefix},
		}})
		frame, err := reader.ReadBytes('\n')
		require.NoError(t, err)
		wireErr := decodeWireError(t, frame)
		assert.EqualValues(t, jsonrpc.CodeInvalidParams, wireErr.Code, prefix)
		assert.Equal(t, "invalid tool arguments", wireErr.Message)
	}
	assert.Zero(t, requests.Load())
	writeStdioJSON(t, clientWriter, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{
		"name": "list_documents", "arguments": map[string]any{"path_prefix": "//cafe\u0301//"},
	}})
	frame, err := reader.ReadBytes('\n')
	require.NoError(t, err)
	result := decodeResult(t, frame)
	assert.Equal(t, "/café", objectField(t, result, "structuredContent")["path_prefix"])
	assert.EqualValues(t, 2, requests.Load())
}

const (
	testVaultID   = "11111111-1111-4111-8111-111111111111"
	testVersionID = "22222222-2222-4222-8222-222222222222"
)

var (
	testAttachmentID     = strings.Repeat("a", 64)
	testBuildID          = strings.Repeat("b", 64)
	testProfileID        = strings.Repeat("c", 64)
	testFenceFingerprint = func() string {
		fingerprint, err := processing.SourceFenceFingerprint(processing.SourceFence{
			VaultUID: testVaultID, ContentVersionIDs: []string{testVersionID},
		})
		if err != nil {
			panic(err)
		}
		return fingerprint
	}()
)

func TestGetDocumentReportsStaleVersion(t *testing.T) {
	for _, change := range []string{"replacement", "trash"} {
		t.Run(change, func(t *testing.T) {
			f := newNativeExportFixture(t)
			file := f.addFile(t, "synthetic-private-name.txt", "version one")
			server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, f.lease)
			args := map[string]any{"node_id": file.NodeID, "content_version_id": file.VersionID}
			call := func() []byte {
				return exchangeRaw(t, server, requestFor("tools/call", map[string]any{
					"name": "get_document", "arguments": args,
				}))
			}
			require.NotEqual(t, true, decodeResult(t, call())["isError"])
			node, err := f.catalog.NodeByID(t.Context(), file.NodeID)
			require.NoError(t, err)
			if change == "replacement" {
				hash, size, err := f.blobs.WriteContext(t.Context(), strings.NewReader("version two"))
				require.NoError(t, err)
				_, _, err = f.catalog.ReplaceContent(t.Context(), node.ID, node.Revision, hash, size, "text/plain")
				require.NoError(t, err)
			} else {
				_, _, err = f.catalog.Trash(t.Context(), node.ID, node.Revision)
				require.NoError(t, err)
			}
			raw := call()
			result := decodeResult(t, raw)
			require.Equal(t, true, result["isError"])
			require.Equal(t, "stale_version", objectField(t, result, "structuredContent")["code"])
			require.NotContains(t, string(raw), "synthetic-private-name.txt")
		})
	}
}

func TestNineReadToolHandlersReturnBoundedPrivateStructuredResults(t *testing.T) {
	daemon := newReadToolDaemon(t)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, "synthetic-key"), nil
	}, func(*daemonconn.Connection) error { return nil })
	schemas := catalogMap(toolCatalog(ServerOptions{}))

	tests := []struct {
		name      string
		arguments map[string]any
		check     func(*testing.T, map[string]any, *sdkmcp.CallToolResult)
	}{
		{name: "get_vault_info", arguments: map[string]any{}, check: func(t *testing.T, output map[string]any, _ *sdkmcp.CallToolResult) {
			t.Helper()
			assert.Equal(t, testVaultID, output["vault_id"])
			assert.NotContains(t, output, "vault_path")
		}},
		{name: "list_documents", arguments: map[string]any{"page_size": 1, "cursor": "opaque.token", "source_present": true}, check: func(t *testing.T, output map[string]any, result *sdkmcp.CallToolResult) {
			t.Helper()
			assert.Equal(t, "next.token", output["next_cursor"])
			assert.Equal(t, true, output["source_present"])
			assert.Contains(t, resourceLinkURIs(result), canonicalTestRenditionURI())
		}},
		{name: "search_documents", arguments: map[string]any{"query": "synthetic", "profile": "local",
			"mode": "lexical", "limit": 1, "content_version_ids": []string{testVersionID}},
			check: func(t *testing.T, output map[string]any, result *sdkmcp.CallToolResult) {
				t.Helper()
				assert.Equal(t, "lexical", output["actual_mode"])
				assert.Equal(t, testFenceFingerprint, output["fence_fingerprint"])
				assert.Equal(t, []any{"embedding_unavailable"}, output["skipped_reasons"])
				assert.Equal(t, []string{canonicalTestRenditionURI()}, resourceLinkURIs(result))
				coverage := objectField(t, output, "coverage")
				assert.Equal(t, false, coverage["binding_required"])
			}},
		{name: "get_document", arguments: map[string]any{"node_id": 7, "content_version_id": testVersionID},
			check: func(t *testing.T, output map[string]any, result *sdkmcp.CallToolResult) {
				t.Helper()
				assert.Contains(t, resourceLinkURIs(result), canonicalTestRenditionURI())
				facts := objectField(t, output, "pdf_facts")
				assert.Equal(t, true, facts["encrypted"])
				assert.Equal(t, []any{"Print", "High-quality print flag"}, facts["permissions"])
				assert.EqualValues(t, 2, facts["signature_field_count"])
				assert.Equal(t, false, facts["last_signature_covers_file"])
				assert.EqualValues(t, 3, facts["embedded_file_count"])
				assert.Equal(t, true, facts["has_javascript"])
				assert.Equal(t, true, facts["has_launch_actions"])
				assert.NotContains(t, facts, "title")
			}},
		{name: "list_document_versions", arguments: map[string]any{"node_id": 7, "limit": 1, "offset": 0},
			check: func(t *testing.T, output map[string]any, _ *sdkmcp.CallToolResult) {
				t.Helper()
				items, ok := output["items"].([]any)
				require.True(t, ok)
				require.Len(t, items, 1)
				item, ok := items[0].(map[string]any)
				require.True(t, ok)
				require.Equal(t, strings.Repeat("a", 64), item["blob_hash"])
				require.Equal(t, testVersionID, item["content_version_id"])
			}},
		{name: "read_rendition_text", arguments: map[string]any{"vault_id": testVaultID, "node_id": 7,
			"content_version_id": testVersionID, "attachment_id": testAttachmentID, "offset": 1, "max_chars": 3},
			check: func(t *testing.T, output map[string]any, _ *sdkmcp.CallToolResult) {
				t.Helper()
				assert.Equal(t, "é界🙂", output["text"])
				assert.EqualValues(t, 4, output["next_offset"])
			}},
		{name: "get_processing_plan", arguments: map[string]any{"node_id": 7,
			"content_version_id": testVersionID, "profile": "local"}},
		{name: "get_processing_status", arguments: map[string]any{"job_id": strings.Repeat("e", 64)}, check: func(t *testing.T, output map[string]any, _ *sdkmcp.CallToolResult) {
			t.Helper()
			assert.EqualValues(t, 3, output["reused_rows"])
			assert.EqualValues(t, 2, output["provider_calls"])
			assert.EqualValues(t, 131_900, output["failure_characters"])
			assert.EqualValues(t, 100_000, output["failure_character_limit"])
		}},
		{name: "get_processing_coverage", arguments: map[string]any{"profile": "local", "vault_id": testVaultID,
			"content_version_ids": []string{testVersionID}}, check: func(t *testing.T, output map[string]any, _ *sdkmcp.CallToolResult) {
			t.Helper()
			coverage, ok := output["coverage"].([]any)
			require.True(t, ok)
			require.NotEmpty(t, coverage)
			class, ok := coverage[0].(map[string]any)
			require.True(t, ok)
			assert.EqualValues(t, 0, class["previous_generation_serving"])
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := invokeReadTool(t.Context(), lease, test.name, test.arguments)
			require.NoError(t, err)
			require.False(t, result.IsError)
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(encoded), maxToolResponseBytes)
			assert.NotContains(t, string(encoded), "/synthetic/private")
			assert.NotContains(t, string(encoded), "raw-provider-response")
			output := structuredMap(t, result.StructuredContent)
			assertSchemaAccepts(t, schemas[test.name].OutputSchema, output)
			assert.EqualValues(t, 0, output["ttlMs"])
			assert.Equal(t, "private", output["cacheScope"])
			if test.check != nil {
				test.check(t, output, result)
			}
		})
	}
}

func TestReadToolCancellationPropagatesToDaemon(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	daemon := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(started)
		<-request.Context().Done()
		close(canceled)
	}))
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := invokeReadTool(ctx, lease, "get_vault_info", map[string]any{})
		done <- err
	}()
	<-started
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	<-canceled
}

func TestListDocumentsDoesNotReplayPageAfterDaemonStops(t *testing.T) {
	fixture := newReadToolDaemon(t)
	t.Cleanup(fixture.Close)
	var pageCalls atomic.Int32
	var daemon *httptest.Server
	daemon = httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/api/v1/documents" {
			pageCalls.Add(1)
			response.Header().Set("Connection", "close")
			assert.NoError(t, daemon.Listener.Close())
		}
		fixture.Config.Handler.ServeHTTP(response, request)
	}))
	t.Cleanup(daemon.Close)
	var ensures atomic.Int32
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		if ensures.Add(1) == 1 {
			return daemonconn.New(daemon.URL, "synthetic-key"), nil
		}
		return daemonconn.New(fixture.URL, "synthetic-key"), nil
	}, func(c *daemonconn.Connection) error { return c.Close() })

	_, err := invokeReadTool(t.Context(), lease, "list_documents", map[string]any{"page_size": 1})
	require.ErrorIs(t, err, errDaemonRequestFailed)
	assert.Equal(t, int32(1), ensures.Load(), "a completed page must prevent replay of the composite read")
	assert.Equal(t, int32(1), pageCalls.Load())
}

func TestProcessingPlanToolReportsIneligibleSource(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v1/processing/plans" {
			http.NotFound(response, request)
			return
		}
		writeDaemonJSON(t, response, api.ProcessingPlan{
			Fingerprint: strings.Repeat("a", 64), VaultUID: testVaultID,
			Selector:           api.ProcessingSelector{NodeID: 7, ContentVersionID: testVersionID, Profile: "local"},
			ProfileFingerprint: strings.Repeat("b", 64), Flow: []api.ProcessingFlowHop{},
			DisclosedClasses: []string{}, RetainedClasses: []string{}, ConsentState: "required",
			BackupConsequence: "derivatives are backed up", RenditionIneligibleReason: "unbounded_media_family",
		})
	}))
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })
	result, err := invokeReadTool(t.Context(), lease, "get_processing_plan", map[string]any{
		"node_id": 7, "content_version_id": testVersionID, "profile": "local",
	})
	require.NoError(t, err)
	require.Equal(t, "unbounded_media_family", structuredMap(t, result.StructuredContent)["rendition_ineligible_reason"])
}

func TestProcessingPlanToolReportsWatchEmbeddingConsent(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v1/processing/plans" {
			http.NotFound(response, request)
			return
		}
		writeDaemonJSON(t, response, api.ProcessingPlan{
			Fingerprint: strings.Repeat("a", 64), VaultUID: testVaultID,
			Selector:           api.ProcessingSelector{NodeID: 7, ContentVersionID: testVersionID, Profile: "local"},
			ProfileFingerprint: strings.Repeat("b", 64), Flow: []api.ProcessingFlowHop{},
			DisclosedClasses: []string{}, RetainedClasses: []string{}, ConsentState: "active",
			BackupConsequence: "derivatives are backed up",
			WatchEmbeddingConsent: &api.WatchEmbeddingConsentPlan{
				Fingerprint: strings.Repeat("c", 64), State: "required", Scope: "watch:inbox",
			},
		})
	}))
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })
	result, err := invokeReadTool(t.Context(), lease, "get_processing_plan", map[string]any{
		"node_id": 7, "content_version_id": testVersionID, "profile": "local",
	})
	require.NoError(t, err)
	consent, ok := structuredMap(t, result.StructuredContent)["watch_embedding_consent"].(map[string]any)
	require.True(t, ok, "watch_embedding_consent must be an object")
	assert.Equal(t, strings.Repeat("c", 64), consent["fingerprint"])
	assert.Equal(t, "required", consent["state"])
	assert.Equal(t, "watch:inbox", consent["scope"])
}

func TestReadToolResultCapFailsClosed(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/api/v1/processing/plans" {
			writeDaemonJSON(t, response, api.ProcessingPlan{
				Fingerprint: strings.Repeat("a", 64), VaultUID: testVaultID,
				Selector:           api.ProcessingSelector{NodeID: 7, ContentVersionID: testVersionID, Profile: "local"},
				ProfileFingerprint: strings.Repeat("b", 64), Flow: []api.ProcessingFlowHop{},
				DisclosedClasses: []string{}, RetainedClasses: []string{},
				BackupConsequence: strings.Repeat("x", maxToolResponseBytes),
			})
			return
		}
		http.NotFound(response, request)
	}))
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })
	_, err := invokeReadTool(t.Context(), lease, "get_processing_plan", map[string]any{
		"node_id": 7, "content_version_id": testVersionID, "profile": "local",
	})
	require.Error(t, err)
	assert.Equal(t, int64(-32603), sanitizedRPCError(err).Code)
}

func TestServerCapsCompleteToolResultIncludingServerMetadata(t *testing.T) {
	daemon := newReadToolDaemon(t)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, "synthetic-key"), nil
	}, func(*daemonconn.Connection) error { return nil })
	implementation := testImplementation()
	implementation.Description = strings.Repeat("x", maxToolResponseBytes)
	server := newServerWithOptionsAndDaemon(implementation, ServerOptions{}, lease)

	wireErr := decodeWireError(t, exchangeRaw(t, server, requestFor("tools/call", map[string]any{
		"name": "get_vault_info", "arguments": map[string]any{},
	})))
	assert.Equal(t, int64(-32603), wireErr.Code)
	assert.LessOrEqual(t, len(wireErr.Message), maxToolErrorBytes)
}

func TestReadToolMapsSanitizedDaemonDomainErrors(t *testing.T) {
	for _, test := range []struct {
		name, tool, code string
		arguments        map[string]any
		status           int
		failProfileList  bool
	}{
		{name: "unknown rendition profile", tool: "resolve_rendition", code: "processing_profile_unavailable", status: http.StatusUnprocessableEntity,
			arguments: map[string]any{"node_id": 7, "content_version_id": testVersionID, "profile": "missing"}},
		{name: "unknown plan profile when listing fails", tool: "get_processing_plan", code: "processing_profile_unavailable", status: http.StatusUnprocessableEntity, failProfileList: true,
			arguments: map[string]any{"node_id": 7, "content_version_id": testVersionID, "profile": "missing"}},
		{name: "unknown plan profile", tool: "get_processing_plan", code: "processing_profile_unavailable", status: http.StatusUnprocessableEntity,
			arguments: map[string]any{"node_id": 7, "content_version_id": testVersionID, "profile": "missing"}},
		{name: "unknown coverage profile", tool: "get_processing_coverage", code: "processing_profile_unavailable", status: http.StatusUnprocessableEntity,
			arguments: map[string]any{"vault_id": testVaultID, "content_version_ids": []string{testVersionID}, "profile": "missing"}},
		{name: "reranking unavailable", tool: "search_documents", code: "reranking_unavailable", status: http.StatusUnprocessableEntity,
			arguments: map[string]any{"query": "synthetic", "profile": "local", "filters": map[string]any{}, "rerank": true}},
		{name: "reranking failed", tool: "search_documents", code: "reranking_failed", status: http.StatusBadGateway,
			arguments: map[string]any{"query": "synthetic", "profile": "local", "filters": map[string]any{}, "rerank": true}},
		{name: "not found", tool: "get_vault_info", code: "not_found", status: http.StatusNotFound,
			arguments: map[string]any{}},
		{name: "locked hidden asset", tool: "get_photo_asset", code: "hidden_locked", status: http.StatusForbidden,
			arguments: map[string]any{"asset_id": "00000000-0000-4000-8000-000000000001"}},
		{name: "invalid window", tool: "read_rendition_text", code: "invalid_rendition_window",
			status: http.StatusRequestedRangeNotSatisfiable, arguments: map[string]any{
				"vault_id": testVaultID, "node_id": 7, "content_version_id": testVersionID,
				"attachment_id": testAttachmentID, "offset": 999, "max_chars": 1,
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/api/v1/processing/profiles" {
					if test.failProfileList {
						http.Error(response, "raw-provider-response", http.StatusInternalServerError)
						return
					}
					writeReadToolProfiles(t, response)
					return
				}
				response.Header().Set("Content-Type", "application/problem+json")
				response.WriteHeader(test.status)
				writeDaemonJSON(t, response, map[string]any{
					"status": test.status, "title": "Request failed",
					"detail": "private /synthetic/path raw-provider-response", "code": test.code,
				})
			}))
			t.Cleanup(daemon.Close)
			lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
				return daemonconn.New(daemon.URL, ""), nil
			}, func(*daemonconn.Connection) error { return nil })
			server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, lease)
			encoded := exchangeRaw(t, server, requestFor("tools/call", map[string]any{"name": test.tool, "arguments": test.arguments}))
			require.Equal(t, true, decodeResult(t, encoded)["isError"])
			assert.Contains(t, string(encoded), `"code":"`+test.code+`"`)
			assert.NotContains(t, string(encoded), "/synthetic/path")
			assert.NotContains(t, string(encoded), "raw-provider-response")
			if test.failProfileList {
				assert.Contains(t, string(encoded), "The requested processing profile is unavailable.")
			} else if test.code == "processing_profile_unavailable" {
				assert.Contains(t, string(encoded), "Available processing profiles: local")
			}
			if strings.HasPrefix(test.code, "hidden_") {
				assert.Contains(t, string(encoded), "docbank photos CLI command")
				assert.Contains(t, string(encoded), "MCP photo tools remain locked")
				assert.NotContains(t, string(encoded), "unhide")
			}
		})
	}
}

func TestDaemonAcquisitionErrorsReachMCPClients(t *testing.T) {
	versionErr := &daemonconn.VersionOrderError{DaemonVersion: "v0.19.0", BinaryVersion: "v0.18.0", PID: 4242}
	for _, tc := range []struct {
		name    string
		err     error
		code    string
		message string
	}{
		{"opaque", errors.New("private /synthetic/path key=secret raw-provider-response"), "daemon_unavailable",
			"The local Docbank daemon is unavailable. Run docbank daemon status, then retry."},
		{"damaged database", fmt.Errorf("open /synthetic/path: %w", daemonconn.ErrDaemonDatabaseDamaged), "daemon_unavailable",
			"Docbank can't start because its database is damaged. Run docbank daemon status to find the log."},
		{"development schema", fmt.Errorf("open /synthetic/path: %w", corestore.ErrUnsupportedDevelopmentSchema), "daemon_unavailable",
			"Docbank can't open this vault because an unreleased development build created it. Move the contents of the vault folder aside, keeping the moved files including config.toml, then start Docbank again; the new vault will be empty with default settings. Run docbank daemon status to find the log."},
		{"port in use", fmt.Errorf("serve /synthetic/path: %w", daemonconn.ErrDaemonPortInUse), "daemon_unavailable",
			"Docbank can't start because a port it needs is already in use. Run docbank daemon status to find the log."},
		{"version order", fmt.Errorf("acquire: %w", versionErr), "daemon_version_order", versionErr.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			newLease := func() *daemonLease {
				return newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
					return nil, tc.err
				}, func(*daemonconn.Connection) error { return nil })
			}
			server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{
				Logger: slog.New(slog.NewTextHandler(&logs, nil)),
			}, newLease())
			wire := exchangeRaw(t, server, requestFor("tools/call", map[string]any{
				"name": "list_documents", "arguments": map[string]any{},
			}))
			result := decodeResult(t, wire)
			assert.Equal(t, true, result["isError"])
			structured := objectField(t, result, "structuredContent")
			assert.Equal(t, tc.code, structured["code"])
			assert.Equal(t, tc.message, structured["message"])
			resourceWire := exchangeRaw(t, server, requestFor("resources/read", map[string]any{
				"uri": canonicalTestRenditionURI(),
			}))
			assert.Equal(t, tc.message, decodeWireError(t, resourceWire).Message)
			assert.NotContains(t, string(resourceWire), "/synthetic/path")
			assert.Contains(t, logs.String(), "operation=resources/read error_code="+tc.code)
			assert.Contains(t, logs.String(), "operation=list_documents")
			assert.Contains(t, logs.String(), "error_code="+tc.code)
			assert.NotContains(t, string(wire), "/synthetic/path")
			if tc.name == "damaged database" {
				startup := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, newLease())
				require.EqualError(t, startup.prepareHTTP(t.Context(), testMCPBearer), tc.message)
			}
			if tc.name == "opaque" {
				assert.NotContains(t, string(wire), "raw-provider-response")
				assert.NotContains(t, logs.String(), "/synthetic/path")
				assert.NotContains(t, logs.String(), "secret")
				assert.NotContains(t, logs.String(), "raw-provider-response")
			}
		})
	}
}

func TestReadToolRejectsDaemonOutputOutsidePublishedSchema(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		writeDaemonJSON(t, response, api.VaultInfo{VaultID: "private-invalid-vault-id",
			VaultPath: "/synthetic/private/vault"})
	}))
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })
	result, err := invokeReadTool(t.Context(), lease, "get_vault_info", map[string]any{})
	require.Error(t, err)
	assert.Nil(t, result)
	assert.NotContains(t, err.Error(), "private-invalid")
	assert.NotContains(t, err.Error(), "/synthetic/private")
}

func TestReadToolsRejectMismatchedDaemonAuthority(t *testing.T) {
	otherVersion := "33333333-3333-4333-8333-333333333333"
	otherJob := strings.Repeat("f", 64)
	for _, test := range []struct {
		name, tool string
		arguments  map[string]any
		path       string
		response   any
	}{
		{name: "plan selector", tool: "get_processing_plan", path: "/api/v1/processing/plans",
			arguments: map[string]any{"node_id": 7, "content_version_id": testVersionID, "profile": "local"},
			response: api.ProcessingPlan{Fingerprint: strings.Repeat("a", 64), VaultUID: testVaultID,
				Selector:           api.ProcessingSelector{NodeID: 7, ContentVersionID: otherVersion, Profile: "local"},
				ProfileFingerprint: testProfileID, Flow: []api.ProcessingFlowHop{},
				DisclosedClasses: []string{}, RetainedClasses: []string{}, ConsentState: "active",
				BackupConsequence: "synthetic"}},
		{name: "status job", tool: "get_processing_status", path: "/api/v1/processing/jobs/" + strings.Repeat("e", 64),
			arguments: map[string]any{"job_id": strings.Repeat("e", 64)},
			response: api.ProcessingStatus{JobID: otherJob, State: "completed", Phase: "embedding",
				EmbeddingJobIDs: []string{}}},
		{name: "version page", tool: "list_document_versions", path: "/api/v1/nodes/7/versions",
			arguments: map[string]any{"node_id": 7, "limit": 1, "offset": 0},
			response:  api.ContentVersionPage{Items: []api.ContentVersion{}, Total: 0, Limit: 2, Offset: 0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/api/v1/nodes/7" {
					writeDaemonJSON(t, response, api.Node{ID: 7, Name: "synthetic.md", Kind: "file",
						CurrentVersionID: testVersionID, Path: "/synthetic.md"})
					return
				}
				assert.Equal(t, test.path, request.URL.Path)
				writeDaemonJSON(t, response, test.response)
			}))
			t.Cleanup(daemon.Close)
			lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
				return daemonconn.New(daemon.URL, ""), nil
			}, func(*daemonconn.Connection) error { return nil })
			result, err := invokeReadTool(t.Context(), lease, test.tool, test.arguments)
			require.Error(t, err)
			assert.Nil(t, result)
			assert.NotContains(t, err.Error(), otherVersion)
			assert.NotContains(t, err.Error(), otherJob)
		})
	}
}

func TestSearchReadRejectsResultsOutsideResolvedFence(t *testing.T) {
	otherVersion := "33333333-3333-4333-8333-333333333333"
	daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/processing/profiles":
			writeReadToolProfiles(t, response)
		case "/api/v1/processing/source-fences/resolve":
			writeDaemonJSON(t, response, api.DocumentSourceFenceResolution{Fence: api.ResolvedDocumentSourceFence{
				VaultUID: testVaultID, ContentVersionIDs: []string{testVersionID}},
				FenceFingerprint: testFenceFingerprint, ObservedScopeCount: 1})
		case "/api/v1/search":
			writeDaemonJSON(t, response, api.DocumentSearchReport{RequestedMode: "lexical", ActualMode: "lexical",
				Coverage:     api.DocumentSearchCoverage{ScopedDocuments: 1, CompleteDocuments: 1, State: "complete"},
				Degradations: []string{}, Results: []api.DocumentSearchResult{{
					VaultUID: testVaultID, NodeID: 7, ContentVersionID: otherVersion,
					Rank: 1, Score: 1, Path: "/synthetic.md", Evidence: []api.DocumentEvidenceReference{},
				}}})
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })

	result, err := invokeReadTool(t.Context(), lease, "search_documents", map[string]any{
		"query": "synthetic", "mode": "lexical", "limit": 1, "profile": "local",
		"content_version_ids": []string{testVersionID},
	})
	require.Error(t, err)
	assert.Nil(t, result)
	assert.NotContains(t, err.Error(), otherVersion)
}

func TestSearchReadScopedEmptySearchSkipsVaultInfo(t *testing.T) {
	for _, test := range []struct {
		name, query, profile string
		rerank               bool
	}{
		{name: "valid empty result", query: "synthetic", profile: "local"},
		{name: "reranked empty result", query: "synthetic", profile: "local", rerank: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			searchCalls, infoCalls := 0, 0
			var misses []api.MissLogRequest
			daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/api/v1/processing/profiles":
					writeReadToolProfiles(t, response)
				case "/api/v1/info":
					infoCalls++
					http.Error(response, "unreadable unrelated blob shard", http.StatusInternalServerError)
				case "/api/v1/search":
					searchCalls++
					var body api.DocumentSearchRequest
					if !assert.NoError(t, json.UnmarshalRead(request.Body, &body)) || !assert.NotNil(t, body.Scope) || !assert.NotNil(t, body.Scope.Filters) {
						return
					}
					assert.Equal(t, "all_live", body.Scope.Kind)
					assert.True(t, body.Scope.Filters.SourcePresent)
					assert.Empty(t, body.Fence)
					assert.Equal(t, test.rerank, body.Rerank)
					report := api.DocumentSearchReport{RequestedMode: "lexical", ActualMode: "lexical",
						Coverage:     api.DocumentSearchCoverage{State: "unknown"},
						Degradations: []string{}, Results: []api.DocumentSearchResult{}}
					if test.rerank {
						report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "skipped"}
					}
					writeDaemonJSON(t, response, report)
				case "/api/v1/miss-log":
					var receipt api.MissLogRequest
					assert.NoError(t, json.UnmarshalRead(request.Body, &receipt))
					misses = append(misses, receipt)
					response.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(daemon.Close)
			lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
				return daemonconn.New(daemon.URL, ""), nil
			}, func(*daemonconn.Connection) error { return nil })

			result, err := invokeReadTool(t.Context(), lease, "search_documents", map[string]any{
				"query": test.query, "mode": "lexical", "limit": 1, "profile": test.profile,
				"filters": map[string]any{"source_present": true}, "rerank": test.rerank,
			})
			assert.Equal(t, 1, searchCalls)
			assert.Zero(t, infoCalls)
			require.Len(t, misses, 1)
			require.NotNil(t, misses[0].Filters)
			assert.True(t, misses[0].Filters.SourcePresent)
			assert.Equal(t, []string{"source_present"}, misses[0].Filters.ActiveFields)
			assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, misses[0].Filters.ScopeFingerprint)
			require.NoError(t, err)
			output := structuredMap(t, result.StructuredContent)
			assert.Equal(t, []any{}, output["results"])
			assert.NotContains(t, output, "vault_id")
			assert.NotContains(t, output, "fence")
			assert.NotContains(t, output, "fence_fingerprint")
			assert.NotContains(t, output, "observed_scope_count")
			if test.rerank {
				assert.Equal(t, map[string]any{"outcome": "skipped", "candidate_count": float64(0)}, output["reranking"])
			}
		})
	}
}

func TestSearchReadWithNonEmptyFenceAndNoHitsSkipsDocumentResolution(t *testing.T) {
	resolveCalls, missCalls := 0, 0
	daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/processing/profiles":
			writeReadToolProfiles(t, response)
		case "/api/v1/processing/source-fences/resolve":
			writeDaemonJSON(t, response, api.DocumentSourceFenceResolution{Fence: api.ResolvedDocumentSourceFence{
				VaultUID: testVaultID, ContentVersionIDs: []string{testVersionID}},
				FenceFingerprint: testFenceFingerprint, ObservedScopeCount: 1})
		case "/api/v1/search":
			writeDaemonJSON(t, response, api.DocumentSearchReport{RequestedMode: "lexical", ActualMode: "lexical",
				Coverage:     api.DocumentSearchCoverage{ScopedDocuments: 1, CompleteDocuments: 1, State: "complete"},
				Degradations: []string{}, Results: []api.DocumentSearchResult{}})
		case "/api/v1/miss-log":
			missCalls++
			// A rejected miss receipt must still leave the empty search page intact.
			response.WriteHeader(http.StatusServiceUnavailable)
		case "/api/v1/documents/resolve":
			resolveCalls++
			t.Fatal("zero-hit search must not resolve document summaries")
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })

	result, err := invokeReadTool(t.Context(), lease, "search_documents", map[string]any{
		"query": "synthetic", "mode": "lexical", "limit": 1, "profile": "local",
		"content_version_ids": []string{testVersionID},
	})
	require.NoError(t, err)
	assert.Zero(t, resolveCalls)
	assert.Equal(t, 1, missCalls)
	assert.Empty(t, resourceLinkURIs(result))
	assert.Equal(t, []any{}, structuredMap(t, result.StructuredContent)["results"])
	assert.Equal(t, testVaultID, structuredMap(t, result.StructuredContent)["vault_id"])
}

func TestFilteredAgentEmptyMissesRetainTypedFiltersAndDistinctScopeFingerprints(t *testing.T) {
	var misses []api.MissLogRequest
	daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/processing/profiles":
			writeReadToolProfiles(t, response)
		case "/api/v1/search":
			var body api.DocumentSearchRequest
			assert.NoError(t, json.UnmarshalRead(request.Body, &body))
			writeDaemonJSON(t, response, api.DocumentSearchReport{
				AsOf:          body.AsOf,
				RequestedMode: "lexical", ActualMode: "lexical",
				Coverage:     api.DocumentSearchCoverage{State: "complete"},
				Degradations: []string{}, Results: []api.DocumentSearchResult{},
			})
		case "/api/v1/miss-log":
			var receipt api.MissLogRequest
			assert.NoError(t, json.UnmarshalRead(request.Body, &receipt))
			misses = append(misses, receipt)
			response.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })

	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{
			tool: "search_documents",
			args: map[string]any{
				"query": "missing", "mode": "lexical", "profile": "local", "as_of": "2026-01-15",
				"filters": map[string]any{"under_path": "/legal", "mime_type": "Application/PDF"},
			},
		},
		{
			tool: "search_documents",
			args: map[string]any{
				"query": "missing", "mode": "lexical", "profile": "local",
				"filters": map[string]any{"under_path": "/finance"},
			},
		},
		{
			tool: "find_conflicts",
			args: map[string]any{
				"query": "missing", "profile": "local",
				"filters": map[string]any{"under_path": "/contracts", "source_present": true},
			},
		},
		{
			tool: "search_documents",
			args: map[string]any{
				"query": "missing", "mode": "lexical", "profile": "local",
				"filters": map[string]any{},
			},
		},
	} {
		_, err := invokeReadTool(t.Context(), lease, call.tool, call.args)
		require.NoError(t, err)
	}

	require.Len(t, misses, 4)
	require.NotNil(t, misses[0].Filters)
	assert.Equal(t, "/legal", misses[0].Filters.UnderPath)
	assert.Equal(t, "application/pdf", misses[0].Filters.MIMEType)
	assert.Equal(t, "2026-01-15", misses[0].Filters.AsOf)
	assert.Equal(t, []string{"as_of", "mime_type", "under_path"}, misses[0].Filters.ActiveFields)
	assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, misses[0].Filters.ScopeFingerprint)

	require.NotNil(t, misses[1].Filters)
	assert.Equal(t, "/finance", misses[1].Filters.UnderPath)
	assert.NotEqual(t, misses[0].Filters.ScopeFingerprint, misses[1].Filters.ScopeFingerprint)

	require.NotNil(t, misses[2].Filters)
	assert.Equal(t, "/contracts", misses[2].Filters.UnderPath)
	assert.True(t, misses[2].Filters.SourcePresent)
	assert.Equal(t, []string{"source_present", "under_path"}, misses[2].Filters.ActiveFields)
	assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, misses[2].Filters.ScopeFingerprint)
	assert.NotEqual(t, misses[1].Filters.ScopeFingerprint, misses[2].Filters.ScopeFingerprint)

	assert.Nil(t, misses[3].Filters)
}

func TestSearchReadResolvesOneBoundedBatchOfCurrentDocumentsForResourceLinks(t *testing.T) {
	const resultCount = 100
	versions := make([]string, resultCount)
	results := make([]api.DocumentSearchResult, resultCount)
	identities := make([]struct {
		NodeID           int64  `json:"node_id"`
		ContentVersionID string `json:"content_version_id"`
		Path             string `json:"path"`
	}, resultCount)
	summaries := make([]api.DocumentSummary, resultCount)
	for index := range results {
		version := fmt.Sprintf("22222222-2222-4222-8222-%012d", index+1)
		path := fmt.Sprintf("/synthetic-%03d.md", index+1)
		versions[index] = version
		results[index] = api.DocumentSearchResult{VaultUID: testVaultID, NodeID: int64(index + 1),
			ContentVersionID: version, Rank: index + 1, Score: 1, Path: path,
			LexicalRank: index + 1, Evidence: []api.DocumentEvidenceReference{{Kind: "node_name"}}}
		identities[index] = struct {
			NodeID           int64  `json:"node_id"`
			ContentVersionID string `json:"content_version_id"`
			Path             string `json:"path"`
		}{NodeID: int64(index + 1), ContentVersionID: version, Path: path}
		summaries[index] = api.DocumentSummary{NodeID: int64(index + 1), ContentVersionID: version,
			Path: path, Name: path[1:], MediaType: "text/markdown", Size: 12,
			ModifiedAt: "2026-08-28T00:00:00Z", ActiveRenditions: []api.DocumentRenditionIdentity{{
				ProfileFingerprint: testProfileID, AttachmentID: testAttachmentID, BuildID: testBuildID,
			}}}
	}
	fingerprint, err := processing.SourceFenceFingerprint(processing.SourceFence{
		VaultUID: testVaultID, ContentVersionIDs: versions,
	})
	require.NoError(t, err)
	batchCalls := 0
	daemon := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/processing/profiles":
			writeReadToolProfiles(t, response)
		case "/api/v1/processing/source-fences/resolve":
			writeDaemonJSON(t, response, api.DocumentSourceFenceResolution{Fence: api.ResolvedDocumentSourceFence{
				VaultUID: testVaultID, ContentVersionIDs: versions}, FenceFingerprint: fingerprint,
				ObservedScopeCount: resultCount})
		case "/api/v1/search":
			writeDaemonJSON(t, response, api.DocumentSearchReport{RequestedMode: "lexical", ActualMode: "lexical",
				Coverage: api.DocumentSearchCoverage{ScopedDocuments: resultCount, CompleteDocuments: resultCount,
					State: "complete"}, Degradations: []string{}, Results: results})
		case "/api/v1/documents/resolve":
			batchCalls++
			if !assert.Equal(t, http.MethodPost, request.Method) {
				return
			}
			var input struct {
				Identities []struct {
					NodeID           int64  `json:"node_id"`
					ContentVersionID string `json:"content_version_id"`
					Path             string `json:"path"`
				} `json:"identities"`
			}
			if !assert.NoError(t, json.UnmarshalRead(request.Body, &input)) {
				return
			}
			if !assert.Equal(t, identities, input.Identities) {
				return
			}
			writeDaemonJSON(t, response, struct {
				Items []api.DocumentSummary `json:"items"`
			}{Items: summaries})
		case "/api/v1/documents":
			t.Fatalf("search resource-link enrichment must not enumerate documents per hit")
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })

	result, err := invokeReadTool(t.Context(), lease, "search_documents", map[string]any{
		"query": "synthetic", "mode": "lexical", "limit": resultCount, "profile": "local",
		"content_version_ids": versions,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, batchCalls)
	assert.Len(t, resourceLinkURIs(result), resultCount)
}

func newReadToolDaemon(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "synthetic-key", request.Header.Get("X-Api-Key"))
		switch request.URL.Path {
		case "/api/v1/processing/profiles":
			writeReadToolProfiles(t, response)
		case "/api/v1/info":
			writeDaemonJSON(t, response, api.VaultInfo{VaultID: testVaultID, VaultPath: "/synthetic/private/vault",
				LiveFiles: 1, LiveDirectories: 1, ContentVersions: 1, TrackedBlobs: 1})
		case "/api/v1/vault":
			writeDaemonJSON(t, response, api.VaultIdentity{VaultID: testVaultID})
		case "/api/v1/documents":
			if request.URL.Query().Has("cursor") {
				assert.Equal(t, "opaque.token", request.URL.Query().Get("cursor"))
				assert.Equal(t, "true", request.URL.Query().Get("source_present"))
			}
			pathPrefix := request.URL.Query().Get("path_prefix")
			if pathPrefix == "" {
				pathPrefix = "/"
			}
			name, mediaType := "synthetic.md", "text/markdown"
			if pathPrefix == "/synthetic.pdf" {
				name, mediaType = "synthetic.pdf", "application/pdf"
			}
			writeDaemonJSON(t, response, api.DocumentPage{SourcePresent: request.URL.Query().Get("source_present") == "true",
				PathPrefix: pathPrefix, Sort: "path", Direction: "asc", PageSize: 1,
				Items: []api.DocumentSummary{{NodeID: 7, ContentVersionID: testVersionID,
					Path: "/" + name, Name: name, MediaType: mediaType, Size: 12,
					ModifiedAt: "2026-08-28T00:00:00Z", ActiveRenditions: []api.DocumentRenditionIdentity{{
						ProfileFingerprint: testProfileID, AttachmentID: testAttachmentID, BuildID: testBuildID,
					}}}}, NextCursor: "next.token"})
		case "/api/v1/documents/resolve":
			var input api.DocumentSummaryResolveRequest
			if !assert.NoError(t, json.UnmarshalRead(request.Body, &input)) {
				return
			}
			if !assert.Len(t, input.Identities, 1) {
				return
			}
			if !assert.Equal(t, api.DocumentIdentity{NodeID: 7, ContentVersionID: testVersionID,
				Path: "/synthetic.md"}, input.Identities[0]) {
				return
			}
			writeDaemonJSON(t, response, api.DocumentSummaryResolveResponse{Items: []api.DocumentSummary{{
				NodeID: 7, ContentVersionID: testVersionID, Path: "/synthetic.md", Name: "synthetic.md",
				MediaType: "text/markdown", Size: 12, ModifiedAt: "2026-08-28T00:00:00Z",
				ActiveRenditions: []api.DocumentRenditionIdentity{{ProfileFingerprint: testProfileID,
					AttachmentID: testAttachmentID, BuildID: testBuildID}},
			}}})
		case "/api/v1/nodes/7":
			writeDaemonJSON(t, response, api.Node{ID: 7, Name: "synthetic.pdf", Kind: "file",
				SourceMetadata: &api.SourceMetadata{Fields: []document.SourceMetadataFieldV1{
					{Key: "pdf.info.encrypted", Namespace: "pdf.info", Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataBoolean, Boolean: new(true)}},
					{Key: "pdf.info.signature_field_count", Namespace: "pdf.info", Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataInteger, Integer: new(int64(2))}},
					{Key: "pdf.info.permissions", Namespace: "pdf.info", Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataStringList, Strings: []string{"Print", "High-quality print flag"}}},
					{Key: "pdf.info.last_signature_covers_file", Namespace: "pdf.info", Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataBoolean, Boolean: new(false)}},
					{Key: "pdf.info.embedded_file_count", Namespace: "pdf.info", Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataInteger, Integer: new(int64(3))}},
					{Key: "pdf.info.has_javascript", Namespace: "pdf.info", Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataBoolean, Boolean: new(true)}},
					{Key: "pdf.info.has_launch_actions", Namespace: "pdf.info", Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataBoolean, Boolean: new(true)}},
					{Key: "title", Namespace: "pdf.info", Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("Synthetic PDF")}},
				}},
				CurrentVersionID: testVersionID, Size: 12, MimeType: "application/pdf",
				ModifiedAt: "2026-08-28T00:00:00Z", Path: "/synthetic.pdf"})
		case "/api/v1/nodes/7/versions":
			writeDaemonJSON(t, response, api.ContentVersionPage{Items: []api.ContentVersion{{ID: testVersionID,
				NodeID: 7, BlobHash: strings.Repeat("a", 64), Size: 12,
				MimeType: "text/markdown", RecordedAt: "2026-08-28T00:00:00Z"}},
				Total: 1, Limit: 1, Offset: 0})
		case "/api/v1/processing/source-fences/resolve":
			var input api.DocumentSourceFenceResolveRequest
			if !assert.NoError(t, json.UnmarshalRead(request.Body, &input)) {
				return
			}
			assert.Equal(t, []string{testVersionID}, input.ContentVersionIDs)
			writeDaemonJSON(t, response, api.DocumentSourceFenceResolution{Fence: api.ResolvedDocumentSourceFence{
				VaultUID: testVaultID, ContentVersionIDs: []string{testVersionID}},
				FenceFingerprint: testFenceFingerprint, ObservedScopeCount: 1})
		case "/api/v1/search":
			var input api.DocumentSearchRequest
			if !assert.NoError(t, json.UnmarshalRead(request.Body, &input)) {
				return
			}
			assert.Equal(t, api.DocumentSourceFence{VaultUID: testVaultID,
				ContentVersionIDs: []string{testVersionID}}, input.Fence)
			writeDaemonJSON(t, response, api.DocumentSearchReport{RequestedMode: "lexical", ActualMode: "lexical",
				Coverage:     api.DocumentSearchCoverage{ScopedDocuments: 1, CompleteDocuments: 1, State: "complete"},
				Degradations: []string{"embedding_unavailable"}, Results: []api.DocumentSearchResult{{
					VaultUID: testVaultID, NodeID: 7, ContentVersionID: testVersionID,
					Rank: 1, Score: 1, Path: "/synthetic.md", Excerpt: "synthetic", LexicalRank: 1,
					Evidence: []api.DocumentEvidenceReference{{Kind: "node_name"}},
				}}})
		case "/api/v1/renditions/resolve":
			ref := processing.RenditionReference{VaultUID: testVaultID, NodeID: 7, ContentVersionID: testVersionID, ContentSHA256: strings.Repeat("a", 64), RenditionAttachmentID: testAttachmentID, BuildID: testBuildID, RenditionSHA256: strings.Repeat("d", 64)}
			writeDaemonJSON(t, response, api.RenditionResolutionPage{Items: []api.RenditionResolution{{NodeID: 7, ContentVersionID: testVersionID, ContentSHA256: ref.ContentSHA256, State: "ready", Reference: &ref, Completeness: "complete"}}})
		case "/api/v1/renditions/windows":
			writeDaemonJSON(t, response, api.RenditionTextWindow{VaultID: testVaultID, NodeID: 7,
				ContentVersionID: testVersionID, AttachmentID: testAttachmentID,
				BuildID: testBuildID, ProfileFingerprint: testProfileID, Text: "é界🙂",
				MediaType: "text/markdown", Checksum: strings.Repeat("d", 64),
				RequestedOffset: 1, ActualStart: 1, ActualEnd: 4, NextOffset: 4,
				ResponseBytes: len("é界🙂")})
		case "/api/v1/processing/plans":
			writeDaemonJSON(t, response, api.ProcessingPlan{Fingerprint: strings.Repeat("d", 64),
				VaultUID: testVaultID, Selector: api.ProcessingSelector{NodeID: 7,
					ContentVersionID: testVersionID, Profile: "local"}, ProfileFingerprint: testProfileID,
				Flow: []api.ProcessingFlowHop{}, DisclosedClasses: []string{}, RetainedClasses: []string{},
				ConsentState: "active", BackupConsequence: "derivatives are backed up"})
		case "/api/v1/processing/jobs/" + strings.Repeat("e", 64):
			writeDaemonJSON(t, response, api.ProcessingStatus{JobID: strings.Repeat("e", 64),
				State: "failed", Phase: "queued", FailureCode: "document_chars_exceeded",
				FailureCharacters: 131_900, FailureCharacterLimit: 100_000,
				EmbeddingJobIDs: []string{}, CompletedBindings: 0, ReusedRows: 3, ProviderCalls: 2})
		case "/api/v1/coverage":
			writeDaemonJSON(t, response, api.CoverageReport{VaultUID: testVaultID,
				ProfileFingerprint: testProfileID, State: "complete",
				Renditions: api.CoverageClass{Name: "rendition", Required: true, State: "complete", Complete: 1, Total: 1},
				Embeddings: []api.CoverageClass{}})
		default:
			http.NotFound(response, request)
		}
	}))
}

func writeDaemonJSON(t *testing.T, response http.ResponseWriter, value any) {
	t.Helper()
	response.Header().Set("Content-Type", "application/json")
	require.NoError(t, json.MarshalWrite(response, value))
}

func structuredMap(t *testing.T, value any) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	var result map[string]any
	require.NoError(t, json.Unmarshal(encoded, &result))
	return result
}

func resourceLinkURIs(result *sdkmcp.CallToolResult) []string {
	var uris []string
	for _, content := range result.Content {
		if link, ok := content.(*sdkmcp.ResourceLink); ok {
			uris = append(uris, link.URI)
		}
	}
	return uris
}

func canonicalTestRenditionURI() string {
	return "docbank://vaults/" + testVaultID + "/documents/7/versions/" +
		testVersionID + "/renditions/" + testAttachmentID
}

func invokeReadTool(
	ctx context.Context, lease *daemonLease, name string, arguments map[string]any,
) (*sdkmcp.CallToolResult, error) {
	raw, err := json.Marshal(arguments)
	if err != nil {
		return nil, err
	}
	validator := mustResolveSchema(catalogMap(toolCatalog(ServerOptions{}))[name].OutputSchema)
	result, err := executeReadTool(ctx, lease, newProcessingPlanRegistry(), name, validator, raw)
	if domain, ok := domainToolError(err); ok {
		return domain, nil
	}
	return result, err
}

func TestListDocumentsAndGetDocumentSkipVaultInventory(t *testing.T) {
	for _, tc := range []struct {
		name      string
		path      string
		status    int
		wantError bool
	}{
		{"inventory_failure", "/api/v1/info", http.StatusInternalServerError, false},
		{"identity_failure", "/api/v1/vault", http.StatusServiceUnavailable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newReadToolDaemon(t)
			t.Cleanup(fixture.Close)
			var hits atomic.Int64
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.path {
					hits.Add(1)
					http.Error(w, "synthetic daemon failure", tc.status)
					return
				}
				fixture.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(daemon.Close)
			for _, tool := range []string{"list_documents", "get_document"} {
				t.Run(tool, func(t *testing.T) {
					lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
						return daemonconn.New(daemon.URL, "synthetic-key"), nil
					}, func(*daemonconn.Connection) error { return nil })
					args := map[string]any{"page_size": 1}
					if tool == "get_document" {
						args = map[string]any{"node_id": 7, "content_version_id": testVersionID}
					}
					before := hits.Load()
					result, err := invokeReadTool(t.Context(), lease, tool, args)
					if tc.wantError {
						require.Error(t, err)
						require.Greater(t, hits.Load(), before, "tool must reach the failing vault identity route")
						return
					}
					require.NoError(t, err)
					require.False(t, result.IsError)
					require.Contains(t, resourceLinkURIs(result), canonicalTestRenditionURI())
				})
			}
		})
	}
}

func TestSearchReadRerankOutputAndFalseBaseline(t *testing.T) {
	const secondVersionID = "33333333-3333-4333-8333-333333333333"
	for _, tc := range []struct {
		name    string
		rerank  bool
		outcome string
	}{{"false", false, ""}, {"applied", true, "applied"}, {"degraded", true, "degraded"}} {
		t.Run(tc.name, func(t *testing.T) {
			versions := []string{testVersionID}
			documents := []api.DocumentSummary{{NodeID: 7, ContentVersionID: testVersionID, Path: "/synthetic.md", Name: "synthetic.md", MediaType: "text/markdown", ModifiedAt: "2026-08-28T00:00:00Z", ActiveRenditions: []api.DocumentRenditionIdentity{}}}
			if tc.outcome == "applied" {
				versions = append(versions, secondVersionID)
				documents = append(documents, api.DocumentSummary{NodeID: 8, ContentVersionID: secondVersionID, Path: "/second.md", Name: "second.md", MediaType: "text/markdown", ModifiedAt: "2026-08-28T00:00:00Z", ActiveRenditions: []api.DocumentRenditionIdentity{}})
			}
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/processing/profiles":
					writeReadToolProfiles(t, w)
				case "/api/v1/search":
					var body map[string]any
					if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
						http.Error(w, "invalid synthetic search request", http.StatusBadRequest)
						return
					}
					if tc.rerank {
						assert.Equal(t, true, body["rerank"])
					} else {
						assert.NotContains(t, body, "rerank")
					}
					hit := map[string]any{"vault_uid": testVaultID, "node_id": 7, "content_version_id": testVersionID, "rank": 1, "score": 1.0 / 61, "path": "/synthetic.md", "lexical_rank": 1, "evidence": []any{map[string]any{"kind": "node_name"}}}
					report := map[string]any{"requested_mode": "lexical", "actual_mode": "lexical", "coverage": map[string]any{"binding_required": false, "scoped_documents": len(versions), "complete_documents": len(versions), "state": "complete"}, "degradations": []any{}, "results": []any{hit}, "trace": []any{}, "truncated": false}
					if tc.outcome == "applied" {
						hit["score"], hit["rerank_relevance"] = 0.0, 0.0
						report["results"] = []any{hit, map[string]any{"vault_uid": testVaultID, "node_id": 8, "content_version_id": secondVersionID, "rank": 2, "score": 1.0 / 62, "path": "/second.md", "lexical_rank": 2, "evidence": []any{map[string]any{"kind": "node_name"}}}}
						report["reranking"] = map[string]any{"outcome": "applied", "candidate_count": 1, "profile_id": "synthetic-reranker/v2"}
					}
					if tc.outcome == "degraded" {
						report["reranking"] = map[string]any{"outcome": "degraded", "cause": "authorization_denied", "candidate_count": 1}
						report["degradations"] = []string{"reranking_degraded"}
					}
					writeDaemonJSON(t, w, report)
				case "/api/v1/documents/resolve":
					writeDaemonJSON(t, w, map[string]any{"items": documents})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(daemon.Close)
			lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) { return daemonconn.New(daemon.URL, ""), nil }, func(*daemonconn.Connection) error { return nil })
			result, err := invokeReadTool(t.Context(), lease, "search_documents", map[string]any{"query": "synthetic", "mode": "lexical", "profile": "local", "filters": map[string]any{}, "rerank": tc.rerank})
			require.NoError(t, err)
			output := structuredMap(t, result.StructuredContent)
			hits, ok := output["results"].([]any)
			require.True(t, ok)
			if tc.outcome == "applied" {
				require.Len(t, hits, 2)
			} else {
				require.Len(t, hits, 1)
			}
			hit, ok := hits[0].(map[string]any)
			require.True(t, ok)
			if tc.outcome == "" {
				assert.NotContains(t, output, "reranking")
				assert.NotContains(t, hit, "rerank_relevance")
			} else {
				receipt, ok := output["reranking"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, tc.outcome, receipt["outcome"])
				if tc.outcome == "applied" {
					assert.EqualValues(t, 1, receipt["candidate_count"])
					assert.Equal(t, "synthetic-reranker/v2", receipt["profile_id"])
					require.Contains(t, hit, "rerank_relevance")
					assert.EqualValues(t, 0, hit["rerank_relevance"])
					secondHit, ok := hits[1].(map[string]any)
					require.True(t, ok)
					assert.NotContains(t, secondHit, "rerank_relevance")
					assert.InDelta(t, 1.0/62, secondHit["score"], 1e-9)
				} else {
					assert.NotContains(t, hit, "rerank_relevance")
					assert.Equal(t, "authorization_denied", receipt["cause"])
				}
			}
		})
	}
}

func writeReadToolProfiles(t *testing.T, response http.ResponseWriter) {
	t.Helper()
	writeDaemonJSON(t, response, []api.ProcessingProfileSummary{{Name: "local", Fingerprint: strings.Repeat("a", 64), EmbeddingBindings: []string{"query"}, QueryEmbeddingBindings: []string{"query"}, RerankingAvailable: true}})
}

func TestResolveRenditionReferenceFeedsTextTool(t *testing.T) {
	daemon := newReadToolDaemon(t)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, "synthetic-key"), nil
	}, func(*daemonconn.Connection) error { return nil })
	result, err := invokeReadTool(t.Context(), lease, "resolve_rendition", map[string]any{"node_id": 7, "content_version_id": testVersionID, "profile": "local"})
	require.NoError(t, err)
	require.False(t, result.IsError)
	page := structuredMap(t, result.StructuredContent)
	items, ok := page["items"].([]any)
	require.True(t, ok)
	require.Len(t, items, 1)
	item, ok := items[0].(map[string]any)
	require.True(t, ok)
	ref := objectField(t, item, "reference")
	result, err = invokeReadTool(t.Context(), lease, "read_rendition_text", map[string]any{"vault_id": ref["vault_uid"], "node_id": ref["node_id"], "content_version_id": ref["content_version_id"], "attachment_id": ref["rendition_attachment_id"], "offset": 1, "max_chars": 3})
	require.NoError(t, err)
	require.False(t, result.IsError)
	output := structuredMap(t, result.StructuredContent)
	require.Equal(t, "é界🙂", output["text"])
	require.EqualValues(t, 4, output["next_offset"])
}

func TestImportReadTools(t *testing.T) {
	collection := api.Collection{ID: testVersionID, SourceKind: "file", SourceDescription: "synthetic", StartedAt: "2026-01-01T00:00:00Z", LabelRevision: 1, LabelUpdatedAt: "2026-01-01T00:00:00Z"}
	node := api.Node{ID: 7, Name: "synthetic.txt", Kind: "file", Revision: 1, CreatedAt: "2026-01-01", ModifiedAt: "2026-01-01"}
	fact := api.ProvenanceFact{Identity: strings.Repeat("a", 64), NodeID: 7, IngestID: testVersionID, SourceKind: "file", SourceDescription: "synthetic", OriginalPath: "/source/synthetic.txt", Active: true}
	for _, tc := range []struct {
		name, path string
		args       map[string]any
		response   any
	}{
		{"list_collections", "/api/v1/collections", map[string]any{}, api.CollectionPage{Items: []api.Collection{collection}, Total: 1, Limit: 100}},
		{"list_collection_members", "/api/v1/collections/" + testVersionID + "/members", map[string]any{"collection_id": testVersionID, "limit": 1, "offset": 2}, api.CollectionMemberPage{Collection: collection, Items: []api.Node{{ID: 7, Name: "synthetic.txt", Kind: "file", Revision: 1, CreatedAt: "2026-01-01", ModifiedAt: "2026-01-01", Path: "/synthetic.txt", Size: 42, MimeType: "text/plain", BlobHash: strings.Repeat("a", 64), CurrentVersionID: testVersionID}}, Total: 3, Limit: 1, Offset: 2}},
		{"list_document_provenance", "/api/v1/nodes/7/provenance", map[string]any{"node_id": 7}, api.ProvenancePage{Node: node, Items: []api.ProvenanceFact{fact}, Total: 1, Limit: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.path, r.URL.Path)
				if tc.name == "list_collection_members" {
					assert.Equal(t, "1", r.URL.Query().Get("limit"))
					assert.Equal(t, "2", r.URL.Query().Get("offset"))
				} else {
					assert.Equal(t, "100", r.URL.Query().Get("limit"))
					assert.Equal(t, "0", r.URL.Query().Get("offset"))
				}
				writeDaemonJSON(t, w, tc.response)
			}))
			t.Cleanup(daemon.Close)
			lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) { return daemonconn.New(daemon.URL, ""), nil }, func(*daemonconn.Connection) error { return nil })
			result, err := invokeReadTool(t.Context(), lease, tc.name, tc.args)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.False(t, result.IsError)
			output, ok := result.StructuredContent.(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "untrusted", output["content_trust"])
			assert.Equal(t, "private", output["cacheScope"])
			items, ok := output["items"].([]any)
			require.True(t, ok)
			require.Len(t, items, 1)
			item, ok := items[0].(map[string]any)
			require.True(t, ok)
			if tc.name == "list_collection_members" {
				assert.EqualValues(t, 7, item["node_id"])
				assert.Equal(t, testVersionID, item["current_version_id"])
				assert.EqualValues(t, 42, item["size"])
				assert.Equal(t, "text/plain", item["mime_type"])
				assert.Equal(t, strings.Repeat("a", 64), item["blob_hash"])
			}
			if tc.name == "list_document_provenance" {
				assert.NotContains(t, output["node"], "path")
				assert.Equal(t, "/source/synthetic.txt", item["original_path"])
			}
		})
	}
}

func TestImportReadEmptyAndMissingPages(t *testing.T) {
	for _, tc := range []struct {
		name, tool, body string
		args             map[string]any
		status           int
		wantError        bool
	}{
		{"empty", "list_collections", `{"items":[],"total":0,"limit":100,"offset":0}`, map[string]any{}, 200, false},
		{"missing collection", "list_collection_members", `{"code":"not_found","message":"not found"}`, map[string]any{"collection_id": testVersionID}, 404, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(daemon.Close)
			lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) { return daemonconn.New(daemon.URL, ""), nil }, func(*daemonconn.Connection) error { return nil })
			result, err := invokeReadTool(t.Context(), lease, tc.tool, tc.args)
			if tc.wantError {
				assert.True(t, err != nil || (result != nil && result.IsError))
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.False(t, result.IsError)
		})
	}
}

func TestImportReadActionableErrors(t *testing.T) {
	for _, tc := range []struct {
		name, tool    string
		args          map[string]any
		respond       func(http.ResponseWriter)
		code, message string
	}{
		{"directory", "list_document_provenance", map[string]any{"node_id": 7}, func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"status":422,"code":"not_file","detail":"private details"}`)
		}, "not_file", "folder"},
		{"large page", "list_collections", map[string]any{}, func(w http.ResponseWriter) {
			writeDaemonJSON(t, w, api.CollectionPage{Items: []api.Collection{{ID: testVersionID, SourceKind: "file", SourceDescription: strings.Repeat("x", maxToolResponseBytes), LabelRevision: 1}}, Total: 1, Limit: 100})
		}, "result_too_large", "limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tc.respond(w) }))
			t.Cleanup(daemon.Close)
			lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) { return daemonconn.New(daemon.URL, ""), nil }, func(*daemonconn.Connection) error { return nil })
			server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, lease)
			encoded := exchangeRaw(t, server, requestFor("tools/call", map[string]any{"name": tc.tool, "arguments": tc.args}))
			result := decodeResult(t, encoded)
			assert.Equal(t, true, result["isError"])
			assert.Contains(t, string(encoded), `"code":"`+tc.code+`"`)
			assert.Contains(t, string(encoded), tc.message)
			assert.NotContains(t, string(encoded), "private details")
		})
	}
}
