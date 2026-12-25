package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
)

func TestFormatsCommandJSONAndTable(t *testing.T) {
	_ = setupVaultHome(t)

	out := mustCLI(t, "formats", "--extension", "wpd", "--json")
	response := decodeJSON[api.FormatCoverageResponse](t, out)
	require.NoError(t, document.ValidateFormatCoverageV1(response.FormatCoverageV1))
	require.NotNil(t, response.Lookup)
	assert.Equal(t, document.FormatLookupPending, response.Lookup.Match)
	assert.Equal(t, "wpd", response.Lookup.Query)
	assert.Equal(t, "WPD", response.Lookup.Pending.Label)

	out = mustCLI(t, "formats", "--format", "zip")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 8, "one header plus all seven capability rows")
	assert.Equal(t, "FORMAT  CAPABILITY  STATE           REASON", lines[0])
	assert.Contains(t, out, "zip     expand      unsupported")
	assert.Contains(t, out, "zip     retain      qualified")

	out = mustCLI(t, "formats", "--extension", "wpd")
	assert.Contains(t, out, "QUERY")
	assert.Contains(t, out, "MATCH")
	assert.Contains(t, out, "wpd")
	assert.Contains(t, out, "pending")
	assert.Contains(t, out, "WPD: WordPerfect document support is not cataloged.")

	out = mustCLI(t, "formats", "--extension", "qqq")
	assert.Contains(t, out, "qqq")
	assert.Contains(t, out, "unknown_format")
	assert.Contains(t, out, "No catalog or pending format matched.")

	out = mustCLI(t, "formats", "--extension", "請求書の控")
	assert.Equal(t, displayColumn(t, out, "MATCH"), displayColumn(t, out, "unknown_format"))

	out = mustCLI(t, "formats", "--family", "archive", "--format", "pdf")
	assert.Contains(t, out, "pdf")
	assert.Contains(t, out, "format")
	assert.Contains(t, out, "Matched pdf in family document; excluded by --family archive.")

	_, err := runCLI(t, "formats", "--format", "zip", "--extension", "zip")
	require.Error(t, err)
	require.ErrorContains(t, err, "exactly one of --format or --extension")
	var exit *exitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, exitUsage, exit.code)
}
