package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestSettingsRestartWindowRetryAndHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		w := &restartWindow{state: "restarting", seen: make(chan struct{}), done: make(chan struct{})}
		w.restart = func(context.Context) error {
			attempts++
			if attempts == 1 {
				return errors.New("restart failed")
			}
			return nil
		}
		signings := 0
		w.signin = func(context.Context) (string, error) {
			signings++
			if signings == 1 {
				return "", errors.New("sign-in failed")
			}
			return "http://127.0.0.1:1234/#web_session=synthetic", nil
		}
		h := w.serve("/secret/")
		request := func(method, path string) *httptest.ResponseRecorder {
			out := httptest.NewRecorder()
			h.ServeHTTP(out, httptest.NewRequestWithContext(t.Context(), method, path, nil))
			return out
		}
		require.Equal(t, http.StatusNotFound, request(http.MethodGet, "/other/state").Code)
		w.attempt(true)
		synctest.Wait()
		require.Contains(t, request(http.MethodGet, "/secret/state").Body.String(), `"state":"restart_failed"`)
		require.Equal(t, http.StatusNoContent, request(http.MethodPost, "/secret/retry").Code)
		synctest.Wait()
		require.Contains(t, request(http.MethodGet, "/secret/state").Body.String(), `"state":"ready"`)
		require.Equal(t, http.StatusBadGateway, request(http.MethodPost, "/secret/handoff").Code)
		require.Contains(t, request(http.MethodGet, "/secret/state").Body.String(), `"state":"signin_failed"`)
		require.Equal(t, http.StatusNoContent, request(http.MethodPost, "/secret/retry").Code)
		synctest.Wait()
		require.Equal(t, 2, attempts)
		out := request(http.MethodPost, "/secret/handoff")
		require.Equal(t, http.StatusOK, out.Code)
		require.Contains(t, out.Body.String(), "web_session=synthetic")
		require.Equal(t, http.StatusConflict, request(http.MethodPost, "/secret/handoff").Code)
	})
}
