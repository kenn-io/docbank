package photostore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

var EmailInventorySuppressionProfile = func() string {
	v := sha256.Sum256([]byte("docbank-email-inventory-suppression/v1"))
	return hex.EncodeToString(v[:])
}()

func EmailInventorySuppressed(ctx context.Context, q corestore.MetadataQuerier, v corestore.ContentVersion) (bool, error) {
	var yes bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM derivative_purge_suppressions WHERE source_sha256=$1 AND profile_fingerprint=$2 AND active=1)`, v.BlobHash, processingstore.DerivativeAttachmentSuppressionScope(v.ID, EmailInventorySuppressionProfile)).Scan(&yes)
	return yes, err
}
