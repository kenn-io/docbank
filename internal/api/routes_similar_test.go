package api_test

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/sqlite"
)

type similarCountingProvider struct {
	processingTestEmbeddingProvider

	calls atomic.Int64
}

func (p *similarCountingProvider) Embed(ctx context.Context, inputs []document.EmbeddingInput, auth document.EmbeddingAuthorization) (document.EmbeddingResult, error) {
	p.calls.Add(1)
	return p.processingTestEmbeddingProvider.Embed(ctx, inputs, auth)
}

func TestSimilarDocumentsRouteGroupsCopiesAndNeverEmbeds(t *testing.T) {
	t.Parallel()
	provider := &similarCountingProvider{processingTestEmbeddingProvider: newProcessingTestEmbeddingProvider(t)}
	ts, catalog := newTestServer(t, configureProcessingTestServiceWithEmbeddingProvider(t, provider, true))
	c := daemonconn.New(ts.URL, testAPIKey)
	var nodes []store.Node
	for _, item := range []struct{ name, text string }{{"source", "shared synthetic text"}, {"copy", "shared synthetic text"}, {"copy-two", "shared synthetic text"}, {"distinct", "different synthetic text"}} {
		node := createFileWithContent(t, ts, catalog, "/"+item.name+".txt", item.text)
		nodes = append(nodes, node)
		selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "private"}
		plan, err := c.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
		require.NoError(t, err)
		_, err = c.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
		require.NoError(t, err)
	}
	request := api.DocumentSimilarRequest{Selector: api.ProcessingSelector{NodeID: nodes[0].ID, ContentVersionID: nodes[0].CurrentVersionID, Profile: "private"}, BindingID: "semantic", Limit: 20, Fence: api.DocumentSourceFence{VaultUID: catalog.VaultID()}}
	for _, node := range nodes {
		request.Fence.ContentVersionIDs = append(request.Fence.ContentVersionIDs, node.CurrentVersionID)
	}
	provider.calls.Store(0)
	report, err := c.SimilarDocuments(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "ready", report.State)
	require.Len(t, report.Results, 2)
	assert.Equal(t, nodes[1].ID, report.Results[0].NodeID)
	assert.Equal(t, 1, report.Results[0].DuplicateCount)
	assert.NotEqual(t, report.Results[0].BlobHash, report.Results[1].BlobHash)
	for _, hit := range report.Results {
		assert.NotEqual(t, nodes[0].ID, hit.NodeID)
	}
	assert.Zero(t, provider.calls.Load(), "provider_calls=0")
	t.Log("source node excluded; identical copy remains; provider_calls=0")
	request.Limit = 1
	limited, err := c.SimilarDocuments(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, limited.Results, 1)
	assert.True(t, limited.Truncated)
	assert.Equal(t, 1, limited.Results[0].DuplicateCount, "duplicate_count=1 before limit")
	request.Fence.ContentVersionIDs = []string{nodes[0].CurrentVersionID, nodes[2].CurrentVersionID}
	fenced, err := c.SimilarDocuments(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, fenced.Results, 1)
	assert.Equal(t, nodes[2].ID, fenced.Results[0].NodeID)
	assert.Zero(t, fenced.Results[0].DuplicateCount)
	request.Fence.ContentVersionIDs = []string{nodes[0].CurrentVersionID}
	empty, err := c.SimilarDocuments(t.Context(), request)
	require.NoError(t, err)
	assert.Empty(t, empty.Results)
	assert.Equal(t, "ready", empty.State)

	db, err := catalog.SQLiteDriver().Open(catalog.DBPath, sqlite.OpenOptions{Access: sqlite.ReadWriteExisting, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	newID := strings.Repeat("a", 64)
	_, err = db.ExecContext(t.Context(), `INSERT INTO vector_index_generations
		(generation_id, vector_space_id, source_manifest_checksum, index_manifest_checksum, generation_bytes, byte_size, row_count, built_at)
		SELECT ?, g.vector_space_id, ?, g.index_manifest_checksum, g.generation_bytes, g.byte_size, g.row_count, g.built_at
		FROM vector_index_generations g JOIN vector_index_heads h ON h.generation_id = g.generation_id`, newID, strings.Repeat("f", 64))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE vector_index_heads SET generation_id=?`, newID)
	require.NoError(t, err)
	for _, test := range []struct {
		path   string
		body   any
		status int
		code   string
	}{
		{"/api/v1/search/similar", request, http.StatusConflict, "stale_index"},
		{"/api/v1/search", api.DocumentSearchRequest{Query: "synthetic", Mode: "semantic", Profile: "private", BindingID: "semantic", Limit: 20, Fence: request.Fence}, http.StatusConflict, "stale_index"},
		{"/api/v1/search", api.DocumentSearchRequest{Query: "synthetic", Mode: "hybrid", Profile: "private", BindingID: "semantic", Limit: 20, Fence: request.Fence}, http.StatusConflict, "stale_index"},
	} {
		name := test.path + "/stale_index"
		if request, ok := test.body.(api.DocumentSearchRequest); ok {
			name += "/" + request.Mode
		}
		t.Run(name, func(t *testing.T) {
			response, body := do(t, ts, http.MethodPost, test.path, nil, test.body)
			assert.Equal(t, test.status, response.StatusCode, body)
			assert.Contains(t, body, `"code":"`+test.code+`"`)
		})
	}
}

func TestSimilarMissingCoverageRequiresSourceFenceAndCurrentIdentity(t *testing.T) {
	t.Parallel()
	ts, catalog := newTestServer(t, configureProcessingTestServiceWithEmbedding(t))
	node := createFileWithContent(t, ts, catalog, "/unembedded.txt", "synthetic missing head")
	c := daemonconn.New(ts.URL, testAPIKey)
	request := api.DocumentSimilarRequest{Selector: api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "private"}, Fence: api.DocumentSourceFence{VaultUID: catalog.VaultID(), ContentVersionIDs: []string{node.CurrentVersionID}}}
	report, err := c.SimilarDocuments(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, "unavailable", report.State)
	require.NotNil(t, report.MissingCoverage)
	assert.Equal(t, "embedding", report.MissingCoverage.Kind)
	for len(request.Fence.ContentVersionIDs) < 4096 {
		request.Fence.ContentVersionIDs = append(request.Fence.ContentVersionIDs, uuid.New().String())
	}
	_, err = c.SimilarDocuments(t.Context(), request)
	require.NoError(t, err, "4096 fence boundary")
	request.Limit = 101
	response, body := do(t, ts, http.MethodPost, "/api/v1/search/similar", nil, request)
	assert.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	t.Log("4096 source versions accepted; limit=101 rejected")
	request.Limit = 20
	request.Fence.ContentVersionIDs = request.Fence.ContentVersionIDs[1:]
	response, body = do(t, ts, http.MethodPost, "/api/v1/search/similar", nil, request)
	assert.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	assert.Contains(t, body, `"code":"validation"`)
	request.Fence.ContentVersionIDs = []string{node.CurrentVersionID}
	request.Selector.NodeID++
	response, body = do(t, ts, http.MethodPost, "/api/v1/search/similar", nil, request)
	assert.Equal(t, http.StatusNotFound, response.StatusCode, body)
	request.Selector.NodeID = node.ID
	hash, size, err := catalog.Blobs.WriteContext(t.Context(), strings.NewReader("changed synthetic source"))
	require.NoError(t, err)
	updated, _, err := catalog.ReplaceContent(t.Context(), node.ID, store.UnconditionalRev, hash, size, node.MimeType)
	require.NoError(t, err)
	response, body = do(t, ts, http.MethodPost, "/api/v1/search/similar", nil, request)
	assert.Equal(t, http.StatusNotFound, response.StatusCode, body, "historical source stays an error")
	request.Selector.ContentVersionID = updated.CurrentVersionID
	request.Fence.ContentVersionIDs = []string{updated.CurrentVersionID}
	_, _, err = catalog.Trash(t.Context(), node.ID, store.UnconditionalRev)
	require.NoError(t, err)
	response, body = do(t, ts, http.MethodPost, "/api/v1/search/similar", nil, request)
	assert.Equal(t, http.StatusNotFound, response.StatusCode, body, "trashed source stays an error")
}

func TestSimilarDocumentsUnbuiltIndexReturnsSetupError(t *testing.T) {
	t.Parallel()
	ts, catalog := newTestServer(t, configureProcessingTestServiceWithEmbedding(t))
	node := createFileWithContent(t, ts, catalog, "/source.txt", "Synthetic source text.")
	c := daemonconn.New(ts.URL, testAPIKey)
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "private"}
	plan, err := c.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = c.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
	require.NoError(t, err)

	// Keep the source embedding while removing the active search index.
	db, err := catalog.SQLiteDriver().Open(catalog.DBPath, sqlite.OpenOptions{Access: sqlite.ReadWriteExisting, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `DELETE FROM vector_index_heads`)
	require.NoError(t, err)

	request := api.DocumentSimilarRequest{Selector: selector, BindingID: "semantic", Fence: api.DocumentSourceFence{VaultUID: catalog.VaultID(), ContentVersionIDs: []string{node.CurrentVersionID}}}
	response, body := do(t, ts, http.MethodPost, "/api/v1/search/similar", nil, request)
	assert.Equal(t, http.StatusConflict, response.StatusCode, body)
	assert.Contains(t, body, `"code":"index_unavailable"`)
	assert.Contains(t, body, `"detail":"The search index needs building."`)
	request.BindingID = "missing"
	response, body = do(t, ts, http.MethodPost, "/api/v1/search/similar", nil, request)
	assert.Equal(t, http.StatusNotFound, response.StatusCode, body)
	assert.Contains(t, body, `"code":"not_found"`)
}
