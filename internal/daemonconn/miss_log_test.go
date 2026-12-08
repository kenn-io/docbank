package daemonconn

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/misslog"
)

func TestRecordMissBoundsFailedCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New("http://synthetic.invalid", "key")
		c.hc.Transport = failingRoundTripper(func(r *http.Request) (*http.Response, error) {
			require.Equal(t, "/api/v1/miss-log", r.URL.Path)
			require.Equal(t, http.MethodPost, r.Method)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		start := time.Now()
		c.RecordMiss(t.Context(), misslog.Request{Query: "synthetic miss"})
		require.Equal(t, time.Second, time.Since(start))
	})
}

func TestRecordMissOutlivesCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := New("http://synthetic.invalid", "key")
		delivered := false
		c.hc.Transport = failingRoundTripper(func(r *http.Request) (*http.Response, error) {
			// The search finished; its caller gives up while the receipt is in flight.
			cancel()
			synctest.Wait()
			require.NoError(t, r.Context().Err())
			delivered = true
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
		})
		c.RecordMiss(ctx, misslog.Request{Query: "synthetic miss"})
		require.True(t, delivered)
	})
}

// A proven connection has one socket, so a stalled receipt must not occupy it:
// the caller's next request runs at once and the connection outlives the receipt.
func TestRecordMissLeavesProvenSocketFree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const token = "synthetic-receipt-token"
		entered, stalled := make(chan struct{}), make(chan struct{})
		var challenges atomic.Int32
		daemon := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case config.DaemonChallengePath:
				challenges.Add(1)
				_, _ = w.Write(challengeResponse(t, r, token))
			case "/api/v1/miss-log":
				close(entered)
				select {
				case <-stalled:
				case <-r.Context().Done():
				}
				w.WriteHeader(http.StatusNoContent)
			default:
				_, _ = w.Write([]byte(`{"status":"ok"}`))
			}
		}))
		release := sync.OnceFunc(func() { close(stalled) })
		t.Cleanup(release) // Before the daemon closes.
		transport, ok := daemon.Client().Transport.(*http.Transport)
		require.True(t, ok)
		rec := NewRecord(strings.TrimPrefix(daemon.URL, "http://"), "synthetic-api-key", token, "")
		c, err := newProvenClientForDial(t.Context(), rec, transport.DialContext)
		require.NoError(t, err)
		defer func() { require.NoError(t, c.Close()) }()
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.RecordMiss(t.Context(), misslog.Request{Query: "synthetic miss"})
		}()
		<-entered
		start := time.Now()
		_, err = c.API().Health(t.Context())
		require.NoError(t, err)
		require.Zero(t, time.Since(start), "the next request does not wait for the stalled receipt")
		release()
		<-done
		_, err = c.API().Health(t.Context())
		require.NoError(t, err, "the proven socket survives the receipt")
		require.EqualValues(t, 2, challenges.Load(), "the receipt proved its own connection")
	})
}
