package peoplestore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

var ErrEmailPartUnavailable = errors.New("email part is unavailable")

var ErrInvalidEmailPart = errors.New("invalid email part selection")

type EmailTarget struct{ Version corestore.ContentVersion }

type EmailPartReceipt struct {
	Version      corestore.ContentVersion
	GenerationID string
	AttachmentID string
	PartPath     string
	Role         string
	Filename     string
	BlobSHA256   string
	Size         int64
}

type EmailPublication struct {
	ContentVersionID string
	CanonicalJSON    []byte
	Artifacts        []photostore.EmailPartArtifactRecord
}

type EmailBodyPublication struct {
	EmailAttachmentID     string
	PartPath              string
	BodyRecipeFingerprint string
	RenditionAttachment   processingstore.RenditionAttachmentRecord
	RenditionHead         corestore.RenditionHeadRecord
}

func (s *People) EmailGenerationForSource(ctx context.Context, sourceSHA256 string, sourceSize int64, recipeFingerprint string) (_ photostore.EmailGenerationRecord, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return photostore.EmailGenerationRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT generation_id FROM email_generations WHERE source_sha256=$1 AND source_size=$2 AND recipe_fingerprint=$3`, sourceSHA256, sourceSize, recipeFingerprint).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return photostore.EmailGenerationRecord{}, corestore.ErrNotFound
	}
	if err != nil {
		return photostore.EmailGenerationRecord{}, err
	}
	g, _, err := photostore.LoadEmailGeneration(ctx, tx, id)
	return g, err
}

func (s *People) PublishEmailGeneration(ctx context.Context, p EmailPublication) (photostore.EmailMetadataView, error) {
	var result photostore.EmailMetadataView
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = s.PublishEmailGenerationTx(ctx, tx, p)
		return err
	})
	return result, err
}

func (s *People) PublishEmailGenerationTx(ctx context.Context, tx *sql.Tx, p EmailPublication) (photostore.EmailMetadataView, error) {
	e, checksum, err := document.DecodeEmailV1(p.CanonicalJSON)
	if err != nil {
		return photostore.EmailMetadataView{}, fmt.Errorf("%w: %w", processingstore.ErrEmailCorrupt, err)
	}
	id, err := document.EmailGenerationID(e, checksum)
	if err != nil {
		return photostore.EmailMetadataView{}, err
	}
	recipe, err := document.EmailRecipeFingerprint(e.Recipe)
	if err != nil {
		return photostore.EmailMetadataView{}, err
	}
	if len(p.Artifacts) != len(photostore.EmailArtifacts(e)) {
		return photostore.EmailMetadataView{}, fmt.Errorf("%w: part reference count", processingstore.ErrEmailCorrupt)
	}
	g := photostore.EmailGenerationRecord{ID: id, SourceSHA256: e.Source.SHA256, SourceSize: e.Source.Size, RecipeFingerprint: recipe, CanonicalJSON: bytes.Clone(p.CanonicalJSON), Checksum: checksum, CreatedAt: corestore.NowRFC3339(), Artifacts: slices.Clone(p.Artifacts)}
	photostore.SortEmailArtifacts(g.Artifacts)
	if _, err = photostore.ValidateEmailGeneration(g); err != nil {
		return photostore.EmailMetadataView{}, err
	}
	var view photostore.EmailMetadataView
	err = func() error {
		version, err := photostore.EmailVersion(ctx, tx, p.ContentVersionID)
		if err != nil {
			return err
		}
		if version.BlobHash != g.SourceSHA256 || version.Size != g.SourceSize {
			return fmt.Errorf("%w: email source differs from retained version", processingstore.ErrEmailCorrupt)
		}
		suppressed, err := photostore.EmailInventorySuppressed(ctx, tx, version)
		if err != nil {
			return err
		}
		if suppressed {
			return photostore.ErrEmailDerivativeSuppressed
		}
		if err = photostore.ValidateEmailBlobRefs(ctx, tx, g); err != nil {
			return err
		}
		var existing string
		err = tx.QueryRowContext(ctx, `SELECT generation_id FROM email_generations WHERE source_sha256=$1 AND source_size=$2 AND recipe_fingerprint=$3`, g.SourceSHA256, g.SourceSize, g.RecipeFingerprint).Scan(&existing)
		switch {
		case err == nil:
			stored, _, err := photostore.LoadEmailGeneration(ctx, tx, existing)
			if err != nil {
				return err
			}
			if stored.ID != g.ID || !bytes.Equal(stored.CanonicalJSON, g.CanonicalJSON) {
				return fmt.Errorf("%w: source and recipe already name different evidence", processingstore.ErrEmailCorrupt)
			}
			g = stored
		case errors.Is(err, sql.ErrNoRows):
			if _, err = tx.ExecContext(ctx, `INSERT INTO email_generations(generation_id,source_sha256,source_size,recipe_fingerprint,canonical_json,checksum,created_at) VALUES($1,$2,$3,$4,$5,$6,$7)`, g.ID, g.SourceSHA256, g.SourceSize, g.RecipeFingerprint, g.CanonicalJSON, g.Checksum, g.CreatedAt); err != nil {
				return err
			}
			for _, a := range g.Artifacts {
				if _, err = tx.ExecContext(ctx, `INSERT INTO email_part_artifacts(generation_id,part_path,role,blob_hash,size) VALUES($1,$2,$3,$4,$5)`, g.ID, a.PartPath, a.Role, a.BlobSHA256, a.Size); err != nil {
					return err
				}
			}
		default:
			return err
		}
		attachmentID, err := document.EmailAttachmentID(version.ID, g.ID)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO email_attachments(attachment_id,content_version_id,generation_id,attached_at) VALUES($1,$2,$3,$4) ON CONFLICT(content_version_id,generation_id) DO NOTHING`, attachmentID, version.ID, g.ID, corestore.NowRFC3339()); err != nil {
			return err
		}
		attachment, err := photostore.LoadEmailAttachment(ctx, tx, attachmentID)
		if err != nil {
			return err
		}
		// Re-selecting the same inventory leaves its valid body and timestamps alone.
		if _, err = processingstore.DeleteRenditionHeadsTx(ctx, tx, s.PostgresSchema != "", `attachment_id IN (
   SELECT b.rendition_attachment_id FROM email_body_results b JOIN email_attachments a ON a.attachment_id=b.email_attachment_id
   WHERE a.content_version_id=$1 AND a.attachment_id<>$2) AND NOT EXISTS (SELECT 1 FROM email_heads WHERE content_version_id=$3 AND attachment_id=$4)`, version.ID, attachment.ID, version.ID, attachment.ID); err != nil {
			return err
		}
		headResult, err := tx.ExecContext(ctx, `INSERT INTO email_heads(content_version_id,attachment_id,published_at) VALUES($1,$2,$3) ON CONFLICT(content_version_id) DO UPDATE SET attachment_id=excluded.attachment_id,published_at=excluded.published_at WHERE email_heads.attachment_id<>excluded.attachment_id`, version.ID, attachment.ID, attachment.AttachedAt)
		if err != nil {
			return err
		}
		changed, err := headResult.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 0 {
			if err := corestore.RecordProcessedTx(ctx, tx, version.ID, ""); err != nil {
				return err
			}
		}
		for _, a := range g.Artifacts {
			if _, err = tx.ExecContext(ctx, `DELETE FROM rendition_blob_staging WHERE blob_hash=$1`, a.BlobSHA256); err != nil {
				return err
			}
		}
		view, err = photostore.LoadEmailMetadataView(ctx, tx, version, g.ID)
		return err
	}()
	if err != nil {
		return photostore.EmailMetadataView{}, err
	}
	return view, nil
}

