package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/store"
)

func registerWatchRoutes(api huma.API, d Deps) {
	type output struct {
		Body WatchedInboxList
	}
	huma.Register(api, huma.Operation{
		OperationID: "listWatchedInboxes", Method: http.MethodGet, Path: "/api/v1/watches",
		Summary: "List effective watched-inbox configuration and runner status",
	}, func(ctx context.Context, _ *struct{}) (*output, error) {
		watches := slices.Clone(d.Cfg.Watches)
		slices.SortFunc(watches, func(a, b config.WatchConfig) int {
			return cmp.Compare(a.Name, b.Name)
		})
		jobsByName := make(map[string]Job)
		if d.Jobs != nil {
			for _, snapshot := range d.Jobs.Snapshot() {
				jobsByName[snapshot.Name] = observableJob(snapshot)
			}
		}
		out := &output{Body: WatchedInboxList{Items: make([]WatchedInbox, 0, len(watches))}}
		for _, watch := range watches {
			item := WatchedInbox{
				Tags:     append([]string{}, watch.Tags...),
				TagError: watchTagError(ctx, d, watch.Tags),
				Name:     watch.Name, Source: watch.Source, Destination: watch.Destination,
				CaptureOnChange: watch.CaptureOnChange,
				SettleTime:      watch.SettleTime.Std().String(),
				MinimumAge:      watch.MinimumAge.Std().String(),
				ScanInterval:    watch.ScanInterval.Std().String(),
				Exclude:         append([]string{}, watch.Exclude...),
				ExcludePatterns: append([]string{}, watch.EffectiveExcludePatterns()...),
			}
			if watch.Memory == "preview" {
				item.CaptureMode = "preview"
			}
			item.Processing = watchProcessingStatus(ctx, d, watch.Profile)
			item.ProcessingRoutes = watchProcessingRoutes(ctx, d, watch.Profiles)
			if job, ok := jobsByName["watch:"+watch.Name]; ok {
				item.Job = &job
			}
			out.Body.Items = append(out.Body.Items, item)
		}
		return out, nil
	})

	type previewOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         MemoryWatchPreview
	}
	huma.Register(api, huma.Operation{
		OperationID: "previewMemoryWatch", Method: http.MethodGet, Path: "/api/v1/memory/watches/{name}/preview",
		Summary: "List included and excluded paths for a local Markdown preview",
		Errors:  []int{401, 403, 404, 409},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
	}) (*previewOutput, error) {
		if err := requireLoopbackPeer(ctx, "Preview a Markdown watch on the computer running Docbank"); err != nil {
			return nil, err
		}
		w := d.MemoryWatches[in.Name]
		if w == nil {
			return nil, NewError(http.StatusNotFound, "memory_watch_unavailable", "Markdown preview unavailable")
		}
		preview, err := w.PreviewMemory(ctx)
		if errors.Is(err, ingest.ErrMemoryPreviewTooLarge) {
			return nil, NewError(http.StatusConflict, "memory_preview_too_large", "Preview exceeds the inventory limit. Narrow the source folder or exclude more directories.")
		}
		if err != nil {
			return nil, NewError(http.StatusConflict, "memory_preview_failed", "Cannot safely preview this watch. Check the source and watch configuration.")
		}
		return &previewOutput{CacheControl: cacheControlNoStore, Body: MemoryWatchPreview(preview)}, nil
	})
}

func watchProcessingStatus(ctx context.Context, d Deps, profile string) *WatchProcessingStatus {
	if profile == "" {
		return nil
	}
	status := &WatchProcessingStatus{Profile: profile}
	if d.Processing == nil {
		status.Error = "Processing status unavailable"
		return status
	}
	state, err := d.Processing.RenditionConsentState(ctx, profile)
	if err != nil {
		status.Error = "Consent status unavailable; inspect with the Docbank CLI for details"
	} else {
		status.ConsentState = state
	}
	return status
}

func watchTagError(ctx context.Context, d Deps, tags []string) string {
	for _, name := range tags {
		if d.Store == nil {
			return "Tag status unavailable"
		}
		if _, err := d.Store.ResolveWatchTag(ctx, name); err != nil {
			if tagErr, ok := errors.AsType[*store.TagResolutionError](err); ok {
				return tagErr.Error()
			}
			return "Tag status unavailable"
		}
	}
	return ""
}

func watchProcessingRoutes(ctx context.Context, d Deps, profiles map[string]string) []WatchProcessingStatus {
	var routes []WatchProcessingStatus
	for family, profile := range profiles {
		status := watchProcessingStatus(ctx, d, profile)
		status.MediaFamily = family
		routes = append(routes, *status)
	}
	slices.SortFunc(routes, func(a, b WatchProcessingStatus) int { return cmp.Compare(a.MediaFamily, b.MediaFamily) })
	return routes
}
