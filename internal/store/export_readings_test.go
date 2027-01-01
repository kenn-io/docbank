package store_test

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func TestExportPlanIncludesEveryPDFReading(t *testing.T) {
	t.Parallel()
	checkExportPlanIncludesEveryPDFReading(t, func(t *testing.T) *store.Store {
		t.Helper()
		s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "readings.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		return s
	})
}

func TestExportPlanIncludesEveryPDFReadingPostgres(t *testing.T) {
	t.Parallel()
	checkExportPlanIncludesEveryPDFReading(t, func(t *testing.T) *store.Store {
		t.Helper()
		_, cfg, login := pgstoretest.NewDatabase(t)
		s, err := store.OpenPostgres(t.Context(), login, cfg, t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		return s
	})
}

func checkExportPlanIncludesEveryPDFReading(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for _, tc := range []struct {
		name                    string
		lowEmpty, highEmpty     bool
		lowUnsaved, highUnsaved bool
		named                   bool
		mediaType               string // of the version; a PDF when empty
		fingerprint             string // a profile_fingerprint to ask for
		allowUnavailable        bool
		extra                   int // further readings with text
		// Large settings are about 40 KiB each, too big for two to share a
		// 64 KiB export document record.
		large   bool
		want    []string
		wantErr error
		message string
	}{
		{name: "both", want: []string{"text.md low", "text-2.md high"}},
		{name: "lower fingerprint empty", lowEmpty: true, want: []string{"text.md high"}},
		{name: "higher fingerprint empty", highEmpty: true, want: []string{"text.md low"}},
		{name: "both empty", lowEmpty: true, highEmpty: true, wantErr: bundle.ErrUnavailable, message: "saved readings found no text"},
		{name: "both empty and unavailable allowed", lowEmpty: true, highEmpty: true, allowUnavailable: true, message: "saved readings found no text"},
		{name: "unsaved reading", highUnsaved: true, wantErr: bundle.ErrUnavailable, message: "some pages' text wasn't saved"},
		{name: "unsaved reading and unavailable allowed", highUnsaved: true, allowUnavailable: true, message: "some pages' text wasn't saved"},
		{name: "unsaved reading with named profile", lowUnsaved: true, named: true, want: []string{"text.md high"}},
		{name: "unsaved empty reading", lowEmpty: true, lowUnsaved: true, want: []string{"text.md high"}},
		{name: "unsaved reading on non-PDF", lowUnsaved: true, mediaType: "text/plain", want: []string{"text.md high"}},
		{name: "unknown profile", fingerprint: readingHash("unknown"), wantErr: bundle.ErrUnavailable, message: "no saved reading"},
		{name: "malformed profile", fingerprint: "ABC", wantErr: bundle.ErrConflict, message: "64 lowercase hex"},
		{name: "named profile", named: true, want: []string{"text.md high"}},
		{name: "not a PDF", mediaType: "text/plain", want: []string{"text.md low"}},
		{name: "PDF with a broken type parameter", mediaType: "application/pdf; a=1; a=2", want: []string{"text.md low", "text-2.md high"}},
		{name: "large settings", large: true, want: []string{"text.md low", "text-2.md high"}},
		{name: "record too large", extra: 100, wantErr: bundle.ErrLimit, message: "profile_fingerprint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t)
			sourceHash := readingHash("source")
			node, err := s.CreateFile(t.Context(), s.RootID(), "lease.pdf", sourceHash, 20, cmp.Or(tc.mediaType, "application/pdf"))
			require.NoError(t, err)

			low, high := orderedReadingProfiles(t, tc.large, !tc.lowUnsaved, !tc.highUnsaved)
			if tc.large {
				require.Greater(t, len(low.CanonicalProfile), 32<<10)
			}
			hashes := map[string]string{}
			profiles := map[string]string{"low": low.Fingerprint, "high": high.Fingerprint}
			publish := func(kind string, profile processingstore.ProcessingProfileRecord, empty, saveMarkdown bool) {
				hashes[kind] = publishReading(t, s, node.CurrentVersionID, sourceHash, kind, profile, empty, saveMarkdown)
			}
			publish("low", low, tc.lowEmpty, !tc.lowUnsaved)
			publish("high", high, tc.highEmpty, !tc.highUnsaved)
			for i := range tc.extra {
				kind := fmt.Sprintf("extra %d", i)
				publish(kind, readingProfile(t, kind, false, true), false, true)
			}

			source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{node.ID}}, nil)
			require.NoError(t, err)
			policy := bundle.RolePolicy{Role: "text", AllowUnavailable: tc.allowUnavailable, ProfileFingerprint: tc.fingerprint}
			if tc.named {
				policy.ProfileFingerprint = high.Fingerprint
			}
			plan, err := s.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{policy}})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.ErrorContains(t, err, tc.message)
				return
			}
			require.NoError(t, err)
			var documents []bundle.Document
			require.NoError(t, s.WalkExportDocuments(t.Context(), plan.ID, func(d bundle.Document) error {
				documents = append(documents, d)
				return nil
			}))
			require.Len(t, documents, 1)
			preview, err := s.ExportPlanPreview(t.Context(), "owner", plan.ID)
			require.NoError(t, err)
			assert.Equal(t, 1, preview.Total)
			require.Len(t, preview.Roles, 1)
			assert.Equal(t, len(tc.want), preview.Roles[0].Files)
			if tc.allowUnavailable {
				require.Len(t, documents[0].Roles, 1)
				assert.Contains(t, documents[0].Roles[0].Reason, tc.message)
				assert.Equal(t, 1, preview.Roles[0].UnavailableMembers)
				return
			}
			assert.Equal(t, 1, preview.Roles[0].AvailableMembers)
			require.Len(t, documents[0].Roles, len(tc.want))
			base := fmt.Sprintf("documents/%d/%s/", node.ID, node.CurrentVersionID)
			for i, want := range tc.want {
				file, kind, _ := strings.Cut(want, " ")
				role := documents[0].Roles[i]
				assert.Equal(t, base+file, role.Path)
				assert.Equal(t, hashes[kind], role.SHA256)
				var recipe map[string]string
				require.NoError(t, json.Unmarshal(role.Recipe, &recipe), "the record names the reader without its settings")
				assert.Equal(t, profiles[kind], recipe["profile_fingerprint"])
				assert.ElementsMatch(t, []string{"attachment_id", "build_id", "profile_fingerprint",
					"rendition_request_fingerprint", "evidence_lexical_fingerprint"}, slices.Collect(maps.Keys(recipe)))
			}
		})
	}
}

func readingHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

// orderedReadingProfiles returns two profiles with low.Fingerprint < high.Fingerprint.
func orderedReadingProfiles(t *testing.T, large, lowSave, highSave bool) (low, high processingstore.ProcessingProfileRecord) {
	t.Helper()
	low = readingProfile(t, "first", large, lowSave)
	for i := range 64 {
		high = readingProfile(t, fmt.Sprintf("second-%d", i), large, highSave)
		if low.Fingerprint < high.Fingerprint {
			return low, high
		}
		if lowSave == highSave {
			return high, low
		}
	}
	t.Fatal("failed to order reading profiles")
	return low, high
}

// readingProfile builds one reader's settings.
func readingProfile(t *testing.T, seed string, large, saveMarkdown bool) processingstore.ProcessingProfileRecord {
	t.Helper()
	hash := readingHash("profile")
	profile := document.ProcessingProfileV1{
		ContractVersion: document.ProcessingProfileContractV1,
		Rendition: &document.RenditionBindingV1{
			AdapterContract: "rendition-adapter/v1", AuthorizationFingerprint: readingHash(seed),
			CredentialBinding: "credential:readings", DeploymentFingerprint: hash,
			Descriptor:            document.ProviderDescriptorV1{ID: "synthetic-rendition", Fingerprint: hash},
			DisclosureFingerprint: hash, MaxDocumentBytes: 1 << 20, MaxResponseBytes: 1 << 20,
			MaxUnits: 100, Name: "primary", TrustBoundary: "synthetic-vault", UploadOptionsFingerprint: hash,
			RequestedArtifacts: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
		},
		EvidenceLexical: document.EvidenceLexicalPolicyV1{
			CompletenessFingerprint: hash, LexicalSegmenterFingerprint: hash,
			MaxDocumentChars: 100_000, MaxSegmentRunes: 100, MaxUnitRunes: 1000,
			NormalizedEvidenceContract: document.NormalizedEvidenceContractV1,
			NormalizerFingerprint:      hash, RenditionContract: document.RenditionContractV1,
			SanitizerFingerprint: hash, SourceEvidenceContract: document.SourceEvidenceContractV1,
		},
		RetentionDisclosure: document.RetentionDisclosurePolicyV1{
			AttachmentPolicyFingerprint: hash, ConsentFingerprint: hash,
			RetainSanitizedMarkdown: saveMarkdown, RetainTypedArtifacts: true, TrustBoundary: "synthetic-vault",
		},
		Retrieval: document.RetrievalPolicyV1{LexicalLimit: 100, VectorLimit: 100},
	}
	for i := 0; large && i < 11; i++ {
		long := strings.Repeat("x", 1024)
		profile.Embeddings = append(profile.Embeddings, document.EmbeddingBindingV1{
			Activation: document.EmbeddingOptional, AuthorizationFingerprint: hash,
			CompatibilityID: "synthetic-space", CredentialBinding: "credential:readings",
			Descriptor: document.ProviderDescriptorV1{ID: "synthetic-embedding", Fingerprint: hash},
			Dimensions: 8, DisclosureFingerprint: hash, DocumentFormatter: long,
			InputKind: document.EmbeddingInputOriginalFile, MaxBatchItems: 8, MaxInputBytes: 1 << 20,
			MaxResponseBytes: 1 << 20, Metric: "cosine", Model: long, Name: fmt.Sprintf("optional-%d", i),
			Normalization: "none", QueryFormatter: long, ScalarEncoding: "float32_le",
			TrustBoundary: "synthetic-vault",
		})
	}
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(t, err)
	return processingstore.ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: jsontext.Value(canonical),
		RenditionRequestFingerprint:    fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    hash, ConsentFingerprint: hash,
		RenditionDisclosureFingerprint: hash, TrustBoundary: "synthetic-vault",
	}
}

