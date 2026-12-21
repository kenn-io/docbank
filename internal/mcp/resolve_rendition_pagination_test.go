package mcp

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

func TestResolveRenditionPaginationPreservesItems(t *testing.T) {
	ref := api.EvidenceWindowRequest{VaultUID: testVaultID, ContentVersionID: testVersionID, ContentSHA256: strings.Repeat("a", 64), RenditionAttachmentID: testAttachmentID, BuildID: testBuildID, RenditionSHA256: strings.Repeat("d", 64)}
	items := make([]api.RenditionResolution, 100)
	for i := range items {
		r := ref
		r.NodeID = int64(i + 1)
		items[i] = api.RenditionResolution{NodeID: r.NodeID, ContentVersionID: r.ContentVersionID, ContentSHA256: r.ContentSHA256, Size: 1, State: "ready", Reference: &r, Completeness: "partial", Warnings: []string{strings.Repeat(`\`, 2046)}, Link: "https://example.test/" + strings.Repeat("x", 16363)}
	}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q api.ResolveRenditionsRequest
		assert.NoError(t, json.UnmarshalRead(r.Body, &q))
		end := min(len(items), q.Offset+q.Limit)
		// The daemon cuts a page at 2 MiB of encoded items, keeping at least one.
		for size, i := 0, q.Offset; i < end; i++ {
			encoded, err := json.Marshal(items[i])
			assert.NoError(t, err)
			if size += len(encoded) + 1; i > q.Offset && size > 2<<20 {
				end = i
			}
		}
		page := api.RenditionResolutionPage{Items: items[q.Offset:end], Total: len(items), Limit: q.Limit, Offset: q.Offset}
		if end < len(items) {
			page.NextOffset = &end
		}
		writeDaemonJSON(t, w, page)
	}))
	defer daemon.Close()
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, "synthetic-key"), nil
	}, func(*daemonconn.Connection) error { return nil })
	for _, limit := range []int{3, 100} {
		offset := 0
		for offset < len(items) {
			result, err := invokeReadTool(t.Context(), lease, "resolve_rendition", map[string]any{"sha256": ref.ContentSHA256, "size": 1, "profile": "local", "limit": limit, "offset": offset})
			require.NoError(t, err)
			require.False(t, result.IsError)
			wire, err := json.Marshal(result)
			require.NoError(t, err)
			require.LessOrEqual(t, len(wire), maxToolResponseBytes-64)
			page := structuredMap(t, result.StructuredContent)
			encoded, err := json.Marshal(page)
			require.NoError(t, err)
			var got struct {
				Items      []api.RenditionResolution `json:"items"`
				Total      int                       `json:"total"`
				Offset     int                       `json:"offset"`
				NextOffset *int                      `json:"next_offset"`
			}
			require.NoError(t, json.Unmarshal(encoded, &got))
			require.Equal(t, len(items), got.Total)
			require.Equal(t, offset, got.Offset)
			require.NotEmpty(t, got.Items)
			require.Equal(t, items[offset:offset+len(got.Items)], got.Items)
			if limit == 100 && offset == 0 {
				require.Less(t, len(got.Items), 100)
			}
			require.LessOrEqual(t, len(got.Items), limit)
			offset += len(got.Items)
			if offset < len(items) {
				require.NotNil(t, got.NextOffset)
				require.Equal(t, offset, *got.NextOffset)
			} else {
				require.Nil(t, got.NextOffset)
			}
		}
	}
}

// An accepted warning set of 256 four-kilobyte entries can exceed the MCP
// envelope by itself. The item keeps its reference and says its warnings were
// cut, so the caller can still read the document.
func TestResolveRenditionKeepsReferenceWhenWarningsExceedEnvelope(t *testing.T) {
	ref := api.EvidenceWindowRequest{VaultUID: testVaultID, NodeID: 1, ContentVersionID: testVersionID, ContentSHA256: strings.Repeat("a", 64), RenditionAttachmentID: testAttachmentID, BuildID: testBuildID, RenditionSHA256: strings.Repeat("d", 64)}
	warnings := make([]string, 256)
	for i := range warnings {
		warnings[i] = strings.Repeat(`\`, 2046)
	}
	item := api.RenditionResolution{NodeID: 1, ContentVersionID: ref.ContentVersionID, ContentSHA256: ref.ContentSHA256, Size: 1, State: "ready", Reference: &ref, Completeness: "partial", Warnings: warnings}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeDaemonJSON(t, w, api.RenditionResolutionPage{Items: []api.RenditionResolution{item}, Total: 1, Limit: 20})
	}))
	defer daemon.Close()
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, "synthetic-key"), nil
	}, func(*daemonconn.Connection) error { return nil })
	result, err := invokeReadTool(t.Context(), lease, "resolve_rendition", map[string]any{"node_id": 1, "content_version_id": ref.ContentVersionID, "profile": "local"})
	require.NoError(t, err)
	require.False(t, result.IsError)
	wire, err := json.Marshal(result)
	require.NoError(t, err)
	require.LessOrEqual(t, len(wire), maxToolResponseBytes-64)
	encoded, err := json.Marshal(structuredMap(t, result.StructuredContent))
	require.NoError(t, err)
	var got api.RenditionResolutionPage
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.Len(t, got.Items, 1)
	require.Equal(t, ref, *got.Items[0].Reference)
	require.Equal(t, "partial", got.Items[0].Completeness)
	require.NotEmpty(t, got.Items[0].Warnings)
	require.Equal(t, "warnings_truncated", got.Items[0].Warnings[len(got.Items[0].Warnings)-1])
	require.Nil(t, got.NextOffset)
}

// A daemon page that stops before the total without a continuation, or a
// conflict from a selection that kept changing, never reaches the caller as a
// continuation that points back at the same offset.
func TestResolveRenditionNeverReturnsNonAdvancingContinuation(t *testing.T) {
	conflict := false
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q api.ResolveRenditionsRequest
		assert.NoError(t, json.UnmarshalRead(r.Body, &q))
		if conflict {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			assert.NoError(t, json.MarshalWrite(w, map[string]any{"title": "Conflict", "status": http.StatusConflict, "detail": "matching documents changed while the page was read; retry the request", "code": "resolution_changed"}))
			return
		}
		writeDaemonJSON(t, w, api.RenditionResolutionPage{Items: []api.RenditionResolution{}, Total: 3, Limit: q.Limit, Offset: q.Offset})
	}))
	defer daemon.Close()
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, "synthetic-key"), nil
	}, func(*daemonconn.Connection) error { return nil })
	args := map[string]any{"sha256": strings.Repeat("a", 64), "size": 1, "profile": "local", "limit": 1, "offset": 1}
	for _, name := range []string{"dead end", "conflict"} {
		conflict = name == "conflict"
		result, err := invokeReadTool(t.Context(), lease, "resolve_rendition", args)
		if err == nil {
			require.True(t, result.IsError, name)
			require.NotContains(t, structuredMap(t, result.StructuredContent), "next_offset", name)
		}
	}
}
