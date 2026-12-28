package processingstore_test

import (
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func citationForAttachment(t *testing.T, s *store.Store, attachmentID string) document.TextCitation {
	t.Helper()
	attachment, err := processingstore.LoadRenditionAttachment(t.Context(), s.DB, attachmentID)
	require.NoError(t, err)
	version := storetest.MustVersion(t, s, attachment.ContentVersionID)
	build, err := s.RenditionBuild(t.Context(), attachment.BuildID)
	require.NoError(t, err)
	vaultID, err := uuid.Parse(s.VaultID())
	require.NoError(t, err)
	versionID, err := uuid.Parse(version.ID)
	require.NoError(t, err)
	return document.TextCitation{
		Version: 1, VaultUID: vaultID, NodeID: version.NodeID, ContentVersionID: versionID,
		ContentSHA256: version.BlobHash, RenditionAttachmentID: attachmentID,
		BuildID: build.ID, RenditionSHA256: build.MarkdownChecksum, End: 3,
	}
}

func TestRetainedTextCitationAuthority(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"rename", "source replacement", "head replacement", "trash", "prune"} {
		t.Run(action, func(t *testing.T) {
			s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
			citation := citationForAttachment(t, s, attachmentID)
			artifact, err := s.RetainedTextCitation(t.Context(), citation)
			require.NoError(t, err)
			require.Equal(t, storetest.CatalogMarkdownBlobHash, artifact.BlobHash)
			require.Equal(t, int64(len(storetest.CatalogBlobContents[storetest.CatalogMarkdownBlobHash])), artifact.Size)
			switch action {
			case "rename":
				_, _, err = s.Move(t.Context(), citation.NodeID, s.RootID(), "renamed.pdf", corestore.UnconditionalRev)
			case "source replacement", "prune":
				_, _, err = s.ReplaceContent(t.Context(), citation.NodeID, corestore.UnconditionalRev,
					storetest.FakeHash("99"), 3, "text/plain")
			case "head replacement":
				build := storetest.CatalogRenditionBuild(s, profile)
				build.ID = storetest.FakeHash("98")
				for i := range build.Artifacts {
					build.Artifacts[i].ID += "_new"
				}
				for i := range build.Units {
					build.Units[i].ID += "_new"
				}
				for i := range build.LexicalSegments {
					build.LexicalSegments[i].ID += "_new"
					build.LexicalSegments[i].UnitID += "_new"
				}
				require.NoError(t, s.StageRenditionBuild(t.Context(), build))
				err = storetest.PublishRenditionForTest(t, s, processingstore.RenditionAttachmentRecord{
					ID: storetest.FakeHash("97"), VaultID: s.VaultID(), ContentVersionID: versionID,
					BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
				}, storetest.EmbeddingCatalogTime, storetest.FakeHash("96"))
			case "trash":
				_, _, err = s.Trash(t.Context(), citation.NodeID, corestore.UnconditionalRev)
			}
			require.NoError(t, err)
			if action == "prune" {
				_, err = s.PruneContentVersions(t.Context(), citation.NodeID, corestore.UnconditionalRev,
					store.VersionPruneSelector{VersionIDs: []string{versionID}}, true)
				require.NoError(t, err)
			}
			got, err := s.RetainedTextCitation(t.Context(), citation)
			if action == "trash" || action == "prune" {
				require.ErrorIs(t, err, document.ErrCitationUnavailable)
			} else {
				require.NoError(t, err)
				require.Equal(t, artifact, got)
			}
			if action == "trash" {
				_, _, err = s.Restore(t.Context(), citation.NodeID, corestore.UnconditionalRev)
				require.NoError(t, err)
				got, err = s.RetainedTextCitation(t.Context(), citation)
				require.NoError(t, err)
				require.Equal(t, artifact, got)
			}
			if action == "source replacement" || action == "head replacement" {
				_, _, err = s.CurrentRenditionByAttachment(t.Context(), citation.NodeID,
					versionID, citation.ContentSHA256, attachmentID)
				require.ErrorIs(t, err, corestore.ErrNotFound)
			}
		})
	}
}

