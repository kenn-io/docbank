package transfer_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/transfer"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustOpenDirectory(tb testing.TB, directory string) transfer.PackageReader {
	tb.Helper()
	result, err := transfer.OpenDirectory(tb.Context(), directory)
	require.NoError(tb, err)
	return result
}
