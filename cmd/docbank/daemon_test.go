package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	docbank "go.kenn.io/docbank/docbank"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/packagetest"
)

func TestServeLocksBeforeInitializingVault(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "restore-target")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	lock, err := (home.Layout{Root: dir}).TryLockExclusive()
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Release() })
	t.Setenv("DOCBANK_HOME", dir)

	err = runServe(context.Background())
	require.ErrorIs(t, err, home.ErrVaultLocked)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "vault.lock", entries[0].Name(),
		"daemon startup must not initialize a restore-owned target")
}

func TestServeRejectsOwnedProcessingSpoolBeforeCleanup(t *testing.T) {
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, os.MkdirAll(layout.BlobTmpDir(), 0o700))
	embedded, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{SpoolDirectory: layout.BlobTmpDir()}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, embedded.Close()) })
	active := filepath.Join(layout.BlobTmpDir(), ".docbank-upload-active")
	require.NoError(t, os.Mkdir(active, 0o700))
	source := filepath.Join(active, "source")
	require.NoError(t, os.WriteFile(source, []byte("active upload"), 0o600))
	t.Setenv("DOCBANK_HOME", layout.Root)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.ErrorIs(t, runServe(ctx), docbank.ErrProcessingSpoolLocked)
	content, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, "active upload", string(content))
}

func TestServeAllowsMissingWatchSourceWithFilesystemStore(t *testing.T) {
	home := t.TempDir()
	storage := filepath.Join(t.TempDir(), "archive")
	configPath := filepath.Join(home, "config.toml")
	binding := "[store_bindings.archive]\nkind = \"filesystem\"\npath = " + strconv.Quote(filepath.ToSlash(storage)) + "\n"
	require.NoError(t, os.WriteFile(configPath, []byte(binding), 0o600))
	t.Setenv("DOCBANK_HOME", home)
	stop := daemonservertest.Start(t)
	preview := cliJSON[api.BlobStorePreview](t, "storage", "add", "archive", "--binding", "archive", "--json")
	mustCLI(t, "storage", "add", "--run", "--token", preview.PreviewToken)
	connection := daemonservertest.Client(t)
	_, err := connection.API().AddSettingsWatch(t.Context(), &apiclient.AddSettingsWatchRequestOptions{Body: &config.WatchSettings{
		Name: "inbox", Source: filepath.Join(t.TempDir(), "missing"), Destination: "/inbox",
		Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true,
	}})
	require.NoError(t, err)
	require.NoError(t, connection.Close())
	stop()
	daemonservertest.Start(t)
	daemonservertest.WaitFor(t, home)
}

func TestServeLocksExistingAncestorBeforeCreatingVault(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "restore-target")
	require.NoError(t, os.Mkdir(parent, 0o700))
	lock, err := (home.Layout{Root: parent}).TryLockExclusive()
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Release() })

	nested := filepath.Join(parent, "docbank.db")
	t.Setenv("DOCBANK_HOME", nested)
	err = runServe(context.Background())
	require.ErrorIs(t, err, home.ErrVaultLocked)
	_, err = os.Lstat(nested)
	require.ErrorIs(t, err, os.ErrNotExist,
		"daemon startup must not create a nested root beneath a restore-owned target")
}

func TestServeOwnsTheVaultUntilGracefulShutdown(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)

	stop := daemonservertest.Start(t)
	// Discover via the runtime record like a real client would.
	rec := daemonservertest.WaitFor(t, dir)

	// The keyless-loopback regression: an unconfigured api_key must not mean
	// "unauthenticated", though leaving it unset on a loopback bind is valid.
	// The daemon generates an ephemeral key and requires it on every
	// authenticated route regardless of who's asking.
	// No X-Api-Key at all: any local OS user reaching the loopback port
	// without a key must be refused, not silently served.
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/api/v1/nodes/1", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// The daemon still generated a per-run key and published it: the same-
	// user CLI path (runtime record) must be able to use it successfully.
	key := rec.Metadata["api_key"]
	require.NotEmpty(t, key, "runtime record must carry the ephemeral api key")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/api/v1/nodes/1", nil)
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", key)
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.NotEqual(t, http.StatusUnauthorized, resp.StatusCode)

	// Second daemon on the same vault must refuse.
	err = runServe(context.Background())
	require.Error(t, err)

	embeddedConfig := docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{SpoolDirectory: filepath.Join(dir, "blobs", "tmp")}}
	embedded, err := docbank.New(t.Context(), embeddedConfig)
	if embedded != nil {
		t.Cleanup(func() { require.NoError(t, embedded.Close()) })
	}
	require.ErrorIs(t, err, docbank.ErrProcessingSpoolLocked)

	// Older records also carried a wall-clock estimate. In containers it can
	// change between reads even though the kernel process identity is unchanged.
	rec.Metadata["create_time"] = "1"
	_, err = daemonconn.RuntimeStore(dir).Write(rec)
	require.NoError(t, err)

	_, err = runCLI(t, "ls", "/")
	require.NoError(t, err, "a CLI read must reuse the running daemon")

	stop()
	// Record removed on shutdown.
	recs, err := daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	assert.Empty(t, recs)
	embedded, err = docbank.New(t.Context(), embeddedConfig)
	require.NoError(t, err)
	require.NoError(t, embedded.Close())
}

func TestForegroundRunAdvertisesRestartInPlace(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	t.Setenv(daemonconn.EnvBackgroundDaemon, "")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() { done <- runServeWithReady(ctx, func(daemonserver.Ready) { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("daemon exited before becoming ready: %v", err)
	case <-time.After(packagetest.DaemonStartTimeout):
		cancel()
		t.Fatal("daemon never became ready")
	}
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	rec := daemonservertest.WaitFor(t, dir)
	require.Equal(t, "true", rec.Metadata[daemonconn.MetaRestartInPlace])
}
