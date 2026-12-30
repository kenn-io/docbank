package processingstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const maxQMDExportSources = 100_000

// ErrQMDExportAuthorityStale means an exported identity no longer names the
// exact live node, content version, rendition head, and verified artifact.
var ErrQMDExportAuthorityStale = errors.New("QMD export authority is stale")

// QMDExportSource is one active live-node rendition head's retained
// sanitized-Markdown artifact. Original vault paths are intentionally absent.
type QMDExportSource struct {
	VaultUID                     string
	NodeID                       int64
	ContentVersionID             string
	ProcessingProfileFingerprint string
	AttachmentID                 string
	BuildID                      string
	ArtifactID                   string
	BlobSHA256                   string
	BlobSize                     int64
	ArtifactChecksum             string
	MarkdownChecksum             string
}

// QMDExportLiveCandidate is the current Docbank identity rejoined after an
// external QMD result has been mapped through one exact export manifest.
type QMDExportLiveCandidate struct {
	NodeID           int64
	NodeRevision     int64
	InScope          bool
	ContentVersionID string
	Path             string
}

// QMDExportSources lists a bounded, deterministic snapshot of active retained
// sanitized Markdown for current versions of live nodes.
func (s *Processing) QMDExportSources(ctx context.Context, limit int) (_ []QMDExportSource, retErr error) {
	if limit < 1 || limit > maxQMDExportSources {
		return nil, fmt.Errorf("QMD export source limit must be between 1 and %d", maxQMDExportSources)
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT a.vault_uid,n.id,h.content_version_id,h.profile_fingerprint,
		       a.attachment_id,a.build_id,artifact.artifact_id,artifact.blob_hash,
		       artifact.size,artifact.checksum,b.markdown_checksum
		FROM nodes n
		JOIN rendition_heads h ON h.content_version_id=n.current_version_id
		JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		JOIN rendition_builds b ON b.build_id=a.build_id AND b.vault_uid=a.vault_uid
		JOIN rendition_artifacts artifact ON artifact.build_id=b.build_id
		WHERE n.kind='file' AND n.trashed_at IS NULL
		  AND artifact.role='sanitized_markdown'
		ORDER BY n.id,h.profile_fingerprint,a.attachment_id,artifact.artifact_id
		LIMIT ?`, limit+1)
	if err != nil {
		return nil, fmt.Errorf("listing QMD export sources: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	sources := make([]QMDExportSource, 0, min(limit, 128))
	for rows.Next() {
		var source QMDExportSource
		if err := rows.Scan(&source.VaultUID, &source.NodeID, &source.ContentVersionID,
			&source.ProcessingProfileFingerprint, &source.AttachmentID, &source.BuildID,
			&source.ArtifactID, &source.BlobSHA256, &source.BlobSize,
			&source.ArtifactChecksum, &source.MarkdownChecksum); err != nil {
			return nil, fmt.Errorf("scanning QMD export source: %w", err)
		}
		if len(sources) == limit {
			return nil, errors.New("QMD export source membership exceeds limit")
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing QMD export sources: %w", err)
	}
	return sources, nil
}

func ValidQMDExportSource(source QMDExportSource) bool {
	if source.NodeID < 1 || source.BlobSize < 0 || source.BlobSHA256 != source.ArtifactChecksum ||
		source.BlobSHA256 != source.MarkdownChecksum {
		return false
	}
	for _, value := range []string{source.VaultUID, source.ContentVersionID,
		source.ProcessingProfileFingerprint, source.AttachmentID, source.BuildID,
		source.ArtifactID, source.BlobSHA256, source.ArtifactChecksum, source.MarkdownChecksum} {
		if value == "" || len(value) > 1024 || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return false
		}
	}
	for _, value := range []string{source.ProcessingProfileFingerprint, source.BuildID,
		source.BlobSHA256, source.ArtifactChecksum, source.MarkdownChecksum} {
		if len(value) != 64 || strings.IndexFunc(value, func(r rune) bool {
			return r < '0' || r > '9' && r < 'a' || r > 'f'
		}) >= 0 {
			return false
		}
	}
	return true
}
