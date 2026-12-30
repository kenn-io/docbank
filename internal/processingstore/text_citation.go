package processingstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// RetainedTextCitation checks a published historical attachment in one snapshot.
// The caller must hold physical capture protection until it finishes reading.
func (s *Processing) RetainedTextCitation(
	ctx context.Context, citation document.TextCitation,
) (RetainedText, error) {
	if err := document.ValidateTextCitation(citation); err != nil {
		return RetainedText{}, err
	}
	if citation.VaultUID.String() != s.Vault {
		return RetainedText{}, document.ErrCitationUnavailable
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RetainedText{}, fmt.Errorf("starting citation snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	artifact, err := retainedTextCitation(ctx, tx, citation)
	if errors.Is(err, corestore.ErrNotFound) {
		return RetainedText{}, document.ErrCitationUnavailable
	}
	if err != nil {
		return RetainedText{}, err
	}
	if err := tx.Commit(); err != nil {
		return RetainedText{}, fmt.Errorf("closing citation snapshot: %w", err)
	}
	return artifact, nil
}

func retainedTextCitation(
	ctx context.Context, tx *sql.Tx, citation document.TextCitation,
) (RetainedText, error) {
	node, err := corestore.NodeByIDQuery(ctx, tx, citation.NodeID)
	if err != nil {
		return RetainedText{}, err
	}
	if node.Kind != vaultrecord.NodeKindFile || node.TrashedAt != nil {
		return RetainedText{}, document.ErrCitationUnavailable
	}
	version, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=? AND node_id=?`,
		citation.ContentVersionID.String(), citation.NodeID))
	if err != nil {
		return RetainedText{}, err
	}
	attachment, err := LoadRenditionAttachment(ctx, tx, citation.RenditionAttachmentID)
	if err != nil {
		return RetainedText{}, err
	}
	if version.BlobHash != citation.ContentSHA256 || attachment.ContentVersionID != version.ID ||
		attachment.VaultID != citation.VaultUID.String() || attachment.BuildID != citation.BuildID {
		return RetainedText{}, document.ErrCitationUnavailable
	}
	suppressed, err := DerivativeAttachmentSuppressedTx(ctx, tx, version.BlobHash,
		version.ID, attachment.Profile.Fingerprint, attachment.BuildID)
	if err != nil {
		return RetainedText{}, err
	}
	if suppressed {
		return RetainedText{}, document.ErrCitationUnavailable
	}
	legacy, err := cachedLegacyPlainTextProfile()
	if err != nil {
		return RetainedText{}, err
	}
	metadataOnly := attachment.Profile.RenditionRequestFingerprint != legacy.RenditionRequestFingerprint ||
		attachment.Profile.EvidenceLexicalFingerprint != legacy.EvidenceLexicalFingerprint
	build, err := loadRenditionBuildView(ctx, tx, attachment.BuildID, metadataOnly)
	if err != nil {
		return RetainedText{}, err
	}
	if build.VaultID != attachment.VaultID || build.SourceSHA256 != version.BlobHash ||
		build.RenditionRequestFingerprint != attachment.Profile.RenditionRequestFingerprint ||
		build.EvidenceLexicalFingerprint != attachment.Profile.EvidenceLexicalFingerprint ||
		build.MarkdownChecksum != citation.RenditionSHA256 {
		return RetainedText{}, document.ErrCitationUnavailable
	}
	if err := ValidateRenditionArtifactRolesForProfile(attachment.Profile, build); err != nil {
		return RetainedText{}, err
	}
	return build.RetainedText()
}

// RetainedText identifies a Markdown blob or holds verified plain text from the catalog.
type RetainedText struct {
	BlobHash string
	Size     int64
	Inline   []byte
}

// RetainedText resolves the exact bytes covered by the build's Markdown checksum.
func (build RenditionBuildRecord) RetainedText() (RetainedText, error) {
	// Legacy extraction stores the complete decoded text in ordered segments, without a blob.
	if build.ProviderOperationID == LegacyPlainTextProvider {
		if len(build.LexicalSegments) == 0 {
			return RetainedText{}, document.ErrCitationUnavailable
		}
		data := make([]byte, 0)
		for _, segment := range build.LexicalSegments {
			if int64(len(segment.Text)) > MaxExtractTextBytes-int64(len(data)) {
				return RetainedText{}, document.ErrCitationLimit
			}
			data = append(data, segment.Text...)
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != build.MarkdownChecksum {
			return RetainedText{}, document.ErrCitationIntegrity
		}
		return RetainedText{Size: int64(len(data)), Inline: data}, nil
	}
	var result RetainedText
	for _, artifact := range build.Artifacts {
		if artifact.Role != CatalogArtifactSanitizedMarkdown {
			continue
		}
		if artifact.ID == "" || result.BlobHash != "" || artifact.BlobHash != build.MarkdownChecksum ||
			artifact.Checksum != artifact.BlobHash || artifact.Size < 0 {
			return RetainedText{}, document.ErrCitationUnavailable
		}
		result = RetainedText{BlobHash: artifact.BlobHash, Size: artifact.Size}
	}
	if result.BlobHash == "" {
		return RetainedText{}, document.ErrCitationUnavailable
	}
	return result, nil
}
