package api

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"slices"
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
	// watches are the last observed saved rules, for when config.toml cannot be read.
	watches []config.WatchConfig
}

func NewLiveSettings(cfg config.Config) *LiveSettings {
	return &LiveSettings{backupFolder: cfg.Backup.Repo, timezone: cfg.Web.TimelineTimezone}
}

func (s *LiveSettings) rememberWatches(watches []config.WatchConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watches = slices.Clone(watches)
}

func (s *LiveSettings) loadProtectedWatches(root string) ([]config.WatchConfig, error) {
	if s == nil {
		cfg, err := config.Load(root)
		return cfg.Watches, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := config.Load(root)
	if err == nil {
		s.watches = cfg.Watches
	}
	return slices.Clone(s.watches), err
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
}

func registerSettingsRoutes(api huma.API, d Deps) {
	registerSettingsWatches(api, d)
	huma.Register(api, huma.Operation{OperationID: "restartForSettings", Method: http.MethodPost, Path: "/api/v1/settings/restart", Summary: "Restart Docbank after changing search by meaning or watched folders", DefaultStatus: http.StatusAccepted}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		if err := requireLoopbackPeer(ctx, "Run docbank daemon restart on the computer running Docbank, then sign in again."); err != nil {
			return nil, err
		}
		var status LocalTextStatus
		if d.LocalTextStatus != nil {
			var err error
			if status, err = d.LocalTextStatus(ctx); err != nil {
				return nil, fromProcessingError(err)
			}
		}
		saved, err := d.readSavedWatches()
		if err != nil {
			return nil, err
		}
		if !status.RestartRequired && !saved.RestartRequired {
			return nil, NewError(http.StatusConflict, "restart_not_required", "No restart is required.")
		}
		if d.RestartForSettings == nil {
			return nil, processingUnavailable()
		}
		_, err = d.RestartForSettings(ctx)
		if err != nil {
			return nil, NewError(http.StatusBadGateway, "restart_launch_failed", err.Error())
		}
		return &struct{}{}, nil
	})
	type output struct{ Body windowSettings }
	read := func() *output {
		folder, zone := d.Settings.values(d.Cfg)
		return &output{Body: windowSettings{BackupFolder: folder, DateSearchTimezone: zone}}
	}
	huma.Register(api, huma.Operation{OperationID: "getSettings", Method: http.MethodGet, Path: "/api/v1/settings", Summary: "Read machine-local settings"}, func(context.Context, *struct{}) (*output, error) { return read(), nil })
	huma.Register(api, huma.Operation{OperationID: "setSettings", Method: http.MethodPut, Path: "/api/v1/settings", Summary: "Save machine-local settings"}, func(ctx context.Context, in *struct {
		Body struct {
			BackupFolder       *string `json:"backup_folder,omitzero"`
			DateSearchTimezone *string `json:"date_search_timezone,omitzero"`
		}
	}) (*output, error) {
		if in.Body.BackupFolder == nil && in.Body.DateSearchTimezone == nil {
			return read(), nil
		} else if in.Body.BackupFolder != nil {
			if err := requireLoopbackPeer(ctx, "backup folders can only be changed on Docbank's computer"); err != nil {
				return nil, err
			}
			folder, err := config.ResolveWindowBackupFolder(d.VaultRoot, *in.Body.BackupFolder)
			if err != nil {
				return nil, huma.Error422UnprocessableEntity(err.Error())
			}
			canonicalFolder, err := canonicalServerPath(folder)
			if err != nil {
				return nil, err
			}
			vault, err := canonicalServerPath(d.VaultRoot)
			if err != nil {
				return nil, err
			}
			overlaps, err := pathsOverlap(canonicalFolder, vault)
			if err != nil {
				return nil, err
			}
			if overlaps {
				return nil, huma.Error422UnprocessableEntity("Backup folder must be outside the vault")
			}
			in.Body.BackupFolder = &folder
		}
		d.Settings.writeMu.Lock()
		defer d.Settings.writeMu.Unlock()
		candidate, err := config.PrepareWindowSettings(d.VaultRoot, in.Body.BackupFolder, in.Body.DateSearchTimezone)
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
