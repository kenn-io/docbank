package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentsetup"
)

func TestAgentSetupFeatureStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	stub := filepath.Join(dir, "codex")
	for _, tc := range []struct{ output, state, detail string }{
		{"mcp_2026_07_28 under development true", "ok", "under-development"},
		{"mcp_2026_07_28 under development false", "failed", "off"},
		{"other under development true", "failed", "upgrade Codex"},
		{"mcp_2026_07_28 under development perhaps", "unknown", "parse"},
	} {
		t.Run(tc.state+tc.detail, func(t *testing.T) {
			require.NoError(t, os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%s\\n' '"+tc.output+"'\n"), 0o700))
			status, err := codexFeatureItem().Check(t.Context())
			require.NoError(t, err)
			assert.Equal(t, agentsetup.State(tc.state), status.State)
			assert.Contains(t, status.Reason+status.NextStep, tc.detail)
		})
	}
	require.NoError(t, os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o700))
	status, err := codexFeatureItem().Check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateUnknown, status.State)
}

func TestAgentSetupFeatureProbeErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("PATH", dir)
	status, err := codexFeatureItem().Check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateUnknown, status.State)
	assert.Contains(t, strings.ToLower(status.NextStep), "install")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\necho 'codex: broken profile' >&2\nexit 1\n"), 0o700))
	status, err = codexFeatureItem().Check(t.Context())
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateUnknown, status.State)
	assert.Contains(t, status.Reason, "codex: broken profile")
}

func TestAgentSetupNoAgentHint(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("PATH", dir)
	resetFlags(rootCmd)
	var stdout, stderr bytes.Buffer
	code := runProcess([]string{"agent", "setup"}, &stdout, &stderr)
	assert.NotZero(t, code)
	assert.Contains(t, strings.ToLower(stderr.String()), "install")
	assert.NotContains(t, stderr.String(), "daemon status")
}

func TestAgentSetupCheckAndPrint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex-home"))
	t.Setenv("DOCBANK_HOME", filepath.Join(dir, "vault"))
	t.Setenv("PATH", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\necho 'mcp_2026_07_28 under development false'\n"), 0o700))
	resetFlags(rootCmd)
	var out, stderr bytes.Buffer
	code := runProcess([]string{"agent", "setup", "--agent", "codex", "--check", "--json"}, &out, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, out.String(), `"state":"failed"`)
	assert.Contains(t, out.String(), `"state":"missing"`)
	assert.Contains(t, out.String(), codexEnable)
	assert.Empty(t, stderr.String())
	resetFlags(rootCmd)
	out.Reset()
	stderr.Reset()
	code = runProcess([]string{"agent", "setup", "--agent", "codex", "--check"}, &out, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, out.String(), codexFeature+" feature")
	for line := range strings.SplitSeq(out.String(), "\n") {
		if strings.Contains(line, codexFeature+" feature") {
			assert.LessOrEqual(t, len([]rune(line)), 140, line)
			assert.Contains(t, line, ".codex/config.toml")
			assert.Contains(t, line, "project")
		}
	}
	resetFlags(rootCmd)
	out.Reset()
	stderr.Reset()
	code = runProcess([]string{"agent", "setup", "--agent", "codex", "--print"}, &out, &stderr)
	require.Equal(t, 0, code, stderr.String())
	assert.True(t, strings.HasPrefix(out.String(), codexEnable+"\n"))
	printed := map[string]string{}
	for _, agent := range []string{"claude", "claude-code"} {
		resetFlags(rootCmd)
		out.Reset()
		require.Equal(t, 0, runProcess([]string{"agent", "setup", "--agent", agent, "--print"}, &out, &stderr), stderr.String())
		printed[agent] = out.String()
	}
	assert.Equal(t, printed["claude"], printed["claude-code"])
}

