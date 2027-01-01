package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

func TestAgentSessionArchiveSurvivesPackedBackupRestore(t *testing.T) {
	home := modelruntimetest.IsolateUserHome(t)
	source := t.TempDir()
	repo := filepath.Join(t.TempDir(), "backup")
	relativeSource := filepath.Join("codex", "project-alpha", "2026-07", "session-01.jsonl")
	sourcePath := filepath.Join(source, relativeSource)
	require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o700))

	first := []byte("{\"role\":\"user\",\"content\":\"synthetic first turn\"}\n")
	final := []byte("{\"role\":\"user\",\"content\":\"synthetic first turn\"}\n" +
		"{\"role\":\"assistant\",\"content\":\"quasar archive complete\"}\n")
	oldMTime := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	writeClosedSession := func(content []byte) {
		require.NoError(t, os.WriteFile(sourcePath, content, 0o600))
		require.NoError(t, os.Chtimes(sourcePath, oldMTime, oldMTime))
	}
	writeClosedSession(first)

	// The pack interval only enables packing, and capture_on_change imports
	// without waiting out settle_time; Settle starts each pass and scan. The
	// sessions are old enough for minimum_age.
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[backup]\nrepo = \""+filepath.ToSlash(repo)+"\"\n"+
			"[storage]\npack_interval = \"24h\"\npack_max_bytes = 1048576\n"+
			"[[watch]]\nname = \"agent-sessions\"\nsource = \""+filepath.ToSlash(source)+"\"\n"+
			"destination = \"/archives/agents\"\nminimum_age = \"24h\"\ncapture_on_change = true\n",
	), 0o600))
	t.Setenv("DOCBANK_HOME", home)
	t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
	startTestDaemon(t, home)
	daemonservertest.Settle(t)

	virtualPath := "/archives/agents/codex/project-alpha/2026-07/session-01.jsonl"
	out := mustCLI(t, "cat", virtualPath)
	require.Equal(t, string(first), out)

	firstVersions := cliJSON[api.ContentVersionPage](t, "versions", "list", virtualPath, "--json")
	require.Len(t, firstVersions.Items, 1)
	firstVersionID := firstVersions.Items[0].ID

	writeClosedSession(final)
	daemonservertest.Settle(t)
	out = mustCLI(t, "cat", virtualPath)
	require.Equal(t, string(final), out)

	versions := cliJSON[api.ContentVersionPage](t, "versions", "list", virtualPath, "--json")
	require.Len(t, versions.Items, 2)
	assert.Equal(t, firstVersionID, versions.Items[1].ID)

	report := cliJSON[api.SearchReport](t, "search", "quasar", "--json")
	require.Len(t, report.Hits, 1)
	assert.Equal(t, virtualPath, report.Hits[0].Path)
	assert.Equal(t, "content", report.Hits[0].Match)

	provenance := cliJSON[api.ProvenancePage](t, "provenance", virtualPath, "--json")
	require.Len(t, provenance.Items, 1)
	assert.Equal(t, "watch", provenance.Items[0].SourceKind)
	assert.Equal(t, "agent-sessions", provenance.Items[0].SourceDescription)
	assert.Equal(t, filepath.ToSlash(relativeSource), provenance.Items[0].OriginalPath)
	require.NotNil(t, provenance.Items[0].OriginalMTime)
	assert.Equal(t, oldMTime.Format(time.RFC3339Nano), *provenance.Items[0].OriginalMTime)

	status := cliJSON[api.StorageStatus](t, "storage", "status", "--json")
	assert.Zero(t, status.LooseBlobs)
	assert.Equal(t, int64(2), status.PackedBlobs)

	mustCLI(t, "backup", "init")
	// Settled workers hold no maintenance work, so the backup does not meet
	// a busy vault.
	daemonservertest.Settle(t)
	snapshot := cliJSON[api.BackupSnapshot](t, "backup", "create", "--tag", "agent-sessions", "--json")
	require.NotEmpty(t, snapshot.ID)

	backupProof := cliJSON[api.BackupVerifyReport](t, "backup", "verify", snapshot.ID, "--json")
	assert.Empty(t, backupProof.Problems)

	restoreTarget := filepath.Join(t.TempDir(), "restored")
	restoreProof := cliJSON[api.BackupRestoreReport](t, "backup", "restore", snapshot.ID, "--target", restoreTarget, "--json")
	assert.True(t, restoreProof.Proof.ContentVerified)
	assert.True(t, restoreProof.Proof.SQLiteIntegrity)
	assert.True(t, restoreProof.Proof.ManifestStats)

	t.Setenv("DOCBANK_HOME", restoreTarget)
	startTestDaemon(t, restoreTarget)
	out = mustCLI(t, "cat", virtualPath)
	assert.Equal(t, string(final), out)
	out = mustCLI(t, "versions", "cat", firstVersionID)
	assert.Equal(t, string(first), out)

	restoredVersions := cliJSON[api.ContentVersionPage](t, "versions", "list", virtualPath, "--json")
	assert.Equal(t, versions, restoredVersions)

	restoredProvenance := cliJSON[api.ProvenancePage](t, "provenance", virtualPath, "--json")
	assert.Equal(t, provenance, restoredProvenance)

	out = mustCLI(t, "verify")
	assert.Contains(t, out, "2 blob(s) ok")

	sourceBytes, err := os.ReadFile(sourcePath)
	require.NoError(t, err)
	assert.Equal(t, final, sourceBytes)
}
