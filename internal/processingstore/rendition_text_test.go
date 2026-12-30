package processingstore_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkResolveRenditionTextReportsExactFailedAttempts(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, operator := range []bool{false, true} {
		t.Run(fmt.Sprintf("operator_required=%t", operator), func(t *testing.T) {
			s := open(t)
			storetest.SeedRenditionCatalogVersions(t, s)
			profile := storetest.CatalogProcessingProfile(t, false)
			node := storetest.MustFile(t, s, s.RootID(), "failed-source.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
			storetest.CollectionCoverageFail(t, s, node, profile, operator)
			binding := processingstore.RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision,
				ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash,
				SourceSize: node.Size, ProfileFingerprint: profile.Fingerprint}
			_, err := s.ResolveRenditionText(t.Context(), binding)
			require.ErrorIs(t, err, processingstore.ErrRenditionTextFailed)

			otherProfile := binding
			otherProfile.ProfileFingerprint = storetest.CatalogProcessingProfile(t, true).Fingerprint
			_, err = s.ResolveRenditionText(t.Context(), otherProfile)
			require.ErrorIs(t, err, corestore.ErrNotFound)

			storetest.CollectionCoveragePublish(t, s, node, profile, "complete")
			_, err = s.ResolveRenditionText(t.Context(), binding)
			require.NoError(t, err, "retained readable text takes precedence over a failed attempt")

			replaced, version := storetest.MustReplace(t, s, node.ID, node.Revision, node.BlobHash, node.Size, node.MimeType)
			binding.NodeRevision, binding.ContentVersionID = replaced.Revision, version.ID
			_, err = s.ResolveRenditionText(t.Context(), binding)
			require.ErrorIs(t, err, corestore.ErrNotFound, "same bytes in a new version must not inherit the old failure")
		})
	}
}

func checkResolveRenditionTextBindsLiveNodeSourceHeadAndGeneration(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	generationID := storetest.TestSHA256([]byte("rendition-text-generation"))
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, attachment, "2026-08-22T10:01:00.000000000Z", generationID,
	))
	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")

	view, err := s.ResolveRenditionText(t.Context(), processingstore.RenditionTextBinding{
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
	assert.Equal(t, storetest.CatalogMarkdownBlobHash, view.Artifact.BlobHash)
}

func TestResolveRenditionTextRejectsEveryChangedAuthority(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	generationID := storetest.TestSHA256([]byte("rendition-text-generation"))
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, attachment, "2026-08-22T10:01:00.000000000Z", generationID,
	))
	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	valid := processingstore.RenditionTextBinding{
		NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: versions[0],
		SourceSHA256: node.BlobHash, SourceSize: node.Size,
		ProfileFingerprint: profile.Fingerprint, GenerationID: generationID,
		AttachmentID: attachment.ID, BuildID: build.ID,
	}

	for name, mutate := range map[string]func(*processingstore.RenditionTextBinding){
		"node revision": func(value *processingstore.RenditionTextBinding) { value.NodeRevision++ },
		"source hash": func(value *processingstore.RenditionTextBinding) {
			value.SourceSHA256 = storetest.TestSHA256([]byte("wrong source"))
		},
		"source size": func(value *processingstore.RenditionTextBinding) { value.SourceSize++ },
		"attachment": func(value *processingstore.RenditionTextBinding) {
			value.AttachmentID = storetest.TestSHA256([]byte("wrong attachment"))
		},
		"build": func(value *processingstore.RenditionTextBinding) {
			value.BuildID = storetest.TestSHA256([]byte("wrong build"))
		},
		"generation": func(value *processingstore.RenditionTextBinding) {
			value.GenerationID = storetest.TestSHA256([]byte("wrong generation"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := valid
			mutate(&changed)
			_, err := s.ResolveRenditionText(t.Context(), changed)
			require.ErrorIs(t, err, processingstore.ErrRenditionTextStale)
		})
	}
}

func TestResolveRenditionTextDoesNotTreatMissingSegmentsAsVerifiedEmptyMarkdown(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	build.LexicalSegments = nil
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment,
		"2026-08-22T10:01:00.000000000Z", storetest.TestSHA256([]byte("empty-check-generation"))))
	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	_, err := s.ResolveRenditionText(t.Context(), processingstore.RenditionTextBinding{NodeID: node.ID,
		NodeRevision: node.Revision, ContentVersionID: versions[0], SourceSHA256: node.BlobHash,
		SourceSize: node.Size, ProfileFingerprint: profile.Fingerprint})
	require.ErrorIs(t, err, processingstore.ErrRenditionTextUnavailable)
}

