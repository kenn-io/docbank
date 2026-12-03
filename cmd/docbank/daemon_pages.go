package main

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"

	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

var pageRuntimeQualifyFunc = pagerender.New

type pageRuntimeHolder struct {
	current atomic.Pointer[pagerender.Runtime]
}

func (h *pageRuntimeHolder) Get() *pagerender.Runtime {
	if h == nil {
		return nil
	}
	return h.current.Load()
}

func startPageRuntime(
	cfg config.Config, supervisor *jobs.Supervisor, catalog *store.Store,
	blobs *blob.Store, gate *api.OperationGate, logger *slog.Logger,
) (*pageRuntimeHolder, error) {
	if cfg.PageRuntime == nil {
		return nil, nil //nolint:nilnil // An absent optional capability is a valid daemon configuration.
	}
	holder := &pageRuntimeHolder{}
	if err := supervisor.StartWorker("probe:page-runtime", func(ctx context.Context) error {
		engine, err := pageRuntimeQualifyFunc(ctx, *cfg.PageRuntime)
		if err != nil {
			logger.Warn("optional page runtime unavailable", "error", err)
			return err
		}
		worker, err := processing.NewPageWorker(catalog, blobs, engine, gate)
		if err != nil {
			return err
		}
		holder.current.Store(engine)
		if err := supervisor.StartWorker("pages:render", worker.Run); err != nil && !errors.Is(err, jobs.ErrClosed) {
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return holder, nil
}
