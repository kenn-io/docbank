package api_test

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

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
)

func TestBrowserRestartRefusedWithoutPendingRestart(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	res, body := do(t, ts, http.MethodPost, "/api/v1/settings/restart", headers, map[string]any{})
	require.Equal(t, http.StatusConflict, res.StatusCode, body)
}

func TestBrowserRestartWhenPending(t *testing.T) {
	t.Parallel()
	called := false
	ts, _ := newTestServer(t, func(d *api.Deps) {
		d.LocalTextStatus = func(context.Context) (api.LocalTextStatus, error) {
			return api.LocalTextStatus{RestartRequired: true}, nil
		}
		d.RestartForSettings = func(context.Context) (string, error) { called = true; return "http://127.0.0.1:1234/capability/", nil }
	})
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	res, body := do(t, ts, http.MethodPost, "/api/v1/settings/restart", headers, nil)
	require.Equal(t, http.StatusAccepted, res.StatusCode, body)
	var result struct {
		ProgressURL string `json:"progress_url"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &result))
	require.Equal(t, "http://127.0.0.1:1234/capability/", result.ProgressURL)
	require.True(t, called)
}

func TestSettingsRejectsVaultOverlaps(t *testing.T) {
	t.Parallel()
	ts, live := newTestServer(t, nil)
	root := filepath.Dir(live.DBPath)
	for _, folder := range []string{root, filepath.Join(root, "blobs", "backup"), filepath.Dir(root)} {
		res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": folder})
		require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(t.TempDir(), "vault-alias")
		require.NoError(t, os.Symlink(root, alias))
		res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": alias})
		require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
	}
	_, err := os.Stat(filepath.Join(root, "config.toml"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestSettingsPreservesRepositoryOpenError(t *testing.T) {
	t.Parallel()
	repo := filepath.Join(t.TempDir(), "backup")
	require.NoError(t, os.Mkdir(repo, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "config.toml"), []byte("min_reader_version = 999999\n"), 0o600))
	ts, _ := newTestServer(t, nil)
	res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
	require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
	require.Contains(t, body, "upgrade the reader")
}

func TestSettingsRejectsNonemptyBackupFolder(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "existing.txt"), []byte("data"), 0o600))
	ts, _ := newTestServer(t, nil)
	res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
	require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
	require.Contains(t, body, "empty folder")
	require.NoFileExists(t, filepath.Join(repo, "config.toml"))
}

func TestBackupMissingFolderPreservesCLIError(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	res, body := do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil, map[string]any{})
	require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
	require.Contains(t, body, "no backup repository configured; pass repo or set [backup] repo in config.toml")
}

func TestBrowserBackupRequestsUseSelectedRepository(t *testing.T) {
	t.Parallel()
	repo := filepath.Join(t.TempDir(), "backup")
	ts, _ := newTestServer(t, nil)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	res, body := do(t, ts, http.MethodPut, "/api/v1/settings", headers, map[string]any{"backup_folder": repo})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", headers, map[string]any{})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", headers, map[string]any{"repo": repo})
	require.Equal(t, http.StatusForbidden, res.StatusCode, body)
	res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", headers, map[string]any{"force_unlock": true})
	require.Equal(t, http.StatusForbidden, res.StatusCode, body)
}

func TestSettingsRejectsAnotherVaultsRepository(t *testing.T) {
	t.Parallel()
	repo := filepath.Join(t.TempDir(), "backup")
	first, _ := newTestServer(t, nil)
	res, body := do(t, first, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	second, _ := newTestServer(t, nil)
	res, body = do(t, second, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
	require.Equal(t, http.StatusConflict, res.StatusCode, body)
}

func TestSettingsRejectsRemoteFolderChange(t *testing.T) {
	t.Parallel()
	ts, live := newTestServer(t, nil)
	repo := filepath.Join(t.TempDir(), "backup")
	data, err := json.Marshal(map[string]string{"backup_folder": repo})
	require.NoError(t, err)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings", bytes.NewReader(data))
	r.RemoteAddr = "192.0.2.1:1234"
	r.Header.Set("X-Api-Key", testAPIKey)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	live.Server.Handler().ServeHTTP(w, r)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	require.NoDirExists(t, repo)
}

func TestSettingsRetriesAfterConfigSaveFails(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation may require privileges")
	}
	ts, live := newTestServer(t, nil)
	root := filepath.Dir(live.DBPath)
	path := filepath.Join(root, "config.toml")
	target := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(target, []byte("[web]\nenabled = true\n"), 0o600))
	require.NoError(t, os.Symlink(target, path))
	repo := filepath.Join(t.TempDir(), "backup")
	res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
	require.Equal(t, http.StatusInternalServerError, res.StatusCode, body)
	require.FileExists(t, filepath.Join(repo, "config.toml"))
	require.NoError(t, os.Remove(path))
	res, body = do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil, map[string]any{})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
}

func TestSettingsInitializesConfiguredEmptyFolder(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	ts, _ := newTestServer(t, func(d *api.Deps) { d.Cfg.Backup.Repo = repo })
	res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil, map[string]any{})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
}

func TestSettingsRejectsInvalidCandidateBeforeCreatingFolder(t *testing.T) {
	t.Parallel()
	ts, live := newTestServer(t, nil)
	root := filepath.Dir(live.DBPath)
	path := filepath.Join(root, "config.toml")
	config := "[web\n"
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	res, before := do(t, ts, http.MethodGet, "/api/v1/settings", nil, nil)
	require.Equal(t, http.StatusOK, res.StatusCode, before)
	folder := filepath.Join(t.TempDir(), "new-backup")
	res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": folder, "date_search_timezone": "UTC"})
	require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
	require.NoDirExists(t, folder)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, config, string(data))
	res, after := do(t, ts, http.MethodGet, "/api/v1/settings", nil, nil)
	require.Equal(t, http.StatusOK, res.StatusCode, after)
	require.JSONEq(t, before, after)
}
