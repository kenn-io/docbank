package storetest

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

const CatalogSourceHash = "23e1511d112436b653b117e5100acccd7ce990284141668cd99764e2f009f410"

const CatalogEvidenceBlobHash = "48736e58b409ed0241c8d7bed9dc188a59e13002f48e7492850bec15b59147b6"

const CatalogMarkdownBlobHash = "2afddc3dcd0a3b3c4e6d642f8b193018af46828a8f73265eb0330b0761e4354d"

const CatalogBuildID = "00000000000000000000000000000000000000000000000000000000000000b1"

const CatalogBuildReplacement = "00000000000000000000000000000000000000000000000000000000000000b2"

const CatalogAttachmentFirst = "0000000000000000000000000000000000000000000000000000000000000051"

const CatalogAttachmentSecond = "0000000000000000000000000000000000000000000000000000000000000052"

const CatalogCapturedPolicy = `{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`

var CatalogBlobContents = map[string][]byte{
	CatalogSourceHash:       []byte("synthetic source pdf"),
	CatalogEvidenceBlobHash: []byte("synthetic evidence"),
	CatalogMarkdownBlobHash: []byte("synthetic markdown"),
}

func NewRenditionCatalogFixture(t *testing.T) (*store.Store, []string) {
	t.Helper()
	s := New(t)
	return s, SeedRenditionCatalogVersions(t, s)
}

func PublishRenditionForTest(
	tb testing.TB, s *store.Store, attachment processingstore.RenditionAttachmentRecord, publishedAt, generationID string,
) error {
	tb.Helper()
	generation, err := s.StageLexicalGeneration(tb.Context(), generationID)
	require.NoError(tb, err)
	return s.PublishRenditionAndLexicalHeads(tb.Context(), attachment, corestore.RenditionHeadRecord{
		ContentVersionID:             attachment.ContentVersionID,
		ProcessingProfileFingerprint: attachment.Profile.Fingerprint,
		AttachmentID:                 attachment.ID,
		PublishedAt:                  publishedAt,
	}, generation.ID)
}

// PublishCatalogHead stages the synthetic build and publishes it as one
// version's rendition and lexical head.
func PublishCatalogHead(
	t *testing.T, s *store.Store, versionID string, profile processingstore.ProcessingProfileRecord, generationID string,
) (processingstore.RenditionBuildRecord, processingstore.LexicalGeneration) {
	t.Helper()
	build := CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versionID,
		BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
	}
	require.NoError(t, PublishRenditionForTest(t, s, attachment, corestore.NowRFC3339(), generationID))
	generation, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	return build, generation
}

func PublishAttachmentForTest(
	t *testing.T, s *store.Store, attachment processingstore.RenditionAttachmentRecord,
) error {
	t.Helper()
	return PublishRenditionForTest(
		t, s, attachment, corestore.NowRFC3339(), LexicalReplacementGenerationIDForTest(t, s),
	)
}

func LexicalReplacementGenerationIDForTest(t *testing.T, s *store.Store) string {
	t.Helper()
	var generationID string
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		rows, err := photostore.ReadCatalogLexicalManifestRowsTx(t.Context(), tx, "")
		if err != nil {
			return err
		}
		buildIDs, err := querystore.LexicalCatalogBuildIDsTx(t.Context(), tx)
		if err != nil {
			return err
		}
		generationID = querystore.LexicalReplacementGenerationID(rows, buildIDs)
		return nil
	}))
	return generationID
}

func SeedRenditionCatalogVersions(tb testing.TB, s *store.Store) []string {
	tb.Helper()
	first := MustFile(tb, s, s.RootID(), "synthetic-source-a.pdf", CatalogSourceHash, 20, "application/pdf")
	second := MustFile(tb, s, s.RootID(), "synthetic-source-b.pdf", CatalogSourceHash, 20, "application/pdf")
	SeedRenditionCatalogArtifactBlobs(tb, s)
	return []string{first.CurrentVersionID, second.CurrentVersionID}
}

