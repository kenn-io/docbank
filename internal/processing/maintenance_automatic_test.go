package processing

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/store"
)

func TestRunPackScheduleRunsImmediatelyAndStopsWithContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	var calls atomic.Int32
	err := RunPackSchedule(ctx, time.Hour, func(context.Context) (PackReport, error) {
		calls.Add(1)
		cancel()
		return PackReport{}, nil
	}, slog.New(slog.DiscardHandler))
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(1), calls.Load())
}

func TestRunPackScheduleWorkIdle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		report PackReport
		err    error
		found  bool
	}{
		{"empty", PackReport{}, nil, false},
		{"deferred", PackReport{More: true}, ErrPackDeferred, false},
		{"blobs packed", PackReport{Stats: packstore.PackStats{BlobsPacked: 1}}, nil, true},
		{"packs sealed", PackReport{Stats: packstore.PackStats{PacksSealed: 1}}, nil, true},
		{"more to pack", PackReport{More: true}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
				defer func() { require.NoError(t, s.Shutdown(context.WithoutCancel(t.Context()))) }()
				calls := 0
				require.NoError(t, s.StartWorker("storage:pack", func(ctx context.Context) error {
					return RunPackSchedule(ctx, time.Hour, func(context.Context) (PackReport, error) {
						calls++
						if calls == 2 {
							return tc.report, tc.err
						}
						return PackReport{}, nil
					}, nil)
				}))
				synctest.Wait()
				require.Positive(t, s.WorkIdleFor())
				time.Sleep(time.Hour)
				synctest.Wait()
				require.Equal(t, 2, calls)
				if tc.found {
					require.Zero(t, s.WorkIdleFor())
				} else {
					require.Positive(t, s.WorkIdleFor())
				}
			})
		})
	}
}

func TestRunPackScheduleReportsRunFailure(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("pack failed")
	err := RunPackSchedule(t.Context(), time.Hour,
		func(context.Context) (PackReport, error) { return PackReport{}, sentinel }, nil)
	require.ErrorIs(t, err, sentinel)
	require.ErrorContains(t, err, "automatic packing")
}

func TestRunPackScheduleReleasesAStalledRunAndRetries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const interval = 200 * time.Millisecond
		ctx, cancel := context.WithCancel(t.Context())
		firstStarted := make(chan struct{})
		firstReleased := make(chan struct{})
		secondStarted := make(chan struct{})
		var calls atomic.Int32
		var logOutput bytes.Buffer
		done := make(chan error, 1)
		schedulerDone := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-schedulerDone
		})
		go func() {
			defer close(schedulerDone)
			done <- RunPackSchedule(ctx, interval, func(runCtx context.Context) (PackReport, error) {
				switch calls.Add(1) {
				case 1:
					close(firstStarted)
					<-runCtx.Done()
					close(firstReleased)
					return PackReport{Stats: packstore.PackStats{
						BlobsPacked: 2, BytesPacked: 123, PacksSealed: 1,
					}}, errors.Join(context.Canceled, runCtx.Err())
				case 2:
					close(secondStarted)
					cancel()
				}
				return PackReport{}, nil
			}, slog.New(slog.NewTextHandler(&logOutput, nil)))
		}()

		<-firstStarted
		time.Sleep(interval)
		synctest.Wait()
		select {
		case <-firstReleased:
		default:
			t.Fatal("stalled pack was not released at its interval")
		}

		time.Sleep(interval - time.Nanosecond)
		synctest.Wait()
		select {
		case <-secondStarted:
			t.Fatal("retry started before a full interval")
		default:
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case <-secondStarted:
		default:
			t.Fatal("retry did not start after a full interval")
		}
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, int32(2), calls.Load())
		assert.Contains(t, logOutput.String(), `msg="automatic packing canceled at interval; retrying"`)
		assert.Contains(t, logOutput.String(), "interval=200ms")
		assert.Contains(t, logOutput.String(), "elapsed=200ms")
		assert.Contains(t, logOutput.String(), "blobs=2")
		assert.Contains(t, logOutput.String(), "raw_bytes=123")
		assert.Contains(t, logOutput.String(), "packs=1")
		assert.Contains(t, logOutput.String(), "context canceled")
		assert.NotContains(t, logOutput.String(), "more=")
	})
}

