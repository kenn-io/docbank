package processing

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
)

// Release retires a finished job without interrupting a ticket or download.
func (w *ExportWorker) Release(ctx context.Context, owner, id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.gate.MutateContext(ctx, func() error {
		return w.retryCatalog(ctx, func() error {
			return w.catalog.ReleaseExportJob(ctx, owner, id, func() error {
				if w.leases[id] > 0 {
					return bundle.ErrRetained
				}
				err := os.Remove(filepath.Join(w.dir, id+".zip"))
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			})
		})
	})
}

// ReleaseBrowserExports releases finished jobs across all sessions if owner is empty.
// A zero limit releases every eligible job.
func (w *ExportWorker) ReleaseBrowserExports(ctx context.Context, owner string, limit int) (int, error) {
	jobs, err := w.catalog.FinishedBrowserExportJobs(ctx, owner)
	if err != nil {
		return 0, err
	}
	released := 0
	for _, job := range jobs {
		freed, err := w.releaseIfFree(ctx, job)
		if err != nil {
			return released, err
		}
		if !freed {
			continue
		}
		released++
		if released == limit {
			break
		}
	}
	return released, nil
}

// releaseIfFree releases a job unless it is in use, gone, or its ZIP cannot be deleted.
func (w *ExportWorker) releaseIfFree(ctx context.Context, job productionstore.BrowserExportJob) (bool, error) {
	err := w.Release(ctx, job.Owner, job.ID)
	if errors.Is(err, bundle.ErrRetained) || errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if _, ok := errors.AsType[*os.PathError](err); ok {
		slog.WarnContext(ctx, "skip browser export with an undeletable ZIP", "job", job.ID, "error", err)
		return false, nil
	}
	return err == nil, err
}
