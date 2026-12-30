package corestore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// Directory listing orders.
const (
	ChildSortName     = "name"
	ChildSortType     = "type"
	ChildSortSize     = "size"
	ChildSortModified = "modified_at"
)

// ChildOrder is the order of a directory listing. Directories always come
// before files, and entries that tie order by name, then ID. The zero value
// lists names A to Z.
type ChildOrder struct {
	Sort       string // one of the ChildSort values; empty is ChildSortName
	Descending bool
}

// childrenTx returns one page of a directory's live children. The database
// orders the whole directory before it cuts the page.
func (s *Core) childrenTx(
	ctx context.Context, tx *sql.Tx, dirID int64, order ChildOrder, limit, offset int,
) ([]Node, error) {
	direction := ""
	if order.Descending {
		direction = " DESC"
	}
	var orderBy string
	switch order.Sort {
	case "", ChildSortName:
		orderBy = "n.kind, n.name" + direction
	case ChildSortSize:
		orderBy = "n.kind, cv.size" + direction + ", n.name, n.id"
	case ChildSortModified:
		orderBy = "n.kind, n.modified_at" + direction + ", n.name, n.id"
	case ChildSortType:
		return s.childrenByTypeTx(ctx, tx, dirID, order.Descending, limit, offset)
	default:
		return nil, fmt.Errorf("unknown directory sort %q", order.Sort)
	}
	// Select the page before reading checksums so a large directory only
	// loads them for the children being returned.
	ids := DirectoryChildrenPageIDsSQL
	if order != (ChildOrder{}) {
		ids = directoryChildrenPageSQL(orderBy)
	}
	var children []Node
	err := QueryRows(ctx, tx,
		`SELECT `+NodeCols+` FROM `+NodeFrom+` WHERE n.id IN (`+ids+`) ORDER BY `+orderBy,
		[]any{dirID, limit, offset}, func(rows *sql.Rows) error {
			child, err := ScanNode(rows)
			children = append(children, child)
			return err
		})
	return children, err
}

func directoryChildrenPageSQL(orderBy string) string {
	return `SELECT n.id FROM ` + NodeFrom + `
	 WHERE n.parent_id = $1 AND n.trashed_at IS NULL
	 ORDER BY ` + orderBy + ` LIMIT $2 OFFSET $3`
}

// childrenByTypeTx orders in Go because the displayed type is a label that the
// database does not hold.
func (s *Core) childrenByTypeTx(
	ctx context.Context, tx *sql.Tx, dirID int64, descending bool, limit, offset int,
) ([]Node, error) {
	type entry struct {
		id          int64
		kind, label string
	}
	var entries []entry
	err := QueryRows(ctx, tx,
		`SELECT n.id, n.kind, COALESCE(cv.mime_type, '') FROM `+NodeFrom+`
		 WHERE n.parent_id = $1 AND n.trashed_at IS NULL
		 ORDER BY n.kind, n.name, n.id`,
		[]any{dirID}, func(rows *sql.Rows) error {
			var item entry
			var mediaType string
			if err := rows.Scan(&item.id, &item.kind, &mediaType); err != nil {
				return err
			}
			if item.kind == vaultrecord.NodeKindFile {
				item.label = strings.ToLower(query.FileTypeLabel(mediaType))
			}
			entries = append(entries, item)
			return nil
		})
	if err != nil {
		return nil, err
	}
	// The sort is stable, so names stay A to Z inside a type.
	slices.SortStableFunc(entries, func(a, b entry) int {
		byLabel := cmp.Compare(a.label, b.label)
		if descending {
			byLabel = -byLabel
		}
		return cmp.Or(cmp.Compare(a.kind, b.kind), byLabel)
	})
	entries = entries[min(offset, len(entries)):]
	entries = entries[:min(limit, len(entries))]

	ids := make([]int64, len(entries))
	position := make(map[int64]int, len(entries))
	for i, item := range entries {
		ids[i], position[item.id] = item.id, i
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("encoding directory page: %w", err)
	}
	children := make([]Node, len(ids))
	values := (MetadataJSONDialect{Postgres: s.PostgresSchema != ""}).ArrayValues("$1")
	err = QueryRows(ctx, tx,
		`SELECT `+NodeCols+` FROM `+NodeFrom+`
		 WHERE n.id IN (SELECT CAST(value AS BIGINT) FROM `+values+`)`,
		[]any{string(encoded)}, func(rows *sql.Rows) error {
			child, err := ScanNode(rows)
			if err != nil {
				return err
			}
			children[position[child.ID]] = child
			return nil
		})
	return children, err
}
