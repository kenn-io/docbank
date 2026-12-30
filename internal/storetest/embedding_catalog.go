package storetest

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func EmbeddingJobTestRequest(tb testing.TB, s *store.Store, versionID string,
	profile processingstore.ProcessingProfileRecord, generationSeed string,
) processingstore.EmbeddingJobRequest {
	tb.Helper()
	const bindingID = "optional"
	record := EmbeddingSetFixture(tb.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, bindingID, "")
	record.InputGeneration.ID = TestSHA256([]byte(generationSeed))
	binding := WorkerOptionalEmbeddingBinding(tb, profile)
	consent := processingstore.ProviderOperationAuthorizationRequest{
		Principal: "operator:" + generationSeed, Scope: "embedding:" + bindingID,
		ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	GrantConsentFor(tb, s, consent)
	return processingstore.EmbeddingJobRequest{ContentVersionID: versionID, Profile: profile, BindingID: bindingID,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent}
}

func MustEnqueueEmbedding(tb testing.TB, s *store.Store, request processingstore.EmbeddingJobRequest) processingstore.EmbeddingJob {
	tb.Helper()
	job, err := s.EnqueueEmbeddingJob(tb.Context(), request)
	require.NoError(tb, err)
	return job
}

// ClaimEmbeddingWork claims the next queued job of one runtime, which must exist.
func ClaimEmbeddingWork(
	tb testing.TB, s *store.Store, owner string, at time.Time, lease time.Duration, fingerprint string,
) (processingstore.EmbeddingJobClaim, processingstore.EmbeddingJobWork) {
	tb.Helper()
	claim, work, found, err := s.ClaimNextEmbeddingWork(tb.Context(), owner, at, lease, []string{fingerprint})
	require.NoError(tb, err)
	require.True(tb, found)
	return claim, work
}

func WorkerOptionalEmbeddingBinding(tb testing.TB, profile processingstore.ProcessingProfileRecord) document.EmbeddingBindingV1 {
	tb.Helper()
	return WorkerProfileEmbeddingBinding(tb, profile, "optional")
}

func WorkerProfileEmbeddingBinding(tb testing.TB, profile processingstore.ProcessingProfileRecord, name string) document.EmbeddingBindingV1 {
	tb.Helper()
	var canonical document.ProcessingProfileV1
	require.NoError(tb, json.Unmarshal(profile.CanonicalProfile, &canonical))
	for _, binding := range canonical.Embeddings {
		if binding.Name == name {
			return binding
		}
	}
	tb.Fatalf("embedding binding %q not found", name)
	return document.EmbeddingBindingV1{}
}

const EmbeddingCatalogTime = "2026-08-25T10:00:00.000000000Z"

func NewEmbeddingCatalogFixture(tb testing.TB) (*store.Store, string, processingstore.ProcessingProfileRecord, string) {
	tb.Helper()
	return SeedEmbeddingCatalog(tb, New(tb))
}

func SeedEmbeddingCatalog(tb testing.TB, s *store.Store) (*store.Store, string, processingstore.ProcessingProfileRecord, string) {
	tb.Helper()
	versions := SeedRenditionCatalogVersions(tb, s)
	profile := EmbeddingCatalogProfile(tb)
	build := CatalogRenditionBuild(s, profile)
	build.EvidenceChecksum = EmbeddingCatalogEvidence(tb).Checksum
	require.NoError(tb, s.StageRenditionBuild(tb.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: EmbeddingCatalogTime,
	}
	require.NoError(tb, PublishRenditionForTest(
		tb, s, attachment, EmbeddingCatalogTime, TestSHA256([]byte("embedding-catalog-lexical-generation")),
	))
	return s, versions[0], profile, attachment.ID
}

func EmbeddingSetFixture(
	ctx context.Context,
	s *store.Store, versionID, profileFingerprint string, kind processingstore.EmbeddingInputKind, bindingID, attachmentID string,
) processingstore.EmbeddingSetRecord {
	seed := bindingID + string(kind) + versionID + attachmentID
	var canonicalProfile string
	if err := s.DB.QueryRowContext(ctx, `SELECT canonical_profile FROM processing_profiles WHERE profile_fingerprint=$1`, profileFingerprint).Scan(&canonicalProfile); err != nil {
		panic(err)
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal([]byte(canonicalProfile), &profile); err != nil {
		panic(err)
	}
	var sourceChecksum string
	if err := s.DB.QueryRowContext(ctx, `SELECT blob_hash FROM content_versions WHERE version_id=$1`, versionID).Scan(&sourceChecksum); err != nil {
		panic(err)
	}
	_, fingerprints, err := document.CanonicalProfile(profile)
	if err != nil {
		panic(err)
	}
	var binding document.EmbeddingBindingV1
	for _, candidate := range profile.Embeddings {
		if candidate.Name == bindingID {
			binding = candidate
			break
		}
	}
	descriptor := EmbeddingCatalogDescriptor()
	space := processingstore.EmbeddingVectorSpaceRecord{
		ID: fingerprints.VectorSpace[bindingID], ContractVersion: processingstore.EmbeddingVectorSpaceContractV1,
		Descriptor: descriptor,
	}
	generation := processingstore.EmbeddingInputGenerationRecord{
		ID:              TestSHA256([]byte(seed + "generation")),
		SourceVersionID: versionID, ProcessingProfileFingerprint: profileFingerprint,
		EvidenceFingerprint: TestSHA256([]byte(seed + "evidence")), TokenizerFingerprint: TestSHA256([]byte(seed + "tokenizer")),
		ChunkPolicyFingerprint: TestSHA256([]byte(seed + "chunk-policy")), FormatterFingerprint: TestSHA256([]byte(seed + "formatter")),
		AttachmentID: attachmentID, GenerationChecksum: sourceChecksum,
		CreatedAt: EmbeddingCatalogTime,
	}
	if kind == document.EmbeddingInputRenditionChunk {
		generated, evidence := embeddingCatalogGeneration(profile, fingerprints.EvidenceLexical, attachmentID)
		generation.EvidenceJSON, _, err = document.MarshalNormalizedEvidenceV1(evidence)
		if err != nil {
			panic(err)
		}
		generation.ID = TestSHA256([]byte("embedding-generation-attachment/v1\x00" + generated.Checksum + "\x00" + attachmentID))
		generation.GenerationJSON, err = document.MarshalEmbeddingInputGeneration(generated)
		if err != nil {
			panic(err)
		}
		generation.GenerationBlobHash = TestSHA256(generation.GenerationJSON)
		generation.GenerationEncodedSize = int64(len(generation.GenerationJSON))
		generation.GenerationChecksum = generated.Checksum
		if err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			if err := s.EnsureBlobTx(ctx, tx, TestSHA256(generation.EvidenceJSON), int64(len(generation.EvidenceJSON))); err != nil {
				return err
			}
			return s.EnsureBlobTx(ctx, tx, generation.GenerationBlobHash, generation.GenerationEncodedSize)
		}); err != nil {
			panic(err)
		}
		generation.Inputs = make([]processingstore.EmbeddingInputReference, len(generated.Inputs))
		for index, input := range generated.Inputs {
			generation.Inputs[index] = processingstore.EmbeddingInputReference{ID: input.Key, RenderedChecksum: input.Checksum}
		}
	} else {
		generation.Inputs = []processingstore.EmbeddingInputReference{{ID: versionID, RenderedChecksum: sourceChecksum}}
	}
	expectedKeys := make([]string, len(generation.Inputs))
	expectedChecksums := make([]string, len(generation.Inputs))
	if kind == document.EmbeddingInputRenditionChunk {
		generated, err := document.DecodeEmbeddingInputGeneration(generation.GenerationJSON, document.EmbeddingInputGenerationDecodeBounds{
			MaxEncodedBytes: int64(len(generation.GenerationJSON)), MaxInputs: len(generation.Inputs),
		})
		if err != nil {
			panic(err)
		}
		for index, input := range generated.Inputs {
			expectedKeys[index], expectedChecksums[index] = input.Key, input.Checksum
		}
	} else {
		expectedKeys[0], expectedChecksums[0] = versionID, sourceChecksum
	}
	values := make([][]float64, len(expectedKeys))
	for index := range values {
		values[index] = []float64{float64(index + 1), 2, 3, 4, 5, 6, 7, 8}
	}
	canonicalVectors, err := document.NewVectorSetV1(document.VectorSetV1Input{
		VectorSpaceFingerprint: space.ID, Metric: binding.Metric, Normalization: binding.Normalization,
		Dimension: binding.Dimensions, InputKeys: expectedKeys, InputChecksums: expectedChecksums, Values: values,
	})
	if err != nil {
		panic(err)
	}
	payload, payloadChecksum, err := document.EncodeVectorSetV1(canonicalVectors)
	if err != nil {
		panic(err)
	}
	payloadHash := TestSHA256(payload)
	if err := s.WithStorageTx(ctx, func(tx *sql.Tx) error { return s.EnsureBlobTx(ctx, tx, payloadHash, int64(len(payload))) }); err != nil {
		panic(err)
	}
	vectorSet := processingstore.EmbeddingVectorSetRecord{
		ID: payloadChecksum, ContractVersion: processingstore.EmbeddingVectorSetContractV1, VectorSpaceID: space.ID,
		PayloadBlobHash: payloadHash, PayloadChecksum: payloadChecksum, Payload: payload,
	}
	return processingstore.EmbeddingSetRecord{
		ID: TestSHA256([]byte(seed + "set")), VaultID: s.VaultID(), BindingID: bindingID, InputKind: kind,
		ContentVersionID: versionID, ProcessingProfileFingerprint: profileFingerprint,
		EmbeddingInputFingerprint: fingerprints.EmbeddingInput[bindingID],
		VectorSpace:               space, InputGeneration: generation, VectorSet: vectorSet, CreatedAt: EmbeddingCatalogTime,
	}
}

type EmbeddingCatalogTokenizer struct{}

func (EmbeddingCatalogTokenizer) Identity() document.TokenizerIdentity {
	return document.TokenizerIdentity{Name: "catalog-runes", Revision: "v1"}
}

func (EmbeddingCatalogTokenizer) PrefixTokenCountsMonotonic() bool { return true }

func (EmbeddingCatalogTokenizer) Tokenize(text string, limit int) ([]document.TokenBoundary, error) {
	runes := []rune(text)
	if len(runes) > limit {
		return nil, document.ErrTokenizerLimit
	}
	result := make([]document.TokenBoundary, len(runes))
	for index := range runes {
		result[index] = document.TokenBoundary{Start: index, End: index + 1}
	}
	return result, nil
}

func EmbeddingCatalogEvidence(tb testing.TB) document.NormalizedEvidenceV1 {
	tb.Helper()
	policy, err := document.NewEvidencePolicy(4096)
	require.NoError(tb, err)
	evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceComplete,
		Family: "pdf", UnitKind: document.EvidenceUnitPage,
		Units: []document.SourceEvidenceUnitV1{
			{Order: 0, Text: "Synthetic evidence", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1}},
			{Order: 1, Text: "Second evidence", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 2, End: 2}},
		},
	}, policy)
	require.NoError(tb, err)
	return evidence
}