func (s *People) EmailMetadata(ctx context.Context, versionID string) (photostore.EmailMetadataView, error) {
	return s.emailMetadata(ctx, versionID, "")
}

func (s *People) EmailMetadataGeneration(ctx context.Context, versionID, generationID string) (photostore.EmailMetadataView, error) {
	if generationID == "" {
		return photostore.EmailMetadataView{}, corestore.ErrNotFound
	}
	return s.emailMetadata(ctx, versionID, generationID)
}

func (s *People) emailMetadata(ctx context.Context, versionID, generationID string) (_ photostore.EmailMetadataView, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return photostore.EmailMetadataView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	v, err := photostore.EmailVersion(ctx, tx, versionID)
	if err != nil {
		return photostore.EmailMetadataView{}, err
	}
	return photostore.LoadEmailMetadataView(ctx, tx, v, generationID)
}

func (s *People) EmailPart(ctx context.Context, versionID, generationID, partPath, role string) (EmailPartReceipt, error) {
	if err := document.ValidateEmailPartPath(partPath); err != nil {
		return EmailPartReceipt{}, ErrInvalidEmailPart
	}
	if role != "raw_headers" && role != "decoded_payload" && role != "body_utf8" {
		return EmailPartReceipt{}, ErrInvalidEmailPart
	}
	v, err := s.EmailMetadataGeneration(ctx, versionID, generationID)
	if err != nil {
		return EmailPartReceipt{}, err
	}
	if v.Evidence.Inventory == nil {
		return EmailPartReceipt{}, ErrEmailPartUnavailable
	}
	exists := false
	filename := ""
	for _, p := range v.Evidence.Inventory.Parts {
		if p.Path == partPath {
			exists = true
			filename = p.Filename.SafeName
			break
		}
	}
	if !exists {
		return EmailPartReceipt{}, corestore.ErrNotFound
	}
	if filename == "" {
		filename, err = document.SafeEmailFilename("", partPath)
		if err != nil {
			return EmailPartReceipt{}, fmt.Errorf("%w: fallback part filename: %w", processingstore.ErrEmailCorrupt, err)
		}
	}
	for _, a := range v.Generation.Artifacts {
		if a.PartPath == partPath && a.Role == role {
			return EmailPartReceipt{
				Version: v.Version, GenerationID: v.Generation.ID, AttachmentID: v.Attachment.ID,
				PartPath: a.PartPath, Role: a.Role, Filename: filename, BlobSHA256: a.BlobSHA256, Size: a.Size,
			}, nil
		}
	}
	return EmailPartReceipt{}, ErrEmailPartUnavailable
}

