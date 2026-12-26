package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/epub"
	"go.kenn.io/docbank/document/mistral"
	"go.kenn.io/docbank/document/pdftext"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/document/providerhttp"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
)

const (
	plaintextRenditionAdapter = "docbank-plaintext-rendition/v1"
	epubRenditionAdapter      = "docbank-epub-rendition/v1"
)

type renditionProviderInputs struct {
	adapterContract                    string
	maxTranscriptChars                 int
	maxDocumentBytes, maxResponseBytes int64
	credentialEnvironment              string
	runtime                            config.RenditionRuntimeConfig
	egress                             providerhttp.EgressPolicy
}

type registeredRenditionProvider struct {
	provider document.RenditionProvider
	allowed  map[string]struct{}
	inputs   renditionProviderInputs
}

type configuredRenditionProvider struct {
	document.RenditionProvider

	allowedRenditionRequests map[string]struct{}
	pdfPasswordsFile         string
	pdfPasswords             bool
}

type pdfTextPasswordsProvider struct {
	document.RenditionProvider

	passwordFile string
}

func (provider *configuredRenditionProvider) SupportsPDFPasswords() bool {
	return provider.pdfPasswords
}

func (provider *pdfTextPasswordsProvider) PDFPasswords() ([]string, bool, error) {
	passwords, supported, err := readPDFPasswords(provider.passwordFile)
	if passwords == nil {
		passwords = []string{}
	}
	return passwords, supported, err
}

func (provider *pdfTextPasswordsProvider) PDFPasswordsRevision() (os.FileInfo, error) {
	if provider.passwordFile == "" {
		return nil, nil //nolint:nilnil // No configured file has no revision or error.
	}
	// Repairing a parent folder leaves the file unchanged, so a refusal is part of the revision.
	if _, err := config.ReadPDFPasswords(provider.passwordFile); err != nil {
		return nil, err
	}
	return os.Stat(provider.passwordFile)
}

func readPDFPasswords(path string) ([]string, bool, error) {
	if path == "" {
		return nil, true, nil
	}
	passwords, err := config.ReadPDFPasswords(path)
	return passwords, true, err
}

func (provider *configuredRenditionProvider) PDFPasswords() ([]string, bool, error) {
	if !provider.pdfPasswords {
		return nil, false, nil
	}
	return readPDFPasswords(provider.pdfPasswordsFile)
}

func (provider *configuredRenditionProvider) Render(
	ctx context.Context, upload document.AuthorizedUpload,
	authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	if _, ok := provider.allowedRenditionRequests[authorization.RenditionRequestFingerprint]; !ok {
		failure, err := document.NewRenditionProviderError(document.RenditionErrorPolicyRejected, 0,
			document.ErrRenditionAuthorizationInvalid)
		if err != nil {
			return document.RenditionResult{}, err
		}
		return document.RenditionResult{}, failure
	}
	return provider.RenditionProvider.Render(ctx, upload, authorization)
}

// Only providers implementing the qualified resume contract expose it through
// configuration. The base wrapper deliberately does not advertise resumability.
type configuredResumableRenditionProvider struct {
	*configuredRenditionProvider

	resumable document.ResumableRenditionProvider
}

func (provider *configuredResumableRenditionProvider) RenderResumable(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization, resume *document.RenditionResumeHandle, checkpoint document.RenditionResumeCheckpoint) (document.RenditionResult, error) {
	if _, ok := provider.allowedRenditionRequests[authorization.RenditionRequestFingerprint]; !ok {
		failure, err := document.NewRenditionProviderError(document.RenditionErrorPolicyRejected, 0, document.ErrRenditionAuthorizationInvalid)
		if err != nil {
			return document.RenditionResult{}, err
		}
		return document.RenditionResult{}, failure
	}
	return provider.resumable.RenderResumable(ctx, upload, authorization, resume, checkpoint)
}

func (provider *configuredRenditionProvider) Probe(ctx context.Context) error {
	probe, ok := provider.RenditionProvider.(interface {
		Probe(ctx context.Context) error
	})
	if !ok {
		return errors.New("provider has no vision probe")
	}
	return probe.Probe(ctx)
}

