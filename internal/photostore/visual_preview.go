package photostore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/nofollow"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/kit/atomicfile"
)

// VisualPreviewView is a preview result joined to its exact source
// version and publication time.
type VisualPreviewView struct {
	Hidden      bool
	Version     corestore.ContentVersion
	Generation  processingstore.VisualPreviewGeneration
	PublishedAt string
}

// PublishVisualPreview validates and atomically publishes one exact-version
// result. Ready results require a physical receipt.
// The active head advances only when recording a new generation or retrying
// the current head. Retrying the identical publication is idempotent.
func (s *Photos) PublishVisualPreview(
	ctx context.Context, versionID string, canonical []byte, physical *corestore.BlobPhysical,
) (processingstore.VisualPreviewGeneration, error) {
	return s.publishVisualPreview(ctx, versionID, canonical, physical, true)
}

// PublishVisualPreviewGeneration records an immutable result without changing the active head.
func (s *Photos) PublishVisualPreviewGeneration(
	ctx context.Context, versionID string, canonical []byte, physical *corestore.BlobPhysical,
) (processingstore.VisualPreviewGeneration, error) {
	return s.publishVisualPreview(ctx, versionID, canonical, physical, false)
}

func (s *Photos) publishVisualPreview(
	ctx context.Context, versionID string, canonical []byte, physical *corestore.BlobPhysical, activeHead bool,
) (processingstore.VisualPreviewGeneration, error) {
	if err := corestore.ValidateUUIDv4(versionID); err != nil {
		return processingstore.VisualPreviewGeneration{}, fmt.Errorf("content version %q: %w", versionID, corestore.ErrNotFound)
	}
	preview, checksum, err := document.DecodeVisualPreviewV1(canonical)
	if err != nil {
		return processingstore.VisualPreviewGeneration{}, fmt.Errorf("validating visual preview: %w", err)
	}
	_, recipeFingerprint, err := document.MarshalVisualPreviewRecipeV1(preview.Recipe)
	if err != nil {
		return processingstore.VisualPreviewGeneration{}, fmt.Errorf("fingerprinting visual preview recipe: %w", err)
	}
	if preview.State == document.VisualPreviewReady && physical == nil {
		return processingstore.VisualPreviewGeneration{}, errors.New("ready visual preview requires physical blob authority")
	}
	if preview.State != document.VisualPreviewReady && physical != nil {
		return processingstore.VisualPreviewGeneration{}, errors.New("non-ready visual preview must not carry physical blob authority")
	}
	generation := processingstore.VisualPreviewGeneration{
		GenerationID: processingstore.VisualPreviewGenerationID(versionID, recipeFingerprint, checksum),
		VaultID:      s.Vault, ContentVersionID: versionID, RecipeFingerprint: recipeFingerprint,
		CanonicalResult: append([]byte(nil), canonical...), Checksum: checksum,
		Preview: preview, CreatedAt: corestore.NowRFC3339(),
	}
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		version, readErr := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
			`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID))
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
			PreviewOutputHash(preview), PreviewOutputSize(preview), PreviewOutputMediaType(preview),
			PreviewOutputWidth(preview), PreviewOutputHeight(preview), PreviewFailureCode(preview),
			PreviewFailureDetail(preview, s.PostgresSchema != ""), generation.CreatedAt)
		if execErr != nil {
			return fmt.Errorf("recording visual preview generation: %w", execErr)
		}
		inserted, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			return fmt.Errorf("checking visual preview generation insertion: %w", rowsErr)
		}
		stored, readErr := processingstore.VisualPreviewGenerationByRecipeTx(ctx, tx, versionID, recipeFingerprint)
		if readErr != nil {
			return readErr
		}
		if stored.GenerationID != generation.GenerationID || stored.Checksum != checksum ||
			!bytes.Equal(stored.CanonicalResult, canonical) {
			return errors.New("visual preview recipe already has a different result")
		}
		generation = stored
		if inserted != 0 && preview.State == document.VisualPreviewReady {
			if err := corestore.InvalidateVectorMembershipTx(ctx, tx, s.PostgresSchema != "", `SELECT h.vector_space_id FROM embedding_heads h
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
			versionID, generation.GenerationID, corestore.NowRFC3339(), inserted)
		return execErr
	})
	return generation, err
}