func TestRunPackSchedulePreservesFastRunTimingAndLog(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const interval = 200 * time.Millisecond
		ctx, cancel := context.WithCancel(t.Context())
		var logOutput bytes.Buffer
		firstStarted := make(chan struct{})
		secondStarted := make(chan struct{})
		var calls atomic.Int32
		done := make(chan error, 1)
		schedulerDone := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-schedulerDone
		})
		go func() {
			defer close(schedulerDone)
			done <- RunPackSchedule(ctx, interval, func(context.Context) (PackReport, error) {
				switch calls.Add(1) {
				case 1:
					close(firstStarted)
					return PackReport{More: true}, nil
				case 2:
					close(secondStarted)
					cancel()
				}
				return PackReport{}, nil
			}, slog.New(slog.NewTextHandler(&logOutput, nil)))
		}()

		<-firstStarted
		synctest.Wait()
		time.Sleep(interval - time.Nanosecond)
		synctest.Wait()
		select {
		case <-secondStarted:
			t.Fatal("fast pack ran before the configured interval")
		default:
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case <-secondStarted:
		default:
			t.Fatal("fast pack did not run at the configured interval")
		}
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Contains(t, logOutput.String(), `msg="automatic packing completed"`)
		assert.NotContains(t, logOutput.String(), "canceled at interval")
	})
}

func TestRunPackSchedulePreservesJoinedRunFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const interval = 200 * time.Millisecond
		sentinel := errors.New("pack failed independently")
		var calls atomic.Int32
		done := make(chan error, 1)
		go func() {
			done <- RunPackSchedule(t.Context(), interval,
				func(runCtx context.Context) (PackReport, error) {
					calls.Add(1)
					<-runCtx.Done()
					return PackReport{}, errors.Join(runCtx.Err(), pack.ErrVerificationIncomplete, sentinel)
				}, nil)
		}()

		time.Sleep(interval)
		synctest.Wait()
		err := <-done
		require.ErrorIs(t, err, sentinel)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "automatic packing")
		assert.Equal(t, int32(1), calls.Load())
	})
}

func TestRunPackScheduleRetriesCanceledStreamVerification(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		err := RunPackSchedule(ctx, time.Second, func(runCtx context.Context) (PackReport, error) {
			calls++
			if calls == 1 {
				<-runCtx.Done()
				// Kit joins this close result when the deadline interrupts
				// a loose stream before verified EOF.
				return PackReport{}, errors.Join(runCtx.Err(), pack.ErrVerificationIncomplete)
			}
			cancel()
			return PackReport{}, nil
		}, slog.New(slog.DiscardHandler))
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 2, calls)
	})

	// An incomplete read alone is terminal even when the deadline elapsed.
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		err := RunPackSchedule(t.Context(), time.Second, func(runCtx context.Context) (PackReport, error) {
			calls++
			if calls > 1 {
				return PackReport{}, context.Canceled
			}
			<-runCtx.Done()
			return PackReport{}, pack.ErrVerificationIncomplete
		}, nil)
		require.ErrorIs(t, err, pack.ErrVerificationIncomplete)
		require.Equal(t, 1, calls)
	})
}

func TestRunPackScheduleRetriesTransactionCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const interval = 200 * time.Millisecond
		var calls atomic.Int32
		secondStarted := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- RunPackSchedule(t.Context(), interval,
				func(runCtx context.Context) (PackReport, error) {
					switch calls.Add(1) {
					case 1:
						<-runCtx.Done()
						return PackReport{}, errors.Join(runCtx.Err(), sql.ErrTxDone)
					case 2:
						close(secondStarted)
						return PackReport{}, context.Canceled
					default:
						return PackReport{}, nil
					}
				}, nil)
		}()

		time.Sleep(interval)
		synctest.Wait()
		time.Sleep(interval - time.Nanosecond)
		synctest.Wait()
		select {
		case <-secondStarted:
			t.Fatal("transaction cancellation retry started before a full interval")
		default:
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case <-secondStarted:
		default:
			t.Fatal("transaction cancellation was not retried")
		}
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, int32(2), calls.Load())
	})
}

func TestRunPackScheduleWaitsAfterSlowRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const interval = 200 * time.Millisecond
		ctx, cancel := context.WithCancel(t.Context())
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondStarted := make(chan struct{})
		var calls atomic.Int32
		done := make(chan error, 1)
		schedulerDone := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(releaseFirst) })
			cancel()
			<-schedulerDone
		})
		go func() {
			defer close(schedulerDone)
			done <- RunPackSchedule(ctx, interval, func(context.Context) (PackReport, error) {
				switch calls.Add(1) {
				case 1:
					close(firstStarted)
					<-releaseFirst
				case 2:
					close(secondStarted)
					cancel()
				}
				return PackReport{}, nil
			}, slog.New(slog.DiscardHandler))
		}()

		<-firstStarted
		time.Sleep(interval + 50*time.Millisecond)
		releaseOnce.Do(func() { close(releaseFirst) })
		synctest.Wait()
		time.Sleep(interval - time.Nanosecond)
		synctest.Wait()
		select {
		case <-secondStarted:
			t.Fatal("second pack started without a full interval after the slow run")
		default:
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case <-secondStarted:
		default:
			t.Fatal("second pack did not start after the post-run interval")
		}
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestRunPackScheduleRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()
	run := func(context.Context) (PackReport, error) { return PackReport{}, nil }
	require.ErrorContains(t, RunPackSchedule(t.Context(), 0, run, nil), "interval")
	require.ErrorContains(t, RunPackSchedule(t.Context(), time.Second, nil, nil), "runner")
}

func TestRunPackScheduleRetriesDeferredPassAfterShortDelay(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ interval, retry time.Duration }{
		{interval: time.Hour, retry: time.Minute},
		{interval: 20 * time.Second, retry: 20 * time.Second},
	} {
		t.Run(tt.interval.String(), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var logOutput bytes.Buffer
				calls := make(chan time.Time, 3)
				done := make(chan error, 1)
				start := time.Now()
				go func() {
					var n int
					done <- RunPackSchedule(ctx, tt.interval, func(context.Context) (PackReport, error) {
						n++
						calls <- time.Now()
						if n <= 2 {
							return PackReport{}, ErrPackDeferred
						}
						time.Sleep(5 * time.Second)
						cancel()
						return PackReport{Stats: packstore.PackStats{BlobsPacked: 1}}, nil
					}, slog.New(slog.NewTextHandler(&logOutput, nil)))
				}()

				for i := range 3 {
					at := <-calls
					assert.Equal(t, time.Duration(i)*tt.retry, at.Sub(start), "call %d", i+1)
				}
				require.ErrorIs(t, <-done, context.Canceled)
				assert.Equal(t, 1, strings.Count(logOutput.String(), `msg="automatic packing deferred; vault busy"`),
					"one log line per run of deferrals")
				assert.Contains(t, logOutput.String(), "retry="+tt.retry.String())
				if tt.retry >= tt.interval {
					assert.Equal(t, 1, strings.Count(logOutput.String(), `msg="automatic packing still deferred; vault busy"`))
				} else {
					assert.NotContains(t, logOutput.String(), `msg="automatic packing still deferred; vault busy"`)
				}
				assert.Contains(t, logOutput.String(), `msg="automatic packing completed" elapsed=5s`)
				assert.Contains(t, logOutput.String(), "deferrals=2 deferred_for="+(2*tt.retry).String())
			})
		})
	}
}

func TestRunPackScheduleWarnsOnceOnLongDeferralAndLogsEmptyRecovery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var logOutput bytes.Buffer
		done := make(chan error, 1)
		go func() {
			var n int
			done <- RunPackSchedule(ctx, 3*time.Minute, func(context.Context) (PackReport, error) {
				n++
				if n <= 5 {
					return PackReport{}, ErrPackDeferred
				}
				if n == 7 {
					cancel()
				}
				return PackReport{}, nil
			}, slog.New(slog.NewTextHandler(&logOutput, nil)))
		}()

		require.ErrorIs(t, <-done, context.Canceled)
		logs := logOutput.String()
		assert.Equal(t, 1, strings.Count(logs, `msg="automatic packing deferred; vault busy"`))
		assert.Equal(t, 1, strings.Count(logs, `msg="automatic packing still deferred; vault busy"`))
		assert.Contains(t, logs, `level=WARN msg="automatic packing still deferred; vault busy" deferrals=4 deferred_for=3m0s retry=1m0s`)
		assert.Equal(t, 1, strings.Count(logs, `msg="automatic packing completed"`),
			"empty recovery logs once to close the deferral streak; later empty passes stay quiet")
		assert.Contains(t, logs, "blobs=0 raw_bytes=0 packs=0 more=false deferrals=5 deferred_for=5m0s")
	})
}

