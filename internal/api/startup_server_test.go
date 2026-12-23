package api_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/redactiontest"
	"go.kenn.io/docbank/internal/store"
)

func TestStartupServerRedactsUpgradeErrorsFromUnauthenticatedCallers(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Server.APIKey = "startup-test-key"
	supervisor := jobs.New(t.Context(), nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		require.NoError(t, supervisor.Shutdown(ctx))
	})

	const rawErr = "upgrading v0.9.0 database: /vault/private/docbank.db failed validation"
	srv := api.NewStartupServer(api.StartupDeps{
		Cfg:           cfg,
		ShutdownToken: "startup-shutdown-token",
		Jobs:          supervisor,
		Status: func() (bool, string, string) {
			return true, "vault_upgrade_failed", rawErr
		},
	})
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Auth-exempt routes must NOT leak raw upgrade errors to unauthenticated callers.
	for _, path := range []string{"/", "/docs", "/photos"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, nil)
		require.NoError(t, err)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, path)
		assert.Contains(t, string(body), "vault_upgrade_failed", path)
		assert.NotContains(t, string(body), "/vault/private/docbank.db", path)
		assert.NotContains(t, string(body), "failed validation", path)
	}

	// Unauthenticated /api/v1/jobs stays fail-closed.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/jobs", nil)
	require.NoError(t, err)
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// API-key authenticated callers see the full detail on 503.
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/info", nil)
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", cfg.Server.APIKey)
	resp, err = ts.Client().Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Contains(t, string(body), rawErr)
}

func TestStartupServerShowsUpgradePageAtWebAddresses(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Server.APIKey = "startup-test-key"
	cfg.Web.BasePath = "/docbank"
	srv := api.NewStartupServer(api.StartupDeps{Cfg: cfg})
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	get := func(path string) (*http.Response, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("X-Api-Key", cfg.Server.APIKey)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, path)
		return resp, string(body)
	}

	for _, path := range []string{
		"/", "/searches", "/productions", "/imports", "/trash", "/settings",
		"/photos", "/photos/hidden", "/photos/map", "/photos/map/0b6f2a4e-3c1d-4e8a-9f52-7a1d8c4b6e90", "/photos/people",
		"/photos/albums", "/photos/albums/0b6f2a4e-3c1d-4e8a-9f52-7a1d8c4b6e90", "/vaults/work/0b6f2a4e-3c1d-4e8a-9f52-7a1d8c4b6e90",
		"/docbank/", "/docbank/photos/albums/0b6f2a4e-3c1d-4e8a-9f52-7a1d8c4b6e90",
	} {
		resp, body := get(path)
		assert.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"), path)
		assert.Contains(t, body, `<script src="/docbank/assets/upgrade-reload.js">`, path)
		assert.Contains(t, resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'", path)
		assert.Contains(t, body, "Upgrading your vault", path)
	}

	// The full server serves the script too, for a page loaded just before the swap.
	full, _ := newTestServer(t, func(d *api.Deps) { d.Cfg.Web.Enabled = true })
	for _, base := range []string{ts.URL, full.URL} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/assets/upgrade-reload.js", nil)
		require.NoError(t, err)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode, base)
		assert.Contains(t, string(body), "location.reload()", base)
	}

	for _, path := range []string{"/api/v1/info", "/docbank/api/v1/info", "/docs"} {
		resp, body := get(path)
		assert.Equal(t, "application/problem+json", resp.Header.Get("Content-Type"), path)
		assert.Contains(t, body, api.ProblemVaultUpgrading, path)
	}
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestPublishNumberedPDFUsesPageRuntimeProvider(t *testing.T) {
	if !pagerender.SupportedPlatform() {
		t.Skip("page runtime requires Linux amd64")
	}
	rt := redactiontest.PageRuntime(t)
	ts, s := newTestServer(t, func(d *api.Deps) {
		service, err := processing.NewService(t.Context(), processing.ServiceConfig{
			Catalog: d.Store, Blobs: d.Blobs, Gate: api.NewOperationGate(),
			SpoolDirectory: filepath.Join(d.VaultRoot, "blobs", "tmp"),
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, service.Shutdown(context.WithoutCancel(t.Context()))) })
		d.Processing = service
		// Intentionally leave d.PageRuntime nil and supply only PageRuntimeProvider
		// to match daemon startup's background probe wiring.
		d.PageRuntime = nil
		d.PageRuntimeProvider = func(context.Context) *pagerender.Runtime { return rt }
	})

	data := redactiontest.PDF(t, []string{"SECRET KEEP SECRET"}, "")
	hash, size, err := s.Blobs.WriteContext(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "native.pdf", hash, size, "application/pdf")
	require.NoError(t, err)
	selection := store.PageBinding{
		NodeID: node.ID, Revision: node.Revision,
		Source: document.PageSource{VersionID: node.CurrentVersionID, SHA256: hash, Size: size},
	}
	response, body := do(t, ts, http.MethodPost, "/api/v1/redaction/prepare", nil, processing.RedactionPreparationRequest{Selection: selection})
	preparation := decodeReply[processing.RedactionPreparation](t, http.StatusOK, response, body)
	rawPreparation := jsontext.Value(body)
	masks := []processing.RedactionMask{{
		ID:       uuid.New(),
		Selector: redaction.Selector{Kind: "text", MapSHA256: preparation.Map.SHA256, Span: &redaction.Span{End: 6}},
	}}

	response, body = do(t, ts, http.MethodPost, "/api/v1/redaction/resolve", nil, map[string]any{
		"preparation": rawPreparation, "masks": masks,
	})
	review := decodeReply[processing.RedactionReview](t, http.StatusOK, response, body)

	ns, err := s.EnsureBatesNamespace(t.Context(), "PT", "", 4)
	require.NoError(t, err)

	response, body = do(t, ts, http.MethodPost, "/api/v1/redaction/reservations", nil, map[string]any{
		"preparation": rawPreparation, "masks": masks, "review_sha256": review.SHA256,
		"namespace_id": ns.NamespaceID, "start_at": 1, "retain_original": true,
	})
	reservation := decodeReply[processing.NumberedReservation](t, http.StatusOK, response, body)

	response, body = do(t, ts, http.MethodPost, "/api/v1/redaction/publications", nil, map[string]any{
		"preparation": rawPreparation, "masks": masks, "review_sha256": review.SHA256, "allocation_id": reservation.AllocationID,
	})
	published := decodeReply[api.BatesExport](t, http.StatusOK, response, body)
	assert.Equal(t, reservation.AllocationID.String(), published.ArtifactID)
}
