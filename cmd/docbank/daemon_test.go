package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/packstore"

	docbank "go.kenn.io/docbank/docbank"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
)

func TestProcessingBackfillsRegisterOnceAndPublishPhotoState(t *testing.T) {
	catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	written, err := blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.JPEG(32, 24, color.White)))
	require.NoError(t, err)
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "synthetic-photo.jpg", written.Hash, written.Size, "image/jpeg",
		store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
	require.NoError(t, err)
	asset, err := catalog.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	prepared, err := catalog.PreparePhotoAuthored(t.Context(), store.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.NoError(t, err)
	require.Len(t, prepared.Targets, 1)
	_, err = catalog.EditPhotoAuthoredBatch(t.Context(), store.PhotoAuthoredBatch{Targets: []store.PhotoAuthoredEditTarget{store.PhotoAuthoredEditTarget{PhotoAuthoredTargetRevision: prepared.Targets[0].PhotoAuthoredTargetRevision}}, Patch: store.PhotoAuthoredPatch{Rating: new(4)}})
	require.NoError(t, err)
	logger := slog.New(slog.DiscardHandler)
	supervisor := jobs.New(t.Context(), logger)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, supervisor.Shutdown(ctx))
	})

	require.NoError(t, startProcessingJobs(
		supervisor, catalog, blobs, t.TempDir(), processing.NewRenditionRuntimeRegistry(),
		api.NewOperationGate(), logger,
	))
	registered := map[string]int{}
	for _, job := range supervisor.Snapshot() {
		if job.Name == "derive:document-events" || job.Name == "derive:document-people" || job.Name == "derive:photo-quality" || job.Name == "extract:photo-sidecars" {
			registered[job.Name]++
		}
	}
	require.Equal(t, map[string]int{"derive:document-events": 1, "derive:document-people": 1, "derive:photo-quality": 1, "extract:photo-sidecars": 1}, registered)
	emptyQuery, err := query.Parse([]byte(`{}`))
	require.NoError(t, err)
	// The safety-net timeout never fires; Settle returns once the lanes are idle.
	settleCtx, cancelSettle := context.WithTimeout(t.Context(), daemonStartTimeout)
	defer cancelSettle()
	require.NoError(t, supervisor.Settle(settleCtx))
	page, err := catalog.ListPhotoAssets(t.Context(), store.PhotoBrowseRequest{Query: emptyQuery}, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, node.CurrentVersionID, page.Items[0].ContentVersionID)
	signals := page.Items[0].Quality
	require.NotNil(t, signals)
	require.NoError(t, document.ValidatePhotoQualitySignals(*signals))
	assert.InDelta(t, 1, signals.Brightness, 0.01)
	assert.InDelta(t, 0, signals.Focus, 0.01)
	assert.InDelta(t, 1, signals.Blur, 0.01)
	prepared, err = catalog.PreparePhotoAuthored(t.Context(), store.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.NoError(t, err)
	require.Len(t, prepared.Targets, 1)
	assert.Equal(t, store.PhotoXMPStateSynced, prepared.Targets[0].XMP.State, "the registered sidecar lane syncs")
}

func TestWebOriginUsesDedicatedEphemeralLoopbackListeners(t *testing.T) {
	first, firstURL, err := listenWebOriginWithIdentity(
		t.Context(), "00000000000000000000000000000000")
	require.NoError(t, err)
	require.NoError(t, first.Close())
	second, secondURL, err := listenWebOriginWithIdentity(
		t.Context(), "01010101010101010101010101010101")
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })

	assert.NotEqual(t, firstURL, secondURL)
	for _, test := range []struct {
		listener net.Listener
		rawURL   string
		host     string
	}{
		{first, firstURL, "docbank-00000000000000000000000000000000.docbank.localhost"},
		{second, secondURL, "docbank-01010101010101010101010101010101.docbank.localhost"},
	} {
		u, err := url.Parse(test.rawURL)
		require.NoError(t, err)
		assert.Equal(t, test.host, u.Hostname())
		assert.Equal(t, "/", u.Path)
		assert.Empty(t, u.RawQuery)
		assert.Empty(t, u.Fragment)

		listener := test.listener
		host, port, err := net.SplitHostPort(listener.Addr().String())
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1", host)
		assert.NotEqual(t, "0", port)
		assert.Equal(t, port, u.Port())
	}

	disabled, disabledURL, err := listenWebOrigin(t.Context(), false)
	require.NoError(t, err)
	assert.Nil(t, disabled)
	assert.Empty(t, disabledURL)
}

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

