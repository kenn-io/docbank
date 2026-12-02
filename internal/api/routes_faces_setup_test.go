package api_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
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

func TestFaceSetupRoutesRequireReviewedConsent(t *testing.T) {
	t.Parallel()
	var starts atomic.Int32
	var needsRestart atomic.Bool
	var installFails atomic.Bool
	var sizeChanged atomic.Bool
	var restarted atomic.Bool
	var requiredBytes atomic.Int64
	requiredBytes.Store(90000000)
	var faces *processing.FaceSetup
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
		deps.FaceDownloadBytes = func(context.Context) (int64, error) { return requiredBytes.Load(), nil }
		faces = &processing.FaceSetup{Service: service, Startup: func(_ context.Context, restart bool, _ int64) error {
			starts.Add(1)
			restarted.Store(restart)
			if sizeChanged.Load() {
				return processing.ErrPlanChanged
			}
			if installFails.Load() {
				return errors.New("download failed")
			}
			if needsRestart.Load() {
				return &embedlocal.RestartRequiredError{PID: 12345}
			}
			return nil
		}}
		deps.Faces = faces
	})
	response, body := do(t, ts, http.MethodPost, "/api/v1/processing/faces/plans", nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var plan api.LocalTextPlan
	require.NoError(t, json.Unmarshal([]byte(body), &plan))
	require.Equal(t, config.LocalFacesProfile, plan.Profile)
	require.NotNil(t, plan.Enabled)
	require.False(t, *plan.Enabled)
	require.True(t, *plan.RestartAvailable)
	require.EqualValues(t, 90000000, *plan.DownloadBytes)
	for _, request := range []map[string]any{
		{"plan_fingerprint": plan.Fingerprint, "consent": true},
		{"plan_fingerprint": plan.Fingerprint, "consent": true, "download_bytes": 0},
	} {
		response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, request)
		require.Equal(t, http.StatusConflict, response.StatusCode, body)
		require.Contains(t, body, `"code":"processing_plan_changed"`)
		require.Zero(t, starts.Load())
	}
	for _, request := range []api.FaceSetupApplyRequest{
		{PlanFingerprint: plan.Fingerprint},
		{PlanFingerprint: processingTestHash("stale"), Consent: true, DownloadBytes: *plan.DownloadBytes},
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
	_, remoteLive := newTestServer(t, func(deps *api.Deps) {
		deps.WebLoginEnabled = true
		deps.Cfg.Web.PublicOrigin = signInOrigin
		deps.Faces = faces
		deps.FaceDownloadBytes = func(context.Context) (int64, error) { return 90000000, nil }
	})
	status, cookie := loginBrowser(t, remoteLive.Server)
	remoteCall := func(body any, path string) *httptest.ResponseRecorder {
		var data []byte
		if body != nil {
			var err error
			data, err = json.Marshal(body)
			require.NoError(t, err)
		}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, signInOrigin+path, bytes.NewReader(data))
		r.RemoteAddr = "192.0.2.1:1234"
		r.Header.Set("Origin", signInOrigin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(api.WebSessionHeader, status.Session.Token)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		remoteLive.Server.Handler().ServeHTTP(w, r)
		return w
	}
	remotePlanResponse := remoteCall(nil, "/api/v1/processing/faces/plans")
	require.Equal(t, http.StatusOK, remotePlanResponse.Code, remotePlanResponse.Body.String())
	var remoteResult api.LocalTextPlan
	require.NoError(t, json.Unmarshal(remotePlanResponse.Body.Bytes(), &remoteResult))
	require.NotNil(t, remoteResult.RestartAvailable)
	require.False(t, *remoteResult.RestartAvailable)
	needsRestart.Store(true)
	remoteApply := api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, DownloadBytes: *plan.DownloadBytes}
	remoteResultResponse := remoteCall(remoteApply, "/api/v1/processing/faces/setup")
	require.Equal(t, http.StatusConflict, remoteResultResponse.Code, remoteResultResponse.Body.String())
	require.Contains(t, remoteResultResponse.Body.String(), "embedding_restart_required")
	remoteApply.RestartServer = true
	denied := remoteCall(remoteApply, "/api/v1/processing/faces/setup")
	require.Equal(t, http.StatusForbidden, denied.Code, denied.Body.String())
	require.EqualValues(t, 1, starts.Load())
	needsRestart.Store(true)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, DownloadBytes: *plan.DownloadBytes})
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
	require.Contains(t, body, `"code":"embedding_restart_required"`)
	require.NotContains(t, body, "12345")
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/plans", nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &plan))
	require.False(t, *plan.Enabled)
	needsRestart.Store(false)
	sizeChanged.Store(true)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, DownloadBytes: *plan.DownloadBytes})
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
	require.Contains(t, body, `"code":"processing_plan_changed"`)
	sizeChanged.Store(false)
	installFails.Store(true)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, DownloadBytes: *plan.DownloadBytes})
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, body)
	require.Contains(t, body, "download failed")
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/plans", nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &plan))
	require.False(t, *plan.Enabled)
	installFails.Store(false)
	starts.Store(0)
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, RestartServer: true, DownloadBytes: *plan.DownloadBytes})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.EqualValues(t, 1, starts.Load())
	require.True(t, restarted.Load())
	response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/plans", nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &plan))
	require.True(t, *plan.Enabled)
	require.Zero(t, *plan.DownloadBytes)
	requiredBytes.Store(0)
	for _, request := range []map[string]any{
		{"plan_fingerprint": plan.Fingerprint, "consent": true},
		{"plan_fingerprint": plan.Fingerprint, "consent": true, "download_bytes": 0},
	} {
		response, body = do(t, ts, http.MethodPost, "/api/v1/processing/faces/setup", nil, request)
		require.Equal(t, http.StatusOK, response.StatusCode, body)
	}
}
