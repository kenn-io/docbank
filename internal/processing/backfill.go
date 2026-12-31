package processing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
)

const (
	backfillFirstRetryDelay = 5 * time.Second
	backfillMaxRetryDelay   = 10 * time.Minute
	backfillListRetryDelay  = 5 * time.Second
	backfillBatchPause      = 100 * time.Millisecond
	backfillMaxIdleDelay    = 10 * time.Second
	backfillDrainAttempts   = 3
)

var errBackfillControl = errors.New("reading backfill lane control")

// Backfill walks a catalog listing in key order, processes every target under
// the daemon's mutation gate, and retries failed targets with a per-target
// backoff so one bad original cannot pin the whole scan. It is the one
// daemon loop shape for catalog-driven derived data: auxiliary checksums and
// source metadata both run through it.
type Backfill[T any] struct {
	// Name labels log lines.
	Name string
	// Page is the number of targets listed per catalog call.
	Page int
	// IdleDelay is the first wait after an empty scan; it doubles up to ten
	// seconds while the scan stays empty unless MaxIdleDelay is set.
	IdleDelay time.Duration
	// Wake interrupts an empty scan wait when new targets arrive.
	Wake <-chan struct{}
	// MaxIdleDelay caps the empty-scan wait; zero defaults to ten seconds.
	MaxIdleDelay time.Duration
	// DrainOnce makes Run return nil once a scan finds nothing to do and no
	// retries are pending, for backfills that only cover pre-existing rows.
	// Three consecutive listing failures or three failures of one target return
	// the last error so synchronous callers do not wait indefinitely.
	DrainOnce bool
	// WriteRevision changes after committed catalog writes. When set, a scan
	// that succeeds at nothing settles until the revision changes or a retry is due.
	// DrainOnce ignores it.
	WriteRevision func() uint64
	// Busy reports work whose completion does not change WriteRevision.
	// A busy lane keeps listing until that work finishes.
	Busy func() bool
	// List returns targets ordered by key after the given cursor.
	List func(ctx context.Context, after string, limit int) ([]T, error)
	// Key returns the ordering key of one target, which is also its cursor.
	Key func(T) string
	// Process handles one target; its error schedules a retry.
	Process func(ctx context.Context, target T) error
	// OnRetryDropped releases per-target state when a failed target leaves the listing.
	OnRetryDropped func(key string)
	// Mutate runs fn on the shared side of the maintenance gate. It may be
	// nil when no gate applies.
	Mutate func(ctx context.Context, fn func() error) error
	// Logger receives retry warnings. It may be nil.
	Logger *slog.Logger
	// Now supplies the clock; nil means store.Now.
	Now func() time.Time
	// Control supplies pause and concurrency settings; nil means unpaused with
	// concurrency 1.
	Control func(context.Context) (processingstore.LaneControl, error)
}

