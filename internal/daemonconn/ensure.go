package daemonconn

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	clientruntime "github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/corestore"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/selfupdate"
	"golang.org/x/mod/semver"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/version"
)

const (
	daemonStartProblemPrefix            = "DOCBANK_DAEMON_START_PROBLEM="
	daemonStartProblemVaultLocked       = "vault_locked"
	daemonStartProblemConfigInvalid     = "config_invalid"
	daemonStartProblemDevelopmentSchema = "development_schema"
	daemonStartProblemPortInUse         = "port_in_use"
	daemonStartProblemDatabaseDamaged   = "database_damaged"
)

// ErrDaemonConfigInvalid marks a configuration rejected during daemon startup.
var ErrDaemonConfigInvalid = errors.New("daemon config invalid")

// ErrDaemonPortInUse marks a daemon start that found a port it needs taken.
var ErrDaemonPortInUse = errors.New("daemon port already in use")

// ErrDaemonDatabaseDamaged marks a daemon start that found a damaged database.
var ErrDaemonDatabaseDamaged = errors.New("daemon database is damaged")

// ErrTransientDaemonAcquisition marks a daemon that disappeared after
// discovery but before its ownership-proven client was ready. A caller may
// safely repeat the complete discovery/start/proof sequence.
var ErrTransientDaemonAcquisition = errors.New("daemon acquisition was interrupted")

var (
	errOwnershipProofTimeout = errors.New("daemon ownership proof timed out")
	errOwnershipChallenge    = errors.New("daemon ownership challenge failed")
)

const (
	proofResponseLimit = 64 << 10
	proofBodyLimit     = 4 << 10
)

type daemonStartError struct {
	message string
	cause   error
}

func (e *daemonStartError) Error() string { return e.message }
func (e *daemonStartError) Unwrap() error { return e.cause }

// WriteDaemonStartProblem records a machine-readable cause in the launcher's
// private bootstrap output. The detached child cannot return Go error identity
// across a process boundary, so the launcher restores the small stable subset
// needed by callers before it returns the human error.
func WriteDaemonStartProblem(w io.Writer, err error) error {
	var code string
	switch {
	case errors.Is(err, home.ErrVaultLocked):
		code = daemonStartProblemVaultLocked
	case errors.Is(err, ErrDaemonConfigInvalid):
		code = daemonStartProblemConfigInvalid
	case errors.Is(err, corestore.ErrUnsupportedDevelopmentSchema):
		code = daemonStartProblemDevelopmentSchema
	case isAddressInUse(err):
		code = daemonStartProblemPortInUse
	case isDatabaseDamaged(err):
		code = daemonStartProblemDatabaseDamaged
	default:
		return nil
	}
	if _, err := fmt.Fprintln(w, daemonStartProblemPrefix+code); err != nil {
		return fmt.Errorf("writing daemon startup problem: %w", err)
	}
	return nil
}

// isDatabaseDamaged matches SQLite's own messages for SQLITE_NOTADB and
// SQLITE_CORRUPT, which both drivers report unchanged. Only the innermost
// errors count, because a wrapper can quote a file name.
func isDatabaseDamaged(err error) bool {
	if many, ok := errors.AsType[interface {
		error
		Unwrap() []error
	}](err); ok {
		return slices.ContainsFunc(many.Unwrap(), isDatabaseDamaged)
	}
	for inner := errors.Unwrap(err); inner != nil; inner = errors.Unwrap(err) {
		err = inner
	}
	message := err.Error()
	return strings.Contains(message, "file is not a database") ||
		strings.Contains(message, "database disk image is malformed") ||
		strings.Contains(message, "malformed database schema")
}

func probeOptions() kitdaemon.ProbeOptions {
	return kitdaemon.ProbeOptions{ExpectedService: Service, Timeout: 2 * time.Second}
}

func discoverOptions(requireVersion bool) kitdaemon.DiscoverOptions {
	return kitdaemon.DiscoverOptions{
		Probe:           probeOptions(),
		RequirePIDAlive: true,
		Accept: func(rec kitdaemon.RuntimeRecord, info kitdaemon.PingInfo) bool {
			if !requireVersion {
				return true
			}
			// Version strings cannot distinguish incompatible dev builds. The
			// runtime protocol revision covers the HTTP/runtime-record contract,
			// while the key check also rejects pre-key daemons. Ensure replaces
			// any incompatible daemon before handing a client to a data command.
			return info.Version == version.Version &&
				rec.Metadata[metaProtocolVersion] == daemonProtocolVersion &&
				rec.Metadata[metaAPIKey] != ""
		},
	}
}

func webDiscoverOptions() kitdaemon.DiscoverOptions {
	opts := discoverOptions(true)
	accept := opts.Accept
	opts.Accept = func(rec kitdaemon.RuntimeRecord, info kitdaemon.PingInfo) bool {
		return accept(rec, info) && validWebAddress(rec.Metadata[metaWebAddress])
	}
	return opts
}