func SeedRenditionCatalogArtifactBlobs(tb testing.TB, s *store.Store) {
	tb.Helper()
	require.NoError(tb, s.WithStorageTx(tb.Context(), func(tx *sql.Tx) error {
		if err := s.EnsureBlobTx(tb.Context(), tx, CatalogEvidenceBlobHash, int64(len(CatalogBlobContents[CatalogEvidenceBlobHash]))); err != nil {
			return err
		}
		return s.EnsureBlobTx(tb.Context(), tx, CatalogMarkdownBlobHash, int64(len(CatalogBlobContents[CatalogMarkdownBlobHash])))
	}))
}

func CatalogProcessingProfile(tb testing.TB, withEmbedding bool) processingstore.ProcessingProfileRecord {
	tb.Helper()
	return CatalogProcessingProfileWith(tb, withEmbedding, nil)
}

func CatalogProcessingProfileWith(
	tb testing.TB, withEmbedding bool, mutate func(*document.ProcessingProfileV1),
) processingstore.ProcessingProfileRecord {
	tb.Helper()
	profile := document.ProcessingProfileV1{
		ContractVersion: document.ProcessingProfileContractV1,
		Rendition: &document.RenditionBindingV1{
			AdapterContract: "rendition-adapter/v1", AuthorizationFingerprint: FakeHash("a1"),
			CredentialBinding: "credential:catalog", DeploymentFingerprint: FakeHash("a2"),
			Descriptor:            document.ProviderDescriptorV1{ID: "synthetic-rendition", Fingerprint: FakeHash("a3")},
			DisclosureFingerprint: FakeHash("a4"), MaxDocumentBytes: 1 << 20,
			MaxResponseBytes: 1 << 20, MaxUnits: 100, Name: "primary",
			RequestedArtifacts: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
			TrustBoundary:      "synthetic-vault", UploadOptionsFingerprint: FakeHash("a5"),
		},
		EvidenceLexical: document.EvidenceLexicalPolicyV1{
			CompletenessFingerprint: FakeHash("b1"), LexicalSegmenterFingerprint: FakeHash("b2"),
			MaxDocumentChars: 100_000, MaxSegmentRunes: 100, MaxUnitRunes: 1000,
			NormalizedEvidenceContract: document.NormalizedEvidenceContractV1,
			NormalizerFingerprint:      FakeHash("b3"), RenditionContract: document.RenditionContractV1,
			SanitizerFingerprint: FakeHash("b4"), SourceEvidenceContract: document.SourceEvidenceContractV1,
		},
		RetentionDisclosure: document.RetentionDisclosurePolicyV1{
			AttachmentPolicyFingerprint: FakeHash("c1"), ConsentFingerprint: FakeHash("c2"),
			RetainSanitizedMarkdown: true, RetainTypedArtifacts: true, TrustBoundary: "synthetic-vault",
		},
		Retrieval: document.RetrievalPolicyV1{LexicalLimit: 100, VectorLimit: 100},
	}
	if withEmbedding {
		profile.Embeddings = []document.EmbeddingBindingV1{{
			Activation: document.EmbeddingOptional, AuthorizationFingerprint: FakeHash("d1"),
			CompatibilityID: "synthetic-space", CredentialBinding: "credential:catalog-embedding",
			Descriptor: document.ProviderDescriptorV1{ID: "synthetic-embedding", Fingerprint: FakeHash("d2")},
			Dimensions: 8, DisclosureFingerprint: FakeHash("d3"), DocumentFormatter: "document/v1",
			InputKind: document.EmbeddingInputOriginalFile, MaxBatchItems: 8, MaxInputBytes: 1 << 20,
			MaxResponseBytes: 1 << 20, Metric: "cosine", Model: "synthetic-v1", Name: "optional",
			Normalization: "none", QueryFormatter: "query/v1", ScalarEncoding: "float32_le",
			TrustBoundary: "synthetic-vault",
		}}
	}
	if mutate != nil {
		mutate(&profile)
	}
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(tb, err)
	return processingstore.ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: jsontext.Value(canonical),
		RenditionRequestFingerprint:    fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary,
	}
}

