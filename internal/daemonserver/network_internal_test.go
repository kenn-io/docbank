package daemonserver

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalDiscoveryReusesLoopbackAndWildcardListeners(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		network, address, localHost string
	}{
		{"tcp4", "127.0.0.1:0", "127.0.0.1"},
		{"tcp4", "0.0.0.0:0", "127.0.0.1"},
		{"tcp6", "[::1]:0", "::1"},
		{"tcp6", "[::]:0", "::1"},
	} {
		t.Run(test.address, func(t *testing.T) {
			t.Parallel()
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), test.network, test.address)
			if err != nil && test.network == "tcp6" {
				t.Skipf("IPv6 unavailable: %v", err)
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			local, address, err := listenLocalDiscovery(t.Context(), listener)
			require.NoError(t, err)
			assert.Nil(t, local)
			host, port, err := net.SplitHostPort(address)
			require.NoError(t, err)
			_, boundPort, err := net.SplitHostPort(listener.Addr().String())
			require.NoError(t, err)
			assert.Equal(t, test.localHost, host)
			assert.Equal(t, boundPort, port)
			connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), test.network, address)
			require.NoError(t, err)
			require.NoError(t, connection.Close())
		})
	}
}
