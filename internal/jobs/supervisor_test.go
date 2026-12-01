package jobs

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSupervisorTracksDeterministicTerminalStates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(t.Context(), discardLogger())
		blocked := make(chan struct{})
		require.NoError(t, s.Start("z-running", func(ctx context.Context) error {
			close(blocked)
			<-ctx.Done()
			return ctx.Err()
		}))
		<-blocked
		require.NoError(t, s.Start("a-complete", func(context.Context) error { return nil }))
		require.NoError(t, s.Start("m-failed", func(context.Context) error { return errors.New("broken") }))

		transientRelease := make(chan struct{})
		require.NoError(t, s.StartTransient("request", func(context.Context) error {
			<-transientRelease
			return nil
		}))
		assert.Len(t, s.Snapshot(), 4)
		close(transientRelease)

		synctest.Wait()
		jobs := s.Snapshot()
		require.True(t, len(jobs) == 3 && jobs[0].Status == StatusCompleted && jobs[1].Status == StatusFailed)
		assert.Equal(t, []string{"a-complete", "m-failed", "z-running"},
			[]string{jobs[0].Name, jobs[1].Name, jobs[2].Name})
		assert.Equal(t, "broken", jobs[1].Error)
		assert.False(t, jobs[0].Busy)
		assert.False(t, jobs[1].Busy)
		assert.True(t, jobs[2].Busy)
		assert.Nil(t, jobs[2].FinishedAt)

		require.NoError(t, s.Shutdown(t.Context()))
		jobs = s.Snapshot()
		assert.Equal(t, StatusCancelled, jobs[2].Status)
		assert.False(t, jobs[2].Busy)
		assert.NotNil(t, jobs[2].FinishedAt)
	})
}

func TestSupervisorRejectsDuplicateInvalidAndPostStopJobs(t *testing.T) {
	s := New(t.Context(), discardLogger())
	require.ErrorIs(t, s.Start("Bad Name", func(context.Context) error { return nil }), ErrInvalid)
	require.ErrorIs(t, s.Start("missing", nil), ErrInvalid)
	require.NoError(t, s.Start("watch:inbox", func(context.Context) error { return nil }))
	require.ErrorIs(t, s.Start("watch:inbox", func(context.Context) error { return nil }), ErrDuplicate)
	require.NoError(t, s.Shutdown(t.Context()))
	require.ErrorIs(t, s.Start("late", func(context.Context) error { return nil }), ErrClosed)
}

func TestSupervisorCapturesPanicsAndBoundsErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(t.Context(), discardLogger())
		require.NoError(t, s.Start("panic", func(context.Context) error { panic("boom") }))
		require.NoError(t, s.Start("long-error", func(context.Context) error {
			return errors.New(strings.Repeat("x", 5000))
		}))
		synctest.Wait()
		jobs := s.Snapshot()
		require.True(t, len(jobs) == 2 && jobs[0].Status == StatusFailed && jobs[1].Status == StatusFailed)
		assert.Equal(t, "long-error", jobs[0].Name)
		assert.Len(t, jobs[0].Error, 4096)
		assert.Equal(t, "panic: boom", jobs[1].Error)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestSupervisorShutdownHonorsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(t.Context(), discardLogger())
		release := make(chan struct{})
		released := false
		defer func() {
			if !released {
				close(release)
			}
		}()
		require.NoError(t, s.Start("stuck", func(context.Context) error {
			<-release
			return nil
		}))

		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		require.ErrorIs(t, s.Shutdown(ctx), context.DeadlineExceeded)
		close(release)
		released = true
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func TestWorkIdleForStartsWhenBusyJobReturns(t *testing.T) {
	t.Run("returns while busy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := New(t.Context(), discardLogger())
			release := make(chan struct{})
			require.NoError(t, s.Start("job", func(ctx context.Context) error {
				ReportBusy(ctx, true)
				<-release
				return nil
			}))
			synctest.Wait()
			require.Zero(t, s.WorkIdleFor())
			close(release)
			synctest.Wait()
			time.Sleep(time.Second)
			require.Equal(t, time.Second, s.WorkIdleFor())
			require.NoError(t, s.Shutdown(t.Context()))
		})
	})
	t.Run("reports idle before returning", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := New(t.Context(), discardLogger())
			release := make(chan struct{})
			require.NoError(t, s.Start("job", func(ctx context.Context) error {
				ReportBusy(ctx, true)
				ReportBusy(ctx, false)
				<-release
				return nil
			}))
			synctest.Wait()
			time.Sleep(time.Second)
			require.Equal(t, time.Second, s.WorkIdleFor())
			close(release)
			synctest.Wait()
			require.Equal(t, time.Second, s.WorkIdleFor())
			require.NoError(t, s.Shutdown(t.Context()))
		})
	})
	t.Run("running without reported work", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := New(t.Context(), discardLogger())
			require.NoError(t, s.Start("job", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }))
			synctest.Wait()
			time.Sleep(time.Minute)
			require.GreaterOrEqual(t, s.WorkIdleFor(), time.Minute)
			require.NoError(t, s.Shutdown(t.Context()))
		})
	})
}

func TestSupervisorReportsErrorSummary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(t.Context(), discardLogger())
		step := make(chan int)
		require.NoError(t, s.Start("watch:inbox", func(ctx context.Context) error {
			for range step {
				switch <-step {
				case 1:
					ReportErrorSummary(ctx, errors.New("detail"), "summary")
				case 2:
					ReportError(ctx, errors.New("ordinary"))
				case 3:
					ReportErrorSummary(ctx, nil, "ignored")
				case 4:
					ReportErrorSummary(ctx, errors.New("detail"), "summary")
					return errors.New("terminal")
				}
			}
			return nil
		}))
		for _, n := range []int{1, 2, 3, 4} {
			step <- 0
			step <- n
			synctest.Wait()
			job := s.Snapshot()[0]
			switch n {
			case 1:
				assert.Equal(t, "detail", job.Error)
				assert.Equal(t, "summary", job.ErrorSummary)
			case 2:
				assert.Equal(t, "ordinary", job.Error)
				assert.Empty(t, job.ErrorSummary)
			case 3:
				assert.Empty(t, job.Error)
				assert.Empty(t, job.ErrorSummary)
			case 4:
				assert.Equal(t, "terminal", job.Error)
				assert.Empty(t, job.ErrorSummary)
			}
		}
		close(step)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}
