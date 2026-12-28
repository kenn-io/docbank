package processing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

const mediaPlanTokenDomain = "media-acquisition-plan/v1\x00" //nolint:gosec // HMAC domain separator, not a credential.

var (
	ErrMediaCapabilityUnavailable = errors.New("media acquisition capability is unavailable")
	ErrMediaPlanInvalid           = errors.New("media acquisition plan is invalid")
	ErrMediaPlanExpired           = errors.New("media acquisition plan has expired")
)

// MediaOriginPolicy is a local, versioned recognition and disclosure policy.
// It contains no credential values or private reference material.
type MediaOriginPolicy struct {
	OriginID, Provider, ResolverFingerprint, IdentityFingerprint, DisclosureFingerprint string
	InputClasses, RetainedClasses                                                       []string
	ReferencePrefixes                                                                   []string
	ExactOrigin                                                                         string                                  `json:",omitzero"`
	CredentialBinding                                                                   string                                  `json:",omitzero"`
	RecognizePath                                                                       func(escapedPath string) (string, bool) `json:"-"`
	AcquisitionAvailable                                                                bool
}

type MediaOrigin struct {
	OriginID, Provider, AdapterContract, DeploymentRevision, ProbeState string
	AcquisitionAvailable                                                bool
	ProbedAt                                                            time.Time
}

type MediaOriginEvidence struct {
	AdapterContract, DeploymentRevision, ProbeState string
}

type MediaOriginProbe func(context.Context) (MediaOriginEvidence, error)

type MediaAcquisitionPlan struct {
	PlanToken, PlanFingerprint, OriginID, Provider, GrantState string
	InputClasses, RetainedClasses                              []string
}

type mediaAcquisitionClaim struct {
	Version, Principal, IncarnationID, OriginID, Provider string
	ReferenceSHA256, ConfigurationFingerprint             string
	ProfileFingerprint, DisclosureFingerprint             string
	InputClasses, RetainedClasses                         []string
	IssuedAt, ExpiresAt                                   string
}

func (service *Service) MediaOrigins() ([]MediaOrigin, error) {
	if service == nil || len(service.mediaOrigins) == 0 {
		return nil, ErrMediaCapabilityUnavailable
	}
	service.mediaOriginMu.Lock()
	defer service.mediaOriginMu.Unlock()
	result := make([]MediaOrigin, 0, len(service.mediaOrigins))
	for id, policy := range service.mediaOrigins {
		origin := MediaOrigin{OriginID: id, Provider: policy.Provider,
			AcquisitionAvailable: policy.AcquisitionAvailable}
		if probe, ok := service.mediaOriginProbes[id]; ok && probe != nil {
			if observation, observed := service.mediaOriginEvidence[id]; observed {
				origin.AdapterContract = observation.Evidence.AdapterContract
				origin.DeploymentRevision = observation.Evidence.DeploymentRevision
				origin.ProbeState = observation.Evidence.ProbeState
				origin.ProbedAt = observation.ProbedAt
			} else {
				origin.ProbeState = "pending"
			}
		}
		result = append(result, origin)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].OriginID < result[j].OriginID })
	return result, nil
}

// ProbeMediaOrigins runs each configured probe and retains its bounded result.
func (service *Service) ProbeMediaOrigins(ctx context.Context) error {
	if service == nil {
		return ErrMediaCapabilityUnavailable
	}
	ids := make([]string, 0, len(service.mediaOriginProbes))
	for id := range service.mediaOriginProbes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		evidence, err := service.mediaOriginProbes[id](ctx)
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		if err != nil && evidence.ProbeState == "" {
			evidence.ProbeState = "provider_unavailable"
		}
		service.mediaOriginMu.Lock()
		service.mediaOriginEvidence[id] = mediaOriginObservation{Evidence: evidence, ProbedAt: service.clock().UTC()}
		service.mediaOriginMu.Unlock()
	}
	return nil
}

