package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/docbank/document"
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

// VisualPreviewView is a preview result joined to its exact source
// version and publication time.
type VisualPreviewView struct {
	Hidden      bool
	Version     ContentVersion
	Generation  VisualPreviewGeneration
	PublishedAt string
}

func visualPreviewGenerationID(versionID, recipeFingerprint, checksum string) string {
	h := sha256.New()
	for _, value := range []string{versionID, recipeFingerprint, checksum} {
		_, _ = fmt.Fprintf(h, "%d:%s", len(value), value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PublishVisualPreview validates and atomically publishes one exact-version
// result. Ready results require a physical receipt.
// The active head advances only when recording a new generation or retrying
// the current head. Retrying the identical publication is idempotent.
func (s *Store) PublishVisualPreview(
	ctx context.Context, versionID string, canonical []byte, physical *BlobPhysical,
) (VisualPreviewGeneration, error) {
	return s.publishVisualPreview(ctx, versionID, canonical, physical, true)
}

// PublishVisualPreviewGeneration records an immutable result without changing the active head.
func (s *Store) PublishVisualPreviewGeneration(
	ctx context.Context, versionID string, canonical []byte, physical *BlobPhysical,
) (VisualPreviewGeneration, error) {
	return s.publishVisualPreview(ctx, versionID, canonical, physical, false)
}

func (s *Store) publishVisualPreview(
	ctx context.Context, versionID string, canonical []byte, physical *BlobPhysical, activeHead bool,
) (VisualPreviewGeneration, error) {
	if err := validateUUIDv4(versionID); err != nil {
		return VisualPreviewGeneration{}, fmt.Errorf("content version %q: %w", versionID, ErrNotFound)
	}
	preview, checksum, err := document.DecodeVisualPreviewV1(canonical)
	if err != nil {
		return VisualPreviewGeneration{}, fmt.Errorf("validating visual preview: %w", err)
	}
	_, recipeFingerprint, err := document.MarshalVisualPreviewRecipeV1(preview.Recipe)
	if err != nil {
		return VisualPreviewGeneration{}, fmt.Errorf("fingerprinting visual preview recipe: %w", err)
	}
	if preview.State == document.VisualPreviewReady && physical == nil {
		return VisualPreviewGeneration{}, errors.New("ready visual preview requires physical blob authority")
	}
	if preview.State != document.VisualPreviewReady && physical != nil {
		return VisualPreviewGeneration{}, errors.New("non-ready visual preview must not carry physical blob authority")
	}
	generation := VisualPreviewGeneration{
		GenerationID: visualPreviewGenerationID(versionID, recipeFingerprint, checksum),
		VaultID:      s.vaultID, ContentVersionID: versionID, RecipeFingerprint: recipeFingerprint,
		CanonicalResult: append([]byte(nil), canonical...), Checksum: checksum,
		Preview: preview, CreatedAt: nowRFC3339(),
	}
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		version, readErr := scanContentVersion(tx.QueryRowContext(ctx,
			`SELECT `+contentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID))
		if readErr != nil {
			return fmt.Errorf("reading visual preview source version: %w", readErr)
		}
		if version.BlobHash != preview.SourceSHA256 {
			return errors.New("visual preview source does not match content version")
		}
		if preview.State == document.VisualPreviewReady {
			if err := s.EnsureBlobTx(ctx, tx, preview.Output.BlobSHA256, preview.Output.Size, *physical); err != nil {
				return fmt.Errorf("recording visual preview output: %w", err)
			}
		}
		result, execErr := tx.ExecContext(ctx, `INSERT INTO visual_preview_generations(
			generation_id,vault_uid,content_version_id,source_sha256,contract_version,
			recipe_fingerprint,canonical_result,checksum,state,output_blob_hash,output_size,
			output_media_type,output_width,output_height,failure_code,failure_detail,created_at
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		ON CONFLICT(content_version_id,recipe_fingerprint) DO NOTHING`,
			generation.GenerationID, generation.VaultID, versionID, preview.SourceSHA256,
			preview.ContractVersion, recipeFingerprint, canonical, checksum, preview.State,
			previewOutputHash(preview), previewOutputSize(preview), previewOutputMediaType(preview),
			previewOutputWidth(preview), previewOutputHeight(preview), previewFailureCode(preview),
			previewFailureDetail(preview, s.postgresSchema != ""), generation.CreatedAt)
		if execErr != nil {
			return fmt.Errorf("recording visual preview generation: %w", execErr)
		}
		inserted, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			return fmt.Errorf("checking visual preview generation insertion: %w", rowsErr)
		}
		stored, readErr := visualPreviewGenerationByRecipeTx(ctx, tx, versionID, recipeFingerprint)
		if readErr != nil {
			return readErr
		}
		if stored.GenerationID != generation.GenerationID || stored.Checksum != checksum ||
			!bytes.Equal(stored.CanonicalResult, canonical) {
			return errors.New("visual preview recipe already has a different result")
		}
		generation = stored
		if inserted != 0 && preview.State == document.VisualPreviewReady {
			if err := invalidateVectorMembershipTx(ctx, tx, s.postgresSchema != "", `SELECT h.vector_space_id FROM embedding_heads h
			 JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id
			 JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
			 WHERE es.input_kind='image' AND es.content_version_id=$1 AND g.evidence_fingerprint=$2`, versionID, checksum); err != nil {
				return err
			}
		}
		if !activeHead {
			return nil
		}
		_, execErr = tx.ExecContext(ctx, `INSERT INTO visual_preview_heads(
			content_version_id,generation_id,published_at
		) VALUES($1,$2,$3) ON CONFLICT(content_version_id) DO UPDATE SET
			generation_id=excluded.generation_id,
			published_at=excluded.published_at
			WHERE $4 != 0 OR visual_preview_heads.generation_id=excluded.generation_id`,
			versionID, generation.GenerationID, nowRFC3339(), inserted)
		return execErr
	})
	return generation, err
}

