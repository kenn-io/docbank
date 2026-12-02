package api

import (
	"bytes"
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
