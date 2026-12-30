package corestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/vaultrecord"
	"strings"
)

// Node is a row of the virtual tree. IDs are canonical; paths are display.
type Node struct {
	ID               int64
	ParentID         *int64
	Name             string
	Kind             string // "dir" | "file"
	CurrentVersionID string
	BlobHash         string
	MD5              string
	Size             int64
	MimeType         string
	Revision         int64
	CreatedAt        string
	ModifiedAt       string
	TrashedAt        *string
}

// IsDir reports whether the node is a directory.
func (n Node) IsDir() bool { return n.Kind == vaultrecord.NodeKindDir }

// NodeView binds one node snapshot to its live canonical path. Path is empty
// when the snapshot marks the node as trashed.
type NodeView struct {
	Node Node
	Path string
}

// DirectoryPageView binds a live directory and one child page to the same
// read snapshot. Callers can render child paths without combining directory
// authority from one point in time with children from another.
type DirectoryPageView struct {
	Directory NodeView
	Children  []Node
	Total     int
}

const NodeFrom = `nodes AS n
	LEFT JOIN content_versions AS cv
		ON cv.node_id = n.id AND cv.version_id = n.current_version_id`

const NodeCols = `n.id, n.parent_id, n.name, n.kind,
	COALESCE(n.current_version_id, ''), COALESCE(cv.blob_hash, ''),
	COALESCE((SELECT md5 FROM blob_checksums WHERE blob_sha256=cv.blob_hash), ''),
	COALESCE(cv.size, 0), COALESCE(cv.mime_type, ''),
	n.revision, n.created_at, n.modified_at, n.trashed_at`

