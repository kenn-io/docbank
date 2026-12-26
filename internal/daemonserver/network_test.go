package daemonserver_test

import (
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonservertest"
)

func TestWildcardDaemonKeepsAuthenticatedLocalDiscovery(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DOCBANK_BIND_ADDR", "0.0.0.0")
	t.Setenv("DOCBANK_API_PORT", "0")
	t.Setenv("DOCBANK_API_KEY", "synthetic-network-key")
	t.Setenv("DOCBANK_API_KEY_FILE", "")
	t.Setenv("DOCBANK_ALLOWED_HOSTS", "docbank")
	daemonservertest.Start(t)
	rec := daemonservertest.WaitFor(t, root)
	host, _, err := net.SplitHostPort(rec.Address)
	require.NoError(t, err)
	ip := net.ParseIP(host)
	require.NotNil(t, ip)
	assert.True(t, ip.IsLoopback(), host)
	client := daemonservertest.Client(t)
	info, err := client.API().VaultInfo(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, info.VaultID)
	for _, test := range []struct {
		host, key string
		status    int
	}{
		{"docbank", "synthetic-network-key", 200}, {"docbank", "", 401}, {"unconfigured.example", "synthetic-network-key", 403},
	} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/api/v1/info", nil)
		require.NoError(t, err)
		request.Host = test.host
		request.Header.Set("Authorization", "Bearer "+test.key)
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		_ = response.Body.Close()
		assert.Equal(t, test.status, response.StatusCode, test.host)
	}
}
