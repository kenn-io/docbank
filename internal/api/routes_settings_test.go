package api_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/pack"
)

func TestBrowserRestart(t *testing.T) {
	t.Parallel()
	const customTiles = "[web.map_tiles]\ntile_url = \"https://tiles.example.org/{z}/{x}/{y}.png\"\n"
	for _, tc := range []struct {
		name             string
		localText, watch bool
		localTextErr     bool
		body             any
		wantWindow       bool
		config           string   // written to config.toml before the request
		maxZoom          int      // running web.map_tiles.max_zoom
		providers        []string // saved in order through PUT /settings
		status           int
	}{
		{name: "no changes", status: http.StatusConflict},
		{name: "local text", localText: true, wantWindow: true, status: http.StatusAccepted},
		{name: "no field", localText: true, body: map[string]any{}, wantWindow: true, status: http.StatusAccepted},
		{name: "host view", localText: true, body: map[string]any{"open_window": false}, status: http.StatusAccepted},
		{name: "watch", watch: true, wantWindow: true, status: http.StatusAccepted},
		{name: "map reverted while off", config: "[web.map_tiles]\nmax_zoom = 7\n", maxZoom: 7, providers: []string{"usgs", "off"}, status: http.StatusConflict},
		{name: "map saved but not running; status unavailable", localTextErr: true, providers: []string{"usgs"}, wantWindow: true, status: http.StatusAccepted},
		{name: "map syntax error", config: "[web\n", status: http.StatusInternalServerError},
		{name: "map invalid hand edit", config: customTiles, status: http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got []bool
			ts, _ := newTestServer(t, func(d *api.Deps) {
				d.RestartForSettings = func(_ context.Context, openWindow bool) (string, error) {
					got = append(got, openWindow)
					return "", nil
				}
				d.LocalTextStatus = func(context.Context) (api.LocalTextStatus, error) {
					if tc.localTextErr {
						return api.LocalTextStatus{}, errors.New("status unavailable")
					}
					return api.LocalTextStatus{RestartRequired: tc.localText}, nil
				}
				if tc.maxZoom != 0 {
					d.Cfg.Web.MapTiles.MaxZoom = tc.maxZoom
				}
				config := tc.config
				if tc.watch {
					config = "[[watch]]\nname = \"inbox\"\nsource = " + strconv.Quote(filepath.ToSlash(t.TempDir())) + "\ndestination = \"/Inbox\"\n"
				}
				if config != "" {
					require.NoError(t, os.WriteFile(filepath.Join(d.VaultRoot, "config.toml"), []byte(config), 0o600))
				}
			})
			headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
			for _, provider := range tc.providers {
				res, body := do(t, ts, http.MethodPut, "/api/v1/settings", headers, map[string]any{"map_provider": provider})
				require.Equal(t, http.StatusOK, res.StatusCode, body)
			}
			res, body := do(t, ts, http.MethodPost, "/api/v1/settings/restart", headers, tc.body)
			require.Equal(t, tc.status, res.StatusCode, body)
			if tc.status == http.StatusAccepted {
				require.Equal(t, []bool{tc.wantWindow}, got)
			} else {
				require.Empty(t, got)
			}
		})
	}
	t.Run("running export", func(t *testing.T) {
		t.Parallel()
		restarts := 0
		ts, s := newTestServer(t, func(d *api.Deps) {
			d.LocalTextStatus = func(context.Context) (api.LocalTextStatus, error) {
				return api.LocalTextStatus{RestartRequired: true}, nil
			}
			d.RestartForSettings = func(context.Context, bool) (string, error) { restarts++; return "", nil }
		})
		n := createFileWithContent(t, ts, s, "/synthetic.txt", "original")
		source, err := s.CreateExportSource(t.Context(), "browser", bundle.SourceRequest{OperationID: uuid.NewString(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}, nil)
		require.NoError(t, err)
		plan, err := s.CreateExportPlan(t.Context(), "browser", bundle.PlanRequest{OperationID: uuid.NewString(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
		require.NoError(t, err)
		_, err = s.QueueExportJob(t.Context(), "browser", bundle.JobRequest{OperationID: uuid.NewString(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
		require.NoError(t, err)
		restart := func(body map[string]any, status int) string {
			res, reply := do(t, ts, http.MethodPost, "/api/v1/settings/restart", nil, body)
			require.Equal(t, status, res.StatusCode, reply)
			return reply
		}
		require.Contains(t, restart(map[string]any{"when_idle": true}, http.StatusConflict), `"code":"work_running"`)
		require.Zero(t, restarts)
		restart(map[string]any{}, http.StatusAccepted)
		require.Equal(t, 1, restarts, "a person can still restart")
	})
	t.Run("remote text", func(t *testing.T) {
		var got []bool
		ts, live := newTestServer(t, func(d *api.Deps) {
			d.LocalTextStatus = func(context.Context) (api.LocalTextStatus, error) {
				return api.LocalTextStatus{RestartRequired: true}, nil
			}
			d.RestartForSettings = func(_ context.Context, window bool) (string, error) { got = append(got, window); return "", nil }
		})
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/settings/restart", nil)
		request.Header.Set("X-Api-Key", testAPIKey)
		request.RemoteAddr = "192.0.2.47:12345"
		response := httptest.NewRecorder()
		live.Server.Handler().ServeHTTP(response, request)
		require.Equal(t, http.StatusAccepted, response.Code, response.Body.String())
		require.Equal(t, []bool{false}, got)
		require.Contains(t, response.Body.String(), `"open_window":false`)
	})
}

func TestSettingsMapProvider(t *testing.T) {
	t.Parallel()
	type settings struct {
		MapProvider        string `json:"map_provider"`
		MapRestartRequired bool   `json:"map_restart_required"`
	}
	t.Run("geoapify", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t, nil)
		headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
		res, saved := do(t, ts, http.MethodPut, "/api/v1/settings", headers, map[string]any{"map_provider": "geoapify", "map_key": "made-up-key"})
		require.Equal(t, http.StatusOK, res.StatusCode, saved)
		res, read := do(t, ts, http.MethodGet, "/api/v1/settings", headers, nil)
		require.Equal(t, http.StatusOK, res.StatusCode, read)
		for _, body := range []string{saved, read} {
			var got settings
			require.NoError(t, json.Unmarshal([]byte(body), &got))
			require.Equal(t, settings{"geoapify", true}, got)
		}
	})
	t.Run("hand edit", func(t *testing.T) {
		t.Parallel()
		ts, live := newTestServer(t, nil)
		path := filepath.Join(filepath.Dir(live.DBPath), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte("[web.map_tiles]\ntile_url = \"https://tiles.example.org/{z}/{x}/{y}.png\"\nattribution = \"Example\"\n"), 0o600))
		res, body := do(t, ts, http.MethodGet, "/api/v1/settings", nil, nil)
		got := decodeReply[settings](t, http.StatusOK, res, body)
		require.Equal(t, settings{"custom", true}, got)

		require.NoError(t, os.WriteFile(path, []byte("[web]\nbogus = 1\n"), 0o600))
		res, body = do(t, ts, http.MethodGet, "/api/v1/settings", nil, nil)
		require.Equal(t, http.StatusOK, res.StatusCode, body)
		require.NotContains(t, body, `"map_provider"`)
		require.Contains(t, body, `"map_restart_required":false`)
	})
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		ts, live := newTestServer(t, nil)
		for _, body := range []map[string]any{
			{"map_provider": "geoapify"},
			{"map_key": "abc"},
		} {
			res, result := do(t, ts, http.MethodPut, "/api/v1/settings", nil, body)
			require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, result)
		}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings", strings.NewReader(`{"map_provider":"usgs"}`))
		r.RemoteAddr = "192.0.2.1:1234"
		r.Header.Set("X-Api-Key", testAPIKey)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		live.Server.Handler().ServeHTTP(w, r)
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		require.NoFileExists(t, filepath.Join(filepath.Dir(live.DBPath), "config.toml"))
	})
}

