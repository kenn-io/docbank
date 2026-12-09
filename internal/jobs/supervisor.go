// Package jobs supervises daemon-owned background work.
//
// A lifecycle.Workers group runs the jobs: it starts each one, recovers and
// logs a panic or a failure, and joins them all at shutdown. The Supervisor
// adds what docbank's jobs need on top: one shared context, unique names, the
// status a client reads, the busy flag and error a running job reports, and
// the parking that lets Settle drive polling workers.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.kenn.io/kit/lifecycle"
)

var (
	ErrClosed    = errors.New("background job supervisor is stopping")
	ErrDuplicate = errors.New("background job name is already registered")
	ErrInvalid   = errors.New("invalid background job")
)

// Status is the current terminal or non-terminal state of one named job.
type Status string

const (
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
)

// Snapshot is a stable copy of one job's observable state.
type Snapshot struct {
	Name         string
	Status       Status
	Busy         bool
	StartedAt    time.Time
	FinishedAt   *time.Time
	Error        string
	ErrorSummary string
}

// state is what the Supervisor keeps for one job.
type state struct {
	name string
	// workerName is the job's name in the worker group. It is the job's own
	// name, except for a transient job.
	workerName string
	// done is set once the job's function has returned or panicked. status,
	// finishedAt and failure are set with it, in one step, so that a caller
	// Settle has released reads the job's final status.
	done       bool
	status     Status
	startedAt  time.Time
	finishedAt time.Time
	failure    string
	// busy, reported and summary are what the running job last reported.
	busy     bool
	reported string
	summary  string

	transient bool
	working   bool
	// worker marks a polling worker that parks in Idle between polls.
	worker bool
	// wake is non-nil while the worker is parked in Idle. Settle closes it.
	wake chan struct{}
	// pollRound is the settle round in which the worker's current or latest
	// poll began.
	pollRound uint64
	// retryPending records the worker's latest ReportRetryPending.
	retryPending bool
}

type reportErrorKey struct{}
type reportBusyKey struct{}
type idleKey struct{}
type reportFoundKey struct{}
type reportRetryKey struct{}

// ReportRetryPending records whether a worker holds work that only a later
// retry time can make ready, such as a target in retry backoff. Settle cannot
// finish that work early, so it treats the worker as settled and names it in
// Supervisor.PendingRetries. Calls outside a job started with StartWorker have
// no effect.
func ReportRetryPending(ctx context.Context, pending bool) {
	if report, ok := ctx.Value(reportRetryKey{}).(func(bool)); ok {
		report(pending)
	}
}

// ReportFound records that a worker did work, for a worker whose waits are far
// from the work, so it parks with found set to false. Settle then runs another
// round. Calls outside a job started with StartWorker have no effect.
func ReportFound(ctx context.Context) {
	if report, ok := ctx.Value(reportFoundKey{}).(func()); ok {
		report()
	}
}

// Idle waits delay before a polling worker polls again, or until ctx ends.
// found reports whether the polls since the worker last waited did any work.
// Inside a job started with StartWorker, Supervisor.Settle can end the wait
// early. Idle waits only on a timer and channels, so it runs on fake time in a
// synctest bubble.
func Idle(ctx context.Context, delay time.Duration, found bool) error {
	settle, resume := Park(ctx, found)
	defer resume()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	case <-settle:
		return nil
	}
}

// Park lets a worker that waits in its own select take part in Settle, as
// Idle does. found has the same meaning as for Idle. The worker adds the
// returned channel to its select; Settle closes it to ask for another poll.
// The worker calls resume when it starts its next poll. Outside a job started
// with StartWorker, the channel is nil and resume does nothing.
func Park(ctx context.Context, found bool) (settle <-chan struct{}, resume func()) {
	if park, ok := ctx.Value(idleKey{}).(func(bool) (<-chan struct{}, func())); ok {
		return park(found)
	}
	return nil, func() {}
}

