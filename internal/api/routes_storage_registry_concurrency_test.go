package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/store"
)

func TestStorageRegistrationSerializesConcurrentWatchSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		source := t.TempDir()
		namespace := filepath.Join(source, "archive")
		catalog, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, catalog.Close()) })
		blobsDir := filepath.Join(root, "blobs")
		require.NoError(t, os.MkdirAll(filepath.Join(blobsDir, "tmp"), 0o700))
		blobs, err := blob.New(store.NewPackCatalog(catalog), blobsDir)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, blobs.Close()) })
		cfg := config.Default()
		cfg.Server.APIKey = "test-key"
		cfg.StoreBindings = map[string]config.StoreBindingConfig{"archive": {Kind: "filesystem", Path: namespace}}
		registry := blob.NewRegistry(t.Context(), catalog.VaultID(), cfg.StoreBindings, nil)
		t.Cleanup(func() { require.NoError(t, registry.Close()) })
		settings := NewLiveSettings(cfg)
		gate := NewOperationGate()
		server := NewServer(Deps{Store: catalog, Blobs: blobs, VaultRoot: root, Cfg: cfg, Settings: settings, Gate: gate, BlobRegistry: registry})
		t.Cleanup(server.Close)
		request := func(path string, body any, started chan<- struct{}) *httptest.ResponseRecorder {
			data, err := json.Marshal(body)
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1"+path, bytes.NewReader(data))
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("X-Api-Key", cfg.Server.APIKey)
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			if started != nil {
				close(started)
			}
			server.Handler().ServeHTTP(response, req)
			return response
		}
		previewResponse := request("/api/v1/storage/stores/preview", map[string]any{"name": "archive", "binding": "archive"}, nil)
		require.Equal(t, http.StatusOK, previewResponse.Code, previewResponse.Body.String())
		var preview BlobStorePreview
		require.NoError(t, json.Unmarshal(previewResponse.Body.Bytes(), &preview))

		// Hold admission until registration has taken the settings lock and
		// reached the mutation gate, then queue the conflicting watch save.
		gate.admission.Lock()
		registration := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			registration <- request("/api/v1/storage/stores", map[string]any{"preview_token": preview.PreviewToken}, nil)
		}()
		locked := false
		for range 100000 {
			if !settings.writeMu.TryLock() {
				locked = true
				break
			}
			settings.writeMu.Unlock()
			runtime.Gosched()
		}
		if !locked {
			gate.admission.Unlock()
			<-registration
			t.Fatal("registration did not take the settings lock")
		}
		watch := make(chan *httptest.ResponseRecorder, 1)
		started := make(chan struct{})
		go func() {
			watch <- request("/api/v1/settings/watches", config.WatchSettings{Name: "inbox", Source: source, Destination: "/Inbox", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true}, started)
		}()
		<-started
		gate.admission.Unlock()
		registered := <-registration
		require.Equal(t, http.StatusOK, registered.Code, registered.Body.String())
		saved := <-watch
		require.Equal(t, http.StatusUnprocessableEntity, saved.Code, saved.Body.String())
		require.Contains(t, saved.Body.String(), "overlaps storage binding")
		watches, err := config.Load(root)
		require.NoError(t, err)
		require.Empty(t, watches.Watches)
		stores, err := catalog.BlobStores(t.Context())
		require.NoError(t, err)
		require.Len(t, stores, 2)
	})
}

func TestSavedWatchReservesCheckoutDestination(t *testing.T) {
	s := checkoutService(t)
	s.creationLock = nil
	asset := checkoutPhoto(t, s, "photo.jpg", "photo")
	selection := store.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}
	checkout, _ := completedCheckout(t, s, selection)
	var snapshot bytes.Buffer
	require.NoError(t, s.Store.ExportMetadata(t.Context(), &snapshot))
	s = checkoutService(t)
	s.creationLock = nil
	require.NoError(t, s.Store.ImportMetadata(t.Context(), bytes.NewReader(snapshot.Bytes())))
	source := t.TempDir()
	cfg := s.Config
	cfg.Server.APIKey = "test-key"
	server := NewServer(Deps{Store: s.Store, Blobs: s.Blobs, VaultRoot: s.VaultRoot, Cfg: cfg, Settings: NewLiveSettings(cfg), Gate: NewOperationGate()})
	t.Cleanup(server.Close)
	data, err := json.Marshal(config.WatchSettings{Name: "inbox", Source: source, Destination: "/Inbox", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/api/v1/settings/watches", bytes.NewReader(data))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Api-Key", cfg.Server.APIKey)
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, req)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	_, _, _, root, err := s.Prepare(t.Context(), selection, source, 0)
	require.ErrorContains(t, err, "destination overlaps")
	require.Nil(t, root)
	_, _, err = s.PrepareOperation(t.Context(), checkout.ID, store.StorageOperationKindPhotoCheckoutRebind, source)
	require.ErrorContains(t, err, "destination overlaps")
}