func configureRenditionProviders(cfg config.Config) (
	map[string]document.RenditionProvider, map[string]processing.RuntimeDisclosure, error,
) {
	providers := make(map[string]document.RenditionProvider)
	disclosures := make(map[string]processing.RuntimeDisclosure)
	registered := make(map[string]registeredRenditionProvider)
	names := make([]string, 0, len(cfg.RenditionProfiles))
	for name := range cfg.RenditionProfiles {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		configured := cfg.RenditionProfiles[name]
		var provider document.RenditionProvider
		var err error
		switch configured.AdapterContract {
		case plaintextRenditionAdapter:
			provider, err = plaintext.New(plaintext.Profile{MaxDocumentBytes: configured.MaxDocumentBytes})
		case pdftext.AdapterContract:
			provider, err = pdftext.New(pdftext.Profile{MaxDocumentBytes: configured.MaxDocumentBytes, MaxPages: int64(configured.MaxUnits)})
		case epubRenditionAdapter:
			provider, err = epub.New(epub.Profile{MaxDocumentBytes: configured.MaxDocumentBytes, MaxUnits: int64(configured.MaxUnits)})
		case vision.AdapterContract, vision.UnderstandingAdapterContract, document.PDFPagesAdapterContract:
			provider, disclosures[name], err = configureVision(cfg, name, registered)
		case config.DoclingASRAdapterContract, config.DoclingASRM4AAdapterContract, config.DoclingASRVideoAdapterContract, config.DoclingASRQuickTimeAdapterContract, config.DoclingDocumentAdapterContract, config.MistralOCRAdapterContract, document.WorkerDocumentAdapter, document.WorkerASRAdapter:
			provider, disclosures[name], err = configureExternalRendition(cfg, name, registered)
		default:
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("configuring rendition runtime %q: %w", name, err)
		}
		if provider == nil {
			continue
		}
		if configured.AdapterContract == pdftext.AdapterContract || configured.AdapterContract == document.PDFPagesAdapterContract {
			provider = &pdfTextPasswordsProvider{RenditionProvider: provider, passwordFile: cfg.Media.PDFPasswordsFile}
		}
		if configured.AdapterContract == plaintextRenditionAdapter || configured.AdapterContract == epubRenditionAdapter || configured.AdapterContract == pdftext.AdapterContract {
			if err := validateRenditionBinding(configured, provider.Descriptor()); err != nil {
				return nil, nil, fmt.Errorf("configuring rendition runtime %q: %w", name, err)
			}
		}
		providers[name] = provider
	}
	return providers, disclosures, nil
}

func validateRenditionBinding(configured config.RenditionProfileConfig, descriptor document.RenditionDescriptor) error {
	for _, binding := range []struct{ field, configured, expected string }{
		{"descriptor_id", configured.DescriptorID, descriptor.ID},
		{"descriptor_fingerprint", configured.DescriptorFingerprint, descriptor.Fingerprint},
		{"trust_boundary", configured.TrustBoundary, string(descriptor.TrustBoundary)},
	} {
		if binding.configured != binding.expected {
			return fmt.Errorf("descriptor differs from portable binding; expected %s = %q", binding.field, binding.expected)
		}
	}
	return nil
}

func renditionProviderClient(cfg config.Config, egress config.ProviderEgressConfig) (environmentCredentialSecrets, *http.Client, error) {
	secrets := environmentCredentialSecrets{variables: make(map[string]string)}
	for name, binding := range cfg.CredentialBindings {
		secrets.variables[name] = binding.EnvironmentVariable
		if binding.File != "" {
			if secrets.files == nil {
				secrets.files = make(map[string]string)
			}
			secrets.files[name] = binding.File
		}
	}
	transport, err := providerhttp.NewTransport(providerEgressPolicy(egress), nil)
	return secrets, &http.Client{Transport: transport}, err
}

