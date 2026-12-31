// Package mhtml extracts the root page of a saved web archive in process.
package mhtml

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/internal/formatdetect"
	"go.kenn.io/docbank/document/internal/mhtmlparse"
	"go.kenn.io/docbank/document/internal/providerutil"
	"go.kenn.io/docbank/internal/recordtime"
)

const (
	AdapterContract = "docbank-mhtml-rendition/v1"
	provider        = providerutil.Provider("mhtml")
	// Bump for changes to admission, decoding, budgets or text normalization.
	policyVersion = "mhtml/v1:root-html;1000-parts;depth-8;16MiB-part;expanded=input-limit;static-body;section;LF-NFC"
)

// Profile limits the original upload and the sum of all decoded parts.
type Profile struct {
	MaxDocumentBytes int64
}

// Provider emits one section for the root page, regardless of resource count.
type Provider struct {
	descriptor document.RenditionDescriptor
	profile    Profile
}

func New(profile Profile) (*Provider, error) {
	if profile.MaxDocumentBytes < 1 || profile.MaxDocumentBytes > mhtmlparse.MaxDocumentBytes {
		return nil, fmt.Errorf("mhtml: max document bytes must be between 1 and %d", mhtmlparse.MaxDocumentBytes)
	}
	identity := policyVersion + "\x00" + formatdetect.MHTMLDetectionImplementationID + "\x00" + strconv.FormatInt(profile.MaxDocumentBytes, 10)
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: "mhtml.in-process-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: providerutil.SHA256Hex([]byte(identity)), TrustBoundary: document.RenditionTrustLocalProcess,
		SupportedFormats:  []document.RenditionFormatCapability{{MediaFamily: "web", MediaType: mhtmlparse.MediaType, InputKind: document.RenditionInputOriginalFile}},
		ReturnsStructured: true, ArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
	})
	if err != nil {
		return nil, fmt.Errorf("mhtml: descriptor: %w", err)
	}
	return &Provider{descriptor: descriptor, profile: profile}, nil
}

func (p *Provider) Descriptor() document.RenditionDescriptor {
	if p == nil {
		return document.RenditionDescriptor{}
	}
	return providerutil.CloneDescriptor(p.descriptor)
}

func (p *Provider) Render(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization) (document.RenditionResult, error) {
	if p == nil {
		return document.RenditionResult{}, errors.New("mhtml: provider is required")
	}
	metadata := upload.Metadata()
	if metadata.ByteLength <= 0 || metadata.ByteLength > p.profile.MaxDocumentBytes {
		return document.RenditionResult{}, rejected("input exceeds the MHTML byte limit")
	}
	started := recordtime.Now().UTC()
	data, err := providerutil.ReadAuthorizedUpload(ctx, upload, metadata, string(provider))
	if err != nil {
		return document.RenditionResult{}, err
	}
	if _, err := formatdetect.DetectFormatContext(ctx, bytes.NewReader(data), int64(len(data)), mhtmlparse.MediaType); err != nil {
		return document.RenditionResult{}, unsupported(ctx)
	}
	archive, err := mhtmlparse.Parse(ctx, data, mhtmlparse.Limits{
		MaxParts: mhtmlparse.MaxParts, MaxDepth: mhtmlparse.MaxDepth,
		MaxPartBytes: mhtmlparse.MaxPartBytes, MaxExpandedBytes: p.profile.MaxDocumentBytes,
	})
	if err != nil {
		if errors.Is(err, mhtmlparse.ErrMalformed) || ctx.Err() != nil {
			return document.RenditionResult{}, unsupported(ctx)
		}
		return document.RenditionResult{}, rejected("MHTML archive exceeds its limits")
	}
	text, err := document.RenditionMarkdownFromHTML(ctx, archive.HTML, archive.XHTML, authorization.MaxTotalResultBytes)
	if errors.Is(err, document.ErrRenditionXHTMLBudget) || len(text) > authorization.MaxTotalResultBytes {
		return document.RenditionResult{}, rejected("MHTML normalization exceeds its limits")
	}
	if err != nil || ctx.Err() != nil {
		return document.RenditionResult{}, unsupported(ctx)
	}
	evidence := document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Family: "web", UnitKind: document.EvidenceUnitSection, Completeness: document.EvidenceComplete,
		Units: []document.SourceEvidenceUnitV1{{Text: text, Locator: document.SourceEvidenceLocatorV1{
			Kind: document.EvidenceLocatorSection, IndexOrigin: document.EvidenceIndexOriginNone,
		}}},
	}
	var warnings []string
	if archive.External {
		warnings = []string{"external_references_ignored"}
	}
	receipt, err := providerutil.NewReceipt(provider, providerutil.Receipt{
		Descriptor: p.descriptor, Authorization: authorization, SourceSHA256: metadata.SHA256,
		OperationID: "mhtml-" + authorization.RenditionRequestFingerprint, StartedAt: started, CompletedAt: recordtime.Now().UTC(),
		Usage:    document.RenditionUsage{Requests: 1, InputBytes: metadata.ByteLength, OutputBytes: int64(len(text)), Units: 1},
		Warnings: warnings,
	})
	if err != nil {
		return document.RenditionResult{}, err
	}
	result := document.RenditionResult{Evidence: evidence, Receipt: receipt}
	if err := document.ValidateRenditionResult(p.descriptor, authorization, result); err != nil {
		return document.RenditionResult{}, rejected("MHTML result exceeds its authorization")
	}
	return result, nil
}

func rejected(message string) error {
	return provider.Classified(document.RenditionErrorPolicyRejected, message, nil)
}

func unsupported(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return provider.Canceled(err)
	}
	return provider.Classified(document.RenditionErrorUnsupportedInput, "MHTML archive is malformed or unsupported", nil)
}

var _ document.RenditionProvider = (*Provider)(nil)
