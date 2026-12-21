package mcp

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

func TestResolveRenditionKeepsMatchesAndPagingWhenOversized(t *testing.T) {
	ref := api.EvidenceWindowRequest{VaultUID: testVaultID, NodeID: 7, ContentVersionID: testVersionID, ContentSHA256: strings.Repeat("a", 64), RenditionAttachmentID: testAttachmentID, BuildID: testBuildID, RenditionSHA256: strings.Repeat("d", 64)}
	warnings := make([]string, 256)
	for i := range warnings {
		warnings[i] = strings.Repeat("w", 4096)
	}
	warnings[0] = strings.Repeat(`\`, 2046)
	link := "https://example.test/" + strings.Repeat("a", 8192) + "#node=7"
	items := make([]api.RenditionResolution, 100)
	for i := range items {
		itemRef := ref
		itemRef.NodeID = int64(i + 1)
		items[i] = api.RenditionResolution{NodeID: itemRef.NodeID, ContentVersionID: testVersionID, ContentSHA256: ref.ContentSHA256, Size: 1, State: "ready", Reference: &itemRef, Completeness: "partial", Link: link}
	}
	items[0].Warnings = warnings
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/renditions/resolve", r.URL.Path)
		writeDaemonJSON(t, w, api.RenditionResolutionPage{Items: items, Total: 250, Limit: 100, Offset: 50})
	}))
	defer daemon.Close()
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, "synthetic-key"), nil
	}, func(*daemonconn.Connection) error { return nil })
	result, err := invokeReadTool(t.Context(), lease, "resolve_rendition", map[string]any{"sha256": ref.ContentSHA256, "size": 1, "profile": "local", "limit": 100, "offset": 50})
	require.NoError(t, err)
	require.False(t, result.IsError)
	wire, err := json.Marshal(result)
	require.NoError(t, err)
	require.LessOrEqual(t, len(wire), maxToolResponseBytes-64)
	page := structuredMap(t, result.StructuredContent)
	require.Len(t, page["items"], 100)
	require.EqualValues(t, 250, page["total"])
	require.EqualValues(t, 100, page["limit"])
	require.EqualValues(t, 50, page["offset"])
	first, ok := page["items"].([]any)[0].(map[string]any)
	require.True(t, ok)
	require.Contains(t, first["warnings"], "warnings_truncated")
	require.Contains(t, first, "link")
	last, ok := page["items"].([]any)[99].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, last, "link")
	require.Contains(t, last, "reference")
}
