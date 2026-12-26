package main

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/termtext"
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

// displayColumn returns the screen cell where value starts in out.
func displayColumn(t *testing.T, out, value string) int {
	t.Helper()
	for line := range strings.SplitSeq(out, "\n") {
		if before, _, found := strings.Cut(line, value); found {
			return termtext.DisplayWidth(before)
		}
	}
	require.Fail(t, "missing column value", value)
	return 0
}
