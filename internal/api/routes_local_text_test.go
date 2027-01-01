package api_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/secretref"
)

func TestLocalTextEnabledRoute(t *testing.T) {
	t.Parallel()
	var disabled atomic.Bool
	ts, _ := newTestServer(t, func(deps *api.Deps) {
		deps.LocalText = &processing.LocalTextSetup{Switch: func(enabled bool) error { disabled.Store(!enabled); return nil }}
	})
	browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	const path = "/api/v1/processing/local/enabled"
	response, body := do(t, ts, http.MethodPost, path, browser, struct{}{})
	require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	require.False(t, disabled.Load())
	response, body = do(t, ts, http.MethodPost, path, browser, api.LocalTextEnabledRequest{Enabled: false})
	result := decodeReply[api.LocalTextEnabledResult](t, http.StatusOK, response, body)
	require.True(t, result.RestartRequired)
	require.True(t, disabled.Load())
}

func requireUnsupportedModel(t *testing.T, response *http.Response, body string) {
	t.Helper()
	problem := decodeReply[api.Error](t, http.StatusServiceUnavailable, response, body)
	require.Equal(t, "embedding_runtime_unavailable", problem.Code)
	require.Equal(t, "Docbank's built-in models don't run on Intel Macs.", problem.Detail)
}

