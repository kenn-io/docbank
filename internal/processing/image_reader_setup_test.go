package processing

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/vision"
)

func TestPhotoDescriptionLastReaderYieldsToTheOthers(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	service := f.newServiceWith(t, map[string]string{"alpha": "model-a", "beta": "model-b"})
	require.Equal(t, []string{"alpha", "beta"}, service.visionProfileNames())
	service.lastPhotoReader = "alpha"
	require.Equal(t, []string{"beta", "alpha"}, service.visionProfileNames())
	require.True(t, service.HasPhotoDescriptionProfilesBesides("alpha"))
	require.False(t, f.service.HasPhotoDescriptionProfilesBesides("vision"))
	require.True(t, f.service.HasPhotoDescriptionProfilesBesides(""))

	f.grant(t, service, "alpha")
	f.grant(t, service, "beta")
	ready, err := service.photoDescriptionProfiles(t.Context(), nil, vision.ProviderID)
	require.NoError(t, err)
	require.Equal(t, []string{"beta", "alpha"}, ready)
	targets, err := service.photoVisionTargets(t.Context(), nil, "", 50, 4, vision.ProviderID)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "beta", targets[0].profile, "a fresh photo goes to the reader the person wrote")

	// Without a grant a reader is left out without a probe, so the last reader isn't gated on it.
	f = newPhotoDescriptionFixture(t)
	other := f.newServiceWith(t, map[string]string{"alpha": "model-a", "beta": "model-b"})
	other.lastPhotoReader = "alpha"
	f.grant(t, other, "alpha")
	ready, err = other.photoDescriptionProfiles(t.Context(), nil, vision.ProviderID)
	require.NoError(t, err)
	require.Equal(t, []string{"alpha"}, ready)
	probes, _ := f.counts()
	require.Equal(t, 1, probes, "only the consented reader is probed")

	// A reader that doesn't answer hands the next fresh photo to the last one.
	f.grant(t, other, "beta")
	f.mu.Lock()
	f.failModel = "model-b"
	f.mu.Unlock()
	ready, err = other.photoDescriptionProfiles(t.Context(), nil, vision.ProviderID)
	require.NoError(t, err)
	require.Equal(t, []string{"alpha"}, ready)
}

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
