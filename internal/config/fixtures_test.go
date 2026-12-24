package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustLoad(tb testing.TB, root string) Config {
	tb.Helper()
	result, err := Load(root)
	require.NoError(tb, err)
	return result
}
