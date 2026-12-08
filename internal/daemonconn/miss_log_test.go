package daemonconn

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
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
