package processing

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/corestore"
)

func TestLocalTextMoveReusesHostedRendition(t *testing.T) {
	t.Parallel()
	renderer := newWorkerProvider(t)
	renderer.descriptor.TrustBoundary = document.RenditionTrustHostedProvider
	renderer.descriptor.Fingerprint = ""
	var err error
	renderer.descriptor = mustRenditionDescriptor(t, renderer.descriptor)
	fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	base := original.Service.profiles["pdf"]
	hosted := base.portable
	hosted.Rendition = new(*hosted.Rendition)
	hosted.Rendition.Descriptor.Fingerprint = renderer.Descriptor().Fingerprint
	hosted.Rendition.TrustBoundary = string(document.RenditionTrustHostedProvider)
	source := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"pdf": {Profile: hosted, RenditionProvider: renderer, RenditionDisclosure: RuntimeDisclosure{Endpoint: "https://extractor.example.org"}, EmbeddingProviders: base.embedders, Tokenizers: base.tokenizers}}})
	t.Cleanup(source.Stop)
	// Exclude the helper's unrelated, unprocessed source from the live vault.
	version := mustVersion(t, fixture.catalog, fixture.versionID)
	mustTrash(t, fixture.catalog, version.NodeID, corestore.UnconditionalRev)
	node := storeFile(t, fixture.catalog, fixture.blobs, "indexed.pdf", mediatest.PDF(), "application/pdf")
	selector := Selector{Profile: "pdf", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	plan := mustPlan(t, source, selector)
	mustStart(t, source, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.Equal(t, 1, renderer.calls)
	old := source.profiles["pdf"]
	before := mustActiveRendition(t, fixture.catalog, node.CurrentVersionID, old.record.Fingerprint)
	portable := old.portable
	portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
	portable.Embeddings[0].AuthorizationFingerprint = workerHash("moved-text-transport")
	var moved *Service
	setup := &LocalTextSetup{Service: source, Selected: "pdf", Candidate: func(string, string) (*Service, error) {
		moved, err = NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"pdf": {Profile: portable, RenditionProvider: renderer, RenditionDisclosure: old.renderDisclosure, EmbeddingProviders: old.embedders, Tokenizers: old.tokenizers}}})
		if err == nil {
			t.Cleanup(moved.Stop)
		}
		return moved, err
	}, Startup: func(context.Context, bool, string) error { return nil }, Save: func(string, string) error { return nil }}
	move, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	_, err = setup.Apply(t.Context(), "local", move.Fingerprint)
	require.NoError(t, err)
	current := moved.profiles["pdf"]
	require.NotEqual(t, old.record.Fingerprint, current.record.Fingerprint)
	after := mustActiveRendition(t, fixture.catalog, node.CurrentVersionID, current.record.Fingerprint)
	require.Equal(t, 1, renderer.calls, "an already-indexed document must reuse its hosted extractor output")
	require.Equal(t, before.Build.ID, after.Build.ID)
}