func TestServeRecoversInterruptedRestoreBeforeInitializingVault(t *testing.T) {
	dir := t.TempDir()
	digest := ""
	handoff, err := blob.NewPrimaryRestoreHandoff(
		filepath.Join(dir, "blobs"),
		packstore.Ownership{
			Format: packstore.OwnershipFormatV1,
			Vault:  "50000000-0000-4000-8000-000000000001",
			Store:  "50000000-0000-4000-8000-000000000002",
			Epoch:  "50000000-0000-4000-8000-000000000003",
		},
		&digest,
	)
	require.NoError(t, err)
	require.NoError(t, handoff.Prepare(t.Context()))
	t.Setenv("DOCBANK_HOME", dir)

	startServe(t)
	waitForDaemon(t, dir)
	pending, err := blob.PrimaryRestoreHandoffPending(filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	assert.False(t, pending)
}

func TestConfiguredWatchStoresRejectOverlapBeforeDaemonStartup(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Watches = []config.WatchConfig{{
		Name: "inbox", Source: root, Destination: "/inbox",
	}}
	cfg.StoreBindings = map[string]config.StoreBindingConfig{
		"archive": {Kind: "filesystem", Path: root},
	}
	stores := []store.BlobStore{{
		ID:   "10000000-0000-4000-8000-000000000001",
		Name: "archive", Kind: "filesystem", Role: "secondary",
		Lifecycle: "active", Binding: "archive",
	}}

	err := validateConfiguredWatchStores(t.Context(), cfg, stores)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlaps filesystem store")
}

func TestServeAllowsMissingWatchSourceWithFilesystemStore(t *testing.T) {
	home := t.TempDir()
	storage := filepath.Join(t.TempDir(), "archive")
	configPath := filepath.Join(home, "config.toml")
	binding := "[store_bindings.archive]\nkind = \"filesystem\"\npath = " + strconv.Quote(filepath.ToSlash(storage)) + "\n"
	require.NoError(t, os.WriteFile(configPath, []byte(binding), 0o600))
	t.Setenv("DOCBANK_HOME", home)
	stop := startServe(t)
	out, err := runCLI(t, "storage", "add", "archive", "--binding", "archive", "--json")
	require.NoError(t, err)
	var preview api.BlobStorePreview
	require.NoError(t, json.Unmarshal([]byte(out), &preview))
	_, err = runCLI(t, "storage", "add", "--run", "--token", preview.PreviewToken)
	require.NoError(t, err)
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	_, err = connection.API().AddSettingsWatch(t.Context(), &apiclient.AddSettingsWatchRequestOptions{Body: &config.WatchSettings{
		Name: "inbox", Source: filepath.Join(t.TempDir(), "missing"), Destination: "/inbox",
		Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true,
	}})
	require.NoError(t, err)
	require.NoError(t, connection.Close())
	stop()
	startServe(t)
	waitForDaemon(t, home)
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

func TestServeServesAndShutsDownGracefully(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)

	stop := startServe(t)
	// Discover via the runtime record like a real client would.
	waitForDaemon(t, dir)

	// Second daemon on the same vault must refuse.
	err := runServe(context.Background())
	require.Error(t, err)

	embeddedConfig := docbank.Config{Root: t.TempDir(),
		Processing: docbank.ProcessingOptions{SpoolDirectory: filepath.Join(dir, "blobs", "tmp")}}
	embedded, err := docbank.New(t.Context(), embeddedConfig)
	if embedded != nil {
		t.Cleanup(func() { require.NoError(t, embedded.Close()) })
	}
	require.ErrorIs(t, err, docbank.ErrProcessingSpoolLocked)

	stop()
	// Record removed on shutdown.
	recs, err := daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	assert.Empty(t, recs)
	embedded, err = docbank.New(t.Context(), embeddedConfig)
	require.NoError(t, err)
	require.NoError(t, embedded.Close())
}

// TestServeRequiresKeyEvenWhenConfigIsKeyless is the regression test for the
// keyless-loopback finding: an unconfigured api_key must not mean
// "unauthenticated," even though it's still valid to leave api_key unset on
// a loopback bind. The daemon must generate an ephemeral key and require it
// on every authenticated route regardless of who's asking.
func TestServeRequiresKeyEvenWhenConfigIsKeyless(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)

	startServe(t)
	rec := waitForDaemon(t, dir)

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
}