func configureExternalRendition(cfg config.Config, name string,
	registered map[string]registeredRenditionProvider,
) (document.RenditionProvider, processing.RuntimeDisclosure, error) {
	var disclosure processing.RuntimeDisclosure
	configured := cfg.RenditionProfiles[name]
	if configured.Runtime == nil {
		return nil, disclosure, nil
	}
	requestFingerprints, err := configuredRenditionRequestFingerprints(cfg, name)
	if err != nil || len(requestFingerprints) == 0 {
		return nil, disclosure, err
	}
	adapter, err := resolveRenditionAdapter(configured)
	if err != nil {
		return nil, disclosure, err
	}
	descriptor := adapter.descriptor
	if err := validateRenditionBinding(configured, descriptor); err != nil {
		if configured.DisclosureFingerprint != adapter.disclosureFingerprint {
			err = fmt.Errorf("%w, disclosure_fingerprint = %q", err, adapter.disclosureFingerprint)
		}
		return nil, disclosure, err
	}
	if configured.DisclosureFingerprint != adapter.disclosureFingerprint {
		return nil, disclosure, fmt.Errorf("disclosure fingerprint does not bind the runtime endpoint; expected disclosure_fingerprint = %q", adapter.disclosureFingerprint)
	}
	credential, ok := cfg.CredentialBindings[adapter.secretBinding]
	if !ok {
		return nil, disclosure, errors.New("rendition credential binding is not configured")
	}
	egress := providerEgressPolicy(configured.Runtime.ProviderEgressConfig)
	runtime := *configured.Runtime
	runtime.CapabilityManifest = "" // Descriptor identity covers the manifest contents.
	runtime.ProviderEgressConfig = config.ProviderEgressConfig{}
	inputs := renditionProviderInputs{runtime: runtime, egress: egress, adapterContract: configured.AdapterContract,
		maxTranscriptChars: configured.MaxTranscriptChars, maxDocumentBytes: configured.MaxDocumentBytes,
		maxResponseBytes: configured.MaxResponseBytes, credentialEnvironment: credential.EnvironmentVariable}
	disclosure = processing.RuntimeDisclosure{ImmediateProcessor: configured.AdapterContract,
		UltimateProcessor: descriptor.ID, Endpoint: configured.Runtime.Endpoint,
		Deployment: configured.DeploymentFingerprint, Model: adapter.model}
	if existing, ok := registered[descriptor.Fingerprint]; ok {
		if !reflect.DeepEqual(existing.inputs, inputs) {
			return nil, disclosure, errors.New("conflicts with another profile's provider for the same descriptor")
		}
		for fingerprint := range requestFingerprints {
			existing.allowed[fingerprint] = struct{}{}
		}
		return existing.provider, disclosure, nil
	}
	secrets, client, err := renditionProviderClient(cfg, configured.Runtime.ProviderEgressConfig)
	if err != nil {
		return nil, disclosure, err
	}
	if configured.AdapterContract == config.MistralOCRAdapterContract && mistralOCRTestClient != nil {
		client = mistralOCRTestClient(client)
	}
	provider, err := adapter.newProvider(secrets, client)
	if err != nil {
		return nil, disclosure, err
	}
	bound := &configuredRenditionProvider{RenditionProvider: provider,
		allowedRenditionRequests: requestFingerprints, pdfPasswordsFile: cfg.Media.PDFPasswordsFile, pdfPasswords: adapter.pdfPasswords}
	var exposed document.RenditionProvider = bound
	if resumable, ok := provider.(document.ResumableRenditionProvider); ok {
		exposed = &configuredResumableRenditionProvider{configuredRenditionProvider: bound, resumable: resumable}
	}
	registered[descriptor.Fingerprint] = registeredRenditionProvider{provider: exposed, allowed: requestFingerprints, inputs: inputs}
	return exposed, disclosure, nil
}

type resolvedRenditionAdapter struct {
	pdfPasswords          bool
	descriptor            document.RenditionDescriptor
	secretBinding         string
	model                 string
	disclosureFingerprint string
	newProvider           func(environmentCredentialSecrets, *http.Client) (document.RenditionProvider, error)
}