func TestSettingsReadMapWithoutAPIKeyFile(t *testing.T) {
	t.Setenv("DOCBANK_API_KEY_FILE", filepath.Join(t.TempDir(), "removed"))
	ts, _ := newTestServer(t, nil)
	res, body := do(t, ts, http.MethodGet, "/api/v1/settings", nil, nil)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.Contains(t, body, `"map_provider":"off"`)
}

func TestSettingsRejectsBackupFolders(t *testing.T) {
	t.Parallel()
	overlapping := []string{"vault", "blobs", "parent", "alias", "linked blobs", "blob store"}
	for _, name := range append(overlapping, "newer reader", "nonempty") {
		t.Run(name, func(t *testing.T) {
			secondary := filepath.Join(t.TempDir(), "secondary")
			ts, live := newTestServer(t, func(d *api.Deps) {
				d.Cfg.StoreBindings = map[string]config.StoreBindingConfig{"copy": {Kind: "filesystem", Path: secondary}}
			})
			root := filepath.Dir(live.DBPath)
			var folder, message string
			switch name {
			case "vault":
				folder = root
			case "blobs":
				folder = filepath.Join(root, "blobs", "backup")
			case "parent":
				folder = filepath.Dir(root)
			case "alias":
				if runtime.GOOS == "windows" {
					t.Skip("symlink creation may require privileges")
				}
				folder = filepath.Join(t.TempDir(), "vault-alias")
				require.NoError(t, os.Symlink(root, folder))
			case "linked blobs":
				if runtime.GOOS == "windows" {
					t.Skip("symlink creation may require privileges")
				}
				moved := filepath.Join(t.TempDir(), "blobs")
				require.NoError(t, os.Rename(filepath.Join(root, "blobs"), moved))
				require.NoError(t, os.Symlink(moved, filepath.Join(root, "blobs")))
				folder = filepath.Join(moved, "backup")
			case "blob store":
				folder = filepath.Join(secondary, "backup")
			case "newer reader":
				folder = filepath.Join(t.TempDir(), "backup")
				require.NoError(t, os.Mkdir(folder, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(folder, "config.toml"), []byte("min_reader_version = 999999\n"), 0o600))
				message = "upgrade the reader"
			case "nonempty":
				folder = t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(folder, "existing.txt"), []byte("data"), 0o600))
				message = "empty folder"
			}
			res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": folder})
			require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
			if slices.Contains(overlapping, name) {
				require.Contains(t, body, "outside the vault")
				res, body = do(t, ts, http.MethodPost, "/api/v1/backup/init", nil, map[string]any{"repo": folder})
				require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
				require.Contains(t, body, "outside the vault")
				require.NoDirExists(t, filepath.Join(folder, "snapshots"))
			}
			if message != "" {
				require.Contains(t, body, message)
			}
			require.NoFileExists(t, filepath.Join(root, "config.toml"))
			if name == "nonempty" {
				require.NoFileExists(t, filepath.Join(folder, "config.toml"))
			}
		})
	}
	// Backups that already work, or that don't involve the vault, are not refused.
	t.Run("existing folders", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation may require privileges")
		}
		unplugged := filepath.Join(t.TempDir(), "unplugged")
		require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "gone"), unplugged))
		ts, live := newTestServer(t, func(d *api.Deps) {
			d.Cfg.StoreBindings = map[string]config.StoreBindingConfig{"copy": {Kind: "filesystem", Path: unplugged}}
		})
		linked := filepath.Join(t.TempDir(), "link")
		require.NoError(t, os.Symlink(t.TempDir(), linked))
		inside := filepath.Join(filepath.Dir(live.DBPath), "old-backup")
		_, err := backup.Init(inside)
		require.NoError(t, err)

		res, body := do(t, ts, http.MethodPost, "/api/v1/backup/init", nil, map[string]any{"repo": filepath.Join(linked, "repo")})
		require.Equal(t, http.StatusOK, res.StatusCode, body)
		for folder, warns := range map[string]bool{filepath.Join(linked, "repo"): false, inside: true} {
			res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil, map[string]any{"repo": folder})
			require.Equal(t, http.StatusOK, res.StatusCode, body)
			require.Equal(t, warns, strings.Contains(body, `"repository_warning"`), body)
		}
	})
	t.Run("other vault", func(t *testing.T) {
		repo := filepath.Join(t.TempDir(), "backup")
		first, _ := newTestServer(t, nil)
		res, body := do(t, first, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
		require.Equal(t, http.StatusOK, res.StatusCode, body)
		second, _ := newTestServer(t, nil)
		res, body = do(t, second, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
		require.Equal(t, http.StatusConflict, res.StatusCode, body)
	})
	t.Run("remote", func(t *testing.T) {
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
	})
}

func TestBrowserBackupRejectsStaleFolder(t *testing.T) {
	t.Parallel()
	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "second")
	ts, _ := newTestServer(t, nil)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	for _, folder := range []string{first, second} {
		res, body := do(t, ts, http.MethodPut, "/api/v1/settings", headers, map[string]any{"backup_folder": folder})
		require.Equal(t, http.StatusOK, res.StatusCode, body)
	}
	for _, tc := range []struct {
		path    string
		headers map[string]string
	}{{"/api/v1/backup/snapshots", headers}, {"/api/v1/backup/snapshots/stream", nil}} {
		res, body := do(t, ts, http.MethodPost, tc.path, tc.headers, map[string]any{"expected_backup_folder": first})
		require.Equal(t, http.StatusConflict, res.StatusCode, body)
		require.Contains(t, body, "backup_folder_changed")
	}
	res, body := do(t, ts, http.MethodGet, "/api/v1/backup/snapshots", headers, nil)
	list := decodeReply[api.BackupSnapshotList](t, http.StatusOK, res, body)
	require.Empty(t, list.Items)
	res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", headers, map[string]any{"expected_backup_folder": second})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", headers, map[string]any{})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", headers, map[string]any{"repo": second})
	require.Equal(t, http.StatusForbidden, res.StatusCode, body)
	res, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", headers, map[string]any{"force_unlock": true})
	require.Equal(t, http.StatusForbidden, res.StatusCode, body)
}

