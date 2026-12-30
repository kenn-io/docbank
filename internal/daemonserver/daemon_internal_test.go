package daemonserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/packstore"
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
		corestore.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
	require.NoError(t, err)
	asset, err := catalog.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	prepared, err := catalog.PreparePhotoAuthored(t.Context(), photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.NoError(t, err)
	require.Len(t, prepared.Targets, 1)
	_, err = catalog.EditPhotoAuthoredBatch(t.Context(), photostore.PhotoAuthoredBatch{Targets: []photostore.PhotoAuthoredEditTarget{photostore.PhotoAuthoredEditTarget{PhotoAuthoredTargetRevision: prepared.Targets[0].PhotoAuthoredTargetRevision}}, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}})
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
	settleCtx, cancelSettle := context.WithTimeout(t.Context(), packagetest.DaemonStartTimeout)
	defer cancelSettle()
	require.NoError(t, supervisor.Settle(settleCtx))
	page, err := catalog.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: emptyQuery}, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, node.CurrentVersionID, page.Items[0].ContentVersionID)
	signals := page.Items[0].Quality
	require.NotNil(t, signals)
	require.NoError(t, document.ValidatePhotoQualitySignals(*signals))
	assert.InDelta(t, 1, signals.Brightness, 0.01)
	assert.InDelta(t, 0, signals.Focus, 0.01)
	assert.InDelta(t, 1, signals.Blur, 0.01)
	prepared, err = catalog.PreparePhotoAuthored(t.Context(), photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.NoError(t, err)
	require.Len(t, prepared.Targets, 1)
	assert.Equal(t, photostore.PhotoXMPStateSynced, prepared.Targets[0].XMP.State, "the registered sidecar lane syncs")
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

func TestConfiguredWatchStoresRejectOverlapBeforeDaemonStartup(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Watches = []config.WatchConfig{{
		Name: "inbox", Source: root, Destination: "/inbox",
	}}
	cfg.StoreBindings = map[string]config.StoreBindingConfig{
		"archive": {Kind: "filesystem", Path: root},
	}
	stores := []corestore.BlobStore{{
		ID:   "10000000-0000-4000-8000-000000000001",
		Name: "archive", Kind: "filesystem", Role: "secondary",
		Lifecycle: "active", Binding: "archive",
	}}

	err := validateConfiguredWatchStores(t.Context(), cfg, stores)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlaps filesystem store")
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
	checkout, operation, _, err := catalog.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, destination, "", 0)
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
	stores := []corestore.BlobStore{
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

	stores = append(stores, corestore.BlobStore{ID: "archive", Name: "archive", Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "archive"})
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
		specs, err := validateConfiguredCheckoutStartup(ctx, cfg, []corestore.BlobStore{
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
		specs, err := validateConfiguredCheckoutStartup(t.Context(), cfg, []corestore.BlobStore{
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
	err := validateCheckoutPathSnapshot(ctx, []photostore.PhotoCheckout{{ID: "checkout-a", Destination: t.TempDir()}}, t.TempDir())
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
	checkout, operation, _, err := catalog.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, destination, "", 0)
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
	stores := []corestore.BlobStore{{ID: storeID, Kind: "filesystem", Role: "secondary", Lifecycle: "active", Binding: "archive", OwnershipEpoch: epoch}}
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
	if !packagetest.RunIsolated(t) {
		return
	}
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
					corestore.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
				require.NoError(t, err)
				synctest.Wait()
				pending, err := runner.Pending(t.Context())
				require.NoError(t, err)
				require.False(t, pending)
			})
		})
	}
}
