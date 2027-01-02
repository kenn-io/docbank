package processing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/pdftext"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/safefileio"
)

type filePasswordProvider struct {
	document.RenditionProvider

	path string
}

func (p *filePasswordProvider) PDFPasswords() ([]string, bool, error) {
	passwords, err := config.ReadPDFPasswords(p.path)
	return passwords, true, err
}

func (p *filePasswordProvider) PDFPasswordsRevision() (os.FileInfo, error) {
	return os.Stat(p.path)
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFTextPasswordFileChanges(t *testing.T) {
	fixture := newPublicationFixture(t)
	name, profile := mustPDFTextProfile(t)
	path := filepath.Join(t.TempDir(), "passwords")
	require.NoError(t, os.Chmod(filepath.Dir(path), 0o700))
	file, err := safefileio.CreatePrivateFile(path)
	require.NoError(t, err)
	_, err = file.WriteString("wrong\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	profile.RenditionProvider = &filePasswordProvider{RenditionProvider: profile.RenditionProvider, path: path}
	service := newPDFTextService(t, fixture, profile)
	runner := &PDFTextRunner{Service: service}
	require.NoError(t, runner.Initialize(t.Context()))
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic text"}, false), "open", "owner", 128)
	require.NoError(t, err)
	replacePDFSource(t, fixture, data)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- runner.Backfill(ctx, slog.New(slog.DiscardHandler)) }()
		defer func() {
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		}()
		synctest.Wait()
		runner.mu.Lock()
		skipped := len(runner.skips)
		runner.mu.Unlock()
		require.Equal(t, 1, skipped)
		// Let the empty scan settle before changing the file, with no catalog writes.
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.NoError(t, os.WriteFile(path, []byte("open\n"), 0600))
		time.Sleep(time.Second)
		synctest.Wait()
		items, err := fixture.catalog.PDFTextTargetsAfter(t.Context(), service.profiles[name].record.Fingerprint, "", PDFTextMaxDocumentBytes, 50, false)
		require.NoError(t, err)
		require.Empty(t, items)
	})
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFTextTypedPasswordBypassesUnreadableFile(t *testing.T) {
	fixture := newPublicationFixture(t)
	name, profile := mustPDFTextProfile(t)
	path := filepath.Join(t.TempDir(), "passwords")
	require.NoError(t, os.Chmod(filepath.Dir(path), 0o700))
	file, err := safefileio.CreatePrivateFile(path)
	require.NoError(t, err)
	_, err = file.WriteString("wrong\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	profile.RenditionProvider = &filePasswordProvider{RenditionProvider: profile.RenditionProvider, path: path}
	service := newPDFTextService(t, fixture, profile)
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic text"}, false), "open", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	require.NoError(t, os.Remove(path))
	plan := mustPlan(t, service, selector)
	require.Equal(t, "pdf_password_required", plan.RenditionIneligibleReason)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, PDFPassword: "wrong"})
	require.ErrorIs(t, err, ErrPDFPasswordIncorrect)
	job := mustStart(t, service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, PDFPassword: "open"})
	status := mustStatus(t, service, job.ID)
	require.Equal(t, "completed", status.State)
}

