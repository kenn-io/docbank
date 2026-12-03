//go:build linux

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/web"
)

func TestRestartOpenWebOpensSignedInWindow(t *testing.T) {
	if !web.Available() {
		t.Skip("frontend assets are not embedded")
	}
	bin := buildDocbank(t)
	root := t.TempDir()
	openerDir := t.TempDir()
	opened := filepath.Join(openerDir, "opened")
	require.NoError(t, os.WriteFile(filepath.Join(openerDir, "xdg-open"), []byte("#!/bin/sh\nprintf '%s' \"$1\" > \"$DOCBANK_TEST_OPENED\"\n"), 0700))
	env := append(os.Environ(), "DOCBANK_HOME="+root, "PATH="+openerDir+":"+os.Getenv("PATH"), "DOCBANK_TEST_OPENED="+opened)
	run := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	start := run("daemon", "start")
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.WithoutCancel(t.Context()), root) })
	oldPID := parsePID(t, start)
	run("daemon", "restart", "--open-web")
	rec, _, ok, err := daemonconn.Find(t.Context(), root)
	require.NoError(t, err)
	require.True(t, ok)
	assert.NotEqual(t, oldPID, strconv.Itoa(rec.PID))
	launch, err := os.ReadFile(opened)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(launch), "file://"))
	bootstrap, err := os.ReadFile(filepath.Join(root, "web-launch", "index.html"))
	require.NoError(t, err)
	assert.Contains(t, string(bootstrap), "web_session=")
	assert.Contains(t, string(bootstrap), "docbank.localhost")
}