func resolveRenditionAdapter(configured config.RenditionProfileConfig) (resolvedRenditionAdapter, error) {
	runtime := configured.Runtime
	switch configured.AdapterContract {
	case document.WorkerDocumentAdapter:
		descriptor, err := docling.WorkerDocumentDescriptor()
		if err != nil {
			return resolvedRenditionAdapter{}, err
		}
		profile := configuredDoclingTransportProfile(configured, descriptor)
		return resolvedRenditionAdapter{descriptor: descriptor, secretBinding: profile.SecretBinding,
			disclosureFingerprint: docling.WorkerDisclosureFingerprint(configured.AdapterContract, descriptor, runtime.Endpoint, configured.DeploymentFingerprint),
			newProvider: func(secrets environmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
				return docling.NewWorker(profile, secrets, client)
			}}, nil
	case document.WorkerASRAdapter:
		descriptor, err := docling.WorkerASRDescriptor(configured.MaxTranscriptChars)
		if err != nil {
			return resolvedRenditionAdapter{}, err
		}
		profile := docling.ASRProfile{Profile: configuredDoclingTransportProfile(configured, descriptor), MaxTranscriptChars: configured.MaxTranscriptChars}
		return resolvedRenditionAdapter{descriptor: descriptor, secretBinding: profile.SecretBinding,
			disclosureFingerprint: docling.WorkerDisclosureFingerprint(configured.AdapterContract, descriptor, runtime.Endpoint, configured.DeploymentFingerprint),
			newProvider: func(secrets environmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
				return docling.NewWorkerASR(profile, secrets, client)
			}}, nil
	case config.MistralOCRAdapterContract:
		profile, err := configuredMistralProfile(configured)
		if err != nil {
			return resolvedRenditionAdapter{}, err
		}
		return resolvedRenditionAdapter{descriptor: profile.Descriptor, secretBinding: profile.SecretBinding,
			model:                 mistral.DefaultModel,
			pdfPasswords:          true,
			disclosureFingerprint: mistral.DisclosureFingerprint(profile.Descriptor, runtime.Endpoint, configured.DeploymentFingerprint),
			newProvider: func(secrets environmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
				return mistral.NewRenditionProvider(profile, secrets, client)
			}}, nil
	case config.DoclingASRAdapterContract, config.DoclingASRM4AAdapterContract, config.DoclingASRVideoAdapterContract, config.DoclingASRQuickTimeAdapterContract:
		profile, err := configuredDoclingASRProfile(configured)
		if err != nil {
			return resolvedRenditionAdapter{}, err
		}
		disclosure := docling.ASRDisclosureFingerprint(profile.Descriptor, runtime.Endpoint, configured.DeploymentFingerprint)
		switch configured.AdapterContract {
		case config.DoclingASRM4AAdapterContract:
			disclosure = docling.ASRM4ADisclosureFingerprint(profile.Descriptor, runtime.Endpoint, configured.DeploymentFingerprint)
		case config.DoclingASRVideoAdapterContract:
			disclosure = docling.ASRVideoDisclosureFingerprint(profile.Descriptor, runtime.Endpoint, configured.DeploymentFingerprint)
		case config.DoclingASRQuickTimeAdapterContract:
			disclosure = docling.ASRQuickTimeDisclosureFingerprint(profile.Descriptor, runtime.Endpoint, configured.DeploymentFingerprint)
		}
		return resolvedRenditionAdapter{descriptor: profile.Descriptor, secretBinding: profile.SecretBinding,
			disclosureFingerprint: disclosure,
			newProvider: func(secrets environmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
				return docling.NewASR(profile, secrets, client)
			}}, nil
	default:
		profile, err := configuredDoclingProfile(configured)
		if err != nil {
			return resolvedRenditionAdapter{}, err
		}
		return resolvedRenditionAdapter{descriptor: profile.Descriptor, secretBinding: profile.SecretBinding,
			pdfPasswords:          true,
			disclosureFingerprint: docling.DocumentDisclosureFingerprint(profile.Descriptor, runtime.Endpoint, configured.DeploymentFingerprint),
			newProvider: func(secrets environmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
				return docling.New(profile, secrets, client)
			}}, nil
	}
}

func configuredDoclingProfile(configured config.RenditionProfileConfig) (docling.Profile, error) {
	descriptor, err := docling.DocumentDescriptor(document.RenditionTrustBoundary(configured.TrustBoundary))
	if err != nil {
		return docling.Profile{}, err
	}
	if descriptor.Fingerprint == configured.DescriptorFingerprint {
		return configuredDoclingTransportProfile(configured, descriptor), nil
	}
	for _, build := range []func(document.RenditionTrustBoundary) (document.RenditionDescriptor, error){
		docling.OpenDocumentDescriptor, docling.ImpressDescriptor,
	} {
		extended, err := build(descriptor.TrustBoundary)
		if err != nil {
			return docling.Profile{}, err
		}
		if extended.Fingerprint == configured.DescriptorFingerprint {
			descriptor = extended
			break
		}
	}
	return configuredDoclingTransportProfile(configured, descriptor), nil
}

