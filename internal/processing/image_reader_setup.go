package processing

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"sync"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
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
	operation, err := setup.Service.planForSource(ctx, Selector{Profile: setup.Profile}, corestore.Node{}, corestore.ContentVersion{}, profile)
	if err != nil {
		return LocalTextPlan{}, err
	}
	plan := LocalTextPlan{VaultUID: setup.Service.catalog.VaultID(), Profile: setup.Profile, ProfileFingerprint: profile.record.Fingerprint,
		Managed: true, Models: []string{profile.renderDisclosure.Model}, Flow: operation.Flow, RetainedClasses: operation.RetainedClasses,
		Scope: photoDiscoveryScope(profile), VectorEffect: "Adds photo descriptions", Server: "local"}
	if profile.portable.Rendition.AdapterContract == document.PDFPagesAdapterContract {
		plan.Scope = fmt.Sprintf("Turning this on sends pages with little or no text, and pages with pictures, among the first %d of each PDF throughout this vault, including ones already here.", vision.PDFPageLimit)
		plan.VectorEffect = "Adds text from scanned pages"
	}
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
	return plan, setup.Service.grantReaderConsent(ctx, setup.Profile)
}

// IsEnabled reports whether the profile has current consent.
func (setup *ImageReaderSetup) IsEnabled(ctx context.Context) (bool, error) {
	return setup.Service.readerConsentActive(ctx, setup.Profile)
}

// A single-file build also grants the rendition permission. Only the reviewed
// Settings plan grants automatic discovery for a dedicated scan reader.
func (s *Service) readerConsentRequests(profile configuredProfile) []processingstore.ProviderOperationAuthorizationRequest {
	requests := s.profileConsentRequests(profile)
	if reader := s.renditions.ScanReader; reader != "" && profile.portable.Rendition != nil && profile.portable.Rendition.Descriptor.Fingerprint == reader {
		discovery := s.renditionConsentRequest(profile)
		discovery.InputClasses = []string{"automatic_pdf_pages"}
		requests = append(requests, discovery)
	}
	return requests
}

func (s *Service) grantReaderConsent(ctx context.Context, name string) error {
	return s.gate.MutateContext(ctx, func() error {
		_, err := s.catalog.GrantConsentSet(ctx, processingConsentGrants(s.readerConsentRequests(s.profiles[name]), nil))
		return err
	})
}

func (s *Service) readerConsentActive(ctx context.Context, name string) (bool, error) {
	profile, ok := s.profiles[name]
	if !ok {
		return false, nil
	}
	return s.consentRequestsActive(ctx, s.readerConsentRequests(profile))
}