// ReportBusy distinguishes processing an item from waiting for work. Long-lived
// workers report false before polling and true only while processing items.
// A transition from busy to idle records completed work and starts a new idle
// window. Use ReportIdle with found=false for a poll that did no work.
// Calls outside a supervised job have no effect.
func ReportBusy(ctx context.Context, busy bool) {
	if report, ok := ctx.Value(reportBusyKey{}).(func(bool, bool)); ok {
		report(busy, true)
	}
}

// ReportIdle ends a poll and records whether it did useful work.
func ReportIdle(ctx context.Context, found bool) {
	if report, ok := ctx.Value(reportBusyKey{}).(func(bool, bool)); ok {
		report(false, found)
	}
}

// ReportError updates a running job's observable error. A nil error clears it.
// Calls outside a supervised job have no effect.
func ReportError(ctx context.Context, err error) {
	ReportErrorSummary(ctx, err, "")
}

// ReportErrorSummary records a detailed error and a browser-safe summary.
func ReportErrorSummary(ctx context.Context, err error, summary string) {
	if report, ok := ctx.Value(reportErrorKey{}).(func(error, string)); ok {
		report(err, summary)
	}
}

// Supervisor owns uniquely named goroutines. Stop prevents new
// jobs and cancels the shared root; Shutdown additionally waits for every job
// to return before the daemon closes resources they may use.
type Supervisor struct {
	ctx     context.Context
	cancel  context.CancelFunc
	workers *lifecycle.Workers

	// mu is taken before the worker group's own lock, never after it.
	mu       sync.Mutex
	jobs     map[string]*state
	lastWork time.Time

	// round counts Settle rounds. roundFound records that a worker found work
	// since the current round began.
	round      uint64
	roundFound bool
	// changed is closed and replaced whenever a worker parks or a job ends.
	changed chan struct{}
}

func New(parent context.Context, logger *slog.Logger) *Supervisor {
	if parent == nil {
		panic("jobs: nil parent context")
	}
	ctx, cancel := context.WithCancel(parent)
	workers := lifecycle.NewWorkers()
	workers.SetLogger(logger)
	return &Supervisor{
		ctx: ctx, cancel: cancel, workers: workers, jobs: make(map[string]*state),
		changed: make(chan struct{}),
	}
}

// Start registers and launches one job. Names remain reserved after a job
// finishes so status does not silently switch to a different run.
func (s *Supervisor) Start(name string, run func(context.Context) error) error {
	return s.start(name, run, false, false)
}

// StartWorker starts a job that Settle waits for: a long-lived polling worker
// that waits in Idle or Park between polls, or a one-shot operation that never
// parks, which Settle waits for until it returns.
func (s *Supervisor) StartWorker(name string, run func(context.Context) error) error {
	return s.start(name, run, false, true)
}

// StartTransient registers a job only until its runner returns. Shutdown still
// cancels and waits for it, but completed requests do not remain in Snapshot.
// The name is the kind of job, a colon, and what makes this run unique.
func (s *Supervisor) StartTransient(name string, run func(context.Context) error) error {
	return s.start(name, run, true, false)
}

func (s *Supervisor) start(name string, run func(context.Context) error, transient, worker bool) error {
	if err := validate(name, run); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return ErrClosed
	}
	if _, exists := s.jobs[name]; exists {
		return fmt.Errorf("job %q: %w", name, ErrDuplicate)
	}
	job := &state{
		name: name, workerName: name, status: StatusRunning, startedAt: time.Now(),
		busy: true, transient: transient, worker: worker,
	}
	if transient {
		job.workerName = s.pooledNameLocked(name)
	}
	if !s.workers.GoErr(job.workerName, func() error { return s.run(job, run) }) {
		return ErrClosed
	}
	s.jobs[name] = job
	return nil
}