func TestLocalTextSetupRouteReviewsConsentAndMapsErrors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	var startupFailure, restartRequired, saveFailure atomic.Bool
	var unsupported atomic.Bool
	modelErr := fmt.Errorf("local embeddings: %w", processing.ErrBuiltInModelUnsupported)
	startupFailure.Store(true)
	ts, live := newTestServer(t, func(deps *api.Deps) {
		renderer, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
		require.NoError(t, err)
		provider := newProcessingTestEmbeddingProvider(t)
		descriptor := provider.descriptor
		descriptor.InputKinds = []document.EmbeddingInputKind{document.EmbeddingInputRenditionChunk}
		descriptor.Fingerprint = ""
		provider.descriptor, err = document.NewEmbeddingDescriptor(descriptor)
		require.NoError(t, err)
		configure := configureProcessingTestServiceWithProviders(t, renderer, provider, true, document.EmbeddingOptional, "local-text")
		configure(deps)
		setup := &processing.LocalTextSetup{Service: deps.Processing,
			Startup: func(_ context.Context, _ bool, model string) error {
				assert.Equal(t, "synthetic-model", model)
				if unsupported.Load() {
					return modelErr
				}
				if restartRequired.Load() {
					return &embedlocal.RestartRequiredError{PID: 42}
				}
				if startupFailure.Load() {
					return &os.PathError{Op: "write", Path: "private-model-path", Err: syscall.ENOSPC}
				}
				return nil
			},
			Save: func(name, mode string) error {
				assert.Equal(t, "local-text", name)
				assert.Equal(t, "local", mode)
				if saveFailure.Load() {
					return errors.New("synthetic selection path failure")
				}
				return nil
			},
		}
		setup.Candidate = func(mode, _ string) (*processing.Service, error) {
			assert.Equal(t, "local", mode)
			candidate := *deps
			configure(&candidate)
			return candidate.Processing, nil
		}
		setup.CandidateTarget = func(target processing.LocalTextTarget, name string) (*processing.Service, []processing.LocalTextRetained, error) {
			assert.Equal(t, "~/api.key", target.EmbeddingAPIKeyFile)
			service, err := setup.Candidate("local", name)
			return service, nil, err
		}
		deps.TextDownloadBytes = func(_ context.Context, models ...string) (int64, error) {
			assert.Equal(t, []string{"synthetic-model"}, models)
			if unsupported.Load() {
				return 0, modelErr
			}
			return 274000000, nil
		}
		deps.LocalText = setup
		deps.LocalTextStatus = func(context.Context) (api.LocalTextStatus, error) {
			if unsupported.Load() {
				return api.LocalTextStatus{}, modelErr
			}
			return api.LocalTextStatus{DownloadBytes: 295000000}, nil
		}
	})
	t.Run("settings callers", func(t *testing.T) {
		session := issueWebSession(t, ts)
		for _, caller := range []struct {
			name, peer         string
			browser, forwarded bool
			want               int
		}{
			{"remote key", "192.0.2.45:12345", false, false, http.StatusForbidden},
			{"forwarded key", "127.0.0.1:12345", false, true, http.StatusForbidden},
			{"remote browser", "192.0.2.45:12345", true, false, http.StatusForbidden},
			{"local browser", "127.0.0.1:12345", true, false, http.StatusForbidden},
			{"local key", "127.0.0.1:12345", false, false, http.StatusOK},
		} {
			t.Run(caller.name, func(t *testing.T) {
				send := func(method, path string, body any) *httptest.ResponseRecorder {
					t.Helper()
					data, err := json.Marshal(body)
					require.NoError(t, err)
					req := httptest.NewRequestWithContext(t.Context(), method, ts.URL+path, bytes.NewReader(data))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("If-Match", `"1"`)
					if caller.browser {
						req.Header.Set(api.WebSessionHeader, session)
					} else {
						req.Header.Set("X-Api-Key", testAPIKey)
					}
					if caller.forwarded {
						req.Header.Set("X-Forwarded-For", "192.0.2.45")
					}
					req.RemoteAddr = caller.peer
					rec := httptest.NewRecorder()
					live.Server.Handler().ServeHTTP(rec, req)
					return rec
				}
				response := send(http.MethodPut, "/api/v1/backup/schedule", map[string]int{"keep_last": 2})
				assert.Equal(t, caller.want, response.Code, response.Body.String())
				target := map[string]any{"server": "auto", "embedding_server": "https://example.test/v1", "embedding_model": "model", "embedding_dimensions": 2}
				if caller.want == http.StatusOK {
					response = send(http.MethodPost, "/api/v1/processing/local/lanes", target)
					assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
					return
				}
				for _, route := range []string{"plans", "lanes", "setup"} {
					if route == "setup" {
						target["consent"] = true
						target["plan_fingerprint"] = strings.Repeat("a", 64)
					}
					for _, file := range []string{"", filepath.Join(home, "key")} {
						if file != "" {
							target["embedding_api_key_file"] = file
						}
						response = send(http.MethodPost, "/api/v1/processing/local/"+route, target)
						assert.Equal(t, http.StatusForbidden, response.Code, "%s: %s", route, response.Body.String())
						if !caller.browser {
							assert.Contains(t, response.Body.String(), `"code":"loopback_only"`, route)
						}
						delete(target, "embedding_api_key_file")
					}
				}
			})
		}
	})
	response, body := do(t, ts, http.MethodPost, "/api/v1/processing/local/plans", nil, api.LocalTextPlanRequest{Server: "local"})
	plan := decodeReply[api.LocalTextPlan](t, http.StatusOK, response, body)
	require.Equal(t, new(int64(274000000)), plan.DownloadBytes, "the plan sizes the model it will install")
	require.Equal(t, "this vault and new imports", plan.Scope)
	require.NotEmpty(t, plan.VectorEffect)
	require.Len(t, plan.Flow, 3)
	require.Equal(t, "query_embedding", plan.Flow[2].Capability)
	browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/plans", browser, api.LocalTextPlanRequest{Server: "local"})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	server := api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "synthetic-model", EmbeddingDimensions: 2}
	for _, route := range []string{"plans", "setup"} {
		t.Run(route+" browser custom settings", func(t *testing.T) {
			for _, fields := range []map[string]any{
				{"embedding_model": "synthetic-model"},
				{"embedding_dimensions": 2},
				{"embedding_server": "", "embedding_model": "", "embedding_dimensions": 0, "embedding_api_key_file": "~/missing.key"},
			} {
				fields["server"] = "auto"
				if route == "setup" {
					fields["consent"] = true
					fields["plan_fingerprint"] = plan.Fingerprint
				}
				response, body := do(t, ts, http.MethodPost, "/api/v1/processing/local/"+route, browser, fields)
				assert.Equal(t, http.StatusForbidden, response.StatusCode, body)
				assert.Contains(t, body, "web_session_read_only")
				if fields["embedding_api_key_file"] != nil {
					response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/"+route, nil, fields)
					require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
					require.Contains(t, body, "file is missing")
				}
			}
		})
		t.Run(route+" key requirements", func(t *testing.T) {
			request := map[string]any{"server": "auto", "embedding_api_key_file": "~/missing.key"}
			if route == "setup" {
				request["plan_fingerprint"] = plan.Fingerprint
				request["consent"] = true
			}
			response, body := do(t, ts, http.MethodPost, "/api/v1/processing/local/"+route, nil, request)
			assert.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
			for _, field := range []string{"embedding_server", "embedding_model", "embedding_dimensions"} {
				assert.Contains(t, body, field)
			}
			request["embedding_api_key_file"] = ""
			request["embedding_server"] = server.EmbeddingServer
			request["embedding_model"] = server.EmbeddingModel
			request["embedding_dimensions"] = server.EmbeddingDimensions
			response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/"+route, nil, request)
			assert.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
			assert.Contains(t, body, "embedding_api_key_file")
		})
	}
	t.Run("invalid embedding key file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "api.key")
		check := func(file, reason string) {
			t.Helper()
			request := server
			request.EmbeddingAPIKeyFile = file
			response, body := do(t, ts, http.MethodPost, "/api/v1/processing/local/plans", nil, request)
			require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
			require.Contains(t, body, reason)
			require.NotContains(t, body, "synthetic-secret")
		}
		check("relative.key", "absolute server path or start with ~/")
		check(path, "file is missing")
		require.NoError(t, secretref.WriteFile(path, "synthetic-secret"))
		check(path+" ", "leading or trailing whitespace")
		require.NoError(t, secretref.WriteFile(path, "synthetic-secret invalid"))
		check(path, "must contain only the API key")
	})
	for _, tc := range []struct {
		path string
		body any
	}{
		{"/api/v1/processing/local/plans", server},
		{"/api/v1/processing/local/setup", api.LocalTextApplyRequest{Server: server.Server, EmbeddingServer: server.EmbeddingServer, EmbeddingModel: server.EmbeddingModel, EmbeddingDimensions: server.EmbeddingDimensions, PlanFingerprint: plan.Fingerprint, Consent: true}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			response, body := do(t, ts, http.MethodPost, tc.path, browser, tc.body)
			require.Equal(t, http.StatusForbidden, response.StatusCode, body)
		})
	}
	request := api.LocalTextApplyRequest{Server: plan.Server, PlanFingerprint: plan.Fingerprint}
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	require.Equal(t, http.StatusPreconditionRequired, response.StatusCode, body)
	request.Consent = true
	unsupported.Store(true)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/plans", nil, api.LocalTextPlanRequest{Server: "local"})
	requireUnsupportedModel(t, response, body)
	response, body = do(t, ts, http.MethodGet, "/api/v1/processing/local/status", nil, nil)
	requireUnsupportedModel(t, response, body)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	requireUnsupportedModel(t, response, body)
	unsupported.Store(false)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, body)
	require.Contains(t, body, "Docbank couldn't download or start the model ("+syscall.ENOSPC.Error()+").")
	require.NotContains(t, body, "private-model-path")
	startupFailure.Store(false)
	restartRequired.Store(true)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
	require.Contains(t, body, "embedding_restart_required")
	restartRequired.Store(false)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	t.Run("home key file", func(t *testing.T) {
		require.NoError(t, secretref.WriteFile(filepath.Join(home, "api.key"), "synthetic-secret"))
		request := server
		request.EmbeddingAPIKeyFile = "~/api.key"
		response, body := do(t, ts, http.MethodPost, "/api/v1/processing/local/lanes", nil, request)
		require.Equal(t, http.StatusOK, response.StatusCode, body)
		response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/plans", nil, request)
		require.Equal(t, http.StatusOK, response.StatusCode, body)
	})
	response, body = do(t, ts, http.MethodGet, "/api/v1/processing/local/status", nil, nil)
	status := decodeReply[api.LocalTextStatus](t, http.StatusOK, response, body)
	require.Equal(t, int64(295000000), status.DownloadBytes)
	saveFailure.Store(true)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	require.Equal(t, http.StatusInternalServerError, response.StatusCode, body)
	require.Contains(t, body, "processing consent was saved: document processing failed")
	require.NotContains(t, body, "synthetic selection path failure")
	request.PlanFingerprint = testHash("stale")
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
}

