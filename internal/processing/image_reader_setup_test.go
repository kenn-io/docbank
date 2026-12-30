package processing

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/processingstore"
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

func TestImageReaderSetupDescribesPDFScope(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	pdf := f.newVisionServiceWith(t, map[string]string{"pdf": "synthetic-pdf"}, document.PDFPagesProviderID)
	scans := &ImageReaderSetup{Service: pdf, Profile: "pdf"}
	plan, err := scans.Plan(t.Context())
	require.NoError(t, err)
	require.Contains(t, plan.Scope, fmt.Sprintf("first %d", vision.PDFPageLimit))
	require.Contains(t, plan.Scope, "including ones already here")
	require.Equal(t, "Adds text from scanned pages", plan.VectorEffect)
}

type beforeScanEnqueue struct {
	processingOperationGate

	before func()
}

func (g beforeScanEnqueue) MutateContext(ctx context.Context, fn func() error) error {
	g.before()
	return g.processingOperationGate.MutateContext(ctx, fn)
}

func TestPDFReaderRechecksAutomaticConsentAfterListing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newPhotoDescriptionFixture(t)
	service := f.newVisionServiceWith(t, map[string]string{"scan": "GLM-OCR"}, document.PDFPagesProviderID)
	profile := service.profiles["scan"]
	service.renditions.ScanReader = profile.portable.Rendition.Descriptor.Fingerprint
	setup := ImageReaderSetup{Service: service, Profile: "scan"}
	plan, err := setup.Plan(ctx)
	require.NoError(t, err)
	_, err = setup.Apply(ctx, plan.Fingerprint)
	require.NoError(t, err)
	run, err := f.catalog.BeginIngest(ctx, "cli", "Synthetic scans")
	require.NoError(t, err)
	for i, name := range []string{"first.pdf", "second.pdf"} {
		written := mustWriteBlob(t, f.blobs, bytes.NewReader(mediatest.PDFScanPages(i+1)))
		_, err = f.catalog.IngestFileExact(ctx, run, f.catalog.RootID(), name, written.Hash, written.Size, "application/pdf", name, "", processingBlobPhysical(t, written))
		require.NoError(t, err)
	}
	runner := &PDFTextRunner{Service: service, Profile: "scan"}
	items, err := runner.targets(ctx, "", 50)
	require.NoError(t, err)
	require.Len(t, items, 2)

	_, err = service.RevokeConsent(ctx)
	require.NoError(t, err)
	// A manual build for the first PDF grants only rendition consent.
	require.NoError(t, service.grantProfileConsent(ctx, profile, nil))
	require.NoError(t, runner.process(ctx, items[1]))
	worker := mustRenditionWorker(t, RenditionWorkerConfig{Catalog: f.catalog, Blobs: service.blobs, Runtime: service.renditions, Gate: service.gate, Owner: "pdf-test", LeaseDuration: time.Minute, IdleDelay: time.Millisecond})
	processed, err := worker.RunOne(ctx)
	require.NoError(t, err)
	_, sent := f.counts()
	require.Zero(t, sent)
	require.False(t, processed)

	_, err = setup.Apply(ctx, plan.Fingerprint)
	require.NoError(t, err)
	eligible, err := runner.targets(ctx, "", 50)
	require.NoError(t, err)
	require.Contains(t, eligible, items[1])

	// Revoke after the reader check, while the automatic enqueue waits to write.
	gate := service.gate
	service.gate = beforeScanEnqueue{gate, func() {
		service.gate = gate
		mustServiceRevoke(t, service)
		require.NoError(t, service.grantProfileConsent(ctx, profile, nil))
	}}
	require.NoError(t, runner.process(ctx, items[1]))
	processed, err = worker.RunOne(ctx)
	require.NoError(t, err)
	require.False(t, processed, "a manual grant must not authorize a pending automatic scan")
	_, err = setup.Apply(ctx, plan.Fingerprint)
	require.NoError(t, err)
	eligible, err = runner.targets(ctx, "", 50)
	require.NoError(t, err)
	require.Contains(t, eligible, items[1])
}

