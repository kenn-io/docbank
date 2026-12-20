package processing

import (
	"bytes"
	"encoding/json/v2"
	"testing"
	"testing/synctest"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/store"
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
		s, err := NewService(ctx, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{
			"pdf":       {Profile: profile, RenditionProvider: provider},
			"alternate": {Profile: alternate, RenditionProvider: provider, EmbeddingProviders: embedders},
			"changed":   {Profile: changed, RenditionProvider: provider, EmbeddingProviders: embedders},
		}})
		require.NoError(t, err)
		blob, err := f.blobs.WriteDetailedContext(ctx, bytes.NewReader(mediatest.PDF()))
		require.NoError(t, err)
		var selectors []Selector
		for _, name := range []string{"first.pdf", "second.pdf"} {
			node, err := f.catalog.CreateFile(ctx, f.catalog.RootID(), name, blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
			require.NoError(t, err)
			selectors = append(selectors, Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "pdf"})
		}
		query := ResolveRenditionsRequest{Profile: "pdf", SHA256: blob.Hash, Size: &blob.Size}
		resolve := func() []RenditionResolution {
			t.Helper()
			page, err := s.ResolveRenditions(ctx, query)
			require.NoError(t, err)
			require.Len(t, page.Items, page.Total)
			return page.Items
		}
		release := make(chan struct{})
		done := make(chan error, 2)
		for i, sel := range selectors {
			plan, err := s.Plan(ctx, sel)
			require.NoError(t, err)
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
			require.NotNil(t, item.Reference)
			require.Equal(t, selectors[i].NodeID, item.Reference.NodeID)
			require.Equal(t, selectors[i].ContentVersionID, item.Reference.ContentVersionID)
			w, err := s.ReadEvidenceWindow(ctx, *item.Reference)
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
		lateNode, err := f.catalog.CreateFile(ctx, f.catalog.RootID(), "later.pdf", blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
		require.NoError(t, err)
		lateSelector := Selector{NodeID: lateNode.ID, ContentVersionID: lateNode.CurrentVersionID, Profile: "pdf"}
		lateQuery := ResolveRenditionsRequest{Profile: "pdf", NodeID: lateNode.ID, ContentVersionID: lateNode.CurrentVersionID}
		latePage, err := s.ResolveRenditions(ctx, lateQuery)
		require.NoError(t, err)
		require.Len(t, latePage.Items, 1)
		require.Equal(t, "missing", latePage.Items[0].State)
		plan, err := s.Plan(ctx, lateSelector)
		require.NoError(t, err)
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
		node, err := f.catalog.NodeByID(ctx, first.NodeID)
		require.NoError(t, err)
		moved, _, err := f.catalog.Move(ctx, node.ID, f.catalog.RootID(), "renamed.pdf", node.Revision)
		require.NoError(t, err)
		_, _, err = f.catalog.Trash(ctx, moved.ID, moved.Revision)
		require.NoError(t, err)
		require.Equal(t, items[1], resolve()[0])
		_, err = s.ReadEvidenceWindow(ctx, second)
		require.NoError(t, err)
		require.Equal(t, 1, provider.calls)
	})
}

func TestResolveRenditionsVisibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newMediaStateFixture(t)
	s := f.service
	receipt, err := s.SubmitSuppliedMedia(ctx, f.suppliedRequest(uuid.New().String(), nil))
	require.NoError(t, err)
	job := f.enqueue(t, f.selector)
	require.NoError(t, f.run(t, job.ID))
	q := ResolveRenditionsRequest{Profile: "speech", NodeID: f.selector.NodeID, ContentVersionID: f.version.ID}
	page, err := s.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Items[0].Reference)
	ref := *page.Items[0].Reference
	_, err = s.ReadEvidenceWindow(ctx, ref)
	require.NoError(t, err)
	_, err = s.RevokeMediaOccurrence(ctx, uuid.New().String(), receipt.OccurrenceID, "1")
	require.NoError(t, err)
	t.Run("selector", func(t *testing.T) {
		result, err := s.Rendition(ctx, f.selector, 0)
		if err == nil {
			_ = result.Reader.Close()
		}
		require.ErrorIs(t, err, store.ErrNotFound)
	})
	t.Run("attachment", func(t *testing.T) {
		result, err := s.RenditionByAttachment(ctx, ref.RenditionAttachmentID, 0)
		if err == nil {
			_ = result.Reader.Close()
		}
		require.ErrorIs(t, err, store.ErrNotFound)
	})
	_, err = s.ReadEvidenceWindow(ctx, ref)
	require.ErrorIs(t, err, ErrEvidenceUnavailable)
	_, err = s.RenditionTextWindow(ctx, RenditionWindowRequest{VaultUID: ref.VaultUID, NodeID: ref.NodeID, ContentVersionID: ref.ContentVersionID, AttachmentID: ref.RenditionAttachmentID})
	require.ErrorIs(t, err, store.ErrNotFound)
	page, err = s.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Zero(t, page.Total)
	hash := ResolveRenditionsRequest{Profile: "speech", SHA256: f.version.BlobHash, Size: &f.version.Size, Limit: 1}
	page, err = s.ResolveRenditions(ctx, hash)
	require.NoError(t, err)
	require.Zero(t, page.Total)
	other, _ := f.addWAV(t, "other.wav", mediatest.WAV())
	page, err = s.ResolveRenditions(ctx, hash)
	require.NoError(t, err)
	require.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	require.Equal(t, other.ID, page.Items[0].ContentVersionID)
	hash.SHA256 = processingHash("absent")
	page, err = s.ResolveRenditions(ctx, hash)
	require.NoError(t, err)
	require.Zero(t, page.Total)
	hash.Size = nil
	_, err = s.ResolveRenditions(ctx, hash)
	require.ErrorIs(t, err, ErrInvalidResolution)
	emptyBlob, err := f.blobs.WriteDetailedContext(ctx, bytes.NewReader(nil))
	require.NoError(t, err)
	empty, err := f.catalog.CreateFile(ctx, f.catalog.RootID(), "empty.txt", emptyBlob.Hash, emptyBlob.Size, "text/plain", processingBlobPhysical(t, emptyBlob))
	require.NoError(t, err)
	hash.SHA256, hash.Size = empty.BlobHash, new(int64)
	page, err = s.ResolveRenditions(ctx, hash)
	require.NoError(t, err)
	require.Equal(t, 1, page.Total)
}

func TestResolveRenditionsReportsReplacedVersion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newMediaStateFixture(t)
	q := ResolveRenditionsRequest{Profile: "speech", NodeID: f.selector.NodeID, ContentVersionID: f.version.ID}
	node, err := f.catalog.NodeByID(ctx, q.NodeID)
	require.NoError(t, err)
	_, _, err = f.catalog.ReplaceContent(ctx, node.ID, node.Revision, node.BlobHash, node.Size, node.MimeType)
	require.NoError(t, err)
	page, err := f.service.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	require.Equal(t, "stale", page.Items[0].State)
	require.Nil(t, page.Items[0].Reference)
}

func TestResolveRenditionsRevokedInput(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newCaptionFixture(t, "caption-reference", newPublicationFixture(t))
	queued := f.caption(t, f.remote.OccurrenceID, "private caption")
	runLoomRenditionJob(t, f.captions, queued.JobID)
	v, err := f.fixture.catalog.ContentVersionByID(ctx, f.videoReceipt.ContentVersionID)
	require.NoError(t, err)
	q := ResolveRenditionsRequest{NodeID: v.NodeID, ContentVersionID: v.ID, Profile: f.profile}
	page, err := f.captions.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Items[0].Reference)
	ref := *page.Items[0].Reference
	visible, err := f.captions.DeclareMediaOccurrence(ctx, uuid.New().String(), f.remote.SourceID, MediaOccurrenceInput{Ref: "still-visible", Revision: "1"})
	require.NoError(t, err)
	_, err = f.captions.RevokeMediaOccurrence(ctx, uuid.New().String(), f.remote.OccurrenceID, "1")
	require.NoError(t, err)
	page, err = f.captions.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "missing", page.Items[0].State)
	_, err = f.captions.ReadEvidenceWindow(ctx, ref)
	require.ErrorIs(t, err, ErrEvidenceUnavailable)
	_, err = f.captions.RenditionByAttachment(ctx, ref.RenditionAttachmentID, 0)
	require.ErrorIs(t, err, store.ErrNotFound)
	replacement := f.caption(t, visible.OccurrenceID, "replacement caption")
	page, err = f.captions.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "processing", page.Items[0].State)
	require.Nil(t, page.Items[0].Reference)
	runLoomRenditionJob(t, f.captions, replacement.JobID)
	page, err = f.captions.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Equal(t, "ready", page.Items[0].State)
}
