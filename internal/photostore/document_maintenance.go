package photostore

import (
	"context"
	"database/sql"
)

// refreshPhotoMemberTx mirrors membership insertion and reattachment effects.
func (s *Photos) refreshPhotoMemberTx(ctx context.Context, tx *sql.Tx, member PhotoFile) error {
	if err := s.RefreshPhotoTimelineTx(ctx, tx, member.NodeID); err != nil {
		return err
	}
	return s.RefreshPhotoAssetWorkTx(ctx, tx, member.AssetID)
}
