package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"sync"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/kit/backup"
)

type LiveSettings struct {
	mu                     sync.RWMutex
	writeMu                sync.Mutex
	backupFolder, timezone string
}

func NewLiveSettings(cfg config.Config) *LiveSettings {
	return &LiveSettings{backupFolder: cfg.Backup.Repo, timezone: cfg.Web.TimelineTimezone}
}

func (s *LiveSettings) values(cfg config.Config) (string, string) {
	if s == nil {
		return cfg.Backup.Repo, cfg.Web.TimelineTimezone
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.backupFolder, s.timezone
}

func (d Deps) backupConfig() config.BackupConfig {
	cfg := d.Cfg.Backup
	cfg.Repo, _ = d.Settings.values(d.Cfg)
	return cfg
}

type windowSettings struct {
	BackupFolder       string `json:"backup_folder"`
	DateSearchTimezone string `json:"date_search_timezone"`
	MapProvider        string `json:"map_provider,omitzero" doc:"Saved photo map: off, geoapify, usgs, or custom. Absent when config.toml can't be read."`
	MapRestartRequired bool   `json:"map_restart_required"`
}

// mapRestartRequired reports whether the saved map differs from the running
// one. With no tile URL on either side, there is no map to change.
func mapRestartRequired(saved, running config.MapTilesConfig) bool {
	return saved != running && (saved.TileURL != "" || running.TileURL != "")
}

// loadSavedForRestart reads config.toml and refuses any hand-edited setting
// that daemon startup would reject, so a restart can't leave Docbank down.
func loadSavedForRestart(root string) (config.Config, error) {
	saved, err := config.Load(root)
	if err != nil {
		return saved, err
	}
	if err := saved.Validate(); err != nil {
		return saved, NewError(http.StatusUnprocessableEntity, "validation", err.Error())
	}
	return saved, nil
}

type settingsRestartOutput struct {
	Body struct {
		OpenWindow bool `json:"open_window"`
	}
}

func registerSettingsRoutes(api huma.API, d Deps) {
	registerSettingsWatches(api, d)
	huma.Register(api, huma.Operation{OperationID: "restartForSettings", Method: http.MethodPost, Path: "/api/v1/settings/restart", Summary: "Restart Docbank after changing search by meaning, watched folders, or the photo map", DefaultStatus: http.StatusAccepted}, func(ctx context.Context, in *struct {
		Body *struct {
			// OpenWindow false restarts without opening a browser window, for a
			// host app that embeds Docbank and brings its own view back.
			OpenWindow *bool `json:"open_window,omitzero"`
			WhenIdle   bool  `json:"when_idle,omitzero" doc:"Return 409 work_running instead of restarting while an export or load-file import is queued or running"`
		} `required:"false"`
	},
	) (*settingsRestartOutput, error) {
		local := isLoopbackContext(ctx)
		saved, err := loadSavedForRestart(d.VaultRoot)
		if err != nil {
			return nil, err
		}
		// Search by meaning status is only needed when the file shows no change,
		// so its failure cannot block a restart for one.
		if !watchSettingsResult(saved, d.Cfg).RestartRequired && !mapRestartRequired(saved.Web.MapTiles, d.Cfg.Web.MapTiles) {
			var status LocalTextStatus
			if d.LocalTextStatus != nil {
				if status, err = d.LocalTextStatus(ctx); err != nil {
					return nil, fromProcessingError(err)
				}
			}
			if !status.RestartRequired {
				return nil, NewError(http.StatusConflict, "restart_not_required", "No restart is required.")
			}
		}
		if d.RestartForSettings == nil {
			return nil, processingUnavailable()
		}
		if in.Body != nil && in.Body.WhenIdle {
			running, err := d.Store.UnfinishedPackageWork(ctx)
			if err != nil {
				return nil, fmt.Errorf("checking for running imports and exports: %w", err)
			}
			if running {
				return nil, NewError(http.StatusConflict, "work_running", "An import or export is running, and restarting now would cancel it. Restart Docbank when it finishes.")
			}
		}
		openWindow := local && (in.Body == nil || in.Body.OpenWindow == nil || *in.Body.OpenWindow)
		_, err = d.RestartForSettings(ctx, openWindow)
		if err != nil {
			return nil, NewError(http.StatusBadGateway, "restart_launch_failed", err.Error())
		}
		out := &settingsRestartOutput{}
		out.Body.OpenWindow = openWindow
		return out, nil
	})
	type output struct{ Body windowSettings }
	read := func() *output {
		folder, zone := d.Settings.values(d.Cfg)
		body := windowSettings{BackupFolder: folder, DateSearchTimezone: zone}
		// An unreadable file leaves out the map so the other settings still load.
		if web, err := config.LoadWeb(d.VaultRoot); err == nil {
			body.MapProvider = web.MapTiles.Provider()
			body.MapRestartRequired = mapRestartRequired(web.MapTiles, d.Cfg.Web.MapTiles)
		}
		return &output{Body: body}
	}
	huma.Register(api, huma.Operation{OperationID: "getSettings", Method: http.MethodGet, Path: "/api/v1/settings", Summary: "Read machine-local settings"}, func(context.Context, *struct{}) (*output, error) { return read(), nil })
	huma.Register(api, huma.Operation{OperationID: "setSettings", Method: http.MethodPut, Path: "/api/v1/settings", Summary: "Save machine-local settings"}, func(ctx context.Context, in *struct {
		Body struct {
			BackupFolder       *string `json:"backup_folder,omitzero"`
			DateSearchTimezone *string `json:"date_search_timezone,omitzero"`
			MapProvider        *string `json:"map_provider,omitzero" doc:"Photo map to save: off, geoapify, or usgs"`
			MapKey             *string `json:"map_key,omitzero" writeOnly:"true" dependentRequired:"map_provider" doc:"API key, required for geoapify"`
		}
	}) (*output, error) {
		if in.Body.BackupFolder == nil && in.Body.DateSearchTimezone == nil && in.Body.MapProvider == nil {
			return read(), nil
		}
		var mapTiles *config.MapTilesConfig
		if in.Body.MapProvider != nil {
			if err := requireLoopbackPeer(ctx, "maps can only be changed on Docbank's computer"); err != nil {
				return nil, err
			}
			var key string
			if in.Body.MapKey != nil {
				key = *in.Body.MapKey
			}
			tiles, err := config.MapTilesForProvider(*in.Body.MapProvider, key)
			if err != nil {
				return nil, huma.Error422UnprocessableEntity(err.Error())
			}
			mapTiles = &tiles
		}
		if in.Body.BackupFolder != nil {
			if err := requireLoopbackPeer(ctx, "backup folders can only be changed on Docbank's computer"); err != nil {
				return nil, err
			}
			folder, err := config.ResolveWindowBackupFolder(d.VaultRoot, *in.Body.BackupFolder)
			if err != nil {
				return nil, huma.Error422UnprocessableEntity(err.Error())
			}
			if err := d.requireBackupFolderOutsideVault(folder); err != nil {
				return nil, err
			}
			in.Body.BackupFolder = &folder
		}
		d.Settings.writeMu.Lock()
		defer d.Settings.writeMu.Unlock()
		candidate, err := config.PrepareWindowSettings(d.VaultRoot, in.Body.BackupFolder, in.Body.DateSearchTimezone, mapTiles)
		if err != nil {
			return nil, huma.Error422UnprocessableEntity(err.Error())
		}
		if in.Body.BackupFolder != nil {
			if err := d.prepareBackupFolder(ctx, *in.Body.BackupFolder); err != nil {
				return nil, err
			}
		}
		if err := config.PublishWindowSettings(d.VaultRoot, candidate); err != nil {
			return nil, err
		}
		d.Settings.mu.Lock()
		if in.Body.BackupFolder != nil {
			d.Settings.backupFolder = *in.Body.BackupFolder
		}
		if in.Body.DateSearchTimezone != nil {
			d.Settings.timezone = *in.Body.DateSearchTimezone
		}
		d.Settings.mu.Unlock()
		select {
		case d.BackupScheduleWake <- struct{}{}:
		default:
		}
		return read(), nil
	})
}

// requireBackupFolderOutsideVault refuses a new backup folder that could be lost
// together with the documents it backs up.
func (d Deps) requireBackupFolderOutsideVault(folder string) error {
	overlaps, err := backupapp.RepositoryOverlapsVault(folder, d.VaultRoot, d.Cfg.StoreBindings)
	if err != nil {
		return NewError(http.StatusUnprocessableEntity, "backup_repository",
			fmt.Sprintf("checking backup folder: %v", err))
	}
	if overlaps {
		return NewError(http.StatusUnprocessableEntity, "validation", "Backup folder must be outside the vault")
	}
	return nil
}

// backupFolderWarning describes an existing backup folder that is not separate
// from the vault. It never stops a capture: a failed check warns about nothing.
func (d Deps) backupFolderWarning(folder string) string {
	overlaps, err := backupapp.RepositoryOverlapsVault(folder, d.VaultRoot, d.Cfg.StoreBindings)
	if err != nil || !overlaps {
		return ""
	}
	return "backup folder is not separate from the vault, so one loss can take both your documents and this backup; set up a new backup folder outside the vault"
}

func (d Deps) prepareBackupFolder(ctx context.Context, folder string) error {
	repo, err := backup.Open(folder)
	if errors.Is(err, fs.ErrNotExist) {
		entries, readErr := os.ReadDir(folder)
		if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
			return NewError(http.StatusUnprocessableEntity, "backup_repository", readErr.Error())
		}
		if len(entries) > 0 {
			return NewError(http.StatusUnprocessableEntity, "backup_repository", "Choose an empty folder or an existing backup repository")
		}
		repo, err = backup.Init(folder)
	}
	if err != nil {
		return NewError(http.StatusUnprocessableEntity, "backup_repository", err.Error())
	}
	if err := backupapp.EnsureRepositoryOwner(ctx, repo, d.Store, false); err != nil {
		return fromBackupError(err)
	}
	return nil
}
