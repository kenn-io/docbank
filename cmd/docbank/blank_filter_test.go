package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An unset shell variable must not widen a command to everything.
func TestBlankFilterRefused(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir()) // Validation must precede daemon startup.
	for command, flags := range map[string]string{
		"search invoice":                         "tag mime-type under modified-since modified-before pdf-filter as-of source-version",
		"document validity id:1":                 "as-of",
		"formats":                                "family format extension",
		"labels lookup ACME1":                    "package label-set provenance",
		"package list":                           "direction",
		"media occurrences list":                 "source-id",
		"add scans":                              "exclude",
		"push . --to=x --name=laptop --dest=/in": "exclude",
		"cards check":                            "root",
		"cards match renewal":                    "root",
		"cards approve id:1":                     "root",
	} {
		for flag := range strings.FieldsSeq(flags) {
			for _, value := range []string{"", "  "} {
				_, err := runCLI(t, append(strings.Fields(command), "--"+flag, value)...)
				require.ErrorContains(t, err, "invalid --"+flag+": blank value", command)
				assert.Equal(t, exitUsage, commandExitCode(err, true), command)
			}
		}
	}
}