func TestServeDiscoveryUsesStableProcessIdentity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	startServe(t)
	rec := waitForDaemon(t, dir)

	// Older records also carried a wall-clock estimate. In containers it can
	// change between reads even though the kernel process identity is unchanged.
	rec.Metadata["create_time"] = "1"
	_, err := daemonconn.RuntimeStore(dir).Write(rec)
	require.NoError(t, err)

	_, err = runCLI(t, "ls", "/")
	require.NoError(t, err, "a CLI read must reuse the running daemon")
}

// Fresh SQLite initialization and shutdown can each exceed ten seconds on busy
// Windows CI runners. These tests check daemon behavior, not performance.
const (
	daemonStartTimeout    = time.Minute
	daemonShutdownTimeout = 30 * time.Second
)

// startServe runs the daemon until stop or test cleanup, whichever comes first,
// and waits for it to exit so TempDir removal never races a live daemon. It
// returns once the daemon reports it is ready to serve.
func startServe(t *testing.T) (stop func()) {
	t.Helper()
	stop, _ = startServeReady(t)
	return stop
}

// testDaemons maps the DOCBANK_HOME of each running in-process test daemon to
// what it reported when it became ready.
var testDaemons sync.Map

// startServeReady is startServe that also returns the ready daemon's handle.
func startServeReady(t *testing.T) (stop func(), daemon serveReady) {
	t.Helper()
	home := os.Getenv("DOCBANK_HOME")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ready := make(chan serveReady, 1)
	go func() { done <- serveDaemon(ctx, func(r serveReady) { ready <- r }) }()
	stop = sync.OnceFunc(func() {
		testDaemons.Delete(home)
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
		case <-time.After(daemonShutdownTimeout):
			require.Fail(t, "daemon did not shut down")
		}
	})
	t.Cleanup(stop)
	select {
	case daemon = <-ready:
	case err := <-done:
		require.FailNow(t, "daemon exited before becoming ready", "%v", err)
	case <-time.After(daemonStartTimeout):
		require.FailNow(t, "daemon never became ready")
	}
	testDaemons.Store(home, daemon)
	return stop, daemon
}

// wakeDaemon asks the in-process daemon's parked workers to poll now. Use it
// when the work a test starts blocks on something the test releases later.
func wakeDaemon(t *testing.T) {
	t.Helper()
	value, _ := testDaemons.Load(os.Getenv("DOCBANK_HOME"))
	daemon, ok := value.(serveReady)
	require.True(t, ok, "no in-process daemon serves DOCBANK_HOME")
	daemon.jobs.Wake()
}

// settleDaemon waits until the in-process daemon serving DOCBANK_HOME has no
// background work left that its workers can do now.
func settleDaemon(t *testing.T) {
	t.Helper()
	value, _ := testDaemons.Load(os.Getenv("DOCBANK_HOME"))
	daemon, ok := value.(serveReady)
	require.True(t, ok, "no in-process daemon serves DOCBANK_HOME")
	// The timeout is a safety net for a hung worker; Settle never waits for it.
	ctx, cancel := context.WithTimeout(t.Context(), daemonStartTimeout)
	defer cancel()
	require.NoError(t, daemon.jobs.Settle(ctx))
	if pending := daemon.jobs.PendingRetries(); len(pending) > 0 {
		t.Logf("settled with work waiting for a retry time: %v", pending)
	}
}

// waitForDaemon discovers the ready daemon through its runtime record like a
// real client and checks that it serves health checks.
func waitForDaemon(t *testing.T, dir string) kitdaemon.RuntimeRecord {
	t.Helper()
	recs, err := daemonconn.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, recs, 1)
	rec := recs[0]
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/health", nil)
	require.NoError(t, err)
	resp, err := (&http.Client{Timeout: daemonStartTimeout}).Do(request)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return rec
}

