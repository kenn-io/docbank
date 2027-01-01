package processing

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"
	"testing/synctest"
	"uuid"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestResolveRenditionsSharedPDF(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		f := newPublicationFixture(t)
		provider := newWorkerProvider(t)
		stored := workerProcessingProfile(t, provider.Descriptor())
		var profile document.ProcessingProfileV1
		require.NoError(t, json.Unmarshal(stored.CanonicalProfile, &profile))
		profile.Rendition.TrustBoundary = string(provider.Descriptor().TrustBoundary)
		alternate := profile
		descriptor := embeddingWorkerDescriptor(t)
		var embedding document.ProcessingProfileV1
		require.NoError(t, json.Unmarshal(embeddingWorkerProfile(t, descriptor).CanonicalProfile, &embedding))
		alternate.Embeddings = embedding.Embeddings[1:]
		embedder := &embeddingWorkerProvider{descriptor: descriptor}
		embedders := map[string]document.EmbeddingProvider{"direct": embedder}
		changed := alternate
		rendition := *alternate.Rendition
		rendition.UploadOptionsFingerprint = processingHash("new recipe")
		changed.Rendition = &rendition
		s := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{
			"pdf":       {Profile: profile, RenditionProvider: provider},
			"alternate": {Profile: alternate, RenditionProvider: provider, EmbeddingProviders: embedders},
			"changed":   {Profile: changed, RenditionProvider: provider, EmbeddingProviders: embedders},
		}})
		blob := mustWriteBlob(t, f.blobs, bytes.NewReader(mediatest.PDF()))
		var selectors []Selector
		for _, name := range []string{"first.pdf", "second.pdf"} {
			node := mustFile(t, f.catalog, f.catalog.RootID(), name, blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
			selectors = append(selectors, Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "pdf"})
		}
		query := ResolveRenditionsRequest{Profile: "pdf", SHA256: blob.Hash, Size: &blob.Size}
		resolve := func() []RenditionResolution {
			t.Helper()
			page, err := s.ResolveRenditions(ctx, query)
			require.NoError(t, err)
			require.Len(t, page.Items, 2)
			for _, item := range page.Items {
				encoded, err := json.Marshal(item)
				require.NoError(t, err)
				if item.State != "ready" {
					require.NotContains(t, string(encoded), `"warnings"`)
				}
			}
			return page.Items
		}
		release := make(chan struct{})
		done := make(chan error, 2)
		for i, sel := range selectors {
			plan := mustPlan(t, s, sel)
			queued := make(chan struct{})
			go func() {
				_, err := s.StartWithProgress(ctx, StartRequest{Selector: sel, PlanFingerprint: plan.Fingerprint, Consent: true}, func(Job) { close(queued); <-release })
				done <- err
			}()
			select {
			case <-queued:
			case err := <-done:
				t.Fatalf("failed to queue: %v", err)
			}
			items := resolve()
			require.Len(t, items, 2)
			require.Equal(t, "processing", items[0].State)
			if i == 0 {
				require.Equal(t, "missing", items[1].State)
			} else {
				require.Equal(t, "processing", items[1].State)
			}
		}
		close(release)
		for range 2 {
			require.NoError(t, <-done)
		}
		require.Equal(t, 1, provider.calls)
		items := resolve()
		require.Len(t, items, 2)
		for i, item := range items {
			require.Equal(t, "ready", item.State)
			require.Contains(t, item.Warnings, "degraded_provenance")
			require.NotNil(t, item.Reference)
			require.Equal(t, selectors[i].NodeID, item.Reference.NodeID)
			require.Equal(t, selectors[i].ContentVersionID, item.Reference.ContentVersionID)
			w, err := s.RenditionTextWindow(ctx, RenditionWindowRequest{VaultUID: item.Reference.VaultUID, NodeID: item.NodeID, ContentVersionID: item.ContentVersionID, AttachmentID: item.Reference.RenditionAttachmentID})
			require.NoError(t, err)
			require.Contains(t, w.Text, "Synthetic worker output")
		}
		first, second := *items[0].Reference, *items[1].Reference
		require.Equal(t, first.BuildID, second.BuildID)
		require.NotEqual(t, first.RenditionAttachmentID, second.RenditionAttachmentID)
		query.Profile = "alternate"
		reused := resolve()
		require.Len(t, reused, 2)
		require.NotNil(t, reused[0].Reference)
		require.Equal(t, first.BuildID, reused[0].Reference.BuildID)
		query.Profile = "changed"
		require.Equal(t, "missing", resolve()[0].State)
		query.Profile = "pdf"
		lateNode := mustFile(t, f.catalog, f.catalog.RootID(), "later.pdf", blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
		lateSelector := Selector{NodeID: lateNode.ID, ContentVersionID: lateNode.CurrentVersionID, Profile: "pdf"}
		lateQuery := ResolveRenditionsRequest{Profile: "pdf", NodeID: lateNode.ID, ContentVersionID: lateNode.CurrentVersionID}
		latePage, err := s.ResolveRenditions(ctx, lateQuery)
		require.NoError(t, err)
		require.Len(t, latePage.Items, 1)
		require.Equal(t, "missing", latePage.Items[0].State)
		plan := mustPlan(t, s, lateSelector)
		_, err = s.StartWithProgress(ctx, StartRequest{Selector: lateSelector, PlanFingerprint: plan.Fingerprint, Consent: true}, func(Job) {})
		require.NoError(t, err)
		latePage, err = s.ResolveRenditions(ctx, lateQuery)
		require.NoError(t, err)
		require.Len(t, latePage.Items, 1)
		require.Equal(t, "ready", latePage.Items[0].State)
		require.NotNil(t, latePage.Items[0].Reference)
		require.Equal(t, first.BuildID, latePage.Items[0].Reference.BuildID)
		require.NotEqual(t, first.RenditionAttachmentID, latePage.Items[0].Reference.RenditionAttachmentID)
		require.Equal(t, 1, provider.calls)
		query.Limit = 1
		walk, err := s.ResolveRenditions(ctx, query)
		require.NoError(t, err)
		require.Equal(t, first.NodeID, walk.Items[0].NodeID)
		require.NotNil(t, walk.NextAfterNodeID)
		query.AfterNodeID = *walk.NextAfterNodeID
		node := mustNode(t, f.catalog, first.NodeID)
		moved, _, err := f.catalog.Move(ctx, node.ID, f.catalog.RootID(), "renamed.pdf", node.Revision)
		require.NoError(t, err)
		mustTrash(t, f.catalog, moved.ID, moved.Revision)
		walk, err = s.ResolveRenditions(ctx, query)
		require.NoError(t, err)
		require.Equal(t, second.NodeID, walk.Items[0].NodeID)
		require.NotNil(t, walk.NextAfterNodeID)
		query.AfterNodeID = *walk.NextAfterNodeID
		walk, err = s.ResolveRenditions(ctx, query)
		require.NoError(t, err)
		require.Equal(t, lateNode.ID, walk.Items[0].NodeID)
		require.Nil(t, walk.NextAfterNodeID)
		_, err = s.RenditionTextWindow(ctx, RenditionWindowRequest{VaultUID: second.VaultUID, NodeID: second.NodeID, ContentVersionID: second.ContentVersionID, AttachmentID: second.RenditionAttachmentID})
		require.NoError(t, err)
		require.Equal(t, 1, provider.calls)
		build, err := f.catalog.RenditionBuild(ctx, first.BuildID)
		require.NoError(t, err)
		build.Warnings = []string{"degraded_provenance", strings.Repeat("x", 1100), strings.Repeat("y", 1100)}
		require.NoError(t, processingstore.ValidateRenditionBuildRecord(build))
		warnings, err := json.Marshal(build.Warnings)
		require.NoError(t, err)
		require.Greater(t, len(warnings), 2048)
		db, err := corestore.DefaultSQLiteDriver().Open(f.databasePath, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		// Seed stored provider warnings without changing immutable production writes.
		_, err = db.ExecContext(ctx, "DROP TRIGGER rendition_builds_immutable_update")
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, "UPDATE rendition_builds SET warnings_json=? WHERE build_id=?", string(warnings), build.ID)
		require.NoError(t, err)
		page, err := s.ResolveRenditions(ctx, query)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		bounded := page.Items[0].Warnings
		require.NotEmpty(t, bounded)
		require.Equal(t, "warnings_truncated", bounded[len(bounded)-1])
		encoded, err := json.Marshal(bounded)
		require.NoError(t, err)
		require.LessOrEqual(t, len(encoded), 2048)
	})
}

func TestResolveRenditionsVisibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newMediaStateFixture(t)
	s := f.service
	receipt := mustSubmitSuppliedMedia(t, s, f.suppliedRequest(uuid.New().String(), nil))
	job := f.enqueue(t, f.selector)
	require.NoError(t, f.run(t, job.ID))
	q := ResolveRenditionsRequest{Profile: "speech", NodeID: f.selector.NodeID, ContentVersionID: f.version.ID}
	page, err := s.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Items[0].Reference)
	ref := *page.Items[0].Reference
	_, err = s.RenditionTextWindow(ctx, RenditionWindowRequest{VaultUID: ref.VaultUID, NodeID: ref.NodeID, ContentVersionID: ref.ContentVersionID, AttachmentID: ref.RenditionAttachmentID})
	require.NoError(t, err)
	citation := document.TextCitation{Version: 1, VaultUID: uuid.MustParse(ref.VaultUID), NodeID: ref.NodeID,
		ContentVersionID: uuid.MustParse(ref.ContentVersionID), ContentSHA256: ref.ContentSHA256,
		RenditionAttachmentID: ref.RenditionAttachmentID, BuildID: ref.BuildID, RenditionSHA256: ref.RenditionSHA256, End: 1}
	_, err = s.ResolveTextCitation(ctx, citation)
	require.NoError(t, err)
	outline, err := s.GetTextOutline(ctx, document.TextOutlineRequest{Citation: citation})
	require.NoError(t, err)
	section := document.TextSectionRequest{Citation: citation, Section: outline.EnclosingSection, MaxChars: 100}
	_, err = s.ReadTextSection(ctx, section)
	require.NoError(t, err)
	_, err = s.RevokeMediaOccurrence(ctx, uuid.New().String(), receipt.OccurrenceID, "1")
	require.NoError(t, err)
	t.Run("saved quotation", func(t *testing.T) {
		_, err := s.ResolveTextCitation(ctx, citation)
		require.ErrorIs(t, err, document.ErrCitationUnavailable)
	})
	t.Run("saved outline", func(t *testing.T) {
		_, err := s.GetTextOutline(ctx, document.TextOutlineRequest{Citation: citation})
		require.ErrorIs(t, err, document.ErrCitationUnavailable)
	})
	t.Run("saved section", func(t *testing.T) {
		_, err := s.ReadTextSection(ctx, section)
		require.ErrorIs(t, err, document.ErrCitationUnavailable)
	})
	t.Run("selector", func(t *testing.T) {
		result, err := s.Rendition(ctx, f.selector, 0)
		if err == nil {
			_ = result.Reader.Close()
		}
		require.ErrorIs(t, err, corestore.ErrNotFound)
	})
	t.Run("attachment", func(t *testing.T) {
		result, err := s.RenditionByAttachment(ctx, ref.RenditionAttachmentID, 0)
		if err == nil {
			_ = result.Reader.Close()
		}
		require.ErrorIs(t, err, corestore.ErrNotFound)
	})
	_, err = s.RenditionTextWindow(ctx, RenditionWindowRequest{VaultUID: ref.VaultUID, NodeID: ref.NodeID, ContentVersionID: ref.ContentVersionID, AttachmentID: ref.RenditionAttachmentID})
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.RenditionTextWindow(ctx, RenditionWindowRequest{VaultUID: ref.VaultUID, NodeID: ref.NodeID, ContentVersionID: ref.ContentVersionID, AttachmentID: ref.RenditionAttachmentID})
	require.ErrorIs(t, err, corestore.ErrNotFound)
	page, err = s.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	hash := ResolveRenditionsRequest{Profile: "speech", SHA256: f.version.BlobHash, Size: &f.version.Size, Limit: 1}
	page, err = s.ResolveRenditions(ctx, hash)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	other, _ := f.addWAV(t, "other.wav", mediatest.WAV())
	page, err = s.ResolveRenditions(ctx, hash)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Len(t, page.Items, 1)
	require.Equal(t, other.ID, page.Items[0].ContentVersionID)
	hash.SHA256 = processingHash("absent")
	page, err = s.ResolveRenditions(ctx, hash)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	hash.Size = nil
	_, err = s.ResolveRenditions(ctx, hash)
	require.ErrorIs(t, err, ErrInvalidResolution)
	empty := storeFile(t, f.catalog, f.blobs, "empty.txt", nil, "text/plain")
	hash.SHA256, hash.Size = empty.BlobHash, new(int64)
	page, err = s.ResolveRenditions(ctx, hash)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
}

