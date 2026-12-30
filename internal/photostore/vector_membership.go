package photostore

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/processingstore"
)

func invalidatePhotoVectorMembershipTx(ctx context.Context, tx *sql.Tx, postgres bool, before, after PhotoAsset) error {
	if !postgres {
		return nil
	}
	var oldNode, newNode int64
	if before.DisplayFileID != nil {
		if file, ok := PhotoFileByID(before.Files, *before.DisplayFileID); ok {
			oldNode = file.NodeID
		}
	}
	if after.DisplayFileID != nil {
		if file, ok := PhotoFileByID(after.Files, *after.DisplayFileID); ok {
			newNode = file.NodeID
		}
	}
	if oldNode == newNode && before.Kind == after.Kind && equalPhotoOptional(before.HiddenAt, after.HiddenAt) && equalPhotoOptional(before.ExcludedAt, after.ExcludedAt) {
		return nil
	}
	return processingstore.InvalidateNodeVectorMembershipTx(ctx, tx, true, []int64{oldNode, newNode}, true)
}
