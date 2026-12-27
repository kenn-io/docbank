package mistral

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustProcess(tb testing.TB, target *Client, prepared *PreparedDocument, authorization FormatAuthorization) Result {
	tb.Helper()
	result, err := target.Process(tb.Context(), prepared, authorization)
	require.NoError(tb, err)
	return result
}

func mustAuthorize(tb testing.TB, target Policy, manifest CapabilityManifest, formatID string) FormatAuthorization {
	tb.Helper()
	result, err := target.Authorize(manifest, formatID)
	require.NoError(tb, err)
	return result
}

func mustDetectFormat(tb testing.TB, reader io.ReaderAt, size int64, declaredMediaType string) CandidateFormat {
	tb.Helper()
	result, err := DetectFormat(reader, size, declaredMediaType)
	require.NoError(tb, err)
	return result
}

func mustClient(tb testing.TB, policy Policy, config ClientConfig) *Client {
	tb.Helper()
	result, err := NewClient(policy, config)
	require.NoError(tb, err)
	return result
}