func EmbeddingCatalogDescriptor() document.EmbeddingDescriptor {
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfileCustom, CompatibilityID: "synthetic-space",
		Document: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "document: {{content}}"},
		Query:    document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "query: {{content}}"},
	})
	if err != nil {
		panic(err)
	}
	descriptor, err := document.NewEmbeddingDescriptor(document.EmbeddingDescriptor{
		ID: "synthetic-embedding", ContractVersion: document.EmbeddingProviderContractVersion,
		PolicyFingerprint: FakeHash("e1"), TrustBoundary: document.EmbeddingTrustLocalProcess,
		Model: "synthetic-v1", ModelRevision: "2026-08-25", Dimension: 8,
		Metric: document.VectorMetricCosine, Normalization: document.VectorNormalizationNone,
		ScalarEncoding: "float32", DocumentFormatter: "document/v1", QueryFormatter: "query/v1",
		InputKinds:      []document.EmbeddingInputKind{document.EmbeddingInputOriginalFile, document.EmbeddingInputRenditionChunk},
		CompatibilityID: "synthetic-space", SupportsTextQuery: true, ModelInput: contract,
		SupportedRequestModes: []document.ModelInputMode{document.ModelInputModeText},
	})
	if err != nil {
		panic(err)
	}
	return descriptor
}