func denseTextPDF() []byte {
	// Share one content stream across pages to keep the input small.
	// Each WinAnsi euro sign takes three bytes in the extracted UTF-8 text.
	line := strings.Repeat("\x80", 210)
	stream := "BT /F1 3 Tf 10 780 Td 5 TL\n" + strings.Repeat("("+line+") '\n", 138) + "ET"
	last := "BT /F1 12 Tf 10 780 Td (distinctivequartz) Tj ET"
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", "", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(last), last)}
	var kids []string
	for page := range 101 {
		contents := 4
		if page == 100 {
			contents = 5
		}
		kids = append(kids, fmt.Sprintf("%d 0 R", len(objects)+1))
		objects = append(objects, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", contents))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Count %d /Kids [%s] >>", len(kids), strings.Join(kids, " "))
	return mediatest.PDFObjects("dense text", objects)
}

// Each case publishes real PDFium output through the same lane as the daemon.
//
//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestPDFTextBackfillRetainsPages(t *testing.T) {
	for _, test := range []struct {
		name string
		data []byte
		text bool
		gaps []int
	}{
		{"born", mediatest.PDFTextPages([]string{"first page", "distinctivequartz second page"}, false), true, nil},
		{"dense", denseTextPDF(), true, nil},
		{"image-only", mediatest.PDFTextPages([]string{"", ""}, false), false, []int{1, 2}},
		{"mixed", mediatest.PDFTextPages([]string{"distinctivequartz", ""}, false), true, []int{2}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			name, profile := mustPDFTextProfile(t)
			service := newPDFTextService(t, fixture, profile)
			require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles[name], nil))
			node := replacePDFSource(t, fixture, test.data)
			setup := &PDFTextRunner{Service: service}
			items, err := setup.targets(t.Context(), "", 50)
			require.NoError(t, err)
			require.Len(t, items, 1)
			pending, err := setup.Pending(t.Context())
			require.NoError(t, err)
			require.True(t, pending)
			queued := fixture.catalog.RenditionQueued()
			require.NoError(t, setup.process(t.Context(), items[0]))
			require.Len(t, queued, 1)
			runPDFTextWorker(t, service)
			active := service.profiles[name]
			view, err := fixture.catalog.ResolveRenditionText(t.Context(), processingstore.RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash, SourceSize: node.Size, ProfileFingerprint: active.record.Fingerprint})
			require.NoError(t, err)
			require.Equal(t, !test.text, view.Empty)
			if test.text {
				results := mustSearch(t, service, SearchRequest{Profile: name, Query: "distinctivequartz", Mode: "lexical", Limit: 10, AllLive: &querystore.SearchOptions{}})
				require.Len(t, results.Results, 1)
			}
			restarted := &PDFTextRunner{Service: service}
			pending, err = restarted.Pending(t.Context())
			require.NoError(t, err)
			require.False(t, pending)
			report, err := service.Coverage(t.Context(), name, SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{node.CurrentVersionID}})
			require.NoError(t, err)
			if len(test.gaps) > 0 {
				require.Equal(t, []PageTextGap{{ContentVersionID: node.CurrentVersionID, Pages: test.gaps}}, report.PagesWithoutText)
				for _, artifact := range view.Rendition.Build.Artifacts {
					if artifact.Role == "normalized_evidence" {
						require.NoError(t, fixture.blobs.Remove(artifact.BlobHash))
					}
				}
				corruptReport, err := service.Coverage(t.Context(), name, SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{node.CurrentVersionID}})
				require.NoError(t, err)
				require.Equal(t, report.Renditions, corruptReport.Renditions)
				require.Empty(t, corruptReport.PagesWithoutText)
				require.True(t, corruptReport.PageCoverageUnavailable)
			} else {
				require.Empty(t, report.PagesWithoutText)
			}
		})
	}
}

func TestCoveragePageBounds(t *testing.T) {
	t.Parallel()
	ids := make([]string, 17)
	builds := make(map[string]string)
	for i := range ids {
		ids[i] = strconv.Itoa(i)
		builds[ids[i]] = ids[i]
	}
	calls := 0
	gaps, state, unavailable, err := readPDFCoveragePage(t.Context(), ids, builds, func(_ context.Context, build string) ([]int, error) {
		calls++
		if build == "0" {
			return nil, errors.New("missing evidence")
		}
		return []int{2, 4}, nil
	})
	require.NoError(t, err)
	require.Equal(t, 16, calls)
	require.Len(t, gaps, 15)
	require.Equal(t, "partial", state)
	require.True(t, unavailable)
	for _, id := range ids {
		builds[id] = "shared"
	}
	calls = 0
	gaps, state, _, err = readPDFCoveragePage(t.Context(), ids, builds, func(context.Context, string) ([]int, error) { calls++; return []int{2, 4}, nil })
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Len(t, gaps, 17)
	require.Empty(t, state)
	pages := make([]int, 5000)
	for i := range pages {
		pages[i] = i + 1
	}
	gaps, state, _, err = readPDFCoveragePage(t.Context(), ids, builds, func(context.Context, string) ([]int, error) { return pages, nil })
	require.NoError(t, err)
	require.Len(t, gaps, 2)
	require.Len(t, gaps[1].Pages, 3192)
	require.Equal(t, "partial", state)
	_, state, unavailable, err = readPDFCoveragePage(t.Context(), ids[:1], builds, func(context.Context, string) ([]int, error) { return nil, errors.New("missing") })
	require.NoError(t, err)
	require.Empty(t, state)
	require.True(t, unavailable)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, state, unavailable, err = readPDFCoveragePage(ctx, ids, builds, func(context.Context, string) ([]int, error) { return nil, nil })
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, state)
	require.False(t, unavailable)
}

