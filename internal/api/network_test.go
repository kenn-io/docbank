package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/docbank/internal/config"
)

func TestNetworkHostGuardPrecedesAuthentication(t *testing.T) {
	t.Parallel()
	cfg := config.Default().Server
	cfg.BindAddr = "0.0.0.0"
	cfg.APIKey = "synthetic-key"
	cfg.AllowedHosts = []string{"docbank:8485"}
	handler := hostMiddleware(authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), cfg.APIKey, nil, ""), cfg, "http://docbank-synthetic.localhost:1234/", nil)
	for _, test := range []struct {
		host, key string
		status    int
	}{
		{"docbank:8485", "synthetic-key", 204}, {"docbank:8485", "", 401}, {"docbank:8485", "wrong", 401},
		{"attacker.example:8485", "synthetic-key", 403}, {"0.0.0.0:8485", "synthetic-key", 403},
		{"docbank:8486", "synthetic-key", 403}, {"docbank-synthetic.localhost:1234", "synthetic-key", 204},
		{"docbank-other.localhost:1234", "synthetic-key", 403}, {"127.0.0.1:8485", "synthetic-key", 204},
	} {
		t.Run(test.host+test.key, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/api/v1/info", nil)
			r.Host = test.host
			r.Header.Set("X-Api-Key", test.key)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			assert.Equal(t, test.status, w.Code)
		})
	}
}

func TestNetworkServerPathRoutesRequireDirectPeer(t *testing.T) {
	t.Parallel()
	handler := loopbackMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for _, test := range []struct {
		path         string
		deniedReason string
	}{
		{path: "/api/v1/ingest"},
		{path: "/api/v1/ingest/stream"},
		{path: "/api/v1/ingest/preflight"},
		{path: "/api/v1/packages/preflights"},
		{path: "/api/v1/photos/imports"},
		{path: "/api/v1/photos/checkouts", deniedReason: "daemon's computer"},
		{path: "/api/v1/photos/checkouts/00000000-0000-4000-8000-000000000001/rebind", deniedReason: "daemon's computer"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://docbank:8485"+test.path, nil)
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		r.Header.Set("Forwarded", "for=127.0.0.1")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		assert.Equal(t, http.StatusForbidden, w.Code, test.path)
		if test.deniedReason != "" {
			assert.Contains(t, w.Body.String(), test.deniedReason)
		}
		r.RemoteAddr = "127.0.0.1:1234"
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		assert.Equal(t, http.StatusForbidden, w.Code, test.path)
		r.Header = http.Header{}
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		assert.Equal(t, http.StatusNoContent, w.Code, test.path)
	}
}

func TestNetworkHostedBrowserRequiresDirectPeer(t *testing.T) {
	t.Parallel()
	d := Deps{Cfg: config.Default(), WebURL: "http://docbank-synthetic.localhost:1234/"}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, d.WebURL+"api/v1/providers", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	assert.True(t, hostedBrowserAllowed(r, d, false, false))
	r.Header.Set("X-Forwarded-For", "192.0.2.20")
	assert.False(t, hostedBrowserAllowed(r, d, false, false))
}
