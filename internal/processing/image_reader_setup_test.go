package processing

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/vision"
)

func TestImageReaderSetupGrantsConsentForTheReviewedPlan(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	setup := &ImageReaderSetup{Service: f.service, Profile: "vision"}
	plan, err := setup.Plan(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Adds photo descriptions", plan.VectorEffect)
	require.Contains(t, plan.Scope, "queues eligible photos")
	enabled, err := setup.IsEnabled(t.Context())
	require.NoError(t, err)
	require.False(t, enabled)

	_, err = setup.Apply(t.Context(), "")
	require.ErrorIs(t, err, ErrPlanChanged)
	_, err = setup.Apply(t.Context(), processingHash("another-plan"))
	require.ErrorIs(t, err, ErrPlanChanged)
	probes, describes := f.counts()
	require.Zero(t, probes+describes, "nothing is sent before consent")

	_, err = setup.Apply(t.Context(), plan.Fingerprint)
	require.NoError(t, err)
	enabled, err = setup.IsEnabled(t.Context())
	require.NoError(t, err)
	require.True(t, enabled)
	_, err = (&ImageReaderSetup{Service: f.service, Profile: "missing"}).Plan(t.Context())
	require.ErrorIs(t, err, ErrProfileNotConfigured)
}

func TestVisionReadinessReadsEvidenceWithoutProbing(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	ctx := t.Context()
	state := func() string {
		t.Helper()
		state, err := f.service.VisionReadiness(ctx, "vision")
		require.NoError(t, err)
		return state
	}
	_, err := f.service.VisionReadiness(ctx, "missing")
	require.ErrorIs(t, err, ErrProfileNotConfigured)
	require.Equal(t, "unprobed", state(), "no consent")
	f.grant(t, f.service, "vision")
	require.Equal(t, "unprobed", state(), "consent but no probe yet")
	probes, _ := f.counts()
	require.Zero(t, probes, "reading the state sends no probe")

	require.Equal(t, 1, f.backfill(t, f.service))
	require.Equal(t, "ready", state())

	// A provider failure on a fresh photo clears the evidence; the next probe records what it finds.
	f.mu.Lock()
	f.failModel = "synthetic-vision"
	f.mu.Unlock()
	f.addPhoto(t, "second.jpg", 700)
	f.backfill(t, f.service)
	require.Equal(t, "unprobed", state())
	_, err = f.service.photoDescriptionProfiles(ctx, nil, vision.ProviderID)
	require.NoError(t, err)
	require.Equal(t, "unavailable", state())
}
