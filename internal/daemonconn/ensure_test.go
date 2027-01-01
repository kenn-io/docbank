package daemonconn

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/stacktest"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/version"
)

func TestMain(m *testing.M) {
	if address := os.Getenv("DOCBANK_START_TEST_CHILD"); address != "" && os.Getenv(EnvBackgroundDaemon) == "1" {
		runUnreadyDaemonChild(address)
	}
	os.Exit(packagetest.RunShardsWithLockRegistry(m))
}

// runUnreadyDaemonChild stands in for a spawned daemon that has not published
// its runtime record yet. It reports its PID over a connection to the test and
// keeps the connection open until it exits on SIGTERM or is killed.
func runUnreadyDaemonChild(address string) {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
	// The child runs from TestMain, which has no caller context.
	connection, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", address)
	if err != nil {
		os.Exit(2)
	}
	if _, err := fmt.Fprintf(connection, "%d\n", os.Getpid()); err != nil {
		os.Exit(2)
	}
	<-stop
	os.Exit(0)
}

// processExitWaits records the exit waits the stop code asks for, in order.
type processExitWaits struct {
	mu      sync.Mutex
	budgets []time.Duration
}

func (w *processExitWaits) list() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.budgets)
}

// recordProcessExitWaits replaces waitProcessExit for one test. Windows has no
// graceful stop request for a detached daemon, so a graceful budget always
// ends with the process still alive; the fake checks the process once instead
// of waiting out the real 25-second window. Every other wait expects the
// process to exit and uses the real wait.
func recordProcessExitWaits(t *testing.T) *processExitWaits {
	t.Helper()
	waits := &processExitWaits{}
	previous := waitProcessExit
	waitProcessExit = func(ctx context.Context, rec kitdaemon.RuntimeRecord, timeout time.Duration) (bool, error) {
		waits.mu.Lock()
		waits.budgets = append(waits.budgets, timeout)
		waits.mu.Unlock()
		if runtime.GOOS == "windows" && timeout == GracefulExitTimeout {
			return !kitdaemon.ProcessAlive(rec.PID), ctx.Err()
		}
		return waitDead(ctx, rec, timeout)
	}
	t.Cleanup(func() { waitProcessExit = previous })
	return waits
}

func TestDaemonStartProblemIgnoresQuotedNames(t *testing.T) {
	var output strings.Builder
	quoted := fmt.Errorf("reading %q: %w", "file is not a database", io.ErrUnexpectedEOF)
	require.NoError(t, WriteDaemonStartProblem(&output, errors.Join(quoted)))
	require.NoError(t, WriteDaemonStartProblem(&output, quoted))
	assert.Empty(t, output.String())
}

func TestDaemonStartFailureDiagnostic(t *testing.T) {
	held, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })
	_, portErr := (&net.ListenConfig{}).Listen(t.Context(), "tcp", held.Addr().String())
	require.Error(t, portErr)
	// childOutput is what a background daemon leaves when it fails with err.
	childOutput := func(err error) string {
		var output strings.Builder
		require.NoError(t, WriteDaemonStartProblem(&output, err))
		return output.String() + "error: " + err.Error() + "\nhint: run \"docbank daemon run --help\"\n"
	}
	damagedErr := errors.New("opening metadata store: file is not a database (26)")
	malformedErr := errors.New("opening metadata store: database disk image is malformed (11)")

	schemaErr := errors.New("opening metadata store: malformed database schema (nodes) (11)")

	for _, test := range []struct {
		name, output, want string
		cause              error
	}{
		{"trailing blank lines", "bootstrap log\nDOCBANK_DAEMON_START_PROBLEM=config_invalid\nerror: daemon config invalid: [web] session_lifetime is too short\n\n", "daemon config invalid: [web] session_lifetime is too short", ErrDaemonConfigInvalid},
		{"multiline diagnostic", "bootstrap log\nremoving web bootstrap: permission denied\nDOCBANK_DAEMON_START_PROBLEM=config_invalid\nerror: daemon config invalid: [credential_bindings.bad\nname] name is invalid\n", "daemon config invalid: [credential_bindings.bad\nname] name is invalid", ErrDaemonConfigInvalid},
		{"no diagnostic", "bootstrap log\nDOCBANK_DAEMON_START_PROBLEM=config_invalid\n", "daemon exited before becoming ready", ErrDaemonConfigInvalid},
		{"port in use", childOutput(portErr), "daemon exited before becoming ready: error: " + portErr.Error(), ErrDaemonPortInUse},
		{"not a database", childOutput(damagedErr), "daemon exited before becoming ready: error: " + damagedErr.Error(), ErrDaemonDatabaseDamaged},
		{"malformed database", childOutput(malformedErr), "daemon exited before becoming ready: error: " + malformedErr.Error(), ErrDaemonDatabaseDamaged},
		{"malformed schema", childOutput(schemaErr), "daemon exited before becoming ready: error: " + schemaErr.Error(), ErrDaemonDatabaseDamaged},
		{"joined close error", childOutput(errors.Join(fmt.Errorf("opening database: %w", damagedErr), io.ErrClosedPipe)), "daemon exited before becoming ready: error: opening database: " + damagedErr.Error() + "\n" + io.ErrClosedPipe.Error(), ErrDaemonDatabaseDamaged},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, err := os.CreateTemp(t.TempDir(), "bootstrap")
			require.NoError(t, err)
			t.Cleanup(func() { _ = output.Close() })
			_, err = output.WriteString(test.output)
			require.NoError(t, err)
			err = daemonStartFailure(output, "daemon exited before becoming ready")
			require.ErrorIs(t, err, test.cause)
			require.EqualError(t, err, test.want)
		})
	}
}

func TestStartWaitsPastTheOldDeadline(t *testing.T) {
	root, rec := startUnresponsiveRuntime(t)
	path, err := RuntimeStore(root).Path(rec.PID)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	child, err := os.FindProcess(rec.PID)
	require.NoError(t, err)
	t.Cleanup(func() { _ = child.Release() })
	server := daemonTestServer(t, rec, version.Version, nil)
	rec.Address = strings.TrimPrefix(server.URL, "http://")
	previous := startDetached
	startDetached = func(_ context.Context, opts kitdaemon.StartDetachedOptions) error {
		opts.AfterStart(&exec.Cmd{Process: child})
		return nil
	}
	t.Cleanup(func() { startDetached = previous })

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		type result struct {
			rec kitdaemon.RuntimeRecord
			err error
		}
		done := make(chan result, 1)
		go func() {
			record, err := Start(ctx, root, false)
			done <- result{record, err}
		}()
		defer func() {
			cancel()
			if done != nil {
				<-done
			}
		}()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		select {
		case result := <-done:
			done = nil
			t.Fatalf("start returned before the daemon was ready: %v", result.err)
		default:
		}
		require.True(t, kitdaemon.ProcessAlive(rec.PID))
		_, err := RuntimeStore(root).Write(rec)
		require.NoError(t, err)
		got := <-done
		done = nil
		require.NoError(t, got.err)
		assert.Equal(t, rec.PID, got.rec.PID)
	})
}

