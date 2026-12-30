package processing

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

var ErrWatchEmbeddingsUnavailable = errors.New("profile has no watch-routed rendition chunk embeddings")

// RenditionConsentState reports live consent for only the profile's rendition
// stage. Admission checks the grant again when saving the durable job.
func (service *Service) RenditionConsentState(ctx context.Context, name string) (string, error) {
	profile, err := service.mediaProcessingProfile(name)
	if err != nil {
		return "", err
	}
	_, err = service.catalog.AuthorizeProviderOperation(ctx, service.renditionConsentRequest(profile))
	return processingConsentState(err)
}

// AdmitImportedRendition queues the exact imported version as automatic work.
// Missing consent and unsupported sources leave the committed import alone.
// The watch embedding lane handles text chunks after the rendition publishes.
func (service *Service) AdmitImportedRendition(ctx context.Context, node corestore.Node, name string) (err error) {
	defer func() {
		state, consentErr := processingConsentState(err)
		if consentErr == nil && state != "active" || errors.Is(err, ErrSourceIneligible) ||
			errors.Is(err, processingstore.ErrRenditionJobStaleAuthority) || errors.Is(err, corestore.ErrNotFound) {
			err = nil
		}
	}()
	profile, err := service.mediaProcessingProfile(name)
	if err != nil {
		return err
	}
	if _, err := service.catalog.AuthorizeProviderOperation(ctx, service.renditionConsentRequest(profile)); err != nil {
		return err
	}
	version, err := service.catalog.ContentVersionByID(ctx, node.CurrentVersionID)
	if err != nil {
		return err
	}
	_, _, err = service.enqueueRendition(ctx, node, version, profile, service.renditionConsentRequest(profile), "")
	return err
}

// WatchEmbeddings embeds only text chunks of rendered files that one of the
// watches imported and routes to this profile. Listing and execution require
// the separate watch embedding consent.
func (service *Service) WatchEmbeddings(name string, watches []config.WatchConfig, coveredByLocalText bool) *LocalTextSetup {
	profile := service.profiles[name]
	if service.meaningOff || profile.portable.Rendition == nil || !slices.ContainsFunc(profile.portable.Embeddings, isChunkEmbedding) {
		return nil
	}
	routed := make(map[string]config.WatchConfig)
	for _, watch := range watches {
		// ProcessingProfileFor ignores the family map when a single profile is set.
		if watch.Profile == name || watch.Profile == "" && slices.Contains(slices.Collect(maps.Values(watch.Profiles)), name) {
			routed[watch.Name] = watch
		}
	}
	if len(routed) == 0 {
		return nil
	}
	return &LocalTextSetup{Service: service, Selected: name, rendered: true, lane: "watch-embeddings:" + name,
		watches: routed, coveredByLocalText: coveredByLocalText}
}

func isChunkEmbedding(binding document.EmbeddingBindingV1) bool {
	return binding.InputKind == document.EmbeddingInputRenditionChunk
}

func (service *Service) canGrantWatchEmbeddingConsent(profile configuredProfile) bool {
	_, ok := service.watchEmbeddingProfiles[profile.record.Fingerprint]
	return ok
}

func watchEmbeddingConsentFingerprint(planFingerprint string) string {
	return processingstore.LengthPrefixedSHA256("docbank/watch-embedding-consent-plan/v1", planFingerprint)
}

func embeddingConsentRequest(profile configuredProfile, binding document.EmbeddingBindingV1,
	principal, scope string, watch bool,
) processingstore.ProviderOperationAuthorizationRequest {
	inputClass := string(binding.InputKind)
	if watch {
		inputClass = processingstore.WatchRenditionChunkInputClass
	}
	return processingstore.ProviderOperationAuthorizationRequest{
		Principal: principal, Scope: scope, ProfileFingerprint: profile.record.Fingerprint,
		DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{inputClass},
		RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
}

func (service *Service) watchEmbeddingConsentRequests(profile configuredProfile) []processingstore.ProviderOperationAuthorizationRequest {
	var requests []processingstore.ProviderOperationAuthorizationRequest
	for _, binding := range profile.portable.Embeddings {
		if isChunkEmbedding(binding) {
			requests = append(requests, embeddingConsentRequest(profile, binding, service.principal, service.scope, true))
		}
	}
	return requests
}

func (service *Service) grantWatchEmbeddingConsent(ctx context.Context, profile configuredProfile, expiresAt *time.Time) error {
	return service.gate.MutateContext(ctx, func() error {
		_, err := service.catalog.GrantConsentSet(ctx, processingConsentGrants(service.watchEmbeddingConsentRequests(profile), expiresAt))
		return err
	})
}

func (service *Service) authorizeWatchEmbeddings(ctx context.Context, profile configuredProfile) (string, error) {
	var grantID string
	for _, request := range service.watchEmbeddingConsentRequests(profile) {
		var admitted processingstore.ProviderOperationAuthorization
		var err error
		if grantID == "" {
			admitted, err = service.catalog.AuthorizeProviderOperation(ctx, request)
			grantID = admitted.GrantID
		} else {
			_, err = service.catalog.AuthorizeProviderOperationFromConsentSet(ctx, grantID, request)
		}
		if err != nil {
			return "", err
		}
	}
	return grantID, nil
}

func (service *Service) embedPublishedRendition(ctx context.Context, selector Selector, options processingRunOptions) ([]string, error) {
	_, version, profile, err := service.resolve(ctx, selector)
	if err != nil {
		return nil, err
	}
	// Use the watch consent set and the published head's exact attachment.
	grantID, err := service.authorizeWatchEmbeddings(ctx, profile)
	if err != nil {
		return nil, err
	}
	options.watchChunks = true
	return service.runEmbeddings(ctx, version, profile, service.principal, service.scope, grantID, nil, options)
}
