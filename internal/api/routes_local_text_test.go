package api_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/processing"
)

func TestLocalTextSetupRouteReviewsConsentAndMapsErrors(t *testing.T) {
	t.Parallel()
	var startupFailure, saveFailure atomic.Bool
	startupFailure.Store(true)
	ts, _ := newTestServer(t, func(deps *api.Deps) {
		renderer, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
		require.NoError(t, err)
		configure := configureProcessingTestServiceWithProviders(t, renderer, newProcessingTestEmbeddingProvider(t), true, document.EmbeddingOptional, "local-text")
		configure(deps)
		setup := &processing.LocalTextSetup{Service: deps.Processing,
			Startup: func(context.Context, bool, string) error {
				if startupFailure.Load() {
					return errors.New("synthetic startup failure")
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
		deps.LocalText = setup
		deps.LocalTextStatus = func(context.Context) (api.LocalTextStatus, error) {
			return api.LocalTextStatus{DownloadBytes: 295000000}, nil
		}
	})
	response, body := do(t, ts, http.MethodPost, "/api/v1/processing/local/plans", nil, api.LocalTextPlanRequest{Server: "local"})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var plan api.LocalTextPlan
	require.NoError(t, json.Unmarshal([]byte(body), &plan))
	require.Equal(t, "this vault and new imports", plan.Scope)
	require.NotEmpty(t, plan.VectorEffect)
	require.Len(t, plan.Flow, 3)
	require.Equal(t, "query_embedding", plan.Flow[2].Capability)
	browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/plans", browser, api.LocalTextPlanRequest{Server: "local"})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	server := api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "synthetic-model", EmbeddingDimensions: 2}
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
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/lanes", nil, api.LocalTextPlanRequest{Server: "local"})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var report struct {
		Lanes []processing.LocalTextLane `json:"lanes"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	require.NotEmpty(t, report.Lanes)
	request := api.LocalTextApplyRequest{Server: plan.Server, PlanFingerprint: plan.Fingerprint}
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	require.Equal(t, http.StatusPreconditionRequired, response.StatusCode, body)
	request.Consent = true
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	require.Equal(t, http.StatusInternalServerError, response.StatusCode, body)
	startupFailure.Store(false)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/local/setup", nil, request)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	response, body = do(t, ts, http.MethodGet, "/api/v1/processing/local/status", nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var status api.LocalTextStatus
	require.NoError(t, json.Unmarshal([]byte(body), &status))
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

func TestLocalTextLanesRouteEmptyProfiles(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, func(deps *api.Deps) {
		service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: deps.Store, Blobs: deps.Blobs, Gate: api.NewOperationGate(), SpoolDirectory: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(service.Stop)
		deps.LocalText = &processing.LocalTextSetup{Service: service, CandidateTarget: func(processing.LocalTextTarget, string) (*processing.Service, []processing.LocalTextRetained, error) {
			t.Error("empty profiles must not build candidates")
			return nil, nil, nil
		}}
	})
	response, body := do(t, ts, http.MethodPost, "/api/v1/processing/local/lanes", nil, api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: "http://example.com/v1", EmbeddingModel: "model", EmbeddingDimensions: 2})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var report struct {
		Lanes  []processing.LocalTextLane `json:"lanes"`
		Reason string                     `json:"reason"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	require.NotNil(t, report.Lanes)
	require.Empty(t, report.Lanes)
	require.Equal(t, processing.ErrProfileNotConfigured.Error(), report.Reason)
}
