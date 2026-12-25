package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	oapi "github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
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

func TestDamagedDatabaseStartShowsCauseAndNamesItsLog(t *testing.T) {
	bin := buildDocbank(t)
	root := t.TempDir()
	run := func(args ...string) (string, error) { return docbankIn(t, root, bin, args...) }
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.WithoutCancel(t.Context()), root) })
	out, err := run("daemon", "start")
	require.NoError(t, err, out)
	out, err = run("daemon", "stop")
	require.NoError(t, err, out)
	database := (home.Layout{Root: root}).DBPath()
	require.NoError(t, os.WriteFile(database, bytes.Repeat([]byte("damaged "), 1024), 0o600))
	for _, sidecar := range []string{database + "-wal", database + "-shm"} {
		if err := os.Remove(sidecar); !errors.Is(err, fs.ErrNotExist) {
			require.NoError(t, err)
		}
	}

	out, err = run("document", "list")
	require.Error(t, err, out)
	assert.Contains(t, out, "file is not a database")
	assert.Equal(t, 1, strings.Count(out, "hint:"), out)
	assert.Contains(t, out, `hint: run "docbank document list --help"`)

	logs, err := filepath.Glob(filepath.Join(root, "logs", "docbank-*.log"))
	require.NoError(t, err)
	for _, path := range logs {
		require.NoError(t, os.Remove(path))
	}
	// The web page's restart runs this command with nobody reading its output.
	restart := exec.CommandContext(t.Context(), bin, "daemon", "restart", "--keep-lifetime")
	restart.Env = append(os.Environ(), "DOCBANK_HOME="+root)
	require.Error(t, restart.Run())

	out, err = run("daemon", "status")
	require.Error(t, err, out)
	named := regexp.MustCompile(`(?m)^log: (.+?)\r?$`).FindStringSubmatch(out)
	require.Len(t, named, 2, out)
	logged, err := os.ReadFile(named[1])
	require.NoError(t, err)
	assert.Contains(t, string(logged), "file is not a database")

	out, err = run("daemon", "status", "--json")
	require.NoError(t, err, out)
	var status struct {
		Running bool   `json:"running"`
		Log     string `json:"log"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &status), out)
	assert.False(t, status.Running)
	assert.Equal(t, named[1], status.Log)
}

func TestNewestDaemonLogSkipsOtherFiles(t *testing.T) {
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, os.Mkdir(layout.LogsDir(), 0o700))
	for _, name := range []string{"docbank-2026-01-01.log", "docbank-2026-01-02.log", "docbank-mcp.log"} {
		require.NoError(t, os.WriteFile(filepath.Join(layout.LogsDir(), name), nil, 0o600))
	}
	assert.Equal(t, filepath.Join(layout.LogsDir(), "docbank-2026-01-02.log"), newestDaemonLog(layout))
}

func TestRunFailureLogNeedsAnUnownedVaultWithLogs(t *testing.T) {
	layout := home.Layout{Root: t.TempDir()}
	t.Setenv("DOCBANK_HOME", layout.Root)
	failure := errors.New("synthetic start failure")

	logRunFailure(failure)
	assert.NoDirExists(t, layout.LogsDir())

	require.NoError(t, os.Mkdir(layout.LogsDir(), 0o700))
	lock, err := layout.TryLockExclusive()
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Release() })
	logRunFailure(failure)
	assert.Empty(t, newestDaemonLog(layout))

	require.NoError(t, lock.Release())
	logRunFailure(failure)
	logged, err := os.ReadFile(newestDaemonLog(layout))
	require.NoError(t, err)
	assert.Contains(t, string(logged), failure.Error())
}

func daemonLifetimeCLI(t *testing.T) (string, func(...string) string) {
	t.Helper()
	bin := buildDocbank(t)
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		out, err := docbankIn(t, root, bin, args...)
		require.NoError(t, err, out)
		return out
	}
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.WithoutCancel(t.Context()), root) })

	return root, run
}

func TestDaemonStatusIdleReasons(t *testing.T) {
	root, run := daemonLifetimeCLI(t)
	cfg := fmt.Sprintf("[backup]\nrepo = %q\nkeep_last = 3\n", filepath.Join(t.TempDir(), "repo"))
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(cfg), 0600))
	run("backup", "init")
	run("backup", "schedule", "set", "interval", "1h")
	status := run("daemon", "status")
	t.Log(status)
	assert.Contains(t, status, "Stays running for scheduled backups")
	assert.NotContains(t, status, "Exits after")
	start := run("daemon", "start")
	t.Log(start)
	assert.Contains(t, start, "Stays running for scheduled backups")
	assert.NotContains(t, start, "daemon restart")
	var report map[string]any
	require.NoError(t, json.Unmarshal([]byte(run("daemon", "status", "--json")), &report))
	assert.Equal(t, "0s", report["idle_timeout"])

	run("daemon", "stop")
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(cfg+"[storage]\npack_interval = '1h'\n"), 0600))
	run("search", "missing")
	status = run("daemon", "status")
	t.Log(status)
	assert.Contains(t, status, "Stays running for scheduled packing, scheduled backups")
	run("backup", "schedule", "set", "interval", "0s")
	assert.Contains(t, run("daemon", "status"), "Stays running for scheduled packing\n")

	// Simulate restoring the vault without the machine's backup folder.
	run("backup", "schedule", "set", "interval", "1h")
	run("daemon", "stop")
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), nil, 0600))
	run("search", "missing")
	status = run("daemon", "status")
	t.Log(status)
	assert.Contains(t, status, "Exits after 30m idle")
}

func TestDaemonLifetimeTransitions(t *testing.T) {
	root, run := daemonLifetimeCLI(t)
	run("search", "missing")
	automaticPID := waitForDaemon(t, root).PID
	var status map[string]any
	assert.Contains(t, run("daemon", "start"), "Run docbank daemon restart to keep it running.")
	assert.Equal(t, automaticPID, waitForDaemon(t, root).PID)
	require.NoError(t, json.Unmarshal([]byte(run("daemon", "status", "--json")), &status))
	assert.Equal(t, false, status["explicit_start"])
	assert.Equal(t, "30m0s", status["idle_timeout"])

	run("daemon", "restart", "--keep-lifetime")
	require.NoError(t, json.Unmarshal([]byte(run("daemon", "status", "--json")), &status))
	assert.Equal(t, false, status["explicit_start"])
	assert.Equal(t, "30m0s", status["idle_timeout"])

	run("daemon", "restart")
	assert.Contains(t, run("daemon", "status"), "Stays running until docbank daemon stop")
	require.NoError(t, json.Unmarshal([]byte(run("daemon", "status", "--json")), &status))
	assert.Equal(t, true, status["explicit_start"])
	assert.Equal(t, "0s", status["idle_timeout"])

	legacy := waitForDaemon(t, root)
	delete(legacy.Metadata, daemonconn.MetaExplicitStart)
	delete(legacy.Metadata, daemonconn.MetaIdleTimeout)
	_, err := daemonconn.RuntimeStore(root).Write(legacy)
	require.NoError(t, err)
	status = nil
	require.NoError(t, json.Unmarshal([]byte(run("daemon", "status", "--json")), &status))
	assert.Equal(t, true, status["running"])
	assert.NotContains(t, status, "explicit_start")
	assert.NotContains(t, status, "idle_timeout")
}

func startOutput(ctx context.Context, rec kitdaemon.RuntimeRecord) string {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetContext(ctx)
	printEnsured(cmd, daemonconn.EnsureResult{Record: rec})
	return out.String()
}

func TestStartOutputReflectsDaemonLifetimeState(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]string
		lifetime string
	}{
		{"legacy", nil, "Lifetime unavailable"},
		{"unavailable", map[string]string{daemonconn.MetaExplicitStart: "false", daemonconn.MetaIdleTimeout: "30m0s"}, "Idle exit unknown"},
		{"recorded", map[string]string{daemonconn.MetaIdleReason: "folder watches"}, "Stays running for folder watches"},
		{"idle_off", map[string]string{daemonconn.MetaExplicitStart: "false", daemonconn.MetaIdleTimeout: "0s"}, "Idle exit is off"},
		{"foreground", map[string]string{daemonconn.MetaExplicitStart: "false"}, ""},
		// The explicit request survives later config changes and replacements.
		{"explicit", map[string]string{daemonconn.MetaExplicitStart: "true", daemonconn.MetaIdleTimeout: "0s"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DOCBANK_HOME", t.TempDir())
			out := startOutput(t.Context(), kitdaemon.RuntimeRecord{Metadata: tc.metadata})
			if tc.lifetime == "" {
				assert.NotContains(t, out, "idle")
				assert.NotContains(t, out, "Lifetime")
				assert.NotContains(t, out, "Stays running")
			} else {
				assert.Contains(t, out, tc.lifetime)
			}
			assert.NotContains(t, out, "Run docbank daemon restart to keep it running.")
		})
	}
}

func TestDaemonStatusBackupLifetime(t *testing.T) {
	for _, idle := range []string{"0s", "30m"} {
		t.Run(idle, func(t *testing.T) {
			root, run := daemonLifetimeCLI(t)
			cfg := fmt.Sprintf("[server]\nidle_timeout = %q\n[backup]\nrepo = %q\nkeep_last = 3\n", idle, filepath.Join(t.TempDir(), "repo"))
			require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(cfg), 0600))
			run("backup", "init")
			run("backup", "schedule", "set", "interval", "1h")
			if idle == "0s" {
				assert.Contains(t, run("daemon", "status"), "Stays running for scheduled backups")
				assert.Contains(t, run("daemon", "start"), "Stays running for scheduled backups")
				return
			}
			cmd := exec.CommandContext(t.Context(), buildDocbankVersion(t, "v9.9.9-test"), "daemon", "status")
			cmd.Env = append(os.Environ(), "DOCBANK_HOME="+root)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			assert.Contains(t, string(out), "Stays running for scheduled backups")
		})
	}
}

func TestDaemonStatusUnavailableSchedule(t *testing.T) {
	setupFakeDaemon(t, http.NotFound)
	store := daemonconn.RuntimeStore(os.Getenv("DOCBANK_HOME"))
	records, err := store.List()
	require.NoError(t, err)
	require.Len(t, records, 1)
	rec := records[0]
	rec.Metadata[daemonconn.MetaIdleTimeout] = "30m0s"
	_, err = store.Write(rec)
	require.NoError(t, err)
	out, err := runCLI(t, "daemon", "status", "--json")
	require.NoError(t, err)
	var status map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	assert.NotContains(t, status, "idle_timeout")
}

func TestReadBackupStatusBoundsStalledReads(t *testing.T) {
	for _, stalled := range []string{"schedule", "settings"} {
		t.Run(stalled, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				getSchedule := func(ctx context.Context) (api.BackupSchedule, error) {
					if stalled == "schedule" {
						<-ctx.Done()
						return api.BackupSchedule{}, ctx.Err()
					}
					time.Sleep(time.Second)
					return api.BackupSchedule{EffectiveIntervalSeconds: 3600, EffectiveKeepLast: 1}, nil
				}
				getSettings := func(ctx context.Context, _ ...oapi.RequestEditorFn) (*apiclient.GetSettingsResponse, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				start := time.Now()
				active, known := readBackupStatus(ctx, getSchedule, getSettings)
				assert.Equal(t, 5*time.Second, time.Since(start))
				assert.False(t, active)
				assert.False(t, known)
			})
		})
	}
}

func TestDaemonStatusFolderWatch(t *testing.T) {
	root, run := daemonLifetimeCLI(t)
	cfg := fmt.Sprintf("[[watch]]\nname = 'inbox'\nsource = %q\ndestination = '/inbox'\n", t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(cfg), 0600))
	run("search", "missing")
	assert.Equal(t, "folder watches", waitForDaemon(t, root).Metadata[daemonconn.MetaIdleReason])
	assert.Contains(t, run("daemon", "status"), "Stays running for folder watches")
}
