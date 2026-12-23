package main

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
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

// daemonClient returns a client for the test vault's daemon, starting one if needed.
func daemonClient(t *testing.T) *daemonconn.Connection {
	t.Helper()
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	return connection
}

func resolveNode(t *testing.T, connection *daemonconn.Connection, path string) api.Node {
	t.Helper()
	node, err := connection.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{
		Query: &apiclient.ResolvePathQuery{Path: path},
	})
	require.NoError(t, err)
	return *node
}
