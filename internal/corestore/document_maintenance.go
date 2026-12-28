package corestore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// RefreshNodePhotoWorkTx includes unowned sidecars paired by name, and both
// parents of a moved sidecar. A node's own asset also changes when its revision
// or current version changes. Collect IDs before writing on the connection.
func (s *Core) RefreshNodePhotoWorkTx(ctx context.Context, tx *sql.Tx, node Node, prior *Node) error {
	if s.PostgresSchema == "" {
		return nil
	}
	candidates := []Node{node}
	if prior != nil {
		candidates = append(candidates, *prior)
	}
	assets := map[string]bool{}
	for _, candidate := range candidates {
		sibling := ""
		if stem, ok := strings.CutSuffix(candidate.Name, ".xmp"); ok {
			sibling = stem
		}
		if err := QueryRows(ctx, tx, `SELECT DISTINCT f.asset_id FROM photo_files f JOIN nodes n ON n.id=f.node_id
   WHERE f.asset_id IS NOT NULL AND (n.id=$1 OR ($2<>'' AND n.parent_id=$3 AND n.name=$2))`,
			[]any{candidate.ID, sibling, candidate.ParentID}, func(rows *sql.Rows) error {
				var asset string
				if err := rows.Scan(&asset); err != nil {
					return err
				}
				assets[asset] = true
				return nil
			}); err != nil {
			return err
		}
	}
	for asset := range assets {
		if err := s.RefreshPhotoAssetWorkTx(ctx, tx, asset); err != nil {
			return err
		}
	}
	return nil
}

func (s *Core) RefreshPhotoAssetWorkTx(ctx context.Context, tx *sql.Tx, asset string) error {
	if s.PostgresSchema == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM photo_xmp_unsettled WHERE asset_id=$1`, asset); err != nil {
		return fmt.Errorf("clearing photo export work: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO photo_xmp_unsettled(asset_id)
   SELECT $1 WHERE EXISTS(SELECT 1 FROM photo_xmp_inputs WHERE asset_id=$1 AND eligible AND (pending OR conflicts<>0))`, asset); err != nil {
		return fmt.Errorf("refreshing photo export work: %w", err)
	}
	return nil
}

func (s *Core) WriteLooseDocumentLocationTx(ctx context.Context, tx *sql.Tx, hash string, physical BlobPhysical) error {
	packs, err := s.PackSummaryKeysTx(ctx, tx, []string{hash})
	if err != nil {
		return err
	}
	if err := WriteLooseLocationTx(ctx, tx, s.PrimaryStoreID, hash, physical); err != nil {
		return err
	}
	return s.RefreshPackSummariesTx(ctx, tx, packs)
}
