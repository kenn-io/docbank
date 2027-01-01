package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"slices"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

var ErrEmailPending = errors.New("email metadata is pending")

var ErrEmailNotSupported = errors.New("email source is not supported")

var ErrEmailDerivativeSuppressed = errors.New("email derivative was purged")

type EmailPartArtifactRecord struct {
	PartPath   string
	Role       string
	BlobSHA256 string
	Size       int64
}

type EmailGenerationRecord struct {
	ID                string
	SourceSHA256      string
	SourceSize        int64
	RecipeFingerprint string
	CanonicalJSON     []byte
	Checksum          string
	CreatedAt         string
	Artifacts         []EmailPartArtifactRecord
}

type EmailAttachmentRecord struct {
	ID               string
	ContentVersionID string
	GenerationID     string
	AttachedAt       string
}

type EmailBodySearch struct {
	State                 string
	RenditionBuildID      *string
	RenditionAttachmentID *string
	Reason                *string
}

type EmailMetadataView struct {
	Version     corestore.ContentVersion
	Generation  EmailGenerationRecord
	Attachment  EmailAttachmentRecord
	PublishedAt string
	Evidence    document.EmailV1
	BodySearch  EmailBodySearch
}

func EmailArtifacts(e document.EmailV1) []EmailPartArtifactRecord {
	refs := []EmailPartArtifactRecord{}
	if e.Inventory != nil {
		for _, p := range e.Inventory.Parts {
			for _, r := range []*document.EmailArtifactRefV1{p.HeaderBlock, p.Payload, p.BodyUTF8} {
				if r != nil {
					refs = append(refs, EmailPartArtifactRecord{p.Path, string(r.Role), r.SHA256, r.Size})
				}
			}
		}
	}
	SortEmailArtifacts(refs)
	return refs
}

func SortEmailArtifacts(refs []EmailPartArtifactRecord) {
	slices.SortFunc(refs, func(a, b EmailPartArtifactRecord) int {
		if c := strings.Compare(a.PartPath, b.PartPath); c != 0 {
			return c
		}
		return strings.Compare(a.Role, b.Role)
	})
}

// ValidateEmailGeneration validates immutable bytes and their complete typed
// reference set. Reads, publication, and portable metadata share this gate.
func ValidateEmailGeneration(g EmailGenerationRecord) (document.EmailV1, error) {
	e, checksum, err := document.DecodeEmailV1(g.CanonicalJSON)
	if err != nil {
		return e, fmt.Errorf("%w: %w", processingstore.ErrEmailCorrupt, err)
	}
	id, err := document.EmailGenerationID(e, checksum)
	if err != nil {
		return e, err
	}
	recipe, err := document.EmailRecipeFingerprint(e.Recipe)
	if err != nil {
		return e, err
	}
	if g.ID != id || g.Checksum != checksum || g.RecipeFingerprint != recipe || g.SourceSHA256 != e.Source.SHA256 || g.SourceSize != e.Source.Size {
		return e, fmt.Errorf("%w: generation identity differs from canonical evidence", processingstore.ErrEmailCorrupt)
	}
	if err := corestore.CheckMetadataTime("email created_at", g.CreatedAt); err != nil {
		return e, fmt.Errorf("%w: %w", processingstore.ErrEmailCorrupt, err)
	}
	expected := EmailArtifacts(e)
	if len(g.Artifacts) != len(expected) {
		return e, fmt.Errorf("%w: part reference count", processingstore.ErrEmailCorrupt)
	}
	actual := slices.Clone(g.Artifacts)
	SortEmailArtifacts(actual)
	if !slices.Equal(actual, expected) {
		return e, fmt.Errorf("%w: part artifact references differ from canonical evidence", processingstore.ErrEmailCorrupt)
	}
	return e, nil
}

