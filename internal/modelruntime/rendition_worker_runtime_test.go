package modelruntime_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

func TestConfiguredWorkerPreservesResumeAndAllowlist(t *testing.T) {
	cfg, _ := modelruntimetest.DoclingDocumentProcessingConfig(t, "http://127.0.0.1:5002")
	descriptor, err := docling.WorkerDocumentDescriptor()
	require.NoError(t, err)
	profile := cfg.RenditionProfiles["documents"]
	profile.AdapterContract = document.WorkerDocumentAdapter
	profile.DescriptorID = descriptor.ID
	profile.DescriptorFingerprint = descriptor.Fingerprint
	profile.DisclosureFingerprint = docling.WorkerDisclosureFingerprint(profile.AdapterContract, descriptor, profile.Runtime.Endpoint, profile.DeploymentFingerprint)
	cfg.RenditionProfiles["documents"] = profile
	providers, _, err := modelruntime.ConfigureRenditionProviders(cfg)
	require.NoError(t, err)
	provider, ok := providers["documents"].(document.ResumableRenditionProvider)
	require.True(t, ok, "configured wrapper must preserve the optional interface")
	configured, ok := providers["documents"].(*modelruntime.ConfiguredResumableRenditionProvider)
	require.True(t, ok)
	delegate := &modelruntimetest.AcceptingResumableRenditionProvider{Contract: descriptor}
	configured.Resumable = delegate
	_, err = provider.RenderResumable(t.Context(), nil, document.RenditionAuthorization{RenditionRequestFingerprint: strings.Repeat("0", 64)}, nil, nil)
	require.Error(t, err)
	failure, ok := errors.AsType[*document.RenditionProviderError](err)
	require.True(t, ok)
	require.Equal(t, document.RenditionErrorPolicyRejected, failure.Code())
	require.Zero(t, delegate.Calls, "the wrapper must reject unallowlisted requests before delegation")

	resolved, err := cfg.ProcessingProfile("documents")
	require.NoError(t, err)
	_, fingerprints, err := document.CanonicalProfile(resolved.Document)
	require.NoError(t, err)
	_, err = provider.RenderResumable(t.Context(), nil,
		document.RenditionAuthorization{RenditionRequestFingerprint: fingerprints.RenditionRequest}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, delegate.Calls, "an allowlisted request must reach the resumable delegate")
	native, _ := modelruntimetest.DoclingDocumentProcessingConfig(t, "http://127.0.0.1:5001")
	providers, _, err = modelruntime.ConfigureRenditionProviders(native)
	require.NoError(t, err)
	_, ok = providers["documents"].(document.ResumableRenditionProvider)
	require.False(t, ok, "native clients must not acquire an unqualified durable protocol")
}