func TestAgentSetupFeatureUsesUserScope(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	for _, tc := range []struct {
		name, user, project string
	}{
		{"project enabled", "false", "true"},
		{"project disabled", "true", "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			project := filepath.Join(dir, "project")
			require.NoError(t, os.Mkdir(project, 0o700))
			t.Chdir(project)
			t.Setenv("HOME", dir)
			t.Setenv("CODEX_HOME", dir)
			t.Setenv("PATH", dir)
			t.Setenv("TEST_PROJECT", project)
			t.Setenv("TEST_USER_FEATURE", filepath.Join(dir, "user-feature"))
			t.Setenv("TEST_ENABLE_LOG", filepath.Join(dir, "enable-log"))
			t.Setenv("TEST_PROJECT_FEATURE", tc.project)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "user-feature"), []byte(tc.user+"\n"), 0o600))
			stub := `#!/bin/sh
if [ "$1 $2" = "features list" ]; then
  if [ "$PWD" = "$TEST_PROJECT" ]; then value="$TEST_PROJECT_FEATURE"; else read -r value < "$TEST_USER_FEATURE"; fi
  echo "mcp_2026_07_28 under development $value"
elif [ "$1 $2 $3" = "features enable mcp_2026_07_28" ]; then
  echo true > "$TEST_USER_FEATURE"
  echo enabled >> "$TEST_ENABLE_LOG"
else
  exit 1
fi
`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "codex"), []byte(stub), 0o700))
			item := codexFeatureItem()
			require.NoError(t, item.Install(t.Context()))
			require.NoError(t, item.Install(t.Context()))
			if tc.user == "false" {
				log, err := os.ReadFile(filepath.Join(dir, "enable-log"))
				require.NoError(t, err)
				assert.Equal(t, "enabled\n", string(log))
			}
			status, err := item.Check(t.Context())
			require.NoError(t, err)
			if tc.project == "false" {
				assert.Equal(t, agentsetup.StateFailed, status.State)
				assert.Contains(t, strings.ToLower(status.NextStep), "project")
			} else {
				assert.Equal(t, agentsetup.StateOK, status.State)
			}
		})
	}
	t.Run("enable failure", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		t.Setenv("CODEX_HOME", dir)
		t.Setenv("PATH", dir)
		stub := "#!/bin/sh\nif [ \"$2\" = list ]; then echo 'mcp_2026_07_28 under development false'; else echo 'enable refused' >&2; exit 1; fi\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "codex"), []byte(stub), 0o700))
		err := codexFeatureItem().Install(t.Context())
		require.ErrorContains(t, err, "enable refused")
	})
}

func TestAgentSetupPreservesManualWriteUntilReplace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	for _, tc := range []struct{ agent, client, config string }{
		{"codex", "codex", "config.toml"},
		{"claude", "claude-code", ".claude.json"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("USERPROFILE", dir)
			t.Setenv("CODEX_HOME", dir)
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			t.Setenv("DOCBANK_HOME", filepath.Join(dir, "vault"))
			t.Setenv("PATH", dir)
			if tc.agent == "codex" {
				stub := "#!/bin/sh\nif [ \"$1 $2\" = 'features list' ]; then echo 'mcp_2026_07_28 under development true'; else exit 1; fi\n"
				require.NoError(t, os.WriteFile(filepath.Join(dir, tc.agent), []byte(stub), 0o700))
			}
			manual, err := runCLI(t, "mcp", "config", "--client", tc.client, "--allow-processing")
			require.NoError(t, err)
			path := filepath.Join(dir, tc.config)
			require.NoError(t, os.WriteFile(path, []byte(manual), 0o600))
			out, err := runCLI(t, "agent", "setup", "--agent", tc.agent, "--check")
			require.ErrorIs(t, err, agentsetup.ErrNotReady)
			if tc.agent == "claude" {
				assert.NotContains(t, out, codexFeature)
			}
			_, err = runCLI(t, "agent", "setup", "--agent", tc.agent)
			require.ErrorIs(t, err, agentsetup.ErrNotReady)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, manual, string(data))
			out, err = runCLI(t, "agent", "setup", "--agent", tc.agent, "--replace")
			// The agent stubs cannot complete an MCP handshake.
			require.ErrorIs(t, err, agentsetup.ErrNotReady, out)
			data, err = os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, []any{"mcp", "--transport", "stdio"}, decodeMCPConfig(t, tc.client, string(data))["args"])
		})
	}
}