func TestRetainedTextCitationMismatches(t *testing.T) {
	t.Parallel()
	s, _, _, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	citation := citationForAttachment(t, s, attachmentID)
	for name, change := range map[string]func(*document.TextCitation){
		"vault":      func(c *document.TextCitation) { c.VaultUID = uuid.New() },
		"node":       func(c *document.TextCitation) { c.NodeID = s.RootID() },
		"version":    func(c *document.TextCitation) { c.ContentVersionID = uuid.New() },
		"content":    func(c *document.TextCitation) { c.ContentSHA256 = strings.Repeat("e", 64) },
		"attachment": func(c *document.TextCitation) { c.RenditionAttachmentID = strings.Repeat("e", 64) },
		"build":      func(c *document.TextCitation) { c.BuildID = strings.Repeat("e", 64) },
		"rendition":  func(c *document.TextCitation) { c.RenditionSHA256 = strings.Repeat("e", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := citation
			change(&bad)
			_, err := s.RetainedTextCitation(t.Context(), bad)
			require.ErrorIs(t, err, document.ErrCitationUnavailable)
		})
	}
	build, err := s.RenditionBuild(t.Context(), citation.BuildID)
	require.NoError(t, err)
	build.ID = storetest.FakeHash("95")
	for i := range build.Artifacts {
		build.Artifacts[i].ID += "_dormant"
	}
	build.Units, build.LexicalSegments = nil, nil
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	citation.BuildID = build.ID
	_, err = s.RetainedTextCitation(t.Context(), citation)
	require.ErrorIs(t, err, document.ErrCitationUnavailable)
}

func TestRetainedTextCitationSuppression(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	citation := citationForAttachment(t, s, attachmentID)
	chunk := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), chunk))
	require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), processingstore.CurrentRenditionRoot{
		ID: "citation-embedding-pin", Kind: processingstore.RenditionRootBackupPin,
		TargetKind: processingstore.RenditionRootEmbeddingSet, TargetID: chunk.ID,
		FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime,
	}))
	version := storetest.MustVersion(t, s, versionID)
	other := storetest.MustFile(t, s, s.RootID(), "shared.pdf",
		version.BlobHash, version.Size, version.MimeType)
	otherAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.FakeHash("94"), VaultID: s.VaultID(), ContentVersionID: other.CurrentVersionID,
		BuildID: citation.BuildID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
	}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, otherAttachment, storetest.EmbeddingCatalogTime, storetest.FakeHash("93")))
	otherCitation := citationForAttachment(t, s, otherAttachment.ID)
	_, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{AttachmentIDs: []string{attachmentID}})
	require.NoError(t, err)
	_, err = processingstore.LoadRenditionAttachment(t.Context(), s.DB, attachmentID)
	require.NoError(t, err, "the embedding root must leave the purged attachment retained")
	_, err = s.RetainedTextCitation(t.Context(), citation)
	require.ErrorIs(t, err, document.ErrCitationUnavailable)
	_, err = s.RetainedTextCitation(t.Context(), otherCitation)
	require.NoError(t, err, "purge must not deny the unaffected shared attachment")
}

func TestRetainedTextChecksLegacySegments(t *testing.T) {
	t.Parallel()
	build := processingstore.RenditionBuildRecord{
		ProviderOperationID: processingstore.LegacyPlainTextProvider,
		MarkdownChecksum:    storetest.TestSHA256([]byte("one\ntwo")),
		LexicalSegments:     []processingstore.RenditionLexicalSegmentRecord{{Text: "one\n"}, {Text: "two"}},
	}
	text, err := build.RetainedText()
	require.NoError(t, err)
	require.Equal(t, "one\ntwo", string(text.Inline))

	build.LexicalSegments = build.LexicalSegments[:1]
	_, err = build.RetainedText()
	require.ErrorIs(t, err, document.ErrCitationIntegrity)
}

func TestLegacyCitationSurvivesEditAndRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "docbank.db")
	s, err := store.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	storetest.SeedLegacyMigrationRow(t, s, "notes.txt", "91", peoplestore.ExtractionResult{
		Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion,
		Status: processingstore.ExtractionOK, Text: "old notes",
	})
	report, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	node, err := s.NodeByPath(ctx, "/notes.txt")
	require.NoError(t, err)
	view, err := s.ActiveRendition(ctx, node.CurrentVersionID, report.ProfileFingerprint)
	require.NoError(t, err)
	citation := citationForAttachment(t, s, view.Attachment.ID)
	_, _, err = s.ReplaceContent(ctx, node.ID, node.Revision, storetest.FakeHash("92"), 9, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.Close())
	s, err = store.Open(ctx, path)
	require.NoError(t, err)

	_, err = s.ActiveRendition(ctx, node.CurrentVersionID, report.ProfileFingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	text, err := s.RetainedTextCitation(ctx, citation)
	require.NoError(t, err)
	require.Equal(t, "old", string(text.Inline[citation.Start:citation.End]))
}