// PlanMediaAcquisition recognizes a private reference locally. The signed
// token contains only its digest and sanitized current policy identities.
func (service *Service) PlanMediaAcquisition(
	ctx context.Context, request RemoteRecordingRequest,
) (MediaAcquisitionPlan, error) {
	if service == nil || len(service.mediaOrigins) == 0 {
		return MediaAcquisitionPlan{}, ErrMediaCapabilityUnavailable
	}
	if request.ReferenceURL == "" || len(request.ReferenceURL) > 8192 || len(request.CanonicalURL) > 8192 {
		return MediaAcquisitionPlan{}, ErrMediaPlanInvalid
	}
	policy, _, ok := service.recognizeMediaOrigin(request.ReferenceURL, request.ProviderHint)
	if !ok || !policy.AcquisitionAvailable {
		return MediaAcquisitionPlan{}, ErrMediaCapabilityUnavailable
	}
	configuration, err := mediaOriginFingerprint(policy)
	if err != nil {
		return MediaAcquisitionPlan{}, err
	}
	incarnation, err := service.catalog.CurrentProcessingIncarnation(ctx)
	if err != nil {
		return MediaAcquisitionPlan{}, err
	}
	now := service.clock().UTC()
	referenceDigest := sha256.Sum256([]byte(request.ReferenceURL))
	referenceSHA256 := hex.EncodeToString(referenceDigest[:])
	consentProfileFingerprint := processingstore.LengthPrefixedSHA256(
		"docbank/media-acquisition-consent/v1", configuration, referenceSHA256)
	claim := mediaAcquisitionClaim{Version: "v1", Principal: service.principal,
		IncarnationID: incarnation.ID, OriginID: policy.OriginID, Provider: policy.Provider,
		ReferenceSHA256: referenceSHA256, ConfigurationFingerprint: configuration,
		ProfileFingerprint: consentProfileFingerprint, DisclosureFingerprint: policy.DisclosureFingerprint,
		InputClasses: slices.Clone(policy.InputClasses), RetainedClasses: slices.Clone(policy.RetainedClasses),
		IssuedAt: now.Format(timestampForm), ExpiresAt: now.Add(15 * time.Minute).Format(timestampForm)}
	body, err := canonical.Marshal(claim)
	if err != nil {
		return MediaAcquisitionPlan{}, err
	}
	token, err := signMediaToken(service.mediaTokenKey, body)
	if err != nil {
		return MediaAcquisitionPlan{}, err
	}
	planDigest := sha256.Sum256(body)
	grantState := "required"
	_, authErr := service.catalog.AuthorizeProviderOperation(ctx, mediaAcquisitionAuthorization(service, claim, nil))
	if authErr == nil {
		grantState = "granted"
	} else if !errors.Is(authErr, processingstore.ErrProcessingConsentRequired) &&
		!errors.Is(authErr, processingstore.ErrProcessingConsentExpired) &&
		!errors.Is(authErr, processingstore.ErrProcessingConsentRevoked) {
		return MediaAcquisitionPlan{}, authErr
	}
	return MediaAcquisitionPlan{PlanToken: token, PlanFingerprint: hex.EncodeToString(planDigest[:]),
		OriginID: policy.OriginID, Provider: policy.Provider, InputClasses: slices.Clone(policy.InputClasses),
		RetainedClasses: slices.Clone(policy.RetainedClasses), GrantState: grantState}, nil
}