func queueTwoPageScan(t *testing.T) (*photoDescriptionFixture, *Service, processingstore.RenditionJob) {
	t.Helper()
	ctx := t.Context()
	f := newPhotoDescriptionFixture(t)
	service := f.newVisionServiceWith(t, map[string]string{"scan": "GLM-OCR"}, document.PDFPagesProviderID)
	setup := ImageReaderSetup{Service: service, Profile: "scan"}
	plan, err := setup.Plan(ctx)
	require.NoError(t, err)
	_, err = setup.Apply(ctx, plan.Fingerprint)
	require.NoError(t, err)
	written := mustWriteBlob(t, f.blobs, bytes.NewReader(mediatest.PDFScanPages(2)))
	run, err := f.catalog.BeginIngest(ctx, "cli", "Synthetic scan")
	require.NoError(t, err)
	node, err := f.catalog.IngestFileExact(ctx, run, f.catalog.RootID(), "scan.pdf", written.Hash, written.Size, "application/pdf", "scan.pdf", "", processingBlobPhysical(t, written))
	require.NoError(t, err)
	version, err := f.catalog.ContentVersionByID(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	profile := service.profiles["scan"]
	job, _, err := service.enqueuePreparedRendition(ctx, node, version, profile, service.renditionConsentRequest(profile), "", false, false, nil)
	require.NoError(t, err)
	return f, service, job
}

func revokeDuringScan(ctx context.Context, f *photoDescriptionFixture, service *Service) <-chan error {
	revoked := make(chan error, 1)
	go func() { _, err := service.RevokeConsent(ctx); revoked <- err }()
	// Wait until the writer has queued behind the scan.
	for ctx.Err() == nil && f.catalog.ProviderEgressMu.TryRLock() {
		f.catalog.ProviderEgressMu.RUnlock()
		runtime.Gosched()
	}
	return revoked
}

func TestPDFReaderRevocationSurvivesRequestCancellation(t *testing.T) {
	t.Parallel()
	f, service, job := queueTwoPageScan(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var revokeErr error
	f.onDescribe = sync.OnceFunc(func() {
		revoked := revokeDuringScan(ctx, f, service)
		cancel()
		revokeErr = <-revoked
	})
	runPDFTextWorker(t, service)
	require.NoError(t, revokeErr)
	setup := ImageReaderSetup{Service: service, Profile: "scan"}
	enabled, err := setup.IsEnabled(t.Context())
	require.NoError(t, err)
	require.False(t, enabled)
	assertRenditionOutcome(t, f.catalog, job.ID, processingstore.RenditionJobFailed, processingstore.RenditionFailureConsent)
}

func TestPDFReaderRevocationWaitsForScan(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	f, service, job := queueTwoPageScan(t)
	var revoked <-chan error
	f.onDescribe = sync.OnceFunc(func() { revoked = revokeDuringScan(ctx, f, service) })
	runPDFTextWorker(t, service)
	select {
	case err := <-revoked:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, sent := f.counts()
	require.Equal(t, 2, sent)
	assertRenditionOutcome(t, f.catalog, job.ID, processingstore.RenditionJobFailed, processingstore.RenditionFailureConsent)

	setup := ImageReaderSetup{Service: service, Profile: "scan"}
	plan, err := setup.Plan(ctx)
	require.NoError(t, err)
	_, err = setup.Apply(ctx, plan.Fingerprint)
	require.NoError(t, err)
	runner := &PDFTextRunner{Service: service, Profile: "scan"}
	items, err := runner.targets(ctx, "", 50)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.NoError(t, runner.process(ctx, items[0]))
	runPDFTextWorker(t, service)
	assertRenditionOutcome(t, f.catalog, job.ID, processingstore.RenditionJobCompleted, "")
}
