package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebSessionProcessingSurfaceIsNarrowlyAllowed(t *testing.T) {
	t.Parallel()
	allowed := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/processing/local/status"},
		{http.MethodPost, "/api/v1/processing/faces/plans"},
		{http.MethodPost, "/api/v1/processing/faces/setup"},
		{http.MethodPost, "/api/v1/processing/local/plans"},
		{http.MethodPost, "/api/v1/processing/local/setup"},
		{http.MethodGet, "/api/v1/processing/profiles"},
		{http.MethodPost, "/api/v1/processing/source-fences/resolve"},
		{http.MethodPost, "/api/v1/processing/plans"},
		{http.MethodPost, "/api/v1/processing/jobs"},
		{http.MethodPost, "/api/v1/processing/consent/grants"},
		{http.MethodPost, "/api/v1/processing/consent/revocations"},
		{http.MethodGet, "/api/v1/processing/jobs/" + strings.Repeat("a", 64)},
		{http.MethodGet, "/api/v1/renditions/" + strings.Repeat("b", 64)},
		{http.MethodGet, "/api/v1/coverage?profile=private&vault_uid=v&content_version_id=x"},
		{http.MethodPost, "/api/v1/search"},
		{http.MethodPost, "/api/v1/search/similar"},
	}
	for _, test := range allowed {
		request, err := http.NewRequestWithContext(t.Context(), test.method, "http://localhost"+test.path, nil)
		require.NoError(t, err)
		assert.True(t, webSessionRequestAllowed(request), test.method+" "+test.path)
	}
	for _, test := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/processing/local/status?x=1"},
		{http.MethodGet, "/api/v1/processing/faces/status?x=1"},
		{http.MethodPost, "/api/v1/processing/faces/plans?x=1"},
		{http.MethodPost, "/api/v1/processing/faces/setup?x=1"},
		{http.MethodPost, "/api/v1/processing/faces/status"},
		{http.MethodGet, "/api/v1/processing/faces/setup"},
		{http.MethodPost, "/api/v1/processing/local/plans?x=1"},
		{http.MethodPost, "/api/v1/processing/local/setup?x=1"},
		{http.MethodPost, "/api/v1/processing/local/status"},
		{http.MethodGet, "/api/v1/processing/local/setup"},
		{http.MethodGet, "/api/v1/processing/source-fences/resolve"},
		{http.MethodPost, "/api/v1/processing/source-fences/resolve?tag_id=1"},
		{http.MethodPost, "/api/v1/processing/source-fences/resolve/extra"},
		{http.MethodDelete, "/api/v1/processing/source-fences/resolve"},
		{http.MethodPost, "/api/v1/derivatives/purge-plans"},
		{http.MethodPost, "/api/v1/derivatives/purge-jobs"},
		{http.MethodGet, "/api/v1/search/similar"},
		{http.MethodPost, "/api/v1/search/similar?x=1"},
	} {
		request, err := http.NewRequestWithContext(t.Context(), test.method, "http://localhost"+test.path, nil)
		require.NoError(t, err)
		assert.False(t, webSessionRequestAllowed(request), test.method+" "+test.path)
	}
}
