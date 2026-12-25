package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An unset shell variable must not widen which agents setup writes to.
func TestBlankAgentRefused(t *testing.T) {
	// No agent config or executable is reachable if the refusal is skipped.
	dir := t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "PATH"} {
		t.Setenv(name, dir)
	}
	t.Setenv("DOCBANK_HOME", filepath.Join(dir, "vault"))
	for _, value := range []string{"", "  "} {
		_, err := runCLI(t, "agent", "setup", "--agent", value)
		require.ErrorContains(t, err, "invalid --agent: blank value")
		assert.Equal(t, exitUsage, commandExitCode(err, true))
	}
	for _, mode := range []string{"--check", "--print"} {
		_, err := runCLI(t, "agent", "setup", mode, "--agent", "")
		if err != nil {
			assert.NotContains(t, err.Error(), "blank value", mode)
		}
	}
}