func newPDFTextService(t *testing.T, fixture publicationFixture, profile ProfileConfig) *Service {
	t.Helper()
	service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{PDFTextProfileName: profile}})
	t.Cleanup(service.Stop)
	return service
}

func replacePDFSource(t *testing.T, fixture publicationFixture, data []byte) corestore.Node {
	t.Helper()
	written := mustWriteBlob(t, fixture.blobs, bytes.NewReader(data))
	node, err := fixture.catalog.NodeByPath(t.Context(), "/source.pdf")
	require.NoError(t, err)
	node, _ = mustReplace(t, fixture.catalog, node.ID, node.Revision, written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
	return node
}

func runPDFTextWorker(t *testing.T, service *Service) {
	t.Helper()
	worker := mustRenditionWorker(t, RenditionWorkerConfig{Catalog: service.catalog, Blobs: service.blobs, Runtime: service.renditions, Gate: service.gate, Owner: "pdf-test", LeaseDuration: time.Minute, IdleDelay: time.Millisecond})
	mustRunRendition(t, worker)
}

func TestPDFTextInitializeAfterRestoredWithdrawal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newPublicationFixture(t)
	name, profile := mustPDFTextProfile(t)
	original := newPDFTextService(t, fixture, profile)
	require.NoError(t, (&PDFTextRunner{Service: original}).Initialize(ctx))
	mustServiceRevoke(t, original)
	fixture.catalog = storetest.RestoreMetadata(t, storetest.ExportMetadata(t, fixture.catalog))
	service := newPDFTextService(t, fixture, profile)
	runner := &PDFTextRunner{Service: service}
	require.NoError(t, runner.Initialize(ctx))
	active, err := service.ProfileConsentActive(ctx, name)
	require.NoError(t, err)
	require.False(t, active)
	require.NoError(t, service.grantProfileConsent(ctx, service.profiles[name], nil))
	require.NoError(t, runner.Initialize(ctx))
	active, err = service.ProfileConsentActive(ctx, name)
	require.NoError(t, err)
	require.True(t, active)
}

func TestPDFTextInitializeWithdrawalDuringUpgrade(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	name, profile := mustPDFTextProfile(t)
	original := newPDFTextService(t, fixture, profile)
	require.NoError(t, (&PDFTextRunner{Service: original}).Initialize(t.Context()))
	provider, err := pdftext.New(pdftext.Profile{MaxDocumentBytes: PDFTextMaxDocumentBytes, MaxPages: 4_999})
	require.NoError(t, err)
	profile.Profile.Rendition.Descriptor.Fingerprint = provider.Descriptor().Fingerprint
	profile.RenditionProvider = provider
	upgraded := newPDFTextService(t, fixture, profile)
	upgraded.gate = beforeScanEnqueue{processingOperationGate: upgraded.gate, before: func() {
		mustServiceRevoke(t, original)
	}}
	require.NoError(t, (&PDFTextRunner{Service: upgraded}).Initialize(t.Context()))
	active, err := upgraded.ProfileConsentActive(t.Context(), name)
	require.NoError(t, err)
	require.False(t, active)
}

