package processing

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/retrieval"
)

type photoAssetLookup func(context.Context, []int64, bool) (map[int64]string, error)

// SearchPhotos selects asset ranks for the existing owner-bound snapshot path.
func (service *Service) SearchPhotos(ctx context.Context, request photostore.PhotoBrowseRequest) (photostore.PhotoRanking, error) {
	return service.searchPhotosWithAssetLookup(ctx, request, service.catalog.PhotoAssetIDsForNodes)
}

func (service *Service) searchPhotosWithAssetLookup(ctx context.Context, request photostore.PhotoBrowseRequest, lookup photoAssetLookup) (photostore.PhotoRanking, error) {
	result := photostore.PhotoRanking{RequestedMode: request.Query.Mode, ActualMode: query.ModeLexical}
	fallback := func(reason string) (photostore.PhotoRanking, error) {
		result.FallbackReason = reason
		return result, nil
	}
	if request.Query.Mode == query.ModeLexical {
		return result, nil
	}
	if service.meaningOff {
		return fallback("provider_unavailable")
	}
	semanticText, scope, supported := photoSemanticScope(request.Query)
	if !supported {
		return fallback("unsupported_query")
	}
	reason := "provider_unavailable"
	names := slices.Sorted(maps.Keys(service.profiles))
	for _, name := range names {
		profile := service.profiles[name]
		for _, binding := range profile.portable.Embeddings {
			provider := profile.embedders[binding.Name]
			_, hasFloor := profile.embeddingSimilarityFloors[binding.Name]
			if binding.InputKind != document.EmbeddingInputImage || provider == nil || !provider.Descriptor().SupportsTextQuery || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				continue
			}
			if !hasFloor {
				if reason == "provider_unavailable" {
					reason = "similarity_floor_unset"
				}
				continue
			}
			if name == config.LocalPhotosProfile && service.startPhotoSetup != nil {
				if state := service.startPhotoSetup(ctx); state != "" {
					return fallback(state)
				}
			}
			selected, err := service.searchPhotoBinding(ctx, request, semanticText, scope, profile, binding, provider, name == config.LocalPhotosProfile, lookup)
			if err == nil && selected.FallbackReason == "provider_unavailable" && name == config.LocalPhotosProfile && service.photoSetupStatus != nil {
				switch state := service.photoSetupStatus(); state {
				case "models_starting", "models_downloading":
					selected.FallbackReason = state
				}
			}
			if err != nil || selected.FallbackReason == "" || selected.FallbackReason == "unsupported_query" {
				return selected, err
			}
			if reason == "provider_unavailable" {
				reason = selected.FallbackReason
			}
		}
	}
	return fallback(reason)
}

