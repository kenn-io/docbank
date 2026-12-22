package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

type catalogEntry struct {
	id   int64
	path string
}

// catalogDirectoryChildren checks all live file names through the partial
// index and returns a bounded batch of child directories in the same snapshot.
func catalogDirectoryChildren(ctx context.Context, tx *sql.Tx, parent int64, limit int, postgres bool) ([]catalogEntry, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(d.id,0),COALESCE(d.name,''),
 `+documentCatalogOversizedNamesSQL(postgres)+`
 FROM (SELECT 1) seed LEFT JOIN (SELECT id,name FROM nodes WHERE parent_id=$1 AND trashed_at IS NULL AND kind='dir' ORDER BY name LIMIT $2) d ON TRUE`, parent, limit)
	if err != nil {
		return nil, false, fmt.Errorf("checking document catalog directories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var dirs []catalogEntry
	var longName bool
	for rows.Next() {
		var dir catalogEntry
		var name string
		if err := rows.Scan(&dir.id, &name, &longName); err != nil {
			return nil, false, fmt.Errorf("reading document catalog directories: %w", err)
		}
		if dir.id != 0 {
			dir.path = name
			dirs = append(dirs, dir)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("reading document catalog directories: %w", err)
	}
	return dirs, longName, nil
}

// catalogTreeDirectories visits every live directory up to the fixed budget.
// An unfinished walk falls back before returning a page or cursor.
func catalogTreeDirectories(ctx context.Context, tx *sql.Tx, root int64, rootChildren []catalogEntry, postgres bool) ([]catalogEntry, bool, error) {
	dirs := []catalogEntry{{id: root, path: "/"}}
	for i := 0; i < len(dirs); i++ {
		parent := dirs[i]
		remaining := maxDocumentCatalogDirectories - (len(dirs) - 1)
		children := rootChildren
		if i > 0 {
			var longName bool
			var err error
			children, longName, err = catalogDirectoryChildren(ctx, tx, parent.id, remaining+1, postgres)
			if err != nil || longName {
				return nil, false, err
			}
		}
		if len(children) > remaining {
			return nil, false, nil
		}
		for _, child := range children {
			if i > 0 {
				child.path = strings.TrimSuffix(parent.path, "/") + "/" + child.path
			}
			// Reserve the largest valid filename and its slash, even in an
			// unselected folder, so no path bound can be crossed later.
			if len(child.path)+1+4*MaxDocumentCatalogNameCharacters > MaxWalkPathBytes {
				return nil, false, nil
			}
			dirs = append(dirs, child)
		}
	}
	return dirs, true, nil
}

const catalogFiles = `SELECT id,name FROM nodes WHERE parent_id=$1 AND trashed_at IS NULL AND kind='file'`
const catalogDirectoryFilesSQL = catalogFiles + ` ORDER BY kind,name LIMIT $2`

func catalogDirectoryFiles(ctx context.Context, tx *sql.Tx, dir catalogEntry, limit int, boundary *DocumentCatalogPosition, previous bool) ([]catalogEntry, error) {
	prefix := strings.TrimSuffix(dir.path, "/") + "/"
	query := catalogDirectoryFilesSQL
	args := []any{dir.id, limit}
	if previous {
		query = catalogFiles + " ORDER BY kind DESC,name DESC LIMIT $2"
	}
	if boundary != nil {
		// Only ancestors of the cursor need a seek. In every other folder
		// the prefix alone puts all its files on one side of the boundary.
		if suffix, ok := strings.CutPrefix(boundary.Path, prefix); ok {
			op, order := ">", "ASC"
			if previous {
				op, order = "<", "DESC"
			}
			query = catalogFiles + " AND (name,id) " + op + " ($2,$3) ORDER BY kind " + order + ",name " + order + " LIMIT $4"
			args = []any{dir.id, suffix, boundary.NodeID, limit}
		} else if (prefix < boundary.Path) != previous {
			return nil, nil
		}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying document catalog children: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var candidates []catalogEntry
	for rows.Next() {
		var candidate catalogEntry
		var name string
		if err := rows.Scan(&candidate.id, &name); err != nil {
			return nil, fmt.Errorf("reading document catalog children: %w", err)
		}
		candidate.path = prefix + name
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading document catalog children: %w", err)
	}
	return candidates, nil
}

// catalogTreeCandidates reads one bounded file batch per directory.
func catalogTreeCandidates(ctx context.Context, tx *sql.Tx, dirs []catalogEntry, limit int, boundary *DocumentCatalogPosition, previous bool) ([]catalogEntry, error) {
	var candidates []catalogEntry
	for _, dir := range dirs {
		batch, err := catalogDirectoryFiles(ctx, tx, dir, limit, boundary, previous)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, batch...)
	}
	slices.SortFunc(candidates, func(a, b catalogEntry) int { return strings.Compare(a.path, b.path) })
	if previous {
		return candidates[max(0, len(candidates)-limit):], nil
	}
	return candidates[:min(len(candidates), limit)], nil
}

func (s *Store) queryBoundedTreePage(ctx context.Context, tx *sql.Tx, query DocumentCatalogQuery, root int64, rootChildren []catalogEntry, boundary *DocumentCatalogPosition, traversal DocumentCatalogTraversal) (DocumentCatalogPage, bool, error) {
	postgres := s.postgresSchema != ""
	dirs, safe, err := catalogTreeDirectories(ctx, tx, root, rootChildren, postgres)
	if err != nil || !safe {
		return DocumentCatalogPage{}, false, err
	}
	previous := traversal == DocumentCatalogTraversalPrevious
	candidates, err := catalogTreeCandidates(ctx, tx, dirs, query.PageSize+1, boundary, previous)
	if err != nil {
		return DocumentCatalogPage{}, false, err
	}
	if len(candidates) == 0 {
		return DocumentCatalogPage{Items: []DocumentSummary{}}, true, nil
	}
	// Probe across the actual page edge: the cursor file may have moved
	// or disappeared. Project the witness too so versionless files fall back.
	opposite := false
	if boundary != nil {
		edge := candidates[0]
		if previous {
			edge = candidates[len(candidates)-1]
		}
		position := DocumentCatalogPosition{Path: edge.path, NodeID: edge.id}
		for _, dir := range dirs {
			witness, err := catalogDirectoryFiles(ctx, tx, dir, 1, &position, !previous)
			if err != nil {
				return DocumentCatalogPage{}, false, err
			}
			if len(witness) > 0 {
				candidates = append(candidates, witness[0])
				opposite = true
				break
			}
		}
	}
	var values []string
	var args []any
	for _, c := range candidates {
		path := fmt.Sprintf("CAST($%d AS TEXT)", len(args)+2)
		if postgres {
			path += ` COLLATE "C"`
		}
		values = append(values, fmt.Sprintf("(CAST($%d AS BIGINT),%s)", len(args)+1, path))
		args = append(args, c.id, c.path)
	}
	rows, err := tx.QueryContext(ctx, `WITH selected(id,path) AS (VALUES `+strings.Join(values, ",")+`), page AS (
 SELECT n.id AS node_id,cv.version_id AS content_version_id,selected.path,n.name,
 COALESCE(cv.mime_type,'') AS media_type,cv.size,n.modified_at FROM selected JOIN nodes n ON n.id=selected.id
 LEFT JOIN content_versions cv ON cv.node_id=n.id AND cv.version_id=n.current_version_id
 )`+documentCatalogTreeProjection(postgres), args...)
	if err != nil {
		return DocumentCatalogPage{}, false, fmt.Errorf("querying document catalog page: %w", err)
	}
	page, err := scanDocumentCatalogPage(rows, query, DocumentCatalogTraversalNext)
	if err != nil {
		return DocumentCatalogPage{}, false, err
	}
	for _, item := range page.Items {
		if item.ContentVersionID == "" {
			return DocumentCatalogPage{}, false, nil
		}
	}
	if previous {
		page.HasNext = opposite
		if opposite {
			page.Items = page.Items[:len(page.Items)-1]
		}
		page.HasPrevious = len(page.Items) > query.PageSize
		if page.HasPrevious {
			page.Items = page.Items[1:]
		}
	} else {
		page.HasPrevious = opposite
		if opposite {
			page.Items = page.Items[1:]
		}
		page.HasNext = len(page.Items) > query.PageSize
		if page.HasNext {
			page.Items = page.Items[:query.PageSize]
		}
	}
	return page, true, nil
}
