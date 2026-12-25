package store

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
)

func checkResolveRenditionTextReportsExactFailedAttempts(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, operator := range []bool{false, true} {
		t.Run(fmt.Sprintf("operator_required=%t", operator), func(t *testing.T) {
			s := open(t)
			seedRenditionCatalogVersions(t, s)
			profile := catalogProcessingProfile(t, false)
			node := mustFile(t, s, s.RootID(), "failed-source.pdf", catalogSourceHash, 20, "application/pdf")
			collectionCoverageFail(t, s, node, profile, operator)
			binding := RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision,
				ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash,
				SourceSize: node.Size, ProfileFingerprint: profile.Fingerprint}
			_, err := s.ResolveRenditionText(t.Context(), binding)
			require.ErrorIs(t, err, ErrRenditionTextFailed)

			otherProfile := binding
			otherProfile.ProfileFingerprint = catalogProcessingProfile(t, true).Fingerprint
			_, err = s.ResolveRenditionText(t.Context(), otherProfile)
			require.ErrorIs(t, err, ErrNotFound)

			collectionCoveragePublish(t, s, node, profile, "complete")
			_, err = s.ResolveRenditionText(t.Context(), binding)
			require.NoError(t, err, "retained readable text takes precedence over a failed attempt")

			replaced, version := mustReplace(t, s, node.ID, node.Revision, node.BlobHash, node.Size, node.MimeType)
			binding.NodeRevision, binding.ContentVersionID = replaced.Revision, version.ID
			_, err = s.ResolveRenditionText(t.Context(), binding)
			require.ErrorIs(t, err, ErrNotFound, "same bytes in a new version must not inherit the old failure")
		})
	}
}

func checkResolveRenditionTextBindsLiveNodeSourceHeadAndGeneration(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	build := catalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := RenditionAttachmentRecord{
		ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	generationID := testSHA256([]byte("rendition-text-generation"))
	require.NoError(t, publishRenditionForTest(
		t, s, attachment, "2026-08-22T10:01:00.000000000Z", generationID,
	))
	node := mustNodeAt(t, s, "/synthetic-source-a.pdf")

	view, err := s.ResolveRenditionText(t.Context(), RenditionTextBinding{
		NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: versions[0],
		SourceSHA256: node.BlobHash, SourceSize: node.Size,
		ProfileFingerprint: profile.Fingerprint, GenerationID: generationID,
		AttachmentID: attachment.ID, BuildID: build.ID,
	})
	require.NoError(t, err)
	assert.Equal(t, node.ID, view.Node.ID)
	assert.Equal(t, versions[0], view.Version.ID)
	assert.Equal(t, attachment.ID, view.Rendition.Attachment.ID)
	assert.Equal(t, build.ID, view.Rendition.Build.ID)
	assert.False(t, view.Empty)
	require.NotNil(t, view.Artifact)
	assert.Equal(t, "sanitized_markdown", view.Artifact.Role)
	assert.Equal(t, catalogMarkdownBlobHash, view.Artifact.BlobHash)
}

func TestResolveRenditionTextRejectsEveryChangedAuthority(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	build := catalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := RenditionAttachmentRecord{
		ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	generationID := testSHA256([]byte("rendition-text-generation"))
	require.NoError(t, publishRenditionForTest(
		t, s, attachment, "2026-08-22T10:01:00.000000000Z", generationID,
	))
	node := mustNodeAt(t, s, "/synthetic-source-a.pdf")
	valid := RenditionTextBinding{
		NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: versions[0],
		SourceSHA256: node.BlobHash, SourceSize: node.Size,
		ProfileFingerprint: profile.Fingerprint, GenerationID: generationID,
		AttachmentID: attachment.ID, BuildID: build.ID,
	}

	for name, mutate := range map[string]func(*RenditionTextBinding){
		"node revision": func(value *RenditionTextBinding) { value.NodeRevision++ },
		"source hash":   func(value *RenditionTextBinding) { value.SourceSHA256 = testSHA256([]byte("wrong source")) },
		"source size":   func(value *RenditionTextBinding) { value.SourceSize++ },
		"attachment":    func(value *RenditionTextBinding) { value.AttachmentID = testSHA256([]byte("wrong attachment")) },
		"build":         func(value *RenditionTextBinding) { value.BuildID = testSHA256([]byte("wrong build")) },
		"generation":    func(value *RenditionTextBinding) { value.GenerationID = testSHA256([]byte("wrong generation")) },
	} {
		t.Run(name, func(t *testing.T) {
			changed := valid
			mutate(&changed)
			_, err := s.ResolveRenditionText(t.Context(), changed)
			require.ErrorIs(t, err, ErrRenditionTextStale)
		})
	}
}

func TestResolveRenditionTextDoesNotTreatMissingSegmentsAsVerifiedEmptyMarkdown(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	build := catalogRenditionBuild(s, profile)
	build.LexicalSegments = nil
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	require.NoError(t, publishRenditionForTest(t, s, attachment,
		"2026-08-22T10:01:00.000000000Z", testSHA256([]byte("empty-check-generation"))))
	node := mustNodeAt(t, s, "/synthetic-source-a.pdf")
	_, err := s.ResolveRenditionText(t.Context(), RenditionTextBinding{NodeID: node.ID,
		NodeRevision: node.Revision, ContentVersionID: versions[0], SourceSHA256: node.BlobHash,
		SourceSize: node.Size, ProfileFingerprint: profile.Fingerprint})
	require.ErrorIs(t, err, ErrRenditionTextUnavailable)
}

func TestResolveRenditionTextIgnoresFailedPhotoDescriptions(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "described.jpg")
	node := mustNode(t, s, asset.Files[0].NodeID)
	request := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
	grantRenditionJobConsent(t, s, request)
	at := time.Now().UTC().Add(time.Minute)
	_, _, claim := startPhotoDescription(t, s, request, at)
	require.NoError(t, s.MarkRenditionJobFailed(ctx, claim, RenditionFailureTerminal, at.Add(time.Second)))

	_, err := s.ResolveRenditionText(ctx, RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision,
		ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash, SourceSize: node.Size,
		ProfileFingerprint: request.Profile.Fingerprint})
	require.ErrorIs(t, err, ErrNotFound, "a description never produces text, so its failure is not a text failure")
}

