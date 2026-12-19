package processing

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/store"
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
	name, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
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
	name, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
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
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	require.Equal(t, "pdf_password_required", plan.RenditionIneligibleReason)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, PDFPassword: "wrong"})
	require.ErrorIs(t, err, ErrPDFPasswordIncorrect)
	job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, PDFPassword: "open"})
	require.NoError(t, err)
	status, err := service.Status(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
}

// Each case publishes real PDFium output through the same lane as the daemon.
//
//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestPDFTextBackfillRetainsPages(t *testing.T) {
	for _, test := range []struct {
		name  string
		pages []string
		text  bool
		gaps  []int
	}{
		{"born", []string{"first page", "distinctivequartz second page"}, true, nil},
		{"image-only", []string{"", ""}, false, []int{1, 2}},
		{"mixed", []string{"distinctivequartz", ""}, true, []int{2}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			name, profile, err := NewPDFTextProfile()
			require.NoError(t, err)
			service := newPDFTextService(t, fixture, profile)
			require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles[name], nil))
			data := mediatest.PDFTextPages(test.pages, false)
			node := replacePDFSource(t, fixture, data)

			setup := &PDFTextRunner{Service: service}
			items, err := setup.targets(t.Context(), "", 50)
			require.NoError(t, err)
			require.Len(t, items, 1)
			pending, err := setup.Pending(t.Context())
			require.NoError(t, err)
			require.True(t, pending)
			require.NoError(t, setup.process(t.Context(), items[0]))
			runPDFTextWorker(t, service)
			active := service.profiles[name]
			view, err := fixture.catalog.ResolveRenditionText(t.Context(), store.RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash, SourceSize: node.Size, ProfileFingerprint: active.record.Fingerprint})
			require.NoError(t, err)
			require.Equal(t, !test.text, view.Empty)
			if test.text {
				results, err := service.Search(t.Context(), SearchRequest{Profile: name, Query: "distinctivequartz", Mode: "lexical", Limit: 10, AllLive: &store.SearchOptions{}})
				require.NoError(t, err)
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
	gaps, state, unavailable, err := readPDFCoveragePage(t.Context(), ids, builds, nil, func(_ context.Context, build, _ string) ([]int, error) {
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
	gaps, state, _, err = readPDFCoveragePage(t.Context(), ids, builds, nil, func(context.Context, string, string) ([]int, error) { calls++; return []int{2, 4}, nil })
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Len(t, gaps, 17)
	require.Empty(t, state)
	readers := map[string]string{ids[0]: "reader"}
	gaps, state, _, err = readPDFCoveragePage(t.Context(), ids[:2], builds, readers, func(_ context.Context, _, reader string) ([]int, error) {
		if reader != "" {
			return []int{2}, nil
		}
		return []int{1, 2}, nil
	})
	require.NoError(t, err)
	require.Empty(t, state)
	require.Equal(t, []PageTextGap{{ContentVersionID: ids[0], Pages: []int{2}}, {ContentVersionID: ids[1], Pages: []int{1, 2}}}, gaps)
	pages := make([]int, 5000)
	for i := range pages {
		pages[i] = i + 1
	}
	gaps, state, _, err = readPDFCoveragePage(t.Context(), ids, builds, nil, func(context.Context, string, string) ([]int, error) { return pages, nil })
	require.NoError(t, err)
	require.Len(t, gaps, 2)
	require.Len(t, gaps[1].Pages, 3192)
	require.Equal(t, "partial", state)
	_, state, unavailable, err = readPDFCoveragePage(t.Context(), ids[:1], builds, nil, func(context.Context, string, string) ([]int, error) { return nil, errors.New("missing") })
	require.NoError(t, err)
	require.Empty(t, state)
	require.True(t, unavailable)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, state, unavailable, err = readPDFCoveragePage(ctx, ids, builds, nil, func(context.Context, string, string) ([]int, error) { return nil, nil })
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, state)
	require.False(t, unavailable)
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFReaderCoveragePerVersion(t *testing.T) {
	for _, count := range []int{2, 21} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			f := newPhotoDescriptionFixture(t)
			f.reply = `{"text":"scanned words"}`
			written, err := f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDFScanPages(count)))
			require.NoError(t, err)
			first, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "first.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
			require.NoError(t, err)
			second, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "second.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
			require.NoError(t, err)
			name, profile, err := NewPDFTextProfile()
			require.NoError(t, err)
			textService, err := NewService(t.Context(), ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: profile}})
			require.NoError(t, err)
			t.Cleanup(textService.Stop)
			runner := &PDFTextRunner{Service: textService}
			require.NoError(t, runner.Initialize(t.Context()))
			for _, node := range []store.Node{first, second} {
				require.NoError(t, runner.process(t.Context(), store.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID}))
				runPDFTextWorker(t, textService)
			}
			builds, err := f.catalog.PDFTextCandidates(t.Context(), []string{first.CurrentVersionID, second.CurrentVersionID}, textService.profiles[name].record.Fingerprint)
			require.NoError(t, err)
			require.NotEmpty(t, builds[first.CurrentVersionID])
			require.Equal(t, builds[first.CurrentVersionID], builds[second.CurrentVersionID])
			f.node = first
			reader := f.newVisionServiceWith(t, map[string]string{"pdf": "synthetic"}, document.PDFPagesProviderID)
			f.grant(t, reader, "pdf")
			plan, err := reader.Plan(t.Context(), f.selector("pdf"))
			require.NoError(t, err)
			_, err = reader.Start(t.Context(), StartRequest{Selector: f.selector("pdf"), PlanFingerprint: plan.Fingerprint})
			require.NoError(t, err)
			f.runWorker(t, reader)
			reader.profiles[name] = textService.profiles[name]
			firstGaps, err := reader.PDFSourcePagesWithoutText(t.Context(), first.CurrentVersionID, reader.PDFReaderProfile())
			require.NoError(t, err)
			var expected []int
			if count == 21 {
				expected = []int{21}
			}
			require.Equal(t, len(expected), len(firstGaps))
			if len(expected) > 0 {
				require.Equal(t, expected, firstGaps)
			}
			all := make([]int, count)
			for i := range all {
				all[i] = i + 1
			}
			secondGaps, err := reader.PDFSourcePagesWithoutText(t.Context(), second.CurrentVersionID, reader.PDFReaderProfile())
			require.NoError(t, err)
			require.Equal(t, all, secondGaps)
			builtInGaps, err := reader.PDFSourcePagesWithoutText(t.Context(), first.CurrentVersionID, textService.profiles[name].record.Fingerprint)
			require.NoError(t, err)
			require.Equal(t, all, builtInGaps)
			gaps, _, unavailable, err := reader.PDFPageGaps(t.Context(), SourceFence{VaultUID: f.catalog.VaultID(), ContentVersionIDs: []string{first.CurrentVersionID, second.CurrentVersionID}})
			require.NoError(t, err)
			require.False(t, unavailable)
			byVersion := map[string][]int{}
			for _, gap := range gaps {
				byVersion[gap.ContentVersionID] = gap.Pages
			}
			require.Equal(t, expected, byVersion[first.CurrentVersionID])
			require.Equal(t, all, byVersion[second.CurrentVersionID])
			coverage, err := f.catalog.SearchTextCoverage(t.Context(), store.SearchOptions{}, textService.profiles[name].record.Fingerprint, reader.PDFReaderProfile(), reader.PDFPagesWithoutText, nil)
			require.NoError(t, err)
			require.Equal(t, count+len(expected), coverage.PagesWithoutText)
		})
	}
}

