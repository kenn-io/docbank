package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestSettingsRestartWaitsForAcceptance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		w := &restartWindow{state: "restarting", seen: make(chan struct{}), accepted: make(chan struct{})}
		w.restart = func(context.Context) error { close(started); return nil }
		var output bytes.Buffer
		result := make(chan error, 1)
		go func() { result <- w.waitForAcceptance(ctx, &output, "http://127.0.0.1/secret/") }()
		synctest.Wait()
		require.Equal(t, "ready http://127.0.0.1/secret/\n", output.String())
		select {
		case <-started:
			t.Fatal("restart began before acceptance")
		default:
		}
		out := httptest.NewRecorder()
		w.serve("/secret/", "example.com").ServeHTTP(out, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/secret/accept", nil))
		require.Equal(t, http.StatusNoContent, out.Code)
		cancel()
		synctest.Wait()
		require.NoError(t, <-result)
		select {
		case <-started:
		default:
			t.Fatal("accepted restart did not begin")
		}
	})
	t.Run("cancel before acceptance", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			w := &restartWindow{accepted: make(chan struct{})}
			started := false
			w.restart = func(context.Context) error { started = true; return nil }
			result := make(chan error, 1)
			go func() { result <- w.waitForAcceptance(ctx, &bytes.Buffer{}, "http://127.0.0.1/secret/") }()
			synctest.Wait()
			cancel()
			synctest.Wait()
			require.ErrorIs(t, <-result, context.Canceled)
			require.False(t, started)
		})
	})
}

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
		h := w.serve("/secret/", "example.com")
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
		wrongHost := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/secret/handoff", nil)
		denied := httptest.NewRecorder()
		h.ServeHTTP(denied, wrongHost)
		require.Equal(t, http.StatusNotFound, denied.Code)
		require.Zero(t, signings)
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