func checkResolveRenditionTextOmissionOnlyPDF(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	for _, test := range []struct {
		name    string
		corrupt bool
	}{
		{name: "plain"},
		{name: "corrupt", corrupt: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			node, profile, artifactSize := seedOmissionOnlyPDF(t, s, test.corrupt)
			view, err := s.ResolveRenditionText(t.Context(), RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash, SourceSize: node.Size, ProfileFingerprint: profile.Fingerprint})
			if test.corrupt {
				require.ErrorIs(t, err, ErrRenditionTextUnavailable)
				return
			}
			require.NoError(t, err)
			require.True(t, view.Empty)
			require.NotNil(t, view.Artifact)
			require.Equal(t, artifactSize, view.Artifact.Size)
		})
	}
}

func seedOmissionOnlyPDF(t *testing.T, s *Store, corrupt bool) (Node, ProcessingProfileRecord, int64) {
	t.Helper()
	seedRenditionCatalogVersions(t, s)
	node := mustNodeAt(t, s, "/synthetic-source-a.pdf")
	profile := embeddingCatalogProfile(t)
	build := catalogRenditionBuild(s, profile)
	build.Units = nil
	build.LexicalSegments = nil
	build.Completeness = document.EvidencePartial
	build.PartialSuccess = true
	empty, _, err := document.EnvelopeRenditionV1(document.RenditionV1{Completeness: document.EvidencePartial, MarkdownChecksum: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}, document.RenditionEnvelopeV1{
		BuildID: build.ID, SourceSHA256: build.SourceSHA256, SourceFormat: "pdf", SourceMediaType: "application/pdf",
		RenditionRequestFingerprint: build.RenditionRequestFingerprint, EvidenceLexicalFingerprint: build.EvidenceLexicalFingerprint,
		NormalizedEvidenceContract: document.NormalizedEvidenceContractV1, UnitKind: document.EvidenceUnitPage,
	})
	require.NoError(t, err)
	if corrupt {
		empty.Markdown = append(empty.Markdown, []byte("missing text")...)
	}
	build.MarkdownChecksum = testSHA256(empty.Markdown)
	require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, build.MarkdownChecksum, int64(len(empty.Markdown)))
	}))
	for i := range build.Artifacts {
		if build.Artifacts[i].Role == catalogArtifactSanitizedMarkdown {
			build.Artifacts[i].Checksum = build.MarkdownChecksum
			build.Artifacts[i].BlobHash = build.MarkdownChecksum
			build.Artifacts[i].Size = int64(len(empty.Markdown))
		}
	}
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	require.NoError(t, publishRenditionForTest(t, s, attachment, "2026-08-22T10:01:00.000000000Z", testSHA256([]byte("empty PDF generation"))))
	return node, profile, int64(len(empty.Markdown))
}