func EmbeddingCatalogProfile(tb testing.TB) processingstore.ProcessingProfileRecord {
	tb.Helper()
	descriptor := EmbeddingCatalogDescriptor()
	base := CatalogProcessingProfile(tb, false)
	var profile document.ProcessingProfileV1
	require.NoError(tb, json.Unmarshal(base.CanonicalProfile, &profile))
	makeBinding := func(name string, activation document.EmbeddingActivation, kind document.EmbeddingInputKind) document.EmbeddingBindingV1 {
		binding := document.EmbeddingBindingV1{
			Activation: activation, AuthorizationFingerprint: FakeHash("d1"), CompatibilityID: descriptor.CompatibilityID,
			CredentialBinding: "credential:catalog-embedding", Descriptor: document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint},
			Dimensions: descriptor.Dimension, DisclosureFingerprint: FakeHash("d3"), DocumentFormatter: descriptor.DocumentFormatter,
			InputKind: kind, MaxBatchItems: 128, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20,
			Metric: descriptor.Metric, Model: descriptor.Model, ModelInput: descriptor.ModelInput, Name: name,
			Normalization: descriptor.Normalization, QueryFormatter: descriptor.QueryFormatter,
			ScalarEncoding: descriptor.ScalarEncoding, TrustBoundary: string(descriptor.TrustBoundary),
		}
		if kind == document.EmbeddingInputRenditionChunk {
			binding.MaxInputTokens = 512
			binding.Chunk = &document.EmbeddingChunkPolicyV1{ContextFingerprint: FakeHash("d4"), Formatter: "evidence-text/v1", MaxTokens: 128, OverlapTokens: 0, Tokenizer: "catalog-runes", TokenizerRevision: "v1", TruncationPolicy: document.TruncationPolicyReject}
		}
		return binding
	}
	profile.Embeddings = []document.EmbeddingBindingV1{
		makeBinding("optional", document.EmbeddingOptional, document.EmbeddingInputOriginalFile),
		makeBinding("required", document.EmbeddingRequired, document.EmbeddingInputOriginalFile),
		makeBinding("chunk", document.EmbeddingOptional, document.EmbeddingInputRenditionChunk),
		makeBinding("chunk-alt", document.EmbeddingOptional, document.EmbeddingInputRenditionChunk),
	}
	profile.Embeddings[3].Chunk.MaxTokens = 64
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(tb, err)
	return processingstore.ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: canonical,
		RenditionRequestFingerprint: fingerprints.RenditionRequest, EvidenceLexicalFingerprint: fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary,
	}
}

