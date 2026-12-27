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
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestForegroundRestart(t *testing.T) {
	interrupt := func(mode string) bool { return mode == "terminate" || mode == "stop" }
	const child = "DOCBANK_RESTART_CHILD"
	if mode := os.Getenv(child); mode != "" {
		if interrupt(mode) {
			inspect := inspectReleasedSchemaUpgradeFunc
			first := true
			inspectReleasedSchemaUpgradeFunc = func(ctx context.Context, path string, drivers ...docsqlite.Driver) (store.ReleasedSchemaUpgradeStatus, error) {
				if first {
					first = false
					return inspect(ctx, path, drivers...)
				}
				if err := os.WriteFile(filepath.Join(os.Getenv("DOCBANK_HOME"), "between"), nil, 0600); err != nil {
					return store.ReleasedSchemaUpgradeStatus{}, err
				}
				<-ctx.Done()
				return store.ReleasedSchemaUpgradeStatus{}, ctx.Err()
			}
		}
		err := RunForeground(t.Context(), nil, true)
		if !errors.Is(err, context.Canceled) {
			require.NoError(t, err)
		}
		return
	}
	for _, mode := range []string{"restart", "drain", "terminate", "stop"} {
		if runtime.GOOS == "windows" && interrupt(mode) {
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
			cmd.Stdout = os.Stdout
			require.NoError(t, cmd.Start())
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			defer func() { cancel(); require.NoError(t, <-done) }()
			require.Eventually(t, func() bool {
				rec, _, ok, err := daemonconn.Find(ctx, root)
				return err == nil && ok && rec.PID == cmd.Process.Pid
			}, packagetest.DaemonStartTimeout, 20*time.Millisecond)
			rec, _, _, err := daemonconn.Find(ctx, root)
			require.NoError(t, err)
			if mode == "drain" {
				// Wait for the handler to request the body, then withhold it through shutdown.
				conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", rec.Address)
				require.NoError(t, err)
				defer conn.Close()
				deadline, _ := ctx.Deadline()
				require.NoError(t, conn.SetDeadline(deadline))
				_, err = fmt.Fprintf(conn, "POST /api/v1/redaction/prepare HTTP/1.1\r\nHost: %s\r\nX-Api-Key: %s\r\nContent-Type: application/json\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n", rec.Address, rec.Metadata["api_key"])
				require.NoError(t, err)
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, http.StatusContinue, resp.StatusCode)
			}
			if !interrupt(mode) {
				next, _, err := daemonconn.Restart(ctx, root, false)
				require.NoError(t, err)
				require.Equal(t, rec.PID, next.PID)
				require.NotEqual(t, rec.Metadata["shutdown_token"], next.Metadata["shutdown_token"])
				rec = next
			}
			c, err := daemonconn.NewProvenClientFor(ctx, rec)
			require.NoError(t, err)
			defer c.Close()
			require.NoError(t, c.Shutdown(ctx, rec.Metadata["shutdown_token"], interrupt(mode)))
			if interrupt(mode) {
				require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(root, "between")); return err == nil }, packagetest.DaemonStartTimeout, 20*time.Millisecond)
				if mode == "terminate" {
					require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
				} else {
					stopped, err := daemonconn.Stop(ctx, root)
					require.NoError(t, err)
					require.NotNil(t, stopped)
				}
			}
			require.Eventually(t, func() bool { return len(done) > 0 }, packagetest.DaemonStartTimeout, 20*time.Millisecond)
			records, err := daemonconn.RuntimeStore(root).List()
			require.NoError(t, err)
			require.Empty(t, records)
		})
	}
}
