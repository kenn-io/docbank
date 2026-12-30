package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"slices"
	"sort"
)

// Checkout has a fixed selector, not a search expression. Keep each selector's
// query separate so a small ID or album selection can seek its membership.
func (s *Photos) checkoutSelectionIDsTx(ctx context.Context, tx *sql.Tx, selection PhotoCheckoutSelection) ([]string, error) {
	var selectors []CompiledQueryFragment
	if selection.All {
		selectors = append(selectors, CompiledQueryFragment{SQL: "TRUE"})
	} else {
		if len(selection.AssetIDs) > 0 {
			args := make([]any, len(selection.AssetIDs))
			for i, id := range selection.AssetIDs {
				args[i] = id
			}
			selectors = append(selectors, CompiledQueryFragment{SQL: `a.asset_id IN (` + corestore.NumberedPlaceholders(len(selection.AssetIDs), 0) + `)`, Args: args})
		}
		if len(selection.AlbumIDs) > 0 {
			args := make([]any, len(selection.AlbumIDs))
			for i, id := range selection.AlbumIDs {
				args[i] = id
			}
			selectors = append(selectors, CompiledQueryFragment{SQL: `a.asset_id IN (SELECT asset_id FROM photo_set_members WHERE set_id IN (` + corestore.NumberedPlaceholders(len(selection.AlbumIDs), 0) + `))`, Args: args})
		}
		if years := selection.Years; years != nil {
			filter := CompiledQueryFragment{SQL: PhotoCaptureDatePredicate("v", ">=", "$1"), Args: []any{fmt.Sprintf("%04d-01-01", years.From)}}
			if years.To < 9999 {
				filter.SQL += ` AND ` + PhotoCaptureDatePredicate("v", "<", "$2")
				filter.Args = append(filter.Args, fmt.Sprintf("%04d-01-01", years.To+1))
			}
			selectors = append(selectors, filter)
		}
	}
	var ids []string
	for _, selector := range selectors {
		rows, err := tx.QueryContext(ctx, `SELECT a.asset_id FROM photo_assets a
 JOIN photo_files f ON f.file_id=a.display_file_id JOIN nodes n ON n.id=f.node_id
 JOIN content_versions v ON v.version_id=n.current_version_id
 WHERE `+selector.SQL+` AND `+PhotoBrowseLiveDisplay+` AND `+PhotoVisibilityPredicate(false), selector.Args...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	sort.Strings(ids)
	return slices.Compact(ids), nil
}
