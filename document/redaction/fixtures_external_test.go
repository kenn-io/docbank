package redaction_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/redaction"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustResolve(tb testing.TB, m redaction.TextMap, mode string, decisions []redaction.Decision, recipe redaction.Recipe) redaction.Resolved {
	tb.Helper()
	result, err := redaction.Resolve(m, mode, decisions, recipe)
	require.NoError(tb, err)
	return result
}

func mustText(tb testing.TB, plan redaction.Resolved) []byte {
	tb.Helper()
	result, err := redaction.Text(plan)
	require.NoError(tb, err)
	return result
}
