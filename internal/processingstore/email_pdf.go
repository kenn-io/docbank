package processingstore

import (
	"encoding/json/v2"

	"go.kenn.io/docbank/document"
)

func EmailPDFBinding(p ProcessingProfileRecord) (*document.EmailPDFBindingV1, error) {
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(p.CanonicalProfile, &profile, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	if profile.Rendition == nil {
		return nil, nil //nolint:nilnil // Profiles without this optional typed binding are not PDF renditions.
	}
	return profile.Rendition.EmailPDF, nil
}

func ValidateEmailPDFBuild(b RenditionBuildRecord) (*document.EmailPDFOutputV1, error) {
	var pdf *RenditionArtifactRecord
	for i := range b.Artifacts {
		if b.Artifacts[i].Role == string(document.EvidenceArtifactPDF) {
			if pdf != nil {
				return nil, ErrEmailCorrupt
			}
			pdf = &b.Artifacts[i]
		}
	}
	if pdf == nil {
		return nil, nil //nolint:nilnil // Other rendition types deliberately have no PDF output.
	}
	var receipt document.RenditionReceipt
	if err := json.Unmarshal(b.ProviderReceipt, &receipt, json.RejectUnknownMembers(true)); err != nil {
		return nil, ErrEmailCorrupt
	}
	o := receipt.EmailPDF
	if receipt.ProviderID != document.EmailPDFContract || receipt.SourceSHA256 != b.SourceSHA256 || receipt.RenditionRequestFingerprint != b.RenditionRequestFingerprint || o == nil || o.PDFSHA256 != pdf.BlobHash || o.PDFSize != pdf.Size || o.PDFSize < 1 || o.PDFSize > 256<<20 || o.Pages < 1 || o.Pages > 1000 || o.BodySize < 1 || o.BodySize > 16<<20 || b.Completeness != document.EvidenceDegradedProvenance || b.PartialSuccess || b.Truncated {
		return nil, ErrEmailCorrupt
	}
	if err := document.ValidateEmailPartPath(o.BodyPath); err != nil {
		return nil, ErrEmailCorrupt
	}
	if err := ValidateCatalogSHA256(o.BodySHA256, "email PDF body hash"); err != nil {
		return nil, err
	}
	return o, nil
}
