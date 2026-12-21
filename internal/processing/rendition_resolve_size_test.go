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
		third, err := f.catalog.CreateFile(ctx, f.catalog.RootID(), "third.pdf", blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
		require.NoError(t, err)
		thirdSel := Selector{NodeID: third.ID, ContentVersionID: third.CurrentVersionID, Profile: "pdf"}
		thirdPlan, err := s.Plan(ctx, thirdSel)
		require.NoError(t, err)
		_, err = s.StartWithProgress(ctx, StartRequest{Selector: thirdSel, PlanFingerprint: thirdPlan.Fingerprint, Consent: true}, func(Job) {})
		require.NoError(t, err)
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
		require.Nil(t, page.NextOffset)
		// Three items of about 1 MiB each cannot share a page, and every
		// short page says where to continue.
		var got []RenditionResolution
		for pages := 0; len(got) < 3; pages++ {
			require.Less(t, pages, 3)
			page, err := s2.ResolveRenditions(ctx, ResolveRenditionsRequest{Profile: "pdf", SHA256: blob.Hash, Size: &blob.Size, Limit: 100, Offset: len(got)})
			require.NoError(t, err)
			require.Equal(t, 3, page.Total)
			require.NotEmpty(t, page.Items)
			got = append(got, page.Items...)
			if len(got) < 3 {
				require.Less(t, len(page.Items), 3)
				require.NotNil(t, page.NextOffset)
				require.Equal(t, len(got), *page.NextOffset)
			} else {
				require.Nil(t, page.NextOffset)
			}
		}
		for _, item := range got {
			require.Equal(t, want, item.Warnings)
		}
	})
}

func TestResolveRenditionsKeepsReferenceWhenLinkIsTooLong(t *testing.T) {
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
		node, err := f.catalog.CreateFile(ctx, f.catalog.RootID(), "f.pdf", blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
		require.NoError(t, err)
		sel := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "pdf"}
		plan, err := s.Plan(ctx, sel)
		require.NoError(t, err)
		_, err = s.StartWithProgress(ctx, StartRequest{Selector: sel, PlanFingerprint: plan.Fingerprint, Consent: true}, func(Job) {})
		require.NoError(t, err)
		for _, tc := range []struct {
			name, base string
			link       bool
		}{
			{"short", "https://docs.example.org/" + strings.Repeat("p", 8<<10), true},
			{"too long for a response", "https://docs.example.org/" + strings.Repeat("p", 5<<20), false},
		} {
			page, err := s.ResolveRenditions(ctx, ResolveRenditionsRequest{Profile: "pdf", NodeID: node.ID, ContentVersionID: node.CurrentVersionID, LinkBase: tc.base})
			require.NoError(t, err, tc.name)
			require.Len(t, page.Items, 1, tc.name)
			item := page.Items[0]
			require.Equal(t, "ready", item.State, tc.name)
			require.NotNil(t, item.Reference, tc.name)
			if tc.link {
				require.Equal(t, fmt.Sprintf("%s#node=%d&version=%s&rendition=%s", tc.base, item.NodeID, item.ContentVersionID, item.Reference.RenditionAttachmentID), item.Link, tc.name)
			} else {
				require.Empty(t, item.Link, tc.name)
			}
			encoded, err := json.Marshal(page)
			require.NoError(t, err)
			require.LessOrEqual(t, len(encoded), 1<<20, tc.name)
		}
	})
}