func ValidateEmailBlobRefs(ctx context.Context, q corestore.MetadataQuerier, g EmailGenerationRecord) error {
	for _, a := range g.Artifacts {
		var size int64
		err := q.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash=$1`, a.BlobSHA256).Scan(&size)
		if err != nil {
			return fmt.Errorf("%w: part blob: %w", processingstore.ErrEmailCorrupt, err)
		}
		if size != a.Size {
			return fmt.Errorf("%w: part blob size mismatch", processingstore.ErrEmailCorrupt)
		}
	}
	return nil
}

func LoadEmailGeneration(ctx context.Context, q corestore.MetadataQuerier, id string) (EmailGenerationRecord, document.EmailV1, error) {
	var g EmailGenerationRecord
	err := q.QueryRowContext(ctx, `SELECT generation_id,source_sha256,source_size,recipe_fingerprint,canonical_json,checksum,created_at FROM email_generations WHERE generation_id=$1`, id).Scan(&g.ID, &g.SourceSHA256, &g.SourceSize, &g.RecipeFingerprint, &g.CanonicalJSON, &g.Checksum, &g.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return g, document.EmailV1{}, corestore.ErrNotFound
	}
	if err != nil {
		return g, document.EmailV1{}, err
	}
	rows, err := q.QueryContext(ctx, `SELECT part_path,role,blob_hash,size FROM email_part_artifacts WHERE generation_id=$1 ORDER BY part_path,role`, id)
	if err != nil {
		return g, document.EmailV1{}, err
	}
	defer func() { _ = rows.Close() }()
	g.Artifacts = []EmailPartArtifactRecord{}
	for rows.Next() {
		var a EmailPartArtifactRecord
		if err = rows.Scan(&a.PartPath, &a.Role, &a.BlobSHA256, &a.Size); err != nil {
			break
		}
		g.Artifacts = append(g.Artifacts, a)
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		return g, document.EmailV1{}, err
	}
	e, err := ValidateEmailGeneration(g)
	if err != nil {
		return g, e, err
	}
	return g, e, ValidateEmailBlobRefs(ctx, q, g)
}

func LoadEmailAttachment(ctx context.Context, q corestore.MetadataQuerier, id string) (EmailAttachmentRecord, error) {
	var a EmailAttachmentRecord
	err := q.QueryRowContext(ctx, `SELECT attachment_id,content_version_id,generation_id,attached_at FROM email_attachments WHERE attachment_id=$1`, id).Scan(&a.ID, &a.ContentVersionID, &a.GenerationID, &a.AttachedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return a, corestore.ErrNotFound
	}
	if err != nil {
		return a, err
	}
	want, err := document.EmailAttachmentID(a.ContentVersionID, a.GenerationID)
	if err != nil || want != a.ID {
		return a, fmt.Errorf("%w: attachment identity", processingstore.ErrEmailCorrupt)
	}
	return a, corestore.CheckMetadataTime("email attached_at", a.AttachedAt)
}

func EmailVersion(ctx context.Context, q corestore.MetadataQuerier, id string) (corestore.ContentVersion, error) {
	return corestore.ScanContentVersion(q.QueryRowContext(ctx, `SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=$1`, id))
}

func LoadEmailMetadataView(ctx context.Context, q corestore.MetadataQuerier, v corestore.ContentVersion, generationID string) (EmailMetadataView, error) {
	view := EmailMetadataView{Version: v, BodySearch: EmailBodySearch{State: "pending"}}
	suppressed, err := EmailInventorySuppressed(ctx, q, v)
	if err != nil {
		return view, err
	}
	if suppressed {
		return view, ErrEmailDerivativeSuppressed
	}
	var id string
	if generationID == "" {
		err = q.QueryRowContext(ctx, `SELECT attachment_id FROM email_heads WHERE content_version_id=$1`, v.ID).Scan(&id)
	} else {
		err = q.QueryRowContext(ctx, `SELECT attachment_id FROM email_attachments WHERE content_version_id=$1 AND generation_id=$2`, v.ID, generationID).Scan(&id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		if generationID != "" {
			return view, corestore.ErrNotFound
		}
		if EmailMIME(v.MimeType) {
			return view, ErrEmailPending
		}
		return view, ErrEmailNotSupported
	}
	if err != nil {
		return view, err
	}
	view.Attachment, err = LoadEmailAttachment(ctx, q, id)
	if err != nil {
		return view, err
	}
	if view.Attachment.ContentVersionID != v.ID {
		return view, fmt.Errorf("%w: cross-version head", processingstore.ErrEmailCorrupt)
	}
	view.Generation, view.Evidence, err = LoadEmailGeneration(ctx, q, view.Attachment.GenerationID)
	if err != nil {
		return view, err
	}
	if view.Generation.SourceSHA256 != v.BlobHash || view.Generation.SourceSize != v.Size {
		return view, fmt.Errorf("%w: cross-source attachment", processingstore.ErrEmailCorrupt)
	}
	view.PublishedAt = view.Attachment.AttachedAt
	view.BodySearch, err = emailBodySearch(ctx, q, view)
	return view, err
}

func EmailMIME(value string) bool {
	media, _, err := mime.ParseMediaType(value)
	return err == nil && strings.EqualFold(media, "message/rfc822")
}