func (service *Service) searchPhotoBinding(ctx context.Context, request photostore.PhotoBrowseRequest, semanticText string, scope query.Query, profile configuredProfile, binding document.EmbeddingBindingV1, provider document.EmbeddingProvider, local bool, lookup photoAssetLookup) (photostore.PhotoRanking, error) {
	result := photostore.PhotoRanking{RequestedMode: request.Query.Mode, ActualMode: query.ModeLexical}
	fallback := func(reason string) (photostore.PhotoRanking, error) {
		result.FallbackReason = reason
		return result, nil
	}
	available, err := service.catalog.VectorIndexAvailable(ctx)
	if err != nil {
		return result, err
	}
	if !available {
		return fallback("index_unavailable")
	}
	_, fence, err := service.catalog.BeginProviderEgress(ctx, processingstore.ProviderOperationAuthorizationRequest{Principal: service.principal, Scope: service.scope, ProfileFingerprint: profile.record.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{"query_text"}, RetainedArtifactClasses: []string{}})
	if err != nil {
		if isEmbeddingConsentFailure(err) {
			return fallback("consent_required")
		}
		return result, err
	}
	descriptor := provider.Descriptor()
	authorization := document.EmbeddingAuthorization{ProviderID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint, PolicyFingerprint: descriptor.PolicyFingerprint, MaxBatchItems: 1, MaxInputBytes: binding.MaxInputBytes, MaxResponseBytes: binding.MaxResponseBytes}
	searcher, err := retrieval.NewSearcher(retrieval.SearcherConfig{Backend: service.catalog, Encoders: service.embeddings, Owner: "photo-search", LeaseDuration: time.Minute})
	if err != nil {
		fence.Close()
		return result, err
	}
	semanticRequest := request
	semanticRequest.Query = scope
	semanticRequest.Query.Filters.CollapseDuplicates = false
	floor := profile.embeddingSimilarityFloors[binding.Name]
	report, err := searcher.Search(fence.ProviderContext(ctx), retrieval.Query{Text: semanticText, Mode: retrieval.Mode(request.Query.Mode), Limit: 1000, LexicalLimit: 1000, VectorLimit: 1000, MinVectorScore: &floor, ProcessingProfileFingerprint: profile.record.Fingerprint, BindingID: binding.Name, Authorization: authorization, Scope: querystore.SearchOptions{PhotoScope: &semanticRequest, PhotoLexicalQuery: &request.Query, VectorSpaceID: profile.vectorSpaces[binding.Name], EmbeddingDescriptor: &descriptor}})
	fence.Close()
	if err != nil {
		if isEmbeddingConsentFailure(err) {
			return fallback("consent_required")
		}
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
			return result, err
		}
		if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, processingstore.ErrVectorIndexUnavailable) || errors.Is(err, processingstore.ErrVectorIndexBackendUnavailable) || errors.Is(err, processingstore.ErrVectorIndexSourceStale) {
			if local {
				count, countErr := service.catalog.PhotoSearchScopeCount(ctx, querystore.SearchOptions{PhotoScope: &semanticRequest})
				if countErr != nil {
					return result, countErr
				}
				if count == 0 {
					if request.Query.Mode == "semantic" {
						result.ActualMode = "semantic"
					}
					return result, nil
				}
				return fallback("index_building")
			}
			return fallback("index_unavailable")
		}
		if _, ok := errors.AsType[*query.ExpressionError](err); ok {
			return fallback("unsupported_query")
		}
		slog.WarnContext(ctx, "photo search fell back to metadata", "profile", profile.record.Fingerprint, "binding", binding.Name, "error", err)
		return fallback("provider_unavailable")
	}
	result.ActualMode, result.Truncated = string(report.ActualMode), report.Truncated
	result.CoverageIncomplete = report.Coverage.State == retrieval.CoverageIncomplete
	if local && report.Coverage.ScopedDocuments > 0 && report.Coverage.CompleteDocuments == 0 {
		result.ActualMode = query.ModeLexical
		return fallback("index_building")
	}
	result.Members, err = photoRankingMembers(ctx, report, request.Query.Filters.CollapseDuplicates, lookup)
	if err != nil {
		return result, err
	}
	return result, nil
}

func photoRankingMembers(ctx context.Context, report retrieval.Report, collapseDuplicates bool, lookup photoAssetLookup) ([]photostore.SnapshotMember, error) {
	nodeIDs := make([]int64, len(report.Results))
	for i, hit := range report.Results {
		nodeIDs[i] = hit.Document.NodeID
	}
	assetIDs, err := lookup(ctx, nodeIDs, collapseDuplicates)
	if err != nil {
		return nil, err
	}
	members := make([]photostore.SnapshotMember, 0, len(report.Results))
	for _, hit := range report.Results {
		assetID, found := assetIDs[hit.Document.NodeID]
		if !found {
			continue
		}
		members = append(members, photostore.SnapshotMember{AssetID: assetID, NodeID: hit.Document.NodeID, ContentVersionID: hit.Document.ContentVersionID})
	}
	return members, nil
}

func photoSemanticScope(value query.Query) (string, query.Query, bool) {
	expression, err := query.ParseExpression(value.Text, value.Syntax)
	if err != nil {
		return "", value, false
	}
	var text, filters []string
	var visit func(*query.Expression) bool
	visit = func(node *query.Expression) bool {
		switch {
		case node.Kind == query.ExpressionAll:
			return true
		case node.Kind == query.ExpressionAnd:
			for _, child := range node.Children {
				if !visit(child) {
					return false
				}
			}
			return true
		case node.Kind == query.ExpressionField || node.Kind == query.ExpressionTerm && node.Value == "pick" && !node.Prefix:
			filters = append(filters, value.Text[node.Start:node.End])
			return true
		case node.Kind == query.ExpressionTerm || node.Kind == query.ExpressionPhrase:
			text = append(text, node.Value)
			return true
		default:
			return false
		}
	}
	if !visit(expression) || len(text) == 0 {
		return "", value, false
	}
	value.Mode, value.Text, value.Syntax = query.ModeLexical, strings.Join(filters, " AND\n"), "advanced"
	value.Sort = query.Sort{Field: "name", Direction: "asc"}
	return strings.Join(text, " "), value, true
}