func newPDFTextService(t *testing.T, fixture publicationFixture, profile ProfileConfig) *Service {
	t.Helper()
	service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{PDFTextProfileName: profile}})
	require.NoError(t, err)
	t.Cleanup(service.Stop)
	return service
}

func replacePDFSource(t *testing.T, fixture publicationFixture, data []byte) store.Node {
	t.Helper()
	written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	node, err := fixture.catalog.NodeByPath(t.Context(), "/source.pdf")
	require.NoError(t, err)
	node, _, err = fixture.catalog.ReplaceContent(t.Context(), node.ID, node.Revision, written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
	require.NoError(t, err)
	return node
}

func runPDFTextWorker(t *testing.T, service *Service) {
	t.Helper()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{Catalog: service.catalog, Blobs: service.blobs, Runtime: service.renditions, Gate: service.gate, Owner: "pdf-test", LeaseDuration: time.Minute, IdleDelay: time.Millisecond})
	require.NoError(t, err)
	_, err = worker.RunOne(t.Context())
	require.NoError(t, err)
}

func TestPDFTextInitializePreservesRevokedConsent(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	name, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
	service := newPDFTextService(t, fixture, profile)
	runner := &PDFTextRunner{Service: service}
	require.NoError(t, runner.Initialize(t.Context()))
	active, err := service.ProfileConsentActive(t.Context(), name)
	require.NoError(t, err)
	require.True(t, active)
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	require.NoError(t, runner.Initialize(t.Context()))
	active, err = service.ProfileConsentActive(t.Context(), name)
	require.NoError(t, err)
	require.False(t, active)
}