// Run executes the backfill until ctx ends, or until the scan drains when
// DrainOnce is set.
func (b *Backfill[T]) Run(ctx context.Context) error {
	jobs.ReportBusy(ctx, false)
	if err := b.validate(); err != nil {
		return err
	}
	retries := newBackfillRetrySet()
	cursor := ""
	idleDelay := b.IdleDelay
	maxIdleDelay := b.MaxIdleDelay
	if maxIdleDelay <= 0 {
		maxIdleDelay = backfillMaxIdleDelay
	}
	listFailures := 0
	// passFound records whether the scan since the cursor last reset attempted
	// any target.
	passFound := false
	passSucceeded := false
	var settled bool
	var lastScan time.Time
	var revision, settledRevision uint64
	for {
		if !b.DrainOnce && b.WriteRevision != nil && cursor == "" {
			revision = b.WriteRevision()
			if revision != settledRevision || retries.waitDelay(b.now(), idleDelay) == 0 {
				settled = false
			}
		}
		var targets []T
		var err error
		if !settled {
			targets, err = b.List(ctx, cursor, b.Page)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			listFailures++
			if b.DrainOnce && listFailures >= backfillDrainAttempts {
				return err
			}
			b.warn("listing backfill targets will retry", "error", err)
			// Only the next attempt can tell whether listing works again.
			jobs.ReportRetryPending(ctx, true)
			if err := jobs.Idle(ctx, backfillListRetryDelay, false); err != nil {
				return err
			}
			continue
		}
		listFailures = 0
		if len(targets) == 0 {
			cursor = ""
			if !settled {
				retries.retainSeen(b.OnRetryDropped)
			}
			if b.DrainOnce && len(retries) == 0 {
				return nil
			}
			if !b.DrainOnce && b.WriteRevision != nil && !passSucceeded && (b.Busy == nil || !b.Busy()) {
				settled, settledRevision = true, revision
			}
			// Only a completed scan reports no work to Settle. Targets in retry
			// backoff become ready only with time.
			jobs.ReportRetryPending(ctx, len(retries) > 0)
			// Batch arrivals for one idle delay after a wake.
			wake := b.Wake
			delay := retries.waitDelay(b.now(), idleDelay)
			if remaining := b.IdleDelay - time.Since(lastScan); wake != nil && remaining > 0 {
				delay = min(delay, remaining)
				wake = nil
			}
			wait := jobs.IdleUntil(ctx, delay, passFound, wake)
			if wait.Err != nil {
				return wait.Err
			}
			if wait.Woke {
				lastScan = time.Now()
			}
			passFound, passSucceeded = false, false
			idleDelay = min(idleDelay*2, maxIdleDelay)
			continue
		}
		attempted, succeeded, err := b.processPage(ctx, targets, retries)
		passFound = passFound || attempted > 0
		passSucceeded = passSucceeded || succeeded > 0
		if attempted > 0 {
			idleDelay = b.IdleDelay
		}
		// A failed control read can stop mid-page; relist it instead of skipping the rest.
		if !errors.Is(err, errBackfillControl) {
			cursor = b.Key(targets[len(targets)-1])
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if b.DrainOnce {
				for _, retry := range retries {
					if retry.failures >= backfillDrainAttempts {
						return err
					}
				}
			}
			b.warn("backfill will retry", "error", err)
		}
		if len(targets) == b.Page && attempted == len(targets) || attempted == 0 && err == nil && !b.DrainOnce && b.WriteRevision != nil {
			continue
		}
		delay := backfillBatchPause
		// Later pages are still unread, so a pause inside a scan reports found
		// work: Settle wakes the backfill to read on instead of waiting it out.
		found := true
		if errors.Is(err, errBackfillControl) {
			// The page is relisted, so an overdue retry must not make this a busy
			// loop. Only the next control read can tell whether it works again.
			delay = backfillListRetryDelay
			found = false
			jobs.ReportRetryPending(ctx, true)
		}
		if err := jobs.Idle(ctx, delay, found); err != nil {
			return err
		}
	}
}

