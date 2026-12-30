package processingstore_test

import (
	"database/sql"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkEmbeddingLegacyProfilesReuseOnlyMatchingProducer(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	bge, err := document.NewModelInputContract(document.ModelInputContractConfig{Profile: document.ModelInputProfileBGEM3})
	require.NoError(t, err)
	for _, testCase := range []struct {
		name                    string
		modelInput              *document.ModelInputContract
		reusedAfterPolicyChange bool
	}{
		{name: "custom input reuses after endpoint move", reusedAfterPolicyChange: true},
		{name: "bge-m3 requires exact descriptor", modelInput: &bge},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			testLegacyProfileReuse(t, open(t), testCase.modelInput, testCase.reusedAfterPolicyChange)
		})
	}
}

func testLegacyProfileReuse(t *testing.T, s *store.Store, modelInput *document.ModelInputContract, reusedAfterPolicyChange bool) {
	t.Helper()
	s, version, profile, _ := storetest.SeedEmbeddingCatalog(t, s)
	descriptor := storetest.EmbeddingCatalogDescriptor()
	if modelInput != nil {
		descriptor.ModelInput, descriptor.CompatibilityID = *modelInput, modelInput.CompatibilityID
	}
	descriptor.ID = openaicompat.ProviderID
	descriptor.TrustBoundary = document.EmbeddingTrustOperatorNetwork
	descriptor.InputKinds = []document.EmbeddingInputKind{document.EmbeddingInputRenditionChunk}
	descriptor.DocumentFormatter, descriptor.QueryFormatter = openaicompat.DocumentFormatterV1, openaicompat.QueryFormatterV1
	adapter := openaicompat.Profile{Origin: "http://127.0.0.1:11434", Descriptor: descriptor, ModelInput: descriptor.ModelInput, DeploymentEpoch: descriptor.ModelRevision}
	policy, err := openaicompat.PolicyFingerprint(adapter)
	require.NoError(t, err)
	descriptor.PolicyFingerprint = policy
	descriptor, err = document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(profile.CanonicalProfile, &portable))
	portable.Embeddings = []document.EmbeddingBindingV1{storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")}
	for i := range portable.Embeddings {
		portable.Embeddings[i].Descriptor = document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint}
		portable.Embeddings[i].TrustBoundary = string(descriptor.TrustBoundary)
		portable.Embeddings[i].DocumentFormatter, portable.Embeddings[i].QueryFormatter = descriptor.DocumentFormatter, descriptor.QueryFormatter
		portable.Embeddings[i].ModelInput, portable.Embeddings[i].CompatibilityID = descriptor.ModelInput, descriptor.CompatibilityID
	}
	canonical, fingerprints, err := document.CanonicalProfile(portable)
	require.NoError(t, err)
	profile.CanonicalProfile, profile.Fingerprint = canonical, fingerprints.Profile
	profile.RetentionDisclosureFingerprint = fingerprints.RetentionDisclosure
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(t.Context(), tx, profile, s.PostgresSchema != "")
	}))
	build := storetest.CatalogRenditionBuild(s, profile)
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.TestSHA256([]byte("openai-compatible-attachment")), VaultID: s.VaultID(), ContentVersionID: version, BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, storetest.EmbeddingCatalogTime, storetest.TestSHA256([]byte("openai-compatible-lexical"))))
	retained := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachment.ID)
	retained.VectorSpace.Descriptor = descriptor
	retained, err = processingstore.NormalizeEmbeddingSetRecord(retained)
	require.NoError(t, err)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), retained))
	binding := storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")
	consent := processingstore.ProviderOperationAuthorizationRequest{Principal: "operator:producer-reuse", Scope: "embedding:producer-reuse", ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"}}
	storetest.GrantConsentFor(t, s, consent)
	job := storetest.MustEnqueueEmbedding(t, s, processingstore.EmbeddingJobRequest{ContentVersionID: version, Profile: profile, BindingID: binding.Name, Descriptor: descriptor, VectorSpaceID: storetest.TestSHA256([]byte("new-space")), InputGeneration: retained.InputGeneration, Authorization: consent})
	storetest.MustExec(t, s.DB, `UPDATE embedding_jobs SET receipt_json=$1 WHERE job_id=$2`, "{malformed", job.ID)
	status, err := s.EmbeddingJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	require.Zero(t, status.ProviderCalls)
	storetest.MustExec(t, s.DB, `UPDATE embedding_jobs SET receipt_json=NULL WHERE job_id=$1`, job.ID)
	_, work, claimed, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "worker:producer-reuse", time.Now(), time.Minute, []string{descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, claimed)
	found, err := s.FindReusableEmbeddingSet(t.Context(), work, "", "", false)
	require.NoError(t, err)
	require.Equal(t, retained.ID, found.ID)
	other := work
	other.ContentVersionID = "another-version"
	other.InputGeneration.Inputs = append([]processingstore.EmbeddingInputReference(nil), work.InputGeneration.Inputs...)
	other.InputGeneration.Inputs[0].ID = "another-input"
	found, err = s.FindReusableEmbeddingSet(t.Context(), other, "", "", false)
	require.NoError(t, err)
	require.Equal(t, retained.ID, found.ID)
	_, err = s.FindReusableEmbeddingSet(t.Context(), other, "", "", true)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	other.VaultID = "00000000-0000-4000-8000-000000000001"
	_, err = s.FindReusableEmbeddingSet(t.Context(), other, "", "", false)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	other.VaultID = work.VaultID
	other.InputGeneration.Inputs[0].RenderedChecksum = storetest.TestSHA256([]byte("different"))
	_, err = s.FindReusableEmbeddingSet(t.Context(), other, "", "", false)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	moved := work
	moved.Descriptor.PolicyFingerprint = storetest.TestSHA256([]byte("moved-endpoint-policy"))
	moved.Descriptor, err = document.NewEmbeddingDescriptor(moved.Descriptor)
	require.NoError(t, err)
	found, err = s.FindReusableEmbeddingSet(t.Context(), moved, "", "", false)
	if reusedAfterPolicyChange {
		require.NoError(t, err)
		require.Equal(t, retained.ID, found.ID)
	} else {
		require.ErrorIs(t, err, corestore.ErrNotFound)
	}
	moved.ContentVersionID = "another-version"
	_, err = s.FindReusableEmbeddingSet(t.Context(), moved, "", "", false)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	work.Descriptor.ModelRevision = "other-revision"
	work.Descriptor, err = document.NewEmbeddingDescriptor(work.Descriptor)
	require.NoError(t, err)
	_, err = s.FindReusableEmbeddingSet(t.Context(), work, "", "", false)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkAutomaticVideoEmbeddingReconciliation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	descriptor := storetest.EmbeddingCatalogDescriptor()
	profile := storetest.CatalogProcessingProfileWith(t, true, func(profile *document.ProcessingProfileV1) {
		binding := &profile.Embeddings[0]
		binding.Descriptor = document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint}
		binding.ModelInput, binding.ScalarEncoding = descriptor.ModelInput, descriptor.ScalarEncoding
		binding.TrustBoundary = string(descriptor.TrustBoundary)
		sibling := *binding
		sibling.Name, sibling.DisclosureFingerprint = "manual-only", storetest.FakeHash("e1")
		profile.Embeddings = append(profile.Embeddings, sibling)
	})
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(ctx, tx, profile, s.PostgresSchema != "")
	}))
	binding, fingerprints, err := processingstore.EmbeddingBindingFromProfile(profile, "optional")
	require.NoError(t, err)
	sibling, _, err := processingstore.EmbeddingBindingFromProfile(profile, "manual-only")
	require.NoError(t, err)
	add := func(name string, size int64, mime string) corestore.Node {
		t.Helper()
		node := storetest.MustFile(t, s, s.RootID(), name, storetest.TestSHA256([]byte(name)), size, mime)
		return node
	}
	first := add("first.mp4", 100, "video/mp4")
	second := add("second.mp4", 100, "video/mp4; codecs=avc1")
	excluded := add("excluded.mp4", 100, "video/mp4")
	asset := storetest.MustAssetOf(t, s, excluded.ID)
	_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	oversized := add("oversized.mp4", binding.MaxInputBytes+1, "video/mp4")
	quicktime := add("video.mov", 100, "video/quicktime")
	photo := add("photo.jpg", 100, "image/jpeg")

	at := time.Now().UTC()
	key := profile.Fingerprint + "/" + binding.Name
	request := processingstore.EmbeddingReconcileRequest{Limit: 1, At: at, DescriptorFingerprints: []string{descriptor.Fingerprint},
		Mutate: storetest.EmbeddingTestMutation, ImageProfiles: []processingstore.ProcessingProfileRecord{profile},
		AutomaticVideoBindings: map[string]struct{}{key: {}},
		VectorSpaces:           map[string]processingstore.EmbeddingVectorSpaceRecord{key: {ID: fingerprints.VectorSpace[binding.Name], Descriptor: descriptor}}}
	sweep := func() int {
		t.Helper()
		pages := 0
		request.After, request.ImageAfter = "", processingstore.ImageReconcilePosition{}
		request.SkipGenerations, request.SkipImages = false, false
		for {
			page, err := s.ReconcileEmbeddingJobs(ctx, request)
			require.NoError(t, err)
			pages++
			request.After, request.ImageAfter = page.Next, page.ImageNext
			request.SkipGenerations = page.Next == ""
			request.SkipImages = page.ImageNext == (processingstore.ImageReconcilePosition{})
			if request.SkipGenerations && request.SkipImages {
				return pages
			}
			require.Less(t, pages, 4)
		}
	}
	grant := func(disclosure, class string, expiry *time.Time) {
		t.Helper()
		_, err := s.GrantConsent(ctx, processingstore.ProcessingConsentGrantRequest{Principal: "operator:video", Scope: "embedding:video",
			ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: disclosure,
			InputClasses: []string{class}, RetainedArtifactClasses: []string{"embedding_vector_set"}, ExpiresAt: expiry})
		require.NoError(t, err)
	}
	jobs := func(node corestore.Node) []processingstore.EmbeddingJobStatus {
		t.Helper()
		status, err := s.EmbeddingJobsForVersionProfile(ctx, node.CurrentVersionID, profile.Fingerprint)
		require.NoError(t, err)
		return status
	}
	grant(processingstore.AutomaticOriginalFileDisclosureFingerprint(sibling), processingstore.AutomaticOriginalFileConsentClass, nil)
	grant(binding.DisclosureFingerprint, string(binding.InputKind), nil)
	require.Equal(t, 2, sweep(), "video-only discovery progresses across a full page")
	require.Empty(t, jobs(first), "sibling and manual grants carry no automatic authority")
	expiry := at.Add(time.Hour)
	grant(processingstore.AutomaticOriginalFileDisclosureFingerprint(binding), processingstore.AutomaticOriginalFileConsentClass, &expiry)
	request.At = expiry
	sweep()
	require.Empty(t, jobs(first), "expired grant cannot admit work")
	request.At = time.Now().UTC()
	grant(processingstore.AutomaticOriginalFileDisclosureFingerprint(binding), processingstore.AutomaticOriginalFileConsentClass, nil)
	sweep()
	sweep()
	for _, node := range []corestore.Node{excluded, oversized, quicktime, photo} {
		require.Empty(t, jobs(node))
	}
	for _, node := range []corestore.Node{first, second} {
		status := jobs(node)
		require.Len(t, status, 1, "discovery admits only the opted-in binding")
		require.Equal(t, binding.Name, status[0].BindingID)
	}

	// Excluding an asset fences in-flight automatic egress; opt-out keeps it abandoned.
	automaticID := jobs(first)[0].ID
	claim, work, ok, err := s.ClaimEmbeddingWork(ctx, automaticID, "video-worker", time.Now(), time.Minute, request.DescriptorFingerprints)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, work.Automatic())
	asset = storetest.MustAssetOf(t, s, first.ID)
	asset, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	_, fence, err := s.BeginEmbeddingProviderEgress(ctx, claim, work, nil, time.Now())
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
	require.Nil(t, fence)
	require.NoError(t, s.AbandonEmbeddingWork(ctx, claim, time.Now()))
	sweep()
	status, err := s.EmbeddingJobByID(ctx, automaticID)
	require.NoError(t, err)
	require.Equal(t, "abandoned", status.State, "ineligible displays cannot recover automatically")
	_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, false)
	require.NoError(t, err)
	request.AutomaticVideoBindings = nil
	sweep()
	status, err = s.EmbeddingJobByID(ctx, automaticID)
	require.NoError(t, err)
	require.Equal(t, "abandoned", status.State, "opt-out prevents retained automatic recovery")

	// Revocation blocks admitted egress, and purge suppression blocks fresh grants.
	claim, work, ok, err = s.ClaimEmbeddingWork(ctx, jobs(second)[0].ID, "video-worker", time.Now(), time.Minute, request.DescriptorFingerprints)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = s.RevokeConsent(ctx, processingstore.ProcessingConsentRevocationRequest{Principal: "operator:video", Scope: "embedding:video"})
	require.NoError(t, err)
	_, fence, err = s.BeginEmbeddingProviderEgress(ctx, claim, work, nil, time.Now())
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	require.Nil(t, fence)
	require.NoError(t, s.AbandonEmbeddingWork(ctx, claim, time.Now()))

	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{first.CurrentVersionID}})
	require.NoError(t, err)
	grant(processingstore.AutomaticOriginalFileDisclosureFingerprint(binding), processingstore.AutomaticOriginalFileConsentClass, nil)
	request.At = time.Now().UTC()
	request.AutomaticVideoBindings = map[string]struct{}{key: {}}
	sweep()
	for _, job := range jobs(first) {
		require.NotEqual(t, "queued", job.State, "purge suppression blocks a fresh automatic grant")
	}
	require.Len(t, jobs(second), 2, "new authorization admits work for an unpurged display")

	// A live automatic lease blocks overlapping explicit claims for the same generation until it ends.
	var secondAutoID string
	for _, job := range jobs(second) {
		if job.State == "queued" {
			secondAutoID = job.ID
		}
	}
	require.NotEmpty(t, secondAutoID)
	claimNow := time.Now().UTC()
	claim, _, ok, err = s.ClaimEmbeddingWork(ctx, secondAutoID, "video-worker", claimNow, time.Minute, request.DescriptorFingerprints)
	require.NoError(t, err)
	require.True(t, ok)
	grant(binding.DisclosureFingerprint, string(binding.InputKind), nil)
	secondVersion := storetest.MustVersion(t, s, second.CurrentVersionID)
	secondGen := processingstore.DirectEmbeddingGeneration(secondVersion, profile.Fingerprint, fingerprints.EmbeddingInput[binding.Name], binding)
	secondGen.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginExplicit
	manualJob, err := s.EnqueueEmbeddingJob(ctx, processingstore.EmbeddingJobRequest{
		ContentVersionID: second.CurrentVersionID, Profile: profile, BindingID: binding.Name,
		VectorSpaceID: fingerprints.VectorSpace[binding.Name], Descriptor: descriptor, InputGeneration: secondGen,
		Authorization: processingstore.ProviderOperationAuthorizationRequest{
			Principal: "operator:video", Scope: "embedding:video",
			ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
			InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
		},
	})
	require.NoError(t, err)
	require.NotEqual(t, secondAutoID, manualJob.ID)
	checkAt := time.Now().UTC()
	_, _, ok, err = s.ClaimEmbeddingWork(ctx, manualJob.ID, "manual-worker", checkAt, time.Minute, request.DescriptorFingerprints)
	require.NoError(t, err)
	require.False(t, ok, "targeted claim must wait while an automatic peer lease is active")
	_, _, ok, err = s.ClaimNextEmbeddingWork(ctx, "manual-worker", checkAt, time.Minute, request.DescriptorFingerprints)
	require.NoError(t, err)
	require.False(t, ok, "queue claim must wait while an automatic peer lease is active")
	require.NoError(t, s.AbandonEmbeddingWork(ctx, claim, checkAt))
	_, _, ok, err = s.ClaimEmbeddingWork(ctx, manualJob.ID, "manual-worker", checkAt, time.Minute, request.DescriptorFingerprints)
	require.NoError(t, err)
	require.True(t, ok, "explicit job becomes claimable once the automatic lease ends")
}

