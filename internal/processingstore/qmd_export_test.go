package processingstore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestQMDExportSourcesListsOnlyLiveCurrentSanitizedMarkdown(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
	}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))

	sources, err := s.QMDExportSources(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	source := sources[0]
	assert.Equal(t, s.VaultID(), source.VaultUID)
	assert.Equal(t, versions[0], source.ContentVersionID)
	assert.Equal(t, profile.Fingerprint, source.ProcessingProfileFingerprint)
	assert.Equal(t, attachment.ID, source.AttachmentID)
	assert.Equal(t, build.ID, source.BuildID)
	assert.Equal(t, storetest.CatalogMarkdownBlobHash, source.BlobSHA256)
	assert.Equal(t, storetest.CatalogMarkdownBlobHash, source.MarkdownChecksum)
	assert.Equal(t, int64(len(storetest.CatalogBlobContents[storetest.CatalogMarkdownBlobHash])), source.BlobSize)

	first, err := s.NodeViewByPath(t.Context(), "/synthetic-source-a.pdf")
	require.NoError(t, err)
	assert.Equal(t, first.Node.ID, source.NodeID)

	_, err = s.QMDExportSources(t.Context(), 0)
	require.Error(t, err)
	_, err = s.QMDExportSources(t.Context(), 100_001)
	require.Error(t, err)

	storetest.MustReplace(t, s, first.Node.ID, first.Node.Revision, storetest.FakeHash("b2"), 13, "application/pdf")
	active, err := s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, attachment.ID, active.Attachment.ID)
	sources, err = s.QMDExportSources(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, sources, "a historical version's head is not current export authority")
}

func TestQMDExportSourcesOmitsTrashedCurrentHead(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339()}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
	file, err := s.NodeViewByPath(t.Context(), "/synthetic-source-a.pdf")
	require.NoError(t, err)
	storetest.MustTrash(t, s, file.Node.ID, file.Node.Revision)
	sources, err := s.QMDExportSources(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, sources)
}

func TestQMDExportSourcesKeepsSeparateProfilesAndEnforcesMembershipLimit(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	first := storetest.CatalogProcessingProfile(t, false)
	second := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.Retrieval.LexicalLimit++
	})
	build := storetest.CatalogRenditionBuild(s, first)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	for i, profile := range []processingstore.ProcessingProfileRecord{first, second} {
		attachment := processingstore.RenditionAttachmentRecord{
			ID:      []string{storetest.CatalogAttachmentFirst, storetest.CatalogAttachmentSecond}[i],
			VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: build.ID,
			Profile: profile, AttachedAt: corestore.NowRFC3339(),
		}
		require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
	}
	sources, err := s.QMDExportSources(t.Context(), 2)
	require.NoError(t, err)
	require.Len(t, sources, 2)
	assert.Equal(t, sources[0].NodeID, sources[1].NodeID)
	assert.ElementsMatch(t, []string{first.Fingerprint, second.Fingerprint}, []string{
		sources[0].ProcessingProfileFingerprint, sources[1].ProcessingProfileFingerprint,
	})
	sources, err = s.QMDExportSources(t.Context(), 1)
	require.ErrorContains(t, err, "membership exceeds limit")
	assert.Nil(t, sources)
}

func TestRevalidateQMDExportCandidatesRequiresExactLiveAttachment(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339()}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
	sources, err := s.QMDExportSources(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, sources, 1)

	allowed, err := s.RevalidateQMDExportCandidates(t.Context(), sources, querystore.SearchOptions{})
	require.NoError(t, err)
	require.Len(t, allowed, 1)
	assert.Equal(t, sources[0].NodeID, allowed[0].NodeID)
	assert.Equal(t, versions[0], allowed[0].ContentVersionID)
	assert.Equal(t, "/synthetic-source-a.pdf", allowed[0].Path)
	assert.Positive(t, allowed[0].NodeRevision)
	assert.True(t, allowed[0].InScope)

	excluded, err := s.RevalidateQMDExportCandidates(t.Context(), sources, querystore.SearchOptions{MIMEType: "text/plain"})
	require.NoError(t, err, "an out-of-scope live document is not stale authority")
	require.Len(t, excluded, 1)
	assert.False(t, excluded[0].InScope)

	drifted := sources[0]
	drifted.AttachmentID = "different-attachment"
	_, err = s.RevalidateQMDExportCandidates(t.Context(), []processingstore.QMDExportSource{drifted}, querystore.SearchOptions{MIMEType: "text/plain"})
	require.ErrorIs(t, err, processingstore.ErrQMDExportAuthorityStale)

	file, err := s.NodeViewByPath(t.Context(), "/synthetic-source-a.pdf")
	require.NoError(t, err)
	storetest.MustTrash(t, s, file.Node.ID, file.Node.Revision)
	_, err = s.RevalidateQMDExportCandidates(t.Context(), sources, querystore.SearchOptions{})
	require.ErrorIs(t, err, processingstore.ErrQMDExportAuthorityStale)
}

func TestRevalidateQMDExportCandidatesFiltersUnknownMIME(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	file := storetest.MustFile(t, s, s.RootID(), "unknown-format", storetest.CatalogSourceHash, 20, "")
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: file.CurrentVersionID,
		BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
	}))
	sources, err := s.QMDExportSources(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	live, err := s.RevalidateQMDExportCandidates(t.Context(), sources, querystore.SearchOptions{MIMEType: "application/pdf"})
	require.NoError(t, err)
	require.Len(t, live, 1)
	assert.False(t, live[0].InScope)
}