func (service *Service) GrantMediaAcquisition(
	ctx context.Context, operationID, token string, expiresAt *time.Time,
) (processingstore.MediaConsentReceipt, error) {
	if service == nil {
		return processingstore.MediaConsentReceipt{}, ErrMediaCapabilityUnavailable
	}
	expiresRaw := ""
	if expiresAt != nil {
		expiresRaw = expiresAt.UTC().Format(timestampForm)
	}
	requestIdentity, err := canonical.Marshal(struct {
		PlanToken, ExpiresAt string
	}{token, expiresRaw})
	if err != nil {
		return processingstore.MediaConsentReceipt{}, err
	}
	requestDigest := sha256.Sum256(requestIdentity)
	op := processingstore.MediaOperation{ID: operationID, Principal: service.principal,
		Verb: "grant_media_acquisition", RequestSHA256: hex.EncodeToString(requestDigest[:])}
	if replay, replayErr := service.catalog.MediaOperationReceipt(ctx, op); replayErr == nil {
		return canonical.Decode[processingstore.MediaConsentReceipt]([]byte(replay))
	} else if !errors.Is(replayErr, corestore.ErrNotFound) {
		return processingstore.MediaConsentReceipt{}, replayErr
	}
	if expiresAt != nil && !service.clock().UTC().Before(expiresAt.UTC()) {
		return processingstore.MediaConsentReceipt{}, ErrInvalidConsentExpiry
	}
	claim, policy, err := service.verifyCurrentMediaPlan(ctx, token)
	if err != nil {
		return processingstore.MediaConsentReceipt{}, err
	}
	return service.catalog.GrantMediaAcquisitionConsent(ctx, op, policy.OriginID, processingstore.ProcessingConsentGrantRequest{
		Principal: service.principal, Scope: mediaAcquisitionScope(policy.OriginID),
		ProfileFingerprint: claim.ProfileFingerprint, DisclosureFingerprint: claim.DisclosureFingerprint,
		InputClasses: claim.InputClasses, RetainedArtifactClasses: claim.RetainedClasses, ExpiresAt: expiresAt,
	})
}

func (service *Service) RevokeMediaAcquisition(
	ctx context.Context, operationID, originID string,
) (processingstore.MediaConsentReceipt, error) {
	if service == nil {
		return processingstore.MediaConsentReceipt{}, ErrMediaCapabilityUnavailable
	}
	digest := sha256.Sum256([]byte(originID))
	op := processingstore.MediaOperation{ID: operationID, Principal: service.principal,
		Verb: "revoke_media_acquisition", RequestSHA256: hex.EncodeToString(digest[:])}
	if replay, replayErr := service.catalog.MediaOperationReceipt(ctx, op); replayErr == nil {
		return canonical.Decode[processingstore.MediaConsentReceipt]([]byte(replay))
	} else if !errors.Is(replayErr, corestore.ErrNotFound) {
		return processingstore.MediaConsentReceipt{}, replayErr
	}
	if len(service.mediaOrigins) == 0 {
		return processingstore.MediaConsentReceipt{}, ErrMediaCapabilityUnavailable
	}
	policy, ok := service.mediaOrigins[originID]
	if !ok || policy.OriginID != originID {
		return processingstore.MediaConsentReceipt{}, ErrMediaCapabilityUnavailable
	}
	return service.catalog.RevokeMediaAcquisitionConsent(ctx, op, originID, processingstore.ProcessingConsentRevocationRequest{
		Principal: service.principal, Scope: mediaAcquisitionScope(originID),
	})
}

func (service *Service) verifyCurrentMediaPlan(
	ctx context.Context, token string,
) (mediaAcquisitionClaim, MediaOriginPolicy, error) {
	if service == nil || len(service.mediaOrigins) == 0 {
		return mediaAcquisitionClaim{}, MediaOriginPolicy{}, ErrMediaCapabilityUnavailable
	}
	body, err := verifyMediaToken(service.mediaTokenKey, token)
	if err != nil {
		return mediaAcquisitionClaim{}, MediaOriginPolicy{}, ErrMediaPlanInvalid
	}
	var claim mediaAcquisitionClaim
	if err := json.Unmarshal(body, &claim, json.RejectUnknownMembers(true)); err != nil || claim.Version != "v1" {
		return mediaAcquisitionClaim{}, MediaOriginPolicy{}, ErrMediaPlanInvalid
	}
	issuedAt, issueErr := time.Parse(timestampForm, claim.IssuedAt)
	expiresAt, expiryErr := time.Parse(timestampForm, claim.ExpiresAt)
	now := service.clock().UTC()
	if issueErr != nil || expiryErr != nil || expiresAt.Sub(issuedAt) != 15*time.Minute || now.Before(issuedAt) {
		return mediaAcquisitionClaim{}, MediaOriginPolicy{}, ErrMediaPlanInvalid
	}
	if !now.Before(expiresAt) {
		return mediaAcquisitionClaim{}, MediaOriginPolicy{}, ErrMediaPlanExpired
	}
	incarnation, err := service.catalog.CurrentProcessingIncarnation(ctx)
	if err != nil {
		return mediaAcquisitionClaim{}, MediaOriginPolicy{}, err
	}
	policy, ok := service.mediaOrigins[claim.OriginID]
	configuration, fingerprintErr := mediaOriginFingerprint(policy)
	wantConsentProfile := processingstore.LengthPrefixedSHA256(
		"docbank/media-acquisition-consent/v1", configuration, claim.ReferenceSHA256)
	if fingerprintErr != nil || !ok || claim.Principal != service.principal || claim.IncarnationID != incarnation.ID ||
		claim.Provider != policy.Provider || claim.ConfigurationFingerprint != configuration ||
		claim.ProfileFingerprint != wantConsentProfile || claim.DisclosureFingerprint != policy.DisclosureFingerprint ||
		!slices.Equal(claim.InputClasses, policy.InputClasses) || !slices.Equal(claim.RetainedClasses, policy.RetainedClasses) {
		return mediaAcquisitionClaim{}, MediaOriginPolicy{}, ErrMediaPlanInvalid
	}
	return claim, policy, nil
}

