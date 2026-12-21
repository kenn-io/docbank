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
		require.NoError(t, json.UnmarshalRead(r.Body, &q))
		end := min(len(items), q.Offset+q.Limit)
		writeDaemonJSON(t, w, api.RenditionResolutionPage{Items: items[q.Offset:end], Total: len(items), Limit: q.Limit, Offset: q.Offset})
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
			if limit == 3 && offset+3 <= len(items) {
				require.Len(t, got.Items, 3)
			}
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