// ContentVersionVisualPreview returns the active result for one exact content
// version, including deterministic unsupported and failed outcomes.
func (s *Store) ContentVersionVisualPreview(
	ctx context.Context, versionID string,
) (_ VisualPreviewView, retErr error) {
	defer func() { retErr = preserveCanceledDBError(ctx, retErr) }()
	if err := validateUUIDv4(versionID); err != nil {
		return VisualPreviewView{}, fmt.Errorf("content version %q: %w", versionID, ErrNotFound)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return VisualPreviewView{}, fmt.Errorf("starting visual preview snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	version, err := scanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+contentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID))
	if err != nil {
		return VisualPreviewView{}, fmt.Errorf("content version %q: %w", versionID, err)
	}
	var publishedAt string
	var recipeFingerprint string
	err = tx.QueryRowContext(ctx, `SELECT g.recipe_fingerprint,h.published_at
		FROM visual_preview_heads h JOIN visual_preview_generations g
		ON g.generation_id=h.generation_id WHERE h.content_version_id=$1`, versionID).
		Scan(&recipeFingerprint, &publishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return VisualPreviewView{}, ErrNotFound
	}
	if err != nil {
		return VisualPreviewView{}, fmt.Errorf("reading visual preview head: %w", err)
	}
	generation, err := visualPreviewGenerationByRecipeTx(ctx, tx, versionID, recipeFingerprint)
	if err != nil {
		return VisualPreviewView{}, err
	}
	if generation.VaultID != s.vaultID {
		return VisualPreviewView{}, errors.New("stored visual preview belongs to another vault")
	}
	if generation.Preview.SourceSHA256 != version.BlobHash {
		return VisualPreviewView{}, errors.New("stored visual preview source does not match content version")
	}
	if err := tx.Commit(); err != nil {
		return VisualPreviewView{}, fmt.Errorf("closing visual preview snapshot: %w", err)
	}
	return VisualPreviewView{Version: version, Generation: generation, PublishedAt: publishedAt}, nil
}

// VisualPreviewGenerationByRecipe returns the recorded result for one exact
// content version and recipe, whether or not it is the active head.
func (s *Store) VisualPreviewGenerationByRecipe(
	ctx context.Context, versionID, recipeFingerprint string,
) (VisualPreviewGeneration, error) {
	if err := validateUUIDv4(versionID); err != nil {
		return VisualPreviewGeneration{}, fmt.Errorf("content version %q: %w", versionID, ErrNotFound)
	}
	return visualPreviewGenerationByRecipeTx(ctx, s.db, versionID, recipeFingerprint)
}

func visualPreviewGenerationByRecipeTx(
	ctx context.Context, q metadataQuerier, versionID, recipeFingerprint string,
) (VisualPreviewGeneration, error) {
	return scanVisualPreviewGeneration(q.QueryRowContext(ctx, `SELECT `+visualPreviewGenerationColumns+` FROM visual_preview_generations WHERE content_version_id=$1 AND recipe_fingerprint=$2`, versionID, recipeFingerprint))
}

const visualPreviewGenerationColumns = `generation_id,vault_uid,content_version_id,
		recipe_fingerprint,canonical_result,checksum,created_at,source_sha256,contract_version,
		state,output_blob_hash,output_size,output_media_type,output_width,output_height,
		failure_code,failure_detail`

func scanVisualPreviewGeneration(row interface{ Scan(args ...any) error }) (VisualPreviewGeneration, error) {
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
		return VisualPreviewGeneration{}, ErrNotFound
	}
	if err != nil {
		return VisualPreviewGeneration{}, fmt.Errorf("reading visual preview generation: %w", err)
	}
	preview, checksum, err := document.DecodeVisualPreviewV1(generation.CanonicalResult)
	if err != nil || checksum != generation.Checksum ||
		visualPreviewGenerationID(generation.ContentVersionID, generation.RecipeFingerprint, checksum) != generation.GenerationID {
		return VisualPreviewGeneration{}, errors.New("stored visual preview failed canonical identity validation")
	}
	_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(preview.Recipe)
	if err != nil || fingerprint != generation.RecipeFingerprint {
		return VisualPreviewGeneration{}, errors.New("stored visual preview recipe fingerprint is invalid")
	}
	if err := validateVisualPreviewStorage(preview, sourceSHA256, contractVersion, state,
		outputHash, outputSize, outputMediaType, outputWidth, outputHeight,
		failureCode, failureDetail); err != nil {
		return VisualPreviewGeneration{}, err
	}
	generation.Preview = preview
	return generation, nil
}

func validateVisualPreviewStorage(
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

func previewOutputHash(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.BlobSHA256
}

func previewOutputSize(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.Size
}

func previewOutputMediaType(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.MediaType
}

func previewOutputWidth(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.Width
}

func previewOutputHeight(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.Height
}

func previewFailureCode(value document.VisualPreviewV1) any {
	if value.Failure == nil {
		return nil
	}
	return value.Failure.Code
}

func previewFailureDetail(value document.VisualPreviewV1, postgres bool) any {
	if value.Failure == nil {
		return nil
	}
	return storedString(postgres, value.Failure.Detail)
}

// ContentVersionVisualPreviewByRecipe reads the exact generation and source in one snapshot.
func (s *Store) ContentVersionVisualPreviewByRecipe(
	ctx context.Context, versionID, recipeFingerprint string,
) (_ VisualPreviewView, retErr error) {
	defer func() { retErr = preserveCanceledDBError(ctx, retErr) }()
	if err := validateUUIDv4(versionID); err != nil {
		return VisualPreviewView{}, ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return VisualPreviewView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	version, err := scanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+contentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID))
	if err != nil {
		return VisualPreviewView{}, err
	}
	generation, err := visualPreviewGenerationByRecipeTx(ctx, tx, versionID, recipeFingerprint)
	if err != nil {
		return VisualPreviewView{}, err
	}
	if generation.VaultID != s.vaultID || generation.Preview.SourceSHA256 != version.BlobHash {
		return VisualPreviewView{}, errors.New("stored visual preview source binding is invalid")
	}
	if err := tx.Commit(); err != nil {
		return VisualPreviewView{}, err
	}
	return VisualPreviewView{Version: version, Generation: generation, PublishedAt: generation.CreatedAt}, nil
}

// PhotoVisualPreviewTarget identifies a live, included photo display version.
type PhotoVisualPreviewTarget struct {
	VersionID    string
	SourceSHA256 string
	Size         int64
	MediaType    string
}

const liveIncludedDisplayPredicate = `a.excluded_at IS NULL AND n.trashed_at IS NULL`

// Follow indexed ownership links from a version rather than scanning assets
// for a matching display. The outer query can seek in version order.
func liveIncludedPhotoDisplayPredicate(alias string) string {
	return `EXISTS (
 SELECT 1 FROM nodes n JOIN photo_files f ON f.node_id=n.id
 JOIN photo_assets a ON a.asset_id=f.asset_id AND a.display_file_id=f.file_id
 WHERE n.id=` + alias + `.node_id AND n.current_version_id=` + alias + `.version_id
 AND a.kind='photo' AND ` + liveIncludedDisplayPredicate + `)`
}

func liveIncludedPhotoPreviewPredicate(alias, recipe string) string {
	quality, _ := document.CurrentPhotoQualityFingerprints()
	member := "a.display_file_id=f.file_id"
	if recipe == quality.GridRecipe {
		member = "(" + member + " OR (f.role IN ('image','raw') AND EXISTS(SELECT 1 FROM photo_faces face WHERE face.content_version_id=" + alias + ".version_id)))"
	}
	return `EXISTS (
 SELECT 1 FROM nodes n JOIN photo_files f ON f.node_id=n.id
 JOIN photo_assets a ON a.asset_id=f.asset_id AND ` + member + `
 WHERE n.id=` + alias + `.node_id AND n.current_version_id=` + alias + `.version_id
 AND a.kind='photo' AND ` + liveIncludedDisplayPredicate + `)`
}

// MissingPhotoVisualPreviewTargetsAfter lists display sources, plus face-bearing members for grids.
func (s *Store) MissingPhotoVisualPreviewTargetsAfter(
	ctx context.Context, recipeFingerprint, afterVersionID string, limit int,
) ([]PhotoVisualPreviewTarget, error) {
	if limit <= 0 {
		return nil, errors.New("visual preview target limit must be positive")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT v.version_id,v.blob_hash,v.size,COALESCE(v.mime_type,'')
 FROM content_versions v WHERE v.version_id>$1 AND NOT EXISTS (
 SELECT 1 FROM visual_preview_generations g WHERE g.content_version_id=v.version_id AND g.recipe_fingerprint=$2)
 AND `+liveIncludedPhotoPreviewPredicate("v", recipeFingerprint)+`
 ORDER BY v.version_id LIMIT $3`, afterVersionID, recipeFingerprint, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var targets []PhotoVisualPreviewTarget
	for rows.Next() {
		var target PhotoVisualPreviewTarget
		if err := rows.Scan(&target.VersionID, &target.SourceSHA256, &target.Size, &target.MediaType); err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

// PhotoVisualPreviewTargetEligible rechecks that a listed target is still the
// current display version of a live, included photo without this recipe.
func (s *Store) PhotoVisualPreviewTargetEligible(
	ctx context.Context, target PhotoVisualPreviewTarget, recipeFingerprint string,
) (bool, error) {
	var eligible bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM content_versions v WHERE v.version_id=$1 AND v.blob_hash=$2
 AND v.size=$3 AND COALESCE(v.mime_type,'')=$4 AND NOT EXISTS (
 SELECT 1 FROM visual_preview_generations g WHERE g.content_version_id=v.version_id AND g.recipe_fingerprint=$5)
 AND `+liveIncludedPhotoPreviewPredicate("v", recipeFingerprint)+`)`,
		target.VersionID, target.SourceSHA256, target.Size, storedString(s.postgresSchema != "", target.MediaType), recipeFingerprint).Scan(&eligible)
	if err != nil {
		return false, fmt.Errorf("checking photo visual preview eligibility for version %q: %w", target.VersionID, err)
	}
	return eligible, nil
}

// PersonPhotoPreviewSource authorizes an assigned source version through its live photo.
func (s *Store) PersonPhotoPreviewSource(ctx context.Context, assetID, versionID, personID string) error {
	return s.withReadTx(ctx, func(tx *sql.Tx) error { return s.personPhotoPreviewSourceTx(ctx, tx, assetID, versionID, personID) })
}

func (s *Store) personPhotoPreviewSourceTx(ctx context.Context, tx *sql.Tx, assetID, versionID, personID string) error {
	if validateUUIDv4(assetID) != nil || validateUUIDv4(personID) != nil {
		return ErrNotFound
	}
	if err := s.facePhotoQuery(ctx, tx, versionID); err != nil {
		return err
	}
	var eligible bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM content_versions cv JOIN photo_files member ON member.node_id=cv.node_id
 JOIN nodes source_node ON source_node.id=cv.node_id AND source_node.current_version_id=cv.version_id
 JOIN person_document_assertions assertion ON assertion.content_version_id=cv.version_id
 JOIN persons person ON person.person_id=assertion.person_id
 WHERE member.asset_id=$1 AND cv.version_id=$2 AND assertion.person_id=$3 AND person.state<>'retired'
 AND assertion.role='depicted' AND assertion.action='assert')`, assetID, versionID, personID).Scan(&eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrNotFound
	}
	return nil
}

// PhotoVisualPreviewByGeneration binds a generation to a live display or an authorized source grid.
func (s *Store) PhotoVisualPreviewByGeneration(ctx context.Context, assetID, generationID, personID, faceID string) (_ VisualPreviewView, retErr error) {
	defer func() { retErr = preserveCanceledDBError(ctx, retErr) }()
	if validateUUIDv4(assetID) != nil || validateCatalogSHA256(generationID, "preview generation") != nil || personID != "" && faceID != "" {
		return VisualPreviewView{}, ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return VisualPreviewView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var versionID, recipe string
	var hidden *string
	if personID != "" || faceID != "" {
		err = tx.QueryRowContext(ctx, `SELECT a.hidden_at,g.content_version_id,g.recipe_fingerprint FROM photo_assets a JOIN visual_preview_generations g ON g.generation_id=$1 WHERE a.asset_id=$2`, generationID, assetID).Scan(&hidden, &versionID, &recipe)
		if err == nil {
			if faceID != "" {
				err = s.facePhotoPreviewSourceTx(ctx, tx, assetID, versionID, faceID)
			} else {
				err = s.personPhotoPreviewSourceTx(ctx, tx, assetID, versionID, personID)
			}
		}
	} else {
		err = tx.QueryRowContext(ctx, `SELECT a.hidden_at,v.version_id,g.recipe_fingerprint FROM photo_assets a JOIN photo_files f ON f.file_id=a.display_file_id JOIN nodes n ON n.id=f.node_id JOIN content_versions v ON v.version_id=n.current_version_id JOIN visual_preview_generations g ON g.content_version_id=v.version_id WHERE `+liveIncludedDisplayPredicate+` AND a.asset_id=$1 AND g.generation_id=$2`, assetID, generationID).Scan(&hidden, &versionID, &recipe)
	}

	if errors.Is(err, sql.ErrNoRows) {
		return VisualPreviewView{}, ErrNotFound
	}
	if err != nil {
		return VisualPreviewView{}, err
	}
	if hidden != nil && personID == "" {
		if _, err := s.hiddenSession(ctx, tx); err != nil {
			return VisualPreviewView{}, err
		}
	}
	version, err := scanContentVersion(tx.QueryRowContext(ctx, `SELECT `+contentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID))
	if err != nil {
		return VisualPreviewView{}, err
	}
	generation, err := visualPreviewGenerationByRecipeTx(ctx, tx, versionID, recipe)
	if err != nil {
		return VisualPreviewView{}, err
	}
	if personID != "" || faceID != "" {
		fingerprints, err := document.CurrentPhotoQualityFingerprints()
		if err != nil {
			return VisualPreviewView{}, err
		}
		if generation.RecipeFingerprint != fingerprints.GridRecipe {
			return VisualPreviewView{}, ErrNotFound
		}
	}
	if generation.GenerationID != generationID || generation.VaultID != s.vaultID || generation.Preview.SourceSHA256 != version.BlobHash {
		return VisualPreviewView{}, errors.New("stored visual preview source binding is invalid")
	}
	if err := tx.Commit(); err != nil {
		return VisualPreviewView{}, err
	}
	return VisualPreviewView{Hidden: hidden != nil, Version: version, Generation: generation, PublishedAt: generation.CreatedAt}, nil
}

func photoPreviewGenerations(ctx context.Context, q metadataQuerier, versions []string, recipes map[string]string) (map[string]map[string]VisualPreviewGeneration, error) {
	result := make(map[string]map[string]VisualPreviewGeneration, len(versions))
	if len(versions) == 0 || len(recipes) == 0 {
		return result, nil
	}
	args := make([]any, 0, len(versions)+len(recipes))
	for _, version := range versions {
		args = append(args, version)
	}
	for _, recipe := range recipes {
		args = append(args, recipe)
	}
	slots := strings.Split(numberedPlaceholders(len(args), 0), ",")
	versionSlots := strings.Join(slots[:len(versions)], ",")
	recipeSlots := strings.Join(slots[len(versions):], ",")
	rows, err := q.QueryContext(ctx, `SELECT `+visualPreviewGenerationColumns+` FROM visual_preview_generations WHERE content_version_id IN (`+versionSlots+`) AND recipe_fingerprint IN (`+recipeSlots+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		generation, err := scanVisualPreviewGeneration(rows)
		if err != nil {
			return nil, err
		}
		if result[generation.ContentVersionID] == nil {
			result[generation.ContentVersionID] = make(map[string]VisualPreviewGeneration)
		}
		result[generation.ContentVersionID][generation.RecipeFingerprint] = generation
	}
	return result, rows.Err()
}

const cr2RefreshFile = "cr2-preview-refresh"

// RefreshCR2Previews drops all CR2 preview results once per vault because
// thumbnail dimensions vary by camera. Restoring a vault resets its incarnation.
func (s *Store) RefreshCR2Previews(ctx context.Context) error {
	incarnation, err := s.CurrentProcessingIncarnation(ctx)
	if err != nil {
		return err
	}
	if refreshed, err := s.cr2RefreshMarked(incarnation.ID); err != nil || refreshed {
		return err
	}
	postgres := s.postgresSchema != ""
	stale := `content_version_id IN (SELECT v.version_id FROM content_versions v WHERE ` + mimeBaseSQL(postgres, "v.mime_type") + `='image/x-canon-cr2')`
	versions := `SELECT content_version_id FROM visual_preview_generations WHERE ` + stale
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		if err := invalidateVectorMembershipTx(ctx, tx, postgres, `SELECT vector_space_id FROM embedding_heads WHERE content_version_id IN (`+versions+`)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM photo_quality_signals WHERE content_version_id IN (`+versions+`)`); err != nil {
			return fmt.Errorf("clearing CR2 thumbnail quality scores: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM photo_face_scans WHERE content_version_id IN (`+versions+`)`); err != nil {
			return fmt.Errorf("clearing CR2 thumbnail face scans: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM visual_preview_generations WHERE `+stale); err != nil {
			return fmt.Errorf("clearing CR2 thumbnail previews: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.MarkCR2PreviewsRefreshed(ctx, s.vaultDir)
}

func (s *Store) cr2RefreshMarked(incarnation string) (bool, error) {
	marker, err := os.ReadFile(filepath.Join(s.vaultDir, cr2RefreshFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("reading CR2 refresh marker: %w", err)
	}
	return string(marker) == incarnation, nil
}

// CR2PreviewsRefreshed reports whether this vault has had its CR2 preview refresh.
func (s *Store) CR2PreviewsRefreshed(ctx context.Context) (bool, error) {
	incarnation, err := s.CurrentProcessingIncarnation(ctx)
	if err != nil {
		return false, err
	}
	return s.cr2RefreshMarked(incarnation.ID)
}

// MarkCR2PreviewsRefreshed records in vaultDir that the refresh is done for this
// catalog's incarnation. A restore passes the directory it is about to publish.
func (s *Store) MarkCR2PreviewsRefreshed(ctx context.Context, vaultDir string) error {
	incarnation, err := s.CurrentProcessingIncarnation(ctx)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(vaultDir, cr2RefreshFile), []byte(incarnation.ID))
}

// CarryCR2PreviewRefresh moves a marker written during a restore to this
// catalog's incarnation. A vault without a marker still needs the refresh.
func (s *Store) CarryCR2PreviewRefresh(ctx context.Context) error {
	_, err := os.Stat(filepath.Join(s.vaultDir, cr2RefreshFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking CR2 refresh marker: %w", err)
	}
	return s.MarkCR2PreviewsRefreshed(ctx, s.vaultDir)
}
