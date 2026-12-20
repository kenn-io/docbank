package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEmailPDFRuntimeBrowserAllowlist(t *testing.T) {
	t.Parallel()
	path := "/api/v1/email-pdf/runtime"
	require.True(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)))
	require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil)))
	require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodGet, path+"?extra=1", nil)))
}
