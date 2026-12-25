package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An unset shell variable must not widen a command to everything.
func TestBlankFilterRefused(t *testing.T) {
	// A file as the vault root makes a command that skips refusal fail at once;
	// with a directory it would spawn this test binary as a daemon and hang.
	t.Setenv("DOCBANK_HOME", writeSourceFile(t, "not-a-vault", ""))
	for command, flags := range map[string]string{
		"agent setup --check":                    "agent",
		"search invoice":                         "tag mime-type under modified-since modified-before pdf-filter as-of source-version binding",
		"search --similar-to id:1":               "version",
		"document validity id:1":                 "as-of",
		"formats":                                "family format extension",
		"labels lookup ACME1":                    "package label-set provenance",
		"package list":                           "direction",
		"media occurrences list":                 "source-id",
		"add scans":                              "include exclude",
		"push . --to=x --name=laptop --dest=/in": "exclude",
		"cards check":                            "root",
		"cards match renewal":                    "root",
		"cards approve id:1":                     "root",
		"photos checkout estimate":               "asset album years",
		"photos checkout create out --all":       "years",
		"storage place id:1 --to=secondary":      "from",
		"redaction prepare id:1":                 "version",
		"email documents relations":              "parent-version child-version",
	} {
		for flag := range strings.FieldsSeq(flags) {
			for _, value := range []string{"", "  "} {
				_, err := runCLI(t, append(strings.Fields(command), "--"+flag, value)...)
				require.ErrorContains(t, err, "invalid --"+flag+": blank value", command)
				assert.Equal(t, exitUsage, commandExitCode(err, true), command)
			}
		}
	}

	// pflag drops an empty repeat of a list option.
	const id = "11111111-1111-4111-8111-111111111111"
	for command, flag := range map[string]string{
		"agent setup --check":      "agent",
		"search invoice":           "source-version",
		"photos checkout estimate": "asset",
		"photos checkout create x": "album",
	} {
		for _, values := range [][]string{{id, ""}, {"", id}} {
			_, err := runCLI(t, append(strings.Fields(command), "--"+flag, values[0], "--"+flag, values[1])...)
			require.ErrorContains(t, err, "invalid --"+flag+": blank value", command)
			assert.Equal(t, exitUsage, commandExitCode(err, true), command)
		}

		out, err := runCLI(t, append(strings.Fields(command), "--help")...)
		require.NoError(t, err, command)
		assert.NotContains(t, out, "(default []", command)
	}
}
