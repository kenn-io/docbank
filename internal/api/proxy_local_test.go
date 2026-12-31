package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProxiedRequestCountsAsRemote(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	target, err := url.Parse(ts.URL)
	require.NoError(t, err)
	proxy := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(target)
		p.SetXForwarded()
	}})
	t.Cleanup(proxy.Close)

	// One path fenced by the middleware, one by the handler's own check.
	for _, test := range []struct{ path, body string }{
		{"/api/v1/ingest", `{"paths":["/x"],"dest":"/inbox"}`},
		{"/api/v1/backup/init", `{"repo":"/x"}`},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxy.URL+test.path, strings.NewReader(test.body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", testAPIKey)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		assert.Equal(t, http.StatusForbidden, res.StatusCode, test.path)
		assert.Contains(t, string(body), `"code":"loopback_only"`, test.path)
	}
}