// Find reports the live, responding docbank daemon (any version): daemon
// discovery for status/stop. NEVER auto-starts.
func Find(ctx context.Context, root string) (kitdaemon.RuntimeRecord, kitdaemon.PingInfo, bool, error) {
	rec, info, ok, err := discover(ctx, root, false)
	if err != nil {
		return rec, info, ok, fmt.Errorf("discovering daemon: %w", err)
	}
	return rec, info, ok, nil
}

// NewProvenClientFor authenticates with the key the daemon itself published in
// its runtime record (configured or ephemeral) rather than re-reading
// config.toml. Before the key can cross the socket, the endpoint must prove it
// owns that private record, and every later request stays on the proven socket.
func NewProvenClientFor(ctx context.Context, rec kitdaemon.RuntimeRecord) (*Connection, error) {
	return newProvenClientForDial(ctx, rec, (&net.Dialer{}).DialContext)
}

func newProvenClientForDial(
	ctx context.Context,
	rec kitdaemon.RuntimeRecord,
	dial func(context.Context, string, string) (net.Conn, error),
) (*Connection, error) {
	probeCtx, cancel := context.WithTimeoutCause(ctx, probeOptions().Timeout, errOwnershipProofTimeout)
	defer cancel()
	conn, err := dial(probeCtx, kitdaemon.NetworkTCP, rec.Address)
	if err != nil {
		return nil, fmt.Errorf("dialing daemon for ownership proof: %w", err)
	}
	ready := false
	defer func() {
		if !ready {
			_ = conn.Close()
		}
	}()
	stop := context.AfterFunc(probeCtx, func() { _ = conn.Close() })
	defer stop()
	hc := &http.Client{
		Transport: proofTransport{conn: conn},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("daemon requests must not redirect")
		},
	}
	owned, proofErr := proveOwnershipWithClient(probeCtx, rec, hc)
	if !stop() || probeCtx.Err() != nil {
		return nil, fmt.Errorf("proving daemon ownership: %w", context.Cause(probeCtx))
	}
	if proofErr != nil {
		return nil, proofErr
	}
	if !owned {
		return nil, errors.New("daemon endpoint failed ownership proof")
	}
	dialer := &singleConnDialer{conn: conn}
	hc.Transport = &provenTransport{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			MaxConnsPerHost:     1,
			MaxIdleConnsPerHost: 1,
		},
		dialer: dialer,
	}
	c := New("http://"+rec.Address, rec.Metadata[metaAPIKey])
	c.hc = hc
	c.pinned = &pinnedDaemon{record: rec}
	ready = true
	return c, nil
}

// pinnedDaemon is the runtime record whose ownership a connection proved.
type pinnedDaemon struct{ record kitdaemon.RuntimeRecord }

