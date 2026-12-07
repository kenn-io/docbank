package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"golang.org/x/sync/semaphore"
)

const operationGateExclusiveWeight int64 = 1 << 30

// OperationGate serializes maintenance against regular mutations and active backup
// captures. Regular mutating handlers hold mu's read side and may run
// concurrently. Maintenance holds both exclusive sides. A backup holds the
// preservation read side for its full capture, but takes mu exclusively only
// for Kit's short metadata freeze, so ordinary writes resume while maintenance
// remains queued behind the snapshot's content requirements.
type OperationGate struct {
	mu           *semaphore.Weighted
	preservation *semaphore.Weighted
	admission    sync.RWMutex
	maintenance  int
	verification chan struct{}

	// afterRouteMutation is a test hook for move and restore responses. It
	// runs after the store commits and before the handler builds its response.
	afterRouteMutation func()
	// afterUploadVerification pauses a retry before it reports the result in tests.
	afterUploadVerification  func()
	beforeUploadVerification func()
	// beforeStreamIngest pauses a bulk ingest stream before its work in tests.
	// It receives the context the work runs under.
	beforeStreamIngest func(context.Context)
}

// NewOperationGate creates one daemon-wide operation coordinator. Every
// mutating entry point, including daemon-owned jobs, must share this instance.
func NewOperationGate() *OperationGate {
	return &OperationGate{
		mu:           semaphore.NewWeighted(operationGateExclusiveWeight),
		preservation: semaphore.NewWeighted(operationGateExclusiveWeight),
		verification: make(chan struct{}, 8),
	}
}

// MutateContext runs a daemon-owned logical mutation on the shared side of
// the maintenance gate, with cancellation while waiting for admission.
func (g *OperationGate) MutateContext(ctx context.Context, fn func() error) error {
	if err := g.mu.Acquire(ctx, 1); err != nil {
		return fmt.Errorf("acquiring mutation gate: %w", err)
	}
	defer g.mu.Release(1)
	return fn()
}

// MaintainContext runs daemon-owned physical maintenance with cancellation
// while waiting for exclusive admission, using the same gate as HTTP maintenance.
func (g *OperationGate) MaintainContext(ctx context.Context, fn func() error) error {
	return g.maintainContext(ctx, fn)
}

// PhysicalMutate serializes a short physical-authority commit with backup
// preservation without blocking unrelated logical document mutations.
func (g *OperationGate) PhysicalMutate(ctx context.Context, fn func() error) error {
	if err := g.preservation.Acquire(ctx, operationGateExclusiveWeight); err != nil {
		return fmt.Errorf("acquiring physical-authority gate: %w", err)
	}
	defer g.preservation.Release(operationGateExclusiveWeight)
	return fn()
}

func (g *OperationGate) mutate(ctx context.Context, fn func() error) error {
	g.admission.RLock()
	if g.maintenance > 0 {
		g.admission.RUnlock()
		return NewError(http.StatusServiceUnavailable, "maintenance_busy",
			"vault maintenance is running or queued; retry this mutation after it finishes")
	}
	// Keep admission pinned until the shared side is held. A short backup
	// freeze can therefore delay this mutation without being mistaken for
	// maintenance, while newly queued maintenance cannot overtake it.
	err := g.mu.Acquire(ctx, 1)
	g.admission.RUnlock()
	if err != nil {
		return fmt.Errorf("acquiring route mutation gate: %w", err)
	}
	defer g.mu.Release(1)
	return fn()
}

func (g *OperationGate) maintainContext(ctx context.Context, fn func() error) error {
	if err := g.preservation.Acquire(ctx, operationGateExclusiveWeight); err != nil {
		return fmt.Errorf("acquiring maintenance preservation gate: %w", err)
	}
	defer g.preservation.Release(operationGateExclusiveWeight)
	// Maintenance waiting behind a backup capture does not hold or request the
	// mutation side, so route mutations keep running until it can start.
	g.admission.Lock()
	g.maintenance++
	g.admission.Unlock()
	defer func() {
		g.admission.Lock()
		g.maintenance--
		g.admission.Unlock()
	}()
	if err := g.mu.Acquire(ctx, operationGateExclusiveWeight); err != nil {
		return fmt.Errorf("acquiring maintenance mutation gate: %w", err)
	}
	defer g.mu.Release(operationGateExclusiveWeight)
	return fn()
}

// TryMaintainContext runs optional daemon maintenance only if the gate admits
// it without waiting. When a mutation, capture, physical commit, freeze, or
// other maintenance holds or awaits the gate, it returns admitted=false
// without calling fn and without rejecting any route mutation. Only admission
// is nonblocking: once admitted, fn holds both exclusive sides until it
// returns, and route mutations get maintenance_busy meanwhile.
func (g *OperationGate) TryMaintainContext(ctx context.Context, fn func() error) (admitted bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// TryAcquire also fails while another caller is queued, so optional
	// maintenance never overtakes a waiting writer, capture, or maintenance.
	if !g.preservation.TryAcquire(operationGateExclusiveWeight) {
		return false, nil
	}
	defer g.preservation.Release(operationGateExclusiveWeight)
	// A route mutation holds admission's read side while it waits for mu, so
	// a blocking Lock here would wait for that mutation's slot.
	if !g.admission.TryLock() {
		return false, nil
	}
	if !g.mu.TryAcquire(operationGateExclusiveWeight) {
		g.admission.Unlock()
		return false, nil
	}
	g.maintenance++
	g.admission.Unlock()
	// Unwind in maintainContext's order: free the mutation side, stop
	// rejecting route mutations, then release preservation.
	defer func() {
		g.admission.Lock()
		g.maintenance--
		g.admission.Unlock()
	}()
	defer g.mu.Release(operationGateExclusiveWeight)
	return true, fn()
}

// CaptureContext pins physical authority while a report resolves its metadata
// snapshot and reads the exact retained text bytes named by that snapshot.
func (g *OperationGate) CaptureContext(ctx context.Context, fn func() error) error {
	if err := g.preservation.Acquire(ctx, 1); err != nil {
		return fmt.Errorf("acquiring backup preservation gate: %w", err)
	}
	defer g.preservation.Release(1)
	return fn()
}

// gateFreezer implements Kit's short freeze protocol. It takes the exclusive
// side only until the metadata source has pinned its deferred SQLite snapshot;
// content streaming then proceeds while ordinary mutations resume into WAL.
type gateFreezer struct {
	gate *OperationGate
	held bool
}

// gate keeps the route-local spelling compact while the daemon shares the
// exported coordinator with background jobs.
type gate = OperationGate

func (f *gateFreezer) Begin(ctx context.Context) error {
	if f.held {
		return errors.New("backup freeze is already held")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := f.gate.mu.Acquire(ctx, operationGateExclusiveWeight); err != nil {
		return fmt.Errorf("acquiring backup freeze gate: %w", err)
	}
	f.held = true
	return nil
}

func (f *gateFreezer) End(context.Context) error {
	if !f.held {
		return errors.New("backup freeze is not held")
	}
	f.held = false
	f.gate.mu.Release(operationGateExclusiveWeight)
	return nil
}