func ScanNode(row interface{ Scan(args ...any) error }, extra ...any) (Node, error) {
	var n Node
	err := row.Scan(append([]any{&n.ID, &n.ParentID, &n.Name, &n.Kind,
		&n.CurrentVersionID, &n.BlobHash, &n.MD5, &n.Size, &n.MimeType,
		&n.Revision, &n.CreatedAt, &n.ModifiedAt, &n.TrashedAt}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, ErrNotFound
	}
	if err != nil {
		return Node{}, fmt.Errorf("scanning node: %w", err)
	}
	return n, nil
}

// NodeByID returns the node with the given id, live or trashed.
func (s *Core) NodeByID(ctx context.Context, id int64) (Node, error) {
	return NodeByIDQuery(ctx, s.DB, id)
}

func NodeByIDQuery(ctx context.Context, queryer RowQuerier, id int64) (Node, error) {
	row := queryer.QueryRowContext(ctx,
		`SELECT `+NodeCols+` FROM `+NodeFrom+` WHERE n.id = $1`, id)
	n, err := ScanNode(row)
	if err != nil {
		return Node{}, fmt.Errorf("node %d: %w", id, err)
	}
	return n, nil
}

// NodeViewByID returns a node and its live path from one read transaction.
func (s *Core) NodeViewByID(ctx context.Context, id int64) (NodeView, error) {
	return s.NodeView(ctx, func(tx *sql.Tx) (Node, error) {
		return NodeByIDTx(ctx, tx, id)
	})
}

// NodeViewByPath resolves a live path and returns its node and canonical path
// from one read transaction.
func (s *Core) NodeViewByPath(ctx context.Context, path string) (NodeView, error) {
	return s.NodeView(ctx, func(tx *sql.Tx) (Node, error) {
		return s.NodeByPathIn(ctx, tx, path)
	})
}

func (s *Core) NodeView(
	ctx context.Context,
	resolve func(*sql.Tx) (Node, error),
) (NodeView, error) {
	// PostgreSQL's default READ COMMITTED would take a new snapshot for
	// the path query. SQLite already holds one snapshot for this transaction.
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return NodeView{}, fmt.Errorf("starting node snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	node, err := resolve(tx)
	if err != nil {
		return NodeView{}, err
	}
	view, err := NodeViewForNode(ctx, tx, node)
	if err != nil {
		return NodeView{}, err
	}
	if err := tx.Commit(); err != nil {
		return NodeView{}, fmt.Errorf("closing node snapshot: %w", err)
	}
	return view, nil
}

func NodeViewForNode(ctx context.Context, q RowQuerier, node Node) (NodeView, error) {
	view := NodeView{Node: node}
	if node.TrashedAt != nil {
		return view, nil
	}
	path, err := PathOf(ctx, q, node.ID)
	if err != nil {
		return NodeView{}, err
	}
	view.Path = path
	return view, nil
}

// SplitPath turns "/a/b/" into ["a","b"]. "" and "/" yield nil (the root).
func SplitPath(path string) []string {
	var segs []string
	for seg := range strings.SplitSeq(path, "/") {
		if seg != "" {
			segs = append(segs, seg)
		}
	}
	return segs
}

// RowQuerier is satisfied by both *sql.DB and *sql.Tx, so path resolution
// can run standalone or inside a mutation's transaction.
type RowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// RowsQuerier lets a multi-row read use either a database or a caller's snapshot.
type RowsQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// NodeByPath walks live nodes from the root along the given /-separated path.
func (s *Core) NodeByPath(ctx context.Context, path string) (Node, error) {
	return s.NodeByPathIn(ctx, s.DB, path)
}

func (s *Core) NodeByPathIn(ctx context.Context, q RowQuerier, path string) (Node, error) {
	segments := SplitPath(path)
	var nameErr error
	for i, segment := range segments {
		segments[i], nameErr = vaultrecord.NormalizeName(segment)
		if nameErr != nil {
			// Resolve the valid prefix first: /missing/.. is not found,
			// while /existing/.. has an invalid name.
			segments = segments[:i]
			break
		}
	}
	var n Node
	var err error
	switch len(segments) {
	case 0:
		n, err = NodeByIDQuery(ctx, q, s.Root)
	case 1:
		n, err = ChildByName(ctx, q, s.Root, segments[0])
	default:
		encoded, encodeErr := json.Marshal(segments)
		if encodeErr != nil {
			return Node{}, fmt.Errorf("encoding path %q: %w", path, encodeErr)
		}
		// Walk the live-name index, then load metadata only for the final node.
		n, err = ScanNode(q.QueryRowContext(ctx, LivePathCTE(s.PostgresSchema != "")+`
			SELECT `+NodeCols+` FROM `+NodeFrom+`
			WHERE n.id = (SELECT id FROM resolved WHERE depth = $2)`, string(encoded), len(segments)))
	}
	if err != nil {
		return Node{}, fmt.Errorf("path %q: %w", path, err)
	}
	if nameErr != nil {
		return Node{}, fmt.Errorf("path %q: %w", path, nameErr)
	}
	return n, nil
}

func LivePathCTE(postgres bool) string {
	return `WITH RECURSIVE segments AS (` + jsonArrayRowsSQL(postgres) + `),
			resolved(id, depth) AS (
				SELECT id, 0 FROM nodes WHERE parent_id IS NULL
				UNION ALL
				SELECT child.id, resolved.depth + 1
				FROM resolved CROSS JOIN segments CROSS JOIN nodes child
				WHERE segments.position = resolved.depth
					AND child.parent_id = resolved.id
					AND child.name = segments.value
					AND child.trashed_at IS NULL
			)`
}

// Children lists the live children of a directory, dirs first, name-sorted.
func (s *Core) Children(ctx context.Context, dirID int64) ([]Node, error) {
	dir, err := s.NodeByID(ctx, dirID)
	if err != nil {
		return nil, err
	}
	if !dir.IsDir() {
		return nil, fmt.Errorf("node %d: %w", dirID, ErrNotDir)
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT `+NodeCols+` FROM `+NodeFrom+`
		 WHERE n.parent_id = $1 AND n.trashed_at IS NULL
		 ORDER BY n.kind, n.name`, dirID)
	if err != nil {
		return nil, fmt.Errorf("listing children of %d: %w", dirID, err)
	}
	defer func() { _ = rows.Close() }()

	var kids []Node
	for rows.Next() {
		n, err := ScanNode(rows)
		if err != nil {
			return nil, err
		}
		kids = append(kids, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing children of %d: %w", dirID, err)
	}
	return kids, nil
}

// ChildrenPage lists one bounded page of a directory's live children, dirs
// first and name-sorted, and returns the complete child count. Target kind,
// total, and page come from one snapshot so callers never observe a mixture
// across concurrent tree mutations.
func (s *Core) ChildrenPage(
	ctx context.Context, dirID int64, limit, offset int,
) ([]Node, int, error) {
	page, err := s.DirectoryChildrenPage(ctx, dirID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	return page.Children, page.Total, nil
}

// DirectoryChildrenPageIDsSQL: Byte order puts the only node kinds, "dir" and "file", dirs first.
const DirectoryChildrenPageIDsSQL = `SELECT id FROM nodes WHERE parent_id = $1 AND trashed_at IS NULL
	ORDER BY kind, name LIMIT $2 OFFSET $3`

const DirectoryChildrenCountSQL = `SELECT COUNT(*) FROM nodes WHERE parent_id = $1 AND trashed_at IS NULL`

// DirectoryChildrenPage returns a live directory's current canonical path and
// one ordered child page from a single read transaction.
func (s *Core) DirectoryChildrenPage(
	ctx context.Context, dirID int64, limit, offset int,
) (DirectoryPageView, error) {
	if limit < 1 || limit > 5000 {
		return DirectoryPageView{}, errors.New("children limit must be between 1 and 5000")
	}
	if offset < 0 {
		return DirectoryPageView{}, errors.New("children offset must not be negative")
	}

	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return DirectoryPageView{}, fmt.Errorf("starting directory snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dir, err := NodeByIDTx(ctx, tx, dirID)
	if err != nil {
		return DirectoryPageView{}, err
	}
	if dir.TrashedAt != nil {
		return DirectoryPageView{}, fmt.Errorf("node %d: %w", dirID, ErrNotFound)
	}
	if !dir.IsDir() {
		return DirectoryPageView{}, fmt.Errorf("node %d: %w", dirID, ErrNotDir)
	}
	view, err := NodeViewForNode(ctx, tx, dir)
	if err != nil {
		return DirectoryPageView{}, err
	}

	var total int
	if err := tx.QueryRowContext(ctx,
		DirectoryChildrenCountSQL,
		dirID,
	).Scan(&total); err != nil {
		return DirectoryPageView{}, fmt.Errorf("counting children of %d: %w", dirID, err)
	}
	// Select the page before joining content metadata so a large directory
	// only loads versions and checksums for the children being returned.
	rows, err := tx.QueryContext(ctx,
		`SELECT `+NodeCols+` FROM `+NodeFrom+`
		 WHERE n.id IN (`+DirectoryChildrenPageIDsSQL+`)
		 ORDER BY n.kind, n.name`, dirID, limit, offset)
	if err != nil {
		return DirectoryPageView{}, fmt.Errorf("listing children of %d: %w", dirID, err)
	}
	defer func() { _ = rows.Close() }()

	children := make([]Node, 0)
	for rows.Next() {
		child, err := ScanNode(rows)
		if err != nil {
			return DirectoryPageView{}, err
		}
		children = append(children, child)
	}
	if err := rows.Err(); err != nil {
		return DirectoryPageView{}, fmt.Errorf("listing children of %d: %w", dirID, err)
	}
	if err := rows.Close(); err != nil {
		return DirectoryPageView{}, fmt.Errorf("closing children of %d: %w", dirID, err)
	}
	if err := tx.Commit(); err != nil {
		return DirectoryPageView{}, fmt.Errorf("closing directory snapshot: %w", err)
	}
	return DirectoryPageView{Directory: view, Children: children, Total: total}, nil
}

// Path returns the display path of a node ("/" for the root).
func (s *Core) Path(ctx context.Context, id int64) (string, error) {
	if _, err := s.NodeByID(ctx, id); err != nil {
		return "", fmt.Errorf("computing path of node %d: %w", id, err)
	}
	return PathOf(ctx, s.DB, id)
}

// PathOf computes a node's display path against q — the live database or a
// transaction, for callers that must see the path a mutation in flight is
// about to change (Trash captures the pre-trash path this way).
func PathOf(ctx context.Context, q RowQuerier, id int64) (string, error) {
	var path string
	err := q.QueryRowContext(ctx, `
		WITH RECURSIVE ancestry(id, parent_id, path) AS (
			SELECT id, parent_id, CASE WHEN parent_id IS NULL THEN '' ELSE '/' || name END
			FROM nodes WHERE id = $1
			UNION ALL
			SELECT n.id, n.parent_id,
				CASE WHEN n.parent_id IS NULL THEN a.path ELSE '/' || n.name || a.path END
			FROM nodes n JOIN ancestry a ON n.id = a.parent_id
		)
		SELECT COALESCE(NULLIF((SELECT path FROM ancestry WHERE parent_id IS NULL), ''), '/')`,
		id).Scan(&path)
	if err != nil {
		return "", fmt.Errorf("computing path of node %d: %w", id, err)
	}
	if path == "/" || path == "" {
		return "/", nil
	}
	return path, nil
}

// PathsOf returns paths in input order, including repeated IDs. Every ID must exist.
func (s *Core) PathsOf(ctx context.Context, q RowsQuerier, ids []int64) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("encoding path nodes: %w", err)
	}
	// Resolve only the selected nodes and their ancestors in one snapshot.
	// Positions preserve ranking even when results share nodes or ancestors.
	rows, err := q.QueryContext(ctx, `
		WITH RECURSIVE selected AS (`+s.JSONArrayRowsSQL()+`),
		ancestry(position, id, parent_id, path) AS (
			SELECT selected.position, n.id, n.parent_id,
				CASE WHEN n.parent_id IS NULL THEN '' ELSE '/' || n.name END
			FROM selected JOIN nodes n ON n.id = CAST(selected.value AS BIGINT)
			UNION ALL
			SELECT a.position, n.id, n.parent_id,
				CASE WHEN n.parent_id IS NULL THEN a.path ELSE '/' || n.name || a.path END
			FROM nodes n JOIN ancestry a ON n.id = a.parent_id
		)
		SELECT position, COALESCE(NULLIF(path, ''), '/')
		FROM ancestry WHERE parent_id IS NULL`, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("querying node paths: %w", err)
	}
	defer func() { _ = rows.Close() }()
	paths := make([]string, len(ids))
	count := 0
	for rows.Next() {
		var position int
		var path string
		if err := rows.Scan(&position, &path); err != nil {
			return nil, fmt.Errorf("scanning node path: %w", err)
		}
		paths[position] = path
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading node paths: %w", err)
	}
	if count != len(ids) {
		return nil, fmt.Errorf("computing node paths: %w", ErrNotFound)
	}
	return paths, nil
}

// JSONArrayRowsSQL expands the JSON array bound at $1 into zero-based positions
// and values. Traversal and result assembly stay shared; only the engine's JSON
// table function differs. One parameter avoids a bind limit on large batches.
func (s *Core) JSONArrayRowsSQL() string {
	return jsonArrayRowsSQL(s.PostgresSchema != "")
}

func jsonArrayRowsSQL(postgres bool) string {
	if postgres {
		return `SELECT ordinality - 1 AS position, value
			FROM json_array_elements_text(CAST($1 AS json)) WITH ORDINALITY AS items(value, ordinality)`
	}
	return `SELECT key AS position, value FROM json_each($1)`
}
