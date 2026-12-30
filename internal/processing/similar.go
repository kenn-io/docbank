package processing

import (
	"context"
	"errors"
	"slices"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/retrieval"
)

type SimilarRequest struct {
	Selector  Selector
	BindingID string
	Limit     int
	Fence     SourceFence
}

func (service *Service) FindSimilar(ctx context.Context, request SimilarRequest) (retrieval.SimilarReport, error) {
	if service.meaningOff {
		return retrieval.SimilarReport{}, ErrSemanticUnavailable
	}
	profile, ids, err := service.profileFence(request.Selector.Profile, request.Fence)
	if err != nil {
		return retrieval.SimilarReport{}, err
	}
	if !slices.Contains(ids, request.Selector.ContentVersionID) {
		return retrieval.SimilarReport{}, processingstore.ErrInvalidProcessingSourceFence
	}
	node, version, _, err := service.resolve(ctx, request.Selector)
	if err != nil {
		return retrieval.SimilarReport{}, err
	}
	binding, err := selectEmbeddingBinding(profile.portable, request.BindingID)
	if err != nil {
		return retrieval.SimilarReport{}, err
	}
	if request.BindingID == "" {
		binding, err = service.similarMediaBinding(ctx, profile, version.ID, binding)
		if err != nil {
			return retrieval.SimilarReport{}, err
		}
	}
	if request.Limit == 0 {
		request.Limit = DefaultSearchLimit
	}
	if request.Limit < 1 || request.Limit > MaxSearchLimit {
		return retrieval.SimilarReport{}, errors.New("similar search limit is invalid")
	}
	searcher, err := retrieval.NewSearcher(retrieval.SearcherConfig{Backend: service.catalog, Owner: "embedded-document-similarity", LeaseDuration: 5 * time.Minute})
	if err != nil {
		return retrieval.SimilarReport{}, err
	}
	return searcher.Similar(ctx, retrieval.SimilarQuery{Source: retrieval.DocumentIdentity{VaultID: service.catalog.VaultID(), NodeID: node.ID, ContentVersionID: version.ID},
		Limit: request.Limit, Scope: querystore.SearchOptions{ContentVersionIDs: ids, VectorSpaceID: profile.vectorSpaces[binding.Name]}, ProcessingProfileFingerprint: profile.record.Fingerprint, BindingID: binding.Name})
}

func (service *Service) similarMediaBinding(ctx context.Context, profile configuredProfile, versionID string, selected document.EmbeddingBindingV1) (document.EmbeddingBindingV1, error) {
	if len(profile.mediaFallbackBindings) == 0 {
		return selected, nil
	}
	requested := make([]processingstore.ProcessingCoverageBinding, 0, len(profile.portable.Embeddings))
	for _, binding := range profile.portable.Embeddings {
		requested = append(requested, processingstore.ProcessingCoverageBinding{BindingID: binding.Name, VectorSpaceID: profile.vectorSpaces[binding.Name], Required: binding.Activation == document.EmbeddingRequired})
	}
	coverage, err := service.catalog.ProcessingCoverage(ctx, processingstore.ProcessingCoverageScope{ContentVersionIDs: []string{versionID}, ProcessingProfileFingerprint: profile.record.Fingerprint, Bindings: requested})
	if err != nil {
		return selected, err
	}
	for _, item := range coverage.Embeddings {
		if item.Name == selected.Name && (item.Complete > 0 || item.PreviousGenerationServing > 0) {
			return selected, nil
		}
	}
	for _, item := range coverage.Embeddings {
		if item.Complete > 0 || item.PreviousGenerationServing > 0 {
			return selectEmbeddingBinding(profile.portable, item.Name)
		}
	}
	return selected, nil
}
