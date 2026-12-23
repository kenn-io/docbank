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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/docbank/internal/api"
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

func TestLifecycleStartStatusRestartStop(t *testing.T) {
	bin := buildDocbank(t)
	dir := t.TempDir()
	env := append(os.Environ(), "DOCBANK_HOME="+dir)

	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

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

	out, err = run("daemon", "start")
	require.NoError(t, err, out)
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), dir) })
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
	newBin := buildDocbankVersion(t, "v9.9.9-test")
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
	env := append(os.Environ(), "DOCBANK_HOME="+dir)

	run := func(bin string, args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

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

	// Protocol 9 predates background-job status. Ensure must replace it before
	// the CLI requests /api/v1/jobs rather than sending the new request to a
	// same-version daemon that will return 404.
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
	jobsPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, oldPID, jobsPID)

	// A same-version daemon from before ingest preflight/exclusions existed
	// must be replaced before the CLI issues the new request. Otherwise
	// preflight returns 404 and a real ingest can silently ignore exclusions.
	src := filepath.Join(t.TempDir(), "preflight.txt")
	require.NoError(t, os.WriteFile(src, []byte("preview"), 0o600))
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.NotEmpty(t, recs[0].Metadata["protocol_version"])
	recs[0].Metadata["protocol_version"] = "7"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)

	out, err = run(oldBin, "add", src, "--preflight")
	require.NoError(t, err, out)
	assert.Contains(t, out, "files: 1")
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	preflightPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, jobsPID, preflightPID)

	// Protocol 8 predates the ordinary ingest progress stream. Human-mode add
	// must replace it before requesting that endpoint rather than fail with a
	// 404 after the user has already selected a source tree.
	recs[0].Metadata["protocol_version"] = "8"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "add", src, "--progress", "plain")
	require.NoError(t, err, out)
	assert.Contains(t, out, "scan:")
	assert.Contains(t, out, "ingest:")
	assert.Contains(t, out, "added: 1")
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	ingestPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, preflightPID, ingestPID)

	// Protocol 10 predates stable content versions. Replace it before resolving
	// the new endpoint so a same-version stale daemon cannot return a misleading
	// node without current-version identity or a 404 for the listing.
	recs[0].Metadata["protocol_version"] = "10"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "versions", "list", "/inbox/preflight.txt")
	require.NoError(t, err, out)
	assert.Contains(t, out, "content_create")
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	versionsPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, ingestPID, versionsPID)

	// Protocol 11 allowed a POSIX filename with non-UTF-8 bytes to poison
	// metadata export. Replace it before any new add reaches that ingest path.
	boundarySrc := filepath.Join(t.TempDir(), "utf8-boundary.txt")
	require.NoError(t, os.WriteFile(boundarySrc, []byte("safe metadata"), 0o600))
	recs[0].Metadata["protocol_version"] = "11"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "add", boundarySrc, "--progress", "plain")
	require.NoError(t, err, out)
	assert.Contains(t, out, "added: 1")
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	metadataPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, versionsPID, metadataPID)

	// Protocol 12 predates versioned content replacement. Replace it before
	// put starts its two-pass transfer so the CLI cannot hash a large source
	// only to receive a 404 from a same-version stale daemon.
	replacementSrc := filepath.Join(t.TempDir(), "replacement.txt")
	require.NoError(t, os.WriteFile(replacementSrc, []byte("replacement content"), 0o600))
	recs[0].Metadata["protocol_version"] = "12"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "put", replacementSrc, "/inbox/preflight.txt", "--progress", "plain")
	require.NoError(t, err, out)
	assert.Contains(t, out, "updated /inbox/preflight.txt")
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	putPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, metadataPID, putPID)

	// Protocol 13 predates content reversion. Replace it before the CLI sends
	// the mutation so an older same-version daemon cannot return 404 after the
	// operator has selected a historical source.
	out, err = run(oldBin, "document", "versions", "list", "/inbox/preflight.txt", "--json")
	require.NoError(t, err, out)
	var versionPage api.ContentVersionPage
	require.NoError(t, json.Unmarshal([]byte(out), &versionPage))
	require.Len(t, versionPage.Items, 2)
	sourceVersionID := versionPage.Items[1].ID
	recs[0].Metadata["protocol_version"] = "13"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "revert", "/inbox/preflight.txt", sourceVersionID, "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"transition_kind":"content_revert"`)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	revertPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, putPID, revertPID)

	// Protocol 15 predates tag organization. Replace it before a tag command
	// reaches a same-version daemon that cannot honor the new authority.
	recs[0].Metadata["protocol_version"] = "15"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "tag", "create", "protocol-check", "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"name":"protocol-check"`)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	tagPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, revertPID, tagPID)

	// Protocol 16 predates explicit version pruning. Replace it before a dry
	// run reaches a same-version daemon that would return 404 instead of a
	// trustworthy history inventory.
	recs[0].Metadata["protocol_version"] = "16"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "versions", "prune", "/inbox/preflight.txt", "--all-prior", "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"checkpoint_required":true`)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	prunePID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, tagPID, prunePID)

	// Protocol 17 predates permanent audit enrollment and status. Replace it
	// before the CLI reaches a same-version daemon without the audit contract.
	recs[0].Metadata["protocol_version"] = "17"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "audit", "status", "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"enabled": false`)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	auditPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, prunePID, auditPID)

	// Protocol 18 predates bounded audit-history reads. Replace it before the
	// CLI reaches a same-version daemon that cannot expose canonical events.
	recs[0].Metadata["protocol_version"] = "18"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "audit", "history", "/inbox/preflight.txt", "--json")
	require.Error(t, err)
	assert.Contains(t, out, "not enrolled in an audit scope")
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	historyPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, auditPID, historyPID)

	// Protocol 20 predates exact-prefix checks against externally recorded
	// audit evidence. Replace it before any expected evidence can be ignored.
	recs[0].Metadata["protocol_version"] = "20"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "audit", "verify", "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"enabled": false`)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	verifyPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, historyPID, verifyPID)

	// Protocol 23 predates vault introspection. Replace it before the CLI asks
	// the daemon to identify the selected vault and summarize its contents.
	recs[0].Metadata["protocol_version"] = "23"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "vault", "info", "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, `"vault_id"`)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	infoPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, verifyPID, infoPID)

	// Protocol 24 predates transactional batch moves. Replace it before the
	// CLI submits a plan that an older same-version daemon cannot recognize.
	batchPlan := filepath.Join(t.TempDir(), "batch-move.json")
	require.NoError(t, os.WriteFile(batchPlan, []byte(`{"moves":[{"source":"/inbox/preflight.txt","destination":"/inbox/protocol-batch.txt"}]}`), 0o600))
	recs[0].Metadata["protocol_version"] = "24"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "mv", "batch", batchPlan)
	require.NoError(t, err, out)
	assert.Contains(t, out, `"/inbox/preflight.txt" -> "/inbox/protocol-batch.txt"`)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	batchPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, infoPID, batchPID)

	// Protocol 33 returned an internal storage-derived path when a trashed node
	// was inspected by ID. Replace it before stat can present that value as a
	// live virtual coordinate.
	out, err = run(oldBin, "document", "remove", "/inbox/protocol-batch.txt", "--json")
	require.NoError(t, err, out)
	var trashed api.Node
	require.NoError(t, json.Unmarshal([]byte(out), &trashed))
	require.NotEmpty(t, trashed.TrashedAt)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.NotEmpty(t, recs[0].Metadata["protocol_version"])
	recs[0].Metadata["protocol_version"] = "33"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "document", "stat", formatNodeSelector(trashed.ID), "--json")
	require.NoError(t, err, out)
	var inspected api.Node
	require.NoError(t, json.Unmarshal([]byte(out), &inspected))
	assert.Equal(t, trashed.ID, inspected.ID)
	assert.Empty(t, inspected.Path)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	statPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, batchPID, statPID)

	// Protocol 34 predates effective watched-inbox inspection. Replace it
	// before the CLI calls the new route, even when no watches are configured.
	recs[0].Metadata["protocol_version"] = "34"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)
	out, err = run(oldBin, "watch", "list", "--json")
	require.NoError(t, err, out)
	var watches api.WatchedInboxList
	require.NoError(t, json.Unmarshal([]byte(out), &watches))
	assert.Empty(t, watches.Items)
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	watchPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, statPID, watchPID)

	// Initialize the repository before making the runtime record stale: the
	// following backup create must replace that daemon before it calls the new
	// progress-stream endpoint.
	repoPath := filepath.Join(t.TempDir(), "backup")
	out, err = run(oldBin, "backup", "init", "--repo", repoPath)
	require.NoError(t, err, out)
	assert.Contains(t, out, "initialized backup repository")

	// Simulate the immediately preceding same-version dev protocol. Data
	// commands share daemon start's convergence path, so backup create must
	// replace it instead of reaching the old daemon and failing with 404.
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.NotEmpty(t, recs[0].Metadata["protocol_version"])
	recs[0].Metadata["protocol_version"] = "4"
	_, err = daemonconn.RuntimeStore(dir).Write(recs[0])
	require.NoError(t, err)

	out, err = run(oldBin, "backup", "create", "--repo", repoPath, "--progress", "plain")
	require.NoError(t, err, out)
	assert.Contains(t, out, "freeze:")
	assert.Contains(t, out, "created snapshot")
	recs, err = daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	protocolPID := strconv.Itoa(recs[0].PID)
	assert.NotEqual(t, watchPID, protocolPID)

	// A mismatched-version start stops the stale daemon and starts its own.
	out, err = run(newBin, "daemon", "start")
	require.NoError(t, err, out)
	assert.Contains(t, out, "replaced daemon dev (pid "+protocolPID+") with v9.9.9-test")
	pids := pidRe.FindAllStringSubmatch(out, -1) // old pid, then the new daemon's
	require.Len(t, pids, 2, out)
	newPID := pids[1][1]
	assert.NotEqual(t, protocolPID, newPID)

	out, err = run(newBin, "daemon", "status")
	require.NoError(t, err, out)
	assert.Contains(t, out, "v9.9.9-test")
}