func TestResolveRenditionTextIgnoresFailedPhotoDescriptions(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "described.jpg")
	node := storetest.MustNode(t, s, asset.Files[0].NodeID)
	request := storetest.PhotoDescriptionJobRequest(t, s, node.CurrentVersionID, storetest.ProducerB, false)
	storetest.GrantRenditionJobConsent(t, s, request)
	at := time.Now().UTC().Add(time.Minute)
	_, _, claim := storetest.StartPhotoDescription(t, s, request, at)
	require.NoError(t, s.MarkRenditionJobFailed(ctx, claim, processingstore.RenditionFailureTerminal, at.Add(time.Second)))

	_, err := s.ResolveRenditionText(ctx, processingstore.RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision,
		ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash, SourceSize: node.Size,
		ProfileFingerprint: request.Profile.Fingerprint})
	require.ErrorIs(t, err, corestore.ErrNotFound, "a description never produces text, so its failure is not a text failure")
}

func checkResolveRenditionTextOmissionOnlyPDF(t *testing.T, open func(*testing.T) *store.Store) {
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
			view, err := s.ResolveRenditionText(t.Context(), processingstore.RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash, SourceSize: node.Size, ProfileFingerprint: profile.Fingerprint})
			if test.corrupt {
				require.ErrorIs(t, err, processingstore.ErrRenditionTextUnavailable)
				return
			}
			require.NoError(t, err)
			require.True(t, view.Empty)
			require.NotNil(t, view.Artifact)
			require.Equal(t, artifactSize, view.Artifact.Size)
		})
	}
}

func seedOmissionOnlyPDF(t *testing.T, s *store.Store, corrupt bool) (corestore.Node, processingstore.ProcessingProfileRecord, int64) {
	t.Helper()
	storetest.SeedRenditionCatalogVersions(t, s)
	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	profile := storetest.EmbeddingCatalogProfile(t)
	build := storetest.CatalogRenditionBuild(s, profile)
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
	build.MarkdownChecksum = storetest.TestSHA256(empty.Markdown)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, build.MarkdownChecksum, int64(len(empty.Markdown)))
	}))
	for i := range build.Artifacts {
		if build.Artifacts[i].Role == processingstore.CatalogArtifactSanitizedMarkdown {
			build.Artifacts[i].Checksum = build.MarkdownChecksum
			build.Artifacts[i].BlobHash = build.MarkdownChecksum
			build.Artifacts[i].Size = int64(len(empty.Markdown))
		}
	}
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, "2026-08-22T10:01:00.000000000Z", storetest.TestSHA256([]byte("empty PDF generation"))))
	return node, profile, int64(len(empty.Markdown))
}

func checkEmptyPDFChunkSettlement(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	node, profile, _ := seedOmissionOnlyPDF(t, s, false)
	profileFingerprint := profile.Fingerprint

	coverage, err := s.ProcessingCoverage(t.Context(), processingstore.ProcessingCoverageScope{ContentVersionIDs: []string{node.CurrentVersionID}, ProcessingProfileFingerprint: profileFingerprint, Bindings: []processingstore.ProcessingCoverageBinding{{BindingID: "chunk"}, {BindingID: "optional"}}})
	require.NoError(t, err)
	require.Equal(t, "complete", coverage.Embeddings[0].State)
	require.Equal(t, "unavailable", coverage.Embeddings[1].State)
	targets, err := s.MissingProcessingTargetsAfter(t.Context(), profileFingerprint, "", 4, 100)
	require.NoError(t, err)
	require.Contains(t, targets, processingstore.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name}, "original-file bindings still need work")
	targets, err = s.MissingProcessingTargetsAfter(t.Context(), profileFingerprint, "", 2, 100)
	require.NoError(t, err)
	require.NotContains(t, targets, processingstore.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name}, "both chunk bindings have a retained empty outcome")
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, node.BlobHash, node.Size, node.MimeType)
	targets, err = s.MissingProcessingTargetsAfter(t.Context(), profileFingerprint, "", 2, 100)
	require.NoError(t, err)
	require.Contains(t, targets, processingstore.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name}, "a new source version needs its own outcome")
}
