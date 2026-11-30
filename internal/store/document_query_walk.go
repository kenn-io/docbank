package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type catalogDirectory struct {
	id    int64
	path  string
	depth int
}

type catalogCandidate struct {
	id   int64
	path string
}

// catalogDirectoryChildren checks all live file names through the partial
// index and returns a bounded batch of child directories in the same snapshot.
func catalogDirectoryChildren(ctx context.Context, tx *sql.Tx, parent int64, limit int, postgres bool) ([]catalogDirectory, bool, error) {
	index := " INDEXED BY nodes_live_oversized_file_names"
	if postgres {
		index = ""
	}
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(d.id,0),COALESCE(d.name,''),
 EXISTS(SELECT 1 FROM nodes`+index+` WHERE parent_id=$1 AND trashed_at IS NULL AND kind='file' AND length(name)>`+
		strconv.Itoa(MaxDocumentCatalogNameCharacters)+`)
 FROM (SELECT 1) seed LEFT JOIN (SELECT id,name FROM nodes WHERE parent_id=$1 AND trashed_at IS NULL AND kind='dir' ORDER BY name LIMIT $2) d ON TRUE`, parent, limit)
	if err != nil {
		return nil, false, fmt.Errorf("checking document catalog directories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var dirs []catalogDirectory
	var longName bool
	for rows.Next() {
		var dir catalogDirectory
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
func catalogTreeDirectories(ctx context.Context, tx *sql.Tx, root int64, postgres bool) ([]catalogDirectory, bool, error) {
	dirs := []catalogDirectory{{id: root, path: "/"}}
	for i := 0; i < len(dirs); i++ {
		parent := dirs[i]
		remaining := maxDocumentCatalogDirectories - (len(dirs) - 1)
		children, longName, err := catalogDirectoryChildren(ctx, tx, parent.id, remaining+1, postgres)
		if err != nil || longName || len(children) > remaining {
			return nil, false, err
		}
		for _, child := range children {
			child.path = strings.TrimSuffix(parent.path, "/") + "/" + child.path
			child.depth = parent.depth + 1
			// Reserve the largest valid filename and its slash, even in an
			// unselected folder, so no path bound can be crossed later.
			if child.depth > MaxWalkDepth || len(child.path)+1+4*MaxDocumentCatalogNameCharacters > MaxWalkPathBytes {
				return nil, false, nil
			}
			dirs = append(dirs, child)
		}
	}
	return dirs, true, nil
}

func catalogDirectoryFiles(ctx context.Context, tx *sql.Tx, dir catalogDirectory, limit int) ([]catalogCandidate, error) {
	ids := strings.Replace(directoryChildrenPageIDsSQL, "AND trashed_at IS NULL", "AND trashed_at IS NULL AND kind='file'", 1)
	rows, err := tx.QueryContext(ctx, `SELECT n.id,n.name FROM nodes n WHERE n.id IN (`+ids+`) ORDER BY n.name`, dir.id, limit, 0)
	if err != nil {
		return nil, fmt.Errorf("querying document catalog children: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var candidates []catalogCandidate
	for rows.Next() {
		var candidate catalogCandidate
		var name string
		if err := rows.Scan(&candidate.id, &name); err != nil {
			return nil, fmt.Errorf("reading document catalog children: %w", err)
		}
		candidate.path = strings.TrimSuffix(dir.path, "/") + "/" + name
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading document catalog children: %w", err)
	}
	return candidates, nil
}

// catalogTreeCandidates reads at most one bounded file batch per directory.
// Once the next directory's path sorts after the page, its files are skipped.
func catalogTreeCandidates(ctx context.Context, tx *sql.Tx, dirs []catalogDirectory, limit int) ([]catalogCandidate, int, error) {
	slices.SortFunc(dirs[1:], func(a, b catalogDirectory) int { return strings.Compare(a.path+"/", b.path+"/") })
	var candidates []catalogCandidate
	reads := 0
	for _, dir := range dirs {
		if dir.path != "/" && len(candidates) == limit && dir.path+"/" > candidates[len(candidates)-1].path {
			break
		}
		batch, err := catalogDirectoryFiles(ctx, tx, dir, limit)
		reads++
		if err != nil {
			return nil, reads, err
		}
		candidates = append(candidates, batch...)
		slices.SortFunc(candidates, func(a, b catalogCandidate) int { return strings.Compare(a.path, b.path) })
		if len(candidates) > limit {
			candidates = candidates[:limit]
		}
	}
	return candidates, reads, nil
}

func (s *Store) queryBoundedTreePage(ctx context.Context, tx *sql.Tx, query DocumentCatalogQuery, root int64) (DocumentCatalogPage, bool, error) {
	postgres := s.postgresSchema != ""
	dirs, safe, err := catalogTreeDirectories(ctx, tx, root, postgres)
	if err != nil || !safe {
		return DocumentCatalogPage{}, false, err
	}
	candidates, _, err := catalogTreeCandidates(ctx, tx, dirs, query.PageSize+1)
	if err != nil {
		return DocumentCatalogPage{}, false, err
	}
	if len(candidates) == 0 {
		return DocumentCatalogPage{Items: []DocumentSummary{}}, true, nil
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
 ) SELECT `+documentCatalogProjection(postgres)+`,FALSE,FALSE,FALSE FROM page d
 LEFT JOIN rendition_heads h ON h.content_version_id=d.content_version_id
 LEFT JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
 ORDER BY d.path,d.node_id,h.profile_fingerprint,h.attachment_id`, args...)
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
	if page.HasNext = len(page.Items) > query.PageSize; page.HasNext {
		page.Items = page.Items[:query.PageSize]
	}
	return page, true, nil
}
