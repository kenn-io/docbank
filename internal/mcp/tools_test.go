package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/mcptoolname"
	"go.kenn.io/kit/mcptoolschema"
)

func TestToolNames(t *testing.T) {
	server := NewServerWithOptions(ServerOptions{
		AllowProcessing: true, AllowPackageWrites: true, AllowPhotoEdits: true,
		AllowExportWrites: true, AllowReportWrites: true, AllowKataWrites: true,
	})
	require.NoError(t, mcptoolname.Check(t.Context(), server.sdk))
}

func TestToolSchemas(t *testing.T) {
	server := NewServerWithOptions(ServerOptions{
		AllowProcessing: true, AllowPackageWrites: true, AllowPhotoEdits: true,
		AllowExportWrites: true, AllowReportWrites: true, AllowKataWrites: true,
	})
	require.NoError(t, mcptoolschema.Check(t.Context(), server.sdk))
}

// Budgets fit the current catalog exactly; a larger catalog needs a reviewed
// raise.
const (
	defaultToolCatalogBudget  = 177_083
	allWriteToolCatalogBudget = 275_274
)

func listCatalogThroughClient(t *testing.T, server *Server) *sdkmcp.ListToolsResult {
	t.Helper()
	ct, st := sdkmcp.NewInMemoryTransports()
	ss, err := server.sdk.Connect(t.Context(), st, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, ss.Close()) })
	cs, err := sdkmcp.NewClient(testImplementation(), nil).Connect(t.Context(), ct, &sdkmcp.ClientSessionOptions{ProtocolVersion: ProtocolVersion})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cs.Close()) })
	result, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, result.NextCursor, "catalog budget must cover every tool")
	return result
}

func catalogJSON(t *testing.T, value any) []byte {
	t.Helper()
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false) // Match the SDK's JSON-RPC encoder.
	require.NoError(t, encoder.Encode(value))
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
}

func catalogWireJSON(t *testing.T, server *Server) json.RawMessage {
	t.Helper()
	var wire struct {
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal(exchangeRaw(t, server, requestFor("tools/list", nil)), &wire))
	return wire.Result
}

func toolCatalogBudgetError(t *testing.T, result *sdkmcp.ListToolsResult, ceiling int) error {
	t.Helper()
	// Measure compact JSON of the complete client-decoded result.
	data := catalogJSON(t, result)
	if len(data) <= ceiling {
		return nil
	}
	var details strings.Builder
	fmt.Fprintf(&details, "tool catalog: %d bytes exceeds %d-byte budget", len(data), ceiling)
	for _, tool := range result.Tools {
		data := catalogJSON(t, tool)
		fmt.Fprintf(&details, "\n%s: %d bytes", tool.Name, len(data))
	}
	return errors.New(details.String())
}

func TestToolCatalogBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options ServerOptions
		ceiling int
	}{
		{name: "default", ceiling: defaultToolCatalogBudget},
		{name: "all writes", ceiling: allWriteToolCatalogBudget, options: ServerOptions{
			AllowProcessing: true, AllowPackageWrites: true, AllowPhotoEdits: true,
			AllowExportWrites: true, AllowReportWrites: true, AllowKataWrites: true,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServerWithOptions(tc.options)
			result := listCatalogThroughClient(t, server)
			require.Len(t, catalogJSON(t, result), len(catalogWireJSON(t, server)))
			require.NoError(t, toolCatalogBudgetError(t, result, tc.ceiling))
		})
	}
}

