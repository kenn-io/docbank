package storetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func RenditionJobTestRequest(
	versionID string, profile processingstore.ProcessingProfileRecord,
) processingstore.RenditionJobRequest {
	return processingstore.RenditionJobRequest{
		ContentVersionID:       versionID,
		Profile:                profile,
		CapturedArtifactPolicy: []byte(CatalogCapturedPolicy),
		ExecutionIdentity:      renditionJobTestExecutionIdentity(profile),
		Authorization: processingstore.ProviderOperationAuthorizationRequest{
			Principal: "operator:synthetic", Scope: "document-processing",
			ProfileFingerprint:    profile.Fingerprint,
			DisclosureFingerprint: profile.RenditionDisclosureFingerprint,
			InputClasses:          []string{"original_file"},
			RetainedArtifactClasses: []string{
				"normalized_evidence", "sanitized_markdown", "structured_evidence",
			},
		},
	}
}

func renditionJobTestExecutionIdentity(
	profile processingstore.ProcessingProfileRecord,
) document.RenditionExecutionIdentityV1 {
	metadata := document.AuthorizedUploadMetadata{
		Filename: "source.pdf", MediaFamily: "pdf", MediaType: "application/pdf",
		ByteLength: 20, SHA256: CatalogSourceHash,
		CapabilityRecordChecksum: TestSHA256([]byte("execution-capability")),
		ProviderMetadataChecksum: TestSHA256([]byte("execution-provider-metadata")),
		InputKind:                document.RenditionInputOriginalFile,
	}
	authorization := document.RenditionAuthorization{
		ProviderID: "synthetic-rendition", DescriptorFingerprint: FakeHash("a3"),
		PolicyFingerprint:           TestSHA256([]byte("execution-policy")),
		RenditionRequestFingerprint: profile.RenditionRequestFingerprint,
		SourceSHA256:                CatalogSourceHash, SourceBytes: 20,
		CapabilityRecordChecksum: metadata.CapabilityRecordChecksum,
		ProviderMetadataChecksum: metadata.ProviderMetadataChecksum,
		MediaFamily:              metadata.MediaFamily, MediaType: metadata.MediaType,
		InputKind:            metadata.InputKind,
		AllowedArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
		MaxArtifacts:         1, MaxArtifactBytes: 1 << 20, MaxTotalResultBytes: 1 << 20,
		AuthorizedAt: "2026-08-25T00:00:00.000000000Z",
		ExpiresAt:    "2026-08-25T00:10:00.000000000Z",
	}
	evidence, err := document.NewEvidencePolicy(100_000)
	if err != nil {
		panic(err)
	}
	rendition, err := document.NewRenditionPolicy(document.RenditionLimits{
		MaxDocumentChars: 100_000, MaxUnitRunes: 1000, MaxSegmentRunes: 100,
	})
	if err != nil {
		panic(err)
	}
	identity, err := document.NewRenditionExecutionIdentityV1(
		metadata, authorization, evidence, rendition)
	if err != nil {
		panic(err)
	}
	return identity
}

func RenditionJobTestSnapshot(
	request processingstore.RenditionJobRequest,
) document.RenditionExecutionSnapshotV1 {
	identity := request.ExecutionIdentity.Authorization
	authorization := document.RenditionAuthorization{
		ProviderID: identity.ProviderID, DescriptorFingerprint: identity.DescriptorFingerprint,
		PolicyFingerprint:           identity.PolicyFingerprint,
		RenditionRequestFingerprint: identity.RenditionRequestFingerprint,
		SourceSHA256:                identity.SourceSHA256, SourceBytes: identity.SourceBytes,
		CapabilityRecordChecksum: identity.CapabilityRecordChecksum,
		ProviderMetadataChecksum: identity.ProviderMetadataChecksum,
		MediaFamily:              identity.MediaFamily, MediaType: identity.MediaType,
		InputKind:                identity.InputKind,
		DiscloseFilename:         identity.DiscloseFilename,
		AllowedArtifactRoles:     append([]document.EvidenceArtifactRole(nil), identity.AllowedArtifactRoles...),
		MaxProviderMarkdownBytes: identity.MaxProviderMarkdownBytes,
		MaxArtifactBytes:         identity.MaxArtifactBytes, MaxArtifacts: identity.MaxArtifacts,
		MaxTotalResultBytes: identity.MaxTotalResultBytes,
		AuthorizedAt:        "2026-08-25T00:00:00.000000000Z",
		ExpiresAt:           "2026-08-25T00:10:00.000000000Z",
	}
	snapshot, err := document.NewRenditionExecutionSnapshotV1(
		request.ExecutionIdentity, authorization)
	if err != nil {
		panic(err)
	}
	return snapshot
}

// QueueRendition consents to a rendition request and queues it.
func QueueRendition(t *testing.T, s *store.Store, request processingstore.RenditionJobRequest) (processingstore.RenditionJob, processingstore.RenditionJobWaiter) {
	t.Helper()
	GrantRenditionJobConsent(t, s, request)
	return MustEnqueueRendition(t, s, request)
}

// ClaimRendition claims a queued job for one minute. The returned time starts
// the timeline that the job's later steps run on.
func ClaimRendition(t *testing.T, s *store.Store, jobID, worker string) (processingstore.RenditionJobClaim, time.Time) {
	t.Helper()
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), jobID, worker, now, time.Minute, nil)
	require.NoError(t, err)
	return claim, now
}

func BeginRendition(
	t *testing.T, s *store.Store, claim processingstore.RenditionJobClaim, waiterID string,
	request processingstore.RenditionJobRequest, claimedAt time.Time,
) {
	t.Helper()
	_, err := s.BeginRenditionProvider(t.Context(), claim, waiterID,
		claimedAt.Add(time.Second), RenditionJobTestSnapshot(request))
	require.NoError(t, err)
}

// StageRenditionBuild stages the synthetic build of a claimed job.
func StageRenditionBuild(
	t *testing.T, s *store.Store, claim processingstore.RenditionJobClaim, profile processingstore.ProcessingProfileRecord, claimedAt time.Time,
) processingstore.RenditionBuildRecord {
	t.Helper()
	build := CatalogRenditionBuild(s, profile)
	build.ID = claim.JobID
	require.NoError(t, s.StageRenditionJobBuild(t.Context(), claim, build, claimedAt.Add(2*time.Second)))
	return build
}

func GrantRenditionJobConsent(t *testing.T, s *store.Store, request processingstore.RenditionJobRequest) {
	t.Helper()
	GrantConsentFor(t, s, request.Authorization)
}
