package processing

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/store"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

func TestResolveRenditionsKeepsImportedWarningsAndPagesBySize(t *testing.T) {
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
		var metadata bytes.Buffer
		require.NoError(t, f.catalog.ExportMetadata(ctx, &metadata))
		lines := bytes.Split(metadata.Bytes(), []byte("\n"))
		changedRows := 0
		for i, line := range lines {
			var row map[string]any
			if json.Unmarshal(line, &row) != nil || row["type"] != "rendition_build" {
				continue
			}
			warnings := make([]string, 256)
			for j := range warnings {
				warnings[j] = strings.Repeat("w", 4096)
			}
			warnings[0] = strings.Repeat(`\`, 2046)
			oldWarnings, err := json.Marshal(row["warnings"])
			require.NoError(t, err)
			newWarnings, err := json.Marshal(warnings)
			require.NoError(t, err)
			oldField := append([]byte(`"warnings":`), oldWarnings...)
			newField := append([]byte(`"warnings":`), newWarnings...)
			require.Contains(t, string(line), string(oldField))
			lines[i] = bytes.Replace(line, oldField, newField, 1)
			changedRows++
		}
		require.Equal(t, 1, changedRows)
		restored, err := store.Open(ctx, filepath.Join(t.TempDir(), "restored.db"))
		require.NoError(t, err)
		defer func() { require.NoError(t, restored.Close()) }()
		require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(bytes.Join(lines, []byte("\n")))))
		require.NoError(t, restored.ValidateMetadata(ctx))
		s2, err := NewService(ctx, ServiceConfig{Catalog: restored, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"pdf": {Profile: profile, RenditionProvider: provider}}})
		require.NoError(t, err)
		page, err := s2.ResolveRenditions(ctx, ResolveRenditionsRequest{Profile: "pdf", NodeID: selectors[0].NodeID, ContentVersionID: selectors[0].ContentVersionID})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, "ready", page.Items[0].State)
		want := make([]string, 256)
		for i := range want {
			want[i] = strings.Repeat("w", 4096)
		}
		want[0] = strings.Repeat(`\`, 2046)
		require.Equal(t, want, page.Items[0].Warnings)
	})
}

func TestResolveRenditionsPagesLongLinksBySize(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		f := newPublicationFixture(t)
		provider := newWorkerProvider(t)
		stored := workerProcessingProfile(t, provider.Descriptor())
		var profile document.ProcessingProfileV1
		require.NoError(t, json.Unmarshal(stored.CanonicalProfile, &profile))
		profile.Rendition.TrustBoundary = string(provider.Descriptor().TrustBoundary)
		s, err := NewService(ctx, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{
			"pdf": {Profile: profile, RenditionProvider: provider},
		}})
		require.NoError(t, err)
		blob, err := f.blobs.WriteDetailedContext(ctx, bytes.NewReader(mediatest.PDF()))
		require.NoError(t, err)
		const files = 5
		for i := range files {
			node, err := f.catalog.CreateFile(ctx, f.catalog.RootID(), fmt.Sprintf("f%d.pdf", i), blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
			require.NoError(t, err)
			sel := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "pdf"}
			plan, err := s.Plan(ctx, sel)
			require.NoError(t, err)
			_, err = s.StartWithProgress(ctx, StartRequest{Selector: sel, PlanFingerprint: plan.Fingerprint, Consent: true}, func(Job) {})
			require.NoError(t, err)
		}
		// Each link is about 1 MiB, so a page cannot hold every item.
		base := "https://docs.example.org/" + strings.Repeat("p", 1<<20) + "/"
		var got []RenditionResolution
		pages := 0
		for len(got) < files {
			page, err := s.ResolveRenditions(ctx, ResolveRenditionsRequest{Profile: "pdf", SHA256: blob.Hash, Size: &blob.Size, Limit: 100, Offset: len(got), LinkBase: base})
			require.NoError(t, err)
			require.Equal(t, files, page.Total)
			require.NotEmpty(t, page.Items)
			encoded, err := json.Marshal(page)
			require.NoError(t, err)
			require.LessOrEqual(t, len(encoded), 3<<20)
			got = append(got, page.Items...)
			pages++
		}
		require.Greater(t, pages, 1)
		require.Len(t, got, files)
		for i, item := range got {
			require.Equal(t, "ready", item.State)
			require.Equal(t, fmt.Sprintf("%s#node=%d&version=%s&rendition=%s", base, item.NodeID, item.ContentVersionID, item.Reference.RenditionAttachmentID), item.Link)
			if i > 0 {
				require.Greater(t, item.NodeID, got[i-1].NodeID)
			}
		}
	})
}