func TestToolCatalogBudgetRejectsOversize(t *testing.T) {
	server := NewServerWithOptions(ServerOptions{})
	baseline := listCatalogThroughClient(t, server)
	// Replace a description so the measured size covers unescaped HTML characters.
	fixture := *baseline.Tools[0]
	fixture.Description = "<>&"
	server.sdk.AddTool(&fixture, func(context.Context, *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		return &sdkmcp.CallToolResult{}, nil
	})
	result := listCatalogThroughClient(t, server)
	data := catalogJSON(t, result)
	wire := catalogWireJSON(t, server)
	require.Len(t, wire, len(data))
	// Derive the ceiling from the measured catalog so the check never depends on
	// headroom under the production budget.
	require.NoError(t, toolCatalogBudgetError(t, result, len(data)))
	ceiling := len(data) - 1
	err := toolCatalogBudgetError(t, result, ceiling)
	require.ErrorContains(t, err, fmt.Sprintf("%d bytes exceeds %d-byte budget", len(data), ceiling))
	var catalog struct {
		Tools []json.RawMessage `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(wire, &catalog))
	require.ErrorContains(t, err, fmt.Sprintf("%s: %d bytes", fixture.Name, len(catalog.Tools[0])))
}

func TestDefaultToolCatalogIsFixedBoundedAndReadOnly(t *testing.T) {
	tools := toolCatalog(ServerOptions{})
	wantNames := []string{
		"docbank_skills",
		"list_hosted_vaults", "search_hosted_vault", "list_hosted_folder", "read_hosted_document",
		"match_answer_cards",
		"read_document_content", "get_original_download_url",
		"resolve_text_citation", "check_answer", "get_text_outline", "read_text_section",
		"get_kata_context",
		"get_export_plan", "get_export_problems",
		"get_report_summary", "get_report_dates",
		"get_export_status",
		"get_vault_info", "list_changes", "list_documents", "answer_question", "search_documents", "find_conflicts", "get_document",
		"list_collections", "list_collection_members", "list_document_provenance", "list_document_versions", "find_documents_by_hash", "resolve_rendition", "read_rendition_text", "get_processing_plan",
		"get_processing_status", "get_processing_coverage", "get_package_import",
		"get_package_preflight", "list_package_preflight_diagnostics",
		"list_package_custodians", "find_people", "get_document_dates", "get_document_people", "get_person",
		"list_packages", "get_package", "list_package_members", "get_package_record",
		"lookup_bates_label",
		"list_bates_namespaces", "preview_bates_stamp", "get_bates_allocation",
		"list_bates_exports", "get_bates_export", "find_bates_exports", "get_photo_asset", "get_photo_faces",
	}
	require.Len(t, tools, len(wantNames))
	for index, tool := range tools {
		assert.Equal(t, wantNames[index], tool.Name)
		require.NotNil(t, tool.Annotations)
		assert.True(t, tool.Annotations.ReadOnlyHint)
		assert.Equal(t, tool.Name != "get_original_download_url", tool.Annotations.IdempotentHint)
		assert.Equal(t, new(false), tool.Annotations.DestructiveHint)
		openWorld := tool.Name == "get_kata_context" || tool.Name == "search_documents" || tool.Name == "answer_question" ||
			strings.Contains(tool.Name, "_hosted_")
		assert.Equal(t, new(openWorld), tool.Annotations.OpenWorldHint, tool.Name)
		assertSchemaContract(t, tool.InputSchema)
		assertSchemaContract(t, tool.OutputSchema)
		assert.Equal(t, map[string]any{"maxResponseBytes": maxToolResponseBytes}, tool.Meta["io.docbank/bounds"])
	}
	assert.NotContains(t, catalogNames(tools), "start_processing")
}

func TestWriteToolsAreIndependentConstructionTimeOptIns(t *testing.T) {
	readOnly := catalogNames(toolCatalog(ServerOptions{}))
	enabledTools := toolCatalog(ServerOptions{AllowProcessing: true, AllowPackageWrites: true})
	enabled := catalogNames(enabledTools)
	require.Equal(t, append(append([]string{}, readOnly...), "start_processing", "preflight_load_file_package", "start_package_import",
		"resolve_package_custodian", "assign_package_custodian", "ensure_bates_namespace", "reserve_bates_range", "publish_bates_export", "publish_numbered_pdf",
		"export_bates_file", "export_load_file_package", "export_recipient_package", "prepare_native_pdf", "resolve_native_pdf", "render_native_pdf"), enabled)

	for _, write := range enabledTools[len(readOnly):] {
		require.NotNil(t, write.Annotations)
		assert.False(t, write.Annotations.ReadOnlyHint)
		assert.Equal(t, slices.Contains([]string{"start_package_import", "ensure_bates_namespace", "reserve_bates_range", "publish_bates_export", "publish_numbered_pdf"}, write.Name), write.Annotations.IdempotentHint)
		assert.Equal(t, new(write.Name == "assign_package_custodian" || write.Name == "export_bates_file" ||
			write.Name == "export_load_file_package" || write.Name == "export_recipient_package"), write.Annotations.DestructiveHint)
		assert.Equal(t, new(true), write.Annotations.OpenWorldHint)
	}

	for _, test := range []struct {
		options ServerOptions
		writes  []string
	}{
		{},
		{options: ServerOptions{AllowProcessing: true}, writes: []string{"start_processing"}},
		{options: ServerOptions{AllowKataWrites: true}, writes: []string{"cite_kata_evidence"}},
		{options: ServerOptions{AllowPackageWrites: true}, writes: []string{"preflight_load_file_package", "start_package_import", "resolve_package_custodian", "assign_package_custodian", "ensure_bates_namespace", "reserve_bates_range", "publish_bates_export", "publish_numbered_pdf", "export_bates_file", "export_load_file_package", "export_recipient_package", "prepare_native_pdf", "resolve_native_pdf", "render_native_pdf"}},
		{options: ServerOptions{AllowProcessing: true, AllowPackageWrites: true}, writes: []string{"start_processing", "preflight_load_file_package", "start_package_import", "resolve_package_custodian", "assign_package_custodian", "ensure_bates_namespace", "reserve_bates_range", "publish_bates_export", "publish_numbered_pdf", "export_bates_file", "export_load_file_package", "export_recipient_package", "prepare_native_pdf", "resolve_native_pdf", "render_native_pdf"}},
	} {
		server := newServerWithOptions(testImplementation(), test.options)
		discovery := decodeResult(t, exchangeRaw(t, server, requestFor("server/discover", nil)))
		capabilities := objectField(t, discovery, "capabilities")
		assert.Equal(t, map[string]any{}, objectField(t, capabilities, "tools"))
		assert.NotContains(t, objectField(t, capabilities, "tools"), "listChanged")
		instructions, ok := discovery["instructions"].(string)
		require.True(t, ok)
		assert.Equal(t, test.options.AllowProcessing, strings.Contains(instructions, "prior operator consent"))
		assert.Equal(t, test.options.AllowPackageWrites, strings.Contains(instructions, "Package writes"))

		listed := decodeResult(t, exchangeRaw(t, server, requestFor("tools/list", map[string]any{})))
		wantListed := append(slices.Clone(readOnly), test.writes...)
		slices.Sort(wantListed)
		assert.Equal(t, wantListed, listedToolNames(t, listed))
		assert.EqualValues(t, toolCatalogTTLMs, listed["ttlMs"])
		assert.Equal(t, "public", listed["cacheScope"])
		assert.Equal(t, "complete", listed["resultType"])
		assert.Empty(t, listed["nextCursor"])
	}
}

func TestToolsListTransmitsRegisteredSchemasAnnotationsAndBounds(t *testing.T) {
	server := newServerWithOptions(testImplementation(), ServerOptions{AllowProcessing: true, AllowPackageWrites: true, AllowKataWrites: true})
	listed := decodeResult(t, exchangeRaw(t, server, requestFor("tools/list", map[string]any{})))
	assert.EqualValues(t, toolCatalogTTLMs, listed["ttlMs"])
	assert.Equal(t, "public", listed["cacheScope"])
	assert.Equal(t, "complete", listed["resultType"])
	assert.Empty(t, listed["nextCursor"])
	wireTools := listedToolsByName(t, listed)
	registered := catalogMap(toolCatalog(ServerOptions{
		AllowProcessing: true, AllowPackageWrites: true, AllowKataWrites: true,
	}))
	require.Len(t, wireTools, len(registered))

	for name, want := range registered {
		got := wireTools[name]
		require.NotNil(t, got, "tools/list omitted %s", name)
		assertJSONValueEqual(t, want.InputSchema, got["inputSchema"], name+" input schema")
		// Anthropic rejects these keywords at the root of a tool input schema.
		input := objectField(t, got, "inputSchema")
		for _, keyword := range []string{"oneOf", "allOf", "anyOf"} {
			assert.NotContains(t, input, keyword, name)
		}
		assertJSONValueEqual(t, want.OutputSchema, got["outputSchema"], name+" output schema")
		assertJSONValueEqual(t, want.Annotations, got["annotations"], name+" annotations")
		assertJSONValueEqual(t, want.Meta, got["_meta"], name+" metadata")
		meta := objectField(t, got, "_meta")
		assert.EqualValues(t, maxToolResponseBytes,
			objectField(t, meta, "io.docbank/bounds")["maxResponseBytes"])
	}
}

func TestRegisteredToolsRejectUnknownArgumentsBeforeHandlers(t *testing.T) {
	response := exchangeRaw(t, newTestServer(), requestFor("tools/call", map[string]any{
		"name": "list_documents", "arguments": map[string]any{"unknown": "synthetic"},
	}))
	wireErr := decodeWireError(t, response)
	assert.Equal(t, int64(jsonrpc.CodeInvalidParams), wireErr.Code)
	assert.Equal(t, "invalid tool arguments", wireErr.Message)
}

func TestSearchDocumentsMissingScopeNamesSelectors(t *testing.T) {
	const scopeMessage = "invalid tool arguments: search_documents needs filters ({} searches the whole vault) or content_version_ids"
	for _, tc := range []struct {
		name      string
		arguments map[string]any
		message   string
	}{
		{name: "no scope", arguments: map[string]any{"query": "orchard planning", "profile": "local"}, message: scopeMessage},
		{name: "no scope and invalid mode", arguments: map[string]any{"query": "orchard", "mode": "fuzzy"}, message: "invalid tool arguments"},
		{name: "no scope and impossible as_of date", arguments: map[string]any{"query": "orchard", "as_of": "2026-02-30"}, message: "invalid tool arguments"},
		{name: "no scope and blank query keeps the generic error", arguments: map[string]any{"query": " "}, message: "invalid tool arguments"},
		{name: "null filters", arguments: map[string]any{"query": "orchard", "filters": nil}, message: "invalid tool arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wireErr := decodeWireError(t, callToolWire(t, "search_documents", tc.arguments))
			assert.Equal(t, int64(jsonrpc.CodeInvalidParams), wireErr.Code)
			assert.Equal(t, tc.message, wireErr.Message)
		})
	}

	// Only unscoped blank queries are refused; a scoped one reaches the handler.
	blank := decodeResult(t, callToolWire(t, "search_documents", map[string]any{"query": " ", "filters": map[string]any{}}))
	assert.Equal(t, "daemon_unavailable", objectField(t, blank, "structuredContent")["code"])
}

func TestRegisteredToolsEnforceDaemonIdentityAndTimeGrammars(t *testing.T) {
	validUUID := "00000000-0000-4000-8000-000000000007"
	invalidUUIDs := []string{
		"00000000-0000-5000-8000-000000000007",
		"00000000-0000-4000-7000-000000000007",
		"00000000-0000-4000-8000-00000000000G",
		"00000000-0000-4000-8000-00000000007",
	}
	for _, value := range invalidUUIDs {
		t.Run("invalid UUID "+value, func(t *testing.T) {
			wireErr := decodeWireError(t, callToolWire(t, "get_document", map[string]any{
				"node_id": 7, "content_version_id": value,
			}))
			assert.Equal(t, int64(jsonrpc.CodeInvalidParams), wireErr.Code)
		})
	}
	validIdentity := decodeResult(t, callToolWire(t, "get_document", map[string]any{
		"node_id": 7, "content_version_id": validUUID,
	}))
	assert.Equal(t, "daemon_unavailable", objectField(t, validIdentity, "structuredContent")["code"],
		"valid identity must reach the daemon acquisition boundary")

	for _, value := range []string{"not-a-date", "2026-02-30T00:00:00Z", "2026-08-28T00:00:00"} {
		t.Run("invalid date "+value, func(t *testing.T) {
			wireErr := decodeWireError(t, callToolWire(t, "search_documents", map[string]any{
				"query": "synthetic", "profile": "local",
				"filters": map[string]any{"modified_since": value},
			}))
			assert.Equal(t, int64(jsonrpc.CodeInvalidParams), wireErr.Code)
		})
	}
	validTime := decodeResult(t, callToolWire(t, "search_documents", map[string]any{
		"query": "synthetic", "profile": "local",
		"filters": map[string]any{"modified_since": "2026-08-28T01:02:03.123456789+02:30"},
	}))
	assert.Equal(t, "daemon_unavailable", objectField(t, validTime, "structuredContent")["code"],
		"absolute RFC3339Nano input must reach the daemon acquisition boundary")
}

func TestRegisteredToolsEnforceDaemonByteBounds(t *testing.T) {
	tooManyPathBytes := "/" + strings.Repeat("é", maxPathCharacters/2)
	require.LessOrEqual(t, len([]rune(tooManyPathBytes)), maxPathCharacters)
	require.Greater(t, len(tooManyPathBytes), maxPathBytes)
	pathErr := decodeWireError(t, callToolWire(t, "list_documents", map[string]any{"path_prefix": tooManyPathBytes}))
	assert.Equal(t, int64(jsonrpc.CodeInvalidParams), pathErr.Code)

	validPath := "/" + strings.Repeat("x", maxPathBytes-1)
	validPathResult := decodeResult(t, callToolWire(t, "list_documents", map[string]any{"path_prefix": validPath}))
	assert.Equal(t, "daemon_unavailable", objectField(t, validPathResult, "structuredContent")["code"])

	tooManyCursorBytes := strings.Repeat("é", maxCursorCharacters/2+1)
	require.LessOrEqual(t, len([]rune(tooManyCursorBytes)), maxCursorCharacters)
	require.Greater(t, len(tooManyCursorBytes), maxCursorBytes)
	cursorErr := decodeWireError(t, callToolWire(t, "list_documents", map[string]any{"cursor": tooManyCursorBytes}))
	assert.Equal(t, int64(jsonrpc.CodeInvalidParams), cursorErr.Code)

	changeCursorErr := decodeWireError(t, callToolWire(t, "list_changes", map[string]any{
		"cursor": strings.Repeat("é", 65),
	}))
	assert.Equal(t, int64(jsonrpc.CodeInvalidParams), changeCursorErr.Code)

	validCursorResult := decodeResult(t, callToolWire(t, "list_documents", map[string]any{
		"cursor": strings.Repeat("a", maxCursorBytes-2) + ".a",
	}))
	assert.Equal(t, "daemon_unavailable", objectField(t, validCursorResult, "structuredContent")["code"])
}

func TestToolSchemasPinInputsBoundsAndStableIdentities(t *testing.T) {
	tools := catalogMap(toolCatalog(ServerOptions{AllowProcessing: true, AllowPackageWrites: true}))

	assertSchemaAccepts(t, tools["get_vault_info"].InputSchema, map[string]any{})
	assertSchemaRejects(t, tools["get_vault_info"].InputSchema, map[string]any{"extra": true})

	list := tools["list_documents"]
	assertSchemaAccepts(t, list.InputSchema, map[string]any{"path_prefix": "/synthetic", "page_size": 250})
	assertSchemaRejects(t, list.InputSchema, map[string]any{"page_size": 251})
	assertSchemaRejects(t, list.InputSchema, map[string]any{"cursor": strings.Repeat("c", 2049)})
	assertSchemaRejects(t, list.InputSchema, map[string]any{"unknown": "value"})
	assertSchemaRejects(t, list.OutputSchema, map[string]any{
		"path_prefix": "/", "sort": "path", "direction": "asc", "page_size": 50,
		"items": []any{}, "next_cursor": "é.a", "ttlMs": 0, "cacheScope": "private",
	})
	assertSchemaRejects(t, tools["get_document"].InputSchema, map[string]any{
		"node_id": 7, "content_version_id": "00000000-0000-5000-8000-000000000007",
	})
	assertSchemaAccepts(t, list.OutputSchema, map[string]any{
		"path_prefix": "/", "sort": "path", "direction": "asc", "page_size": 50,
		"items": []any{map[string]any{
			"node_id": 7, "content_version_id": "00000000-0000-4000-8000-000000000007",
			"path": "/synthetic.txt", "name": "synthetic.txt", "media_type": "text/plain",
			"size": 12, "modified_at": "2026-08-28T00:00:00Z", "active_renditions": []any{},
		}}, "ttlMs": 0, "cacheScope": "private",
	})

	assertSchemaRejects(t, tools["find_conflicts"].InputSchema, map[string]any{"query": "refund", "filters": map[string]any{}})

	search := tools["search_documents"]
	assertSchemaAccepts(t, search.InputSchema, map[string]any{
		"query": "synthetic", "profile": "local", "content_version_ids": []any{"00000000-0000-4000-8000-000000000007"},
	})
	assertSchemaAccepts(t, search.InputSchema, map[string]any{
		"query": "synthetic", "profile": "local", "filters": map[string]any{}, "rerank": true,
	})
	assertSchemaRejects(t, search.InputSchema, map[string]any{
		"query": "synthetic", "profile": "local",
	})
	assertSchemaRejects(t, search.InputSchema, map[string]any{
		"query": "synthetic", "profile": "local", "filters": map[string]any{},
		"content_version_ids": []any{"00000000-0000-4000-8000-000000000007"},
	})
	assertSchemaRejects(t, search.InputSchema, map[string]any{
		"query": strings.Repeat("q", 8193), "profile": "local", "content_version_ids": []any{"00000000-0000-4000-8000-000000000007"},
	})
	assertSchemaRejects(t, search.InputSchema, map[string]any{
		"query": "synthetic", "profile": "local", "content_version_ids": make([]any, 4097),
	})
	assertSchemaRejects(t, search.InputSchema, map[string]any{
		"query": "synthetic", "profile": "local", "filters": map[string]any{"modified_since": "not-a-date"},
	})

	scopedOutput := map[string]any{"profile": "local", "vault_id": testVaultID, "requested_mode": "hybrid", "actual_mode": "hybrid",
		"coverage":        map[string]any{"binding_required": true, "scoped_documents": 5000, "complete_documents": 5000, "state": "complete"},
		"skipped_reasons": []any{}, "results": []any{}, "truncated": false, "ttlMs": 0, "cacheScope": "private"}
	assertSchemaAccepts(t, search.OutputSchema, scopedOutput)
	savedCoverage := scopedOutput["coverage"]
	delete(scopedOutput, "coverage")
	assertSchemaRejects(t, search.OutputSchema, scopedOutput)
	scopedOutput["profile"] = ""
	assertSchemaRejects(t, search.OutputSchema, scopedOutput)
	scopedOutput["actual_mode"] = "lexical"
	assertSchemaAccepts(t, search.OutputSchema, scopedOutput)
	scopedOutput["coverage"] = savedCoverage
	assertSchemaRejects(t, search.OutputSchema, scopedOutput)
	scopedOutput["profile"], scopedOutput["actual_mode"] = "local", "hybrid"
	delete(scopedOutput, "vault_id")
	assertSchemaAccepts(t, search.OutputSchema, scopedOutput)
	scopedOutput["vault_id"] = testVaultID
	coverage := map[string]any{"binding_required": true, "scoped_documents": 4096, "complete_documents": 4096, "state": "complete"}
	scopedOutput["coverage"] = coverage
	scopedOutput["fence"] = map[string]any{"vault_id": testVaultID, "content_version_ids": []any{testVersionID}}
	scopedOutput["observed_scope_count"] = 1
	assertSchemaRejects(t, search.OutputSchema, scopedOutput)
	scopedOutput["fence_fingerprint"] = testFenceFingerprint
	assertSchemaAccepts(t, search.OutputSchema, scopedOutput)
	for _, count := range []string{"scoped_documents", "complete_documents"} {
		coverage[count] = 4097
		assertSchemaRejects(t, search.OutputSchema, scopedOutput)
		coverage[count] = 4096
	}
	delete(scopedOutput, "vault_id")
	assertSchemaRejects(t, search.OutputSchema, scopedOutput)

	read := tools["read_rendition_text"]
	assertSchemaAccepts(t, read.InputSchema, map[string]any{
		"vault_id": "00000000-0000-4000-8000-000000000001", "node_id": 7,
		"content_version_id": "00000000-0000-4000-8000-000000000007",
		"attachment_id":      strings.Repeat("a", 64), "offset": 0, "max_chars": 16000,
	})
	assertSchemaRejects(t, read.InputSchema, map[string]any{
		"vault_id": "00000000-0000-4000-8000-000000000001", "node_id": 7,
		"content_version_id": "00000000-0000-4000-8000-000000000007",
		"attachment_id":      strings.Repeat("a", 64), "max_chars": 16001,
	})
	assertSchemaAccepts(t, read.OutputSchema, map[string]any{
		"vault_id": "00000000-0000-4000-8000-000000000001", "node_id": 7,
		"content_version_id": "00000000-0000-4000-8000-000000000007",
		"attachment_id":      strings.Repeat("a", 64), "build_id": strings.Repeat("b", 64),
		"profile_fingerprint": strings.Repeat("c", 64), "text": "synthetic", "media_type": "text/markdown",
		"checksum": strings.Repeat("d", 64), "requested_offset": 0, "actual_start": 0,
		"actual_end": 9, "next_offset": 9, "eof": true, "response_bytes": 9,
		"ttlMs": 0, "cacheScope": "private",
	})
	assertSchemaRejects(t, read.OutputSchema, map[string]any{
		"vault_id": "00000000-0000-4000-8000-000000000001", "node_id": 7,
		"content_version_id": "00000000-0000-4000-8000-000000000007",
		"attachment_id":      strings.Repeat("a", 64), "build_id": strings.Repeat("b", 64),
		"profile_fingerprint": strings.Repeat("c", 64), "text": strings.Repeat("x", 16001),
		"media_type": "text/markdown", "checksum": strings.Repeat("d", 64),
		"requested_offset": 0, "actual_start": 0, "actual_end": 16001,
		"next_offset": 16001, "eof": false, "response_bytes": 16001,
		"ttlMs": 0, "cacheScope": "private",
	})

	start := tools["start_processing"]
	assertSchemaAccepts(t, start.InputSchema, map[string]any{
		"content_version_id": "00000000-0000-4000-8000-000000000007",
		"plan_fingerprint":   strings.Repeat("e", 64),
	})
	assertSchemaRejects(t, start.InputSchema, map[string]any{
		"content_version_id": "00000000-0000-4000-8000-000000000007",
		"plan_fingerprint":   strings.Repeat("e", 64), "consent": true,
	})

	plan := tools["get_processing_plan"]
	assertSchemaAccepts(t, plan.OutputSchema, authoritativeProcessingPlanFixture())
	missingDisclosure := authoritativeProcessingPlanFixture()
	delete(missingDisclosure, "backup_consequence")
	assertSchemaRejects(t, plan.OutputSchema, missingDisclosure)

	find := tools["find_documents_by_hash"]
	assertSchemaAccepts(t, find.InputSchema, map[string]any{"sha256": strings.Repeat("a", 64), "size": 0})
	for _, args := range []map[string]any{
		{"sha256": "ABC"},
		{"sha256": strings.Repeat("a", 64), "size": -1},
		{"sha256": strings.Repeat("a", 64), "limit": 101},
		{"sha256": strings.Repeat("a", 64), "offset": -1},
	} {
		assertSchemaRejects(t, find.InputSchema, args)
	}

	for name, tool := range tools {
		assertOutputIdentityProperties(t, name, tool.OutputSchema)
	}
}

func TestExpectedDomainErrorsAreBoundedToolResults(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		code      string
		redaction string
		message   string
	}{
		{name: "not found", err: store.ErrNotFound, code: "not_found"},
		{name: "unknown query reference", err: daemonProblem("unknown_query_reference"), code: "unknown_query_reference", message: "Correct the report request, query, profile, or scope."},
		{name: "not directory", err: fmt.Errorf("private scope detail: %w", store.ErrNotDir),
			code: "not_dir", redaction: "private scope detail", message: "The requested node is not a directory."},
		{name: "daemon not directory", err: daemonProblem("not_dir"), code: "not_dir", message: "The requested node is not a directory."},
		{name: "stale version", err: store.ErrProcessingSourceFenceStaleVersion, code: "stale_version"},
		{name: "consent", err: daemonconn.ErrProcessingConsent, code: "consent_required"},
		{name: "cursor", err: store.ErrDocumentCursorExpired, code: "cursor_expired", message: "The cursor expired; restart the listing from the first page."},
		{name: "daemon unavailable", err: fmt.Errorf("private daemon detail: %w", errDaemonUnavailable),
			code: "daemon_unavailable", redaction: "private daemon detail"},
		{name: "search by meaning not ready", err: daemonProblem("embedding_runtime_unavailable"), code: "embedding_runtime_unavailable",
			message: "Search by meaning isn't ready: its model or embedding server is unavailable. Retry later, or use hybrid mode, which returns keyword results and, for the built-in model, says why."},
		{name: "invalid cursor", err: fmt.Errorf("private cursor detail: %w", store.ErrInvalidDocumentCursor),
			code: "invalid_document_cursor", redaction: "private cursor detail"},
		{name: "scope", err: &daemonconn.SourceFenceScopeTooLargeError{ObservedScopeCount: 4097}, code: "scope_too_large"},
		{name: "Bates reservation conflict", err: store.ErrBatesReservationConflict, code: "bates_reservation_conflict"},
		{name: "Bates page mismatch", err: store.ErrBatesPageCountMismatch, code: "bates_page_count_mismatch"},
		{name: "Bates overflow", err: store.ErrBatesOverflow, code: "bates_overflow"},
		{name: "stale revision", err: daemonProblem("stale_revision"), code: "stale_revision"},
		{name: "audit mutation", err: daemonProblem("audit_mutation_unsupported"), code: "audit_mutation_unsupported"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, ok := domainToolError(test.err)
			require.True(t, ok)
			require.NotNil(t, result)
			assert.True(t, result.IsError)
			structured, structuredOK := result.StructuredContent.(toolErrorOutput)
			require.True(t, structuredOK)
			assert.Equal(t, test.code, structured.Code)
			if test.message != "" {
				assert.Equal(t, test.message, structured.Message)
			}
			var wire map[string]any
			text, isText := result.Content[0].(*sdkmcp.TextContent)
			require.True(t, isText)
			require.NoError(t, json.Unmarshal([]byte(text.Text), &wire))
			if test.code == "scope_too_large" {
				assert.EqualValues(t, 4097, wire["observed_scope_count"])
			} else {
				assert.NotContains(t, wire, "observed_scope_count")
			}
			assert.NotContains(t, structured.Message, "/synthetic/private")
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(encoded), maxToolErrorBytes)
			if test.redaction != "" {
				assert.NotContains(t, string(encoded), test.redaction)
			}
		})
	}

	audit, ok := domainToolError(daemonProblem("audit_mutation_unsupported"))
	require.True(t, ok)
	auditOutput, auditOK := audit.StructuredContent.(toolErrorOutput)
	require.True(t, auditOK)
	assert.NotContains(t, auditOutput.Message, "Photo", "audit refusals are shared by every mutating tool")

	secret := errors.New("unexpected /synthetic/private key=secret document text")
	_, ok = domainToolError(secret)
	assert.False(t, ok)
	rpcErr := sanitizedRPCError(secret)
	assert.Equal(t, int64(jsonrpc.CodeInternalError), rpcErr.Code)
	assert.Equal(t, "internal Docbank MCP error", rpcErr.Message)
	assert.NotContains(t, fmt.Sprint(rpcErr.Data), "private")
	assert.NotContains(t, fmt.Sprint(rpcErr.Data), "secret")
}

func authoritativeProcessingPlanFixture() map[string]any {
	plan := api.ProcessingPlan{
		Fingerprint: strings.Repeat("a", 64), VaultUID: "00000000-0000-4000-8000-000000000001",
		Selector: api.ProcessingSelector{NodeID: 7,
			ContentVersionID: "00000000-0000-4000-8000-000000000007", Profile: "local"},
		ProfileFingerprint: strings.Repeat("b", 64),
		Flow: []api.ProcessingFlowHop{{
			Capability: "rendition", ProviderID: "synthetic-provider", TrustBoundary: "local_process",
			DiscloseFilename: true, Filename: "example.pdf",
			InputClasses: []string{"original_file"}, RuntimeDisclosure: api.ProcessingRuntimeDisclosure{
				ImmediateProcessor: "local-worker", UltimateProcessor: "local-runtime",
				Endpoint: "in-process", Deployment: "synthetic", Model: "synthetic-model",
				ModelRevision: "v1", VectorSpace: "synthetic-space",
				MetadataClasses: []string{"filename"}, RetainedArtifactRoles: []string{"sanitized_markdown"},
			},
		}},
		DisclosedClasses: []string{"original_file"}, RetainedClasses: []string{"sanitized_markdown"},
		Estimate:        api.ProcessingEstimate{SourceBytes: 12, ProviderCalls: 1, VectorSpaces: 1},
		ConsentRequired: true, ConsentState: "required",
		BackupConsequence: "retained derivatives are included in backups",
	}
	data, err := json.Marshal(plan)
	if err != nil {
		panic(err)
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		panic(err)
	}
	result["ttlMs"], result["cacheScope"] = 0, "private"
	return result
}

func assertSchemaContract(t *testing.T, raw any) {
	t.Helper()
	schema := schemaMap(t, raw)
	draft, ok := schema["$schema"].(string)
	require.True(t, ok)
	if draft != jsonSchemaDraft {
		t.Errorf("schema draft = %q, want %q", draft, jsonSchemaDraft)
	}
	assert.Equal(t, "object", schema["type"])
	assert.Equal(t, false, schema["additionalProperties"])
}

func assertSchemaAccepts(t *testing.T, raw any, value any) {
	t.Helper()
	resolved := resolvedSchema(t, raw)
	require.NoError(t, resolved.Validate(&value))
}

func assertSchemaRejects(t *testing.T, raw any, value any) {
	t.Helper()
	resolved := resolvedSchema(t, raw)
	require.Error(t, resolved.Validate(&value))
}

func resolvedSchema(t *testing.T, raw any) *jsonschema.Resolved {
	t.Helper()
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(data, &schema))
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	require.NoError(t, err)
	return resolved
}

func schemaMap(t *testing.T, raw any) map[string]any {
	t.Helper()
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	var schema map[string]any
	require.NoError(t, json.Unmarshal(data, &schema))
	return schema
}

func assertOutputIdentityProperties(t *testing.T, name string, raw any) {
	t.Helper()
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	text := string(data)
	wants := map[string][]string{
		"get_vault_info":          {"vault_id"},
		"list_documents":          {"node_id", "content_version_id", "attachment_id"},
		"search_documents":        {"fence_fingerprint", "content_version_ids", "node_id"},
		"get_document":            {"node_id", "content_version_id", "attachment_id"},
		"list_document_versions":  {"node_id", "content_version_id"},
		"find_documents_by_hash":  {"node_id", "content_version_id", "blob_hash"},
		"read_rendition_text":     {"node_id", "content_version_id", "attachment_id", "build_id"},
		"get_processing_plan":     {"content_version_id", "fingerprint"},
		"get_processing_status":   {"job_id"},
		"get_processing_coverage": {"vault_id", "content_version_ids", "profile_fingerprint"},
		"start_processing":        {"job_id", "content_version_id", "profile_fingerprint"},
	}
	for _, identity := range wants[name] {
		assert.Contains(t, text, `"`+identity+`"`, "%s output omits %s", name, identity)
	}
}

func catalogNames(tools []*sdkmcp.Tool) []string {
	names := make([]string, len(tools))
	for index, tool := range tools {
		names[index] = tool.Name
	}
	return names
}

func catalogMap(tools []*sdkmcp.Tool) map[string]*sdkmcp.Tool {
	result := make(map[string]*sdkmcp.Tool, len(tools))
	for _, tool := range tools {
		result[tool.Name] = tool
	}
	return result
}

func requestFor(method string, arguments map[string]any) []byte {
	params := map[string]any{
		"_meta": map[string]any{
			sdkmcp.MetaKeyProtocolVersion:    ProtocolVersion,
			sdkmcp.MetaKeyClientCapabilities: map[string]any{},
		},
	}
	maps.Copy(params, arguments)
	wire := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
	data, err := json.Marshal(wire)
	if err != nil {
		panic(err)
	}
	return data
}

func decodeResult(t *testing.T, response []byte) map[string]any {
	t.Helper()
	var wire struct {
		Result map[string]any `json:"result"`
	}
	require.NoError(t, json.Unmarshal(response, &wire))
	require.NotNil(t, wire.Result, "response did not contain a result: %s", response)
	return wire.Result
}

func objectField(t *testing.T, object map[string]any, key string) map[string]any {
	t.Helper()
	value, ok := object[key].(map[string]any)
	require.True(t, ok, "%s is %T", key, object[key])
	return value
}

func listedToolNames(t *testing.T, result map[string]any) []string {
	t.Helper()
	values, ok := result["tools"].([]any)
	require.True(t, ok)
	names := make([]string, 0, len(values))
	for _, value := range values {
		tool, ok := value.(map[string]any)
		require.True(t, ok)
		name, ok := tool["name"].(string)
		require.True(t, ok)
		names = append(names, name)
	}
	return names
}

func listedToolsByName(t *testing.T, result map[string]any) map[string]map[string]any {
	t.Helper()
	values, ok := result["tools"].([]any)
	require.True(t, ok)
	tools := make(map[string]map[string]any, len(values))
	for _, value := range values {
		tool, ok := value.(map[string]any)
		require.True(t, ok)
		name, ok := tool["name"].(string)
		require.True(t, ok)
		tools[name] = tool
	}
	return tools
}

func assertJSONValueEqual(t *testing.T, want, got any, label string) {
	t.Helper()
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, string(wantJSON), string(gotJSON), label)
}

func callToolWire(t *testing.T, name string, arguments map[string]any) []byte {
	t.Helper()
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return nil, errors.New("synthetic daemon unavailable")
	}, func(*daemonconn.Connection) error { return nil })
	return exchangeRaw(t, newServerWithOptionsAndDaemon(testImplementation(),
		ServerOptions{AllowProcessing: true, AllowPackageWrites: true}, lease),
		requestFor("tools/call", map[string]any{"name": name, "arguments": arguments}))
}

func daemonProblem(code string) error {
	return &daemonBoundaryError{message: errors.New("daemon problem"), facts: daemonconn.ProblemFacts{Code: code}}
}

func TestRenditionReferenceSchemas(t *testing.T) {
	tools := catalogMap(toolCatalog(ServerOptions{}))
	resolve := tools["resolve_rendition"].InputSchema
	hash := strings.Repeat("a", 64)
	version := "22222222-2222-4222-8222-222222222222"
	assertSchemaAccepts(t, resolve, map[string]any{"profile": "pdf", "sha256": hash, "size": 0})
	assertSchemaAccepts(t, resolve, map[string]any{"profile": "pdf", "node_id": 1, "content_version_id": version})
	assertSchemaRejects(t, resolve, map[string]any{"profile": "pdf", "sha256": hash})
	assertSchemaRejects(t, resolve, map[string]any{"profile": "pdf", "sha256": hash, "size": 0, "node_id": 1})
	assertSchemaRejects(t, resolve, map[string]any{"profile": "pdf", "node_id": 1, "content_version_id": version, "after_node_id": 1})
	assertSchemaRejects(t, resolve, map[string]any{"profile": "pdf", "node_id": 1, "content_version_id": version, "limit": 1})
}

func TestImportReadSchemas(t *testing.T) {
	tools := catalogMap(toolCatalog(ServerOptions{}))
	for _, tc := range []struct {
		name    string
		valid   map[string]any
		missing map[string]any
	}{
		{"list_collections", map[string]any{}, map[string]any{"limit": 251}},
		{"list_collection_members", map[string]any{"collection_id": testVersionID}, map[string]any{"collection_id": "bad"}},
		{"list_document_provenance", map[string]any{"node_id": 7}, map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertSchemaAccepts(t, tools[tc.name].InputSchema, tc.valid)
			assertSchemaRejects(t, tools[tc.name].InputSchema, tc.missing)
			assertSchemaRejects(t, tools[tc.name].InputSchema, map[string]any{"limit": -1})
		})
	}
}

func TestEveryRegisteredToolIsNamedInTheGuide(t *testing.T) {
	page, err := os.ReadFile("../../docs/usage/mcp.md")
	require.NoError(t, err)
	for _, tool := range toolCatalog(ServerOptions{
		AllowProcessing: true, AllowPackageWrites: true, AllowPhotoEdits: true,
		AllowExportWrites: true, AllowReportWrites: true, AllowKataWrites: true,
	}) {
		assert.Contains(t, string(page), "`"+tool.Name+"`")
	}
}