func TestStartCancellationStopsUnreadyChild(t *testing.T) {
	root := t.TempDir()
	waits := recordProcessExitWaits(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv("DOCBANK_START_TEST_CHILD", listener.Addr().String())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Start(ctx, root, false)
		done <- err
	}()
	// The child reports its PID once it runs, before any runtime record exists.
	connection, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })
	line, err := bufio.NewReader(connection).ReadString('\n')
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	require.NoError(t, err)
	child, err := os.FindProcess(pid)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = child.Kill()
		_ = child.Release()
		_, _ = waitDead(context.Background(), kitdaemon.RuntimeRecord{PID: pid}, ForcedExitTimeout)
	})
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(GracefulExitTimeout + ForcedExitTimeout + 5*time.Second):
		stacktest.Dump(t)
		t.Fatal("launcher did not return after cancellation")
	}
	assert.False(t, kitdaemon.ProcessAlive(pid), "failed startup must release its child process")
	want := []time.Duration{GracefulExitTimeout}
	if runtime.GOOS == "windows" {
		// Nothing can ask the child to stop gracefully, so the launcher kills it
		// after the graceful budget.
		want = append(want, ForcedExitTimeout)
	}
	assert.Equal(t, want, waits.list())
}

func TestVerifyRecordProcess(t *testing.T) {
	rec := NewRecord("127.0.0.1:1", "key", "tok", "")
	require.Equal(t, os.Getpid(), rec.PID)
	require.NoError(t, verifyRecordProcess(rec), "own record must match")

	// A live PID with another process's identity must not be signaled.
	rec.PID = os.Getppid()
	require.Error(t, verifyRecordProcess(rec))

	rec.PID = os.Getpid()
	rec.ProcessIdentity, rec.ProcessIdentityV2 = "", ""
	require.Error(t, verifyRecordProcess(rec), "missing identity cannot authorize signaling")
}

func TestStopRefusesUnverifiedPID(t *testing.T) {
	_, rec := startUnresponsiveRuntime(t)
	rec.ProcessIdentity = ""
	rec.ProcessIdentityV2 = ""

	err := signalStopRecord(t.Context(), rec)
	require.ErrorContains(t, err, "recorded process identity")
	assert.True(t, kitdaemon.ProcessAlive(rec.PID), "an unverified PID must not be signaled")
}

// A version-matched record without a published API key is a pre-key daemon:
// Ensure's discovery must reject it (so the replace path stops it) instead of
// returning a client that is either unauthenticated or doomed to 401s. The
// any-version discovery used by status/stop must keep accepting it, or the
// stale daemon could never be stopped.
func TestEnsureDiscoveryRejectsKeylessRecords(t *testing.T) {
	rec := NewRecord("127.0.0.1:1", "key", "tok", "")
	info := kitdaemon.PingInfo{Version: version.Version}

	require.True(t, discoverOptions(true).Accept(rec, info))

	delete(rec.Metadata, metaAPIKey)
	assert.False(t, discoverOptions(true).Accept(rec, info),
		"version-matched but keyless record must be replaced, not used")
	assert.True(t, discoverOptions(false).Accept(rec, info),
		"status/stop discovery must still see keyless daemons")
}

