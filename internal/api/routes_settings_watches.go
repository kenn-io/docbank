package api

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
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
	Revision        string                 `json:"revision"`
	RestartRequired bool                   `json:"restart_required"`
}

type savedWatchesOutput struct {
	ETag string `header:"ETag"`
	Body savedWatches
}

func watchSettingsResult(cfg, running config.Config) savedWatches {
	out := savedWatches{Items: make([]config.WatchSettings, 0, len(cfg.Watches))}
	for _, w := range cfg.Watches {
		out.Items = append(out.Items, config.EditableWatch(w))
	}
	encoded, _ := json.Marshal(out.Items)
	out.Revision = fmt.Sprintf("%x", sha256.Sum256(encoded))
	normalize := func(w config.WatchConfig) config.WatchConfig {
		if len(w.Tags) == 0 {
			w.Tags = nil
		}
		if len(w.Exclude) == 0 {
			w.Exclude = nil
		}
		if len(w.ExcludePatterns) == 0 {
			w.ExcludePatterns = nil
		}
		if len(w.Profiles) == 0 {
			w.Profiles = nil
		}
		if w.DefaultExcludes != nil && *w.DefaultExcludes {
			w.DefaultExcludes = nil
		}
		return w
	}
	out.RestartRequired = !slices.EqualFunc(cfg.Watches, running.Watches, func(a, b config.WatchConfig) bool {
		return reflect.DeepEqual(normalize(a), normalize(b))
	})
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
		return &savedWatchesOutput{ETag: `"` + result.Revision + `"`, Body: result}, nil
	})
	type input struct {
		IfMatch string `header:"If-Match"`
		Body    config.WatchSettings
	}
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
			if op.action != "add" {
				if in.IfMatch == "" {
					return nil, NewError(http.StatusPreconditionRequired, "precondition_required", "If-Match is required")
				}
				current, err := d.readSavedWatches()
				if err != nil {
					return nil, err
				}
				if in.IfMatch != `"`+current.Revision+`"` {
					return nil, NewError(http.StatusPreconditionFailed, "stale_revision", "Watched folders changed. Reload and try again.")
				}
			}
			candidate, cfg, err := config.PrepareWatchSettings(d.VaultRoot, op.action, in.Body.Name, in.Body)
			if err != nil {
				return nil, huma.Error422UnprocessableEntity(err.Error())
			}
			if op.action != "remove" {
				for _, w := range cfg.Watches {
					if w.Name == in.Body.Name {
						if err := d.validateSavedWatch(ctx, w, append(slices.Clone(cfg.Watches), d.Cfg.Watches...)); err != nil {
							return nil, huma.Error422UnprocessableEntity(err.Error())
						}
						break
					}
				}
			}
			if err := config.PublishWindowSettings(d.VaultRoot, candidate); err != nil {
				return nil, err
			}
			d.Settings.rememberWatches(cfg.Watches)
			result := watchSettingsResult(cfg, d.Cfg)
			return &savedWatchesOutput{ETag: `"` + result.Revision + `"`, Body: result}, nil
		})
	}
}

func (d Deps) validateSavedWatch(ctx context.Context, watch config.WatchConfig, watches []config.WatchConfig) error {
	if err := ingest.ValidateWatchSettings(watch); err != nil {
		return err
	}
	info, err := os.Stat(watch.Source)
	if err != nil && !ingest.CheckoutPathMissing(err) {
		return err
	}
	if err == nil && !info.IsDir() {
		return errors.New("source must be a directory")
	}
	if err == nil {
		for _, other := range watches {
			if other.Name == watch.Name {
				continue
			}
			otherInfo, statErr := os.Stat(other.Source)
			if ingest.CheckoutPathMissing(statErr) {
				continue
			}
			if statErr != nil {
				return statErr
			}
			if os.SameFile(info, otherInfo) {
				return fmt.Errorf("source is the same folder as watched folder %q", other.Name)
			}
		}
	}
	overlap, err := ingest.PathsOverlap(ctx, watch.Source, d.VaultRoot)
	if err != nil && !ingest.CheckoutPathMissing(err) {
		return err
	}
	if overlap {
		return errors.New("source must be outside the vault")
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
