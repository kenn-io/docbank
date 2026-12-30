package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/vision"
)

// ImageReaderProfile names every profile and credential binding WithImageReader adds.
const ImageReaderProfile = "docbank-image-reader"

// ImageReaderConfig is the image model a managing app hands to Docbank.
// The endpoint is the app's forwarder on this computer, and credential_env
// names the variable holding the app's own access, never the provider's key.
type ImageReaderConfig struct {
	Manager        string `toml:"manager"`
	Provider       string `toml:"provider"`
	Model          string `toml:"model"`
	Endpoint       string `toml:"endpoint"`
	CredentialEnv  string `toml:"credential_env"`
	CredentialFile string `toml:"credential_file"`
}

// origin returns the endpoint as a root origin. Only a forwarder on this
// computer qualifies, because the app's access token must not cross a network.
func (reader *ImageReaderConfig) origin() (string, error) {
	origin, err := vision.ValidateOrigin(reader.Endpoint, document.RenditionTrustOperatorNetwork)
	if parsed, parseErr := url.Parse(origin); err == nil && parseErr == nil && parsed.Scheme == "http" && isLoopbackHost(parsed.Hostname()) {
		return origin, nil
	}
	return "", errors.New("[image_reader] endpoint must be an http:// address on this computer (localhost, 127.0.0.0/8, or ::1)")
}

// WithImageReader adds the managing app's image reader as profiles under
// ImageReaderProfile. A user's own entry of that name leaves the config
// unchanged and returns an error: the user's profile is never replaced.
func (c Config) WithImageReader(reader ImageReaderConfig) (Config, error) {
	for field, value := range map[string]string{"manager": reader.Manager, "provider": reader.Provider, "model": reader.Model} {
		if value == "" || len(value) > 128 || value != strings.TrimSpace(value) || !utf8.ValidString(value) ||
			strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return c, fmt.Errorf("[image_reader] %s must be 1-128 characters of plain text", field)
		}
	}
	if (reader.CredentialEnv == "") == (reader.CredentialFile == "") {
		return c, errors.New("[image_reader] set exactly one of credential_env or credential_file")
	}
	if reader.CredentialFile != "" && !filepath.IsAbs(reader.CredentialFile) {
		return c, errors.New("[image_reader] credential_file must be an absolute path")
	}
	if reader.CredentialEnv != "" && !environmentVariablePattern.MatchString(reader.CredentialEnv) {
		return c, errors.New("[image_reader] credential_env must be a variable name")
	}
	origin, err := reader.origin()
	if err != nil {
		return c, err
	}
	name := ImageReaderProfile
	_, binding := c.CredentialBindings[name]
	_, rendition := c.RenditionProfiles[name]
	_, retrieval := c.RetrievalProfiles[name]
	_, processing := c.ProcessingProfiles[name]
	if binding || rendition || retrieval || processing {
		return c, fmt.Errorf("%q is already defined in config.toml", name)
	}
	trust := document.RenditionTrustOperatorNetwork
	descriptor, err := vision.Descriptor(vision.ProviderID, reader.Model, trust)
	if err != nil {
		return c, err
	}
	h := func(purpose string) string {
		return localTextFingerprint(strings.Join([]string{"image-reader", reader.Manager, reader.Provider, reader.Model, origin, purpose}, "\x00"))
	}
	deployment := h("deployment")
	disclosure := vision.DisclosureFingerprint(descriptor, origin, deployment)
	credentialEnv := reader.CredentialEnv
	if credentialEnv == "" {
		credentialEnv = "DOCBANK_IMAGE_READER_FILE" // #nosec G101 -- environment variable name, not a credential.
	}
	c.CredentialBindings = withEntry(c.CredentialBindings, name, CredentialBindingConfig{EnvironmentVariable: credentialEnv, File: reader.CredentialFile})
	c.RenditionProfiles = withEntry(c.RenditionProfiles, name, RenditionProfileConfig{
		AdapterContract: vision.AdapterContract, Model: reader.Model, AuthorizationFingerprint: h("authorization"),
		CredentialBinding: "credential:" + name, DeploymentFingerprint: deployment, DescriptorID: descriptor.ID,
		DescriptorFingerprint: descriptor.Fingerprint, DisclosureFingerprint: disclosure,
		MaxDocumentBytes: 1 << 20, MaxResponseBytes: 1 << 20, MaxUnits: 100,
		RequestedArtifacts: []string{string(document.EvidenceArtifactStructured)}, TrustBoundary: string(trust),
		UploadOptionsFingerprint: h("upload"),
		Runtime: &RenditionRuntimeConfig{
			Endpoint: origin, AllowedCIDRs: []string{"127.0.0.0/8", "::1/128"}, ProxyMode: "disabled",
			ConnectTimeout: Duration(10 * time.Second), KeepAlive: Duration(30 * time.Second),
			TLSHandshakeTimeout: Duration(10 * time.Second), RequestTimeout: Duration(10 * time.Second)}})
	c.RetrievalProfiles = withEntry(c.RetrievalProfiles, name, RetrievalProfileConfig{LexicalLimit: 20, VectorLimit: 20})
	c.ProcessingProfiles = withEntry(c.ProcessingProfiles, name, ProcessingProfileConfig{
		Rendition: name, Retrieval: name, AttachmentPolicyFingerprint: h("attachments"),
		CompletenessFingerprint: h("completeness"), ConsentFingerprint: h("consent"),
		LexicalSegmenterFingerprint: h("segmenter"), MaxDocumentChars: 100000, MaxSegmentRunes: 2000,
		MaxUnitRunes: 100000, NormalizerFingerprint: h("normalizer"), SanitizerFingerprint: h("sanitizer"),
		TrustBoundary: "vault-primary"})
	return c, nil
}

