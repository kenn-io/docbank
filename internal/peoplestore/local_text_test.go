package peoplestore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPDFTextDiscovery(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.Rendition.Descriptor.ID = document.PDFTextProviderID
	})
	page, err := s.PDFTextTargetsAfter(t.Context(), profile.Fingerprint, "", 500<<20, 1, false)
	require.NoError(t, err)
	require.Len(t, page, 1)
	next, err := s.PDFTextTargetsAfter(t.Context(), profile.Fingerprint, page[0].ContentVersionID, 500<<20, 1, false)
	require.NoError(t, err)
	require.Len(t, next, 1)
	oversized, err := s.PDFTextTargetsAfter(t.Context(), profile.Fingerprint, "", 1, 50, false)
	require.NoError(t, err)
	require.Empty(t, oversized)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	request.ExecutionIdentity.Authorization.ProviderID = document.PDFTextProviderID
	storetest.GrantRenditionJobConsent(t, s, request)
	storetest.MustEnqueueRendition(t, s, request)
	items, err := s.PDFTextTargetsAfter(t.Context(), profile.Fingerprint, "", 500<<20, 50, false)
	require.NoError(t, err)
	require.NotContains(t, storetest.VersionIDsForLocalText(items), versions[0])
}
