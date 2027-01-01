package modelruntime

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
	"go.kenn.io/docbank/document/mhtml"
	"go.kenn.io/docbank/document/mistral"
	"go.kenn.io/docbank/document/pdftext"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/document/providerhttp"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
)

const (
	PlaintextRenditionAdapter = "docbank-plaintext-rendition/v1"
	EPUBRenditionAdapter      = "docbank-epub-rendition/v1"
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

type ConfiguredRenditionProvider struct {
	document.RenditionProvider

	AllowedRenditionRequests map[string]struct{}
	pdfPasswordsFile         string
	pdfPasswords             bool
}

type PDFTextPasswordsProvider struct {
	document.RenditionProvider

	PasswordFile string
}

func (provider *ConfiguredRenditionProvider) SupportsPDFPasswords() bool {
	return provider.pdfPasswords
}

func (provider *PDFTextPasswordsProvider) PDFPasswords() ([]string, bool, error) {
	passwords, supported, err := readPDFPasswords(provider.PasswordFile)
	if passwords == nil {
		passwords = []string{}
	}
	return passwords, supported, err
}

func (provider *PDFTextPasswordsProvider) PDFPasswordsRevision() (os.FileInfo, error) {
	if provider.PasswordFile == "" {
		return nil, nil //nolint:nilnil // No configured file has no revision or error.
	}
	// Repairing a parent folder leaves the file unchanged, so a refusal is part of the revision.
	if _, err := config.ReadPDFPasswords(provider.PasswordFile); err != nil {
		return nil, err
	}
	return os.Stat(provider.PasswordFile)
}

func readPDFPasswords(path string) ([]string, bool, error) {
	if path == "" {
		return nil, true, nil
	}
	passwords, err := config.ReadPDFPasswords(path)
	return passwords, true, err
}

func (provider *ConfiguredRenditionProvider) PDFPasswords() ([]string, bool, error) {
	if !provider.pdfPasswords {
		return nil, false, nil
	}
	return readPDFPasswords(provider.pdfPasswordsFile)
}

func (provider *ConfiguredRenditionProvider) Render(
	ctx context.Context, upload document.AuthorizedUpload,
	authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	if _, ok := provider.AllowedRenditionRequests[authorization.RenditionRequestFingerprint]; !ok {
		failure, err := document.NewRenditionProviderError(document.RenditionErrorPolicyRejected, 0,
			document.ErrRenditionAuthorizationInvalid)
		if err != nil {
			return document.RenditionResult{}, err
		}
		return document.RenditionResult{}, failure
	}
	return provider.RenditionProvider.Render(ctx, upload, authorization)
}

// ConfiguredResumableRenditionProvider adds resume to a configured provider.
// Only providers implementing the qualified resume contract expose it through
// configuration. The base wrapper deliberately does not advertise resumability.
type ConfiguredResumableRenditionProvider struct {
	*ConfiguredRenditionProvider

	Resumable document.ResumableRenditionProvider
}

func (provider *ConfiguredResumableRenditionProvider) RenderResumable(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization, resume *document.RenditionResumeHandle, checkpoint document.RenditionResumeCheckpoint) (document.RenditionResult, error) {
	if _, ok := provider.AllowedRenditionRequests[authorization.RenditionRequestFingerprint]; !ok {
		failure, err := document.NewRenditionProviderError(document.RenditionErrorPolicyRejected, 0, document.ErrRenditionAuthorizationInvalid)
		if err != nil {
			return document.RenditionResult{}, err
		}
		return document.RenditionResult{}, failure
	}
	return provider.Resumable.RenderResumable(ctx, upload, authorization, resume, checkpoint)
}

func (provider *ConfiguredRenditionProvider) Probe(ctx context.Context) error {
	probe, ok := provider.RenditionProvider.(interface {
		Probe(ctx context.Context) error
	})
	if !ok {
		return errors.New("provider has no vision probe")
	}
	return probe.Probe(ctx)
}

func ConfigureRenditionProviders(cfg config.Config) (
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
		case PlaintextRenditionAdapter:
			provider, err = plaintext.New(plaintext.Profile{MaxDocumentBytes: configured.MaxDocumentBytes})
		case mhtml.AdapterContract:
			provider, err = mhtml.New(mhtml.Profile{MaxDocumentBytes: configured.MaxDocumentBytes})
		case pdftext.AdapterContract:
			provider, err = pdftext.New(pdftext.Profile{MaxDocumentBytes: configured.MaxDocumentBytes, MaxPages: int64(configured.MaxUnits)})
		case EPUBRenditionAdapter:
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
			provider = &PDFTextPasswordsProvider{RenditionProvider: provider, PasswordFile: cfg.Media.PDFPasswordsFile}
		}
		if outdatedPDFText(configured, provider.Descriptor()) {
			continue
		}
		switch configured.AdapterContract {
		case PlaintextRenditionAdapter, EPUBRenditionAdapter, mhtml.AdapterContract, pdftext.AdapterContract:
			if err := validateRenditionBinding(configured, provider.Descriptor()); err != nil {
				return nil, nil, fmt.Errorf("configuring rendition runtime %q: %w", name, err)
			}
		}
		providers[name] = provider
	}
	return providers, disclosures, nil
}