// Same-version development builds can still have incompatible HTTP behavior.
// A missing or mismatched protocol revision must therefore force replacement;
// status/stop discovery remains permissive so the old daemon can be stopped.
func TestEnsureDiscoveryRejectsProtocolMismatch(t *testing.T) {
	rec := NewRecord("127.0.0.1:1", "key", "tok", "")
	info := kitdaemon.PingInfo{Version: version.Version}

	require.True(t, discoverOptions(true).Accept(rec, info))
	rec.Metadata[metaProtocolVersion] = "94" // Before source_present filtering.
	assert.False(t, discoverOptions(true).Accept(rec, info), "pre-filter daemons must not silently ignore source_present")
	rec.Metadata[metaProtocolVersion] = "115" // Before local text setup.
	assert.False(t, discoverOptions(true).Accept(rec, info), "daemons without local text setup must be replaced")
	rec.Metadata[metaProtocolVersion] = "116" // Reserved by another incompatible daemon contract.
	assert.False(t, discoverOptions(true).Accept(rec, info), "protocol 116 daemons must be replaced")
	rec.Metadata[metaProtocolVersion] = "120" // Before original-content byte ranges.
	assert.False(t, discoverOptions(true).Accept(rec, info), "pre-range daemons must be replaced before reading content windows")
	rec.Metadata[metaProtocolVersion] = "121" // Before preserving existing Nomic indexes.
	assert.False(t, discoverOptions(true).Accept(rec, info), "setup must replace daemons that create a separate local index")
	rec.Metadata[metaProtocolVersion] = "122" // Before distinct unavailable-index search errors.
	assert.False(t, discoverOptions(true).Accept(rec, info), "daemons without unavailable-index search errors must be replaced")
	rec.Metadata[metaProtocolVersion] = "123" // Before face suggestions.
	assert.False(t, discoverOptions(true).Accept(rec, info), "face suggestion clients must replace daemons without their routes")
	rec.Metadata[metaProtocolVersion] = "130" // Before document date queries.
	assert.False(t, discoverOptions(true).Accept(rec, info), "daemons without document date queries must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status and stop must discover the older daemon")
	rec.Metadata[metaProtocolVersion] = "131" // Older protocol before 132.
	assert.False(t, discoverOptions(true).Accept(rec, info), "protocol 131 daemons must be replaced")
	rec.Metadata[metaProtocolVersion] = "132" // Before document facts routes and people facts freshness.
	assert.False(t, discoverOptions(true).Accept(rec, info), "protocol 132 daemons without document facts routes must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 132 daemons")
	rec.Metadata[metaProtocolVersion] = "133" // Before the transcript response contract.
	assert.False(t, discoverOptions(true).Accept(rec, info), "daemons without the transcript response contract must be replaced")
	rec.Metadata[metaProtocolVersion] = "134" // Before document validity declaration routes.
	assert.False(t, discoverOptions(true).Accept(rec, info), "protocol 134 daemons without validity declaration routes must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 134 daemons")
	rec.Metadata[metaProtocolVersion] = "135" // Before document validity in search.
	assert.False(t, discoverOptions(true).Accept(rec, info), "protocol 135 daemons without document validity search must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 135 daemons")
	rec.Metadata[metaProtocolVersion] = "136" // Before selected semantic search.
	assert.False(t, discoverOptions(true).Accept(rec, info), "protocol 136 daemons without selected semantic search must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 136 daemons")
	rec.Metadata[metaProtocolVersion] = "139" // Before watch embedding consent.
	assert.False(t, discoverOptions(true).Accept(rec, info), "protocol 139 daemons without watch embedding consent must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 139 daemons")
	rec.Metadata[metaProtocolVersion] = "140" // Before live_current and size content-reference filters.
	assert.False(t, discoverOptions(true).Accept(rec, info), "protocol 140 daemons that ignore hash-lookup filters must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 140 daemons")
	rec.Metadata[metaProtocolVersion] = "141" // Before private miss-log routes.
	assert.False(t, discoverOptions(true).Accept(rec, info), "protocol 141 daemons without miss-log routes must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 141 daemons")
	rec.Metadata[metaProtocolVersion] = "143" // Before the resolver route.
	assert.False(t, discoverOptions(true).Accept(rec, info), "daemons without the resolver must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 143 daemons")
	rec.Metadata[metaProtocolVersion] = "144" // Before package receipt routes.
	assert.False(t, discoverOptions(true).Accept(rec, info), "daemons without package receipt routes must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 144 daemons")
	rec.Metadata[metaProtocolVersion] = "146" // Before moves refused a missing folder.
	assert.False(t, discoverOptions(true).Accept(rec, info), "daemons that rename on a trailing slash must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 146 daemons")
	rec.Metadata[metaProtocolVersion] = "149" // Before the export job list.
	assert.False(t, discoverOptions(true).Accept(rec, info), "daemons without the export job list must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 149 daemons")
	rec.Metadata[metaProtocolVersion] = "151" // Before mailbox occurrence outcome filtering.
	assert.False(t, discoverOptions(true).Accept(rec, info), "daemons without mailbox occurrence outcome filtering must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see protocol 151 daemons")
	rec.Metadata[metaProtocolVersion] = daemonProtocolVersion
	assert.True(t, discoverOptions(true).Accept(rec, info), "the current protocol must be accepted")
	rec.Metadata[metaProtocolVersion] = daemonProtocolVersion + "-other"
	assert.False(t, discoverOptions(true).Accept(rec, info), "an incompatible protocol must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info), "status/stop discovery must still see incompatible daemons")

	delete(rec.Metadata, metaProtocolVersion)
	assert.False(t, discoverOptions(true).Accept(rec, info),
		"same-version record without a protocol revision must be replaced")
	assert.True(t, discoverOptions(false).Accept(rec, info),
		"status/stop discovery must still see incompatible daemons")
}

func TestWebDiscoveryRequiresAdvertisedCapability(t *testing.T) {
	info := kitdaemon.PingInfo{Version: version.Version}
	fallback := NewRecord("127.0.0.1:1", "key", "tok", "")
	enabled := NewRecord("127.0.0.1:1", "key", "tok", "127.0.0.1:2")

	assert.False(t, webDiscoverOptions().Accept(fallback, info),
		"fallback-only or web-disabled daemons cannot serve docbank web")
	assert.True(t, webDiscoverOptions().Accept(enabled, info))
	assert.True(t, discoverOptions(true).Accept(fallback, info),
		"ordinary data clients do not require web assets")

	for _, address := range []string{
		"", "127.0.0.1:0", "127.0.0.1:nope", "127.0.0.1:99999",
		"localhost:43210", "192.0.2.1:43210", "not-an-address",
	} {
		rec := NewRecord("127.0.0.1:1", "key", "tok", address)
		assert.False(t, webDiscoverOptions().Accept(rec, info), address)
	}
}

func TestWebDiscoveryRejectsDaemonsBeforeUploadReconnect(t *testing.T) {
	info := kitdaemon.PingInfo{Version: version.Version}
	rec := NewRecord("127.0.0.1:1", "key", "tok", "127.0.0.1:2")
	for _, revision := range []string{"126", "127"} {
		rec.Metadata[metaProtocolVersion] = revision
		assert.False(t, webDiscoverOptions().Accept(rec, info), "daemon revision %s cannot serve upload reconnect", revision)
	}
}

func TestEnsureProbesVaultOwnershipBeforeStarting(t *testing.T) {
	for _, test := range []struct {
		name    string
		locked  bool
		missing bool
	}{
		{name: "locked vault", locked: true},
		{name: "unlocked existing vault"},
		{name: "missing vault", missing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if test.locked {
				lock, err := (home.Layout{Root: root}).TryLockExclusive()
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, lock.Release()) })
			}
			if test.missing {
				root = filepath.Join(root, "missing", "vault")
			}
			started := false
			_, err := ensureDaemon(t.Context(), root, false,
				func(context.Context, string, bool) (kitdaemon.RuntimeRecord, error) {
					started = true
					if test.missing {
						_, err := os.Stat(filepath.Dir(root))
						require.ErrorIs(t, err, os.ErrNotExist, "the probe must leave missing paths absent")
					} else {
						lock, err := (home.Layout{Root: root}).TryLockExclusive()
						require.NoError(t, err, "the probe must release ownership before starting")
						require.NoError(t, lock.Release())
					}
					return NewRecord("127.0.0.1:2", "key", "token", ""), nil
				})
			if test.locked {
				require.ErrorIs(t, err, home.ErrVaultLocked)
				require.ErrorContains(t, err, "if you're in a sandbox, check for a daemon outside it")
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, !test.locked, started)
		})
	}
}