func embeddingCatalogGeneration(profile document.ProcessingProfileV1, lexicalFingerprint, attachmentID string) (document.EmbeddingInputGeneration, document.NormalizedEvidenceV1) {
	policy, err := document.NewEvidencePolicy(4096)
	if err != nil {
		panic(err)
	}
	evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceComplete,
		Family: "pdf", UnitKind: document.EvidenceUnitPage,
		Units: []document.SourceEvidenceUnitV1{
			{Order: 0, Text: "Synthetic evidence", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1}},
			{Order: 1, Text: "Second evidence", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 2, End: 2}},
		},
	}, policy)
	if err != nil {
		panic(err)
	}
	binding := profile.Embeddings[0]
	for _, candidate := range profile.Embeddings {
		if candidate.Name == "chunk" {
			binding = candidate
		}
	}
	var attachment *document.AttachmentContextSnapshot
	if attachmentID != "" {
		context, contextErr := document.NewAttachmentContextSnapshot("Synthetic <title> &", "Synthetic context\u2028\u2029")
		if contextErr != nil {
			panic(contextErr)
		}
		attachment = &context
	}
	inputPolicy, err := document.NewInputPolicy(binding, EmbeddingCatalogTokenizer{}, lexicalFingerprint, attachment)
	if err != nil {
		panic(err)
	}
	generation, err := document.BuildEmbeddingInputs(evidence, inputPolicy, document.GenerationLimits{
		MaxInputs: 128, MaxTotalContentTokens: 4096, MaxTotalRenderedTokens: 8192,
		MaxTotalContentBytes: 1 << 20, MaxTotalRenderedBytes: 2 << 20,
		MaxFittingWorkTokens: 1 << 20, MaxFittingWorkBytes: 8 << 20,
	})
	if err != nil {
		panic(err)
	}
	return generation, evidence
}