func newCheckoutReservationFixture(t *testing.T) (*store.Store, string, string, string) {
	t.Helper()
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "photo.jpg", strings.Repeat("a", 64), 20, "image/jpeg")
	require.NoError(t, err)
	asset, err := catalog.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	destination := filepath.Join(t.TempDir(), "checkout")
	require.NoError(t, os.Mkdir(destination, 0o700))
	checkout, operation, _, err := catalog.CreatePhotoCheckout(t.Context(), store.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, destination, "", 0)
	require.NoError(t, err)
	return catalog, checkout.ID, operation.ID, destination
}

func TestConfiguredCheckoutValidationDefersOnlyOverlappingBindings(t *testing.T) {
	t.Parallel()
	catalog, checkoutID, operationID, destination := newCheckoutReservationFixture(t)
	defer func() { require.NoError(t, catalog.Close()) }()
	require.NoError(t, catalog.FinishPhotoCheckout(t.Context(), checkoutID, operationID, store.StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour)))
	_, err := catalog.RetirePhotoCheckout(t.Context(), checkoutID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(destination, "edited.jpg"), []byte("copy"), 0o600))
	check := func(ctx context.Context, binding config.StoreBindingConfig) error {
		return validateCheckoutBinding(ctx, catalog, binding)
	}
	cfg := config.Default()
	cfg.StoreBindings = map[string]config.StoreBindingConfig{
		"archive": {Kind: "filesystem", Path: destination},
		"other":   {Kind: "filesystem", Path: t.TempDir()},
		"missing": {Kind: "filesystem", Path: filepath.Join(destination, "missing")},
	}
	stores := []store.BlobStore{
		{ID: "other", Name: "other", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "other"},
		{ID: "missing", Name: "missing", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "missing"},
	}
	// A watch over the copies waits in its own watcher, not at startup.
	cfg.Watches = []config.WatchConfig{{Name: "checkout", Source: destination}}
	specs, err := validateConfiguredCheckoutStartup(t.Context(), cfg, stores, check)
	require.NoError(t, err)
	for _, spec := range specs {
		if spec.ID == "missing" {
			require.NotEmpty(t, spec.UnavailableReason)
		} else {
			require.Empty(t, spec.UnavailableReason)
		}
	}

	stores = append(stores, store.BlobStore{ID: "archive", Name: "archive", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "archive"})
	specs, err = validateConfiguredCheckoutStartup(t.Context(), cfg, stores, check)
	require.NoError(t, err)
	require.Contains(t, specs[len(specs)-1].UnavailableReason, checkoutID)
	err = check(t.Context(), cfg.StoreBindings["archive"])
	require.ErrorIs(t, err, errCheckoutPathOverlap)
	require.ErrorContains(t, err, checkoutID)
	require.ErrorContains(t, err, fmt.Sprintf("\"%s\"", destination))
}

func TestConfiguredCheckoutStartupDefersSlowBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog, _, _, _ := newCheckoutReservationFixture(t)
		t.Cleanup(func() { require.NoError(t, catalog.Close()) })
		cfg := config.Default()
		cfg.StoreBindings = map[string]config.StoreBindingConfig{
			"moderate": {Kind: "filesystem", Path: t.TempDir()},
			"slow":     {Kind: "filesystem", Path: t.TempDir()},
			"fast":     {Kind: "filesystem", Path: t.TempDir()},
		}
		var fastChecked atomic.Bool
		check := func(ctx context.Context, binding config.StoreBindingConfig) error {
			if binding.Path == cfg.StoreBindings["slow"].Path {
				<-ctx.Done()
				return fmt.Errorf("checking separation from checkout slow: %w", ctx.Err())
			}
			if binding.Path == cfg.StoreBindings["moderate"].Path {
				select {
				case <-time.After(300 * time.Millisecond):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			fastChecked.Store(true)
			return nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*checkoutStartupTimeout)
		defer cancel()
		specs, err := validateConfiguredCheckoutStartup(ctx, cfg, []store.BlobStore{
			{ID: "moderate", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "moderate"},
			{ID: "slow", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "slow"},
			{ID: "fast", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "fast"},
		}, check)
		require.NoError(t, err)
		require.NoError(t, ctx.Err())
		require.True(t, fastChecked.Load())
		require.Empty(t, specs[0].UnavailableReason)
		require.Contains(t, specs[1].UnavailableReason, "checking separation from checkout slow")
		require.Empty(t, specs[2].UnavailableReason)
		registry := blob.NewRegistry(ctx, catalog.VaultID(), cfg.StoreBindings, specs)
		t.Cleanup(func() { require.NoError(t, registry.Close()) })
		require.Contains(t, registry.Refresh(ctx, "slow").Detail, "checking separation from checkout slow")
	})
}

