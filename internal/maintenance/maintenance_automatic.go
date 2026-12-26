package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.kenn.io/kit/pack"

	"go.kenn.io/docbank/internal/jobs"
)

// ErrPackDeferred reports that a scheduled pack pass did not start because the
// vault was busy. RunPackSchedule retries it after a short delay. The report
// returned with it sets More when loose content is waiting.
var ErrPackDeferred = errors.New("automatic packing deferred: vault busy")

// packDeferralRetry bounds how long a deferred pass waits before trying again.
const packDeferralRetry = time.Minute

// RunPackSchedule performs one bounded pack immediately and then once per
// interval until shutdown. Each run is canceled at the interval and only a
// cancellation caused by that deadline is retried. A run that returns
// ErrPackDeferred is retried after min(interval, packDeferralRetry).
func RunPackSchedule(
	ctx context.Context,
	interval time.Duration,
	run func(context.Context) (PackReport, error),
	logger *slog.Logger,
) error {
	if interval <= 0 {
		return errors.New("automatic pack interval must be positive")
	}
	if run == nil {
		return errors.New("automatic pack runner is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var (
		deferrals      int
		deferredSince  time.Time
		warnedDeferral bool
	)
	for {
		// found records whether this run packed anything or left more to pack.
		var found bool
		runCtx, cancelRun := context.WithTimeout(ctx, interval)
		jobs.ReportBusy(ctx, true)
		started := time.Now()
		report, err := run(runCtx)
		elapsed := time.Since(started)
		jobs.ReportIdle(ctx, report.Stats.BlobsPacked > 0 || report.Stats.PacksSealed > 0 || (report.More && !errors.Is(err, ErrPackDeferred)))
		deadlineExceeded := errors.Is(runCtx.Err(), context.DeadlineExceeded)
		cancelRun()
		if errors.Is(err, ErrPackDeferred) {
			retry := min(interval, packDeferralRetry)
			if deferrals == 0 {
				deferredSince = started
				logger.Info("automatic packing deferred; vault busy", "retry", retry)
			}
			deferrals++
			deferredFor := started.Sub(deferredSince)
			if !warnedDeferral && deferredFor >= interval {
				warnedDeferral = true
				logger.Warn("automatic packing still deferred; vault busy",
					"deferrals", deferrals,
					"deferred_for", deferredFor,
					"retry", retry,
				)
			}
			// Settle polls again only while loose content waits, so a pass
			// deferred behind another worker's brief poll still runs.
			if err := jobs.Idle(ctx, retry, report.More); err != nil {
				return err
			}
			continue
		}
		streakDeferrals := deferrals
		var streakDuration time.Duration
		if streakDeferrals > 0 {
			streakDuration = started.Sub(deferredSince)
			deferrals = 0
			deferredSince = time.Time{}
			warnedDeferral = false
		}
		if err != nil && ctx.Err() == nil && deadlineExceeded && isCancellationOnly(err) {
			found = true
			attrs := []any{
				"interval", interval,
				"elapsed", elapsed,
				"blobs", report.Stats.BlobsPacked,
				"raw_bytes", report.Stats.BytesPacked,
				"packs", report.Stats.PacksSealed,
				"error", err,
			}
			if streakDeferrals > 0 {
				attrs = append(attrs, "deferrals", streakDeferrals, "deferred_for", streakDuration)
			}
			logger.Warn("automatic packing canceled at interval; retrying", attrs...)
		} else if err != nil {
			return fmt.Errorf("automatic packing: %w", err)
		} else {
			stats := report.Stats
			found = stats.BlobsPacked > 0 || stats.PacksSealed > 0 || report.More
			if found || streakDeferrals > 0 {
				attrs := []any{
					"elapsed", elapsed,
					"blobs", stats.BlobsPacked,
					"raw_bytes", stats.BytesPacked,
					"packs", stats.PacksSealed,
					"more", report.More,
				}
				if streakDeferrals > 0 {
					attrs = append(attrs, "deferrals", streakDeferrals, "deferred_for", streakDuration)
				}
				logger.Info("automatic packing completed", attrs...)
			}
		}
		if err := jobs.Idle(ctx, interval, found); err != nil {
			return err
		}
	}
}

func isCancellationOnly(err error) bool {
	cancelled, independent := classifyCancellation(err)
	return cancelled && !independent
}

func classifyCancellation(err error) (cancelled, independent bool) {
	if err == nil {
		return false, false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		if len(joined.Unwrap()) == 0 {
			return false, true
		}
		for _, cause := range joined.Unwrap() {
			causeCancelled, causeIndependent := classifyCancellation(cause)
			cancelled = cancelled || causeCancelled
			independent = independent || causeIndependent
		}
		return cancelled, independent
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return classifyCancellation(wrapped.Unwrap())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true, false
	}
	// These accompany canceled transactions or streams; neither alone
	// establishes cancellation or excuses an independent failure.
	if errors.Is(err, sql.ErrTxDone) || errors.Is(err, pack.ErrVerificationIncomplete) {
		return false, false
	}
	return false, true
}
