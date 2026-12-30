package processingstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

// PhotoDescriptionEligibility is the rule for a query that has joined the
// version's current node, display file, and asset.
const PhotoDescriptionEligibility = `a.kind='photo' AND ` + LiveIncludedDisplayPredicate + ` AND a.hidden_at IS NULL`

func PhotoDescriptionEligibleTx(ctx context.Context, q corestore.MetadataQuerier, versionID string) (bool, error) {
	var eligible bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id JOIN photo_files f ON f.node_id=n.id JOIN photo_assets a ON a.asset_id=f.asset_id WHERE v.version_id=$1 AND n.current_version_id=v.version_id AND a.display_file_id=f.file_id AND `+PhotoDescriptionEligibility+`)`, versionID).Scan(&eligible)
	return eligible, err
}

// PhotoDescriptionInputBinding scopes a description job to one content version
// and the verified preview it uploads. Identical bytes in another version never
// share a result. Automatic and explicit requests for the same version share one
// job; each waiter records which kind it is.
func PhotoDescriptionInputBinding(versionID, previewChecksum string) string {
	digest := sha256.Sum256([]byte("docbank:photo-description-input:v1\x00" + versionID + "\x00" + previewChecksum))
	return hex.EncodeToString(digest[:])
}

// PhotoDescriptionInputTx confirms the version is still eligible and its ready
// grid preview is the one the job's binding names.
func PhotoDescriptionInputTx(ctx context.Context, tx *sql.Tx, execution document.RenditionExecutionIdentityV1, versionID, sourceSHA256 string) error {
	if execution.Authorization.ProviderID == document.FaceDetectionProviderID {
		if err := corestore.RequireLogicalMutationSupported(ctx, tx); err != nil {
			return err
		}
	}
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return err
	}
	var checksum string
	err = tx.QueryRowContext(ctx, `SELECT g.checksum FROM visual_preview_generations g WHERE g.content_version_id=$1 AND g.recipe_fingerprint=$2 AND g.source_sha256=$3 AND g.state='ready'`, versionID, fingerprints.GridRecipe, sourceSHA256).Scan(&checksum)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRenditionJobStaleAuthority
	}
	if err != nil {
		return err
	}
	eligible, err := PhotoDescriptionEligibleTx(ctx, tx, versionID)
	if err != nil {
		return err
	}
	if !eligible || PhotoDescriptionInputBinding(versionID, checksum) != execution.Upload.InputBinding {
		return ErrRenditionJobStaleAuthority
	}
	return nil
}