func CatalogRenditionBuild(s *store.Store, profile processingstore.ProcessingProfileRecord) processingstore.RenditionBuildRecord {
	policy := jsontext.Value(CatalogCapturedPolicy)
	return processingstore.RenditionBuildRecord{
		ID: CatalogBuildID, VaultID: s.VaultID(), SourceSHA256: CatalogSourceHash,
		RenditionRequestFingerprint:       profile.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:        profile.EvidenceLexicalFingerprint,
		CapturedArtifactPolicyFingerprint: TestSHA256(policy), CapturedArtifactPolicy: policy,
		AuthorizationChecksum: FakeHash("a6"), ProviderOperationID: "synthetic-operation",
		ProviderReceipt:  jsontext.Value(`{"provider":"synthetic","request_id":"request-1"}`),
		EvidenceChecksum: FakeHash("e1"), RenditionChecksum: FakeHash("e2"),
		MarkdownChecksum: CatalogMarkdownBlobHash, Completeness: document.EvidenceComplete,
		Warnings: []string{"synthetic warning"}, CompletedAt: "2026-08-22T09:00:00.000000000Z",
		DeclaredArtifactCount: 2,
		Artifacts: []processingstore.RenditionArtifactRecord{
			{ID: "artifact_" + FakeHash("21"), Role: "normalized_evidence", BlobHash: CatalogEvidenceBlobHash,
				Size: int64(len(CatalogBlobContents[CatalogEvidenceBlobHash])), Checksum: CatalogEvidenceBlobHash, State: processingstore.RenditionArtifactVerified},
			{ID: "artifact_" + FakeHash("22"), Role: "sanitized_markdown", BlobHash: CatalogMarkdownBlobHash,
				Size: int64(len(CatalogBlobContents[CatalogMarkdownBlobHash])), Checksum: CatalogMarkdownBlobHash, State: processingstore.RenditionArtifactVerified},
		},
		Units: []processingstore.RenditionUnitRecord{{
			ID: "rendition_unit_" + FakeHash("31"), EvidenceUnitID: "unit_" + FakeHash("32"),
			Order: 0, Checksum: FakeHash("31"), HeadingPath: []string{"Synthetic report"},
			Locator: document.EvidenceLocatorV1{Kind: document.EvidenceLocatorPage,
				IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1},
		}},
		LexicalSegments: []processingstore.RenditionLexicalSegmentRecord{{
			ID: "lexical_segment_" + FakeHash("41"), UnitID: "rendition_unit_" + FakeHash("31"),
			Order: 0, CharStart: 0, CharEnd: 16, Checksum: FakeHash("41"), Text: "Synthetic report",
		}},
	}
}

func CloneCatalogBuild(build processingstore.RenditionBuildRecord) processingstore.RenditionBuildRecord {
	clone := build
	clone.CapturedArtifactPolicy = append(jsontext.Value(nil), build.CapturedArtifactPolicy...)
	clone.ProviderReceipt = append(jsontext.Value(nil), build.ProviderReceipt...)
	clone.Warnings = append([]string(nil), build.Warnings...)
	clone.Artifacts = append([]processingstore.RenditionArtifactRecord(nil), build.Artifacts...)
	clone.Units = append([]processingstore.RenditionUnitRecord(nil), build.Units...)
	clone.LexicalSegments = append([]processingstore.RenditionLexicalSegmentRecord(nil), build.LexicalSegments...)
	for index := range clone.Units {
		clone.Units[index].HeadingPath = append([]string(nil), build.Units[index].HeadingPath...)
	}
	return clone
}

func TestSHA256(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}
