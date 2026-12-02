package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/ingest"
)

type savedWatches struct {
	Items           []config.WatchSettings `json:"items"`
	PendingNames    []string               `json:"pending_names"`
	RestartRequired bool                   `json:"restart_required"`
}

type savedWatchesOutput struct{ Body savedWatches }

func watchSettingsResult(cfg, running config.Config) savedWatches {
	out := savedWatches{Items: make([]config.WatchSettings, 0, len(cfg.Watches)), PendingNames: []string{}}
	for _, w := range cfg.Watches {
		out.Items = append(out.Items, config.EditableWatch(w))
	}
	normalize := func(watches []config.WatchConfig) []config.WatchConfig {
		result := slices.Clone(watches)
		for i := range result {
			w := &result[i]
			if len(w.Tags) == 0 {
				w.Tags = nil
			}
			if len(w.Exclude) == 0 {
				w.Exclude = nil
			}
			if len(w.ExcludePatterns) == 0 {
				w.ExcludePatterns = nil
			}
			if w.DefaultExcludes != nil && *w.DefaultExcludes {
				w.DefaultExcludes = nil
			}
		}
		if len(result) == 0 {
			return nil
		}
		return result
	}
	saved, startup := normalize(cfg.Watches), normalize(running.Watches)
	for _, w := range saved {
		index := slices.IndexFunc(startup, func(old config.WatchConfig) bool { return old.Name == w.Name })
		if index < 0 || !reflect.DeepEqual(w, startup[index]) {
			out.PendingNames = append(out.PendingNames, w.Name)
		}
	}
	out.RestartRequired = !reflect.DeepEqual(saved, startup)
	return out
}

func (d Deps) readSavedWatches() (savedWatches, error) {
	cfg, err := config.Load(d.VaultRoot)
	if err != nil {
		return savedWatches{}, err
	}
	return watchSettingsResult(cfg, d.Cfg), nil
}

func registerSettingsWatches(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{OperationID: "getSettingsWatches", Method: http.MethodGet, Path: "/api/v1/settings/watches", Summary: "Read saved watched folders"}, func(ctx context.Context, _ *struct{}) (*savedWatchesOutput, error) {
		result, err := d.readSavedWatches()
		if err != nil {
			return nil, err
		}
		return &savedWatchesOutput{Body: result}, nil
	})
	type input struct{ Body config.WatchSettings }
	for _, operation := range []struct{ method, id, action string }{{http.MethodPost, "addSettingsWatch", "add"}, {http.MethodPut, "updateSettingsWatch", "update"}, {http.MethodDelete, "removeSettingsWatch", "remove"}} {
		op := operation
		huma.Register(api, huma.Operation{OperationID: op.id, Method: op.method, Path: "/api/v1/settings/watches", Summary: op.action + " a watched folder"}, func(ctx context.Context, in *input) (*savedWatchesOutput, error) {
			if err := requireLoopbackPeer(ctx, "Watched folders can only be changed on Docbank's computer"); err != nil {
				return nil, err
			}
			d.Settings.writeMu.Lock()
			defer d.Settings.writeMu.Unlock()
			if err := creationMu.Acquire(ctx, 1); err != nil {
				return nil, fmt.Errorf("waiting to save watch settings: %w", err)
			}
			defer creationMu.Release(1)
			candidate, cfg, err := config.PrepareWatchSettings(d.VaultRoot, op.action, in.Body.Name, in.Body)
			if err != nil {
				return nil, huma.Error422UnprocessableEntity(err.Error())
			}
			if op.action != "remove" {
				for _, w := range cfg.Watches {
					if w.Name == in.Body.Name {
						if err := d.validateSavedWatch(ctx, w); err != nil {
							return nil, huma.Error422UnprocessableEntity(err.Error())
						}
						break
					}
				}
			}
			if err := config.PublishWindowSettings(d.VaultRoot, candidate); err != nil {
				return nil, err
			}
			return &savedWatchesOutput{Body: watchSettingsResult(cfg, d.Cfg)}, nil
		})
	}
}

func (d Deps) validateSavedWatch(ctx context.Context, watch config.WatchConfig) error {
	if err := ingest.ValidateWatchSettings(watch); err != nil {
		return err
	}
	info, err := os.Stat(watch.Source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("source must be a directory")
	}
	root, err := os.OpenRoot(watch.Source)
	if err != nil {
		return err
	}
	if err := root.Close(); err != nil {
		return err
	}
	overlap, err := ingest.PathsOverlap(ctx, watch.Source, d.VaultRoot)
	if err != nil {
		return err
	}
	if overlap {
		return errors.New("source must be outside the vault")
	}
	for _, name := range watch.Tags {
		if _, err := d.Store.TagByName(ctx, name); err != nil {
			return fmt.Errorf("tag %q: %w", name, err)
		}
	}
	checkouts, err := d.Store.ListPhotoCheckouts(ctx)
	if err != nil {
		return err
	}
	checkoutID, overlap, err := ingest.CheckoutPathOverlap(ctx, checkouts, watch.Source)
	if err != nil {
		return err
	}
	if overlap {
		return fmt.Errorf("source overlaps reserved checkout %s", checkoutID)
	}
	stores, err := d.Store.BlobStores(ctx)
	if err != nil {
		return err
	}
	for _, store := range stores {
		if store.Role == "primary" || store.Kind != "filesystem" || store.Lifecycle == "detached" {
			continue
		}
		if d.BlobRegistry == nil {
			return fmt.Errorf("storage binding %q is unavailable", store.Binding)
		}
		binding, ok := d.BlobRegistry.Binding(store.Binding)
		if !ok {
			return fmt.Errorf("storage binding %q is unavailable", store.Binding)
		}
		_, overlap, err := ingest.WatchBindingOverlap(ctx, []config.WatchConfig{watch}, binding)
		if err != nil {
			return err
		}
		if overlap {
			return fmt.Errorf("source overlaps storage binding %q", store.Binding)
		}
	}
	return nil
}
