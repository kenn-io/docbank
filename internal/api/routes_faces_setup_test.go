package api_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/kit/embedlocal"
)

func TestFaceSetupRestartRequiresHost(t *testing.T) {
	t.Parallel()
	ts, live := newTestServer(t, func(d *api.Deps) { d.Faces = &processing.FaceSetup{} })
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/processing/faces/setup", bytes.NewBufferString(`{"plan_fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","consent":true,"restart_server":true}`))
	request.Header.Set("X-Api-Key", testAPIKey)
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = "192.0.2.47:12345"
	response := httptest.NewRecorder()
	live.Server.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "Open Docbank on the computer running it")
}

func TestFaceSetupRoutesRequireReviewedConsent(t *testing.T) {
	t.Parallel()
	var starts atomic.Int32
	var restartRequested atomic.Bool
	var startupErr, downloadErr error
	var reviewed atomic.Int64
	ts, _ := newTestServer(t, func(deps *api.Deps) {
		profile, descriptor, err := config.LocalFaces()
		require.NoError(t, err)
		provider, err := document.NewLocalFaceProvider(descriptor, func(context.Context) (string, error) {
			return "", errors.New("setup must not invoke inference")
		})
		require.NoError(t, err)
		deps.Gate = api.NewOperationGate()
		service, err := processing.NewService(t.Context(), processing.ServiceConfig{
			Catalog: deps.Store, Blobs: deps.Blobs, Gate: deps.Gate, Lifecycle: t.Context(),
			SpoolDirectory: t.TempDir(),
			Profiles: map[string]processing.ProfileConfig{config.LocalFacesProfile: {
				Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{config.LocalFacesProfile: provider},
			}},
		})
		require.NoError(t, err)
		t.Cleanup(service.Stop)
		deps.Processing = service
		deps.FaceDownloadBytes = func(context.Context) (int64, error) { return 90000000, downloadErr }
		deps.Faces = &processing.FaceSetup{Service: service, Startup: func(_ context.Context, restart bool, bytes int64) error {
			starts.Add(1)
			restartRequested.Store(restart)
			reviewed.Store(bytes)
			return startupErr
		}}
	})
	downloadErr = fmt.Errorf("inspect face download: %w", processing.ErrBuiltInModelUnsupported)
	response, body := do(t, ts, http.MethodPost, "/api/v1/processing/faces/plans", nil, nil)
	requireUnsupportedModel(t, response, body)
	downloadErr = nil
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/plans", nil, nil)
	plan := decodeReply[api.LocalTextPlan](t, http.StatusOK, response, body)
	require.Equal(t, config.LocalFacesProfile, plan.Profile)
	require.False(t, *plan.Enabled)
	require.EqualValues(t, 90000000, *plan.DownloadBytes)
	for _, request := range []api.FaceSetupApplyRequest{
		{PlanFingerprint: plan.Fingerprint},
		{PlanFingerprint: processingTestHash("stale"), Consent: true},
	} {
		response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, request)
		if request.Consent {
			require.Equal(t, http.StatusConflict, response.StatusCode, body)
			require.Contains(t, body, `"code":"processing_plan_changed"`)
		} else {
			require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
			require.Contains(t, body, `"code":"consent_required"`)
			require.Zero(t, starts.Load(), "refusing HTTP consent must precede runtime startup")
		}
	}
	startupErr = fmt.Errorf("install: %w", processing.ErrBuiltInModelUnsupported)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true})
	requireUnsupportedModel(t, response, body)
	restartErr := &embedlocal.RestartRequiredError{PID: 1234}
	startupErr = fmt.Errorf("start helper: %w", restartErr)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true})
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
	require.Contains(t, body, `"code":"embedding_restart_required"`)
	require.Contains(t, body, restartErr.Error())
	startupErr = fmt.Errorf("install: %w", &processing.FaceDownloadChangedError{Bytes: 1234})
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, DownloadBytes: 1})
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
	require.Contains(t, body, `"code":"face_download_changed"`)
	require.Contains(t, body, `"download_bytes":1234`)
	require.EqualValues(t, 1, reviewed.Load())
	startupErr = nil
	starts.Store(0)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, RestartServer: true})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.EqualValues(t, 1, starts.Load())
	require.True(t, restartRequested.Load())
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/plans", nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &plan))
	require.True(t, *plan.Enabled)
	require.Zero(t, *plan.DownloadBytes)
	startupErr = fmt.Errorf("install: %w", processing.ErrBuiltInModelUnsupported)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true})
	requireUnsupportedModel(t, response, body)
}