func TestConfiguredCheckoutStartupAbandonsStuckBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Default()
		cfg.StoreBindings = map[string]config.StoreBindingConfig{
			"stuck": {Kind: "filesystem", Path: t.TempDir()},
			"fast":  {Kind: "filesystem", Path: t.TempDir()},
		}
		// Models a filesystem call on a hung mount, which never sees cancellation.
		release := make(chan struct{})
		defer close(release)
		check := func(_ context.Context, binding config.StoreBindingConfig) error {
			if binding.Path == cfg.StoreBindings["stuck"].Path {
				<-release
			}
			return nil
		}
		started := time.Now()
		specs, err := validateConfiguredCheckoutStartup(t.Context(), cfg, []store.BlobStore{
			{ID: "stuck", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "stuck"},
			{ID: "fast", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "fast"},
		}, check)
		require.NoError(t, err)
		require.Equal(t, checkoutStartupTimeout+checkoutAbandonGrace, time.Since(started))
		require.Contains(t, specs[0].UnavailableReason, context.DeadlineExceeded.Error())
		require.Empty(t, specs[1].UnavailableReason)
	})
}

func TestCheckoutValidationDefersInternalDeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	err := validateCheckoutPathSnapshot(ctx, []store.PhotoCheckout{{ID: "checkout-a", Destination: t.TempDir()}}, t.TempDir())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "checking separation from checkout checkout-a:")
	require.True(t, checkoutValidationPending(t.Context(), err))
	for _, tc := range []struct {
		name    string
		err     error
		parent  error
		pending bool
	}{
		{name: "traversal deadline", err: fmt.Errorf("traversing checkout: %w", context.DeadlineExceeded), pending: true},
		{name: "unavailable directory", err: &os.PathError{Op: "open", Path: "checkout", Err: os.ErrPermission}, pending: true},
		{name: "parent cancelled", err: context.DeadlineExceeded, parent: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if errors.Is(tc.parent, context.Canceled) {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			require.Equal(t, tc.pending, checkoutValidationPending(ctx, tc.err))
		})
	}
}

func TestCheckoutBindingValidationPersistsFolderReuseAcrossRestart(t *testing.T) {
	t.Parallel()
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "photo.jpg", strings.Repeat("a", 64), 20, "image/jpeg")
	require.NoError(t, err)
	asset, err := catalog.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	destination := t.TempDir()
	checkout, operation, _, err := catalog.CreatePhotoCheckout(t.Context(), store.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, destination, "", 0)
	require.NoError(t, err)
	require.NoError(t, catalog.FinishPhotoCheckout(t.Context(), checkout.ID, operation.ID, store.StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour)))
	_, err = catalog.RetirePhotoCheckout(t.Context(), checkout.ID)
	require.NoError(t, err)
	binding := config.StoreBindingConfig{Kind: "filesystem", Path: destination}
	check := func(ctx context.Context, binding config.StoreBindingConfig) error {
		return validateCheckoutBinding(ctx, catalog, binding)
	}
	require.NoError(t, check(t.Context(), binding))
	require.NoError(t, blob.EnsureFilesystemNamespace(destination))
	require.NoError(t, catalog.Close())
	catalog, err = store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	check = func(ctx context.Context, binding config.StoreBindingConfig) error {
		return validateCheckoutBinding(ctx, catalog, binding)
	}
	require.NoError(t, check(t.Context(), binding), "a new daemon must accept the reused store folder")
}

