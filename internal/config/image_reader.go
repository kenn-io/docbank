package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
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
	Manager       string `toml:"manager"`
	Provider      string `toml:"provider"`
	Model         string `toml:"model"`
	Endpoint      string `toml:"endpoint"`
	CredentialEnv string `toml:"credential_env"`
}

func (reader *ImageReaderConfig) validate() error {
	if reader == nil {
		return nil
	}
	for field, value := range map[string]string{"manager": reader.Manager, "provider": reader.Provider, "model": reader.Model} {
		if value == "" || len(value) > 128 || value != strings.TrimSpace(value) || !utf8.ValidString(value) ||
			strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return fmt.Errorf("[image_reader] %s must be 1-128 characters of plain text", field)
		}
	}
	if !environmentVariablePattern.MatchString(reader.CredentialEnv) {
		return errors.New("[image_reader] credential_env must be a variable name")
	}
	_, err := reader.origin()
	return err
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
// ImageReaderProfile. A user's own entry of that name, or a user rendition
// profile with the same model and endpoint, leaves the config unchanged and
// returns an error: the user's profile is never replaced.
func (c Config) WithImageReader(reader ImageReaderConfig) (Config, error) {
	if err := reader.validate(); err != nil {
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
	origin, err := reader.origin()
	if err != nil {
		return c, err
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
	for other, profile := range c.RenditionProfiles {
		if profile.DescriptorFingerprint != descriptor.Fingerprint || profile.Runtime == nil {
			continue
		}
		otherOrigin, err := vision.ValidateOrigin(profile.Runtime.Endpoint, trust)
		if err == nil && otherOrigin == origin {
			return c, fmt.Errorf("[rendition_profiles.%s] already reads images with this model at this endpoint", other)
		}
	}
	c.CredentialBindings = withEntry(c.CredentialBindings, name, CredentialBindingConfig{EnvironmentVariable: reader.CredentialEnv})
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
