package processing

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/store"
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
		err := w.Release(ctx, job.Owner, job.ID)
		var pathErr *os.PathError
		if errors.Is(err, bundle.ErrRetained) || errors.Is(err, store.ErrNotFound) || errors.As(err, &pathErr) {
			continue
		}
		if err != nil {
			return released, err
		}
		released++
		if released == limit {
			break
		}
	}
	return released, nil
}