func TestEmbeddingReusableInputs(t *testing.T) {
	t.Parallel()
	a := []processingstore.EmbeddingInputReference{{ID: "a", RenderedChecksum: "first"}, {ID: "b", RenderedChecksum: "second"}}
	b := []processingstore.EmbeddingInputReference{{ID: "c", RenderedChecksum: "first"}, {ID: "d", RenderedChecksum: "second"}}
	require.True(t, processingstore.ReusableEmbeddingInputs(a, b, false))
	require.False(t, processingstore.ReusableEmbeddingInputs(a, b, true))
	b[0], b[1] = b[1], b[0]
	require.False(t, processingstore.ReusableEmbeddingInputs(a, b, false))
}

func TestEmbeddingReusableCandidateIndex(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	rows, err := s.DB.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+processingstore.ReusableEmbeddingCandidatesSQL, "checksum", "vault", "binding", "kind", "", "fingerprint", 0, "checksum", 1, "original_file", "")
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	require.Contains(t, strings.Join(details, "\n"), "embedding_generation_inputs_checksum")
}

func TestEmbeddingReusableOriginalMediaType(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	version := storetest.MustVersion(t, s, versionID)
	work := processingstore.EmbeddingJobWork{VaultID: s.VaultID(), ContentVersionID: "another-version", Binding: storetest.WorkerOptionalEmbeddingBinding(t, profile), Descriptor: record.VectorSpace.Descriptor, VectorSpaceID: record.VectorSpace.ID, EmbeddingInputFingerprint: record.EmbeddingInputFingerprint, InputGeneration: record.InputGeneration, SourceMediaType: version.MimeType}
	work.InputGeneration.Inputs = append([]processingstore.EmbeddingInputReference(nil), work.InputGeneration.Inputs...)
	work.InputGeneration.Inputs[0].ID = "another-version"
	found, err := s.FindReusableEmbeddingSet(t.Context(), work, "", "", false)
	require.NoError(t, err)
	require.Equal(t, record.ID, found.ID)
	work.SourceMediaType = "application/x-different"
	_, err = s.FindReusableEmbeddingSet(t.Context(), work, "", "", false)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
