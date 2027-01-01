//go:build !windows

package processing

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPackageImportWorkerRetryReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		err         error
		failRelease bool
		state       string
		code        string
	}{
		{"full disk", fmt.Errorf("write: %w", syscall.ENOSPC), false, "queued", "storage_full"},
		{"full disk during attempt and release", syscall.ENOSPC, true, "running", "storage_full"},
		{"other error", errors.New("write failed"), false, "queued", "attempt_failed"},
		{"shutdown", context.Canceled, false, "queued", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPackageImportTestEnv(t, 2, false)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := env.config()
			var writes atomic.Int32
			cfg.Mutate = func(_ context.Context, fn func() error) error {
				write := writes.Add(1) // Claim, attempt, then release.
				if write == 2 || write == 3 && tc.failRelease {
					if errors.Is(tc.err, context.Canceled) {
						cancel()
					}
					return tc.err
				}
				return fn()
			}
			worker, err := NewPackageImportWorker(cfg)
			require.NoError(t, err)
			_, err = worker.ProcessOnce(ctx)
			require.ErrorIs(t, err, tc.err)
			job, err := env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
			require.NoError(t, err)
			require.Equal(t, tc.state, job.State)
			require.Equal(t, tc.code, job.FailureCode)

			if tc.failRelease {
				// Reject the next claim after the worker has selected the same job.
				db := env.Catalog.WriteDB
				_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_claim BEFORE UPDATE OF state ON package_import_jobs
					WHEN NEW.state = 'running' BEGIN SELECT RAISE(ABORT, 'claim write failed'); END`)
				require.NoError(t, err)
				_, err = worker.ProcessOnce(t.Context())
				require.ErrorContains(t, err, "claim write failed")
				job, err = env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
				require.NoError(t, err)
				require.Equal(t, tc.code, job.FailureCode)
				_, err = db.ExecContext(t.Context(), "DROP TRIGGER reject_claim")
				require.NoError(t, err)
			}

			_, err = worker.ProcessOnce(t.Context())
			require.NoError(t, err)
			job, err = env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
			require.NoError(t, err)
			require.Equal(t, "complete", job.State)
			require.Empty(t, job.FailureCode)
		})
	}
}
