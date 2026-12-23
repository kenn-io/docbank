package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
)

// docbankBinaryDirEnv names the directory where the package's test processes
// share the binaries they build. TestMain creates it in the first process and
// removes it after the run, so a build never outlives the source it came from.
const docbankBinaryDirEnv = "DOCBANK_TEST_BINARY_DIR"

// docbankBinaryDir is read in TestMain, before any test runs. The directory
// changes with every run, and go test would never reuse a cached result if a
// test's own log recorded the variable.
var docbankBinaryDir string

var docbankBuildMu sync.Mutex
var docbankBuilds = map[string]struct {
	bin string
	err error
}{}

func buildDocbank(tb testing.TB) string {
	tb.Helper()
	return buildDocbankVersion(tb, "")
}

// buildDocbankVersion builds the binary, stamping internal/version.Version
// when v is non-empty (an unstamped build reports "dev").
func buildDocbankVersion(tb testing.TB, v string) string {
	tb.Helper()
	if testing.Short() {
		tb.Skip("integration test: builds the binary")
	}
	docbankBuildMu.Lock()
	defer docbankBuildMu.Unlock()
	build, ok := docbankBuilds[v]
	if !ok {
		build.bin, build.err = buildSharedDocbank(tb.Context(), v)
		docbankBuilds[v] = build
	}
	require.NoError(tb, build.err)
	return build.bin
}

// buildSharedDocbank builds the binary once for all of the run's test
// processes. A lock makes a process wait while another one builds it.
func buildSharedDocbank(ctx context.Context, v string) (_ string, err error) {
	dir := docbankBinaryDir
	if dir == "" {
		return "", errors.New(docbankBinaryDirEnv + " is not set; TestMain sets it")
	}
	name := "docbank"
	if v != "" {
		name += "-" + v
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(dir, name)
	lock := flock.New(bin + ".lock")
	if err := lock.Lock(); err != nil {
		return "", fmt.Errorf("locking docbank build: %w", err)
	}
	defer func() { err = errors.Join(err, lock.Unlock()) }()
	if _, err := os.Stat(bin); err == nil {
		return bin, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	// Build beside the binary and rename it, so a failed build leaves nothing
	// that a later process would take for a finished one.
	partial := bin + ".partial"
	args := []string{"build", "-tags", "fts5"}
	if v != "" {
		args = append(args, "-ldflags", "-X go.kenn.io/docbank/internal/version.Version="+v)
	}
	args = append(args, "-o", partial, "go.kenn.io/docbank/cmd/docbank")
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build docbank: %w\n%s", err, out)
	}
	return bin, os.Rename(partial, bin)
}

var pidRe = regexp.MustCompile(`pid (\d+)`)

// parsePID extracts the pid docbank daemon start/restart report in their
// "started"/"restarted" line, so a test can assert a restart actually
// spawned a new process rather than merely printing a fresh message.
func parsePID(t *testing.T, out string) string {
	t.Helper()
	m := pidRe.FindStringSubmatch(out)
	require.Len(t, m, 2, "expected output to contain a pid: %s", out)
	return m[1]
}

// docbankIn runs a built binary against the vault home in dir.
func docbankIn(t *testing.T, dir, bin string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, args...)
	cmd.Env = append(os.Environ(), "DOCBANK_HOME="+dir)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestLifecycleStartStatusRestartStop(t *testing.T) {
	bin := buildDocbank(t)
	// A path that does not exist yet: first-run discovery must treat the
	// missing home as "not running", not fail.
	dir := filepath.Join(t.TempDir(), "home")
	run := func(args ...string) (string, error) { return docbankIn(t, dir, bin, args...) }

	// status/stop before any daemon: report, don't spawn.
	out, err := run("daemon", "status")
	require.Error(t, err) // exit 1 when not running
	assert.Contains(t, out, "not running")
	out, err = run("daemon", "status", "--ready")
	require.Error(t, err)
	assert.Contains(t, out, "daemon not running")
	out, err = run("daemon", "status", "--ready", "--json")
	require.Error(t, err)
	assert.Contains(t, out, "if any flags in the group [json ready] are set none of the others can be")
	recs, lerr := daemonconn.RuntimeStore(dir).List()
	require.NoError(t, lerr)
	assert.Empty(t, recs, "status must not autostart")

	out, err = run("daemon", "restart")
	require.NoError(t, err, out)
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), dir) })
	assert.Contains(t, out, "started (was not running)")
	startPID := parsePID(t, out)
	out, err = run("daemon", "status")
	require.NoError(t, err, out)
	assert.Contains(t, out, "running")
	out, err = run("daemon", "status", "--ready")
	require.NoError(t, err, out)
	assert.Equal(t, "ready\n", out)

	out, err = run("ls", "/")
	require.NoError(t, err, out)

	out, err = run("daemon", "restart")
	require.NoError(t, err, out)
	assert.Contains(t, out, "restarted")
	restartPID := parsePID(t, out)
	assert.NotEqual(t, startPID, restartPID, "restart must spawn a new daemon process")

	out, err = run("daemon", "stop")
	require.NoError(t, err, out)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, found, err := daemonconn.Find(ctx, dir)
	require.NoError(t, err)
	assert.False(t, found)
}

