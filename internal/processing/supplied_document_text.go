package processing

import (
	"context"
	"encoding/json/v2"
	"errors"
	"mime"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

const SuppliedDocumentProfileName = "supplied-text"
const MaxSuppliedDocumentBytes = 1_000_000

var ErrInvalidSuppliedText = errors.New("supply nonblank plain text up to 1,000,000 bytes and a valid provider name for a PDF or image")

// Keep one active attachment per version, independent of the text and its author.
var documentTextBinding = renditionBytesSHA256([]byte("docbank-supplied-document-text/v1"))

func documentTextProfile(mediaType string, source packageSuppliedSource) (*plaintext.SuppliedTextProvider, document.ProcessingProfileV1, error) {
	family := suppliedTextNativeFormat(mediaType)
	if family != "pdf" && family != "image" {
		return nil, document.ProcessingProfileV1{}, ErrInvalidSuppliedText
	}
	provider, err := plaintext.NewSuppliedTextProvider(plaintext.SuppliedTextProfile{
		NativeFormat: document.RenditionFormatCapability{MediaFamily: family, MediaType: mediaType, InputKind: document.RenditionInputOriginalFile},
		Source:       source, SourceBinding: documentTextBinding, MaxDocumentChars: packageSuppliedTextMaxBytes,
	})
	if err != nil {
		return nil, document.ProcessingProfileV1{}, err
	}
	profile := packageSuppliedTextProfile(provider.Descriptor(), documentTextBinding)
	profile.Rendition.Name = SuppliedDocumentProfileName
	profile.Rendition.AdapterContract = "docbank-supplied-document-text/v1"
	profile.EvidenceLexical.MaxSegmentRunes = 1 << 20
	profile.EvidenceLexical.LexicalSegmenterFingerprint = renditionBytesSHA256([]byte("supplied-text-rune1048576-v1"))
	return provider, profile, nil
}

func SuppliedDocumentFingerprint(mimeType string) (string, error) {
	mediaType, _, _ := mime.ParseMediaType(mimeType)
	_, profile, err := documentTextProfile(mediaType, packageSuppliedSource{})
	if errors.Is(err, ErrInvalidSuppliedText) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	record, err := pdfProfileRecord(profile)
	return record.Fingerprint, err
}

func (s *Service) SupplyDocumentText(ctx context.Context, versionID, providerName, text string) (string, error) {
	version, err := s.catalog.ContentVersionByID(ctx, versionID)
	if err != nil {
		return "", err
	}
	if len(text) > MaxSuppliedDocumentBytes || strings.TrimSpace(text) == "" {
		return "", ErrInvalidSuppliedText
	}
	mediaType, _, _ := mime.ParseMediaType(version.MimeType)
	source := packageSuppliedSource{provider: providerName, digest: version.BlobHash, text: literalBlock(text)}
	provider, profile, err := documentTextProfile(mediaType, source)
	if err != nil {
		return "", err
	}
	if utf8.RuneCountInString(source.text) > profile.EvidenceLexical.MaxSegmentRunes {
		return "", ErrInvalidSuppliedText
	}
	record, err := pdfProfileRecord(profile)
	if err != nil {
		return "", err
	}
	for range 3 {
		published, err := publishPackageSuppliedText(ctx, s.catalog, s.blobs, provider, profile, record, version, suppliedTextNativeFormat(mediaType), mediaType, documentTextBinding, true)
		if !errors.Is(err, photostore.ErrLexicalGenerationStale) {
			return published.AttachmentID, err
		}
	}
	return "", photostore.ErrLexicalGenerationStale
}

func (s *Service) SuppliedDocumentProvider(ctx context.Context, build processingstore.RenditionBuildRecord) (string, error) {
	for _, artifact := range build.Artifacts {
		if artifact.Role != string(document.EvidenceArtifactStructured) {
			continue
		}
		if artifact.BlobHash != artifact.Checksum || artifact.Size < 1 || artifact.Size > packageSuppliedTextMaxBytes+1024 {
			break
		}
		raw, err := s.readRenditionArtifact(ctx, artifact, "cannot read supplied text")
		if err != nil {
			return "", err
		}
		var identity struct {
			Provider string `json:"provider"`
			Contract string `json:"contract_version"`
		}
		if json.Unmarshal(raw, &identity) == nil && identity.Contract == "supplied-text/v1" && identity.Provider != "" {
			return identity.Provider, nil
		}
		break
	}
	return "", errors.New("invalid supplied text artifact")
}
