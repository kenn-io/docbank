package storetest

import (
	"context"
	"database/sql"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
)

func New[T testing.TB](t T) *store.Store {
	t.Helper()
	s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

// WaitForPoolWaiter yields until a caller queues for one of db's connections
// after waits was read from db.Stats, until done delivers, or until ctx ends.
// database/sql reports a queued caller only through its pool statistics. It
// returns the delivered value and whether done delivered before any caller
// queued.
func WaitForPoolWaiter[T any](ctx context.Context, db *sql.DB, waits int64, done <-chan T) (T, bool, error) {
	var zero T
	for db.Stats().WaitCount == waits {
		select {
		case got := <-done:
			return got, true, nil
		case <-ctx.Done():
			return zero, false, ctx.Err()
		default:
		}
		runtime.Gosched()
	}
	return zero, false, nil
}

// PoolWaitBudget bounds a stalled waitForPoolWaiter; a passing run never
// reaches it.
const PoolWaitBudget = 30 * time.Second
