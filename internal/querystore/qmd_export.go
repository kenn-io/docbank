package querystore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

// RevalidateQMDExportCandidates rejects the batch unless every supplied
// manifest identity remains exact, live, and current. InScope reports each
// candidate's scope membership in the same storage snapshot.
func (s *Query) RevalidateQMDExportCandidates(ctx context.Context, candidates []processingstore.QMDExportSource,
	opts SearchOptions,
) ([]processingstore.QMDExportLiveCandidate, error) {
	if len(candidates) > document.MaxRetrievalCandidateLimit {
		return nil, errors.New("QMD candidate revalidation exceeds the retrieval limit")
	}
	normalized, err := s.NormalizeSearchOptions(ctx, opts)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]struct{}, len(candidates))
	for _, candidate := range candidates {
		if !processingstore.ValidQMDExportSource(candidate) {
			return nil, errors.New("QMD candidate authority is invalid")
		}
		if _, duplicate := seen[candidate.NodeID]; duplicate {
			return nil, errors.New("QMD candidate authority is duplicated")
		}
		seen[candidate.NodeID] = struct{}{}
	}
	result := make([]processingstore.QMDExportLiveCandidate, 0, len(candidates))
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		filterSQL, filterArgs := SearchFilterSQL(normalized, false, 0)
		for _, candidate := range candidates {
			args := []any{candidate.NodeID, candidate.ContentVersionID,
				candidate.ProcessingProfileFingerprint, candidate.AttachmentID,
				candidate.VaultUID, candidate.BuildID, candidate.ArtifactID,
				candidate.BlobSHA256, candidate.BlobSize, candidate.ArtifactChecksum,
				candidate.MarkdownChecksum}
			args = append(append([]any(nil), filterArgs...), args...)
			var live processingstore.QMDExportLiveCandidate
			err := tx.QueryRowContext(ctx, `SELECT n.id,n.revision,cv.version_id,CASE WHEN 1=1 `+filterSQL+` THEN 1 ELSE 0 END
				FROM nodes n
				JOIN content_versions cv ON cv.node_id=n.id AND cv.version_id=n.current_version_id
				JOIN rendition_heads h ON h.content_version_id=cv.version_id
				JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
					AND a.content_version_id=h.content_version_id AND a.profile_fingerprint=h.profile_fingerprint
				JOIN rendition_builds b ON b.build_id=a.build_id AND b.vault_uid=a.vault_uid
				JOIN rendition_artifacts artifact ON artifact.build_id=b.build_id
				WHERE n.id=? AND cv.version_id=? AND h.profile_fingerprint=? AND h.attachment_id=?
					AND a.vault_uid=? AND a.build_id=? AND artifact.artifact_id=?
					AND artifact.role='sanitized_markdown'
					AND artifact.blob_hash=? AND artifact.size=? AND artifact.checksum=?
					AND b.markdown_checksum=? AND n.kind='file' AND n.trashed_at IS NULL `,
				args...).Scan(&live.NodeID, &live.NodeRevision, &live.ContentVersionID, &live.InScope)
			if errors.Is(err, sql.ErrNoRows) {
				return processingstore.ErrQMDExportAuthorityStale
			}
			if err != nil {
				return err
			}
			live.Path, err = corestore.PathOf(ctx, tx, live.NodeID)
			if err != nil {
				return err
			}
			result = append(result, live)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