func TestResolveRenditionsReportsReplacedVersion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newMediaStateFixture(t)
	q := ResolveRenditionsRequest{Profile: "speech", NodeID: f.selector.NodeID, ContentVersionID: f.version.ID}
	node := mustNode(t, f.catalog, q.NodeID)
	mustReplace(t, f.catalog, node.ID, node.Revision, node.BlobHash, node.Size, node.MimeType)
	page, err := f.service.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Len(t, page.Items, 1)
	require.Equal(t, "stale", page.Items[0].State)
	require.Nil(t, page.Items[0].Reference)
	hash := ResolveRenditionsRequest{Profile: "speech", SHA256: node.BlobHash, Size: &node.Size}
	page, err = f.service.ResolveRenditions(ctx, hash)
	require.NoError(t, err)
	for _, item := range page.Items {
		require.NotEqual(t, q.ContentVersionID, item.ContentVersionID)
	}
}

func TestResolutionWarningsFitsFullPage(t *testing.T) {
	t.Parallel()
	for _, warning := range []string{strings.Repeat("x", 4096), strings.Repeat("\\\"", 2048), strings.Repeat("\x01", 4096), strings.Repeat("\\", 100)} {
		warnings := make([]string, 256)
		for i := range warnings {
			warnings[i] = warning
		}
		bounded := resolutionWarnings(warnings)
		require.Equal(t, "warnings_truncated", bounded[len(bounded)-1])
		page := RenditionResolutionPage{Items: make([]RenditionResolution, 100)}
		for i := range page.Items {
			page.Items[i] = RenditionResolution{NodeID: int64(i + 1), ContentVersionID: "22222222-2222-4222-8222-222222222222", ContentSHA256: strings.Repeat("a", 64), State: "ready", Completeness: "degraded_provenance", Warnings: bounded, Reference: &RenditionReference{VaultUID: "11111111-1111-4111-8111-111111111111", NodeID: int64(i + 1), ContentVersionID: "22222222-2222-4222-8222-222222222222", ContentSHA256: strings.Repeat("a", 64), RenditionAttachmentID: strings.Repeat("b", 64), BuildID: strings.Repeat("c", 64), RenditionSHA256: strings.Repeat("d", 64)}}
		}
		encoded, err := json.Marshal(page)
		require.NoError(t, err)
		require.Less(t, len(encoded), 1<<20)
		wire, err := json.Marshal(&sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(encoded)}}, StructuredContent: page})
		require.NoError(t, err)
		require.Less(t, len(wire), 1<<20)
	}
	require.Equal(t, []string{"degraded_provenance", "truncated"}, resolutionWarnings([]string{"degraded_provenance", "truncated"}))
}
