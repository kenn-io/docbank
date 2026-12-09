package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"

	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/components"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

var (
	pageRuntimeQualifyFunc = pagerender.New
	// pageRuntimeWaitHook is an optional test seam invoked when Wait observes
	// an in-flight probe before blocking on ready.
	pageRuntimeWaitHook func()
)

type pageRuntimeHolder struct {
	current atomic.Pointer[pagerender.Runtime]
	ready   chan struct{}
	finish  sync.Once
}

func newPageRuntimeHolder(configured bool) *pageRuntimeHolder {
	h := &pageRuntimeHolder{ready: make(chan struct{})}
	if !configured {
		h.markReady()
	}
	return h
}

func (h *pageRuntimeHolder) markReady() {
	if h != nil {
		h.finish.Do(func() { close(h.ready) })
	}
}

// Wait returns the qualified page runtime once the startup probe completes, or
// nil when no runtime is configured, qualification failed, or ctx is canceled.
func (h *pageRuntimeHolder) Wait(ctx context.Context) *pagerender.Runtime {
	if h == nil {
		return nil
	}
	select {
	case <-h.ready:
		return h.current.Load()
	default:
	}
	if hook := pageRuntimeWaitHook; hook != nil {
		hook()
	}
	select {
	case <-h.ready:
		return h.current.Load()
	case <-ctx.Done():
		return nil
	}
}

// provideVaultPageRuntime holds the page runtime the probe job qualifies. A
// request may wait for it as soon as the daemon serves, which is before the
// jobs start. A daemon that stops first never runs the probe, so the end of
// the vault's lifetime releases the waiters with no runtime.
func provideVaultPageRuntime(life *components.Lifetime, cfg daemonLoadedConfig) *pageRuntimeHolder {
	holder := newPageRuntimeHolder(cfg.PageRuntime != nil)
	context.AfterFunc(life.Run, holder.markReady)
	return holder
}

// newPageRuntimeJobs declares the probe that qualifies a configured page
// runtime. Once the runtime qualifies, the probe starts the page renderer.
func newPageRuntimeJobs(
	holder *pageRuntimeHolder, cfg config.Config, supervisor *jobs.Supervisor, catalog *store.Store,
	blobs *blob.Store, gate *api.OperationGate, logger *slog.Logger,
) []jobs.Job {
	if cfg.PageRuntime == nil {
		return nil
	}
	return []jobs.Job{jobs.Worker("probe:page-runtime", func(ctx context.Context) error {
		defer holder.markReady()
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
		holder.markReady()
		if err := supervisor.StartWorker("pages:render", worker.Run); err != nil && !errors.Is(err, jobs.ErrClosed) {
			return err
		}
		return nil
	})}
}
