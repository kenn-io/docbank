package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"strings"
)

// RebindWatchedSource changes the operational cursor without changing archived content or placement.
func (s *Store) RebindWatchedSource(ctx context.Context, watchName, oldRef, newRef string, expectedNodeID int64) (corestore.Node, error) {
	for _, ref := range []string{oldRef, newRef} {
		if err := photostore.ValidateWatchSourceRecord(photostore.MetadataWatchSource{
			Type: photostore.MetadataWatchSourceType, WatchName: watchName, SourceRef: ref,
			NodeID: expectedNodeID, BlobHash: strings.Repeat("0", 64), Size: 0,
		}); err != nil {
			return corestore.Node{}, err
		}
	}
	if oldRef == newRef {
		return corestore.Node{}, errors.New("watched source destination is unchanged")
	}
	var node corestore.Node
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var owned, occupied bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM push_sources WHERE node_id=$1)`, expectedNodeID).Scan(&owned); err != nil {
			return err
		}
		if owned {
			return fmt.Errorf("watched node %d is already owned by push: %w", expectedNodeID, corestore.ErrExists)
		}
		if photostore.ValidatePushName(watchName) == nil && photostore.ValidatePushRef(newRef) == nil {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM push_sources WHERE push_name=$1 AND source_ref=$2)`, watchName, newRef).Scan(&occupied); err != nil {
				return err
			}
		}
		if occupied {
			return fmt.Errorf("watched destination %q/%q is owned by push: %w", watchName, newRef, corestore.ErrExists)
		}
		old, err := corestore.WatchSourceTx(ctx, tx, watchName, oldRef, s.PostgresSchema != "")
		retry := errors.Is(err, corestore.ErrNotFound)
		if err != nil && !retry {
			return err
		}
		if !retry && old.NodeID != expectedNodeID {
			return fmt.Errorf("watched source %q/%q has another node", watchName, oldRef)
		}
		destination, err := corestore.WatchSourceTx(ctx, tx, watchName, newRef, s.PostgresSchema != "")
		switch {
		case err != nil && !errors.Is(err, corestore.ErrNotFound):
			return err
		case retry && (err != nil || destination.NodeID != expectedNodeID):
			return fmt.Errorf("watched source %q/%q: %w", watchName, oldRef, corestore.ErrNotFound)
		case err == nil && !retry:
			return fmt.Errorf("watched destination %q/%q is occupied: %w", watchName, newRef, corestore.ErrExists)
		}
		node, err = corestore.NodeByIDTx(ctx, tx, expectedNodeID)
		if err != nil {
			return err
		}
		if node.IsDir() {
			return fmt.Errorf("watched node %d: %w", node.ID, corestore.ErrNotFile)
		}
		if retry {
			_, err := tx.ExecContext(ctx, `DELETE FROM watch_source_absences WHERE watch_name=$1 AND source_ref=$2`, corestore.StoredString(s.PostgresSchema != "", watchName), corestore.StoredString(s.PostgresSchema != "", newRef))
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE watch_sources SET source_ref=$1 WHERE watch_name=$2 AND source_ref=$3 AND node_id=$4`, corestore.StoredString(s.PostgresSchema != "", newRef), corestore.StoredString(s.PostgresSchema != "", watchName), corestore.StoredString(s.PostgresSchema != "", oldRef), expectedNodeID)
		if err != nil {
			return fmt.Errorf("rebinding watched source: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("rebinding watched source: %w", corestore.ErrNotFound)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM watch_source_absences WHERE watch_name=$1 AND source_ref=$2`, corestore.StoredString(s.PostgresSchema != "", watchName), corestore.StoredString(s.PostgresSchema != "", newRef))
		return err
	})
	if err != nil {
		return corestore.Node{}, err
	}
	return node, nil
}

// PendingWatchImports lists only live versions still current after a restart.
func (s *Store) PendingWatchImports(ctx context.Context, watch string) ([]corestore.Node, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+corestore.NodeCols+` FROM `+corestore.NodeFrom+`
		JOIN watch_sources AS w ON w.node_id=n.id AND w.pending_version_id=n.current_version_id
		WHERE w.watch_name=$1 AND n.trashed_at IS NULL`, corestore.StoredString(s.PostgresSchema != "", watch))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var nodes []corestore.Node
	for rows.Next() {
		n, err := corestore.ScanNode(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// ClearPendingWatchImports leaves any newer import pending.
func (s *Store) ClearPendingWatchImports(ctx context.Context, nodes []corestore.Node) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for _, n := range nodes {
			if _, err := tx.ExecContext(ctx, `UPDATE watch_sources SET pending_version_id=NULL
				WHERE node_id=$1 AND pending_version_id=$2`, n.ID, n.CurrentVersionID); err != nil {
				return err
			}
		}
		return nil
	})
}
