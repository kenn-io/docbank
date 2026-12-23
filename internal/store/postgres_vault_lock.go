package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"go.kenn.io/docbank/internal/store/pgschema"
)

const (
	vaultLockCheckInterval = 30 * time.Second
	vaultLockCheckTimeout  = 10 * time.Second
	vaultLockCloseTimeout  = 5 * time.Second
)

// ErrVaultLockLost reports that the connection holding a vault's lock ended, so
// another process may own the vault now.
var ErrVaultLockLost = errors.New("connection holding the PostgreSQL vault lock was lost")

// PostgresVaultLock gives one process exclusive ownership of a vault through a
// session lock on its own connection. PostgreSQL drops the lock when that
// connection ends, including when the process or its host dies.
type PostgresVaultLock struct {
	conn *pgx.Conn
	held context.Context //nolint:containedctx // Its cancellation is the lock's state.
	drop context.CancelCauseFunc
	stop context.CancelFunc
	done chan struct{}
}

// LockPostgresVault waits until ctx ends for the lock on the vault in cfg's
// schema. The connection must reach PostgreSQL directly or through a pooler in
// session mode.
func LockPostgresVault(ctx context.Context, connection *pgx.ConnConfig, cfg pgschema.Config) (*PostgresVaultLock, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, connection.Copy())
	if err != nil {
		return nil, fmt.Errorf("connecting for the vault lock: %w", err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_catalog.pg_advisory_lock(pg_catalog.hashtextextended($1, 0))`, "docbank:vault:"+cfg.Schema); err != nil {
		return nil, errors.Join(fmt.Errorf("locking the vault: %w", err), closeLockConnection(conn))
	}
	held, drop := context.WithCancelCause(context.Background())
	watch, stop := context.WithCancel(context.Background())
	lock := &PostgresVaultLock{conn: conn, held: held, drop: drop, stop: stop, done: make(chan struct{})}
	go lock.watch(watch)
	return lock, nil
}

// Held is canceled when the lock is lost or released.
func (l *PostgresVaultLock) Held() context.Context { return l.held }

// Lost reports that the lock ended without Release. A nil lock, for a vault
// owned through its local directory, is never lost.
func (l *PostgresVaultLock) Lost() bool {
	return l != nil && errors.Is(context.Cause(l.held), ErrVaultLockLost)
}

// WhileHeld returns ctx, canceled early if the lock is lost. Call release when
// the operation ends. It returns the operation's error, joined with
// ErrVaultLockLost if losing the lock could have caused it. A nil lock returns
// ctx unchanged.
func (l *PostgresVaultLock) WhileHeld(ctx context.Context) (_ context.Context, release func(error) error) {
	if l == nil {
		return ctx, func(err error) error { return err }
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.held, cancel)
	return ctx, func(err error) error {
		stop()
		cancel()
		if err != nil && l.Lost() && !errors.Is(err, ErrVaultLockLost) {
			return errors.Join(ErrVaultLockLost, err)
		}
		return err
	}
}

// watch reads from the otherwise idle connection, which reports a closed
// connection at once. The periodic query finds a peer that vanished silently.
func (l *PostgresVaultLock) watch(ctx context.Context) {
	defer close(l.done)
	for {
		wait, cancel := context.WithTimeout(ctx, vaultLockCheckInterval)
		_, err := l.conn.WaitForNotification(wait)
		idle := wait.Err() != nil
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil && idle {
			check, cancel := context.WithTimeout(ctx, vaultLockCheckTimeout)
			err = l.conn.Ping(check)
			cancel()
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			l.drop(errors.Join(ErrVaultLockLost, err))
			return
		}
	}
}

// Release gives up the vault. Call it after the last use of the vault.
func (l *PostgresVaultLock) Release() error {
	l.stop()
	<-l.done
	select {
	case <-l.held.Done():
		// The connection already ended, and the lock with it.
		_ = closeLockConnection(l.conn)
		return nil
	default:
	}
	l.drop(context.Canceled)
	return closeLockConnection(l.conn)
}

func closeLockConnection(conn *pgx.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), vaultLockCloseTimeout)
	defer cancel()
	if err := conn.Close(ctx); err != nil {
		return fmt.Errorf("closing the vault lock connection: %w", err)
	}
	return nil
}
