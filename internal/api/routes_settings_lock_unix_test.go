//go:build unix

package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"golang.org/x/sys/unix"
)

func TestSettingsReadersDuringSlowBackupFolder(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	folder := t.TempDir()
	pipe := filepath.Join(folder, "config.toml")
	require.NoError(t, unix.Mkfifo(pipe, 0o600))
	cfg := config.Default()
	cfg.Server.APIKey = "test-key"
	settings := NewLiveSettings(cfg)
	server := NewServer(Deps{Cfg: cfg, Settings: settings, VaultRoot: root})
	t.Cleanup(server.Close)
	opened := make(chan error, 1)
	release := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(pipe, os.O_WRONLY, 0)
		opened <- err
		if err != nil {
			return
		}
		<-release
		_, err = f.WriteString("invalid = [\n")
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		writerDone <- err
	}()
	body := []byte(`{"backup_folder":` + strconv.Quote(folder) + `}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "http://127.0.0.1/api/v1/settings", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Api-Key", "test-key")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.Handler().ServeHTTP(response, req)
		close(done)
	}()
	require.NoError(t, <-opened)
	available := settings.mu.TryRLock()
	var readStatus int
	if available {
		settings.mu.RUnlock()
		read := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1/api/v1/settings", nil)
		read.RemoteAddr = "127.0.0.1:1234"
		read.Header.Set("X-Api-Key", "test-key")
		readResponse := httptest.NewRecorder()
		server.Handler().ServeHTTP(readResponse, read)
		readStatus = readResponse.Code
	}
	close(release)
	require.NoError(t, <-writerDone)
	<-done
	require.True(t, available, "a slow backup folder blocked settings readers")
	require.Equal(t, http.StatusOK, readStatus)
	require.Equal(t, http.StatusUnprocessableEntity, response.Code)
}