func configuredDoclingTransportProfile(configured config.RenditionProfileConfig, descriptor document.RenditionDescriptor) docling.Profile {
	runtime := configured.Runtime
	return docling.Profile{
		Origin: runtime.Endpoint, Descriptor: descriptor,
		SecretBinding:  strings.TrimPrefix(configured.CredentialBinding, "credential:"),
		RequestTimeout: runtime.RequestTimeout.Std(), TotalTimeout: runtime.TotalTimeout.Std(),
		PollInterval: runtime.PollInterval.Std(), MaxPollAttempts: runtime.MaxPollAttempts,
		MaxResponseBytes: configured.MaxResponseBytes, MaxDocumentBytes: configured.MaxDocumentBytes,
	}
}

func configuredDoclingASRProfile(configured config.RenditionProfileConfig) (docling.ASRProfile, error) {
	allowMOV := configured.AdapterContract == config.DoclingASRQuickTimeAdapterContract
	allowMP4 := configured.AdapterContract == config.DoclingASRVideoAdapterContract || allowMOV
	allowM4A := configured.AdapterContract == config.DoclingASRM4AAdapterContract || allowMP4
	fingerprint := docling.ASRPolicyFingerprint
	switch {
	case allowMOV:
		fingerprint = docling.ASRQuickTimePolicyFingerprint
	case allowMP4:
		fingerprint = docling.ASRVideoPolicyFingerprint
	case allowM4A:
		fingerprint = docling.ASRM4APolicyFingerprint
	}
	policyFingerprint, err := fingerprint(configured.MaxTranscriptChars)
	if err != nil {
		return docling.ASRProfile{}, err
	}
	formats := []document.RenditionFormatCapability{
		{MediaFamily: "audio", MediaType: "audio/mpeg", InputKind: document.RenditionInputOriginalFile},
		{MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile},
	}
	if allowM4A {
		formats = append(formats, document.RenditionFormatCapability{MediaFamily: "audio", MediaType: "audio/mp4", InputKind: document.RenditionInputOriginalFile})
	}
	if allowMP4 {
		formats = append(formats, document.RenditionFormatCapability{MediaFamily: "video", MediaType: "video/mp4", InputKind: document.RenditionInputOriginalFile})
	}
	if allowMOV {
		formats = append(formats, document.RenditionFormatCapability{MediaFamily: "video", MediaType: "video/quicktime", InputKind: document.RenditionInputOriginalFile})
	}
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: "docling.serve-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: policyFingerprint,
		TrustBoundary:     document.RenditionTrustBoundary(configured.TrustBoundary),
		SupportedFormats:  formats,
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript},
	})
	if err != nil {
		return docling.ASRProfile{}, err
	}
	return docling.ASRProfile{Profile: configuredDoclingTransportProfile(configured, descriptor),
		MaxTranscriptChars: configured.MaxTranscriptChars, AllowM4A: allowM4A, AllowMP4: allowMP4, AllowMOV: allowMOV}, nil
}

func configuredRenditionRequestFingerprints(cfg config.Config, renditionName string) (map[string]struct{}, error) {
	fingerprints := make(map[string]struct{})
	for name, configured := range cfg.ProcessingProfiles {
		if configured.Rendition != renditionName {
			continue
		}
		resolved, err := cfg.ProcessingProfile(name)
		if err != nil {
			return nil, err
		}
		_, derived, err := document.CanonicalProfile(resolved.Document)
		if err != nil {
			return nil, fmt.Errorf("processing profile %q: %w", name, err)
		}
		fingerprints[derived.RenditionRequest] = struct{}{}
	}
	return fingerprints, nil
}

func configuredMistralProfile(configured config.RenditionProfileConfig) (mistral.Profile, error) {
	runtime := configured.Runtime
	manifest, err := loadCapabilityManifest(runtime.CapabilityManifest, "mistral", mistral.DecodeCapabilityManifest)
	if err != nil {
		return mistral.Profile{}, err
	}
	policy, err := configured.MistralPolicy()
	if err != nil {
		return mistral.Profile{}, err
	}
	descriptor, err := mistral.DocumentDescriptor(policy, manifest)
	if err != nil {
		return mistral.Profile{}, err
	}
	return mistral.Profile{Policy: policy, CapabilityManifest: manifest, Descriptor: descriptor,
		SecretBinding: strings.TrimPrefix(configured.CredentialBinding, "credential:"), Timeout: runtime.RequestTimeout.Std(),
		MaxRetryDelay: mistralMaxRetryDelay}, nil
}