func TestPDFTextInitializeKeepsEarlierDecision(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	name, profile := mustPDFTextProfile(t)
	service := newPDFTextService(t, fixture, profile)
	runner := &PDFTextRunner{Service: service}
	require.NoError(t, runner.Initialize(t.Context()))
	active, err := service.ProfileConsentActive(t.Context(), name)
	require.NoError(t, err)
	require.True(t, active)
	mustServiceRevoke(t, service)
	require.NoError(t, runner.Initialize(t.Context()))
	active, err = service.ProfileConsentActive(t.Context(), name)
	require.NoError(t, err)
	require.False(t, active)

	// An upgrade can change the built-in profile, but not the user's decision.
	provider, err := pdftext.New(pdftext.Profile{MaxDocumentBytes: PDFTextMaxDocumentBytes, MaxPages: 4_999})
	require.NoError(t, err)
	profile.Profile.Rendition.Descriptor.Fingerprint = provider.Descriptor().Fingerprint
	profile.RenditionProvider = provider
	upgraded := newPDFTextService(t, fixture, profile)
	request := upgraded.profileConsentRequests(upgraded.profiles[name])[0]
	initialize := func() processingstore.DisclosureDecision {
		require.NoError(t, (&PDFTextRunner{Service: upgraded}).Initialize(t.Context()))
		decision, err := fixture.catalog.LastDisclosureDecision(t.Context(), request.Principal, request.Scope, request.DisclosureFingerprint)
		require.NoError(t, err)
		active, err := upgraded.ProfileConsentActive(t.Context(), name)
		require.NoError(t, err)
		require.Equal(t, decision.Allowed, active)
		return decision
	}
	require.False(t, initialize().Allowed, "revoked")
	past, later := time.Now().Add(-time.Hour), time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
	require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles[name], &past))
	require.False(t, initialize().Allowed, "expired")
	require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles[name], &later))
	// A newer, shorter grant must not replace the selected disclosure decision.
	shorter := later.Add(-time.Minute)
	require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles[name], &shorter))
	decision := initialize()
	require.True(t, decision.Allowed)
	require.Equal(t, &later, decision.ExpiresAt)
	inherited, err := fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, later, inherited.Expiry)
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestPDFTextRunnerSkipPolicy(t *testing.T) {
	for _, scenario := range []string{"trashed", "refused", "locked", "purged", "cap"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			_, profile := mustPDFTextProfile(t)
			service := newPDFTextService(t, fixture, profile)
			runner := &PDFTextRunner{Service: service}
			require.NoError(t, runner.Initialize(t.Context()))
			data := mediatest.PDFTextPages([]string{"searchable"}, false)
			if scenario == "refused" || scenario == "cap" {
				data = []byte("invalid PDF")
			}
			if scenario == "locked" {
				var err error
				data, err = mediatest.EncryptPDF(t.Context(), data, "open", "owner", 128)
				require.NoError(t, err)
			}
			node := replacePDFSource(t, fixture, data)
			item := processingstore.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
			switch scenario {
			case "locked":
				require.NoError(t, runner.process(t.Context(), item))
				pending, err := runner.Pending(t.Context())
				require.NoError(t, err)
				require.False(t, pending)
				items, err := runner.targets(t.Context(), "", 50)
				require.NoError(t, err)
				require.Empty(t, items)
			case "trashed":
				trashed := mustTrash(t, fixture.catalog, node.ID, node.Revision)
				require.NoError(t, runner.process(t.Context(), item))
				_, _, err := fixture.catalog.Restore(t.Context(), trashed.ID, trashed.Revision)
				require.NoError(t, err)
				items, err := runner.targets(t.Context(), "", 50)
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.Equal(t, node.CurrentVersionID, items[0].ContentVersionID)
			case "refused":
				second := storeFile(t, fixture.catalog, fixture.blobs, "second.pdf", mediatest.PDFTextPages([]string{"searchable"}, false), "application/pdf")
				unqueued, err := runner.UnqueuedPending(t.Context())
				require.NoError(t, err)
				require.True(t, unqueued(node.CurrentVersionID, node.Size))
				require.NoError(t, runner.process(t.Context(), item))
				require.False(t, unqueued(node.CurrentVersionID, node.Size))
				items, err := runner.targets(t.Context(), "", 1)
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.Equal(t, second.CurrentVersionID, items[0].ContentVersionID)
				fresh := &PDFTextRunner{Service: service}
				items, err = fresh.targets(t.Context(), "", 50)
				require.NoError(t, err)
				require.Len(t, items, 2)
			case "purged":
				require.NoError(t, runner.process(t.Context(), item))
				runPDFTextWorker(t, service)
				_, err := fixture.catalog.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{node.CurrentVersionID}})
				require.NoError(t, err)
				require.NoError(t, runner.process(t.Context(), item))
				pending, err := runner.Pending(t.Context())
				require.NoError(t, err)
				require.False(t, pending)
			case "cap":
				const limit = 16
				runner.skipLimit = limit
				runner.skips = make(map[string]bool, limit)
				for i := range limit {
					runner.skips[strconv.Itoa(i)] = true
				}
				require.NoError(t, runner.process(t.Context(), item))
				require.Len(t, runner.skips, limit)
			}
		})
	}
}