// publishReading publishes one reader's text for a version and returns the hash
// of its saved Markdown. An empty reading has no pages.
func publishReading(t *testing.T, s *store.Store, versionID, sourceHash, kind string,
	profile processingstore.ProcessingProfileRecord, empty, saveMarkdown bool,
) string {
	t.Helper()
	policy := jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`)
	artifact := func(role, content string) processingstore.RenditionArtifactRecord {
		hash, size := readingHash(content), int64(len(content))
		require.NoError(t, s.RecordBlob(t.Context(), hash, size, corestore.BlobPhysical{Encoding: "raw", StoredBytes: size}))
		return processingstore.RenditionArtifactRecord{ID: "artifact_" + readingHash(role+content), Role: role,
			BlobHash: hash, Size: size, Checksum: hash, State: processingstore.RenditionArtifactVerified}
	}
	artifacts := []processingstore.RenditionArtifactRecord{artifact("normalized_evidence", "synthetic "+kind+" evidence")}
	markdownChecksum := readingHash("unsaved " + kind + " markdown")
	if saveMarkdown {
		markdown := artifact("sanitized_markdown", "synthetic "+kind+" markdown")
		artifacts = append(artifacts, markdown)
		markdownChecksum = markdown.Checksum
	} else {
		policy = jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`)
	}
	unit := "rendition_unit_" + readingHash("unit")
	build := processingstore.RenditionBuildRecord{
		ID: readingHash("build " + kind), VaultID: s.VaultID(), SourceSHA256: sourceHash,
		RenditionRequestFingerprint:       profile.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:        profile.EvidenceLexicalFingerprint,
		CapturedArtifactPolicyFingerprint: readingHash(string(policy)), CapturedArtifactPolicy: policy,
		AuthorizationChecksum: readingHash("authorization"), ProviderOperationID: "synthetic-operation",
		ProviderReceipt:  jsontext.Value(`{"provider":"synthetic","request_id":"request-1"}`),
		EvidenceChecksum: readingHash("evidence"), RenditionChecksum: readingHash("rendition"),
		MarkdownChecksum: markdownChecksum, Completeness: document.EvidenceComplete,
		CompletedAt: "2026-08-22T09:00:00.000000000Z", DeclaredArtifactCount: len(artifacts),
		Artifacts: artifacts,
		Units: []processingstore.RenditionUnitRecord{{
			ID: unit, EvidenceUnitID: "unit_" + readingHash("evidence unit"), Checksum: readingHash("unit"),
			Locator: document.EvidenceLocatorV1{Kind: document.EvidenceLocatorPage,
				IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1},
		}},
		LexicalSegments: []processingstore.RenditionLexicalSegmentRecord{{
			ID: "lexical_segment_" + readingHash("segment"), UnitID: unit, CharEnd: 9,
			Checksum: readingHash("segment"), Text: "Synthetic",
		}},
	}
	if empty {
		build.Units, build.LexicalSegments = nil, nil
		build.Completeness = document.EvidencePartial
	}
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	const at = "2026-08-22T10:00:00.000000000Z"
	attachment := processingstore.RenditionAttachmentRecord{
		ID: readingHash("attachment " + kind), VaultID: s.VaultID(), ContentVersionID: versionID,
		BuildID: build.ID, Profile: profile, AttachedAt: at,
	}
	_, err := s.PublishRendition(t.Context(), attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: at,
	})
	require.NoError(t, err)
	return markdownChecksum
}
