package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// MaxWalkPageSize bounds every store-level snapshot page.
const MaxWalkPageSize = 5000

// MaxWalkDepth bounds the indexed frontier expansion required by one walk.
const MaxWalkDepth = 256

// MaxWalkPathBytes bounds each path materialized in a walk page. At the
// maximum page size, paths consume at most about 80 MiB before node data.
const MaxWalkPathBytes = 16 << 10

// WalkEntry is one node and its canonical path in a pinned tree snapshot.
type WalkEntry struct {
	Path string
	Node Node
}

// WalkStats exposes deterministic traversal work without exposing the TEMP
// frontier implementation. RowsExamined counts frontier rows returned for the
// last page; each returned row performs at most two indexed sibling range seeks
// and, for a directory, one indexed first-child seek.
type WalkStats struct {
	SetupNodeReads       int64
	Pages                int64
	EntriesReturned      int64
	LastPageRowsExamined int64
	LastPageIndexedSeeks int64
}

// Walker pages through one tree snapshot held by a dedicated read transaction.
type Walker struct {
	Db             *sql.DB
	Tx             *sql.Tx
	PageSize       int
	IncludeTrashed bool
	Postgres       bool
	RootID         int64
	done           bool
	WalkStats      WalkStats
	// pageContextErr is the per-frontier-entry cancellation checkpoint. It is
	// replaceable inside this package for focused rollback fault injection.
	PageContextErr func(context.Context, int64) error

	mu        sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

// Next returns the next bounded page in canonical path then node-ID order.
// The frontier contains only the next candidate from each explored sibling
// iterator. Expanding one returned node performs at most two next-sibling range
// seeks and, for a directory, one first-child seek. Live-only seeks use the
// partial live_sibling_names index; include-trash seeks use nodes_parent_name_id.
func (w *Walker) Next(ctx context.Context) ([]WalkEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done || w.Tx == nil {
		return nil, io.EOF
	}
	if _, err := w.Tx.ExecContext(ctx, `SAVEPOINT walk_page`); err != nil {
		return nil, fmt.Errorf("walking tree snapshot: starting page: %w", err)
	}

	entries := make([]WalkEntry, 0, w.PageSize)
	var rowsExamined, indexedSeeks int64
	exhausted := false
	for len(entries) < w.PageSize {
		if err := w.PageContextErr(ctx, rowsExamined); err != nil {
			return nil, w.rollbackPage(ctx, err)
		}
		entry, depth, err := w.popFrontier(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			exhausted = true
			break
		}
		if err != nil {
			return nil, w.rollbackPage(ctx, err)
		}
		rowsExamined++
		entries = append(entries, entry)

		if entry.Node.ParentID != nil && entry.Node.ID != w.RootID {
			parentPath := "/"
			if slash := strings.LastIndexByte(entry.Path, '/'); slash > 0 {
				parentPath = entry.Path[:slash]
			}
			seeks, err := w.seedNext(ctx, *entry.Node.ParentID, parentPath, depth,
				entry.Node.Name, entry.Node.ID, false)
			indexedSeeks += seeks
			if err != nil {
				return nil, w.rollbackPage(ctx, err)
			}
		}
		if entry.Node.IsDir() {
			seeks, err := w.seedNext(ctx, entry.Node.ID, entry.Path, depth+1, "", 0,
				true)
			indexedSeeks += seeks
			if err != nil {
				return nil, w.rollbackPage(ctx, err)
			}
		}
	}
	if _, err := w.Tx.ExecContext(ctx, `RELEASE walk_page`); err != nil {
		return nil, w.rollbackPage(ctx,
			fmt.Errorf("walking tree snapshot: committing page: %w", err))
	}
	w.done = exhausted
	w.WalkStats.Pages++
	w.WalkStats.EntriesReturned += int64(len(entries))
	w.WalkStats.LastPageRowsExamined = rowsExamined
	w.WalkStats.LastPageIndexedSeeks = indexedSeeks
	if len(entries) == 0 {
		return nil, io.EOF
	}
	return entries, nil
}

func (w *Walker) popFrontier(ctx context.Context) (WalkEntry, int, error) {
	var (
		entry WalkEntry
		depth int
	)
	frontier := "walk_frontier AS f"
	order := " ORDER BY f.path, f.node_id LIMIT 1"
	if w.Postgres {
		// A 256-character prefix fits btree keys even at four bytes per character.
		// Full paths break prefix ties before joining the selected node.
		frontier = `(SELECT path,node_id,depth FROM walk_frontier
			ORDER BY left(path,256),path,node_id LIMIT 1) AS f`
		order = ""
	}
	err := w.Tx.QueryRowContext(ctx, `
		SELECT f.path, f.depth, `+NodeCols+`
		FROM `+frontier+`
		JOIN nodes AS n ON n.id = f.node_id
		LEFT JOIN content_versions AS cv
			ON cv.node_id = n.id AND cv.version_id = n.current_version_id`+order,
	).Scan(&entry.Path, &depth,
		&entry.Node.ID, &entry.Node.ParentID, &entry.Node.Name, &entry.Node.Kind,
		&entry.Node.CurrentVersionID, &entry.Node.BlobHash, &entry.Node.MD5, &entry.Node.Size,
		&entry.Node.MimeType, &entry.Node.Revision, &entry.Node.CreatedAt,
		&entry.Node.ModifiedAt, &entry.Node.TrashedAt,
	)
	if err != nil {
		return WalkEntry{}, 0, err
	}
	if _, err := w.Tx.ExecContext(ctx,
		`DELETE FROM walk_frontier WHERE path = $1 AND node_id = $2`,
		entry.Path, entry.Node.ID); err != nil {
		return WalkEntry{}, 0, fmt.Errorf("walking tree snapshot: advancing frontier: %w", err)
	}
	return entry, depth, nil
}

func (w *Walker) seedNext(
	ctx context.Context, parentID int64, parentPath string, depth int,
	afterName string, afterID int64, first bool,
) (int64, error) {
	var id int64
	var name string
	query, args := WalkSeekQuery(parentID, w.IncludeTrashed, afterName, afterID, first, w.Postgres)
	err := w.Tx.QueryRowContext(ctx, query, args...).Scan(&id, &name)
	seeks := int64(1)
	if errors.Is(err, sql.ErrNoRows) && w.IncludeTrashed && !first {
		query, args = WalkNextNameSeekQuery(parentID, afterName, w.Postgres)
		err = w.Tx.QueryRowContext(ctx, query, args...).Scan(&id, &name)
		seeks++
	}
	if errors.Is(err, sql.ErrNoRows) {
		return seeks, nil
	}
	if err != nil {
		return seeks, fmt.Errorf("walking tree snapshot: seeking frontier: %w", err)
	}
	if depth > MaxWalkDepth {
		return seeks, fmt.Errorf("walking tree snapshot: walk depth exceeds %d", MaxWalkDepth)
	}
	path := parentPath + "/" + name
	if parentPath == "/" {
		path = "/" + name
	}
	if len(path) > MaxWalkPathBytes {
		return seeks, fmt.Errorf("walking tree snapshot: walk path exceeds %d bytes", MaxWalkPathBytes)
	}
	if _, err := w.Tx.ExecContext(ctx,
		`INSERT INTO walk_frontier(path, node_id, depth) VALUES ($1, $2, $3)`,
		path, id, depth); err != nil {
		return seeks, fmt.Errorf("walking tree snapshot: extending frontier: %w", err)
	}
	return seeks, nil
}

func WalkSeekQuery(
	parentID int64, includeTrashed bool, afterName string, afterID int64, first, postgres bool,
) (string, []any) {
	index := " INDEXED BY nodes_parent_name_id"
	if postgres {
		index = ""
	}
	if !includeTrashed {
		if !postgres {
			index = " INDEXED BY live_sibling_names"
		}
		query := `
			SELECT n.id, n.name
			FROM nodes AS n` + index + `
			WHERE n.parent_id = $1 AND n.trashed_at IS NULL`
		args := []any{parentID}
		if !first {
			// Live sibling names are unique, so name alone is the complete
			// continuation key for this partial-index scan.
			query += ` AND n.name > $2`
			args = append(args, afterName)
		}
		query += ` ORDER BY n.name LIMIT 1`
		return query, args
	}

	query := `
		SELECT n.id, n.name
		FROM nodes AS n` + index + `
		WHERE n.parent_id = $1`
	args := []any{parentID}
	if !first {
		query += ` AND n.name = $2 AND n.id > $3`
		args = append(args, afterName, afterID)
		query += ` ORDER BY n.id LIMIT 1`
		return query, args
	}
	query += ` ORDER BY n.name, n.id LIMIT 1`
	return query, args
}

func WalkNextNameSeekQuery(parentID int64, afterName string, postgres bool) (string, []any) {
	index := " INDEXED BY nodes_parent_name_id"
	if postgres {
		index = ""
	}
	return `
		SELECT n.id, n.name
		FROM nodes AS n` + index + `
		WHERE n.parent_id = $1 AND n.name > $2
		ORDER BY n.name, n.id
		LIMIT 1`, []any{parentID, afterName}
}

func (w *Walker) rollbackPage(ctx context.Context, cause error) error {
	cleanupCtx := context.WithoutCancel(ctx)
	_, rollbackErr := w.Tx.ExecContext(cleanupCtx, `ROLLBACK TO walk_page`)
	_, releaseErr := w.Tx.ExecContext(cleanupCtx, `RELEASE walk_page`)
	return errors.Join(ctx.Err(), cause, rollbackErr, releaseErr)
}

// Stats returns a race-safe snapshot of deterministic walker work counters.
func (w *Walker) Stats() WalkStats {
	if w == nil {
		return WalkStats{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.WalkStats
}

// Close releases the snapshot transaction and its dedicated connection.
func (w *Walker) Close() error {
	if w == nil {
		return nil
	}
	w.closeOnce.Do(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		var rollbackErr error
		if w.Tx != nil {
			rollbackErr = w.Tx.Rollback()
		}
		if errors.Is(rollbackErr, sql.ErrTxDone) {
			rollbackErr = nil
		}
		var closeErr error
		if w.Db != nil {
			closeErr = w.Db.Close()
		}
		w.closeErr = errors.Join(rollbackErr, closeErr)
		w.Tx = nil
		w.Db = nil
	})
	return w.closeErr
}