func TestDataCommandLeavesNewerDaemonRunning(t *testing.T) {
	oldBin := buildDocbankVersion(t, "v0.18.0")
	newBin := buildDocbankVersion(t, "v0.19.0")
	dir := t.TempDir()
	env := append(os.Environ(), "DOCBANK_HOME="+dir)
	run := func(bin string, args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := run(newBin, "daemon", "start")
	require.NoError(t, err, out)
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.WithoutCancel(t.Context()), dir) })
	out, err = run(oldBin, "ls", "/")
	require.Error(t, err, out)
	assert.Contains(t, out, "is newer than this docbank v0.18.0")
}

func TestRestartWhenNotRunningStartsFresh(t *testing.T) {
	bin := buildDocbank(t)
	// A path that does not exist yet: first-run restart must treat the
	// missing home as "not running", not fail during discovery.
	dir := filepath.Join(t.TempDir(), "home")
	env := append(os.Environ(), "DOCBANK_HOME="+dir)

	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := run("daemon", "restart")
	require.NoError(t, err, out)
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), dir) })
	assert.Contains(t, out, "started (was not running)")
}

func daemonLifetimeCLI(t *testing.T) (string, func(...string) string) {
	t.Helper()
	bin := buildDocbank(t)
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = append(os.Environ(), "DOCBANK_HOME="+root)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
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

func TestStartOutputBoundsStalledBackupReads(t *testing.T) {
	for _, stalled := range []string{"/api/v1/backup/schedule", "/api/v1/settings"} {
		t.Run(stalled, func(t *testing.T) {
			var reached atomic.Bool
			setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case stalled:
					reached.Store(true)
					<-r.Context().Done()
				case "/api/v1/backup/schedule":
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("ETag", `"1"`)
					assert.NoError(t, json.MarshalWrite(w, api.BackupSchedule{EffectiveIntervalSeconds: 3600, EffectiveKeepLast: 1, Revision: 1}))
				default:
					http.NotFound(w, r)
				}
			})
			records, err := daemonconn.RuntimeStore(os.Getenv("DOCBANK_HOME")).List()
			require.NoError(t, err)
			require.Len(t, records, 1)
			records[0].Metadata[daemonconn.MetaIdleTimeout] = "30m0s"
			// Only ends a hang; the command's own limit must end the read first.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			out := startOutput(ctx, records[0])
			require.NoError(t, ctx.Err(), "the stalled read was not bounded")
			assert.True(t, reached.Load())
			assert.Contains(t, out, "Idle exit unknown")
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
