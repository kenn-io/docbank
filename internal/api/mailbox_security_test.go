package api

import (
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMailboxBrowserBytesRequireVerifiedSocket(t *testing.T) {
	t.Parallel()
	require.False(t, mailboxBrowserRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/api/v1/mailbox/containers/source/chunks/0", nil)))
	require.False(t, mailboxBrowserRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/mailbox/transfers", nil)))
	require.True(t, mailboxBrowserRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/mailbox/containers", nil)))
	require.True(t, mailboxBrowserRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/mailbox/containers/source/preview", nil)))
	require.True(t, mailboxBrowserRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/v1/mailbox/containers/mail%2F2024", nil)))
	require.True(t, mailboxBrowserRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/mailbox/containers/mail%2F2024/seal", nil)))
}