func CloneEmbeddingSetRecord(value processingstore.EmbeddingSetRecord) processingstore.EmbeddingSetRecord {
	clone := value
	clone.InputGeneration.GenerationJSON = append([]byte(nil), value.InputGeneration.GenerationJSON...)
	clone.InputGeneration.EvidenceJSON = append([]byte(nil), value.InputGeneration.EvidenceJSON...)
	clone.InputGeneration.Inputs = append([]processingstore.EmbeddingInputReference(nil), value.InputGeneration.Inputs...)
	clone.VectorSet.Payload = append([]byte(nil), value.VectorSet.Payload...)
	clone.VectorSet.Rows = append([]processingstore.EmbeddingVectorRowRecord(nil), value.VectorSet.Rows...)
	return clone
}

func EmbeddingTestMutation(_ context.Context, fn func() error) error { return fn() }

type ImageEmbeddingCatalogFixture struct {
	S       *store.Store
	Node    corestore.Node
	Request processingstore.EmbeddingJobRequest
	Binding document.EmbeddingBindingV1
}

func NewImageEmbeddingCatalogFixture(t *testing.T, inputKinds ...document.EmbeddingInputKind) ImageEmbeddingCatalogFixture {
	t.Helper()
	return SeedImageEmbeddingCatalog(t, New(t), inputKinds...)
}

func SeedImageEmbeddingCatalog(t *testing.T, s *store.Store, inputKinds ...document.EmbeddingInputKind) ImageEmbeddingCatalogFixture {
	t.Helper()
	s, _, profile, _ := SeedEmbeddingCatalog(t, s)
	bindingID := "optional"
	node := MustFile(t, s, s.RootID(), "coverage.jpg", TestSHA256([]byte("image-coverage")), 20, "image/jpeg")
	version := node.CurrentVersionID
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	preview, err := s.PublishVisualPreview(t.Context(), version, ReadyVisualPreviewWithRecipe(t, node.BlobHash, TestSHA256([]byte("grid-coverage")), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	record := EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, bindingID, "")
	descriptor := record.VectorSpace.Descriptor
	if len(inputKinds) == 0 {
		inputKinds = []document.EmbeddingInputKind{document.EmbeddingInputImage}
	}
	descriptor.InputKinds = inputKinds
	descriptor, err = document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(profile.CanonicalProfile, &portable))
	for i := range portable.Embeddings {
		if portable.Embeddings[i].Name == bindingID || slices.Contains(inputKinds, portable.Embeddings[i].InputKind) {
			portable.Embeddings[i].Descriptor.Fingerprint = descriptor.Fingerprint
		}
		if portable.Embeddings[i].Name == bindingID {
			portable.Embeddings[i].InputKind = document.EmbeddingInputImage
		}
	}
	// Two image bindings must retain separate generation authority.
	for _, candidate := range portable.Embeddings {
		if candidate.Name == bindingID {
			other := candidate
			other.Name = "other-image"
			portable.Embeddings = append(portable.Embeddings, other)
			break
		}
	}
	canonical, fingerprints, err := document.CanonicalProfile(portable)
	require.NoError(t, err)
	profile.CanonicalProfile, profile.Fingerprint = canonical, fingerprints.Profile
	profile.RenditionRequestFingerprint = fingerprints.RenditionRequest
	profile.EvidenceLexicalFingerprint = fingerprints.EvidenceLexical
	profile.RetentionDisclosureFingerprint = fingerprints.RetentionDisclosure
	record.VectorSpace.Descriptor = descriptor
	record.InputGeneration.ProcessingProfileFingerprint = profile.Fingerprint
	record.InputGeneration.EvidenceFingerprint = preview.Checksum
	record.InputGeneration.ID = processingstore.ImageEmbeddingGenerationID(record.InputGeneration.SourceVersionID, record.InputGeneration.ProcessingProfileFingerprint, bindingID, record.InputGeneration.EvidenceFingerprint)
	record.InputGeneration.ChunkPolicyFingerprint = processingstore.ImageEmbeddingPolicyFingerprint()
	var binding document.EmbeddingBindingV1
	for _, candidate := range portable.Embeddings {
		if candidate.Name == bindingID {
			binding = candidate
		}
	}
	consent := processingstore.ProviderOperationAuthorizationRequest{Principal: "operator:coverage", Scope: "embedding:coverage", ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{string(document.EmbeddingInputImage)}, RetainedArtifactClasses: []string{"embedding_vector_set"}}
	GrantConsentFor(t, s, consent)
	request := processingstore.EmbeddingJobRequest{ContentVersionID: version, Profile: profile, BindingID: bindingID, Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent}

	return ImageEmbeddingCatalogFixture{s, node, request, binding}
}

