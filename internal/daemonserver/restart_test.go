package daemonserver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestForegroundRestart(t *testing.T) {
	const child = "DOCBANK_RESTART_CHILD"
	if mode := os.Getenv(child); mode != "" {
		if mode == "stop" {
			inspect := inspectReleasedSchemaUpgradeFunc
			first := true
			inspectReleasedSchemaUpgradeFunc = func(ctx context.Context, path string, drivers ...docsqlite.Driver) (store.ReleasedSchemaUpgradeStatus, error) {
				if first {
					first = false
					return inspect(ctx, path, drivers...)
				}
				fmt.Println("between")
				<-ctx.Done()
				return store.ReleasedSchemaUpgradeStatus{}, ctx.Err()
			}
		}
		err := RunForeground(t.Context(), func(Ready) { fmt.Println("ready") }, true)
		if !errors.Is(err, context.Canceled) {
			require.NoError(t, err)
		}
		return
	}
	for _, mode := range []string{"restart", "drain", "stop"} {
		if runtime.GOOS == "windows" && mode == "stop" {
			continue
		}
		t.Run(mode, func(t *testing.T) {
			modelruntimetest.IsolateUserHome(t)
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			t.Setenv("DO_NOT_TRACK", "1")
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			exe, err := os.Executable()
			require.NoError(t, err)
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestForegroundRestart$")
			cmd.Env = append(os.Environ(), child+"="+mode)
			cmd.Stderr = os.Stderr
			stdout, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())
			wait := sync.OnceValue(cmd.Wait)
			defer func() {
				cancel()
				_ = wait()
			}()
			signals := bufio.NewReader(stdout)
			waitFor := func(want string) {
				t.Helper()
				line, err := signals.ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, want+"\n", line)
			}
			waitFor("ready")
			rec, _, ok, err := daemonconn.Find(ctx, root)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, cmd.Process.Pid, rec.PID)
			if mode == "drain" {
				// Wait for the handler to request the body, then withhold it through shutdown.
				conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", rec.Address)
				require.NoError(t, err)
				defer func() { _ = conn.Close() }()
				deadline, _ := ctx.Deadline()
				require.NoError(t, conn.SetDeadline(deadline))
				_, err = fmt.Fprintf(conn, "POST /api/v1/redaction/prepare HTTP/1.1\r\nHost: %s\r\nX-Api-Key: %s\r\nContent-Type: application/json\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n", rec.Address, rec.Metadata["api_key"])
				require.NoError(t, err)
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				require.Equal(t, http.StatusContinue, resp.StatusCode)
			}
			if mode != "stop" {
				next, _, err := daemonconn.Restart(ctx, root, false)
				require.NoError(t, err)
				require.Equal(t, rec.PID, next.PID)
				require.NotEqual(t, rec.Metadata["shutdown_token"], next.Metadata["shutdown_token"])
				rec = next
			}
			c, err := daemonconn.NewProvenClientFor(ctx, rec)
			require.NoError(t, err)
			defer func() { _ = c.Close() }()
			require.NoError(t, c.Shutdown(ctx, rec.Metadata["shutdown_token"], mode == "stop"))
			if mode == "stop" {
				waitFor("between")
				// On macOS the PID remains visible to Stop until we reap the child.
				go func() { _ = wait() }()
				stopped, err := daemonconn.Stop(ctx, root)
				require.NoError(t, err)
				require.NotNil(t, stopped)
			}
			require.NoError(t, wait())
			records, err := daemonconn.RuntimeStore(root).List()
			require.NoError(t, err)
			require.Empty(t, records)
		})
	}
}