// withEntry adds to a copy, so the caller's config keeps its own maps.
func withEntry[V any](m map[string]V, key string, value V) map[string]V {
	out := make(map[string]V, len(m)+1)
	maps.Copy(out, m)
	out[key] = value
	return out
}

// Upgrade only an exact pair of pins from the JSON reader, in memory. A
// different endpoint or deployment must still fail the normal binding check.
func resolveScanReader(profile RenditionProfileConfig) RenditionProfileConfig {
	if profile.DescriptorID != document.PDFPagesProviderID || !vision.IsGLMOCR(profile.Model) {
		return profile
	}
	trust := document.RenditionTrustBoundary(profile.TrustBoundary)
	previous, err := vision.PreviousPDFDescriptor(profile.Model, trust)
	if err != nil || previous.Fingerprint != profile.DescriptorFingerprint ||
		vision.DisclosureFingerprint(previous, profile.Runtime.Endpoint, profile.DeploymentFingerprint) != profile.DisclosureFingerprint {
		return profile
	}
	current, err := vision.Descriptor(profile.DescriptorID, profile.Model, trust)
	if err != nil {
		return profile
	}
	profile.DescriptorFingerprint = current.Fingerprint
	profile.DisclosureFingerprint = vision.DisclosureFingerprint(current, profile.Runtime.Endpoint, profile.DeploymentFingerprint)
	return profile
}

// WithPDFReader derives a separate scanned PDF profile from a photo reader.
func (c Config) WithPDFReader(photoProfile string) (Config, error) {
	name := photoProfile + "-pdf-pages"
	if err := validateProfileName(name, fmt.Sprintf("[rendition_profiles.%s]", name)); err != nil {
		return c, err
	}
	_, r := c.RenditionProfiles[name]
	_, p := c.ProcessingProfiles[name]
	_, t := c.RetrievalProfiles[name]
	_, b := c.CredentialBindings[name]
	if r || p || t || b {
		return c, fmt.Errorf("%q is already defined in config.toml", name)
	}
	photo, ok := c.RenditionProfiles[photoProfile]
	if !ok || photo.Runtime == nil || photo.AdapterContract != vision.AdapterContract || photo.DescriptorID != vision.ProviderID {
		return c, fmt.Errorf("%q is not a photo reader", photoProfile)
	}
	processing, ok := c.ProcessingProfiles[photoProfile]
	if !ok || processing.Rendition != photoProfile {
		ok = false
		for _, key := range slices.Sorted(maps.Keys(c.ProcessingProfiles)) {
			if candidate := c.ProcessingProfiles[key]; candidate.Rendition == photoProfile {
				processing, ok = candidate, true
				break
			}
		}
	}
	if !ok {
		return c, fmt.Errorf("%q has no processing profile", photoProfile)
	}
	retrieval, ok := c.RetrievalProfiles[processing.Retrieval]
	if !ok {
		return c, fmt.Errorf("%q has no retrieval profile", photoProfile)
	}
	descriptor, err := vision.Descriptor(document.PDFPagesProviderID, photo.Model, document.RenditionTrustBoundary(photo.TrustBoundary))
	if err != nil {
		return c, err
	}
	h := func(value string) string { return localTextFingerprint("pdf-pages\x00" + value) }
	photo.AdapterContract = document.PDFPagesAdapterContract
	photo.DescriptorID, photo.DescriptorFingerprint = descriptor.ID, descriptor.Fingerprint
	photo.AuthorizationFingerprint = h(photo.AuthorizationFingerprint)
	photo.DeploymentFingerprint = h(photo.DeploymentFingerprint)
	photo.DisclosureFingerprint = vision.DisclosureFingerprint(descriptor, photo.Runtime.Endpoint, photo.DeploymentFingerprint)
	photo.UploadOptionsFingerprint = h(photo.UploadOptionsFingerprint)
	photo.MaxDocumentBytes, photo.MaxUnits, photo.MaxResponseBytes = 500<<20, 5000, 1<<20
	runtime := *photo.Runtime
	runtime.RequestTimeout = max(runtime.RequestTimeout, Duration(25*time.Second))
	photo.Runtime = &runtime
	processing.Rendition, processing.Retrieval = name, name
	processing.Embeddings = nil
	processing.RetainSanitizedMarkdown = true
	processing.AttachmentPolicyFingerprint = h(processing.AttachmentPolicyFingerprint)
	processing.CompletenessFingerprint = h(processing.CompletenessFingerprint)
	processing.ConsentFingerprint = h(processing.ConsentFingerprint)
	processing.LexicalSegmenterFingerprint = h(processing.LexicalSegmenterFingerprint)
	processing.NormalizerFingerprint = h(processing.NormalizerFingerprint)
	processing.SanitizerFingerprint = h(processing.SanitizerFingerprint)
	processing.MaxDocumentChars, processing.MaxUnitRunes, processing.MaxSegmentRunes = 524288, 100000, 2000
	c.RenditionProfiles = withEntry(c.RenditionProfiles, name, photo)
	c.ProcessingProfiles = withEntry(c.ProcessingProfiles, name, processing)
	c.RetrievalProfiles = withEntry(c.RetrievalProfiles, name, retrieval)
	return c, nil
}