func TestBrowserBackupAcceptsFolderAfterDriveReconnects(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows removes .. from a path before it follows links")
	}
	root := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(root, "drive", "sub"), filepath.Join(root, "link")))
	// Docbank started without the drive, so it kept the path as written.
	written := root + "/link/../backups"
	ts, _ := newTestServer(t, func(d *api.Deps) { d.Cfg.Backup.Repo = written })
	require.NoError(t, os.MkdirAll(filepath.Join(root, "drive", "sub"), 0o700))
	_, err := backup.Init(filepath.Join(root, "drive", "backups"))
	require.NoError(t, err)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	for folder, status := range map[string]int{written: http.StatusOK, root + "/backups": http.StatusConflict} {
		res, body := do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", headers, map[string]any{"expected_backup_folder": folder})
		require.Equal(t, status, res.StatusCode, body)
	}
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
}

func TestSettingsInitializesConfiguredEmptyFolder(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	ts, live := newTestServer(t, func(d *api.Deps) { d.Cfg.Backup.Repo = repo })
	res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{})
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.NoFileExists(t, filepath.Join(filepath.Dir(live.DBPath), "config.toml"))
	res, body = do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": repo})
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

func TestSettingsFolderWakesBackupSchedule(t *testing.T) {
	t.Parallel()
	pack.EncodeFrame([]byte("synthetic"), pack.DefaultZstdLevel)
	synctest.Test(t, func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.New(t.Context(), logger)
		defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
		ts, _ := newBubbleTestServer(t, func(d *api.Deps) {
			d.Cfg.Backup.Interval = config.Duration(time.Hour)
			d.Cfg.Backup.KeepLast = 1
			d.BackupScheduleWake = make(chan struct{}, 1)
			d.Logger = logger
			d.Jobs = supervisor
			d.Gate = api.NewOperationGate()
			d.Settings = api.NewLiveSettings(d.Cfg)
			require.NoError(t, api.StartBackupSchedule(t.Context(), *d))
		})
		folder := filepath.Join(t.TempDir(), "first")
		res, body := do(t, ts, http.MethodPut, "/api/v1/settings", nil, map[string]any{"backup_folder": folder})
		require.Equal(t, http.StatusOK, res.StatusCode, body)
		synctest.Wait()
		res, body = do(t, ts, http.MethodGet, "/api/v1/backup/snapshots", nil, nil)
		snapshots := decodeReply[api.BackupSnapshotList](t, http.StatusOK, res, body)
		require.Len(t, snapshots.Items, 1)
	})
}