// MissingEmailTargetsAfter is keyed by immutable version occurrence, including
// inventories whose transient body publication has not yet completed.
func (s *People) MissingEmailTargetsAfter(
	ctx context.Context, recipeFingerprint, bodyProfileFingerprint, afterVersionID string, limit int,
) (_ []EmailTarget, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	if limit < 1 || limit > 100 {
		return nil, errors.New("email target page size must be between 1 and 100")
	}
	if err := processingstore.ValidateCatalogSHA256(recipeFingerprint, "email recipe"); err != nil {
		return nil, err
	}
	if err := processingstore.ValidateCatalogSHA256(bodyProfileFingerprint, "email body profile"); err != nil {
		return nil, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// Scan bounded pages so MIME normalization and suppression use the same Go
	// validators as publication without materializing the entire retained vault.
	result := []EmailTarget{}
	for len(result) < limit {
		versionIDs, err := s.readMissingEmailVersionIDsPage(ctx, tx, recipeFingerprint, afterVersionID)
		if err != nil {
			return nil, err
		}
		if len(versionIDs) == 0 {
			break
		}
		for _, versionID := range versionIDs {
			afterVersionID = versionID
			v, err := photostore.EmailVersion(ctx, tx, versionID)
			if err != nil {
				return nil, err
			}
			if !photostore.EmailMIME(v.MimeType) {
				continue
			}
			suppressed, err := photostore.EmailInventorySuppressed(ctx, tx, v)
			if err != nil {
				return nil, err
			}
			if suppressed {
				continue
			}
			selectedRecipe, err := selectedEmailRecipeFingerprint(ctx, tx, v.ID)
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return nil, err
			}
			if selectedRecipe == recipeFingerprint {
				suppressed, err = photostore.EmailBodyProfileSuppressed(ctx, tx, v, bodyProfileFingerprint)
				if err != nil {
					return nil, err
				}
				if suppressed {
					continue
				}
			}
			result = append(result, EmailTarget{Version: v})
			if len(result) == limit {
				break
			}
		}
	}
	return result, nil
}

func selectedEmailRecipeFingerprint(
	ctx context.Context, q corestore.MetadataQuerier, versionID string,
) (string, error) {
	var fingerprint string
	err := q.QueryRowContext(ctx, `SELECT g.recipe_fingerprint FROM email_heads h
		JOIN email_attachments a ON a.attachment_id=h.attachment_id
		JOIN email_generations g ON g.generation_id=a.generation_id
		WHERE h.content_version_id=$1`, versionID).Scan(&fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return "", corestore.ErrNotFound
	}
	return fingerprint, err
}

func (s *People) MissingEmailVersionIDsQuery() string {
	mime := "instr(lower(COALESCE(mime_type,'')),'message/rfc822')>0"
	if s.PostgresSchema != "" {
		mime = "strpos(lower(encode(COALESCE(mime_type,''),'escape')),'message/rfc822')>0"
	}
	return `SELECT version_id FROM content_versions
		WHERE version_id>$1
		AND ` + mime + `
		AND NOT EXISTS (
			SELECT 1 FROM email_heads h
			JOIN email_attachments a ON a.attachment_id=h.attachment_id
				AND a.content_version_id=content_versions.version_id
			JOIN email_generations g ON g.generation_id=a.generation_id
				AND g.recipe_fingerprint=$2
			JOIN email_body_results b ON b.email_attachment_id=a.attachment_id
			WHERE h.content_version_id=content_versions.version_id
			AND (b.state='unavailable' OR EXISTS (
				SELECT 1 FROM rendition_heads rh
				JOIN rendition_attachments ra ON ra.attachment_id=rh.attachment_id
				JOIN rendition_lexical_generation_builds gb ON gb.build_id=ra.build_id
				JOIN rendition_lexical_heads lh ON lh.generation_id=gb.generation_id
				WHERE rh.attachment_id=b.rendition_attachment_id
			))
		)
		ORDER BY version_id LIMIT 100`
}

func (s *People) readMissingEmailVersionIDsPage(
	ctx context.Context, q corestore.MetadataQuerier, recipeFingerprint, after string,
) (versionIDs []string, retErr error) {
	rows, err := q.QueryContext(ctx, s.MissingEmailVersionIDsQuery(), after, recipeFingerprint)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	for rows.Next() {
		var versionID string
		if err := rows.Scan(&versionID); err != nil {
			return nil, err
		}
		versionIDs = append(versionIDs, versionID)
	}
	return versionIDs, rows.Err()
}
