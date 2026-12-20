package config

import "go.kenn.io/docbank/document"

const (
	LocalPhotosProfile       = "docbank.local-photos"
	LocalPhotosModel         = document.LocalPhotoModel
	LocalPhotosModelID       = document.LocalPhotoModel + "@" + document.LocalPhotoRevision
	LocalPhotosMinSimilarity = 0.051066
)

// LocalPhotos supplies the built-in image search recipe.
func LocalPhotos() (document.ProcessingProfileV1, document.EmbeddingDescriptor, error) {
	cfg, err := Default().WithLocalText("nomic-embed-text")
	if err != nil {
		return document.ProcessingProfileV1{}, document.EmbeddingDescriptor{}, err
	}
	base, err := cfg.ProcessingProfile(LocalTextProfile)
	if err != nil {
		return document.ProcessingProfileV1{}, document.EmbeddingDescriptor{}, err
	}
	compatibility := "photo/" + localTextFingerprint(LocalPhotosModelID)
	input, err := document.NewModelInputContract(document.ModelInputContractConfig{Profile: document.ModelInputProfileCustom, CompatibilityID: compatibility, Document: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "{{content}}"}, Query: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "search_query: {{content}}"}})
	if err != nil {
		return document.ProcessingProfileV1{}, document.EmbeddingDescriptor{}, err
	}
	d, err := document.NewEmbeddingDescriptor(document.EmbeddingDescriptor{ID: "local-photo", ContractVersion: document.EmbeddingProviderContractVersion, PolicyFingerprint: localTextFingerprint("photos-local"), TrustBoundary: document.EmbeddingTrustLocalProcess, Model: LocalPhotosModel, ModelRevision: document.LocalPhotoRevision, Dimension: 768, Metric: document.VectorMetricCosine, Normalization: "unit_length", ScalarEncoding: "float32", DocumentFormatter: "jpeg/v1", QueryFormatter: "nomic-query/v1", InputKinds: []document.EmbeddingInputKind{document.EmbeddingInputImage}, CompatibilityID: compatibility, SupportsTextQuery: true, ModelInput: input, SupportedRequestModes: []document.ModelInputMode{document.ModelInputModeText}})
	if err != nil {
		return document.ProcessingProfileV1{}, d, err
	}
	p := base.Document
	p.Rendition = nil
	p.RetentionDisclosure.RetainSanitizedMarkdown = false
	p.Embeddings = []document.EmbeddingBindingV1{{Name: "local-photos", Activation: document.EmbeddingOptional, AuthorizationFingerprint: localTextFingerprint("photos-authorization"), DisclosureFingerprint: localTextFingerprint("photos-disclosure"), CredentialBinding: "credential:local-photos", Descriptor: document.ProviderDescriptorV1{ID: d.ID, Fingerprint: d.Fingerprint}, CompatibilityID: d.CompatibilityID, Dimensions: d.Dimension, DocumentFormatter: d.DocumentFormatter, QueryFormatter: d.QueryFormatter, Model: d.Model, ModelInput: input, Metric: d.Metric, Normalization: d.Normalization, ScalarEncoding: d.ScalarEncoding, InputKind: document.EmbeddingInputImage, MaxBatchItems: 8, MaxInputBytes: 8 << 20, MaxResponseBytes: 1 << 20, TrustBoundary: string(d.TrustBoundary)}} //nolint:gosec // Anonymous local model identity.
	p.RetentionDisclosure.ConsentFingerprint = localTextFingerprint("photos-consent")
	_, _, err = document.CanonicalProfile(p)
	return p, d, err
}