func TestPDFTextRunnerUnqueuedOversized(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	_, profile := mustPDFTextProfile(t)
	service := newPDFTextService(t, fixture, profile)
	runner := &PDFTextRunner{Service: service}
	require.NoError(t, runner.Initialize(t.Context()))
	unqueued, err := runner.UnqueuedPending(t.Context())
	require.NoError(t, err)
	require.False(t, unqueued("oversized", PDFTextMaxDocumentBytes+1))
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFTextOwnerPasswordOnly(t *testing.T) {
	fixture := newPublicationFixture(t)
	name, profile := mustPDFTextProfile(t)
	service := newPDFTextService(t, fixture, profile)
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic text"}, false), "", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan := mustPlan(t, service, selector)
	require.Empty(t, plan.RenditionIneligibleReason)
	job := mustStart(t, service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	status := mustStatus(t, service, job.ID)
	require.Equal(t, "completed", status.State)
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFTextPasswordRevealsPageLimit(t *testing.T) {
	fixture := newPublicationFixture(t)
	name, profile := mustPDFTextProfile(t)
	profile.Profile.Rendition.MaxUnits = 1
	service := newPDFTextService(t, fixture, profile)
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"first", "second"}, false), "open", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan := mustPlan(t, service, selector)
	require.Equal(t, "pdf_password_required", plan.RenditionIneligibleReason)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, PDFPassword: "open"})
	require.ErrorIs(t, err, ErrSourceIneligible)
	require.ErrorContains(t, err, "semantic_units_exceeded")
	refusal, ok := errors.AsType[*PDFSourceIneligibleError](err)
	require.True(t, ok)
	require.Equal(t, "semantic_units_exceeded", string(refusal.Reason))
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFTextPasswordRun(t *testing.T) {
	fixture := newPublicationFixture(t)
	name, profile := mustPDFTextProfile(t)
	service := newPDFTextService(t, fixture, profile)
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic searchable text"}, false), "open", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan := mustPlan(t, service, selector)
	require.Equal(t, "pdf_password_required", plan.RenditionIneligibleReason)
	request := StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, PDFPassword: "wrong"}
	_, err = service.Start(t.Context(), request)
	require.ErrorIs(t, err, ErrPDFPasswordIncorrect)
	active, err := service.ProfileConsentActive(t.Context(), name)
	require.NoError(t, err)
	require.False(t, active)
	type result struct {
		job Job
		err error
	}
	started := make(chan Job, 2)
	release := make(chan struct{})
	finished := make(chan result, 2)
	start := func(password string) {
		run := request
		run.PDFPassword = password
		go func() {
			job, err := service.StartWithProgress(t.Context(), run, func(job Job) {
				started <- job
				<-release
			})
			finished <- result{job, err}
		}()
	}
	start("open")
	first := <-started
	_, err = service.Start(t.Context(), request)
	require.ErrorIs(t, err, ErrPDFPasswordIncorrect)
	start("owner")
	second := <-started
	require.Equal(t, first.RenditionJobID, second.RenditionJobID)
	shared := make(chan error, 1)
	go func() {
		noPassword := request
		noPassword.PDFPassword = ""
		_, err := service.Start(t.Context(), noPassword)
		shared <- err
	}()
	worker := mustRenditionWorker(t, RenditionWorkerConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: service.renditions, Gate: service.gate, Owner: "daemon-test", LeaseDuration: time.Minute, IdleDelay: time.Millisecond})
	processed, err := worker.RunJob(t.Context(), first.RenditionJobID)
	close(release)
	require.NoError(t, err)
	require.True(t, processed)
	one, two := <-finished, <-finished
	require.NoError(t, one.err)
	require.NoError(t, two.err)
	require.NoError(t, <-shared)
	require.Empty(t, service.pdfPasswords)
	job := one.job
	status := mustStatus(t, service, job.ID)
	require.Equal(t, "completed", status.State)
	view, err := fixture.catalog.ResolveRenditionText(t.Context(), processingstore.RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash, SourceSize: node.Size, ProfileFingerprint: service.profiles[name].record.Fingerprint})
	require.NoError(t, err)
	require.False(t, view.Empty)
	reader, _, err := fixture.blobs.OpenStreamContext(t.Context(), node.BlobHash)
	require.NoError(t, err)
	original, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, data, original)
	plan = mustPlan(t, service, selector)
	require.Equal(t, "pdf_password_required", plan.RenditionIneligibleReason)
}