// mistralMaxRetryDelay caps the Mistral client's wait between HTTP retries.
// Zero keeps the client default. In-process tests set one nanosecond so a
// transient failure is retried without waiting on the real clock.
var mistralMaxRetryDelay time.Duration

// mistralOCRTestClient lets in-process tests observe the provider attempt.
// Production leaves it nil.
var mistralOCRTestClient func(*http.Client) *http.Client

func configureVision(cfg config.Config, name string, registered map[string]registeredRenditionProvider) (document.RenditionProvider, processing.RuntimeDisclosure, error) {
	var disclosure processing.RuntimeDisclosure
	configured := cfg.RenditionProfiles[name]
	if configured.Runtime == nil {
		return nil, disclosure, nil
	}
	runtime := configured.Runtime
	profile := vision.Profile{DescriptorID: configured.DescriptorID, Origin: runtime.Endpoint, Model: configured.Model, TrustBoundary: document.RenditionTrustBoundary(configured.TrustBoundary), SecretBinding: strings.TrimPrefix(configured.CredentialBinding, "credential:"), RequestTimeout: runtime.RequestTimeout.Std(), MaxResponseBytes: configured.MaxResponseBytes}
	credential, ok := cfg.CredentialBindings[profile.SecretBinding]
	if !ok {
		return nil, disclosure, errors.New("vision credential binding is not configured")
	}
	descriptor, err := vision.Descriptor(profile.DescriptorID, profile.Model, profile.TrustBoundary)
	if err != nil {
		return nil, disclosure, err
	}
	if descriptor.ID != configured.DescriptorID || descriptor.Fingerprint != configured.DescriptorFingerprint || string(descriptor.TrustBoundary) != configured.TrustBoundary {
		return nil, disclosure, errors.New("descriptor differs from portable binding")
	}
	if configured.DisclosureFingerprint != vision.DisclosureFingerprint(descriptor, profile.Origin, configured.DeploymentFingerprint) {
		return nil, disclosure, errors.New("vision disclosure fingerprint does not bind runtime endpoint")
	}
	requestFingerprints, err := configuredRenditionRequestFingerprints(cfg, name)
	if err != nil {
		return nil, disclosure, err
	}
	egress := providerEgressPolicy(runtime.ProviderEgressConfig)
	storedRuntime := *configured.Runtime
	storedRuntime.CapabilityManifest = ""
	storedRuntime.ProviderEgressConfig = config.ProviderEgressConfig{}
	inputs := renditionProviderInputs{runtime: storedRuntime, egress: egress, adapterContract: configured.AdapterContract,
		maxResponseBytes: configured.MaxResponseBytes, credentialEnvironment: credential.EnvironmentVariable}
	disclosure = processing.RuntimeDisclosure{ImmediateProcessor: configured.AdapterContract, UltimateProcessor: descriptor.ID, Endpoint: profile.Origin, Deployment: configured.DeploymentFingerprint, Model: profile.Model}
	if existing, ok := registered[descriptor.Fingerprint]; ok {
		if !reflect.DeepEqual(existing.inputs, inputs) {
			return nil, disclosure, errors.New("conflicts with another profile's provider for the same descriptor")
		}
		for fingerprint := range requestFingerprints {
			existing.allowed[fingerprint] = struct{}{}
		}
		return existing.provider, disclosure, nil
	}
	secrets, client, err := renditionProviderClient(cfg, runtime.ProviderEgressConfig)
	if err != nil {
		return nil, disclosure, err
	}
	provider, err := vision.New(profile, secrets, client)
	if err != nil {
		return nil, disclosure, err
	}
	bound := &configuredRenditionProvider{RenditionProvider: provider, allowedRenditionRequests: requestFingerprints}
	registered[descriptor.Fingerprint] = registeredRenditionProvider{provider: bound, allowed: requestFingerprints, inputs: inputs}
	return bound, disclosure, nil
}