func TestCheckoutValidationBacksOffAndLogsChangedErrors(t *testing.T) {
	for _, succeeds := range []bool{false, true} {
		t.Run(fmt.Sprintf("success=%t", succeeds), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var log bytes.Buffer
				var readable atomic.Bool
				attempts := 0
				var times []time.Time
				done := make(chan error, 1)
				go func() {
					done <- waitForCheckoutValidation(ctx, func(context.Context) error {
						if readable.Load() {
							return nil
						}
						attempts++
						times = append(times, time.Now())
						if attempts > 6 {
							return errors.New("folder changed")
						}
						return fmt.Errorf("folder holds copies: %w", context.DeadlineExceeded)
					}, slog.New(slog.NewTextHandler(&log, nil)))
				}()
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("admission finished before validation succeeded: %v", err)
				default:
				}
				if succeeds {
					readable.Store(true)
					require.NoError(t, <-done)
				} else {
					cancel()
					require.ErrorIs(t, <-done, context.Canceled)
				}
				require.Equal(t, 1, strings.Count(log.String(), "folder holds copies"))
				require.Equal(t, 1, strings.Count(log.String(), "folder changed"))
				require.Less(t, attempts, 25, "a permanent wait must back off")
				require.Greater(t, times[2].Sub(times[1]), times[1].Sub(times[0]))
				require.Equal(t, 30*time.Second, times[len(times)-1].Sub(times[len(times)-2]))
			})
		})
	}
}

func TestCheckoutValidationReportsBusyAndWorkIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		attempts := 0
		require.NoError(t, supervisor.Start("checkout:startup:archive", func(ctx context.Context) error {
			return waitForCheckoutValidation(ctx, func(context.Context) error {
				assert.True(t, supervisor.Snapshot()[0].Busy)
				attempts++
				if attempts == 3 {
					return nil
				}
				return os.ErrNotExist
			}, slog.New(slog.DiscardHandler))
		}))
		synctest.Wait()
		require.Equal(t, 1, attempts)
		assert.False(t, supervisor.Snapshot()[0].Busy)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, 2, attempts)
		assert.False(t, supervisor.Snapshot()[0].Busy)
		assert.GreaterOrEqual(t, supervisor.WorkIdleFor(), time.Second)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Equal(t, 3, attempts)
		assert.Less(t, supervisor.WorkIdleFor(), time.Second, "a successful check restarts the idle window")
		require.NoError(t, supervisor.Shutdown(context.Background()))
	})
}

