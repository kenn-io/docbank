// Package mhtml extracts the root page of a saved web archive in process.
package mhtml

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/internal/mhtmlparse"
	"go.kenn.io/docbank/document/internal/providerutil"
	"go.kenn.io/docbank/internal/recordtime"
)

const (
	AdapterContract = "docbank-mhtml-rendition/v1"
	provider        = providerutil.Provider("mhtml")
	maxSectionBytes = 1 << 20
	// Bump for changes to admission, decoding, budgets or text normalization.
	policyVersion = "mhtml/v1:root-html5-or-xhtml;depth-8;16MiB-page;static-body;section;LF-NFC"
)

// Profile limits the original upload and the decoded root page.
type Profile struct {
	MaxDocumentBytes int64
	// SplitSections keeps long pages searchable. Leave it off for single-unit readers.
	SplitSections bool
}

func (p Profile) policyFingerprint() string {
	identity := policyVersion + "\x00" + strconv.FormatInt(p.MaxDocumentBytes, 10)
	if p.SplitSections {
		identity += "\x00sections:" + strconv.Itoa(maxSectionBytes)
	}
	return providerutil.SHA256Hex([]byte(identity))
}

// Provider emits sections from the root page and skips other resources.
type Provider struct {
	descriptor document.RenditionDescriptor
	profile    Profile
}

func New(profile Profile) (*Provider, error) {
	if profile.MaxDocumentBytes < 1 || profile.MaxDocumentBytes > mhtmlparse.MaxDocumentBytes {
		return nil, fmt.Errorf("mhtml: max document bytes must be between 1 and %d", mhtmlparse.MaxDocumentBytes)
	}
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: document.MHTMLProviderID, ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: profile.policyFingerprint(), TrustBoundary: document.RenditionTrustLocalProcess,
		SupportedFormats:  []document.RenditionFormatCapability{{MediaFamily: "text", MediaType: mhtmlparse.MediaType, InputKind: document.RenditionInputOriginalFile}},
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
	archive, err := mhtmlparse.Parse(ctx, data, mhtmlparse.Limits{
		MaxDepth: mhtmlparse.MaxDepth, MaxPageBytes: p.profile.MaxDocumentBytes,
	})
	if err != nil {
		if errors.Is(err, mhtmlparse.ErrNotArchive) || errors.Is(err, mhtmlparse.ErrMalformed) || ctx.Err() != nil {
			return document.RenditionResult{}, unsupported(ctx)
		}
		return document.RenditionResult{}, rejected("MHTML archive exceeds its limits")
	}
	text, err := document.RenditionMarkdownFromHTML(ctx, archive.HTML, archive.XHTML, authorization.MaxTotalResultBytes)
	if errors.Is(err, document.ErrRenditionXHTMLBudget) || len(text) > authorization.MaxTotalResultBytes {
		return document.RenditionResult{}, rejected("MHTML normalization exceeds its limits")
	}
	if err != nil || text == "" || ctx.Err() != nil {
		return document.RenditionResult{}, unsupported(ctx)
	}
	evidence := document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Family: "text", UnitKind: document.EvidenceUnitSection, Completeness: document.EvidenceComplete,
		Units: p.pageSections(text),
	}
	receipt, err := providerutil.NewReceipt(provider, providerutil.Receipt{
		Descriptor: p.descriptor, Authorization: authorization, SourceSHA256: metadata.SHA256,
		OperationID: "mhtml-" + authorization.RenditionRequestFingerprint, StartedAt: started, CompletedAt: recordtime.Now().UTC(),
		Usage: document.RenditionUsage{Requests: 1, InputBytes: metadata.ByteLength, OutputBytes: int64(len(text)), Units: int64(len(evidence.Units))},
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

// pageSections cuts long text between lines, or else words, because a rendition
// keeps only the start of an oversized section.
func (p *Provider) pageSections(text string) []document.SourceEvidenceUnitV1 {
	var units []document.SourceEvidenceUnitV1
	for text != "" {
		end := len(text)
		if p.profile.SplitSections && end > maxSectionBytes {
			head := text[:maxSectionBytes]
			if end = strings.LastIndexByte(head, '\n'); end <= 0 {
				end = strings.LastIndexByte(head, ' ')
			}
			if end <= 0 {
				end = maxSectionBytes
				for !utf8.RuneStart(text[end]) {
					end--
				}
			}
		}
		units = append(units, document.SourceEvidenceUnitV1{Order: len(units), Text: text[:end], Locator: document.SourceEvidenceLocatorV1{
			Kind: document.EvidenceLocatorSection, IndexOrigin: document.EvidenceIndexOriginNone,
		}})
		text = strings.TrimLeft(text[end:], "\n")
	}
	return units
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