func TestDaemonStartDoesNotInitializeRestoreOwnedMissingTarget(t *testing.T) {
	bin := buildDocbank(t)
	parent := filepath.Join(t.TempDir(), "restore-target")
	require.NoError(t, os.Mkdir(parent, 0o700))
	lock, err := (home.Layout{Root: parent}).TryLockExclusive()
	require.NoError(t, err)
	defer func() { _ = lock.Release() }()

	target := filepath.Join(parent, "docbank.db")
	cmd := exec.CommandContext(t.Context(), bin, "daemon", "start")
	cmd.Env = append(os.Environ(), "DOCBANK_HOME="+target)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, string(out))
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, exitBusy, exitErr.ExitCode(), string(out))
	assert.Contains(t, string(out), "vault is locked",
		"the external bootstrap capture must preserve the child startup error")
	_, err = os.Lstat(target)
	require.ErrorIs(t, err, os.ErrNotExist,
		"the launcher and failed child must not initialize a restore-owned target")
}

func TestDaemonStartReplacesIncompatibleDaemon(t *testing.T) {
	oldBin := buildDocbank(t) // reports version "dev"
	newBin := buildDocbankVersion(t, "v0.19.0")
	dir := t.TempDir()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		logs, err := filepath.Glob(filepath.Join(dir, "logs", "*.log"))
		if err != nil {
			t.Logf("listing daemon logs: %v", err)
			return
		}
		for _, path := range logs {
			data, err := os.ReadFile(path)
			t.Logf("daemon log %s (read error: %v):\n%s", filepath.Base(path), err, data)
		}
	})
	run := func(bin string, args ...string) (string, error) { return docbankIn(t, dir, bin, args...) }

	out, err := run(oldBin, "daemon", "start")
	require.NoError(t, err, out)
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), dir) })
	oldPID := parsePID(t, out)
	out, err = run(newBin, "daemon", "status", "--ready")
	require.Error(t, err)
	assert.Contains(t, out, "not ready")
	assert.NotContains(t, out, "daemon not running")

	// A same-version start leaves the running daemon alone.
	out, err = run(oldBin, "daemon", "start")
	require.NoError(t, err, out)
	assert.Contains(t, out, "already running")
	assert.Equal(t, oldPID, parsePID(t, out))

	// Same-version development builds can speak different protocols. A data
	// command replaces such a daemon before it sends its request.
	recs, err := daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.NotEmpty(t, recs[0].Metadata["protocol_version"])
	recs[0].Metadata["protocol_version"] = "9"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "jobs", "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"items"`)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	protocolPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, oldPID, protocolPID)

	// A mismatched-version start stops the stale daemon and starts its own.
	out, err = run(newBin, "daemon", "start")
	require.NoError(t, err, out)
	assert.Contains(t, out, "replaced daemon dev (pid "+protocolPID+") with v0.19.0")
	pids := pidRe.FindAllStringSubmatch(out, -1) // old pid, then the new daemon's
	require.Len(t, pids, 2, out)
	newPID := pids[1][1]
	assert.NotEqual(t, protocolPID, newPID)

	out, err = run(newBin, "daemon", "status")
	require.NoError(t, err, out)
	assert.Contains(t, out, "v0.19.0")
}

