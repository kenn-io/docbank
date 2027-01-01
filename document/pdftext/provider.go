// Package pdftext extracts a PDF's existing text layer with embedded PDFium.
package pdftext

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/internal/formatdetect"
	"go.kenn.io/docbank/document/internal/providerutil"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/pdfproduction"
	"go.kenn.io/docbank/internal/recordtime"
)

// AdapterContract selects this provider in a daemon rendition profile.
const AdapterContract = "docbank-pdftext-rendition/v1"
const provider = providerutil.Provider("pdftext")

// Profile fixes the source byte and page limits in the provider identity.
type Profile struct {
	MaxDocumentBytes int64
	MaxPages         int64
}

// Provider extracts verified PDF text without a separate executable or network.
type Provider struct {
	descriptor document.RenditionDescriptor
	profile    Profile
	readPages  func(context.Context, []byte, int, int64, int, func(pdfproduction.PDFTextPage) (int, error)) error
}

// New constructs a provider with immutable admission and extraction limits.
func New(profile Profile) (*Provider, error) {
	if profile.MaxDocumentBytes < 1 || profile.MaxDocumentBytes > formatdetect.MaxDocumentBytes || profile.MaxPages < 1 || profile.MaxPages > 100_000 {
		return nil, errors.New("pdftext: invalid byte or page limit")
	}
	identity := pdfproduction.PDFTextPolicy + "\x00" + formatdetect.DetectionImplementationID + "\x00" + strconv.FormatInt(profile.MaxDocumentBytes, 10) + "\x00" + strconv.FormatInt(profile.MaxPages, 10)
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: document.PDFTextProviderID, ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: providerutil.SHA256Hex([]byte(identity)), TrustBoundary: document.RenditionTrustLocalProcess,
		SupportedFormats:  []document.RenditionFormatCapability{{MediaFamily: "pdf", MediaType: "application/pdf", InputKind: document.RenditionInputOriginalFile}},
		ReturnsStructured: true, ArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
	})
	if err != nil {
		return nil, err
	}
	return &Provider{descriptor: descriptor, profile: profile, readPages: pdfproduction.ReadPDFTextPages}, nil
}

// Descriptor returns a defensive copy of the provider identity.
func (p *Provider) Descriptor() document.RenditionDescriptor {
	if p == nil {
		return document.RenditionDescriptor{}
	}
	return providerutil.CloneDescriptor(p.descriptor)
}

// PDFPasswords enables inspection of encrypted PDFs for this provider.
func (p *Provider) PDFPasswords() ([]string, bool, error) {
	return []string{}, true, nil
}