// NewInProcess keeps API requests and independent transfers on the daemon's
// in-memory listener. The URL supplies the HTTP authority only.
func NewInProcess(baseURL, apiKey string, dial func(context.Context, string, string) (net.Conn, error)) *Connection {
	c := New(baseURL, apiKey)
	c.hc.Transport = &inProcessTransport{&http.Transport{DialContext: dial}}
	c.hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

type inProcessTransport struct{ *http.Transport }

// errTransferTransport reports a process whose default HTTP transport was replaced.
var errTransferTransport = errors.New("default HTTP transport cannot be cloned")

// TransferConnection returns a connection to the same daemon for one long
// transfer, so a slow body cannot occupy this connection's socket. A proven
// connection repeats the ownership proof against its pinned runtime record and
// fails rather than reaching a different listener. The caller owns and must
// close the result; the receiver is never reused or closed.
func (c *Connection) TransferConnection(ctx context.Context) (*Connection, error) {
	if c.pinned != nil {
		return NewProvenClientFor(ctx, c.pinned.record)
	}
	if transport, ok := c.hc.Transport.(*inProcessTransport); ok {
		return NewInProcess(c.base, c.key, transport.DialContext), nil
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errTransferTransport
	}
	return &Connection{base: c.base, key: c.key, hc: &http.Client{Transport: transport.Clone()}}, nil
}

// errInvalidProofResponse marks a proof response that broke the exchange's
// framing rules, as opposed to an I/O failure that a fresh socket may avoid.
var errInvalidProofResponse = errors.New("daemon ownership response")

// proofTransport finishes the credential-free exchange before handing its socket away.
type proofTransport struct{ conn net.Conn }

func (t proofTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Write(t.conn); err != nil {
		return nil, fmt.Errorf("writing daemon ownership challenge: %w", err)
	}
	reader := bufio.NewReader(io.LimitReader(t.conn, proofResponseLimit))
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		if !proofIOFailure(err) {
			return nil, fmt.Errorf("%w is not valid HTTP: %w", errInvalidProofResponse, err)
		}
		return nil, fmt.Errorf("reading daemon ownership response: %w", err)
	}
	// A closing error response still reports its status, so a caller can tell
	// a temporary outage from a refusal. Only a successful proof must leave
	// the socket open for the requests that follow it.
	succeeded := resp.StatusCode >= 200 && resp.StatusCode <= 299
	if resp.Close && succeeded {
		return nil, fmt.Errorf("%w closes its connection", errInvalidProofResponse)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, proofBodyLimit+1))
	if err != nil {
		return nil, fmt.Errorf("reading daemon ownership body: %w", err)
	}
	if len(body) > proofBodyLimit || (succeeded && reader.Buffered() != 0) {
		return nil, fmt.Errorf("%w exceeds its framing bounds", errInvalidProofResponse)
	}
	if err := resp.Body.Close(); err != nil {
		return nil, fmt.Errorf("closing daemon ownership body: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// proofIOFailure reports whether reading a proof response failed in the
// connection itself, which a fresh socket may avoid, rather than because the
// endpoint answered with something that is not HTTP.
func proofIOFailure(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	_, isNetErr := errors.AsType[net.Error](err)
	return isNetErr
}

// singleConnDialer gives the HTTP transport exactly the socket that completed
// ownership proof. If that connection closes, requests fail rather than
// reconnecting to a process that captured the loopback port.
type singleConnDialer struct {
	mu   sync.Mutex
	conn net.Conn
}

func (d *singleConnDialer) close() {
	d.mu.Lock()
	conn := d.conn
	d.conn = nil
	d.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

type provenTransport struct {
	*http.Transport

	dialer *singleConnDialer
}

func (t *provenTransport) CloseIdleConnections() {
	t.dialer.close()
	t.Transport.CloseIdleConnections()
}

func (d *singleConnDialer) DialContext(
	_ context.Context, _, _ string,
) (net.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn == nil {
		return nil, errors.New("proven daemon connection is closed; refusing to redial")
	}
	conn := d.conn
	d.conn = nil
	return conn, nil
}

// WithLaunchLock serializes daemon auto-start with update's stop/install/
// restart window. Acquisition waits until the caller's context expires because
// an update may legitimately hold the per-user lock beyond startup's readiness
// timeout. Callers should re-run discovery inside fn before spawning.
func WithLaunchLock(ctx context.Context, root string, fn func() error) error {
	for {
		launch, err := (home.Layout{Root: root}).TryLockLaunch()
		if err == nil {
			defer func() { _ = launch.Release() }()
			return fn()
		}
		if !errors.Is(err, home.ErrVaultLocked) {
			return fmt.Errorf("acquiring daemon launch lock: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("acquiring daemon launch lock: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Ensure returns a client for a version- and protocol-matched daemon,
// starting (and if needed, replacing an incompatible) one. CLI commands call
// this.
func Ensure(ctx context.Context) (*Connection, error) {
	c, err := EnsureStartup(ctx)
	if err != nil {
		return nil, err
	}
	return c.WaitForVault(ctx, os.Stderr)
}

// WaitForVault probes readiness without replaying work and closes c on failure.
func (c *Connection) WaitForVault(ctx context.Context, out io.Writer) (*Connection, error) {
	waiting := false
	for {
		_, err := c.API().VaultIdentity(ctx)
		if err == nil {
			return c, nil
		}
		if code, _ := ProblemCode(err); code != api.ProblemVaultUpgrading {
			_ = c.Close()
			if ctx.Err() == nil && waiting {
				return nil, fmt.Errorf("the vault upgrade did not finish; check the daemon logs for the cause: %w", err)
			}
			return nil, err
		}
		if !waiting {
			_, _ = fmt.Fprintln(out, "Waiting for the vault upgrade to finish…")
			waiting = true
		}
		select {
		case <-ctx.Done():
			_ = c.Close()
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// EnsureStartup connects even during an upgrade so jobs can report progress.
func EnsureStartup(ctx context.Context) (*Connection, error) {
	layout, err := home.Resolve()
	if err != nil {
		return nil, err
	}
	res, err := EnsureDaemon(ctx, layout.Root, false)
	if err != nil {
		return nil, err
	}
	c, err := NewProvenClientFor(ctx, res.Record)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTransientDaemonAcquisition, err)
	}
	return c, nil
}

// Running returns a proven client for an already-running compatible daemon.
func Running(ctx context.Context) (*Connection, bool, error) {
	layout, err := home.Resolve()
	if err != nil {
		return nil, false, err
	}
	rec, _, ok, err := discoverWithOptions(ctx, layout.Root, discoverOptions(true))
	if err != nil || !ok {
		return nil, false, err
	}
	c, err := NewProvenClientFor(ctx, rec)
	return c, err == nil, err
}

// EnsureWeb returns an ownership-proven client for a daemon that is both
// protocol-compatible and serving the compiled web application. A
// fallback-only same-version daemon is replaced just like any other
// incompatible owner.
func EnsureWeb(ctx context.Context) (*Connection, error) {
	layout, err := home.Resolve()
	if err != nil {
		return nil, err
	}
	res, err := ensureDaemonWithOptions(ctx, layout.Root, false, Start, webDiscoverOptions())
	if err != nil {
		return nil, err
	}
	if !validWebAddress(res.Record.Metadata[metaWebAddress]) {
		return nil, errors.New("started daemon does not provide the compiled web application")
	}
	c, err := NewProvenClientFor(ctx, res.Record)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTransientDaemonAcquisition, err)
	}
	return c.WaitForVault(ctx, os.Stderr)
}

// EnsureDaemon converges the vault on exactly one version- and
// protocol-matched daemon: it returns the running daemon when it is compatible
// with this binary unchanged, and otherwise replaces it under the launch lock.
// `daemon start` and data commands' auto-start share this replacement policy.
func EnsureDaemon(ctx context.Context, root string, persistent bool) (EnsureResult, error) {
	return ensureDaemon(ctx, root, persistent, Start)
}

func ensureDaemon(
	ctx context.Context,
	root string,
	persistent bool,
	startFn func(context.Context, string, bool) (kitdaemon.RuntimeRecord, error),
) (EnsureResult, error) {
	return ensureDaemonWithOptions(ctx, root, persistent, startFn, discoverOptions(true))
}

// VersionOrderError reports why a running daemon was left in place.
type VersionOrderError struct {
	DaemonVersion string
	BinaryVersion string
	PID           int
}

func (e *VersionOrderError) Error() string {
	return fmt.Sprintf("running daemon %s (pid %d) is newer than this docbank %s; update this docbank binary", e.DaemonVersion, e.PID, e.BinaryVersion)
}

// replacementError protects newer releases while retaining replacement for source builds.
func replacementError(rec kitdaemon.RuntimeRecord) error {
	release := func(v string) bool {
		return semver.IsValid(v) && !selfupdate.IsDevBuildVersion(v) && !strings.HasSuffix(v, "-dirty")
	}
	if release(rec.Version) && release(version.Version) && selfupdate.IsNewer(rec.Version, version.Version) {
		return &VersionOrderError{DaemonVersion: rec.Version, BinaryVersion: version.Version, PID: rec.PID}
	}
	return nil
}

func ensureDaemonWithOptions(
	ctx context.Context,
	root string,
	persistent bool,
	startFn func(context.Context, string, bool) (kitdaemon.RuntimeRecord, error),
	opts kitdaemon.DiscoverOptions,
) (EnsureResult, error) {
	var res EnsureResult
	root, err := home.CanonicalRoot(root)
	if err != nil {
		return res, err
	}
	rec, _, ok, err := discoverWithOptions(ctx, root, opts)
	// An unreachable endpoint still needs the recorded-process replacement
	// path below. Other discovery failures must stop acquisition.
	if err != nil && !errors.Is(err, kitdaemon.ErrDaemonUnreachable) {
		return res, fmt.Errorf("discovering daemon: %w", err)
	}
	if ok {
		res.Record = rec
		return res, nil
	}

	// Serialize racing starters; re-check under the lock.
	err = WithLaunchLock(ctx, root, func() error {
		rec, _, ok, err = discoverWithOptions(ctx, root, opts)
		if err != nil && !errors.Is(err, kitdaemon.ErrDaemonUnreachable) {
			return fmt.Errorf("discovering daemon: %w", err)
		}
		if ok {
			res.Record = rec
			return nil
		}

		// Any live incompatible daemon blocks the vault lock: replace it.
		old, _, found, findErr := Find(ctx, root)
		if findErr != nil && !errors.Is(findErr, kitdaemon.ErrDaemonUnreachable) {
			return findErr
		}
		if found {
			if err := replacementError(old); err != nil {
				return err
			}
			if err := stopRecord(ctx, old); err != nil {
				return fmt.Errorf("stopping incompatible daemon (pid %d, %s): %w",
					old.PID, old.Version, err)
			}
			res.Replaced = &old
			persistent = persistent || Explicit(old)
		} else {
			// Shutdown closes the listener before background jobs finish. During
			// that window ping-based discovery returns no daemon even though the
			// verified runtime PID still owns the vault. Wait for that owner (and
			// only force it after the complete graceful budget) before spawning.
			stopping, live, liveErr := liveRuntimeRecord(root)
			if liveErr != nil {
				return liveErr
			}
			if live {
				if err := replacementError(stopping); err != nil {
					return err
				}
				// A pingless endpoint is not authenticated ownership evidence: once
				// the recorded listener closes, another local process can claim its
				// port and forge the public ping fields. Stop only the identity-checked
				// recorded PID, then replace it after exit; never send its API key to a
				// listener that appeared during this transition.
				if err := signalStopRecord(ctx, stopping); err != nil {
					return fmt.Errorf("stopping pingless daemon (pid %d): %w",
						stopping.PID, err)
				}
				res.Replaced = &stopping
			} else if vault, lock, lockErr := (home.Layout{Root: root}).OpenExistingAndLockExclusive(); lockErr == nil {
				if err := errors.Join(lock.Release(), vault.Close()); err != nil {
					return err
				}
			} else if errors.Is(lockErr, home.ErrVaultLocked) {
				return fmt.Errorf("%w; if you're in a sandbox, check for a daemon outside it", lockErr)
			} else if !errors.Is(lockErr, os.ErrNotExist) {
				return fmt.Errorf("checking vault ownership before daemon start: %w", lockErr)
			}
		}

		res.Record, err = startFn(ctx, root, persistent)
		res.Started = err == nil
		return err
	})
	return res, err
}

// Restart serializes stop and start with automatic launches. A persistent request
// or the stopped daemon's explicit intent keeps the replacement running.
func Restart(ctx context.Context, root string, persistent bool) (kitdaemon.RuntimeRecord, bool, error) {
	return restart(ctx, root, persistent, func(ctx context.Context, root string) (*kitdaemon.RuntimeRecord, error) {
		return stop(ctx, root, true)
	}, Start)
}

func restart(ctx context.Context, root string, persistent bool,
	stopFn func(context.Context, string) (*kitdaemon.RuntimeRecord, error),
	startFn func(context.Context, string, bool) (kitdaemon.RuntimeRecord, error),
) (rec kitdaemon.RuntimeRecord, wasRunning bool, err error) {
	err = WithLaunchLock(ctx, root, func() error {
		stopped, err := stopFn(ctx, root)
		if err != nil {
			return err
		}
		wasRunning = stopped != nil
		if wasRunning && stopped.Metadata[MetaRestartInPlace] == "true" {
			rec, err = waitForRestart(ctx, root, *stopped)
			return err
		}
		rec, err = startFn(ctx, root, persistent || (stopped != nil && Explicit(*stopped)))
		return err
	})
	return rec, wasRunning, err
}

// Start spawns a detached daemon and waits for a compatible ping.
func Start(ctx context.Context, root string, persistent bool) (kitdaemon.RuntimeRecord, error) {
	return start(ctx, root, true, persistent)
}

// StartAnyVersion spawns a detached daemon and waits for any docbank daemon.
// update uses this after replacing the executable, because the old updater
// process cannot know the new binary's version string at compile time.
func StartAnyVersion(ctx context.Context, root string, persistent bool) (kitdaemon.RuntimeRecord, error) {
	return start(ctx, root, false, persistent)
}

var startDetached = kitdaemon.StartDetached

func start(ctx context.Context, root string, requireVersion, persistent bool) (_ kitdaemon.RuntimeRecord, retErr error) {
	root, err := home.CanonicalRoot(root)
	if err != nil {
		return kitdaemon.RuntimeRecord{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return kitdaemon.RuntimeRecord{}, fmt.Errorf("resolving executable for daemon spawn: %w", err)
	}
	logFile, logPath, err := (home.Layout{Root: root}).OpenLaunchOutput()
	if err != nil {
		return kitdaemon.RuntimeRecord{}, err
	}
	defer func() {
		_ = logFile.Close()
		_ = os.Remove(logPath)
	}()
	// DOCBANK_HOME is forced to root so a caller-supplied root (update's
	// restart path, tests) can never spawn a daemon on a different vault
	// than the one being discovered.
	var child *os.Process
	err = startDetached(ctx, kitdaemon.StartDetachedOptions{
		Executable: exe,
		Args:       []string{"daemon", "run"},
		Env:        append(os.Environ(), EnvBackgroundDaemon+"=1", EnvPersistentDaemon+"="+strconv.FormatBool(persistent), "DOCBANK_HOME="+root),
		Stdout:     logFile,
		Stderr:     logFile,
		AfterStart: func(cmd *exec.Cmd) { child = cmd.Process },
	})
	if err != nil {
		return kitdaemon.RuntimeRecord{}, fmt.Errorf("spawning daemon: %w", err)
	}
	defer func() {
		if retErr == nil {
			return
		}
		// A child that never published a runtime record cannot be found by Stop.
		// Retain its process handle until readiness succeeds or cleanup finishes.
		if runtime.GOOS != "windows" {
			if err := child.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
				retErr = errors.Join(retErr, fmt.Errorf("stopping unready daemon: %w", err))
			}
		}
		rec := kitdaemon.RuntimeRecord{PID: child.Pid}
		// Reap the child even when ctx ended the startup wait.
		cleanupCtx := context.WithoutCancel(ctx)
		if dead, _ := waitProcessExit(cleanupCtx, rec, GracefulExitTimeout); dead {
			return
		}
		if err := child.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			retErr = errors.Join(retErr, fmt.Errorf("terminating unready daemon: %w", err))
			return
		}
		if dead, _ := waitProcessExit(cleanupCtx, rec, ForcedExitTimeout); !dead {
			retErr = errors.Join(retErr, fmt.Errorf("daemon pid %d did not exit after failed startup", child.Pid))
		}
	}()

	opts := discoverOptions(requireVersion)
	for {
		rec, _, ok, err := discoverWithOptions(ctx, root, opts)
		if err == nil && ok {
			return rec, nil
		}
		if !kitdaemon.ProcessAlive(child.Pid) {
			return kitdaemon.RuntimeRecord{}, daemonStartFailure(
				logFile, "daemon exited before becoming ready")
		}
		select {
		case <-ctx.Done():
			return kitdaemon.RuntimeRecord{}, fmt.Errorf("waiting for daemon: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func daemonStartFailure(output *os.File, summary string) error {
	_ = output.Sync()
	if _, err := output.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("%s (reading bootstrap output: %w)", summary, err)
	}
	data, err := io.ReadAll(io.LimitReader(output, 64<<10))
	if err != nil {
		return fmt.Errorf("%s (reading bootstrap output: %w)", summary, err)
	}
	detail, cause := parseDaemonStartOutput(string(data))
	message := summary
	if errors.Is(cause, corestore.ErrUnsupportedDevelopmentSchema) && detail != "" {
		message = strings.TrimPrefix(detail, "error: ")
	} else if errors.Is(cause, ErrDaemonConfigInvalid) {
		if start := strings.Index(detail, ErrDaemonConfigInvalid.Error()+":"); start >= 0 {
			message = detail[start:]
		}
	} else if detail != "" {
		message += ": " + detail
	}
	if cause != nil {
		return &daemonStartError{message: message, cause: cause}
	}
	return errors.New(message)
}

func parseDaemonStartOutput(output string) (string, error) {
	lines := strings.Split(output, "\n")
	kept := lines[:0]
	var cause error
	for _, line := range lines {
		switch strings.TrimSpace(line) {
		case daemonStartProblemPrefix + daemonStartProblemVaultLocked:
			cause = home.ErrVaultLocked
		case daemonStartProblemPrefix + daemonStartProblemConfigInvalid:
			cause = ErrDaemonConfigInvalid
		case daemonStartProblemPrefix + daemonStartProblemDevelopmentSchema:
			cause = corestore.ErrUnsupportedDevelopmentSchema
		case daemonStartProblemPrefix + daemonStartProblemPortInUse:
			cause = ErrDaemonPortInUse
		case daemonStartProblemPrefix + daemonStartProblemDatabaseDamaged:
			cause = ErrDaemonDatabaseDamaged
		default:
			// The daemon's hint is about its own command; the caller adds
			// the one for the command the user ran.
			if !strings.HasPrefix(line, "hint: ") {
				kept = append(kept, line)
			}
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n")), cause
}

func discover(
	ctx context.Context, root string, requireVersion bool,
) (kitdaemon.RuntimeRecord, kitdaemon.PingInfo, bool, error) {
	return discoverWithOptions(ctx, root, discoverOptions(requireVersion))
}

func discoverWithOptions(
	ctx context.Context, root string, opts kitdaemon.DiscoverOptions,
) (kitdaemon.RuntimeRecord, kitdaemon.PingInfo, bool, error) {
	root, err := home.CanonicalRoot(root)
	if err != nil {
		return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false, err
	}
	info, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false, nil
	}
	if err != nil {
		return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false,
			fmt.Errorf("checking daemon runtime directory: %w", err)
	}
	if !info.IsDir() {
		return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false,
			fmt.Errorf("daemon runtime path %s is not a directory", root)
	}
	rec, ping, ok, err := kitdaemon.Discover(ctx, RuntimeStore(root), opts)
	if err != nil {
		return rec, ping, ok, fmt.Errorf("scanning daemon runtime records: %w", err)
	}
	if ok {
		owned, proofErr := proveEndpointOwnership(ctx, rec)
		if proofErr != nil {
			return rec, ping, false, proofErr
		}
		if !owned {
			return rec, ping, false, nil
		}
	}
	return rec, ping, ok, nil
}

// proveEndpointOwnership binds public ping to the owner-private runtime record
// without transmitting its API key or shutdown token. A listener that captured
// the port during teardown can copy ping fields but cannot forge this response.
func proveEndpointOwnership(ctx context.Context, rec kitdaemon.RuntimeRecord) (bool, error) {
	challengeClient := rec.Endpoint().HTTPClient(kitdaemon.HTTPClientOptions{DisableKeepAlives: true})
	challengeClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return errors.New("daemon ownership challenge must not redirect")
	}
	return proveEndpointOwnershipWithClient(ctx, rec, challengeClient)
}

func proveEndpointOwnershipWithClient(
	ctx context.Context, rec kitdaemon.RuntimeRecord, challengeClient *http.Client,
) (bool, error) {
	probeCtx, cancel := context.WithTimeoutCause(ctx, probeOptions().Timeout, errOwnershipProofTimeout)
	defer cancel()
	owned, err := proveOwnershipWithClient(probeCtx, rec, challengeClient)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	if probeCtx.Err() != nil {
		return false, &kitdaemon.UnreachableError{
			Record:   rec,
			Endpoint: rec.Endpoint(),
			Err:      context.Cause(probeCtx),
		}
	}
	if errors.Is(err, errOwnershipChallenge) {
		if IsTransportError(err) {
			return false, &kitdaemon.UnreachableError{
				Record:   rec,
				Endpoint: rec.Endpoint(),
				Err:      err,
			}
		}
		return false, nil
	}
	return owned, err
}

func proveOwnershipWithClient(
	ctx context.Context, rec kitdaemon.RuntimeRecord, challengeClient *http.Client,
) (bool, error) {
	token := rec.Metadata[metaShutdownToken]
	if token == "" {
		return false, nil
	}
	nonce := make([]byte, config.DaemonAuthNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return false, fmt.Errorf("generating daemon ownership challenge: %w", err)
	}
	connection := New("http://"+rec.Address, "")
	connection.hc = challengeClient
	var responseHTTP *http.Response
	_, err := connection.apiWithResponse(&responseHTTP).ChallengeDaemon(clientruntime.WithStreamingResponse(ctx), &apiclient.ChallengeDaemonRequestOptions{Query: &apiclient.ChallengeDaemonQuery{Nonce: hex.EncodeToString(nonce)}})
	if err != nil {
		return false, fmt.Errorf("%w: %w", errOwnershipChallenge, err)
	}
	resp := responseHTTP
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, proofBodyLimit))
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, proofBodyLimit+1))
	if err != nil {
		return false, fmt.Errorf("%w: %w", errOwnershipChallenge, &transportError{err: err})
	}
	if len(body) > proofBodyLimit {
		return false, nil
	}
	var result struct {
		Proof string `json:"proof"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return false, nil
	}
	return config.VerifyDaemonAuthProof(token, nonce, result.Proof), nil
}

// Stop gracefully stops the discovered daemon: token endpoint first,
// SIGTERM only when the process identity still matches the recorded PID. Returns
// nil when no daemon was running. A pingless owner's record carries no explicit
// intent for a replacement.
func Stop(ctx context.Context, root string) (*kitdaemon.RuntimeRecord, error) {
	return stop(ctx, root, false)
}

func stop(ctx context.Context, root string, restarting bool) (*kitdaemon.RuntimeRecord, error) {
	root, err := home.CanonicalRoot(root)
	if err != nil {
		return nil, err
	}
	rec, _, ok, err := Find(ctx, root)
	if err != nil && !errors.Is(err, kitdaemon.ErrDaemonUnreachable) {
		return nil, err
	}
	stopFn := stopRecord
	if !ok {
		// A draining owner has no proven endpoint; signal only its verified PID.
		rec, ok, err = liveRuntimeRecord(root)
		stopFn = signalStopRecord
		delete(rec.Metadata, MetaExplicitStart)
	}
	if err != nil || !ok {
		return nil, err
	}
	if restarting && rec.Version == version.Version && rec.Metadata[metaProtocolVersion] == daemonProtocolVersion && rec.Metadata[MetaRestartInPlace] == "true" {
		if c, proofErr := NewProvenClientFor(ctx, rec); proofErr == nil {
			defer func() { _ = c.Close() }()
			if c.Shutdown(ctx, rec.Metadata[metaShutdownToken], true) == nil {
				return &rec, nil
			}
		}
	}
	delete(rec.Metadata, MetaRestartInPlace)
	return &rec, stopFn(ctx, rec)
}

func stopRecord(ctx context.Context, rec kitdaemon.RuntimeRecord) error {
	c, proofErr := NewProvenClientFor(ctx, rec)
	if proofErr != nil {
		// Endpoint ownership could not be proven without exposing credentials.
		// Signal only the identity-verified process recorded in private state.
		return signalStopRecord(ctx, rec)
	}
	if token := rec.Metadata[metaShutdownToken]; token != "" {
		// A transport failure can mean another caller already closed the listener,
		// so preserve the drain budget. A completed HTTP rejection proves this
		// request did not initiate shutdown and uses the process-signal fallback.
		shutdownErr := c.Shutdown(ctx, token, false)
		if _, rejected := ResponseStatus(shutdownErr); rejected {
			return signalStopRecord(ctx, rec)
		}
		dead, err := waitProcessExit(ctx, rec, GracefulExitTimeout)
		if err != nil {
			return fmt.Errorf("waiting for graceful daemon shutdown: %w", err)
		}
		if dead {
			return nil
		}
		return forceStopRecord(ctx, rec)
	}
	return signalStopRecord(ctx, rec)
}

// StopRuntimeRecord stops a process only while its recorded identity matches.
func StopRuntimeRecord(ctx context.Context, rec kitdaemon.RuntimeRecord) error {
	return signalStopRecord(ctx, rec)
}

func signalStopRecord(ctx context.Context, rec kitdaemon.RuntimeRecord) error {
	// Older records without a token, and definitive HTTP rejections, need the
	// platform's graceful signal. Windows has no process-scoped equivalent for a
	// detached daemon, so its request is a no-op and the complete grace window
	// elapses before force termination.
	if err := verifyRecordProcess(rec); err != nil {
		return err
	}
	if err := requestProcessStop(rec.PID); err != nil {
		return fmt.Errorf("requesting daemon pid %d stop: %w", rec.PID, err)
	}
	dead, err := waitProcessExit(ctx, rec, GracefulExitTimeout)
	if err != nil {
		return fmt.Errorf("waiting for signaled daemon shutdown: %w", err)
	}
	if dead {
		return nil
	}
	return forceStopRecord(ctx, rec)
}

func forceStopRecord(ctx context.Context, rec kitdaemon.RuntimeRecord) error {
	if err := verifyRecordProcess(rec); err != nil {
		return err
	}
	if err := forceTerminateProcess(rec.PID); err != nil {
		return fmt.Errorf("forcibly terminating daemon pid %d: %w", rec.PID, err)
	}
	dead, err := waitProcessExit(ctx, rec, ForcedExitTimeout)
	if err != nil {
		return fmt.Errorf("waiting for daemon after forced termination: %w", err)
	}
	if !dead {
		return fmt.Errorf("daemon pid %d did not exit after forced termination", rec.PID)
	}
	return nil
}

func verifyRecordProcess(rec kitdaemon.RuntimeRecord) error {
	if kitdaemon.CompareRuntimeProcessIdentity(rec) != kitdaemon.ProcessIdentityMatch {
		return errors.New("daemon PID no longer matches its recorded process identity; not signaling")
	}
	return nil
}

// liveRuntimeRecord finds a non-responsive daemon only when its owner-private
// record carries a process identity that still matches a live process. Ping-less
// records without that proof are never trusted for waiting or signaling.
func liveRuntimeRecord(root string) (kitdaemon.RuntimeRecord, bool, error) {
	info, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return kitdaemon.RuntimeRecord{}, false, nil
	}
	if err != nil {
		return kitdaemon.RuntimeRecord{}, false,
			fmt.Errorf("checking daemon runtime directory: %w", err)
	}
	if !info.IsDir() {
		return kitdaemon.RuntimeRecord{}, false,
			fmt.Errorf("daemon runtime path %s is not a directory", root)
	}
	records, err := RuntimeStore(root).List()
	if err != nil {
		return kitdaemon.RuntimeRecord{}, false,
			fmt.Errorf("listing daemon runtime records: %w", err)
	}
	for _, rec := range records {
		if rec.Service != Service || !kitdaemon.RuntimeProcessAlive(rec) ||
			kitdaemon.CompareRuntimeProcessIdentity(rec) != kitdaemon.ProcessIdentityMatch {
			continue
		}
		return rec, true, nil
	}
	return kitdaemon.RuntimeRecord{}, false, nil
}

// waitProcessExit waits up to timeout for a stopping daemon process to exit.
// Tests replace it to check the stop sequence without waiting out the real
// grace windows.
var waitProcessExit = waitDead

func waitDead(
	ctx context.Context, rec kitdaemon.RuntimeRecord, timeout time.Duration,
) (bool, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !kitdaemon.ProcessAlive(rec.PID) {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return !kitdaemon.ProcessAlive(rec.PID), nil
}

func waitForRestart(ctx context.Context, root string, old kitdaemon.RuntimeRecord) (kitdaemon.RuntimeRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, GracefulExitTimeout+time.Minute)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return kitdaemon.RuntimeRecord{}, fmt.Errorf("wait for daemon restart: %w", ctx.Err())
		case <-ticker.C:
			if err := verifyRecordProcess(old); err != nil {
				return kitdaemon.RuntimeRecord{}, fmt.Errorf("daemon exited during restart: %w", err)
			}
			rec, _, ok, err := Find(ctx, root)
			if err == nil && ok && rec.PID == old.PID && rec.Metadata[metaShutdownToken] != old.Metadata[metaShutdownToken] {
				return rec, nil
			}
		}
	}
}
