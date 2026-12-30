package processing

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestLocalTextPurgePreviewTracksSelectedProfile(t *testing.T) {
	t.Parallel()
	renderer := newWorkerProvider(t)
	fixture, original := newLocalTextBackfillFixture(t, renderer)
	source := original.Service
	unused := mustVersion(t, fixture.catalog, fixture.versionID)
	mustTrash(t, fixture.catalog, unused.NodeID, corestore.UnconditionalRev)
	node := storeFile(t, fixture.catalog, fixture.blobs, "purged.pdf", mediatest.PDF(), "application/pdf")
	selector := Selector{Profile: "pdf", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	process := mustPlan(t, source, selector)
	mustStart(t, source, StartRequest{Selector: selector, PlanFingerprint: process.Fingerprint, Consent: true})
	require.Equal(t, 1, renderer.calls)
	_, err := fixture.catalog.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{node.CurrentVersionID}})
	require.NoError(t, err)
	current := source.profiles["pdf"]
	var selected string
	setup := newLocalTextMoveSetup(t, source, &selected)
	plan, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.NotEqual(t, current.record.Fingerprint, plan.ProfileFingerprint)
	require.Contains(t, plan.VectorEffect, "processes 1 documents before setup returns")
	_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, "pdf", selected)
	require.Equal(t, 2, renderer.calls, "the moved profile has its own purge scope")
	setup.Service, err = setup.Candidate("local", "pdf")
	require.NoError(t, err)
	_, err = fixture.catalog.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{node.CurrentVersionID}})
	require.NoError(t, err)
	plan, err = setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.Contains(t, plan.VectorEffect, "processes 0 documents before setup returns")
	_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, 2, renderer.calls, "rerunning the selected profile must respect its purge")
}
