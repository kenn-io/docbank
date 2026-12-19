package processing

import (
	"fmt"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/vision"
	"testing"

	"github.com/stretchr/testify/require"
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

func TestImageReaderSetupKeepsPDFConsentSeparate(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	pdf := f.newVisionServiceWith(t, map[string]string{"pdf": "synthetic-pdf"}, document.PDFPagesProviderID)
	// Share the catalog and consent ledger with the photo service.
	profile := pdf.profiles["pdf"]
	profile.portable.Rendition.AdapterContract = document.PDFPagesAdapterContract
	pdf.profiles["pdf"] = profile
	photos := &ImageReaderSetup{Service: f.service, Profile: "vision"}
	scans := &ImageReaderSetup{Service: pdf, Profile: "pdf"}
	plan, err := photos.Plan(t.Context())
	require.NoError(t, err)
	_, err = photos.Apply(t.Context(), plan.Fingerprint)
	require.NoError(t, err)
	enabled, err := scans.IsEnabled(t.Context())
	require.NoError(t, err)
	require.False(t, enabled)
	plan, err = scans.Plan(t.Context())
	require.NoError(t, err)
	require.Contains(t, plan.Scope, fmt.Sprintf("first %d", vision.PDFPageLimit))
	require.Contains(t, plan.Scope, "including ones already here")
	require.Equal(t, "Adds text from scanned pages", plan.VectorEffect)
}