// unfinishedDocling accepts an upload and never finishes converting it.
type unfinishedDocling struct{}

func (unfinishedDocling) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		_, err := io.Copy(io.Discard, request.Body)
		if err := errors.Join(err, request.Body.Close()); err != nil {
			return nil, err
		}
	}
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"task_id":"task-1","task_type":"convert","task_status":"started"}`)),
	}, nil
}

func TestLocalTextSetupRouteReportsUnfinishedConversion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
			ID: document.DoclingProviderID, ContractVersion: document.RenditionProviderContractVersion,
			PolicyFingerprint: testHash("policy"), TrustBoundary: document.RenditionTrustOperatorNetwork,
			SupportedFormats: []document.RenditionFormatCapability{{
				MediaFamily: "pdf", MediaType: "application/pdf", InputKind: document.RenditionInputOriginalFile,
			}},
			ReturnsStructured: true,
			ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
		})
		require.NoError(t, err)
		client, err := docling.New(docling.Profile{Origin: "http://127.0.0.1:5001", Descriptor: descriptor},
			nil, &http.Client{Transport: unfinishedDocling{}})
		require.NoError(t, err)
		embedder := newProcessingTestEmbeddingProvider(t)
		embedder.descriptor.InputKinds = []document.EmbeddingInputKind{document.EmbeddingInputRenditionChunk}
		embedder.descriptor.Fingerprint = ""
		embedder.descriptor, err = document.NewEmbeddingDescriptor(embedder.descriptor)
		require.NoError(t, err)
		configure := configureProcessingTestServiceWithProviders(t, client, embedder, true, document.EmbeddingOptional, "pdf")
		ts, catalog := newBubbleTestServer(t, func(deps *api.Deps) {
			configure(deps)
			t.Cleanup(deps.Processing.Stop)
			deps.LocalText = &processing.LocalTextSetup{Service: deps.Processing, Selected: "pdf",
				Candidate: func(string, string) (*processing.Service, error) {
					candidate := *deps
					configure(&candidate)
					return candidate.Processing, nil
				},
				Startup: func(context.Context, bool, string) error { return nil },
				Save: func(string, string) error {
					assert.Fail(t, "the previous search configuration must stay active")
					return nil
				},
			}
		})
		content := mediatest.PDF()
		hash, size, err := catalog.Blobs.WriteContext(t.Context(), bytes.NewReader(content))
		require.NoError(t, err)
		_, err = catalog.CreateFile(t.Context(), catalog.RootID(), "scan.pdf", hash, size, "application/pdf")
		require.NoError(t, err)

		response, body := do(t, ts, http.MethodPost, "/api/v1/processing/local/plans", nil, api.LocalTextPlanRequest{Server: "local"})
		plan := decodeReply[api.LocalTextPlan](t, http.StatusOK, response, body)
		response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil,
			api.LocalTextApplyRequest{Server: plan.Server, PlanFingerprint: plan.Fingerprint, Consent: true})

		require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, body)
		require.Contains(t, body, "processing consent was saved: the rendition provider is not ready: "+
			"a file is still converting; run setup again later")
	})
}
