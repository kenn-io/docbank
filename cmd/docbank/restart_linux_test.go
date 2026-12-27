package main

import (
	"bufio"
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/kit/embedlocal"
)

func TestForegroundRestartInPlace(t *testing.T) {
	const child = "DOCBANK_TEST_FOREGROUND"
	if os.Getenv(child) == "1" {
		require.NoError(t, daemonserver.RunForeground(t.Context(), func(daemonserver.Ready) { fmt.Println("ready") }, true))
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
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		require.NoError(t, cmd.Wait())
	}()
	signals := bufio.NewReader(stdout)
	ready, err := signals.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", ready)
	before := daemonservertest.WaitFor(t, root)
	require.Equal(t, cmd.Process.Pid, before.PID)
	for _, args := range [][]string{{"processing", "local", "--server", "local"}, {"daemon", "restart"}} {
		out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		require.NoError(t, err, string(out))
		after := daemonservertest.WaitFor(t, root)
		require.Equal(t, cmd.Process.Pid, after.PID)
		require.NotEqual(t, before.Metadata["shutdown_token"], after.Metadata["shutdown_token"])
		before = after
	}
}