// ContentVersionVisualPreview returns the active result for one exact content
// version, including deterministic unsupported and failed outcomes.
func (s *Photos) ContentVersionVisualPreview(
	ctx context.Context, versionID string,
) (_ VisualPreviewView, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	if err := corestore.ValidateUUIDv4(versionID); err != nil {
		return VisualPreviewView{}, fmt.Errorf("content version %q: %w", versionID, corestore.ErrNotFound)
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return VisualPreviewView{}, fmt.Errorf("starting visual preview snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	version, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID))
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
		return VisualPreviewView{}, corestore.ErrNotFound
	}
	if err != nil {
		return VisualPreviewView{}, fmt.Errorf("reading visual preview head: %w", err)
	}
	generation, err := processingstore.VisualPreviewGenerationByRecipeTx(ctx, tx, versionID, recipeFingerprint)
	if err != nil {
		return VisualPreviewView{}, err
	}
	if generation.VaultID != s.Vault {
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
func (s *Photos) VisualPreviewGenerationByRecipe(
	ctx context.Context, versionID, recipeFingerprint string,
) (processingstore.VisualPreviewGeneration, error) {
	if err := corestore.ValidateUUIDv4(versionID); err != nil {
		return processingstore.VisualPreviewGeneration{}, fmt.Errorf("content version %q: %w", versionID, corestore.ErrNotFound)
	}
	return processingstore.VisualPreviewGenerationByRecipeTx(ctx, s.DB, versionID, recipeFingerprint)
}

func PreviewOutputHash(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.BlobSHA256
}

func PreviewOutputSize(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.Size
}

func PreviewOutputMediaType(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.MediaType
}

func PreviewOutputWidth(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.Width
}

func PreviewOutputHeight(value document.VisualPreviewV1) any {
	if value.Output == nil {
		return nil
	}
	return value.Output.Height
}

func PreviewFailureCode(value document.VisualPreviewV1) any {
	if value.Failure == nil {
		return nil
	}
	return value.Failure.Code
}

func PreviewFailureDetail(value document.VisualPreviewV1, postgres bool) any {
	if value.Failure == nil {
		return nil
	}
	return corestore.StoredString(postgres, value.Failure.Detail)
}

// ContentVersionVisualPreviewByRecipe reads the exact generation and source in one snapshot.
func (s *Photos) ContentVersionVisualPreviewByRecipe(
	ctx context.Context, versionID, recipeFingerprint string,
) (_ VisualPreviewView, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	if err := corestore.ValidateUUIDv4(versionID); err != nil {
		return VisualPreviewView{}, corestore.ErrNotFound
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return VisualPreviewView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	version, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID))
	if err != nil {
		return VisualPreviewView{}, err
	}
	generation, err := processingstore.VisualPreviewGenerationByRecipeTx(ctx, tx, versionID, recipeFingerprint)
	if err != nil {
		return VisualPreviewView{}, err
	}
	if generation.VaultID != s.Vault || generation.Preview.SourceSHA256 != version.BlobHash {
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

// LiveIncludedPhotoDisplayPredicate: Follow indexed ownership links from a version rather than scanning assets
// for a matching display. The outer query can seek in version order.
func LiveIncludedPhotoDisplayPredicate(alias string) string {
	return `EXISTS (
 SELECT 1 FROM nodes n JOIN photo_files f ON f.node_id=n.id
 JOIN photo_assets a ON a.asset_id=f.asset_id AND a.display_file_id=f.file_id
 WHERE n.id=` + alias + `.node_id AND n.current_version_id=` + alias + `.version_id
 AND a.kind='photo' AND ` + processingstore.LiveIncludedDisplayPredicate + `)`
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
 AND a.kind='photo' AND ` + processingstore.LiveIncludedDisplayPredicate + `)`
}

// MissingPhotoVisualPreviewTargetsAfter lists display sources, plus face-bearing members for grids.
func (s *Photos) MissingPhotoVisualPreviewTargetsAfter(
	ctx context.Context, recipeFingerprint, afterVersionID string, limit int,
) ([]PhotoVisualPreviewTarget, error) {
	if limit <= 0 {
		return nil, errors.New("visual preview target limit must be positive")
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT v.version_id,v.blob_hash,v.size,COALESCE(v.mime_type,'')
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
func (s *Photos) PhotoVisualPreviewTargetEligible(
	ctx context.Context, target PhotoVisualPreviewTarget, recipeFingerprint string,
) (bool, error) {
	var eligible bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS (
 SELECT 1 FROM content_versions v WHERE v.version_id=$1 AND v.blob_hash=$2
 AND v.size=$3 AND COALESCE(v.mime_type,'')=$4 AND NOT EXISTS (
 SELECT 1 FROM visual_preview_generations g WHERE g.content_version_id=v.version_id AND g.recipe_fingerprint=$5)
 AND `+liveIncludedPhotoPreviewPredicate("v", recipeFingerprint)+`)`,
		target.VersionID, target.SourceSHA256, target.Size, corestore.StoredString(s.PostgresSchema != "", target.MediaType), recipeFingerprint).Scan(&eligible)
	if err != nil {
		return false, fmt.Errorf("checking photo visual preview eligibility for version %q: %w", target.VersionID, err)
	}
	return eligible, nil
}

// PersonPhotoPreviewSource authorizes an assigned source version through its live photo.
func (s *Photos) PersonPhotoPreviewSource(ctx context.Context, assetID, versionID, personID string) error {
	return s.WithReadTx(ctx, func(tx *sql.Tx) error { return s.personPhotoPreviewSourceTx(ctx, tx, assetID, versionID, personID) })
}

func (s *Photos) personPhotoPreviewSourceTx(ctx context.Context, tx *sql.Tx, assetID, versionID, personID string) error {
	if corestore.ValidateUUIDv4(assetID) != nil || corestore.ValidateUUIDv4(personID) != nil {
		return corestore.ErrNotFound
	}
	if err := s.FacePhotoQuery(ctx, tx, versionID); err != nil {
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
		return corestore.ErrNotFound
	}
	return nil
}

// PhotoVisualPreviewByGeneration binds a generation to a live display or an authorized source grid.
func (s *Photos) PhotoVisualPreviewByGeneration(ctx context.Context, assetID, generationID, personID, faceID string) (_ VisualPreviewView, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	if corestore.ValidateUUIDv4(assetID) != nil || processingstore.ValidateCatalogSHA256(generationID, "preview generation") != nil || personID != "" && faceID != "" {
		return VisualPreviewView{}, corestore.ErrNotFound
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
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
		err = tx.QueryRowContext(ctx, `SELECT a.hidden_at,v.version_id,g.recipe_fingerprint FROM photo_assets a JOIN photo_files f ON f.file_id=a.display_file_id JOIN nodes n ON n.id=f.node_id JOIN content_versions v ON v.version_id=n.current_version_id JOIN visual_preview_generations g ON g.content_version_id=v.version_id WHERE `+processingstore.LiveIncludedDisplayPredicate+` AND a.asset_id=$1 AND g.generation_id=$2`, assetID, generationID).Scan(&hidden, &versionID, &recipe)
	}

	if errors.Is(err, sql.ErrNoRows) {
		return VisualPreviewView{}, corestore.ErrNotFound
	}
	if err != nil {
		return VisualPreviewView{}, err
	}
	if hidden != nil && personID == "" {
		if _, err := s.HiddenSession(ctx, tx); err != nil {
			return VisualPreviewView{}, err
		}
	}
	version, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx, `SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID))
	if err != nil {
		return VisualPreviewView{}, err
	}
	generation, err := processingstore.VisualPreviewGenerationByRecipeTx(ctx, tx, versionID, recipe)
	if err != nil {
		return VisualPreviewView{}, err
	}
	if personID != "" || faceID != "" {
		fingerprints, err := document.CurrentPhotoQualityFingerprints()
		if err != nil {
			return VisualPreviewView{}, err
		}
		if generation.RecipeFingerprint != fingerprints.GridRecipe {
			return VisualPreviewView{}, corestore.ErrNotFound
		}
	}
	if generation.GenerationID != generationID || generation.VaultID != s.Vault || generation.Preview.SourceSHA256 != version.BlobHash {
		return VisualPreviewView{}, errors.New("stored visual preview source binding is invalid")
	}
	if err := tx.Commit(); err != nil {
		return VisualPreviewView{}, err
	}
	return VisualPreviewView{Hidden: hidden != nil, Version: version, Generation: generation, PublishedAt: generation.CreatedAt}, nil
}

func PhotoPreviewGenerations(ctx context.Context, q corestore.MetadataQuerier, versions []string, recipes map[string]string) (map[string]map[string]processingstore.VisualPreviewGeneration, error) {
	result := make(map[string]map[string]processingstore.VisualPreviewGeneration, len(versions))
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
	slots := strings.Split(corestore.NumberedPlaceholders(len(args), 0), ",")
	versionSlots := strings.Join(slots[:len(versions)], ",")
	recipeSlots := strings.Join(slots[len(versions):], ",")
	rows, err := q.QueryContext(ctx, `SELECT `+processingstore.VisualPreviewGenerationColumns+` FROM visual_preview_generations WHERE content_version_id IN (`+versionSlots+`) AND recipe_fingerprint IN (`+recipeSlots+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		generation, err := processingstore.ScanVisualPreviewGeneration(rows)
		if err != nil {
			return nil, err
		}
		if result[generation.ContentVersionID] == nil {
			result[generation.ContentVersionID] = make(map[string]processingstore.VisualPreviewGeneration)
		}
		result[generation.ContentVersionID][generation.RecipeFingerprint] = generation
	}
	return result, rows.Err()
}

const Cr2RefreshFile = "cr2-preview-refresh"

// RefreshCR2Previews drops all CR2 preview results once per vault because
// thumbnail dimensions vary by camera. Restoring a vault resets its incarnation.
func (s *Photos) RefreshCR2Previews(ctx context.Context) error {
	incarnation, err := s.CurrentProcessingIncarnation(ctx)
	if err != nil {
		return err
	}
	if refreshed, err := s.cr2RefreshMarked(incarnation.ID); err != nil || refreshed {
		return err
	}
	postgres := s.PostgresSchema != ""
	stale := `content_version_id IN (SELECT v.version_id FROM content_versions v WHERE ` + processingstore.MimeBaseSQL(postgres, "v.mime_type") + `='image/x-canon-cr2')`
	versions := `SELECT content_version_id FROM visual_preview_generations WHERE ` + stale
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := corestore.InvalidateVectorMembershipTx(ctx, tx, postgres, `SELECT vector_space_id FROM embedding_heads WHERE content_version_id IN (`+versions+`)`); err != nil {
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
	return atomicfile.WriteFile(filepath.Join(s.VaultDir, Cr2RefreshFile), []byte(incarnation.ID))
}

func (s *Photos) cr2RefreshMarked(incarnation string) (bool, error) {
	// On Windows, os.ReadFile fails while another opener is replacing the marker.
	file, err := nofollow.Open(filepath.Join(s.VaultDir, Cr2RefreshFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading CR2 refresh marker: %w", err)
	}
	defer func() { _ = file.Close() }()
	marker, err := io.ReadAll(file)
	if err != nil {
		return false, fmt.Errorf("reading CR2 refresh marker: %w", err)
	}
	return string(marker) == incarnation, nil
}