func TestEnsureLeavesNewerDaemonRunning(t *testing.T) {
	for _, tc := range []struct {
		name, binary, daemon   string
		leaveRunning, pingless bool
	}{
		{"newer daemon", "v0.18.0", "v0.19.0", true, false},
		{"older daemon", "v0.18.0", "v0.17.0", false, false},
		{"source binary", "v0.18.0-70-gaaaaaaa", "v0.18.1", false, false},
		{"source daemon", "v0.18.0", "v0.19.0-3-gabcdef0", false, false},
		{"dirty daemon", "v0.18.0", "v0.19.0-dirty", false, false},
		{"pingless", "v0.18.0", "v0.19.0", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalVersion := version.Version
			version.Version = tc.binary
			t.Cleanup(func() { version.Version = originalVersion })
			root, rec := startUnresponsiveRuntime(t)
			rec.Version = tc.daemon
			if !tc.pingless {
				server := daemonTestServer(t, rec, tc.daemon, nil)
				rec.Address = strings.TrimPrefix(server.URL, "http://")
			}
			_, err := RuntimeStore(root).Write(rec)
			require.NoError(t, err)
			started := false
			result, err := ensureDaemon(t.Context(), root, false, func(context.Context, string, bool) (kitdaemon.RuntimeRecord, error) {
				started = true
				return kitdaemon.RuntimeRecord{}, nil
			})
			if tc.leaveRunning {
				require.EqualError(t, err, fmt.Sprintf("running daemon %s (pid %d) is newer than this docbank %s; update this docbank binary", tc.daemon, rec.PID, tc.binary))
				assert.False(t, started)
				assert.True(t, kitdaemon.ProcessAlive(rec.PID))
				if tc.pingless {
					got, live, err := liveRuntimeRecord(root)
					require.NoError(t, err)
					require.True(t, live)
					assert.Equal(t, rec.PID, got.PID)
					return
				}
				got, _, found, findErr := Find(t.Context(), root)
				require.NoError(t, findErr)
				require.True(t, found)
				got.SourcePath = ""
				assert.Equal(t, rec, got)
			} else {
				require.NoError(t, err)
				assert.True(t, started)
				require.NotNil(t, result.Replaced)
				assert.Equal(t, rec.PID, result.Replaced.PID)
			}
		})
	}
}

func daemonTestServer(t *testing.T, rec kitdaemon.RuntimeRecord, daemonVersion string, handle http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case kitdaemon.DefaultPingPath:
			_ = json.MarshalWrite(w, kitdaemon.PingInfo{OK: true, Service: Service, Version: daemonVersion, PID: rec.PID})
		case config.DaemonChallengePath:
			_, _ = w.Write(challengeResponse(t, r, rec.Metadata[metaShutdownToken]))
		default:
			if handle == nil {
				http.NotFound(w, r)
				return
			}
			handle(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestEnsureReplacesIncompatibleDaemon(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	root, rec := startUnresponsiveRuntime(t)
	assetID := "00000000-0000-4000-8000-000000000001"
	fileID := "00000000-0000-4000-8000-000000000010"
	stamp := "2026-09-22T00:00:00Z"
	request := document.TextOutlineRequest{Citation: clientCitation(t).Citation}
	wantOutline := document.TextOutlinePage{Citation: request.Citation, DocumentChars: 5,
		EnclosingSection: document.TextSectionRange{Start: 0, End: 5}, Total: 1,
		Sections: []document.TextOutlineEntry{{Start: 0, End: 5}}}
	var started atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == kitdaemon.DefaultPingPath {
			_ = json.MarshalWrite(w, kitdaemon.PingInfo{
				OK: true, Service: Service, Version: version.Version, PID: rec.PID,
			})
		} else if r.URL.Path == config.DaemonChallengePath {
			nonce, err := hex.DecodeString(r.URL.Query().Get("nonce"))
			assert.NoError(t, err)
			_ = json.MarshalWrite(w, map[string]string{
				"proof": config.DaemonAuthProof(rec.Metadata[metaShutdownToken], nonce),
			})
		} else if started.Load() && r.URL.Path == "/api/v1/text-citations/outline" {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "new-key", r.Header.Get("X-Api-Key"))
			var got document.TextOutlineRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &got))
			assert.Equal(t, request, got)
			_ = json.MarshalWrite(w, wantOutline)
		} else if started.Load() && r.URL.Path == "/api/v1/photos/assets/"+assetID+"/trash" {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, `"1"`, r.Header.Get("If-Match"))
			w.Header().Set("ETag", `"2"`)
			_ = json.MarshalWrite(w, api.PhotoAsset{
				ID: assetID, Kind: "photo", Revision: 2, DisplayFileID: &fileID,
				DisplaySource: "default", CreatedAt: stamp, UpdatedAt: stamp,
				Files: []api.PhotoFile{{ID: fileID, AssetID: assetID,
					NodeID: 1, Role: "image", CreatedAt: stamp}},
			})
		} else {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	rec.Address = strings.TrimPrefix(server.URL, "http://")
	// Protocol 135 has no document validity search fields, even with the same dev version.
	rec.Metadata[MetaExplicitStart] = "true"
	rec.Metadata[metaProtocolVersion] = "135"
	_, err := RuntimeStore(root).Write(rec)
	require.NoError(t, err)
	result, err := ensureDaemon(t.Context(), root, false,
		func(_ context.Context, _ string, persistent bool) (kitdaemon.RuntimeRecord, error) {
			assert.True(t, persistent, "replacement inherits the stopped owner's explicit lifetime")
			assert.False(t, kitdaemon.ProcessAlive(rec.PID))
			started.Store(true)
			return NewRecord(rec.Address, "new-key", "new-token", ""), nil
		})
	require.NoError(t, err)
	require.True(t, started.Load(), "a daemon on an older protocol version is replaced")
	client := New("http://"+result.Record.Address, result.Record.Metadata[metaAPIKey])
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	outline, err := client.GetTextOutline(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, wantOutline, outline)
	require.NotNil(t, result.Replaced)
	assert.Equal(t, rec.PID, result.Replaced.PID)
	assert.Equal(t, daemonProtocolVersion, result.Record.Metadata[metaProtocolVersion])
	asset, err := client.TrashPhotoAsset(t.Context(), assetID, 1)
	require.NoError(t, err)
	assert.Equal(t, assetID, asset.ID)
	assert.Equal(t, int64(2), asset.Revision)
}

func TestEnsureWebWaitsForVaultUpgrade(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	var probes atomic.Int32
	rec := NewRecord("", "key", "token", "")
	server := daemonTestServer(t, rec, version.Version, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/vault" {
			http.NotFound(w, r)
			return
		}
		if probe := probes.Add(1); probe <= 3 {
			code := api.ProblemVaultUpgrading
			if probe == 1 {
				code = "vault_upgrade_failed"
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.MarshalWrite(w, api.Error{Status: http.StatusServiceUnavailable, Code: code})
			return
		}
		_, _ = io.WriteString(w, "{}")
	})
	addr := server.Listener.Addr().String()
	_, err := RuntimeStore(root).Write(NewRecord(addr, "key", "token", addr))
	require.NoError(t, err)

	_, err = EnsureWeb(t.Context())
	code, _ := ProblemCode(err)
	require.Equal(t, "vault_upgrade_failed", code)

	// The verified TCP connection must stay open across retries. Its idle
	// read prevents synctest's clock from advancing.
	ready, err := EnsureWeb(t.Context())
	require.NoError(t, err)
	require.NoError(t, ready.Close())
	assert.Equal(t, int32(4), probes.Load())
}

