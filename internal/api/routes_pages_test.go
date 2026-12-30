package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestPageRuntimeReportsHelperReadiness(t *testing.T) {
	t.Parallel()
	for _, ready := range []bool{false, true} {
		ts, _ := newTestServer(t, func(d *api.Deps) {
			d.PageRuntimeProvider = func(context.Context) *pagerender.Runtime {
				if ready {
					return new(pagerender.Runtime)
				}
				return nil
			}
		})
		response, body := do(t, ts, http.MethodGet, "/api/v1/pages/runtime", nil, nil)
		require.Equal(t, http.StatusOK, response.StatusCode, body)
		var got api.PageRuntimeResponse
		require.NoError(t, json.Unmarshal([]byte(body), &got))
		require.Equal(t, ready, got.RuntimeAvailable)
	}
}

func TestPageAPIRequiresExactSelectionAndConfiguredRuntime(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	data := []byte("synthetic unsupported source")
	hash, size, err := s.Blobs.WriteContext(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.pdf", hash, size, "application/pdf")
	require.NoError(t, err)
	binding := processingstore.PageBinding{NodeID: node.ID, Revision: node.Revision, Source: document.PageSource{VersionID: node.CurrentVersionID, SHA256: hash, Size: size}}
	response, body := do(t, ts, http.MethodPost, "/api/v1/pages/inventory", nil, api.PageSelectionRequest{Selection: binding})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	response, body = do(t, ts, http.MethodPost, "/api/v1/pages/jobs", nil, api.PageRenderRequest{OperationID: uuid.NewString(), Selection: binding, Pages: []int{1}, DPI: 144})
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, body)
	binding.Revision++
	response, body = do(t, ts, http.MethodPost, "/api/v1/pages/inventory", nil, api.PageSelectionRequest{Selection: binding})
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
}
