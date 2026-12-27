package main

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/kit/embedlocal"
)

func TestForegroundRestartInPlace(t *testing.T) {
	const child = "DOCBANK_TEST_FOREGROUND"
	if os.Getenv(child) == "1" {
		require.NoError(t, daemonserver.RunForeground(t.Context(), nil, true))
		return
	}
	bin := buildDocbank(t)
	modelruntimetest.IsolateUserHome(t)
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DO_NOT_TRACK", "1")
	server := httptest.NewServer(modelruntimetest.LocalTextDiscoveryHandler(embedlocal.Granite30MModel))
	defer server.Close()
	modelruntimetest.RegisterLocalRuntime(t, server.URL)
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestForegroundRestartInPlace$")
	cmd.Env = append(os.Environ(), child+"=1")
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		require.NoError(t, cmd.Wait())
	}()
	require.Eventually(t, func() bool {
		rec, _, ok, err := daemonconn.Find(ctx, root)
		return err == nil && ok && rec.PID == cmd.Process.Pid
	}, packagetest.DaemonStartTimeout, 50*time.Millisecond)
	for _, args := range [][]string{{"processing", "local", "--server", "local"}, {"daemon", "restart"}} {
		out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		require.NoError(t, err, string(out))
		require.Equal(t, cmd.Process.Pid, daemonservertest.WaitFor(t, root).PID)
	}
}