func TestEnsureWebReplacesWebIncapableDaemon(t *testing.T) {
	root, rec := startUnresponsiveRuntime(t)
	result, err := ensureDaemonWithOptions(t.Context(), root, false,
		func(_ context.Context, _ string, _ bool) (kitdaemon.RuntimeRecord, error) {
			assert.False(t, kitdaemon.ProcessAlive(rec.PID))
			return NewRecord("127.0.0.1:2", "new-key", "new-token", "127.0.0.1:3"), nil
		}, webDiscoverOptions())
	require.NoError(t, err)
	require.NotNil(t, result.Replaced)
	assert.Equal(t, rec.PID, result.Replaced.PID)
	assert.Equal(t, "127.0.0.1:3", result.Record.Metadata[metaWebAddress])
}

// TestEnsureStopsPinglessRuntimeBeforeReplacement models both a daemon whose
// listener closed during job draining and a startup that published its record
// before answering. Public ping fields cannot authenticate a rebound port, so
// Ensure signals only the verified PID and starts replacement after it exits.
func TestEnsureStopsPinglessRuntimeBeforeReplacement(t *testing.T) {
	root, rec := startUnresponsiveRuntime(t)
	rec.Metadata[MetaExplicitStart] = "true"
	_, err := RuntimeStore(root).Write(rec)
	require.NoError(t, err)
	canonicalRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	started := false
	result, err := ensureDaemon(t.Context(), root, false,
		func(_ context.Context, gotRoot string, persistent bool) (kitdaemon.RuntimeRecord, error) {
			started = true
			assert.False(t, persistent, "a draining owner contributes no explicit launch intent")
			assert.Equal(t, canonicalRoot, gotRoot)
			assert.False(t, kitdaemon.ProcessAlive(rec.PID),
				"replacement must wait for the recorded owner to exit")
			return NewRecord("127.0.0.1:2", "new-key", "new-token", ""), nil
		})
	require.NoError(t, err)
	assert.True(t, started)
	require.NotNil(t, result.Replaced)
	assert.Equal(t, rec.PID, result.Replaced.PID)
}

func TestEnsureRejectsForgedPingWithoutSendingRuntimeSecrets(t *testing.T) {
	root, rec := startUnresponsiveRuntime(t)
	var leaked atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "" ||
			r.Header.Get("X-Docbank-Daemon-Token") != "" {
			leaked.Store(true)
		}
		switch r.URL.Path {
		case kitdaemon.DefaultPingPath:
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, kitdaemon.PingInfo{
				OK: true, Service: Service, Version: version.Version, PID: rec.PID,
			})

		case config.DaemonChallengePath:
			_ = json.MarshalWrite(w, map[string]string{"proof": "forged"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	rec.Address = strings.TrimPrefix(ts.URL, "http://")
	_, err := RuntimeStore(root).Write(rec)
	require.NoError(t, err)

	result, err := ensureDaemon(t.Context(), root, false,
		func(_ context.Context, _ string, _ bool) (kitdaemon.RuntimeRecord, error) {
			assert.False(t, kitdaemon.ProcessAlive(rec.PID))
			return NewRecord("127.0.0.1:2", "new-key", "new-token", ""), nil
		})
	require.NoError(t, err)
	require.NotNil(t, result.Replaced)
	assert.Equal(t, rec.PID, result.Replaced.PID)
	assert.False(t, leaked.Load(), "forged endpoint must receive no runtime secret")
}

func challengeResponse(t *testing.T, r *http.Request, token string) []byte {
	t.Helper()
	assert.Empty(t, r.Header.Get("X-Api-Key"))
	assert.Empty(t, r.Header.Get("X-Docbank-Daemon-Token"))
	nonce, err := hex.DecodeString(r.URL.Query().Get("nonce"))
	if err != nil {
		t.Errorf("decoding challenge nonce: %v", err)
		return nil
	}
	body, err := json.Marshal(map[string]string{"proof": config.DaemonAuthProof(token, nonce)})
	if err != nil {
		t.Errorf("encoding challenge response: %v", err)
		return nil
	}
	return body
}

type delayedProofWriteConn struct {
	net.Conn

	afterFirstWrite func()
	first           atomic.Bool
}

func (c *delayedProofWriteConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		return n, fmt.Errorf("writing proof request: %w", err)
	}
	if !c.first.Swap(true) {
		c.afterFirstWrite()
	}
	return n, nil
}

func TestProvenClientDelayedChallengeWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const token = "synthetic-proof-token"
		clientConn, serverConn := net.Pipe()
		challengeRead := make(chan struct{})
		respond := func(body []byte, headers string) bool {
			_, err := fmt.Fprintf(serverConn, "HTTP/1.1 200 OK\r\n%sContent-Type: application/json\r\n"+
				"Content-Length: %d\r\n\r\n%s", headers, len(body), body)
			if err != nil {
				t.Errorf("writing daemon response: %v", err)
			}
			return err == nil
		}
		go func() {
			defer func() { _ = serverConn.Close() }()
			reader := bufio.NewReader(serverConn)
			req, err := http.ReadRequest(reader)
			if err != nil {
				t.Errorf("reading challenge request: %v", err)
				return
			}
			close(challengeRead)
			if !respond(challengeResponse(t, req, token), "") {
				return
			}
			req, err = http.ReadRequest(reader)
			if err != nil {
				t.Errorf("reading health request: %v", err)
				return
			}
			assert.Equal(t, "synthetic-api-key", req.Header.Get("X-Api-Key"))
			respond([]byte(`{"status":"ok"}`), "Connection: close\r\n")
		}()
		rec := NewRecord("127.0.0.1:1", "synthetic-api-key", token, "")
		conn := &delayedProofWriteConn{Conn: clientConn, afterFirstWrite: func() {
			<-challengeRead
			// Finish the challenge write after net/http's 50 ms wait for write completion.
			time.Sleep(100 * time.Millisecond)
		}}
		c, err := newProvenClientForDial(t.Context(), rec, func(context.Context, string, string) (net.Conn, error) {
			return conn, nil
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, c.Close()) }()
		_, err = c.API().Health(t.Context())
		require.NoError(t, err)
		_, err = c.API().Health(t.Context())
		require.ErrorContains(t, err, "proven daemon connection is closed; refusing to redial")
	})
}

