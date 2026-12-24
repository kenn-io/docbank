package main

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

// mustCLI runs a command that must succeed and returns its output.
func mustCLI(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runCLI(t, args...)
	require.NoError(t, err, out)
	return out
}

// cliJSON runs a command that must succeed and decodes its JSON output.
func cliJSON[T any](t *testing.T, args ...string) T {
	t.Helper()
	return decodeJSON[T](t, mustCLI(t, args...))
}

func decodeJSON[T any](tb testing.TB, data string) T {
	tb.Helper()
	var value T
	require.NoError(tb, json.Unmarshal([]byte(data), &value))
	return value
}
