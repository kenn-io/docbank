package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

func RefingerprintImageEmbeddingProfile(t *testing.T, f *ImageEmbeddingCatalogFixture, profile document.ProcessingProfileV1) document.FingerprintSet {
	t.Helper()
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(t, err)
	for _, binding := range profile.Embeddings {
		if binding.Name == f.Binding.Name {
			f.Binding = binding
		}
	}
	f.Request.Profile.CanonicalProfile = canonical
	f.Request.Profile.Fingerprint = fingerprints.Profile
	f.Request.Profile.RenditionRequestFingerprint = fingerprints.RenditionRequest
	f.Request.Profile.EvidenceLexicalFingerprint = fingerprints.EvidenceLexical
	f.Request.Profile.RetentionDisclosureFingerprint = fingerprints.RetentionDisclosure
	f.Request.Authorization.ProfileFingerprint = fingerprints.Profile
	f.Request.InputGeneration.ProcessingProfileFingerprint = fingerprints.Profile
	return fingerprints
}