//nolint:paralleltest // Qualified PDFium accounts for process-wide RSS.
func TestPDFTextRunnerSkipPolicy(t *testing.T) {
	for _, scenario := range []string{"trashed", "refused", "locked", "purged", "cap"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			_, profile, err := NewPDFTextProfile()
			require.NoError(t, err)
			service := newPDFTextService(t, fixture, profile)
			runner := &PDFTextRunner{Service: service}
			require.NoError(t, runner.Initialize(t.Context()))
			data := mediatest.PDFTextPages([]string{"searchable"}, false)
			if scenario == "refused" || scenario == "cap" {
				data = []byte("invalid PDF")
			}
			if scenario == "locked" {
				data, err = mediatest.EncryptPDF(t.Context(), data, "open", "owner", 128)
				require.NoError(t, err)
			}
			node := replacePDFSource(t, fixture, data)
			item := store.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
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
				trashed, _, err := fixture.catalog.Trash(t.Context(), node.ID, node.Revision)
				require.NoError(t, err)
				require.NoError(t, runner.process(t.Context(), item))
				_, _, err = fixture.catalog.Restore(t.Context(), trashed.ID, trashed.Revision)
				require.NoError(t, err)
				items, err := runner.targets(t.Context(), "", 50)
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.Equal(t, node.CurrentVersionID, items[0].ContentVersionID)
			case "refused":
				written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDFTextPages([]string{"searchable"}, false)))
				require.NoError(t, err)
				second, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "second.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
				require.NoError(t, err)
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
				_, err = fixture.catalog.PurgeDerivatives(t.Context(), store.PurgeRequest{ContentVersionIDs: []string{node.CurrentVersionID}})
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
	_, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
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
	name, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
	service := newPDFTextService(t, fixture, profile)
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic text"}, false), "", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	require.Empty(t, plan.RenditionIneligibleReason)
	job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	status, err := service.Status(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
}

//nolint:paralleltest // PDFium accounts for process-wide RSS.
func TestPDFTextPasswordRevealsPageLimit(t *testing.T) {
	fixture := newPublicationFixture(t)
	name, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
	profile.Profile.Rendition.MaxUnits = 1
	service := newPDFTextService(t, fixture, profile)
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"first", "second"}, false), "open", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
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
	name, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
	service := newPDFTextService(t, fixture, profile)
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic searchable text"}, false), "open", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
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
	worker, err := NewRenditionWorker(RenditionWorkerConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: service.renditions, Gate: service.gate, Owner: "daemon-test", LeaseDuration: time.Minute, IdleDelay: time.Millisecond})
	require.NoError(t, err)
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
	status, err := service.Status(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	view, err := fixture.catalog.ResolveRenditionText(t.Context(), store.RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: node.CurrentVersionID, SourceSHA256: node.BlobHash, SourceSize: node.Size, ProfileFingerprint: service.profiles[name].record.Fingerprint})
	require.NoError(t, err)
	require.False(t, view.Empty)
	reader, _, err := fixture.blobs.OpenStreamContext(t.Context(), node.BlobHash)
	require.NoError(t, err)
	original, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, data, original)
	plan, err = service.Plan(t.Context(), selector)
	require.NoError(t, err)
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
	name, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
	provider := &inspectionCountingProvider{RenditionProvider: profile.RenditionProvider}
	profile.RenditionProvider = provider
	service := newPDFTextService(t, fixture, profile)
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic text"}, false), "open", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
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
	_, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
	provider := &passwordCountingProvider{RenditionProvider: profile.RenditionProvider, passwords: []string{}, supported: true}
	profile.RenditionProvider = provider
	service := newPDFTextService(t, fixture, profile)
	runner := &PDFTextRunner{Service: service}
	require.NoError(t, runner.Initialize(t.Context()))
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFTextPages([]string{"synthetic text"}, false), "", "owner", 128)
	require.NoError(t, err)
	node := replacePDFSource(t, fixture, data)
	require.NoError(t, runner.process(t.Context(), store.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID}))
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
	_, profile, err := NewPDFTextProfile()
	require.NoError(t, err)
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
	require.NoError(t, runner.process(t.Context(), store.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID}))
	require.Empty(t, runner.skips)
}
