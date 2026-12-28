package querystore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// ProcessingCoverage evaluates source visibility, retained heads and replacement
// jobs in one snapshot, using the same embedding authority as document search.
func (s *Query) ProcessingCoverage(ctx context.Context, scope processingstore.ProcessingCoverageScope) (processingstore.ProcessingCoverageSnapshot, error) {
	results, err := s.ProcessingCoverageGroups(ctx, []processingstore.ProcessingCoverageScope{scope})
	if err != nil {
		return processingstore.ProcessingCoverageSnapshot{}, err
	}
	return results[0], nil
}

// ProcessingCoverageGroups reads every group from the same catalog snapshot.
func (s *Query) ProcessingCoverageGroups(ctx context.Context, scopes []processingstore.ProcessingCoverageScope) (_ []processingstore.ProcessingCoverageSnapshot, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("starting processing coverage snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	results := make([]processingstore.ProcessingCoverageSnapshot, 0, len(scopes))
	for _, scope := range scopes {
		result, err := s.processingCoverageTx(ctx, tx, scope)
		if err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("closing processing coverage snapshot: %w", err)
	}
	return results, nil
}

func (s *Query) processingCoverageTx(ctx context.Context, tx *sql.Tx, scope processingstore.ProcessingCoverageScope) (processingstore.ProcessingCoverageSnapshot, error) {
	if len(scope.ContentVersionIDs) == 0 || len(scope.Bindings) > 64 {
		return processingstore.ProcessingCoverageSnapshot{}, errors.New("processing coverage scope is outside bounded counts")
	}
	if err := processingstore.ValidateCatalogSHA256(scope.ProcessingProfileFingerprint, "coverage profile fingerprint"); err != nil {
		return processingstore.ProcessingCoverageSnapshot{}, err
	}
	opts, err := s.NormalizeSearchOptionsWithQuerier(ctx, tx, SearchOptions{ContentVersionIDs: scope.ContentVersionIDs})
	if err != nil {
		return processingstore.ProcessingCoverageSnapshot{}, err
	}
	seen := make(map[string]struct{}, len(scope.Bindings))
	for _, binding := range scope.Bindings {
		if err := processingstore.ValidateEmbeddingCatalogText(binding.BindingID, "coverage binding ID"); err != nil {
			return processingstore.ProcessingCoverageSnapshot{}, err
		}
		if _, duplicate := seen[binding.BindingID]; duplicate {
			return processingstore.ProcessingCoverageSnapshot{}, errors.New("coverage scope contains duplicate bindings")
		}
		seen[binding.BindingID] = struct{}{}
	}
	_, profileErr := processingstore.LoadProcessingProfile(ctx, tx, scope.ProcessingProfileFingerprint)
	if profileErr != nil && !errors.Is(profileErr, corestore.ErrNotFound) {
		return processingstore.ProcessingCoverageSnapshot{}, profileErr
	}
	result := processingstore.ProcessingCoverageSnapshot{Renditions: processingstore.ProcessingClassCoverage{Name: "rendition", Total: len(opts.ContentVersionIDs)}}
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	versionsJSON, err := json.Marshal(opts.ContentVersionIDs)
	if err != nil {
		return processingstore.ProcessingCoverageSnapshot{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(h.attachment_id,''),
		COALESCE(a.build_id,''), COALESCE(a.profile_fingerprint,''),
		EXISTS(SELECT 1 FROM rendition_job_waiters w
			JOIN rendition_jobs j ON j.job_id=w.job_id
			WHERE w.content_version_id=cv.version_id AND w.profile_fingerprint=$1 AND w.state='waiting'
			AND `+d.OriginalFileWaiter()+` AND j.state IN ('queued','running','retry_wait'))
		FROM `+corestore.NodeFrom+`
		LEFT JOIN rendition_heads h ON h.content_version_id=cv.version_id AND h.profile_fingerprint=$1
		LEFT JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		WHERE n.kind='file' AND n.trashed_at IS NULL AND cv.version_id IS NOT NULL AND cv.version_id IN (SELECT value FROM `+d.ArrayValues("$2")+`)`,
		scope.ProcessingProfileFingerprint, string(versionsJSON))
	if err != nil {
		return processingstore.ProcessingCoverageSnapshot{}, err
	}
	defer func() { _ = rows.Close() }()
	type renditionValidationKey struct {
		buildID, profileFingerprint string
	}
	type renditionHead struct {
		attachmentID string
		rebuilding   bool
		key          renditionValidationKey
	}
	heads := make([]renditionHead, 0, len(opts.ContentVersionIDs))
	for rows.Next() {
		var head renditionHead
		if err := rows.Scan(&head.attachmentID, &head.key.buildID, &head.key.profileFingerprint, &head.rebuilding); err != nil {
			return processingstore.ProcessingCoverageSnapshot{}, err
		}
		heads = append(heads, head)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return processingstore.ProcessingCoverageSnapshot{}, err
	}
	result.Renditions.Stale = len(opts.ContentVersionIDs) - len(heads)
	// Shared builds need full validation only once per attachment profile in
	// this read snapshot. Keep counting each version's state independently.
	validated := make(map[renditionValidationKey]bool)
	for _, head := range heads {
		complete := validated[head.key]
		if !complete {
			complete, err = processingstore.ProcessingRenditionAvailableTx(ctx, tx, head.attachmentID)
			if err != nil {
				return processingstore.ProcessingCoverageSnapshot{}, err
			}
			if complete {
				validated[head.key] = true
			}
		}
		processingstore.CountProcessingCoverage(&result.Renditions, complete, head.rebuilding)
	}
	result.Renditions.State = processingstore.ProcessingCoverageClassState(result.Renditions)
	for _, requested := range scope.Bindings {
		item := processingstore.ProcessingClassCoverage{Name: requested.BindingID, Required: requested.Required,
			Total: len(opts.ContentVersionIDs), Stale: result.Renditions.Stale, Unavailable: len(heads)}
		if profileErr == nil {
			binding, fingerprints, err := processingstore.EmbeddingProfileBindingAuthority(ctx, tx,
				scope.ProcessingProfileFingerprint, requested.BindingID)
			if err != nil {
				return processingstore.ProcessingCoverageSnapshot{}, err
			}
			if (binding.Activation == document.EmbeddingRequired) != requested.Required {
				return processingstore.ProcessingCoverageSnapshot{}, errors.New("coverage binding does not match processing profile authority")
			}
			vectorSpace := fingerprints.VectorSpace[binding.Name]
			if requested.VectorSpaceID != "" {
				vectorSpace = requested.VectorSpaceID
			}
			complete, err := s.processingEmbeddingCompleteTx(ctx, tx, scope.ProcessingProfileFingerprint,
				binding.Name, binding.InputKind, vectorSpace, opts.ContentVersionIDs)
			if err != nil {
				return processingstore.ProcessingCoverageSnapshot{}, err
			}
			rows, err := tx.QueryContext(ctx, `SELECT DISTINCT cv.version_id FROM `+corestore.NodeFrom+`
				JOIN embedding_jobs j ON j.content_version_id=cv.version_id
				JOIN embedding_input_generations g ON g.generation_id=j.generation_id
				WHERE n.kind='file' AND n.trashed_at IS NULL AND j.profile_fingerprint=$1 AND j.binding_id=$2
				AND j.input_kind=$3 AND j.vector_space_id=$4 AND j.state IN ('queued','running','retry_wait')
				AND (j.input_kind='original_file' OR (j.input_kind='image' AND `+photostore.CurrentImageEmbeddingSQL("j.content_version_id", "g.evidence_fingerprint")+`) OR (j.input_kind='rendition_chunk' AND EXISTS (
					SELECT 1 FROM rendition_heads h WHERE h.content_version_id=j.content_version_id
					AND h.profile_fingerprint=j.profile_fingerprint AND h.attachment_id=g.attachment_id))) AND cv.version_id IN (SELECT value FROM `+d.ArrayValues("$5")+`)`,
				scope.ProcessingProfileFingerprint, binding.Name, binding.InputKind, vectorSpace, string(versionsJSON))
			if err != nil {
				return processingstore.ProcessingCoverageSnapshot{}, err
			}
			defer func() { _ = rows.Close() }()
			var rebuildingIDs []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return processingstore.ProcessingCoverageSnapshot{}, err
				}
				rebuildingIDs = append(rebuildingIDs, id)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return processingstore.ProcessingCoverageSnapshot{}, err
			}
			item.Rebuilding = len(rebuildingIDs)
			if item.Rebuilding > 0 {
				item.PreviousGenerationServing, err = s.processingEmbeddingCompleteTx(ctx, tx, scope.ProcessingProfileFingerprint,
					binding.Name, binding.InputKind, vectorSpace, rebuildingIDs)
				if err != nil {
					return processingstore.ProcessingCoverageSnapshot{}, err
				}
			}
			item.Complete = complete - item.PreviousGenerationServing
			item.Unavailable -= item.Complete + item.Rebuilding
		}
		item.State = processingstore.ProcessingCoverageClassState(item)
		result.Embeddings = append(result.Embeddings, item)
	}
	return result, nil
}

// processingEmbeddingCompleteTx counts the exact version fence without applying
// the general search filters, which this API does not accept.
func (s *Query) processingEmbeddingCompleteTx(ctx context.Context, tx *sql.Tx, profile, binding string,
	kind document.EmbeddingInputKind, space string, versions []string,
) (int, error) {
	encoded, err := json.Marshal(versions)
	if err != nil {
		return 0, err
	}
	var count int
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	query := `SELECT DISTINCT n.id ` + currentEmbeddingHeadsSQL() + `
 AND eh.profile_fingerprint=$1 AND eh.binding_id=$2 AND eh.input_kind=$3 AND eh.vector_space_id=$4
 AND cv.version_id IN (SELECT value FROM ` + d.ArrayValues("$5") + `)`
	if kind == document.EmbeddingInputRenditionChunk {
		query += ` UNION SELECT n.id FROM ` + corestore.NodeFrom + ` WHERE n.kind='file' AND n.trashed_at IS NULL
 AND cv.version_id IN (SELECT value FROM ` + d.ArrayValues("$5") + `)
 AND ` + processingstore.EmptyRenditionChunkSQL("cv.version_id", "$1")
	}
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+query+`) settled`, profile, binding, kind, space, string(encoded)).Scan(&count)
	return count, err
}