func TestCheckoutStartupMissingStoreWaitsUntilSeparated(t *testing.T) {
	catalog, checkoutID, operationID, destination := newCheckoutReservationFixture(t)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	require.NoError(t, catalog.FinishPhotoCheckout(t.Context(), checkoutID, operationID, store.StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour)))
	_, err := catalog.RetirePhotoCheckout(t.Context(), checkoutID)
	require.NoError(t, err)
	copyPath := filepath.Join(destination, "edited.jpg")
	require.NoError(t, os.WriteFile(copyPath, []byte("copy"), 0o600))
	storePath := filepath.Join(destination, "missing")
	parked := filepath.Join(t.TempDir(), "parked")
	cfg := config.Default()
	cfg.StoreBindings = map[string]config.StoreBindingConfig{"archive": {Kind: "filesystem", Path: storePath}}
	const storeID = "20000000-0000-4000-8000-000000000001"
	const epoch = "30000000-0000-4000-8000-000000000001"
	require.NoError(t, blob.EnsureFilesystemNamespace(storePath))
	backend, err := blob.NewFilesystemBackend(storePath, nil)
	require.NoError(t, err)
	require.NoError(t, backend.ReplaceOwnership(t.Context(), packstore.Ownership{Format: packstore.OwnershipFormatV1, Vault: catalog.VaultID(), Store: storeID, Epoch: epoch}, nil))
	require.NoError(t, backend.Close())
	require.NoError(t, os.Rename(storePath, parked))
	stores := []store.BlobStore{{ID: storeID, Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "archive", OwnershipEpoch: epoch}}
	specs, err := validateConfiguredCheckoutStartup(t.Context(), cfg, stores, func(ctx context.Context, binding config.StoreBindingConfig) error {
		return validateCheckoutBinding(ctx, catalog, binding)
	})
	require.NoError(t, err)
	require.NotEmpty(t, specs[0].UnavailableReason)
	registry := blob.NewRegistry(t.Context(), catalog.VaultID(), cfg.StoreBindings, specs)
	t.Cleanup(func() { require.NoError(t, registry.Close()) })
	_, attached := registry.Backend(storeID)
	require.False(t, attached, "a missing store must stay unattached until checkout validation succeeds")
	now := time.Now()
	// The validation job retries on its backoff timers, so it runs on fake time.
	synctest.Test(t, func(t *testing.T) {
		// Start the bubble's clock at the real time the checkout rows use.
		time.Sleep(time.Until(now))
		supervisor := jobs.New(t.Context(), nil)
		require.NoError(t, startCheckoutStoreWaits(supervisor, registry, specs, cfg, catalog, slog.Default()))
		// A returning store stays held while checkout copies protect its parent,
		// across many validation attempts.
		require.NoError(t, os.Rename(parked, storePath))
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		_, attached = registry.Backend(storeID)
		require.False(t, attached, "checkout copies must keep a returning store unattached")
		// Clear the retired destination before reusing it for store data.
		require.NoError(t, os.Rename(storePath, parked))
		require.NoError(t, os.Rename(copyPath, filepath.Join(t.TempDir(), "edited.jpg")))
		require.NoError(t, validateCheckoutBinding(t.Context(), catalog, cfg.StoreBindings["archive"]))
		require.NoError(t, os.Rename(parked, storePath))
		// The longest backoff between validation attempts is 30 seconds.
		time.Sleep(time.Minute)
		synctest.Wait()
		_, attached = registry.Backend(storeID)
		require.True(t, attached, "a separated store attaches at the next validation")
		require.Equal(t, blob.StoreOnline, registry.Observation(storeID).State)
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}

func TestDaemonWakesPDFReadersAndRenditionWorker(t *testing.T) {
	name, profile, err := processing.NewPDFTextProfile()
	require.NoError(t, err)
	for _, reader := range []string{name, "scanned-pdf"} {
		t.Run(reader, func(t *testing.T) {
			catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, catalog.Close()) })
			blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(t.TempDir(), "blobs"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, blobs.Close()) })
			gate := api.NewOperationGate()
			registry := processing.NewRenditionRuntimeRegistry()
			service, err := processing.NewService(t.Context(), processing.ServiceConfig{
				Catalog: catalog, Blobs: blobs, Gate: gate, RenditionRuntimes: registry, SpoolDirectory: t.TempDir(),
				Profiles: map[string]processing.ProfileConfig{name: profile, reader: profile},
			})
			require.NoError(t, err)
			t.Cleanup(service.Stop)
			runner := &processing.PDFTextRunner{Service: service, Profile: reader}
			require.NoError(t, (&processing.PDFTextRunner{Service: service}).Initialize(t.Context()))
			active, err := service.ProfileConsentActive(t.Context(), reader)
			require.NoError(t, err)
			require.True(t, active)
			written, err := blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDFTextPages([]string{"searchable"}, false)))
			require.NoError(t, err)
			encoding, err := written.EncodingName()
			require.NoError(t, err)
			synctest.Test(t, func(t *testing.T) {
				supervisor := jobs.New(t.Context(), nil)
				defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
				require.NoError(t, startRenditionWorker(supervisor, catalog, blobs, registry, 0, gate, slog.Default()))
				require.NoError(t, supervisor.StartWorker("pdf", func(ctx context.Context) error { return runner.Backfill(ctx, slog.Default()) }))
				time.Sleep(1500 * time.Millisecond)
				synctest.Wait()
				_, err := catalog.CreateFile(t.Context(), catalog.RootID(), "new.pdf", written.Hash, written.Size, "application/pdf",
					store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
				require.NoError(t, err)
				synctest.Wait()
				pending, err := runner.Pending(t.Context())
				require.NoError(t, err)
				require.False(t, pending)
			})
		})
	}
}
