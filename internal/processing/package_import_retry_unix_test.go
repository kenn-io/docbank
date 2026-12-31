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
		name string
		err  error
		code string
	}{
		{"full disk", fmt.Errorf("write: %w", syscall.ENOSPC), "storage_full"},
		{"other error", errors.New("write failed"), "attempt_failed"},
		{"shutdown", context.Canceled, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPackageImportTestEnv(t, 2, false)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := env.config()
			var writes atomic.Int32
			cfg.Mutate = func(_ context.Context, fn func() error) error {
				if writes.Add(1) == 2 { // Fail the first write after the claim.
					if tc.err == context.Canceled {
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
			require.Equal(t, "queued", job.State)
			require.Equal(t, tc.code, job.FailureCode)

			_, err = worker.ProcessOnce(t.Context())
			require.NoError(t, err)
			job, err = env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
			require.NoError(t, err)
			require.Equal(t, "complete", job.State)
			require.Empty(t, job.FailureCode)
		})
	}
}