// inspectionCountingProvider counts local inspections of encrypted PDFs: each
// one asks whether the provider takes passwords exactly once, typed or not.
type inspectionCountingProvider struct {
	document.RenditionProvider

	inspections int
}

func (provider *inspectionCountingProvider) PDFPasswords() ([]string, bool, error) {
	return []string{}, true, nil
}

func (provider *inspectionCountingProvider) SupportsPDFPasswords() bool {
	provider.inspections++
	return true
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFTextPasswordAdmissionReusesInspection(t *testing.T) {
	fixture := newPublicationFixture(t)
	name, profile := mustPDFTextProfile(t)
	provider := &inspectionCountingProvider{RenditionProvider: profile.RenditionProvider}
	profile.RenditionProvider = provider
	service := newPDFTextService(t, fixture, profile)
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic text"}, false), "open", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan := mustPlan(t, service, selector)
	provider.inspections = 0
	var inspectionsAtEnqueue int
	_, err = service.StartWithProgress(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, PDFPassword: "open"}, func(Job) {
		inspectionsAtEnqueue = provider.inspections
	})
	require.NoError(t, err)
	require.Equal(t, 2, inspectionsAtEnqueue)
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFTextBackfillReusesInspection(t *testing.T) {
	fixture := newPublicationFixture(t)
	_, profile := mustPDFTextProfile(t)
	provider := &passwordCountingProvider{RenditionProvider: profile.RenditionProvider, passwords: []string{}, supported: true}
	profile.RenditionProvider = provider
	service := newPDFTextService(t, fixture, profile)
	runner := &PDFTextRunner{Service: service}
	require.NoError(t, runner.Initialize(t.Context()))
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic text"}, false), "", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	require.NoError(t, runner.process(t.Context(), processingstore.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID}))
	require.Equal(t, 2, provider.calls)
	pending, err := runner.Pending(t.Context())
	require.NoError(t, err)
	require.True(t, pending)
	items, err := runner.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.Empty(t, items)
}

// changingPasswordsProvider rewrites its password file while an inspection
// reads it, then lets the runner notice the change as a concurrent check would.
type changingPasswordsProvider struct {
	document.RenditionProvider

	file    string
	changed func()
}

func (provider *changingPasswordsProvider) SupportsPDFPasswords() bool { return true }

func (provider *changingPasswordsProvider) PDFPasswords() ([]string, bool, error) {
	if provider.changed != nil {
		changed := provider.changed
		provider.changed = nil
		_ = os.WriteFile(provider.file, []byte("open\n"), 0o600)
		changed()
	}
	return []string{}, true, nil
}

func (provider *changingPasswordsProvider) PDFPasswordsRevision() (os.FileInfo, error) {
	return os.Stat(provider.file)
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFTextDiscardsFailureFromBeforePasswordFileChange(t *testing.T) {
	fixture := newPublicationFixture(t)
	_, profile := mustPDFTextProfile(t)
	file := filepath.Join(t.TempDir(), "passwords")
	require.NoError(t, os.Chmod(filepath.Dir(file), 0o700))
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	provider := &changingPasswordsProvider{RenditionProvider: profile.RenditionProvider, file: file}
	profile.RenditionProvider = provider
	service := newPDFTextService(t, fixture, profile)
	runner := &PDFTextRunner{Service: service}
	require.NoError(t, runner.Initialize(t.Context()))
	provider.changed = func() { runner.checkPasswordFile() }
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic text"}, false), "open", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	require.NoError(t, runner.process(t.Context(), processingstore.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID}))
	require.Empty(t, runner.skips)
}