func checkEmptyPDFChunkSettlement(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	node, profile, _ := seedOmissionOnlyPDF(t, s, false)
	profileFingerprint := profile.Fingerprint

	coverage, err := s.ProcessingCoverage(t.Context(), ProcessingCoverageScope{ContentVersionIDs: []string{node.CurrentVersionID}, ProcessingProfileFingerprint: profileFingerprint, Bindings: []ProcessingCoverageBinding{{BindingID: "chunk"}, {BindingID: "optional"}}})
	require.NoError(t, err)
	require.Equal(t, "complete", coverage.Embeddings[0].State)
	require.Equal(t, "unavailable", coverage.Embeddings[1].State)
	targets, err := s.MissingProcessingTargetsAfter(t.Context(), profileFingerprint, "", 4, 100)
	require.NoError(t, err)
	require.Contains(t, targets, DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name}, "original-file bindings still need work")
	targets, err = s.MissingProcessingTargetsAfter(t.Context(), profileFingerprint, "", 2, 100)
	require.NoError(t, err)
	require.NotContains(t, targets, DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name}, "both chunk bindings have a retained empty outcome")
	node, _ = mustReplace(t, s, node.ID, node.Revision, node.BlobHash, node.Size, node.MimeType)
	targets, err = s.MissingProcessingTargetsAfter(t.Context(), profileFingerprint, "", 2, 100)
	require.NoError(t, err)
	require.Contains(t, targets, DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name}, "a new source version needs its own outcome")
}

func checkScannedPDFReading(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	versions := seedRenditionCatalogVersions(t, s)
	versionID := versions[0]

	_, err := s.ScannedPDFReading(ctx, versionID, "")
	require.ErrorIs(t, err, ErrNotFound)

	publish := func(tag, providerID, publishedAt string, profile ProcessingProfileRecord) {
		build := catalogRenditionBuild(s, profile)
		if tag == "empty" {
			build.Units, build.LexicalSegments = nil, nil
			build.Completeness, build.PartialSuccess = document.EvidencePartial, true
		}
		build.ID = testSHA256([]byte("scanned-build-" + tag))
		build.ProviderOperationID = "op-" + tag
		build.ProviderReceipt = jsontext.Value(fmt.Sprintf(`{"provider_id":%q}`, providerID))
		require.NoError(t, s.StageRenditionBuild(ctx, build))
		attachment := RenditionAttachmentRecord{
			ID: testSHA256([]byte("scanned-att-" + tag)), VaultID: s.VaultID(),
			ContentVersionID: versionID, BuildID: build.ID, Profile: profile, AttachedAt: publishedAt,
		}
		_, err := s.PublishRendition(ctx, attachment, RenditionHeadRecord{
			ContentVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: attachment.ID, PublishedAt: publishedAt,
		})
		require.NoError(t, err)
	}

	typedProfile := catalogProcessingProfile(t, false)
	publish("typed", document.PDFTextProviderID, "2026-08-22T12:00:00.000000000Z", typedProfile)
	_, err = s.ScannedPDFReading(ctx, versionID, "")
	require.ErrorIs(t, err, ErrNotFound, "typed readings must be ignored")

	olderProfile := catalogProcessingProfile(t, true)
	publish("older", document.PDFPagesProviderID, "2026-08-22T10:00:00.000000000Z", olderProfile)
	got, err := s.ScannedPDFReading(ctx, versionID, "")
	require.NoError(t, err)
	assert.Equal(t, olderProfile.Fingerprint, got)

	newerProfile := embeddingCatalogProfile(t)
	publish("newer", document.PDFPagesProviderID, "2026-08-22T11:00:00.000000000Z", newerProfile)
	got, err = s.ScannedPDFReading(ctx, versionID, "")
	require.NoError(t, err)
	assert.Equal(t, newerProfile.Fingerprint, got, "latest published scanned reading wins without a current match")

	got, err = s.ScannedPDFReading(ctx, versionID, olderProfile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, olderProfile.Fingerprint, got, "current scanned reading wins over a newer one")

	got, err = s.ScannedPDFReading(ctx, versionID, typedProfile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, newerProfile.Fingerprint, got, "current typed profile is not returned as a scanned reading")

	empty := embeddingCatalogProfileVariant(t)
	publish("empty", document.PDFPagesProviderID, "2026-08-22T13:00:00.000000000Z", empty)
	got, err = s.ScannedPDFReading(ctx, versionID, empty.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, newerProfile.Fingerprint, got, "an empty current reading must not hide earlier text")
}
