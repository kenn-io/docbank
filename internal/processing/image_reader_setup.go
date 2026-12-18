package processing

import (
	"context"
	"encoding/json/v2"
	"sync"

	"go.kenn.io/docbank/internal/store"
)

// ImageReaderSetup reviews and grants consent for the image reader a managing
// app supplied. Granting consent is the whole change: the automatic photo
// reader starts using the profile on its next pass.
type ImageReaderSetup struct {
	Service *Service
	Profile string
	mu      sync.Mutex
}

func (setup *ImageReaderSetup) Plan(ctx context.Context) (LocalTextPlan, error) {
	profile, ok := setup.Service.profiles[setup.Profile]
	if !ok {
		return LocalTextPlan{}, ErrProfileNotConfigured
	}
	operation, err := setup.Service.planForSource(ctx, Selector{Profile: setup.Profile}, store.Node{}, store.ContentVersion{}, profile)
	if err != nil {
		return LocalTextPlan{}, err
	}
	plan := LocalTextPlan{VaultUID: setup.Service.catalog.VaultID(), Profile: setup.Profile, ProfileFingerprint: profile.record.Fingerprint,
		Managed: true, Models: []string{profile.renderDisclosure.Model}, Flow: operation.Flow, RetainedClasses: operation.RetainedClasses,
		Scope: photoDiscoveryScope(profile), VectorEffect: "Adds photo descriptions", Server: "local"}
	data, err := json.Marshal(plan, json.Deterministic(true))
	if err != nil {
		return plan, err
	}
	plan.Fingerprint = workerHashBytes(data)
	return plan, nil
}

// Apply grants consent for the reviewed plan.
func (setup *ImageReaderSetup) Apply(ctx context.Context, fingerprint string) (LocalTextPlan, error) {
	setup.mu.Lock()
	defer setup.mu.Unlock()
	plan, err := setup.Plan(ctx)
	if err != nil {
		return plan, err
	}
	if fingerprint == "" || fingerprint != plan.Fingerprint {
		return plan, ErrPlanChanged
	}
	return plan, setup.Service.grantProfileConsent(ctx, setup.Service.profiles[setup.Profile], nil)
}

// IsEnabled reports whether the profile has current consent.
func (setup *ImageReaderSetup) IsEnabled(ctx context.Context) (bool, error) {
	return setup.Service.ProfileConsentActive(ctx, setup.Profile)
}

// VisionReadiness reports what the automatic reader last learned about a
// description profile's provider under the current consent grant: ready,
// unavailable after a failed probe, or unprobed. It sends no probe.
func (service *Service) VisionReadiness(ctx context.Context, name string) (string, error) {
	profile, ok := service.profiles[name]
	if !ok {
		return "", ErrProfileNotConfigured
	}
	authorization, err := service.catalog.AuthorizeProviderOperation(ctx, service.renditionConsentRequest(profile))
	if err != nil {
		_, stateErr := processingConsentState(err)
		return "unprobed", stateErr
	}
	service.mediaOriginMu.Lock()
	observation := service.mediaOriginEvidence[visionReadinessKey(profile.record.Fingerprint)]
	service.mediaOriginMu.Unlock()
	switch {
	case observation.GrantID != authorization.GrantID:
		return "unprobed", nil
	case observation.Evidence.ProbeState == "ready":
		return "ready", nil
	}
	return "unavailable", nil
}