func TestWatchSaveWaitsForCheckoutCreation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := checkoutService(t)
		s.creationLock = nil
		asset := checkoutPhoto(t, s, "photo.jpg", "photo")
		selection := store.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}
		source := t.TempDir()
		cfg := s.Config
		cfg.Server.APIKey = "test-key"
		server := NewServer(Deps{Store: s.Store, Blobs: s.Blobs, VaultRoot: s.VaultRoot, Cfg: cfg, Settings: NewLiveSettings(cfg), Gate: NewOperationGate()})
		t.Cleanup(server.Close)
		data, err := json.Marshal(config.WatchSettings{Name: "inbox", Source: source, Destination: "/Inbox", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true})
		require.NoError(t, err)
		result := make(chan *httptest.ResponseRecorder, 1)
		s.Mutate = func(ctx context.Context, fn func() error) error {
			go func() {
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/api/v1/settings/watches", bytes.NewReader(data))
				req.RemoteAddr = "127.0.0.1:1234"
				req.Header.Set("X-Api-Key", cfg.Server.APIKey)
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				server.Handler().ServeHTTP(response, req)
				result <- response
			}()
			synctest.Wait()
			select {
			case <-result:
				t.Fatal("watch save completed before checkout creation")
			default:
			}
			return fn()
		}
		_, _, _, root, err := s.Prepare(t.Context(), selection, source, 0)
		require.NoError(t, err)
		require.NoError(t, root.Close())
		response := <-result
		require.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
	})
}

func TestWatchSaveWaitsForCheckoutRebind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := checkoutService(t)
		asset := checkoutPhoto(t, s, "photo.jpg", "photo")
		checkout, _ := completedCheckout(t, s, store.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}})
		var snapshot bytes.Buffer
		require.NoError(t, s.Store.ExportMetadata(t.Context(), &snapshot))
		s = checkoutService(t)
		s.creationLock = nil
		require.NoError(t, s.Store.ImportMetadata(t.Context(), bytes.NewReader(snapshot.Bytes())))
		source := checkout.Destination
		cfg := s.Config
		cfg.Server.APIKey = "test-key"
		server := NewServer(Deps{Store: s.Store, Blobs: s.Blobs, VaultRoot: s.VaultRoot, Cfg: cfg, Settings: NewLiveSettings(cfg), Gate: NewOperationGate()})
		t.Cleanup(server.Close)
		data, err := json.Marshal(config.WatchSettings{Name: "inbox", Source: source, Destination: "/Inbox", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true})
		require.NoError(t, err)
		prepared, _, err := s.PrepareOperation(t.Context(), checkout.ID, store.StorageOperationKindPhotoCheckoutRebind, source)
		require.NoError(t, err)
		result := make(chan *httptest.ResponseRecorder, 1)
		s.Mutate = func(ctx context.Context, fn func() error) error {
			if creationMu.TryAcquire(1) {
				creationMu.Release(1)
				return fn()
			}
			go func() {
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/api/v1/settings/watches", bytes.NewReader(data))
				req.RemoteAddr = "127.0.0.1:1234"
				req.Header.Set("X-Api-Key", cfg.Server.APIKey)
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				server.Handler().ServeHTTP(response, req)
				result <- response
			}()
			synctest.Wait()
			select {
			case <-result:
				t.Fatal("watch save completed before checkout rebind")
			default:
			}
			return fn()
		}
		err = s.RunInspection(t.Context(), prepared)
		require.NoError(t, err)
		response := <-result
		require.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
	})
}
