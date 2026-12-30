package photostore

import (
	"context"
	"database/sql"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
)

// EnrollNewPhotoFileTx creates a singleton asset for a file node created
// earlier in tx when its media qualifies. A new node is live and unowned, so
// only its media decides. It never writes a human decision receipt and it is
// a no-op once audit authority is active.
func (s *Photos) EnrollNewPhotoFileTx(ctx context.Context, tx *sql.Tx, created corestore.Node) error {
	facts := PhotoFactsOf(created)
	if !facts.Qualifies {
		return nil
	}
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return err
	}
	if active {
		return nil
	}
	if _, err := s.InsertPhotoAssetTx(ctx, tx, created.ID, inferPhotoRole(facts), facts.AssetKind); err != nil {
		return fmt.Errorf("enrolling photo node %d: %w", created.ID, err)
	}
	if err := s.RefreshPhotoTimelineTx(ctx, tx, created.ID); err != nil {
		return err
	}
	return s.RefreshNodePhotoWorkTx(ctx, tx, created, nil)
}
