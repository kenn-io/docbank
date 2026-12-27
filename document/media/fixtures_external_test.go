package media_test

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustDetect(tb testing.TB, data []byte, declaredMediaType string) media.Metadata {
	tb.Helper()
	result, err := media.DetectBytes(data, declaredMediaType)
	require.NoError(tb, err)
	return result
}

func mustInspect(tb testing.TB, reader io.Reader, policy media.InspectionPolicy) media.CapabilityRecord {
	tb.Helper()
	result, err := media.InspectCapability(tb.Context(), reader, policy)
	require.NoError(tb, err)
	return result
}