// MCP pages vault changes over one proven socket, so a finished change read
// must leave it reusable even when the chunk terminator trails the result.
func TestProvenClientReusedAfterChangePage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const token = "synthetic-change-page-token"
		const head = "synthetic-change-head"
		clientConn, serverConn := net.Pipe()
		go func() {
			defer func() { _ = serverConn.Close() }()
			reader := bufio.NewReader(serverConn)
			req, err := http.ReadRequest(reader)
			if err != nil {
				t.Errorf("reading challenge request: %v", err)
				return
			}
			body := challengeResponse(t, req, token)
			if _, err := fmt.Fprintf(serverConn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"+
				"Content-Length: %d\r\n\r\n%s", len(body), body); err != nil {
				t.Errorf("writing challenge response: %v", err)
				return
			}
			for page := range 2 {
				// The second page arrives only if the first left the socket open.
				if req, err = http.ReadRequest(reader); err != nil {
					return
				}
				assert.Equal(t, "/api/v1/changes", req.URL.Path)
				record := `{"type":"result","cursor":"` + head + `"}` + "\n"
				if _, err := fmt.Fprintf(serverConn, "HTTP/1.1 200 OK\r\nContent-Type: application/x-ndjson\r\n"+
					"Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(record), record); err != nil {
					t.Errorf("writing page %d result: %v", page, err)
					return
				}
				// The daemon flushes each record and ends the stream in a later write.
				time.Sleep(time.Second)
				if _, err := io.WriteString(serverConn, "0\r\n\r\n"); err != nil {
					return
				}
			}
		}()
		rec := NewRecord("127.0.0.1:1", "synthetic-api-key", token, "")
		c, err := newProvenClientForDial(t.Context(), rec, func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, c.Close()) }()
		limit := int64(500)
		for range 2 {
			cursor, err := c.WatchChanges(t.Context(), "synthetic-cursor", false, &limit, nil)
			require.NoError(t, err)
			require.Equal(t, head, cursor)
		}
	})
}

func TestProvenClientCloseBeforeFirstRequest(t *testing.T) {
	const token = "synthetic-proof-token"
	closed := make(chan struct{}, 1)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != config.DaemonChallengePath {
			return
		}
		_, _ = w.Write(challengeResponse(t, r, token))
	}))
	ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	ts.Start()
	t.Cleanup(ts.Close)
	rec := NewRecord(strings.TrimPrefix(ts.URL, "http://"), "synthetic-api-key", token, "")
	c, err := NewProvenClientFor(t.Context(), rec)
	require.NoError(t, err)
	require.NoError(t, c.Close())
	select {
	case <-closed:
	case <-time.After(time.Second):
		stacktest.Dump(t)
		t.Fatal("Close did not release the pending proven socket")
	}
	require.NoError(t, c.Close())
}

func TestProvenClientRejectsIncompleteProofHandoff(t *testing.T) {
	for _, scenario := range []string{
		"forged", "oversized body", "oversized headers", "truncated", "close", "leftover",
		"redirect", "canceled", "deadline", "proof timeout",
	} {
		t.Run(scenario, func(t *testing.T) {
			const token = "synthetic-proof-token"
			var requests atomic.Int64
			timeout := probeOptions().Timeout
			switch scenario {
			case "deadline":
				timeout = 100 * time.Millisecond
			case "proof timeout":
				timeout = 2 * probeOptions().Timeout
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				body := challengeResponse(t, r, token)
				switch scenario {
				case "forged":
					body = []byte(`{"proof":"forged"}`)
				case "oversized body":
					body = append(body, []byte(strings.Repeat(" ", proofBodyLimit))...)
				case "oversized headers":
					w.Header().Set("X-Proof-Padding", strings.Repeat("x", proofResponseLimit))
				case "truncated":
					w.Header().Set("Content-Length", strconv.Itoa(len(body)+1))
				case "close":
					w.Header().Set("Connection", "close")
				case "leftover":
					hijacker, ok := w.(http.Hijacker)
					if !assert.True(t, ok) {
						return
					}
					conn, buffered, err := hijacker.Hijack()
					if !assert.NoError(t, err) {
						return
					}
					defer func() { _ = conn.Close() }()
					_, _ = fmt.Fprintf(buffered, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%sleftover", len(body), body)
					assert.NoError(t, buffered.Flush())
					return
				case "redirect":
					http.Redirect(w, r, "/other", http.StatusFound)
					return
				case "canceled":
					cancel()
					return
				case "deadline", "proof timeout":
					<-r.Context().Done()
					return
				}
				_, _ = w.Write(body)
			}))
			t.Cleanup(ts.Close)
			rec := NewRecord(strings.TrimPrefix(ts.URL, "http://"), "synthetic-api-key", token, "")
			c, err := NewProvenClientFor(ctx, rec)
			require.Error(t, err)
			require.Nil(t, c)
			switch scenario {
			case "canceled":
				require.ErrorIs(t, err, context.Canceled)
			case "deadline":
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case "proof timeout":
				require.ErrorIs(t, err, errOwnershipProofTimeout)
				require.NotErrorIs(t, err, context.DeadlineExceeded,
					"the TUI retries an internal proof timeout but not caller deadlines")
			case "forged":
				require.ErrorContains(t, err, "daemon endpoint failed ownership proof")
			case "close":
				require.ErrorContains(t, err, "daemon ownership response closes its connection")
			default:
				require.ErrorIs(t, err, errOwnershipChallenge)
			}
			assert.Equal(t, int64(1), requests.Load(), "failed proof must not send another request")
		})
	}
}

func TestStopSignalsPinglessDaemonWithoutSendingSecrets(t *testing.T) {
	root, rec := startUnresponsiveRuntime(t)
	rec.Metadata[MetaExplicitStart] = "true"
	_, err := RuntimeStore(root).Write(rec)
	require.NoError(t, err)
	stopped, err := Stop(t.Context(), root)
	require.NoError(t, err)
	require.NotNil(t, stopped, "the live runtime PID must be recognized as stopping")
	assert.Equal(t, rec.PID, stopped.PID)
	assert.False(t, Explicit(*stopped), "a draining owner contributes no explicit launch intent")
	assert.False(t, kitdaemon.ProcessAlive(rec.PID))
}