// pooledNameLocked returns the name a transient job runs under in the worker
// group. The group keeps a record for every name it has run, and a transient
// job's own name is unique to one request, so its records would grow for as
// long as the daemon runs. The job's kind with the lowest free number is
// reused, which bounds the records by how many transient jobs run at once.
func (s *Supervisor) pooledNameLocked(name string) string {
	kind := name
	if i := strings.LastIndexByte(name, ':'); i > 0 {
		kind = name[:i]
	}
	taken := make(map[string]struct{})
	for _, job := range s.jobs {
		if job.transient {
			taken[job.workerName] = struct{}{}
		}
	}
	for n := 1; ; n++ {
		// "#" is not a job name character, so a pooled name is no job's own.
		pooled := fmt.Sprintf("%s#%d", kind, n)
		if _, used := taken[pooled]; !used {
			return pooled
		}
	}
}

// run is the function the worker group runs for a job. A panic in the job
// passes through it to the group, which recovers and logs it.
func (s *Supervisor) run(job *state, run func(context.Context) error) (err error) {
	defer func() {
		value := recover()
		s.finished(job, err, value)
		if value == nil {
			return
		}
		if job.transient {
			// The group logs a failure under the pooled name. The job's own
			// name says which request failed, so a panic carries it too.
			value = fmt.Sprintf("%s: %v", job.name, value)
		}
		// The stack the group records still starts where the job panicked.
		panic(value)
	}()
	ctx := context.WithValue(s.ctx, reportErrorKey{}, func(err error, summary string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		job.reported, job.summary = "", ""
		if err != nil {
			job.reported = boundedError(err)
			job.summary = summary
		}
	})
	ctx = context.WithValue(ctx, reportBusyKey{}, func(busy, completed bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		job.busy = busy
		if job.working && !busy && completed {
			s.lastWork = time.Now()
		}
		job.working = busy
	})
	if job.worker {
		ctx = context.WithValue(ctx, idleKey{}, func(found bool) (<-chan struct{}, func()) {
			return s.park(job, found)
		})
		ctx = context.WithValue(ctx, reportFoundKey{}, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.roundFound = true
		})
		ctx = context.WithValue(ctx, reportRetryKey{}, func(pending bool) {
			s.mu.Lock()
			defer s.mu.Unlock()
			job.retryPending = pending
		})
	}
	err = run(ctx)
	switch {
	case err == nil && s.ctx.Err() != nil:
		// A job that returns once the shared context has ended was cancelled,
		// whether or not the join has begun.
		return context.Canceled
	case err != nil && job.transient:
		// Named for the same reason as a panic above.
		return fmt.Errorf("%s: %w", job.name, err)
	}
	return err
}

// finished records how the job ended: err is what its function returned, and
// panicked is what it panicked with, or nil.
func (s *Supervisor) finished(job *state, err error, panicked any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job.done, job.busy, job.wake = true, false, nil
	job.finishedAt = time.Now()
	switch {
	case panicked != nil:
		job.status, job.failure = StatusFailed, boundedError(fmt.Errorf("panic: %v", panicked))
	case err == nil:
		job.status = StatusCompleted
	case errors.Is(err, context.Canceled):
		job.status = StatusCancelled
	default:
		job.status, job.failure = StatusFailed, boundedError(err)
	}
	if job.transient {
		delete(s.jobs, job.name)
	}
	s.notifyLocked()
}

// WorkIdleFor reports how long no job has reported active work.
func (s *Supervisor) WorkIdleFor() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, job := range s.jobs {
		if !job.done && job.working {
			return 0
		}
	}
	return time.Since(s.lastWork)
}

// park records that a worker waits in Idle. The returned function records the
// start of its next poll.
func (s *Supervisor) park(job *state, found bool) (<-chan struct{}, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if found {
		s.roundFound = true
	}
	wake := make(chan struct{})
	job.wake = wake
	s.notifyLocked()
	return wake, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if job.wake == wake {
			job.wake = nil
		}
		job.pollRound = s.round
	}
}

func (s *Supervisor) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Wake asks every parked worker started with StartWorker to poll now, without
// waiting for the result. A test uses it when the work it starts blocks on
// something the test still has to release, so Settle could not return yet.
func (s *Supervisor) Wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, job := range s.jobs {
		if job.worker && job.wake != nil {
			close(job.wake)
			job.wake = nil
		}
	}
}