func TestSettingsWatchedFolders(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	ts, live := newTestServer(t, nil)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	watch := map[string]any{"name": "inbox", "source": source, "destination": "/Inbox", "tags": []string{}, "exclude": []string{"cache"}, "exclude_patterns": []string{"*.tmp"}, "default_excludes": true}
	res, body := do(t, ts, http.MethodPost, "/api/v1/settings/watches", headers, watch)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.Contains(t, body, `"restart_required":true`)
	sub := filepath.Join(source, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	nested := map[string]any{"name": "nested", "source": sub, "destination": "/Nested", "tags": []string{}, "exclude": []string{}, "exclude_patterns": []string{}, "default_excludes": true}
	res, body = do(t, ts, http.MethodPost, "/api/v1/settings/watches", headers, nested)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	headers["If-Match"] = res.Header.Get("ETag")
	duplicateSource := map[string]any{"name": "duplicate", "source": source, "destination": "/Duplicate", "tags": []string{}, "exclude": []string{}, "exclude_patterns": []string{}, "default_excludes": true}
	res, body = do(t, ts, http.MethodPost, "/api/v1/settings/watches", headers, duplicateSource)
	require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
	watch["tags"] = []string{"pending"}
	watch["exclude"] = []string{"private"}
	res, body = do(t, ts, http.MethodPut, "/api/v1/settings/watches", headers, watch)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	watch["exclude"] = []string{}
	res, body = do(t, ts, http.MethodPut, "/api/v1/settings/watches", headers, watch)
	require.Equal(t, http.StatusPreconditionFailed, res.StatusCode, body)
	res, body = do(t, ts, http.MethodDelete, "/api/v1/settings/watches", headers, watch)
	require.Equal(t, http.StatusPreconditionFailed, res.StatusCode, body)
	res, body = get(t, ts, "/api/v1/settings/watches", headers)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.Contains(t, body, "private")
	headers["If-Match"] = res.Header.Get("ETag")
	require.NoError(t, os.Remove(sub))
	nested["destination"] = "/Changed"
	res, body = do(t, ts, http.MethodPut, "/api/v1/settings/watches", headers, nested)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	headers["If-Match"] = res.Header.Get("ETag")
	watch["tags"] = []string{"receipts"}
	watch["destination"] = "/New"
	res, body = do(t, ts, http.MethodPut, "/api/v1/settings/watches", headers, watch)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.Contains(t, body, `"destination":"/New"`)
	headers["If-Match"] = res.Header.Get("ETag")
	res, body = do(t, ts, http.MethodDelete, "/api/v1/settings/watches", headers, nested)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	headers["If-Match"] = res.Header.Get("ETag")
	res, body = do(t, ts, http.MethodDelete, "/api/v1/settings/watches", headers, watch)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	require.Contains(t, body, `"restart_required":false`)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(live.DBPath), "config.toml"))
	require.NoError(t, err)
	require.NotContains(t, string(data), "[[watch]]")
}