func (service *Service) recognizeMediaOrigin(reference, providerHint string) (MediaOriginPolicy, string, bool) {
	canonicalReference, origin, canonicalErr := canonicalRemoteRecordingReference(reference)
	if canonicalErr == nil {
		parsed, err := url.Parse(canonicalReference)
		if err == nil {
			escapedPath := parsed.EscapedPath()
			for _, policy := range service.mediaOrigins {
				if origin != policy.ExactOrigin || policy.RecognizePath == nil {
					continue
				}
				if identity, ok := policy.RecognizePath(escapedPath); ok {
					return policy, identity, true
				}
			}
		}
	}
	for _, policy := range service.mediaOrigins {
		if providerHint != "" && providerHint != policy.Provider {
			continue
		}
		for _, prefix := range policy.ReferencePrefixes {
			if strings.HasPrefix(reference, prefix) {
				return policy, "", true
			}
		}
	}
	return MediaOriginPolicy{}, "", false
}

func mediaOriginFingerprint(policy MediaOriginPolicy) (string, error) {
	encoded, err := canonical.Marshal(policy)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func mediaAcquisitionAuthorization(service *Service, claim mediaAcquisitionClaim, expiresAt *time.Time) processingstore.ProviderOperationAuthorizationRequest {
	_ = expiresAt
	return processingstore.ProviderOperationAuthorizationRequest{Principal: service.principal,
		Scope: mediaAcquisitionScope(claim.OriginID), ProfileFingerprint: claim.ProfileFingerprint,
		DisclosureFingerprint: claim.DisclosureFingerprint, InputClasses: slices.Clone(claim.InputClasses),
		RetainedArtifactClasses: slices.Clone(claim.RetainedClasses)}
}

func mediaAcquisitionScope(originID string) string { return "media:acquire:" + originID }

func signMediaToken(key [32]byte, body []byte) (string, error) {
	if len(body) > 12000 {
		return "", errors.New("media plan exceeds bounds")
	}
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte(mediaPlanTokenDomain))
	_, _ = mac.Write(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func verifyMediaToken(key [32]byte, token string) ([]byte, error) {
	fail := errors.New("invalid media acquisition plan")
	if len(token) > 16384 {
		return nil, fail
	}
	encodedBody, encodedSignature, ok := strings.Cut(token, ".")
	if !ok {
		return nil, fail
	}
	body, err := base64.RawURLEncoding.DecodeString(encodedBody)
	if err != nil || len(body) > 12000 {
		return nil, fail
	}
	signature, err := base64.RawURLEncoding.DecodeString(encodedSignature)
	if err != nil {
		return nil, fail
	}
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte(mediaPlanTokenDomain))
	_, _ = mac.Write(body)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return nil, fail
	}
	return body, nil
}