// processPage dispatches ready targets in key order while the lane is
// unpaused and below its concurrency, rereading the control before each
// dispatch and every poll interval while it waits.
func (b *Backfill[T]) processPage(
	ctx context.Context, targets []T, retries backfillRetrySet,
) (attempted, succeeded int, pageErr error) {
	type result struct {
		key       string
		started   time.Time
		err       error
		recovered any
	}
	results := make(chan result, len(targets))
	active, next := 0, 0
	var recovered any
	record := func(done result) {
		active--
		jobs.ReportBusy(ctx, active > 0)
		if done.recovered != nil {
			recovered = done.recovered
			next = len(targets)
		}
		if done.err != nil {
			retries.failed(done.key, done.started)
			pageErr = errors.Join(pageErr, done.err)
		} else {
			retries.succeeded(done.key)
			succeeded++
		}
	}
	defer func() {
		for active > 0 {
			record(<-results)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()
	for {
		for next < len(targets) && !retries.ready(b.Key(targets[next]), b.now()) {
			retries.seen(b.Key(targets[next]))
			next++
		}
		if next == len(targets) && active == 0 {
			return attempted, succeeded, pageErr
		}
		if err := ctx.Err(); err != nil {
			return attempted, succeeded, err
		}
		var poll <-chan time.Time
		if next < len(targets) {
			control, err := b.control(ctx)
			if err != nil {
				return attempted, succeeded, errors.Join(pageErr, err)
			}
			if !control.Paused && active < control.Concurrency {
				target := targets[next]
				next++
				active++
				jobs.ReportBusy(ctx, true)
				attempted++
				go func(done result) {
					defer func() {
						done.recovered = recover()
						results <- done
					}()
					done.err = b.mutate(ctx, func() error { return b.Process(ctx, target) })
				}(result{key: b.Key(target), started: b.now()})
				continue
			}
			poll = time.After(jobs.LanePollInterval)
		}
		select {
		case done := <-results:
			record(done)
		case <-ctx.Done():
			return attempted, succeeded, ctx.Err()
		case <-poll:
		}
	}
}

// control reports the lane settings; a Backfill without Control runs one
// target at a time and never pauses.
func (b *Backfill[T]) control(ctx context.Context) (processingstore.LaneControl, error) {
	if b.Control == nil {
		return processingstore.LaneControl{Concurrency: 1}, nil
	}
	control, err := b.Control(ctx)
	if err != nil {
		return processingstore.LaneControl{}, fmt.Errorf("%w: %w", errBackfillControl, err)
	}
	return control, nil
}

func (b *Backfill[T]) validate() error {
	if b.List == nil || b.Key == nil || b.Process == nil {
		return errors.New("backfill requires List, Key, and Process")
	}
	if b.Page <= 0 || b.IdleDelay <= 0 {
		return errors.New("backfill requires a positive page size and idle delay")
	}
	return nil
}

func (b *Backfill[T]) mutate(ctx context.Context, fn func() error) error {
	if b.Mutate == nil {
		return fn()
	}
	return b.Mutate(ctx, fn)
}

func (b *Backfill[T]) now() time.Time {
	if b.Now == nil {
		return corestore.Now().UTC()
	}
	return b.Now()
}

func (b *Backfill[T]) warn(msg string, args ...any) {
	if b.Logger != nil {
		b.Logger.Warn(msg, append([]any{"backfill", b.Name}, args...)...)
	}
}

type backfillRetryState struct {
	failures  uint
	notBefore time.Time
	// seenThisScan records that the current scan still lists the target, so
	// retries for rows that disappeared are dropped when the scan drains.
	seenThisScan bool
}

// backfillRetrySet quarantines failing targets with exponential backoff
// without blocking unrelated targets in the same page.
type backfillRetrySet map[string]*backfillRetryState

func newBackfillRetrySet() backfillRetrySet {
	return make(backfillRetrySet)
}

func (retries backfillRetrySet) ready(key string, now time.Time) bool {
	state, found := retries[key]
	return !found || !now.Before(state.notBefore)
}

func (retries backfillRetrySet) seen(key string) {
	if state, found := retries[key]; found {
		state.seenThisScan = true
	}
}

func (retries backfillRetrySet) failed(key string, now time.Time) {
	state, found := retries[key]
	if !found {
		state = &backfillRetryState{}
		retries[key] = state
	}
	state.failures++
	state.seenThisScan = true
	delay := backfillFirstRetryDelay
	for attempt := uint(1); attempt < state.failures && delay < backfillMaxRetryDelay; attempt++ {
		delay = min(delay*2, backfillMaxRetryDelay)
	}
	state.notBefore = now.Add(delay)
}

func (retries backfillRetrySet) succeeded(key string) {
	delete(retries, key)
}

// retainSeen drops retries for targets the completed scan no longer listed
// and resets the marks for the next scan.
func (retries backfillRetrySet) retainSeen(onDrop func(string)) {
	for key, state := range retries {
		if !state.seenThisScan {
			delete(retries, key)
			if onDrop != nil {
				onDrop(key)
			}
			continue
		}
		state.seenThisScan = false
	}
}

// waitDelay returns the time until the earliest retry, capped at fallback,
// or zero when a retry is already due.
func (retries backfillRetrySet) waitDelay(now time.Time, fallback time.Duration) time.Duration {
	if len(retries) == 0 {
		return fallback
	}
	var delay time.Duration
	for _, state := range retries {
		if !now.Before(state.notBefore) {
			return 0
		}
		candidate := state.notBefore.Sub(now)
		if delay == 0 || candidate < delay {
			delay = candidate
		}
	}
	return min(delay, fallback)
}