func TestRunPackScheduleDeferralLetsSettleReturn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		settleCtx, cancelSettle := context.WithTimeout(t.Context(), time.Hour)
		defer cancelSettle()
		var calls atomic.Int32
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, supervisor.StartWorker("storage:pack", func(ctx context.Context) error {
			return RunPackSchedule(ctx, time.Hour, func(context.Context) (PackReport, error) {
				// A deferral that never lets Settle finish would poll forever.
				if calls.Add(1) > 10 {
					cancelSettle()
				}
				return PackReport{}, ErrPackDeferred
			}, slog.New(slog.DiscardHandler))
		}))

		require.NoError(t, supervisor.Settle(settleCtx))
		snapshots := supervisor.Snapshot()
		require.Len(t, snapshots, 1)
		assert.Equal(t, jobs.StatusRunning, snapshots[0].Status)
		assert.False(t, snapshots[0].Busy, "a parked deferral is idle")
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}

func TestRunPackScheduleDeferralWithWaitingContentKeepsSettlePolling(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		var calls atomic.Int32
		var packed atomic.Bool
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, supervisor.StartWorker("storage:pack", func(ctx context.Context) error {
			return RunPackSchedule(ctx, time.Hour, func(context.Context) (PackReport, error) {
				switch calls.Add(1) {
				case 1, 2:
					// Another worker's poll held the gate while loose content waited.
					return PackReport{More: true}, ErrPackDeferred
				case 3:
					packed.Store(true)
					return PackReport{Stats: packstore.PackStats{BlobsPacked: 1}}, nil
				}
				return PackReport{}, nil
			}, slog.New(slog.DiscardHandler))
		}))

		require.NoError(t, supervisor.Settle(ctx))
		assert.True(t, packed.Load(), "Settle returned while loose content waited for a deferred pass")
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}

func TestTryPackReturnsBusyWithoutWaitingForStorageLease(t *testing.T) {
	t.Parallel()
	pack.EncodeFrame(make([]byte, 1024), pack.DefaultZstdLevel)
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		metadata, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, metadata.Close()) })
		blobsDir := filepath.Join(root, "blobs")
		require.NoError(t, os.MkdirAll(filepath.Join(blobsDir, "tmp"), 0o700))
		blobs, err := blob.New(store.NewPackCatalog(metadata), blobsDir)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, blobs.Close()) })

		hash, size, err := blobs.WriteContext(t.Context(), strings.NewReader("try-pack content"))
		require.NoError(t, err)
		_, err = metadata.CreateFile(t.Context(), metadata.RootID(), "try-pack.txt", hash, size, "text/plain")
		require.NoError(t, err)

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
		leaseDone := make(chan error, 1)
		go func() {
			leaseDone <- blobs.WithMaintenance(t.Context(), func() error {
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered

		report, err := TryPack(t.Context(), metadata, blobs, 1<<20)
		require.ErrorIs(t, err, packstore.ErrMaintenanceBusy)
		assert.Zero(t, report.Stats.BlobsPacked)
		assert.Zero(t, report.Stats.PacksSealed)

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = TryPack(canceledCtx, metadata, blobs, 1<<20)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, packstore.ErrMaintenanceBusy)

		releaseOnce.Do(func() { close(release) })
		require.NoError(t, <-leaseDone)

		report, err = TryPack(t.Context(), metadata, blobs, 1<<20)
		require.NoError(t, err)
		assert.Equal(t, 1, report.Stats.BlobsPacked)
		assert.Equal(t, 1, report.Stats.PacksSealed)
		assert.False(t, report.More)
	})
}