func (f ImageEmbeddingCatalogFixture) Publish(t *testing.T, values ...[]float64) (processingstore.EmbeddingSetRecord, document.VectorSetV1) {
	t.Helper()
	s, version, profile, bindingID, descriptor, consent, binding := f.S, f.Node.CurrentVersionID, f.Request.Profile, f.Request.BindingID, f.Request.Descriptor, f.Request.Authorization, f.Binding
	job := MustEnqueueEmbedding(t, s, f.Request)
	claim, work, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "photo-vectors", time.Now(), time.Minute, []string{descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	if len(values) == 0 {
		values = [][]float64{{1, 2, 3, 4, 5, 6, 7, 8}}
	}
	vector, err := document.NewVectorSetV1(document.VectorSetV1Input{VectorSpaceFingerprint: work.VectorSpaceID, Metric: binding.Metric, Normalization: binding.Normalization, Dimension: binding.Dimensions, InputKeys: []string{work.InputGeneration.Inputs[0].ID}, InputChecksums: []string{work.InputGeneration.Inputs[0].RenderedChecksum}, Values: values})
	require.NoError(t, err)
	payload, checksum, err := document.EncodeVectorSetV1(vector)
	require.NoError(t, err)
	payloadHash := TestSHA256(payload)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error { return s.EnsureBlobTx(t.Context(), tx, payloadHash, int64(len(payload))) }))
	record := processingstore.EmbeddingSetRecord{ID: TestSHA256([]byte("image-vector-set" + version + bindingID)), VaultID: s.VaultID(), BindingID: bindingID, InputKind: document.EmbeddingInputImage, ContentVersionID: version, ProcessingProfileFingerprint: profile.Fingerprint, EmbeddingInputFingerprint: work.EmbeddingInputFingerprint, VectorSpace: processingstore.EmbeddingVectorSpaceRecord{ID: work.VectorSpaceID, ContractVersion: processingstore.EmbeddingVectorSpaceContractV1, Descriptor: descriptor}, InputGeneration: work.InputGeneration, VectorSet: processingstore.EmbeddingVectorSetRecord{ID: checksum, ContractVersion: processingstore.EmbeddingVectorSetContractV1, VectorSpaceID: work.VectorSpaceID, PayloadBlobHash: payloadHash, PayloadChecksum: checksum, Payload: payload}, CreatedAt: EmbeddingCatalogTime}
	require.NoError(t, s.StageEmbeddingSetWithLease(t.Context(), record, claim.AttemptID, claim.Epoch, time.Now()))
	prior, err := s.AuthorizeProviderOperation(t.Context(), consent)
	require.NoError(t, err)
	head := processingstore.EmbeddingHeadRecord{Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: bindingID, InputKind: document.EmbeddingInputImage}, SetID: record.ID, VectorSpaceID: work.VectorSpaceID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: EmbeddingCatalogTime, FencingToken: claim.Epoch}
	err = s.PublishEmbeddingWork(t.Context(), claim, work, head, prior, processingstore.EmbeddingAttemptReceipt{}, time.Now())
	require.NoError(t, err)

	return record, vector
}

func (f ImageEmbeddingCatalogFixture) ForNode(t *testing.T, node corestore.Node) ImageEmbeddingCatalogFixture {
	t.Helper()
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	preview, err := f.S.PublishVisualPreview(t.Context(), node.CurrentVersionID, ReadyVisualPreviewWithRecipe(t, node.BlobHash, TestSHA256([]byte("grid-"+node.CurrentVersionID)), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	f.Node = node
	f.Request.ContentVersionID = node.CurrentVersionID
	f.Request.InputGeneration.SourceVersionID = node.CurrentVersionID
	f.Request.InputGeneration.Inputs = []processingstore.EmbeddingInputReference{{ID: node.CurrentVersionID, RenderedChecksum: f.Request.InputGeneration.GenerationChecksum}}
	f.Request.InputGeneration.EvidenceFingerprint = preview.Checksum
	f.Request.InputGeneration.ID = processingstore.ImageEmbeddingGenerationID(node.CurrentVersionID, f.Request.Profile.Fingerprint, f.Binding.Name, preview.Checksum)
	return f
}