func TestShutdownHTTPRejectionUsesProcessStop(t *testing.T) {
	_, rec := startUnresponsiveRuntime(t)
	rec.Metadata[metaShutdownToken] = "rejected-token"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == config.DaemonChallengePath {
			nonce, err := hex.DecodeString(r.URL.Query().Get("nonce"))
			if err != nil {
				http.Error(w, "bad nonce", http.StatusBadRequest)
				return
			}
			_ = json.MarshalWrite(w, map[string]string{
				"proof": config.DaemonAuthProof(rec.Metadata[metaShutdownToken], nonce),
			})

			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"title":"Unauthorized","status":401,"code":"unauthorized"}`))
	}))
	t.Cleanup(ts.Close)
	rec.Address = strings.TrimPrefix(ts.URL, "http://")

	waits := recordProcessExitWaits(t)
	require.NoError(t, stopRecord(t.Context(), rec))
	assert.False(t, kitdaemon.ProcessAlive(rec.PID))
	if runtime.GOOS == "windows" {
		assert.Equal(t, []time.Duration{GracefulExitTimeout, ForcedExitTimeout}, waits.list(),
			"Windows must preserve graceful draining before native termination")
	} else {
		assert.Equal(t, []time.Duration{GracefulExitTimeout}, waits.list(),
			"a definitive rejection must take the graceful process-signal path, and SIGTERM stops the process")
	}
}

func TestStopMissingDaemonDoesNotCreateVault(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	stopped, err := Stop(t.Context(), root)
	require.NoError(t, err)
	assert.Nil(t, stopped)
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestRunningMissingDaemonDoesNotCreateVault(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	t.Setenv("DOCBANK_HOME", root)
	c, ok, err := Running(t.Context())
	require.NoError(t, err)
	assert.Nil(t, c)
	assert.False(t, ok)
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func startUnresponsiveRuntime(t *testing.T) (string, kitdaemon.RuntimeRecord) {
	t.Helper()
	// The exact current test executable is intentional: the selected helper
	// provides a portable child PID on Unix and Windows without a shell.
	//nolint:gosec // os.Args[0] is not user-controlled command text in this test.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUnresponsiveDaemonHelper$")
	cmd.Env = append(os.Environ(), "DOCBANK_UNRESPONSIVE_HELPER=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stdin.Close() })
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("helper process did not exit")
		}
	})

	// The helper prints once it runs, so its process identity is readable.
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, unresponsiveHelperReady+"\n", line)
	identity, ok := kitdaemon.ReadProcessIdentity(cmd.Process.Pid)
	require.True(t, ok)
	// Stopping it never waits out a real Windows grace window.
	recordProcessExitWaits(t)

	root := t.TempDir()
	rec := kitdaemon.NewRuntimeRecord(Service, version.Version, kitdaemon.Endpoint{
		Network: kitdaemon.NetworkTCP, Address: "127.0.0.1:1",
	})
	rec.PID = cmd.Process.Pid
	rec.ProcessIdentity = ""
	rec.ProcessIdentityV2 = identity
	rec.Metadata = map[string]string{
		metaAPIKey: "key", metaProtocolVersion: daemonProtocolVersion,
		metaShutdownToken: "token",
	}
	_, err = RuntimeStore(root).Write(rec)
	require.NoError(t, err)
	return root, rec
}

const unresponsiveHelperReady = "unresponsive-helper-ready"

// TestUnresponsiveDaemonHelper stands in for an unresponsive daemon. It runs
// until a signal or the test kills it.
func TestUnresponsiveDaemonHelper(_ *testing.T) {
	if os.Getenv("DOCBANK_UNRESPONSIVE_HELPER") != "1" {
		return
	}
	fmt.Println(unresponsiveHelperReady)
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestWaitDeadWaitsOutItsBudgetForALiveProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		dead, err := waitDead(t.Context(), kitdaemon.RuntimeRecord{PID: os.Getpid()}, GracefulExitTimeout)
		require.NoError(t, err)
		assert.False(t, dead, "this test process is still running")
		assert.Equal(t, GracefulExitTimeout, time.Since(started))

		started = time.Now()
		dead, err = waitDead(t.Context(), kitdaemon.RuntimeRecord{PID: 0}, GracefulExitTimeout)
		require.NoError(t, err)
		assert.True(t, dead)
		assert.Zero(t, time.Since(started), "an exited process ends the wait at once")
	})
}

func TestRestartChangesVersion(t *testing.T) {
	testRestartReplacesDaemon(t, "different", daemonProtocolVersion)
}

func TestRestartChangesProtocol(t *testing.T) {
	testRestartReplacesDaemon(t, version.Version, "148")
}

func testRestartReplacesDaemon(t *testing.T, daemonVersion, protocol string) {
	t.Helper()
	root, rec := startUnresponsiveRuntime(t)
	rec.Version = daemonVersion
	rec.Metadata[metaProtocolVersion] = protocol
	rec.Metadata[MetaRestartInPlace] = "true"
	server := daemonTestServer(t, rec, rec.Version, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/shutdown" {
			http.NotFound(w, r)
			return
		}
		assert.False(t, r.URL.Query().Has("restart"), "an incompatible daemon must shut down without restarting in place")
		w.WriteHeader(http.StatusAccepted)
		process, err := os.FindProcess(rec.PID)
		if assert.NoError(t, err) {
			assert.NoError(t, process.Kill())
		}
	})
	rec.Address = strings.TrimPrefix(server.URL, "http://")
	_, err := RuntimeStore(root).Write(rec)
	require.NoError(t, err)
	started := false
	_, running, err := restart(t.Context(), root, false, func(ctx context.Context, root string) (*kitdaemon.RuntimeRecord, error) { return stop(ctx, root, true) }, func(context.Context, string, bool) (kitdaemon.RuntimeRecord, error) {
		started = true
		require.False(t, kitdaemon.ProcessAlive(rec.PID))
		return kitdaemon.RuntimeRecord{}, nil
	})
	require.NoError(t, err)
	require.True(t, running && started)
}

func TestRestartDetectsExit(t *testing.T) {
	root, rec := startUnresponsiveRuntime(t)
	require.NoError(t, signalStopRecord(t.Context(), rec))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := waitForRestart(ctx, root, rec)
	require.ErrorContains(t, err, "daemon exited during restart")
}

func TestRestartPreservesLifetime(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(strconv.FormatBool(explicit), func(t *testing.T) {
			root := t.TempDir()
			assertLocked := func() {
				t.Helper()
				if !explicit {
					return
				}
				lock, err := (home.Layout{Root: root}).TryLockLaunch()
				if lock != nil {
					_ = lock.Release()
				}
				require.ErrorIs(t, err, home.ErrVaultLocked, "a racing autostart must wait throughout stop/start")
			}
			_, wasRunning, err := restart(t.Context(), root, false,
				func(context.Context, string) (*kitdaemon.RuntimeRecord, error) {
					assertLocked()
					return &kitdaemon.RuntimeRecord{Metadata: map[string]string{MetaExplicitStart: strconv.FormatBool(explicit)}}, nil
				},
				func(_ context.Context, _ string, persistent bool) (kitdaemon.RuntimeRecord, error) {
					assertLocked()
					assert.Equal(t, explicit, persistent, "restarting a daemon keeps its lifetime")
					return kitdaemon.RuntimeRecord{}, nil
				})
			require.NoError(t, err)
			assert.True(t, wasRunning)
		})
	}
}

func TestFindOwnershipChallengeFailureModes(t *testing.T) {
	const token = "synthetic-proof-token"

	writeLiveRecord := func(t *testing.T, serverURL string) string {
		t.Helper()
		root := t.TempDir()
		rec := NewRecord(strings.TrimPrefix(serverURL, "http://"), "synthetic-api-key", token, "")
		_, err := RuntimeStore(root).Write(rec)
		require.NoError(t, err)
		return root
	}

	writePing := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, kitdaemon.PingInfo{
			OK: true, Service: Service, Version: version.Version, PID: os.Getpid(),
		})
	}

	t.Run("closes challenge connection", func(t *testing.T) {
		var sawClose atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case kitdaemon.DefaultPingPath:
				writePing(w)
			case config.DaemonChallengePath:
				sawClose.Store(r.Close)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(challengeResponse(t, r, token))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		root := writeLiveRecord(t, server.URL)

		_, _, ok, err := Find(t.Context(), root)
		require.NoError(t, err)
		require.True(t, ok)
		assert.True(t, sawClose.Load(), "discovery challenge must not leave an idle keep-alive socket")
	})

	t.Run("transport drop reports unreachable", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case kitdaemon.DefaultPingPath:
				writePing(w)
			case config.DaemonChallengePath:
				hijacker, ok := w.(http.Hijacker)
				if !assert.True(t, ok) {
					return
				}
				conn, _, err := hijacker.Hijack()
				if !assert.NoError(t, err) {
					return
				}
				_ = conn.Close()
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		root := writeLiveRecord(t, server.URL)

		_, _, ok, err := Find(t.Context(), root)
		assert.False(t, ok)
		require.ErrorIs(t, err, kitdaemon.ErrDaemonUnreachable)
	})

	t.Run("caller cancellation propagates", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case kitdaemon.DefaultPingPath:
				writePing(w)
			case config.DaemonChallengePath:
				cancel()
				<-r.Context().Done()
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		root := writeLiveRecord(t, server.URL)

		_, _, ok, err := Find(ctx, root)
		assert.False(t, ok)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("forged proof stays rejected without unreachable error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case kitdaemon.DefaultPingPath:
				writePing(w)
			case config.DaemonChallengePath:
				w.Header().Set("Content-Type", "application/json")
				_ = json.MarshalWrite(w, map[string]string{"proof": "forged"})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		root := writeLiveRecord(t, server.URL)

		_, _, ok, err := Find(t.Context(), root)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("truncated body after 200 headers reports unreachable", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case kitdaemon.DefaultPingPath:
				writePing(w)
			case config.DaemonChallengePath:
				hijacker, ok := w.(http.Hijacker)
				if !assert.True(t, ok) {
					return
				}
				conn, _, err := hijacker.Hijack()
				if !assert.NoError(t, err) {
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"+
					"Content-Length: 76\r\nConnection: close\r\n\r\n{\"proof\":\"abc")
				_ = conn.Close()
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		root := writeLiveRecord(t, server.URL)

		_, _, ok, err := Find(t.Context(), root)
		assert.False(t, ok)
		require.ErrorIs(t, err, kitdaemon.ErrDaemonUnreachable)
	})

	t.Run("malformed JSON body stays rejected without unreachable error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case kitdaemon.DefaultPingPath:
				writePing(w)
			case config.DaemonChallengePath:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, "not-json")
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		root := writeLiveRecord(t, server.URL)

		_, _, ok, err := Find(t.Context(), root)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("non-200 status stays rejected without unreachable error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case kitdaemon.DefaultPingPath:
				writePing(w)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		root := writeLiveRecord(t, server.URL)

		_, _, ok, err := Find(t.Context(), root)
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

func TestProveEndpointOwnershipTimeouts(t *testing.T) {
	const token = "synthetic-proof-token"

	dialPipe := func(conn net.Conn) *http.Client {
		return &http.Client{
			Transport: &http.Transport{
				Proxy:             nil,
				DisableKeepAlives: true,
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					return conn, nil
				},
			},
		}
	}
	rec := NewRecord("127.0.0.1:1", "synthetic-api-key", token, "")

	t.Run("header stall past probe budget reports unreachable timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = serverConn.Close() }()
				if _, readErr := http.ReadRequest(bufio.NewReader(serverConn)); readErr != nil {
					t.Errorf("reading challenge request: %v", readErr)
					return
				}
				_, _ = io.Copy(io.Discard, serverConn)
			}()
			owned, err := proveEndpointOwnershipWithClient(t.Context(), rec, dialPipe(clientConn))
			_ = clientConn.Close()
			<-done
			assert.False(t, owned)
			require.ErrorIs(t, err, kitdaemon.ErrDaemonUnreachable)
			require.ErrorIs(t, err, errOwnershipProofTimeout)
		})
	})

	t.Run("body stall past probe budget reports unreachable timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = serverConn.Close() }()
				req, readErr := http.ReadRequest(bufio.NewReader(serverConn))
				if readErr != nil {
					t.Errorf("reading challenge request: %v", readErr)
					return
				}
				body := challengeResponse(t, req, token)
				if _, writeErr := fmt.Fprintf(serverConn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"+
					"Content-Length: %d\r\nConnection: close\r\n\r\n", len(body)); writeErr != nil {
					t.Errorf("writing challenge headers: %v", writeErr)
					return
				}
				_, _ = io.Copy(io.Discard, serverConn)
			}()
			owned, err := proveEndpointOwnershipWithClient(t.Context(), rec, dialPipe(clientConn))
			_ = clientConn.Close()
			<-done
			assert.False(t, owned)
			require.ErrorIs(t, err, kitdaemon.ErrDaemonUnreachable)
			require.ErrorIs(t, err, errOwnershipProofTimeout)
		})
	})
}
