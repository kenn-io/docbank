package jobs

import (
	"bytes"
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
		err := s.Shutdown(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: stuck")
		close(release)
		released = true
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestJobThatReturnsCleanlyAfterStopIsCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(t.Context(), discardLogger())
		require.NoError(t, s.Start("watch:inbox", func(ctx context.Context) error {
			<-ctx.Done()
			return nil
		}))
		// Stop cancels the job without joining it, so the worker group has not
		// begun to stop when the job returns.
		s.Stop()
		synctest.Wait()
		job := s.Snapshot()[0]
		assert.Equal(t, StatusCancelled, job.Status)
		assert.NotNil(t, job.FinishedAt)
		assert.Empty(t, job.Error)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestTransientJobsReuseTheNamesTheyAreJoinedUnder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(t.Context(), discardLogger())
		finish := func(context.Context) error { return nil }
		require.NoError(t, s.StartTransient("process:browser:first", finish))
		require.NoError(t, s.StartTransient("process:browser:second", finish))
		synctest.Wait()
		require.Empty(t, s.Snapshot(), "a finished transient job leaves the snapshot")

		release := make(chan struct{})
		stuck := func(context.Context) error {
			<-release
			return nil
		}
		require.NoError(t, s.StartTransient("process:browser:third", stuck))
		require.NoError(t, s.StartTransient("process:browser:fourth", stuck))
		synctest.Wait()
		running := s.Snapshot()
		require.Len(t, running, 2)
		assert.Equal(t, "process:browser:fourth", running[0].Name)
		assert.Equal(t, "process:browser:third", running[1].Name)
		assert.Equal(t, StatusRunning, running[0].Status)
		assert.False(t, running[0].StartedAt.IsZero())

		// Four jobs ran and two run now, so two names are in use: the first
		// two were given back when their jobs finished.
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		err := s.Shutdown(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: process:browser#1, process:browser#2: ")
		close(release)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestFailedTransientJobIsLoggedUnderItsOwnName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logged bytes.Buffer
		s := New(t.Context(), slog.New(slog.NewTextHandler(&logged, nil)))
		require.NoError(t, s.StartTransient("process:browser:first", func(context.Context) error {
			return errors.New("synthetic failure")
		}))
		synctest.Wait()
		require.NoError(t, s.Shutdown(t.Context()))
		assert.Contains(t, logged.String(), "process:browser:first: synthetic failure")
	})
}

// A declaration that cannot start stops the ones after it. Which jobs did
// start therefore shows the order they were started in.
func TestStartJobsStartsDeclarationsInNameOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(t.Context(), discardLogger())
		wait := func(ctx context.Context) error { <-ctx.Done(); return nil }
		declared := []Job{Worker("watch:c", wait), {Name: "probe:b"}, Worker("extract:a", wait)}
		require.ErrorIs(t, s.StartJobs(declared), ErrInvalid)
		synctest.Wait()
		names := []string{}
		for _, job := range s.Snapshot() {
			names = append(names, job.Name)
		}
		assert.Equal(t, []string{"extract:a"}, names, "only the job named before the one that cannot start has started")
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestStartJobsStartsWorkersAndPlainJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(t.Context(), discardLogger())
		wait := func(ctx context.Context) error { <-ctx.Done(); return nil }
		declared := []Job{Worker("watch:b", wait), {Name: "probe:c", Run: wait}, Worker("extract:a", wait)}
		require.NoError(t, s.StartJobs(declared))
		synctest.Wait()

		// Only the declared workers take part in Settle. Neither parks, so
		// Settle names both and leaves out the plain job.
		settleCtx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		err := s.Settle(settleCtx)
		require.ErrorContains(t, err, "still polling: extract:a, watch:b")
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestStartJobsNamesTheJobThatCouldNotStart(t *testing.T) {
	s := New(t.Context(), discardLogger())
	run := func(context.Context) error { return nil }
	err := s.StartJobs([]Job{{Name: "watch:inbox", Run: run}, {Name: "watch:inbox", Run: run}})
	require.ErrorIs(t, err, ErrDuplicate)
	require.ErrorContains(t, err, "starting background job watch:inbox")
	require.NoError(t, s.Shutdown(t.Context()))
}

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func TestWorkingCountsOnlyReportedBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(t.Context(), discardLogger())
		steps := make(chan int)
		release := make(chan struct{})
		require.NoError(t, s.Start("paused", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }))
		require.NoError(t, s.Start("worker", func(ctx context.Context) error {
			for step := range steps {
				switch step {
				case 1:
					ReportBusy(ctx, true)
				case 2:
					ReportBusy(ctx, false)
				case 3:
					ReportIdle(ctx, false)
				}
			}
			ReportBusy(ctx, true)
			<-release
			panic("synthetic worker panic")
		}))
		synctest.Wait()
		require.Positive(t, s.WorkIdleFor())
		steps <- 1
		synctest.Wait()
		require.Zero(t, s.WorkIdleFor())
		steps <- 2
		synctest.Wait()
		require.Zero(t, s.WorkIdleFor())
		time.Sleep(time.Nanosecond)
		idleAfterWork := s.WorkIdleFor()
		require.Positive(t, idleAfterWork)
		steps <- 1
		steps <- 3
		synctest.Wait()
		require.Equal(t, idleAfterWork, s.WorkIdleFor())
		close(steps)
		synctest.Wait()
		require.Zero(t, s.WorkIdleFor())
		close(release)
		synctest.Wait()
		require.Equal(t, idleAfterWork, s.WorkIdleFor())
		require.Equal(t, StatusFailed, s.Snapshot()[1].Status)
		require.NoError(t, s.Shutdown(t.Context()))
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

// The worker group logs a transient job under a pooled name. A panic must
// still say which request it belongs to.
func TestPanickedTransientJobIsLoggedUnderItsOwnName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logged bytes.Buffer
		s := New(t.Context(), slog.New(slog.NewTextHandler(&logged, nil)))
		require.NoError(t, s.StartTransient("process:browser:first", func(context.Context) error {
			panic("synthetic panic")
		}))
		synctest.Wait()
		require.NoError(t, s.Shutdown(t.Context()))
		assert.Contains(t, logged.String(), "process:browser:first: synthetic panic")
		assert.Contains(t, logged.String(), "TestPanickedTransientJobIsLoggedUnderItsOwnName",
			"the stack must still name where the job panicked")
	})
}

// logWrite is a log destination that runs a function for each record.
type logWrite func()

func (write logWrite) Write(p []byte) (int, error) {
	write()
	return len(p), nil
}

// The worker group logs a failure before it records it. A caller that Settle
// has released must read the job's final status all the same, however long
// that log write takes.
func TestSettledJobHasItsFinalStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		written := make(chan struct{})
		// The log write does not return until the test has read the status.
		s := New(t.Context(), slog.New(slog.NewTextHandler(logWrite(func() { <-written }), nil)))
		require.NoError(t, s.StartWorker("probe:a", func(context.Context) error {
			return errors.New("synthetic failure")
		}))
		require.NoError(t, s.Settle(t.Context()))

		jobs := s.Snapshot()
		require.Len(t, jobs, 1)
		assert.Equal(t, StatusFailed, jobs[0].Status)
		assert.Equal(t, "synthetic failure", jobs[0].Error)
		assert.NotNil(t, jobs[0].FinishedAt)

		close(written)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}