func TestSettingsWatchedFoldersRejectCheckout(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	ts, live := newTestServer(t, nil)
	node, err := live.CreateFile(t.Context(), live.RootID(), "photo.jpg", strings.Repeat("a", 64), 20, "image/jpeg")
	require.NoError(t, err)
	asset, err := live.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	checkout, operation, _, err := live.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, source, "", 0)
	require.NoError(t, err)
	require.NoError(t, live.FinishPhotoCheckout(t.Context(), checkout.ID, operation.ID, store.StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour)))
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	watch := map[string]any{"name": "inbox", "source": source, "destination": "/Inbox", "tags": []string{}, "exclude": []string{}, "exclude_patterns": []string{}, "default_excludes": true}
	res, body := do(t, ts, http.MethodPost, "/api/v1/settings/watches", headers, watch)
	require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
	require.Contains(t, body, checkout.ID)
	_, err = os.Stat(filepath.Join(filepath.Dir(live.DBPath), "config.toml"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestSettingsWatchRejectsSameDirectoryAlias(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(source, alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable: %v", err)
		}
		require.NoError(t, err)
	}
	ts, _ := newTestServer(t, nil)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	watch := map[string]any{"name": "first", "source": source, "destination": "/First", "tags": []string{}, "exclude": []string{}, "exclude_patterns": []string{}, "default_excludes": true}
	res, body := do(t, ts, http.MethodPost, "/api/v1/settings/watches", headers, watch)
	require.Equal(t, http.StatusOK, res.StatusCode, body)
	watch["name"], watch["source"] = "second", alias
	res, body = do(t, ts, http.MethodPost, "/api/v1/settings/watches", headers, watch)
	require.Equal(t, http.StatusUnprocessableEntity, res.StatusCode, body)
}
