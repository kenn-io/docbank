// Package daemonservertest runs the daemon inside a test and provides the synthetic
// providers its tests share.
package daemonservertest

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/packagetest"
	docsqlite "go.kenn.io/docbank/sqlite"
	kitdaemon "go.kenn.io/kit/daemon"
)

// Client returns a client for the test vault's daemon, starting one if needed.
func Client(t *testing.T) *daemonconn.Connection {
	t.Helper()
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	return connection
}

func ResolveNode(t *testing.T, connection *daemonconn.Connection, path string) api.Node {
	t.Helper()
	node, err := connection.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{
		Query: &apiclient.ResolvePathQuery{Path: path},
	})
	require.NoError(t, err)
	return *node
}

// IdleTimeoutJob is the background daemon's idle-shutdown watch. It runs only
// when nothing configured keeps the daemon alive.
const IdleTimeoutJob = "daemon.idle-timeout"

func MCPEnvironment(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DOCBANK_API_PORT", "0")
	t.Setenv("DOCBANK_BIND_ADDR", "127.0.0.1")
	for _, name := range []string{"DOCBANK_API_KEY", "DOCBANK_API_KEY_FILE", "DOCBANK_ALLOWED_HOSTS",
		"DOCBANK_MCP_HTTP_ENABLED", "DOCBANK_MCP_HTTP_PORT", "DOCBANK_MCP_HTTP_TOKEN", "DOCBANK_MCP_HTTP_TOKEN_FILE",
		"DOCBANK_MCP_HTTP_ALLOWED_HOSTS"} {
		t.Setenv(name, "")
	}
	return root
}

func AssertMCPCleanedUp(t *testing.T, root string, listeners ...net.Listener) {
	t.Helper()
	for _, listener := range listeners {
		// Rebinding the old port races other sockets that can reuse it after
		// shutdown. Check the original descriptor instead; an open listener
		// accepts a deadline, while a closed one returns net.ErrClosed.
		tcp, ok := listener.(*net.TCPListener)
		require.True(t, ok, "daemon listener must be TCP")
		require.ErrorIs(t, tcp.SetDeadline(time.Now()), net.ErrClosed, "closed listener %s", tcp.Addr())
	}
	records, err := daemonconn.RuntimeStore(root).List()
	require.NoError(t, err)
	assert.Empty(t, records)
	layout := home.Layout{Root: root}
	heldRoot, lock, err := layout.OpenAndLockExclusive()
	require.NoError(t, err, "vault ownership must be released")
	require.NoError(t, lock.Release())
	require.NoError(t, heldRoot.Close())
}

