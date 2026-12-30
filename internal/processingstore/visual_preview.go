package processingstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

// VisualPreviewGeneration is one immutable result for an exact content
// version and complete recipe identity.
type VisualPreviewGeneration struct {
	GenerationID      string
	VaultID           string
	ContentVersionID  string
	RecipeFingerprint string
	CanonicalResult   []byte
	Checksum          string
	Preview           document.VisualPreviewV1
	CreatedAt         string
}

func VisualPreviewGenerationID(versionID, recipeFingerprint, checksum string) string {
	h := sha256.New()
	for _, value := range []string{versionID, recipeFingerprint, checksum} {
		_, _ = fmt.Fprintf(h, "%d:%s", len(value), value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func VisualPreviewGenerationByRecipeTx(
	ctx context.Context, q corestore.MetadataQuerier, versionID, recipeFingerprint string,
) (VisualPreviewGeneration, error) {
	return ScanVisualPreviewGeneration(q.QueryRowContext(ctx, `SELECT `+VisualPreviewGenerationColumns+` FROM visual_preview_generations WHERE content_version_id=$1 AND recipe_fingerprint=$2`, versionID, recipeFingerprint))
}

const VisualPreviewGenerationColumns = `generation_id,vault_uid,content_version_id,
		recipe_fingerprint,canonical_result,checksum,created_at,source_sha256,contract_version,
		state,output_blob_hash,output_size,output_media_type,output_width,output_height,
		failure_code,failure_detail`

func ScanVisualPreviewGeneration(row interface{ Scan(args ...any) error }) (VisualPreviewGeneration, error) {
	var generation VisualPreviewGeneration
	var sourceSHA256, contractVersion, state string
	var outputHash, outputMediaType, failureCode, failureDetail sql.NullString
	var outputSize, outputWidth, outputHeight sql.NullInt64
	err := row.Scan(&generation.GenerationID, &generation.VaultID,
		&generation.ContentVersionID, &generation.RecipeFingerprint, &generation.CanonicalResult,
		&generation.Checksum, &generation.CreatedAt, &sourceSHA256, &contractVersion, &state,
		&outputHash, &outputSize, &outputMediaType, &outputWidth, &outputHeight,
		&failureCode, &failureDetail)
	if errors.Is(err, sql.ErrNoRows) {
		return VisualPreviewGeneration{}, corestore.ErrNotFound
	}
	if err != nil {
		return VisualPreviewGeneration{}, fmt.Errorf("reading visual preview generation: %w", err)
	}
	preview, checksum, err := document.DecodeVisualPreviewV1(generation.CanonicalResult)
	if err != nil || checksum != generation.Checksum ||
		VisualPreviewGenerationID(generation.ContentVersionID, generation.RecipeFingerprint, checksum) != generation.GenerationID {
		return VisualPreviewGeneration{}, errors.New("stored visual preview failed canonical identity validation")
	}
	_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(preview.Recipe)
	if err != nil || fingerprint != generation.RecipeFingerprint {
		return VisualPreviewGeneration{}, errors.New("stored visual preview recipe fingerprint is invalid")
	}
	if err := ValidateVisualPreviewStorage(preview, sourceSHA256, contractVersion, state,
		outputHash, outputSize, outputMediaType, outputWidth, outputHeight,
		failureCode, failureDetail); err != nil {
		return VisualPreviewGeneration{}, err
	}
	generation.Preview = preview
	return generation, nil
}

func ValidateVisualPreviewStorage(
	preview document.VisualPreviewV1, sourceSHA256, contractVersion, state string,
	outputHash sql.NullString, outputSize sql.NullInt64, outputMediaType sql.NullString,
	outputWidth, outputHeight sql.NullInt64, failureCode, failureDetail sql.NullString,
) error {
	if sourceSHA256 != preview.SourceSHA256 || contractVersion != preview.ContractVersion ||
		state != string(preview.State) {
		return errors.New("stored visual preview columns do not match canonical result")
	}
	if preview.Output != nil {
		if !outputHash.Valid || outputHash.String != preview.Output.BlobSHA256 ||
			!outputSize.Valid || outputSize.Int64 != preview.Output.Size ||
			!outputMediaType.Valid || outputMediaType.String != preview.Output.MediaType ||
			!outputWidth.Valid || outputWidth.Int64 != int64(preview.Output.Width) ||
			!outputHeight.Valid || outputHeight.Int64 != int64(preview.Output.Height) ||
			failureCode.Valid || failureDetail.Valid {
			return errors.New("stored visual preview output does not match canonical result")
		}
		return nil
	}
	if outputHash.Valid || outputSize.Valid || outputMediaType.Valid || outputWidth.Valid || outputHeight.Valid ||
		!failureCode.Valid || failureCode.String != preview.Failure.Code ||
		!failureDetail.Valid || failureDetail.String != preview.Failure.Detail {
		return errors.New("stored visual preview failure does not match canonical result")
	}
	return nil
}

const LiveIncludedDisplayPredicate = `a.excluded_at IS NULL AND n.trashed_at IS NULL`
