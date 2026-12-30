package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"

	"go.kenn.io/docbank/internal/corestore"
	docsqlite "go.kenn.io/docbank/sqlite"
)

// BeginWalk pins a snapshot and seeds an incremental ordered frontier rooted at
// rootPath. Setup work depends on root-path depth, never subtree cardinality.
func (s *Store) BeginWalk(
	ctx context.Context, rootPath string, pageSize int, includeTrashed bool,
) (_ *corestore.Walker, retErr error) {
	if pageSize < 1 || pageSize > corestore.MaxWalkPageSize {
		return nil, errors.New("walk page size must be between 1 and 5000")
	}
	rootDepth := len(corestore.SplitPath(rootPath))
	if rootDepth > corestore.MaxWalkDepth {
		return nil, fmt.Errorf("walk depth exceeds %d", corestore.MaxWalkDepth)
	}
	if len(rootPath) > corestore.MaxWalkPathBytes {
		return nil, fmt.Errorf("walk path exceeds %d bytes", corestore.MaxWalkPathBytes)
	}
	var db *sql.DB
	var err error
	postgres := s.PostgresSchema != ""
	if postgres {
		config := s.PostgresConfig.Copy()
		config.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
			// Cancel and drain the command so page rollback can keep its snapshot.
			// Bound an unresponsive server's cancellation cleanup to five seconds.
			return &pgconn.CancelRequestContextWatcherHandler{Conn: conn, DeadlineDelay: 5 * time.Second}
		}
		db = OpenPostgresDB(*config)
	} else {
		db, err = s.Driver.Open(s.DBPath, docsqlite.OpenOptions{
			Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred,
		})
	}
	if err != nil {
		return nil, fmt.Errorf("beginning tree walk: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, db.Close())
		}
	}()

	isolation := sql.LevelDefault
	if postgres {
		// Temporary state stays on this walk's connection and outlives each page.
		// Create it before the read-only transaction, which permits TEMP writes.
		if _, err := db.ExecContext(ctx, `CREATE TEMP TABLE walk_frontier (
			path TEXT COLLATE "C" NOT NULL,
			node_id BIGINT NOT NULL,
			depth INTEGER NOT NULL,
			PRIMARY KEY(node_id)
		);
		CREATE INDEX walk_frontier_path_prefix ON walk_frontier (left(path,256))`); err != nil {
			return nil, fmt.Errorf("beginning tree walk: creating frontier: %w", err)
		}
		isolation = sql.LevelRepeatableRead
	}
	transactionContext := context.WithoutCancel(ctx)
	tx, err := db.BeginTx(transactionContext, &sql.TxOptions{ReadOnly: true, Isolation: isolation})
	if err != nil {
		return nil, fmt.Errorf("beginning tree walk: %w", err)
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, tx.Rollback())
		}
	}()

	root, err := s.NodeByPathIn(ctx, tx, rootPath)
	if err != nil {
		return nil, fmt.Errorf("beginning tree walk at %q: %w", rootPath, err)
	}
	canonicalRoot, err := corestore.PathOf(ctx, tx, root.ID)
	if err != nil {
		return nil, fmt.Errorf("beginning tree walk at %q: %w", rootPath, err)
	}
	rootDepth = len(corestore.SplitPath(canonicalRoot))
	if rootDepth > corestore.MaxWalkDepth {
		return nil, fmt.Errorf("beginning tree walk at %q: walk depth exceeds %d",
			rootPath, corestore.MaxWalkDepth)
	}
	if len(canonicalRoot) > corestore.MaxWalkPathBytes {
		return nil, fmt.Errorf("beginning tree walk at %q: walk path exceeds %d bytes",
			rootPath, corestore.MaxWalkPathBytes)
	}
	if !postgres {
		if _, err := tx.ExecContext(ctx, `
		CREATE TEMP TABLE walk_frontier (
			path TEXT COLLATE BINARY NOT NULL,
			node_id INTEGER NOT NULL,
			depth INTEGER NOT NULL,
			PRIMARY KEY (path, node_id)
		) WITHOUT ROWID`); err != nil {
			return nil, fmt.Errorf("beginning tree walk at %q: creating frontier: %w", rootPath, err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO walk_frontier(path, node_id, depth) VALUES ($1, $2, $3)`,
		canonicalRoot, root.ID, rootDepth); err != nil {
		return nil, fmt.Errorf("beginning tree walk at %q: seeding frontier: %w", rootPath, err)
	}
	return &corestore.Walker{
		Db: db, Tx: tx, PageSize: pageSize, IncludeTrashed: includeTrashed, Postgres: postgres,
		RootID:    root.ID,
		WalkStats: corestore.WalkStats{SetupNodeReads: int64(2 * (rootDepth + 1))},
		PageContextErr: func(ctx context.Context, _ int64) error {
			return ctx.Err()
		},
	}, nil
}