func SeedReleasedV090Vault(t *testing.T, root string) string {
	t.Helper()
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "internal", "store", "testdata", "schema-v0.9.0.sql"))
	require.NoError(t, err)
	db, err := corestore.DefaultSQLiteDriver().Open(layout.DBPath(), docsqlite.OpenOptions{
		Access: docsqlite.Create, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), string(schemaBytes))
	require.NoError(t, err)

	const (
		ts        = "2026-07-19T12:00:00.000000000Z"
		vid       = "10000000-0000-4000-8000-000000000001"
		verID     = "20000000-0000-4000-8000-000000000001"
		opID      = "30000000-0000-4000-8000-000000000001"
		looseHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `PRAGMA defer_foreign_keys = ON`)
	require.NoError(t, err)
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO vault_metadata(singleton, vault_id) VALUES(1, ?)`, []any{vid}},
		{`INSERT INTO blobs(hash, size, created_at) VALUES(?, 5, ?)`, []any{looseHash, ts}},
		{`INSERT INTO nodes(id, parent_id, name, kind, current_version_id, revision, created_at, modified_at) VALUES(1, NULL, '', 'dir', NULL, 1, ?, ?)`, []any{ts, ts}},
		{`INSERT INTO nodes(id, parent_id, name, kind, current_version_id, revision, created_at, modified_at) VALUES(2, 1, 'hello.txt', 'file', ?, 1, ?, ?)`, []any{verID, ts, ts}},
		{`INSERT INTO content_versions(version_id, node_id, blob_hash, size, mime_type, recorded_at, node_revision, introduced_operation_id, transition_kind) VALUES(?, 2, ?, 5, 'text/plain', ?, 1, ?, 'content_create')`, []any{verID, looseHash, ts, opID}},
	} {
		_, err = tx.ExecContext(t.Context(), stmt.query, stmt.args...)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	require.NoError(t, db.Close())
	return vid
}

// Start runs the daemon until stop or test cleanup, whichever comes first,
// and waits for it to exit so TempDir removal never races a live daemon. It
// returns once the daemon reports it is ready to serve.
func Start(t *testing.T) (stop func()) {
	t.Helper()
	stop, _ = StartReady(t)
	return stop
}

// TestDaemons maps the DOCBANK_HOME of each running in-process test daemon to
// what it reported when it became ready.
var TestDaemons sync.Map

// StartReady is Start that also returns the ready daemon's handle.
func StartReady(t *testing.T) (stop func(), daemon daemonserver.Ready) {
	t.Helper()
	home := os.Getenv("DOCBANK_HOME")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ready := make(chan daemonserver.Ready, 1)
	go func() { done <- daemonserver.Serve(ctx, func(r daemonserver.Ready) { ready <- r }) }()
	stop = sync.OnceFunc(func() {
		TestDaemons.Delete(home)
		// In-process clients share the default transport. An idle connection
		// that never carried a request counts as active for five seconds during
		// the daemon's HTTP drain, so close them before stopping.
		if transport, ok := http.DefaultTransport.(*http.Transport); ok {
			transport.CloseIdleConnections()
		}
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(packagetest.DaemonShutdownTimeout):
			require.Fail(t, "daemon did not shut down")
		}
	})
	t.Cleanup(stop)
	select {
	case daemon = <-ready:
	case err := <-done:
		require.FailNow(t, "daemon exited before becoming ready", "%v", err)
	case <-time.After(packagetest.DaemonStartTimeout):
		require.FailNow(t, "daemon never became ready")
	}
	TestDaemons.Store(home, daemon)
	return stop, daemon
}

// Wake asks the in-process daemon's parked workers to poll now. Use it
// when the work a test starts blocks on something the test releases later.
func Wake(t *testing.T) {
	t.Helper()
	value, _ := TestDaemons.Load(os.Getenv("DOCBANK_HOME"))
	daemon, ok := value.(daemonserver.Ready)
	require.True(t, ok, "no in-process daemon serves DOCBANK_HOME")
	daemon.Jobs.Wake()
}

// Settle waits until the in-process daemon serving DOCBANK_HOME has no
// background work left that its workers can do now.
func Settle(t *testing.T) {
	t.Helper()
	value, _ := TestDaemons.Load(os.Getenv("DOCBANK_HOME"))
	daemon, ok := value.(daemonserver.Ready)
	require.True(t, ok, "no in-process daemon serves DOCBANK_HOME")
	// The timeout is a safety net for a hung worker; Settle never waits for it.
	ctx, cancel := context.WithTimeout(t.Context(), packagetest.DaemonStartTimeout)
	defer cancel()
	require.NoError(t, daemon.Jobs.Settle(ctx))
	if pending := daemon.Jobs.PendingRetries(); len(pending) > 0 {
		t.Logf("settled with work waiting for a retry time: %v", pending)
	}
}

// WaitFor discovers the ready daemon through its runtime record like a
// real client and checks that it serves health checks.
func WaitFor(t *testing.T, dir string) kitdaemon.RuntimeRecord {
	t.Helper()
	recs, err := daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	rec := recs[0]
	client, err := runtime.NewAPIClient("http://"+rec.Address,
		runtime.WithStdHTTPClient(&http.Client{Timeout: packagetest.DaemonStartTimeout}))
	require.NoError(t, err)
	_, err = apiclient.NewClient(client).Health(t.Context())
	require.NoError(t, err)
	return rec
}
