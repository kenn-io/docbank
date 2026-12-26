package docling

import (
	"errors"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/internal/providerutil"
)

// DocumentAdapterContract identifies the daemon's fixed document rendition policy.
const DocumentAdapterContract = "docbank-docling-document/v1"

// DocumentDescriptor returns the fixed document-format descriptor for the daemon.
// The existing client maps PDF page evidence and explicitly degrades other formats.
// Deployment addresses, credentials, and execution bounds are not portable identity.
func DocumentDescriptor(boundary document.RenditionTrustBoundary) (document.RenditionDescriptor, error) {
	if boundary != document.RenditionTrustOperatorNetwork && boundary != document.RenditionTrustHostedProvider {
		return document.RenditionDescriptor{}, errors.New("docling: document trust boundary must be operator_network or hosted_provider")
	}
	return document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: providerID, ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: providerutil.SHA256Hex([]byte(DocumentAdapterContract)), TrustBoundary: boundary,
		SupportedFormats: []document.RenditionFormatCapability{
			{MediaFamily: "pdf", MediaType: "application/pdf", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "word", MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "presentation", MediaType: "application/vnd.openxmlformats-officedocument.presentationml.presentation", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "spreadsheet", MediaType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "text", MediaType: "text/plain", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "text", MediaType: "text/markdown", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "image", MediaType: "image/png", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "image", MediaType: "image/jpeg", InputKind: document.RenditionInputOriginalFile},
		},
		ReturnsMarkdown: true, ReturnsStructured: true,
		ArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
	})
}

// OpenDocumentDescriptor adds Writer and Calc for deployments that accept both.
func OpenDocumentDescriptor(boundary document.RenditionTrustBoundary) (document.RenditionDescriptor, error) {
	descriptor, err := DocumentDescriptor(boundary)
	if err != nil {
		return document.RenditionDescriptor{}, err
	}
	descriptor.SupportedFormats = append(descriptor.SupportedFormats,
		document.RenditionFormatCapability{MediaFamily: "word", MediaType: "application/vnd.oasis.opendocument.text", InputKind: document.RenditionInputOriginalFile},
		document.RenditionFormatCapability{MediaFamily: "spreadsheet", MediaType: "application/vnd.oasis.opendocument.spreadsheet", InputKind: document.RenditionInputOriginalFile},
	)
	return document.NewRenditionDescriptor(descriptor)
}

const impressMediaType = "application/vnd.oasis.opendocument.presentation"

// ImpressDescriptor adds Impress to the Writer and Calc capabilities.
func ImpressDescriptor(boundary document.RenditionTrustBoundary) (document.RenditionDescriptor, error) {
	descriptor, err := OpenDocumentDescriptor(boundary)
	if err != nil {
		return document.RenditionDescriptor{}, err
	}
	descriptor.SupportedFormats = append(descriptor.SupportedFormats,
		document.RenditionFormatCapability{MediaFamily: "presentation", MediaType: impressMediaType, InputKind: document.RenditionInputOriginalFile},
	)
	return document.NewRenditionDescriptor(descriptor)
}

// DocumentDisclosureFingerprint binds the descriptor to its exact endpoint and
// deployment, using the same NUL-separated identity as the ASR runtime.
func DocumentDisclosureFingerprint(descriptor document.RenditionDescriptor, endpoint, deployment string) string {
	return providerutil.RenditionDisclosureFingerprint(DocumentAdapterContract, descriptor, endpoint, deployment)
}
