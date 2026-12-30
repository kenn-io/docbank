package photostore

import (
	"context"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

type EmailPDFReceipt = document.EmailPDFReceiptV1

func ValidateEmailPDFPublication(ctx context.Context, q corestore.MetadataQuerier, a processingstore.RenditionAttachmentRecord, b processingstore.RenditionBuildRecord) (*EmailPDFReceipt, error) {
	binding, err := processingstore.EmailPDFBinding(a.Profile)
	if err != nil {
		return nil, err
	}
	o, err := processingstore.ValidateEmailPDFBuild(b)
	if err != nil {
		return nil, err
	}
	if binding == nil {
		if o != nil {
			return nil, processingstore.ErrEmailCorrupt
		}
		return nil, nil //nolint:nilnil // Non-PDF rendition attachments intentionally have no typed PDF receipt.
	}
	if o == nil {
		return nil, processingstore.ErrEmailCorrupt
	}
	v, err := EmailVersion(ctx, q, a.ContentVersionID)
	if err != nil {
		return nil, err
	}
	e, err := LoadEmailMetadataView(ctx, q, v, binding.GenerationID)
	if err != nil {
		return nil, err
	}
	path, body := EmailSelectedBody(e.Evidence)
	if path == nil || body == nil || *path != o.BodyPath || body.SHA256 != o.BodySHA256 || body.Size != o.BodySize || e.Generation.Checksum != binding.GenerationChecksum || v.BlobHash != b.SourceSHA256 {
		return nil, processingstore.ErrEmailCorrupt
	}
	return &EmailPDFReceipt{Source: document.EmailDocumentIdentity{NodeID: v.NodeID, VersionID: v.ID, SHA256: v.BlobHash, Size: v.Size}, AttachmentID: a.ID, BuildID: b.ID, ProfileFingerprint: a.Profile.Fingerprint, Binding: *binding, Output: *o}, nil
}
