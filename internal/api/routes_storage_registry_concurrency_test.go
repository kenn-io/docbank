package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/store"
)

func TestSavedWatchReservesCheckoutDestination(t *testing.T) { //nolint:paralleltest // shares the process-wide checkout semaphore
	s := checkoutService(t)
	s.creationLock = nil
	asset := checkoutPhoto(t, s, "photo.jpg", "photo")
	selection := store.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}
	source := t.TempDir()
	cfg := s.Config
	cfg.Server.APIKey = "test-key"
	s.Settings = NewLiveSettings(cfg)
	server := NewServer(Deps{Store: s.Store, Blobs: s.Blobs, VaultRoot: s.VaultRoot, Cfg: cfg, Settings: s.Settings, Gate: NewOperationGate()})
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
	external := t.TempDir()
	configPath := filepath.Join(s.VaultRoot, "config.toml")
	file, err := os.OpenFile(configPath, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteString("\n[[watch]]\nname = \"external\"\nsource = " + strconv.Quote(external) + "\ndestination = \"/External\"\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	attempt, _, _, root, err := s.Prepare(t.Context(), selection, external, 0)
	require.ErrorIs(t, err, store.ErrInvalidPhotoCheckout)
	require.ErrorContains(t, err, "destination overlaps")
	require.Empty(t, attempt.ID)
	require.Nil(t, root)
	attempt, _, _, root, err = s.Prepare(t.Context(), selection, source, 0)
	require.ErrorIs(t, err, store.ErrInvalidPhotoCheckout)
	require.ErrorContains(t, err, "destination overlaps")
	require.Empty(t, attempt.ID)
	require.Nil(t, root)
	require.NoError(t, os.WriteFile(configPath, []byte("invalid = ["), 0o600))
	attempt, _, _, root, err = s.Prepare(t.Context(), selection, external, 0)
	require.ErrorContains(t, err, "loading")
	require.Empty(t, attempt.ID)
	require.Nil(t, root)
	attempt, _, _, root, err = s.Prepare(t.Context(), selection, source, 0)
	require.ErrorContains(t, err, "loading")
	require.Empty(t, attempt.ID)
	require.Nil(t, root)
	attempt, _, _, root, err = s.Prepare(t.Context(), selection, t.TempDir(), 0)
	require.ErrorContains(t, err, "loading")
	require.Empty(t, attempt.ID)
	require.Nil(t, root)
}

func TestWatchSaveWaitsForCheckout(t *testing.T) { //nolint:paralleltest // shares the process-wide checkout semaphore from a synctest bubble
	for _, rebind := range []bool{false, true} {
		name := "creation"
		if rebind {
			name = "rebind"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := checkoutService(t)
				asset := checkoutPhoto(t, s, "photo.jpg", "photo")
				selection := store.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}
				source := t.TempDir()
				var prepared store.PhotoCheckout
				if rebind {
					checkout, _ := completedCheckout(t, s, selection)
					var snapshot bytes.Buffer
					require.NoError(t, s.Store.ExportMetadata(t.Context(), &snapshot))
					s = checkoutService(t)
					s.creationLock = nil
					require.NoError(t, s.Store.ImportMetadata(t.Context(), bytes.NewReader(snapshot.Bytes())))
					source = checkout.Destination
					var err error
					prepared, _, err = s.PrepareOperation(t.Context(), checkout.ID, store.StorageOperationKindPhotoCheckoutRebind, source)
					require.NoError(t, err)
				}
				s.creationLock = nil
				cfg := s.Config
				cfg.Server.APIKey = "test-key"
				server := NewServer(Deps{Store: s.Store, Blobs: s.Blobs, VaultRoot: s.VaultRoot, Cfg: cfg, Settings: NewLiveSettings(cfg), Gate: NewOperationGate()})
				t.Cleanup(server.Close)
				data, err := json.Marshal(config.WatchSettings{Name: "inbox", Source: source, Destination: "/Inbox", Tags: []string{}, Exclude: []string{}, ExcludePatterns: []string{}, DefaultExcludes: true})
				require.NoError(t, err)
				result := make(chan *httptest.ResponseRecorder, 1)
				s.Mutate = func(ctx context.Context, fn func() error) error {
					if rebind && creationMu.TryAcquire(1) {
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
						t.Fatalf("watch save completed before checkout %s", name)
					default:
					}
					return fn()
				}
				if rebind {
					require.NoError(t, s.RunInspection(t.Context(), prepared))
					<-result
				} else {
					checkout, _, _, root, err := s.Prepare(t.Context(), selection, source, 0)
					require.NoError(t, err)
					require.NotEmpty(t, checkout.ID)
					require.NoError(t, root.Close())
					response := <-result
					require.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
				}
			})
		})
	}
}