// PendingRetries names the running workers that last reported work waiting
// for a retry time. Settle returns without that work, so a caller can check it.
func (s *Supervisor) PendingRetries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for _, job := range s.jobs {
		if job.worker && !job.done && job.retryPending {
			names = append(names, job.name)
		}
	}
	sort.Strings(names)
	return names
}

// Settle wakes every polling worker started with StartWorker and returns once a
// complete round finishes in which each of them polled after the round began
// and found no work. A worker that finds work starts another round, so work
// that one worker hands to another is finished too. Work that waits for a
// retry time is not finished; see PendingRetries. Settle does not wait for
// jobs started with Start or StartTransient.
func (s *Supervisor) Settle(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		s.round++
		s.roundFound = false
		for {
			settled := true
			for _, job := range s.jobs {
				if !job.worker || job.done {
					continue
				}
				switch {
				case job.wake == nil:
					// The worker is polling.
					settled = false
				case job.pollRound < s.round:
					// Its latest poll began before this round, so it may have
					// missed work queued since. Wake it to poll again.
					close(job.wake)
					job.wake = nil
					settled = false
				}
			}
			if settled {
				break
			}
			changed := s.changed
			s.mu.Unlock()
			select {
			case <-changed:
			case <-ctx.Done():
				s.mu.Lock()
				var polling []string
				for _, job := range s.jobs {
					if job.worker && !job.done && job.wake == nil {
						polling = append(polling, job.name)
					}
				}
				sort.Strings(polling)
				return fmt.Errorf("settling background workers (still polling: %s): %w",
					strings.Join(polling, ", "), ctx.Err())
			}
			s.mu.Lock()
		}
		if !s.roundFound {
			return nil
		}
	}
}

// Stop requests cancellation without waiting. No job starts after it.
func (s *Supervisor) Stop() { s.cancel() }

// Shutdown stops the supervisor and waits for every registered job. When ctx
// ends first, the error names the jobs still running: the caller must not
// release what they may be using. A transient job is named by its kind and a
// number.
func (s *Supervisor) Shutdown(ctx context.Context) error {
	if ctx == nil {
		return errors.New("jobs: nil shutdown context")
	}
	s.Stop()
	if err := s.workers.Wait(ctx); err != nil {
		return fmt.Errorf("waiting for background jobs: %w", err)
	}
	return nil
}

// Snapshot returns every registered job sorted by stable name.
func (s *Supervisor) Snapshot() []Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Snapshot, 0, len(s.jobs))
	for _, job := range s.jobs {
		snapshot := Snapshot{
			Name: job.name, Status: job.status, Busy: job.busy,
			StartedAt: job.startedAt.UTC(), Error: job.reported, ErrorSummary: job.summary,
		}
		if job.done {
			finished := job.finishedAt.UTC()
			snapshot.FinishedAt = &finished
		}
		if job.status == StatusFailed {
			snapshot.Error, snapshot.ErrorSummary = job.failure, ""
		}
		out = append(out, snapshot)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func validate(name string, run func(context.Context) error) error {
	if run == nil {
		return fmt.Errorf("job %q has no runner: %w", name, ErrInvalid)
	}
	if name == "" || len(name) > 128 {
		return fmt.Errorf("job name must contain 1-128 characters: %w", ErrInvalid)
	}
	for _, char := range name {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') ||
			strings.ContainsRune("-_.:/", char) {
			continue
		}
		return fmt.Errorf("job name %q contains unsupported characters: %w", name, ErrInvalid)
	}
	return nil
}

func boundedError(err error) string {
	const maxBytes = 4096
	message := strings.ToValidUTF8(err.Error(), "\uFFFD")
	if len(message) <= maxBytes {
		return message
	}
	prefix := message[:maxBytes-3]
	for !utf8.ValidString(prefix) {
		prefix = prefix[:len(prefix)-1]
	}
	return prefix + "..."
}
