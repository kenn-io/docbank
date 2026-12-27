package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/packagetest"
)

func TestDaemonRealReleasedSchemaUpgradeDoesNotBlockReadiness(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	wantVaultID := daemonservertest.SeedReleasedV090Vault(t, dir)

	upgradeStarted := make(chan struct{})
	releaseUpgrade := make(chan struct{})
	origPrepare := daemonserver.PrepareReleasedSchemaUpgradeFunc
	t.Cleanup(func() {
		daemonserver.PrepareReleasedSchemaUpgradeFunc = origPrepare
	})
	daemonserver.PrepareReleasedSchemaUpgradeFunc = func(ctx context.Context, path string) error {
		close(upgradeStarted)
		select {
		case <-releaseUpgrade:
			return origPrepare(ctx, path)
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Real InspectReleasedSchemaUpgrade detects the v0.9.0 database without stubbing.
	daemonservertest.Start(t)
	<-upgradeStarted
	rec := daemonservertest.WaitFor(t, dir)
	out, readyErr := runCLI(t, "daemon", "status", "--ready")
	assert.Equal(t, "vault upgrading\n", out)
	assert.Equal(t, exitBusy, commandExitCode(readyErr, false))
	cmd := exec.CommandContext(t.Context(), buildDocbank(t), "daemon", "status", "--ready")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	readyErr = cmd.Run()
	var exitErr *exec.ExitError
	require.ErrorAs(t, readyErr, &exitErr)
	assert.Equal(t, exitBusy, exitErr.ExitCode())
	assert.Equal(t, "vault upgrading\n", stdout.String())

	// Discovery (ping + ownership challenge) must succeed while cutover runs.
	foundRec, ping, ok, err := daemonconn.Find(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rec.Address, foundRec.Address)
	assert.Equal(t, "docbank", ping.Service)

	// Unauthenticated requests to /api/v1/jobs remain fail-closed.
	unauthReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/api/v1/jobs", nil)
	require.NoError(t, err)
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	require.NoError(t, err)
	_ = unauthResp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	// Authenticated /api/v1/jobs reports maintenance:schema-upgrade running.
	client := daemonconn.New("http://"+rec.Address, rec.Metadata["api_key"])
	t.Cleanup(func() { _ = client.Close() })
	list, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	var upgradeJob *api.Job
	for i := range list.Items {
		if list.Items[i].Name == "maintenance:schema-upgrade" {
			upgradeJob = &list.Items[i]
			break
		}
	}
	require.NotNil(t, upgradeJob)
	assert.Equal(t, "running", upgradeJob.Status)
	assert.True(t, upgradeJob.Busy)

	// Vault data routes return 503 vault_upgrading while cutover runs.
	infoReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/api/v1/info", nil)
	require.NoError(t, err)
	infoReq.Header.Set("X-Api-Key", rec.Metadata["api_key"])
	infoResp, err := http.DefaultClient.Do(infoReq)
	require.NoError(t, err)
	infoBody, err := io.ReadAll(infoResp.Body)
	require.NoError(t, err)
	require.NoError(t, infoResp.Body.Close())
	assert.Equal(t, http.StatusServiceUnavailable, infoResp.StatusCode)
	assert.Contains(t, string(infoBody), "vault_upgrading")
	assert.NotEmpty(t, infoResp.Header.Get("Retry-After"))

	release := sync.OnceFunc(func() { close(releaseUpgrade) })
	defer release()
	path := writeSourceFile(t, "during-upgrade.txt", "added during upgrade")
	ctx, cancel := context.WithTimeout(t.Context(), packagetest.DaemonStartTimeout)
	defer cancel()
	bin := buildDocbank(t)
	out, err = runCLI(t, "jobs")
	require.NoError(t, err)
	require.Contains(t, out, "maintenance:schema-upgrade")

	listCmd := exec.CommandContext(ctx, bin, "document", "list")
	var listing, listErr bytes.Buffer
	listCmd.Stdout = &listing
	waiting := make(chan struct{})
	notify := sync.OnceFunc(func() { close(waiting) })
	listCmd.Stderr = reportTestWriter(func(p []byte) (int, error) {
		_, _ = listErr.Write(p)
		if strings.Contains(listErr.String(), "Waiting for the vault upgrade") {
			notify()
		}
		return len(p), nil
	})
	done := make(chan error, 1)
	go func() { done <- listCmd.Run() }()
	select {
	case err := <-done:
		t.Fatalf("document list exited before cutover: %v: %s", err, listErr.String())
	case <-waiting:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	add := exec.CommandContext(ctx, bin, "document", "add", path)
	var stderr bytes.Buffer
	add.Stderr = reportTestWriter(func(p []byte) (int, error) {
		n, _ := stderr.Write(p)
		if strings.Contains(stderr.String(), "Waiting for the vault upgrade to finish…") {
			release()
		}
		return n, nil
	})
	err = add.Run()
	release()
	require.NoError(t, <-done)
	require.Contains(t, listing.String(), "hello.txt")
	require.NoError(t, err, stderr.String())
	require.Contains(t, stderr.String(), "Waiting for the vault upgrade to finish…")

	daemonservertest.Settle(t)
	out, readyErr = runCLI(t, "daemon", "status", "--ready")
	require.NoError(t, readyErr)
	assert.Equal(t, "ready\n", out)

	info, err := client.API().VaultInfo(t.Context())
	require.NoError(t, err)
	assert.Equal(t, wantVaultID, info.VaultID)
	assert.Equal(t, int64(2), info.LiveFiles)

	resolved, err := client.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{
		Query: &apiclient.ResolvePathQuery{Path: "/hello.txt"},
	})
	require.NoError(t, err)
	assert.Equal(t, "hello.txt", resolved.Name)
	resolved, err = client.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{
		Query: &apiclient.ResolvePathQuery{Path: "/inbox/during-upgrade.txt"},
	})
	require.NoError(t, err)
	assert.Equal(t, "during-upgrade.txt", resolved.Name)

	list, err = client.API().ListJobs(t.Context())
	require.NoError(t, err)
	upgradeJob = nil
	for i := range list.Items {
		if list.Items[i].Name == "maintenance:schema-upgrade" {
			upgradeJob = &list.Items[i]
			break
		}
	}
	require.NotNil(t, upgradeJob)
	assert.Equal(t, "completed", upgradeJob.Status)
}

func TestDaemonReleasedSchemaUpgradeFailureExitsNonZero(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	daemonservertest.SeedReleasedV090Vault(t, dir)

	origPrepare := daemonserver.PrepareReleasedSchemaUpgradeFunc
	t.Cleanup(func() {
		daemonserver.PrepareReleasedSchemaUpgradeFunc = origPrepare
	})
	daemonserver.PrepareReleasedSchemaUpgradeFunc = func(context.Context, string) error {
		return errors.New("synthetic cutover failure")
	}

	ctx, cancel := context.WithTimeout(t.Context(), packagetest.DaemonStartTimeout)
	defer cancel()
	err := daemonserver.Serve(ctx, nil)
	require.ErrorContains(t, err, "synthetic cutover failure")

	out, statusErr := runCLI(t, "daemon", "status", "--ready")
	assert.Equal(t, "daemon not running\n", out)
	assert.Equal(t, exitGeneral, commandExitCode(statusErr, true))

	// Runtime record must be removed and the vault lock released.
	recs, listErr := daemonconn.RuntimeStore(dir).List()
	require.NoError(t, listErr)
	assert.Empty(t, recs)
	lock, lockErr := (home.Layout{Root: dir}).TryLockExclusive()
	require.NoError(t, lockErr)
	require.NoError(t, lock.Release())
}
