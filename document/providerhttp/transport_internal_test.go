package providerhttp

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type silentConn struct {
	net.Conn
	silent atomic.Bool
}

func (c *silentConn) Write(p []byte) (int, error) {
	if c.silent.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func TestEgressReplacesSilentHTTP2Connection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		server.EnableHTTP2 = true
		testTransport, ok := server.Client().Transport.(*http.Transport)
		require.True(t, ok)
		policy, err := validatePolicy(EgressPolicy{
			Scheme: "https", Host: "127.0.0.1", Port: 443,
			AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			TLS:          TLSPolicy{RootCAs: testTransport.TLSClientConfig.RootCAs},
		})
		require.NoError(t, err)

		var first silentConn
		var dials atomic.Int32
		dialer := policyDialer{policy: policy}
		dialer.dialIP = func(ctx context.Context, network, addr string) (net.Conn, error) {
			// Keep only the in-memory socket. Docbank performs the TLS handshake.
			conn, err := testTransport.DialTLSContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			tc, ok := conn.(*tls.Conn)
			if !ok {
				_ = conn.Close()
				return nil, errors.New("expected a TLS test connection")
			}
			if dials.Add(1) == 1 {
				first.Conn = tc.NetConn()
				return &first, nil
			}
			return tc.NetConn(), nil
		}
		transport, err := dialer.transport()
		require.NoError(t, err)
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		request := func() {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://127.0.0.1/v1/embeddings", nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, 2, resp.ProtoMajor)
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
		}
		request()
		request()
		require.Equal(t, int32(1), dials.Load())
		first.silent.Store(true)
		time.Sleep(30 * time.Second)
		request()
		assert.Equal(t, int32(2), dials.Load())
	})
}