func TestDataCommandLeavesNewerDaemonRunning(t *testing.T) {
	oldBin := buildDocbankVersion(t, "v0.18.0")
	newBin := buildDocbankVersion(t, "v0.19.0")
	dir := t.TempDir()
	run := func(bin string, args ...string) (string, error) { return docbankIn(t, dir, bin, args...) }

	out, err := run(newBin, "daemon", "start")
	require.NoError(t, err, out)
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.WithoutCancel(t.Context()), dir) })
	out, err = run(oldBin, "ls", "/")
	require.Error(t, err, out)
	assert.Contains(t, out, "is newer than this docbank v0.18.0")
}

func TestDaemonLifetimeTransitions(t *testing.T) {
	bin := buildDocbank(t)
	root := t.TempDir()
	run := func(bin string, args ...string) string {
		out, err := docbankIn(t, root, bin, args...)
		require.NoError(t, err, out)
		return out
	}
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.WithoutCancel(t.Context()), root) })

	run(bin, "search", "missing")
	automaticPID := waitForDaemon(t, root).PID
	var status map[string]any
	run(bin, "daemon", "start")
	assert.Equal(t, automaticPID, waitForDaemon(t, root).PID)
	require.NoError(t, json.Unmarshal([]byte(run(bin, "daemon", "status", "--json")), &status))
	assert.Equal(t, false, status["explicit_start"])
	assert.Equal(t, "30m0s", status["idle_timeout"])

	run(bin, "daemon", "restart", "--keep-lifetime")
	require.NoError(t, json.Unmarshal([]byte(run(bin, "daemon", "status", "--json")), &status))
	assert.Equal(t, false, status["explicit_start"])
	assert.Equal(t, "30m0s", status["idle_timeout"])

	run(bin, "daemon", "restart")
	assert.Contains(t, run(bin, "daemon", "status"), "Stays running until docbank daemon stop")
	require.NoError(t, json.Unmarshal([]byte(run(bin, "daemon", "status", "--json")), &status))
	assert.Equal(t, true, status["explicit_start"])
	assert.Equal(t, "0s", status["idle_timeout"])

	legacy := waitForDaemon(t, root)
	delete(legacy.Metadata, daemonconn.MetaExplicitStart)
	delete(legacy.Metadata, daemonconn.MetaIdleTimeout)
	_, err := daemonconn.RuntimeStore(root).Write(legacy)
	require.NoError(t, err)
	status = nil
	require.NoError(t, json.Unmarshal([]byte(run(bin, "daemon", "status", "--json")), &status))
	assert.Equal(t, true, status["running"])
	assert.NotContains(t, status, "explicit_start")
	assert.NotContains(t, status, "idle_timeout")
}

func startOutput(rec kitdaemon.RuntimeRecord) string {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	printEnsured(cmd, daemonconn.EnsureResult{Record: rec})
	return out.String()
}

func TestStartOutputReflectsDaemonLifetimeState(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]string
		lifetime string
		advice   bool
	}{
		{"legacy", nil, "Lifetime unavailable", true},
		{"automatic", map[string]string{daemonconn.MetaExplicitStart: "false", daemonconn.MetaIdleTimeout: "30m0s"}, "Exits after 30m idle (started automatically)", true},
		{"idle_off", map[string]string{daemonconn.MetaExplicitStart: "false", daemonconn.MetaIdleTimeout: "0s"}, "Idle exit is off", true},
		{"foreground", map[string]string{daemonconn.MetaExplicitStart: "false"}, "", false},
		// The explicit request survives later config changes and replacements.
		{"explicit", map[string]string{daemonconn.MetaExplicitStart: "true", daemonconn.MetaIdleTimeout: "0s"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := startOutput(kitdaemon.RuntimeRecord{Metadata: tc.metadata})
			if tc.lifetime == "" {
				assert.NotContains(t, out, "idle")
				assert.NotContains(t, out, "Lifetime")
				assert.NotContains(t, out, "Stays running")
			} else {
				assert.Contains(t, out, tc.lifetime)
			}
			if tc.advice {
				assert.Contains(t, out, "Run docbank daemon restart to keep it running.")
			} else {
				assert.NotContains(t, out, "Run docbank daemon restart to keep it running.")
			}
		})
	}
}
