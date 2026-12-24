package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/packagetest"
)

func TestDaemonDiscoverySucceedsWhenStderrBlocked(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	vault := t.TempDir()
	t.Setenv("DOCBANK_HOME", vault)

	bw := packagetest.NewBlockingWriter()
	previous := daemonserver.ServeStderr
	daemonserver.ServeStderr = bw
	t.Cleanup(func() { daemonserver.ServeStderr = previous })

	stop := daemonservertest.Start(t)
	t.Cleanup(bw.Release)
	<-bw.Entered

	// CLI discovery uses the standard 2-second probe timeout for both /api/ping
	// and /api/daemon/challenge and must succeed while stderr is completely blocked.
	_, info, ok, err := daemonconn.Find(t.Context(), vault)
	require.NoError(t, err)
	require.True(t, ok, "CLI discovery must find the ready daemon even when stderr is blocked")
	assert.True(t, info.OK)

	out := mustCLI(t, "ls", "/")
	assert.Contains(t, out, "SELECTOR")

	bw.Release()
	stop()

	logged := bw.String()
	assert.Contains(t, logged, `"msg":"docbank daemon listening"`)
	assert.Contains(t, logged, `"msg":"docbank daemon shutting down"`)
}