// Render verifies one authorized upload and records present and omitted pages.
func (p *Provider) Render(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization) (document.RenditionResult, error) {
	if p == nil {
		return document.RenditionResult{}, errors.New("pdftext: provider is required")
	}
	metadata := upload.Metadata()
	if metadata.ByteLength < 1 || metadata.ByteLength > p.profile.MaxDocumentBytes {
		return document.RenditionResult{}, rejected("PDF exceeds byte limit")
	}
	operation, err := providerutil.NewOperation(ctx, provider, authorization.ExpiresAt, 0)
	if err != nil {
		return document.RenditionResult{}, err
	}
	defer operation.Cancel()
	ctx = operation.Context()
	started := recordtime.Now().UTC()
	data, err := operation.ReadUpload(upload)
	if err != nil {
		return document.RenditionResult{}, err
	}
	data, uploadSHA256, err := providerutil.DecryptUpload(ctx, provider, upload, data, p.profile.MaxDocumentBytes)
	if err != nil {
		return document.RenditionResult{}, err
	}
	pages, err := p.pageCount(ctx, data)
	if err != nil {
		if operationErr := operation.Check(); operationErr != nil {
			return document.RenditionResult{}, operationErr
		}
		return document.RenditionResult{}, provider.Classified(document.RenditionErrorUnsupportedInput, "PDF is malformed or unsupported", err)
	}
	if pages > p.profile.MaxPages {
		return document.RenditionResult{}, rejected("PDF exceeds page limit")
	}
	evidence := document.SourceEvidenceV1{ContractVersion: document.SourceEvidenceContractV1, Family: "pdf", UnitKind: document.EvidenceUnitPage, Completeness: document.EvidenceComplete}
	remaining := authorization.MaxTotalResultBytes
	resultBudget := int64(authorization.MaxTotalResultBytes)
	index := 0
	visit := func(page pdfproduction.PDFTextPage) (int, error) {
		if int64(page.Pages) != pages {
			return 0, rejected("PDF page counts disagree")
		}
		locator := document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: int64(index + 1), End: int64(index + 1)}
		var observation any
		reason := ""
		if page.Characters == 0 {
			reason = "no_text_layer"
		} else if strings.TrimSpace(page.Text) == "" {
			reason = "no_readable_text"
		}
		if reason != "" {
			evidence.Completeness = document.EvidencePartial
			evidence.Omissions = append(evidence.Omissions, document.SourceEvidenceOmissionV1{Kind: document.EvidenceOmissionUnit, Reason: reason, Locator: &locator})
			observation = evidence.Omissions[len(evidence.Omissions)-1]
		} else {
			text := document.LiteralMarkdown(strings.TrimRight(strings.TrimLeft(page.Text, "\r\n"), " \t\r\n"))
			if len(text) > remaining {
				return 0, rejected("PDF text exceeds output limit")
			}
			remaining -= len(text)
			evidence.Units = append(evidence.Units, document.SourceEvidenceUnitV1{Order: len(evidence.Units), Text: text, Locator: locator})
			observation = evidence.Units[len(evidence.Units)-1]
		}
		size, exceeded, err := canonical.BoundedSize(observation, resultBudget)
		if err != nil || exceeded {
			return 0, rejected("PDF evidence exceeds output limit")
		}
		resultBudget -= size
		index++
		return min(remaining, 4_000_000), nil
	}
	for index < int(pages) {
		err := p.readPages(ctx, data, index, p.profile.MaxPages, min(remaining, 4_000_000), visit)
		if err != nil {
			if operationErr := operation.Check(); operationErr != nil {
				return document.RenditionResult{}, operationErr
			}
			if refusal, ok := errors.AsType[*document.RenditionProviderError](err); ok {
				return document.RenditionResult{}, refusal
			}
			code := document.RenditionErrorPolicyRejected
			if _, ok := errors.AsType[*pdfproduction.RSSLimitError](err); ok || errors.Is(err, context.DeadlineExceeded) {
				code = document.RenditionErrorCapacity
			}
			return document.RenditionResult{}, provider.Classified(code, "extract PDF text", err)
		}
	}
	receipt, err := providerutil.NewReceipt(provider, providerutil.Receipt{Descriptor: p.descriptor, Authorization: authorization, SourceSHA256: metadata.SHA256, UploadSHA256: uploadSHA256,
		OperationID: "pdftext-" + authorization.RenditionRequestFingerprint, StartedAt: started, CompletedAt: recordtime.Now().UTC(),
		Usage: document.RenditionUsage{Requests: 1, InputBytes: int64(len(data)), OutputBytes: int64(authorization.MaxTotalResultBytes - remaining), Units: pages},
	})
	if err != nil {
		return document.RenditionResult{}, err
	}
	result := document.RenditionResult{Evidence: evidence, Receipt: receipt}
	if err := operation.Check(); err != nil {
		return document.RenditionResult{}, err
	}
	return result, nil
}

func rejected(message string) error {
	return provider.Classified(document.RenditionErrorPolicyRejected, message, nil)
}

var _ document.RenditionProvider = (*Provider)(nil)

func (p *Provider) pageCount(ctx context.Context, data []byte) (int64, error) {
	measurements, err := formatdetect.InspectPDF(ctx, data, formatdetect.PDFLimits{TextOnly: true, MaxExpandedBytes: p.profile.MaxDocumentBytes, MaxEntryBytes: p.profile.MaxDocumentBytes, MaxEntries: 100_000})
	if err != nil {
		return 0, err
	}
	return measurements.Pages, nil
}
