package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"go.kenn.io/docbank/internal/daemonconn"
)

func TestCLIGraphProvidesEveryCallType(t *testing.T) {
	err := fx.ValidateApp(
		cliGraph(&cobra.Command{}, nil),
		fx.Invoke(func(
			cliCall, vaultCall, *daemonconn.Connection, daemonCall, webConnection,
			nodeCall, nodeIncludingTrashCall,
		) {
		}),
		fx.NopLogger,
	)

	require.NoError(t, err)
}

func TestCommandConnectsOnlyWhenItAsksForAConnection(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	errDial := errors.New("synthetic dial failure")
	dials := 0
	original := dialDaemon
	t.Cleanup(func() { dialDaemon = original })
	dialDaemon = func(context.Context) (*daemonconn.Connection, error) {
		dials++
		return nil, errDial
	}

	_, err := runCLI(t, "daemon", "status")
	require.EqualError(t, err, "daemon not running")
	assert.Zero(t, dials, "daemon status asks for the vault directory only")

	_, err = runCLI(t, "document", "list", "relative/path")
	require.ErrorContains(t, err, "node selector must be an absolute virtual path")
	assert.Zero(t, dials, "a malformed selector must fail before the command connects")

	_, err = runCLI(t, "package", "import", "status", "not-a-uuid")
	require.ErrorContains(t, err, "operation ID must be a UUID")
	assert.Zero(t, dials, "a malformed operation ID must fail before the command connects")

	_, err = runCLI(t, "document", "list", "/")
	require.Same(t, errDial, err, "exit-code mapping needs the dial failure as its own error value")
	assert.Equal(t, 1, dials)
}

// fakeDaemonConn is the server-side connection a fake daemon request arrived on.
type fakeDaemonConn struct{}

func TestCommandReleasesItsDaemonConnection(t *testing.T) {
	vault := t.TempDir()
	t.Setenv("DOCBANK_HOME", vault)
	const token = "synthetic-proof-token"
	record := daemonconn.NewRecord("", "synthetic-key", token, "")
	// used receives the connection the command body's request arrived on, and
	// closed receives every connection the daemon saw close.
	used, closed := make(chan net.Conn, 1), make(chan net.Conn, 16)
	server := httptest.NewUnstartedServer(fakeDaemonHandler(t, &record, token, func(w http.ResponseWriter, r *http.Request) {
		if conn, ok := r.Context().Value(fakeDaemonConn{}).(net.Conn); ok {
			used <- conn
		}
		_, _ = io.WriteString(w, "[]")
	}))
	server.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, fakeDaemonConn{}, c)
	}
	server.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- c
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	_, err := daemonconn.RuntimeStore(vault).Write(daemonconn.NewRecord(strings.TrimPrefix(server.URL, "http://"), "synthetic-key", token, ""))
	require.NoError(t, err)

	// A connection that is never released fails the test instead of hanging it.
	guard, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	failure := errors.New("synthetic command failure")
	for _, result := range []error{nil, failure} {
		err := oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			_, err := c.PhotoAlbums(ctx)
			require.NoError(t, err)
			return result
		})(cmd, nil)
		require.Equal(t, result, err, "releasing the connection must keep the command's own result")
		// The request is answered, so its connection sits idle in the
		// client. Only the release closes it.
		mine := <-used
		for released := false; !released; {
			select {
			case c := <-closed:
				released = c == mine
			case <-guard.Done():
				require.FailNow(t, "the command returned with its daemon connection still open")
			}
		}
	}
}
