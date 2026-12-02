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
		w := &restartWindow{state: "restarting", seen: make(chan struct{})}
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
		replayed := request(http.MethodPost, "/secret/handoff")
		require.Equal(t, http.StatusOK, replayed.Code)
		require.Equal(t, out.Body.String(), replayed.Body.String())
		require.Equal(t, 2, signings)
	})
}

func TestSettingsRestartSharesLaunchUntilHelperExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		done := make(chan struct{})
		started := make(chan struct{})
		release := make(chan struct{})
		r := &settingsRestarter{start: func(context.Context) (string, <-chan struct{}, error) {
			calls++
			if calls == 1 {
				close(started)
				<-release
			}
			return "http://127.0.0.1:1234/capability/", done, nil
		}}
		results := make(chan string, 2)
		for range 2 {
			go func() {
				url, err := r.launch(t.Context())
				if err != nil {
					t.Error(err)
				}
				results <- url
			}()
		}
		<-started
		close(release)
		first, second := <-results, <-results
		require.Equal(t, first, second)
		require.Equal(t, 1, calls)
		close(done)
		_, err := r.launch(t.Context())
		require.NoError(t, err)
		require.Equal(t, 2, calls)
	})
}
