package docling

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustRender(tb testing.TB, provider document.RenditionProvider, upload document.AuthorizedUpload, authorization document.RenditionAuthorization) document.RenditionResult {
	tb.Helper()
	result, err := document.RenderRendition(tb.Context(), provider, upload, authorization)
	require.NoError(tb, err)
	return result
}

func mustWorker(tb testing.TB, profile Profile, secrets SecretResolver, httpClient *http.Client) *WorkerClient {
	tb.Helper()
	result, err := NewWorker(profile, secrets, httpClient)
	require.NoError(tb, err)
	return result
}