const (
	// visionRetryInterval is the soonest a failed provider probe repeats.
	visionRetryInterval = time.Minute
	// visionProbeTimeout bounds one probe, so an endpoint that never answers
	// holds a profile's probe slot for this long rather than the request timeout.
	visionProbeTimeout = 30 * time.Second
)

// visionReadinessKey names a description profile's probe and evidence.
func visionReadinessKey(fingerprint string) string { return "vision:" + fingerprint }

// visionProbe builds the probe for one description profile.
func (service *Service) visionProbe(profile configuredProfile) MediaOriginProbe {
	return func(ctx context.Context) (MediaOriginEvidence, error) {
		evidence := MediaOriginEvidence{AdapterContract: profile.portable.Rendition.AdapterContract,
			DeploymentRevision: profile.portable.Rendition.DeploymentFingerprint, ProbeState: "provider_unavailable"}
		probe, ok := profile.provider.(interface {
			Probe(ctx context.Context) error
		})
		if !ok {
			return evidence, ErrRenditionRuntimeUnavailable
		}
		if err := probe.Probe(ctx); err != nil {
			return evidence, err
		}
		evidence.ProbeState = "ready"
		return evidence, nil
	}
}

// requireVisionReadiness proves the profile's provider answers under the
// current consent grant. A passing probe stands until a provider call fails;
// otherwise the probe runs here, one at a time per profile, and a failure
// repeats no sooner than a minute later. A caller waiting for the probe in
// flight gives up with its own context.
func (service *Service) requireVisionReadiness(ctx context.Context, profile configuredProfile) error {
	if profile.portable.Rendition.Descriptor.ID == document.FaceDetectionProviderID {
		if err := service.catalog.RequireFaceDetectionSupported(ctx); err != nil {
			return err
		}
	}
	id := visionReadinessKey(profile.record.Fingerprint)
	slot := service.visionLocks[id]
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	authorization, err := service.catalog.AuthorizeProviderOperation(ctx, service.renditionConsentRequest(profile))
	if err != nil {
		return err
	}
	service.mediaOriginMu.Lock()
	observation := service.mediaOriginEvidence[id]
	service.mediaOriginMu.Unlock()
	if observation.GrantID == authorization.GrantID {
		if observation.Evidence.ProbeState == "ready" {
			return nil
		}
		if service.clock().Sub(observation.ProbedAt) < visionRetryInterval {
			return runtimeUnavailable(observation.Cause)
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, service.visionProbeTimeout)
	evidence, err := service.visionProbes[id](probeCtx)
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	service.mediaOriginMu.Lock()
	service.mediaOriginEvidence[id] = mediaOriginObservation{Evidence: evidence, GrantID: authorization.GrantID, ProbedAt: service.clock().UTC(), Cause: err}
	service.mediaOriginMu.Unlock()
	if evidence.ProbeState != "ready" {
		return runtimeUnavailable(err)
	}
	return nil
}

func (service *Service) invalidateVisionReadiness(fingerprint string) {
	service.mediaOriginMu.Lock()
	delete(service.mediaOriginEvidence, visionReadinessKey(fingerprint))
	service.mediaOriginMu.Unlock()
}

// RuntimeUnavailableError is ErrRenditionRuntimeUnavailable with the reason the
// provider's probe failed.
type RuntimeUnavailableError struct{ Cause error }

func (err *RuntimeUnavailableError) Error() string {
	return ErrRenditionRuntimeUnavailable.Error() + ": " + err.Cause.Error()
}

func (err *RuntimeUnavailableError) Is(target error) bool {
	return target == ErrRenditionRuntimeUnavailable
}

func (err *RuntimeUnavailableError) Unwrap() error { return err.Cause }

func runtimeUnavailable(cause error) error {
	if cause == nil {
		return ErrRenditionRuntimeUnavailable
	}
	return &RuntimeUnavailableError{Cause: cause}
}

func (service *Service) requireVisionFingerprint(ctx context.Context, fingerprint string) error {
	for _, profile := range service.profiles {
		if profile.record.Fingerprint == fingerprint {
			return service.requireVisionReadiness(ctx, profile)
		}
	}
	return ErrRenditionRuntimeStale
}
