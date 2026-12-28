package photostore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"

	"go.kenn.io/docbank/internal/canonical"
)

func RequestDigest(value any) (string, error) {
	raw, err := canonical.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func validateMergedPhotoFaces(ctx context.Context, tx *sql.Tx, id string) error {
	return validatePersonKeyFaces(ctx, tx, id, ErrPersonIdentityConflict)
}
