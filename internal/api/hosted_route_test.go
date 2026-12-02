package api_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
)

// A hosted vault is reached with the daemon's own sign-in, like the rest of
// its API.
func TestHostedVaultRouteNeedsTheDaemonKey(t *testing.T) {
	t.Parallel()
	var reached []string
	server, key := newTestAPIServer(t, func(d *api.Deps) {
		d.Hosted = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reached = append(reached, r.Method+" "+r.URL.RequestURI())
			w.WriteHeader(http.StatusNoContent)
		})
	})
	const target = "/hosted/work/22222222-2222-4222-8222-222222222222/api/v1/path?path=/inbox"
	send := func(header map[string]string) int {
		return serveLoopback(t.Context(), server.Server.Handler(), http.MethodGet, target, header, nil).Code
	}
	require.Equal(t, http.StatusUnauthorized, send(nil))
	require.Equal(t, http.StatusUnauthorized, send(map[string]string{"X-Api-Key": "not-the-key"}))
	require.Empty(t, reached)
	require.Equal(t, http.StatusNoContent, send(map[string]string{"X-Api-Key": key}))
	require.Equal(t, []string{"GET " + target}, reached)
}
