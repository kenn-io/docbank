package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An unset shell variable must not widen what a command changes or uploads.
func TestBlankFilterRefused(t *testing.T) {
	// A file as the vault root makes a command that skips refusal fail at once;
	// with a directory it would spawn this test binary as a daemon and hang.
	t.Setenv("DOCBANK_HOME", writeSourceFile(t, "not-a-vault", ""))
	for command, flag := range map[string]string{
		"agent setup --check":                    "agent",
		"add scans":                              "exclude",
		"push . --to=x --name=laptop --dest=/in": "exclude",
	} {
		for _, value := range []string{"", "  "} {
			_, err := runCLI(t, append(strings.Fields(command), "--"+flag, value)...)
			require.ErrorContains(t, err, "invalid --"+flag+": blank value", command)
			assert.Equal(t, exitUsage, commandExitCode(err, true), command)
		}
	}
}
