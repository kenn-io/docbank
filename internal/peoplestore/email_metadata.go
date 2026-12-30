package peoplestore

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

type metadataEmailGeneration struct {
	Type              string `json:"type"`
	GenerationID      string `json:"generation_id" db:"generation_id"`
	SourceSHA256      string `json:"source_sha256" db:"source_sha256"`
	SourceSize        int64  `json:"source_size" db:"source_size"`
	RecipeFingerprint string `json:"recipe_fingerprint" db:"recipe_fingerprint"`
	CanonicalJSON     []byte `json:"canonical_json" format:"byte" db:"canonical_json"`
	Checksum          string `json:"checksum" db:"checksum"`
	CreatedAt         string `json:"created_at" db:"created_at"`
}

type metadataEmailPartArtifact struct {
	Type         string `json:"type"`
	GenerationID string `json:"generation_id" db:"generation_id"`
	PartPath     string `json:"part_path" db:"part_path"`
	Role         string `json:"role" db:"role"`
	BlobHash     string `json:"blob_hash" db:"blob_hash"`
	Size         int64  `json:"size" db:"size"`
}

type metadataEmailAttachment struct {
	Type             string `json:"type"`
	AttachmentID     string `json:"attachment_id" db:"attachment_id"`
	ContentVersionID string `json:"content_version_id" db:"content_version_id"`
	GenerationID     string `json:"generation_id" db:"generation_id"`
	AttachedAt       string `json:"attached_at" db:"attached_at"`
}

type metadataEmailHead struct {
	Type             string `json:"type"`
	ContentVersionID string `json:"content_version_id" db:"content_version_id"`
	AttachmentID     string `json:"attachment_id" db:"attachment_id"`
	PublishedAt      string `json:"published_at" db:"published_at"`
}

var emailHeadMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataEmailHead]{
	Record: metadataEmailHead{Type: "email_head"}, Table: "email_heads", Suffix: "ORDER BY content_version_id"})

// EmailMetadataTables exports the email records in dependency order. None of
// them is validated per row; ValidateEmailMetadataState checks the graph.
var EmailMetadataTables = []corestore.MetadataRecordCodec{
	corestore.NewMetadataTable(corestore.MetadataTable[metadataEmailGeneration]{Record: metadataEmailGeneration{Type: "email_generation"},
		Table: "email_generations", Suffix: "ORDER BY generation_id"}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataEmailPartArtifact]{Record: metadataEmailPartArtifact{Type: "email_part_artifact"},
		Table: "email_part_artifacts", Suffix: "ORDER BY generation_id,part_path,role"}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataEmailAttachment]{Record: metadataEmailAttachment{Type: "email_attachment"},
		Table: "email_attachments", Suffix: "ORDER BY attachment_id"}),
	emailHeadMetadata,
	corestore.NewMetadataTable(corestore.MetadataTable[photostore.MetadataEmailBodyResult]{Record: photostore.MetadataEmailBodyResult{Type: "email_body_result"},
		Table: "email_body_results", Suffix: "ORDER BY email_attachment_id"}),
}

// ValidateEmailMetadataState: Validate the entire graph after import and before export, including historical
// attachments and body results that are no longer selected for serving.
func ValidateEmailMetadataState(ctx context.Context, q corestore.MetadataQuerier) error {
	// Attached generations are validated with their attachments below.
	ids, err := processingstore.LoadProcessingMetadataIDs(ctx, q, "email authority", `SELECT generation_id FROM email_generations g WHERE NOT EXISTS(SELECT 1 FROM email_attachments a WHERE a.generation_id=g.generation_id) ORDER BY generation_id`)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, _, err := photostore.LoadEmailGeneration(ctx, q, id); err != nil {
			return err
		}
	}
	ids, err = processingstore.LoadProcessingMetadataIDs(ctx, q, "email authority", `SELECT attachment_id FROM email_attachments ORDER BY attachment_id`)
	if err != nil {
		return err
	}
	for _, id := range ids {
		a, err := photostore.LoadEmailAttachment(ctx, q, id)
		if err != nil {
			return err
		}
		v, err := photostore.EmailVersion(ctx, q, a.ContentVersionID)
		if err != nil {
			return err
		}
		g, e, err := photostore.LoadEmailGeneration(ctx, q, a.GenerationID)
		if err != nil {
			return err
		}
		if v.BlobHash != g.SourceSHA256 || v.Size != g.SourceSize {
			return fmt.Errorf("%w: attachment source", processingstore.ErrEmailCorrupt)
		}
		suppressed, err := photostore.EmailInventorySuppressed(ctx, q, v)
		if err != nil {
			return err
		}
		if suppressed {
			return fmt.Errorf("%w: suppressed email inventory retained", processingstore.ErrEmailCorrupt)
		}
		if err := photostore.ValidateEmailBodyResult(ctx, q, photostore.EmailMetadataView{Version: v, Generation: g, Attachment: a, Evidence: e}); err != nil {
			return err
		}
	}
	var heads []metadataEmailHead
	if err := emailHeadMetadata.Export(ctx, q, func(value any) error {
		h, ok := value.(metadataEmailHead)
		if !ok {
			return errors.New("invalid email head validator input")
		}
		heads = append(heads, h)
		return nil
	}); err != nil {
		return err
	}
	for _, h := range heads {
		a, err := photostore.LoadEmailAttachment(ctx, q, h.AttachmentID)
		if err != nil {
			return err
		}
		if a.ContentVersionID != h.ContentVersionID || a.AttachedAt != h.PublishedAt {
			return fmt.Errorf("%w: email head identity or observation", processingstore.ErrEmailCorrupt)
		}
		if err := corestore.CheckMetadataTime("email published_at", h.PublishedAt); err != nil {
			return err
		}
	}
	return nil
}
