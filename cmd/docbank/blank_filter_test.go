package main

import (
	"net/http"
	"path/filepath"
	"slices"
	"sync/atomic"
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

// An unset shell variable must not clear a key face, mark a whole photo, or widen a card check run.
func TestBlankFaceBoxAndCardsRunRootRefused(t *testing.T) {
	var requests atomic.Int32
	setupFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"receipt_id":"44444444-4444-4444-8444-444444444444"}`))
	})
	key := []string{"photos", "faces", "key", "11111111-1111-4111-8111-111111111111",
		"--person", "33333333-3333-4333-8333-333333333333", "--person-revision", "1",
		"--operation-id", "44444444-4444-4444-8444-444444444444"}
	create := []string{"photos", "faces", "create", key[3], "--person", key[5]}
	for _, value := range []string{"", "  "} {
		for flag, args := range map[string][]string{"face": key, "box": create, "root": {"cards", "check", "--run"}} {
			_, err := runCLI(t, append(args, "--"+flag, value)...)
			require.ErrorContains(t, err, "invalid --"+flag+": blank value")
			assert.Equal(t, exitUsage, commandExitCode(err, true))
		}
	}
	assert.Zero(t, requests.Load())
	_, err := runCLI(t, key...)
	require.NoError(t, err)
	_, _ = runCLI(t, create...) // The fake's reply is wrong for create; only the request matters.
	assert.Equal(t, int32(2), requests.Load())
}

// An unset shell variable must not drop a filter and return everything.
func TestBlankFilterRefused(t *testing.T) {
	var requests atomic.Int32
	setupFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	commands := []struct {
		args    []string
		filters []string
	}{
		{[]string{"search", "invoice"}, []string{"tag", "mime-type", "under", "modified-since",
			"modified-before", "as-of", "pdf-filter", "version"}},
		{[]string{"package", "list"}, []string{"direction"}},
		{[]string{"labels", "lookup", "ACME000001"}, []string{"package", "label-set", "provenance"}},
		{[]string{"document", "validity", "/lease.pdf"}, []string{"as-of"}},
		{[]string{"formats"}, []string{"family", "format", "extension"}},
	}
	for _, command := range commands {
		for _, flag := range command.filters {
			for _, value := range []string{"", "  "} {
				_, err := runCLI(t, append(slices.Clone(command.args), "--"+flag, value)...)
				require.ErrorContains(t, err, "invalid --"+flag+": blank value", command.args)
				assert.Equal(t, exitUsage, commandExitCode(err, true))
			}
		}
	}
	assert.Zero(t, requests.Load())
}
