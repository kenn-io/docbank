package querystore

import (
	"context"
	"database/sql"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"slices"
	"strings"
)

type CatalogEntry struct {
	ID   int64
	Path string
}

// Stop after the first directory beyond the budget. Flat vaults need no walk.
func catalogTreeDirectories(ctx context.Context, tx *sql.Tx, root int64, hasDirs bool, postgres bool) ([]CatalogEntry, bool, error) {
	dirs := []CatalogEntry{{ID: root, Path: "/"}}
	if !hasDirs {
		return dirs, true, nil
	}
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE dirs(id,path) AS (
 SELECT id,'/' || name FROM nodes WHERE parent_id=$1 AND trashed_at IS NULL AND kind='dir'
 UNION ALL
 SELECT n.id, dirs.path || '/' || n.name FROM dirs JOIN nodes n ON n.parent_id=dirs.id
 WHERE n.trashed_at IS NULL AND n.kind='dir'
 ) SELECT dirs.id,dirs.path,`+documentCatalogOversizedNamesSQL(postgres, "dirs.id")+` FROM dirs LIMIT $2`, root, MaxDocumentCatalogDirectories+1)
	if err != nil {
		return nil, false, fmt.Errorf("querying document catalog directories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var dir CatalogEntry
		var longName bool
		if err := rows.Scan(&dir.ID, &dir.Path, &longName); err != nil {
			return nil, false, fmt.Errorf("reading document catalog directories: %w", err)
		}
		// Reserve a slash and the largest valid filename in every folder.
		if len(dirs) > MaxDocumentCatalogDirectories || longName || len(dir.Path)+1+4*MaxDocumentCatalogNameCharacters > corestore.MaxWalkPathBytes {
			return nil, false, nil
		}
		dirs = append(dirs, dir)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("reading document catalog directories: %w", err)
	}
	return dirs, true, nil
}

// CatalogTreeCandidatesSQL: Each UNION branch seeks into the live children index and stops at the page limit.
func CatalogTreeCandidatesSQL(dirs []CatalogEntry, limit int, boundary *DocumentCatalogPosition, previous, postgres bool) (string, []any) {
	op, order := ">", "ASC"
	if previous {
		op, order = "<", "DESC"
	}
	var branches []string
	var args []any
	bind := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	for _, dir := range dirs {
		prefix := strings.TrimSuffix(dir.Path, "/") + "/"
		// Only ancestors of the cursor need a seek.
		var suffix string
		var ancestor bool
		if boundary != nil {
			suffix, ancestor = strings.CutPrefix(boundary.Path, prefix)
			if !ancestor && (prefix < boundary.Path) != previous {
				continue
			}
		}
		prefixArg := bind(prefix)
		parent := bind(dir.ID)
		var seek string
		if ancestor {
			seek = " AND (name,id) " + op + " (" + bind(suffix) + "," + bind(boundary.NodeID) + ")"
		}
		branch := fmt.Sprintf(`SELECT id,%s || name AS path FROM (SELECT id,name FROM nodes WHERE parent_id=%s AND trashed_at IS NULL AND kind='file'%s ORDER BY kind %s,name %s LIMIT %d) files`, prefixArg, parent, seek, order, order, limit)
		branches = append(branches, branch)
	}
	if len(branches) == 0 {
		return "", nil
	}
	// Limit the combined result before copying full paths into Go.
	path := "path"
	if postgres {
		path += ` COLLATE "C"`
	}
	return fmt.Sprintf("SELECT id,path FROM (%s) candidates ORDER BY %s %s LIMIT %d", strings.Join(branches, " UNION ALL "), path, order, limit), args
}

func catalogTreeCandidates(ctx context.Context, tx *sql.Tx, dirs []CatalogEntry, limit int, boundary *DocumentCatalogPosition, previous, postgres bool) ([]CatalogEntry, error) {
	query, args := CatalogTreeCandidatesSQL(dirs, limit, boundary, previous, postgres)
	if query == "" {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying document catalog children: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var candidates []CatalogEntry
	for rows.Next() {
		var candidate CatalogEntry
		if err := rows.Scan(&candidate.ID, &candidate.Path); err != nil {
			return nil, fmt.Errorf("reading document catalog children: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading document catalog children: %w", err)
	}
	if previous {
		slices.Reverse(candidates)
	}
	return candidates, nil
}

func (s *Query) QueryBoundedTreePage(ctx context.Context, tx *sql.Tx, query DocumentCatalogQuery, root int64, hasDirs bool, boundary *DocumentCatalogPosition, traversal DocumentCatalogTraversal) (DocumentCatalogPage, bool, error) {
	postgres := s.PostgresSchema != ""
	dirs, safe, err := catalogTreeDirectories(ctx, tx, root, hasDirs, postgres)
	if err != nil || !safe {
		return DocumentCatalogPage{}, false, err
	}
	previous := traversal == DocumentCatalogTraversalPrevious
	candidates, err := catalogTreeCandidates(ctx, tx, dirs, query.PageSize+1, boundary, previous, postgres)
	if err != nil {
		return DocumentCatalogPage{}, false, err
	}
	if len(candidates) == 0 {
		return DocumentCatalogPage{Items: []processingstore.DocumentSummary{}}, true, nil
	}
	// Probe across the actual page edge: the cursor file may have moved
	// or disappeared. Project the witness too so versionless files fall back.
	opposite := false
	if boundary != nil {
		edge := candidates[0]
		if previous {
			edge = candidates[len(candidates)-1]
		}
		position := DocumentCatalogPosition{Path: edge.Path, NodeID: edge.ID}
		witness, err := catalogTreeCandidates(ctx, tx, dirs, 1, &position, !previous, postgres)
		if err != nil {
			return DocumentCatalogPage{}, false, err
		}
		opposite = len(witness) > 0
		candidates = append(candidates, witness...)
	}
	var values []string
	var args []any
	for _, c := range candidates {
		path := fmt.Sprintf("CAST($%d AS TEXT)", len(args)+2)
		if postgres {
			path += ` COLLATE "C"`
		}
		values = append(values, fmt.Sprintf("(CAST($%d AS BIGINT),%s)", len(args)+1, path))
		args = append(args, c.ID, c.Path)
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