// outdatedPDFText reports a PDF text profile that differs only in its
// fingerprint, as after an upgrade that reads PDFs in a new way.
func outdatedPDFText(configured config.RenditionProfileConfig, descriptor document.RenditionDescriptor) bool {
	return configured.AdapterContract == pdftext.AdapterContract && configured.DescriptorID == descriptor.ID &&
		configured.TrustBoundary == string(descriptor.TrustBoundary) &&
		configured.DescriptorFingerprint != descriptor.Fingerprint
}

// OutdatedPDFTextProfiles returns the fingerprint that this version expects for
// each PDF text rendition profile that has another one. Such a profile gets no
// provider, so its processing profiles are not executable.
func OutdatedPDFTextProfiles(cfg config.Config) (map[string]string, error) {
	outdated := make(map[string]string)
	for name, configured := range cfg.RenditionProfiles {
		if configured.AdapterContract != pdftext.AdapterContract {
			continue
		}
		provider, err := pdftext.New(pdftext.Profile{MaxDocumentBytes: configured.MaxDocumentBytes, MaxPages: int64(configured.MaxUnits)})
		if err != nil {
			return nil, fmt.Errorf("configuring rendition runtime %q: %w", name, err)
		}
		if descriptor := provider.Descriptor(); outdatedPDFText(configured, descriptor) {
			outdated[name] = descriptor.Fingerprint
		}
	}
	return outdated, nil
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

func RenditionProviderClient(cfg config.Config, egress config.ProviderEgressConfig) (EnvironmentCredentialSecrets, *http.Client, error) {
	secrets := EnvironmentCredentialSecrets{Variables: make(map[string]string)}
	for name, binding := range cfg.CredentialBindings {
		secrets.Variables[name] = binding.EnvironmentVariable
		if binding.File != "" {
			if secrets.Files == nil {
				secrets.Files = make(map[string]string)
			}
			secrets.Files[name] = binding.File
		}
	}
	transport, err := providerhttp.NewTransport(ProviderEgressPolicy(egress), nil)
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
	adapter, err := ResolveRenditionAdapter(configured)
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
	egress := ProviderEgressPolicy(configured.Runtime.ProviderEgressConfig)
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
	secrets, client, err := RenditionProviderClient(cfg, configured.Runtime.ProviderEgressConfig)
	if err != nil {
		return nil, disclosure, err
	}
	if configured.AdapterContract == config.MistralOCRAdapterContract && MistralOCRTestClient != nil {
		client = MistralOCRTestClient(client)
	}
	provider, err := adapter.NewProvider(secrets, client)
	if err != nil {
		return nil, disclosure, err
	}
	bound := &ConfiguredRenditionProvider{RenditionProvider: provider,
		AllowedRenditionRequests: requestFingerprints, pdfPasswordsFile: cfg.Media.PDFPasswordsFile, pdfPasswords: adapter.pdfPasswords}
	var exposed document.RenditionProvider = bound
	if resumable, ok := provider.(document.ResumableRenditionProvider); ok {
		exposed = &ConfiguredResumableRenditionProvider{ConfiguredRenditionProvider: bound, Resumable: resumable}
	}
	registered[descriptor.Fingerprint] = registeredRenditionProvider{provider: exposed, allowed: requestFingerprints, inputs: inputs}
	return exposed, disclosure, nil
}

type ResolvedRenditionAdapter struct {
	pdfPasswords          bool
	descriptor            document.RenditionDescriptor
	secretBinding         string
	model                 string
	disclosureFingerprint string
	NewProvider           func(EnvironmentCredentialSecrets, *http.Client) (document.RenditionProvider, error)
}

func ResolveRenditionAdapter(configured config.RenditionProfileConfig) (ResolvedRenditionAdapter, error) {
	runtime := configured.Runtime
	switch configured.AdapterContract {
	case document.WorkerDocumentAdapter:
		descriptor, err := docling.WorkerDocumentDescriptor()
		if err != nil {
			return ResolvedRenditionAdapter{}, err
		}
		profile := configuredDoclingTransportProfile(configured, descriptor)
		return ResolvedRenditionAdapter{descriptor: descriptor, secretBinding: profile.SecretBinding,
			disclosureFingerprint: docling.WorkerDisclosureFingerprint(configured.AdapterContract, descriptor, runtime.Endpoint, configured.DeploymentFingerprint),
			NewProvider: func(secrets EnvironmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
				return docling.NewWorker(profile, secrets, client)
			}}, nil
	case document.WorkerASRAdapter:
		descriptor, err := docling.WorkerASRDescriptor(configured.MaxTranscriptChars)
		if err != nil {
			return ResolvedRenditionAdapter{}, err
		}
		profile := docling.ASRProfile{Profile: configuredDoclingTransportProfile(configured, descriptor), MaxTranscriptChars: configured.MaxTranscriptChars}
		return ResolvedRenditionAdapter{descriptor: descriptor, secretBinding: profile.SecretBinding,
			disclosureFingerprint: docling.WorkerDisclosureFingerprint(configured.AdapterContract, descriptor, runtime.Endpoint, configured.DeploymentFingerprint),
			NewProvider: func(secrets EnvironmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
				return docling.NewWorkerASR(profile, secrets, client)
			}}, nil
	case config.MistralOCRAdapterContract:
		profile, err := configuredMistralProfile(configured)
		if err != nil {
			return ResolvedRenditionAdapter{}, err
		}
		return ResolvedRenditionAdapter{descriptor: profile.Descriptor, secretBinding: profile.SecretBinding,
			model:                 mistral.DefaultModel,
			pdfPasswords:          true,
			disclosureFingerprint: mistral.DisclosureFingerprint(profile.Descriptor, runtime.Endpoint, configured.DeploymentFingerprint),
			NewProvider: func(secrets EnvironmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
				return mistral.NewRenditionProvider(profile, secrets, client)
			}}, nil
	case config.DoclingASRAdapterContract, config.DoclingASRM4AAdapterContract, config.DoclingASRVideoAdapterContract, config.DoclingASRQuickTimeAdapterContract:
		profile, err := ConfiguredDoclingASRProfile(configured)
		if err != nil {
			return ResolvedRenditionAdapter{}, err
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
		return ResolvedRenditionAdapter{descriptor: profile.Descriptor, secretBinding: profile.SecretBinding,
			disclosureFingerprint: disclosure,
			NewProvider: func(secrets EnvironmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
				return docling.NewASR(profile, secrets, client)
			}}, nil
	default:
		profile, err := configuredDoclingProfile(configured)
		if err != nil {
			return ResolvedRenditionAdapter{}, err
		}
		return ResolvedRenditionAdapter{descriptor: profile.Descriptor, secretBinding: profile.SecretBinding,
			pdfPasswords:          true,
			disclosureFingerprint: docling.DocumentDisclosureFingerprint(profile.Descriptor, runtime.Endpoint, configured.DeploymentFingerprint),
			NewProvider: func(secrets EnvironmentCredentialSecrets, client *http.Client) (document.RenditionProvider, error) {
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

func ConfiguredDoclingASRProfile(configured config.RenditionProfileConfig) (docling.ASRProfile, error) {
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
		MaxRetryDelay: MistralMaxRetryDelay}, nil
}

// MistralMaxRetryDelay caps the Mistral client's wait between HTTP retries.
// Zero keeps the client default. In-process tests set one nanosecond so a
// transient failure is retried without waiting on the real clock.
var MistralMaxRetryDelay time.Duration

// MistralOCRTestClient lets in-process tests observe the provider attempt.
// Production leaves it nil.
var MistralOCRTestClient func(*http.Client) *http.Client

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
	egress := ProviderEgressPolicy(runtime.ProviderEgressConfig)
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
	secrets, client, err := RenditionProviderClient(cfg, runtime.ProviderEgressConfig)
	if err != nil {
		return nil, disclosure, err
	}
	provider, err := vision.New(profile, secrets, client)
	if err != nil {
		return nil, disclosure, err
	}
	bound := &ConfiguredRenditionProvider{RenditionProvider: provider, AllowedRenditionRequests: requestFingerprints}
	registered[descriptor.Fingerprint] = registeredRenditionProvider{provider: bound, allowed: requestFingerprints, inputs: inputs}
	return bound, disclosure, nil
}
