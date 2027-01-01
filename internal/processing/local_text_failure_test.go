package processing

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/packstore"
)

func startBuildingLocalText(t *testing.T, setup *LocalTextSetup) func() {
	t.Helper()
	setup.Service.profiles[config.LocalTextProfile] = setup.Service.profiles[setup.Selected]
	setup.Selected = config.LocalTextProfile
	setup.Service.SetBuilding(true)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- setup.Backfill(ctx, nil) }()
	synctest.Wait()
	return func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	}
}

func publishLocalText(t *testing.T, setup *LocalTextSetup) {
	t.Helper()
	space := setup.Service.profiles[setup.Selected].vectorSpaces["chunk"]
	require.NoError(t, setup.Service.rebuildVectorSpaces(t.Context(), []string{space}))
}

type interruptedLocalReader struct {
	*plaintext.Provider

	calls int
}

func (r *interruptedLocalReader) Render(ctx context.Context, upload document.AuthorizedUpload, auth document.RenditionAuthorization) (document.RenditionResult, error) {
	r.calls++
	if r.calls == 1 {
		<-ctx.Done()
		return document.RenditionResult{}, ctx.Err()
	}
	return r.Provider.Render(ctx, upload, auth)
}

func TestLocalTextBackfillResumesInterruptedPlainText(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
		require.NoError(t, err)
		reader := &interruptedLocalReader{Provider: provider}
		fixture, setup := newLocalTextBackfillFixture(t, reader)
		mustTrash(t, fixture.catalog, mustVersion(t, fixture.catalog, fixture.versionID).NodeID, corestore.UnconditionalRev)
		storeFile(t, fixture.catalog, fixture.blobs, "note.txt", []byte("interrupted note"), "text/plain")
		stop := startBuildingLocalText(t, setup)
		stop()
		require.Equal(t, 1, reader.calls)

		require.NoError(t, fixture.catalog.ExpireInterruptedRenditionLeases(t.Context(), time.Now()))
		defer startBuildingLocalText(t, setup)()
		require.Equal(t, 2, reader.calls)
		require.Empty(t, mustTargets(t, setup, 50))
		publishLocalText(t, setup)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.False(t, setup.Service.Building())
	})
}

type retryingLocalReader struct {
	*workerProvider

	unreadable map[string]bool
	readErr    error
	recovered  atomic.Bool
}

func (r *retryingLocalReader) Render(ctx context.Context, upload document.AuthorizedUpload, auth document.RenditionAuthorization) (document.RenditionResult, error) {
	if r.unreadable[auth.SourceSHA256] && !r.recovered.Load() {
		return document.RenditionResult{}, r.readErr
	}
	return r.workerProvider.Render(ctx, upload, auth)
}

func newRetryingLocalReaderFixture(t *testing.T, providers ...document.EmbeddingProvider) (publicationFixture, *LocalTextSetup, *retryingLocalReader, []processingstore.DocumentSummary) {
	t.Helper()
	reader := &retryingLocalReader{workerProvider: newWorkerProvider(t), readErr: workerProviderError(t, document.RenditionErrorTransient)}
	reader.descriptor.ID = document.PDFTextProviderID
	reader.descriptor = mustRenditionDescriptor(t, reader.descriptor)
	fixture, setup := newLocalTextBackfillFixture(t, reader, providers...)
	mustTrash(t, fixture.catalog, mustVersion(t, fixture.catalog, fixture.versionID).NodeID, corestore.UnconditionalRev)
	storeFile(t, fixture.catalog, fixture.blobs, "one.pdf", mediatest.PDF(), "application/pdf")
	storeFile(t, fixture.catalog, fixture.blobs, "two.pdf", append(mediatest.PDF(), "\n% second\n"...), "application/pdf")
	// The lane orders documents by version ID, independent of import order.
	targets := mustTargets(t, setup, 50)
	require.Len(t, targets, 2)
	reader.unreadable = map[string]bool{mustVersion(t, fixture.catalog, targets[0].ContentVersionID).BlobHash: true}
	return fixture, setup, reader, targets
}

func TestLocalTextBackfillUnreadableOriginal(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"missing", "corrupt", "unavailable", "no location"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
				require.NoError(t, err)
				f, setup := newLocalTextBackfillFixture(t, reader)
				mustTrash(t, f.catalog, mustVersion(t, f.catalog, f.versionID).NodeID, corestore.UnconditionalRev)
				bad := storeFile(t, f.catalog, f.blobs, "bad.txt", []byte("first note"), "text/plain")
				storeFile(t, f.catalog, f.blobs, "good.txt", []byte("second note"), "text/plain")
				layout, err := packstore.NewLayout(filepath.Join(filepath.Dir(f.databasePath), "blobs"),
					packstore.LayoutOptions{Staging: packstore.StagingStoreDirectory, StagingDir: "tmp"})
				require.NoError(t, err)
				hash := mustVersion(t, f.catalog, bad.CurrentVersionID).BlobHash
				path := layout.LoosePath(packstore.Hash(hash))
				switch failure {
				case "missing":
					require.NoError(t, os.Remove(path))
				case "no location":
					storetest.MustExec(t, f.catalog.DB, `DELETE FROM blob_locations WHERE blob_hash=$1`, hash)
					_, err := setup.Service.Plan(t.Context(), Selector{Profile: setup.Selected, NodeID: bad.ID, ContentVersionID: bad.CurrentVersionID})
					require.ErrorIs(t, err, packstore.ErrPhysicalAuthorityMissing)
				case "unavailable":
					// Only this file lives on a store with no connected backend.
					offline, err := f.catalog.PrepareSecondaryBlobStore("offline", "filesystem", "offline")
					require.NoError(t, err)
					require.NoError(t, f.catalog.RegisterBlobStore(t.Context(), offline))
					storetest.MustExec(t, f.catalog.DB, `UPDATE blob_locations SET store_id=$1 WHERE blob_hash=$2`, offline.ID, hash)
					_, err = setup.Service.Plan(t.Context(), Selector{Profile: setup.Selected, NodeID: bad.ID, ContentVersionID: bad.CurrentVersionID})
					require.ErrorIs(t, err, packstore.ErrStoreUnavailable)
				case "corrupt":
					require.NoError(t, os.WriteFile(path, []byte("wrong note"), 0o600))
				}
				defer startBuildingLocalText(t, setup)()
				publishLocalText(t, setup)
				time.Sleep(5 * time.Second)
				synctest.Wait()
				require.False(t, setup.Service.Building())
				pending := mustTargets(t, setup, 50)
				require.Len(t, pending, 1)
				require.Equal(t, bad.CurrentVersionID, pending[0].ContentVersionID)
			})
		})
	}
}

func TestLocalTextBackfillWaitsAfterLastIndexedFileIsTrashed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reader, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
		require.NoError(t, err)
		f, setup := newLocalTextBackfillFixture(t, reader)
		mustTrash(t, f.catalog, mustVersion(t, f.catalog, f.versionID).NodeID, corestore.UnconditionalRev)
		indexed := storeFile(t, f.catalog, f.blobs, "indexed.txt", []byte("indexed note"), "text/plain")
		require.NoError(t, setup.process(t.Context(), mustTargets(t, setup, 1)[0]))
		publishLocalText(t, setup)

		// The publisher has not retired the old head yet.
		mustTrash(t, f.catalog, indexed.ID, corestore.UnconditionalRev)
		space := setup.Service.profiles[setup.Selected].vectorSpaces["chunk"]
		_, err = f.catalog.ActiveVectorIndexHead(t.Context(), space)
		require.NoError(t, err)
		missing := storeFile(t, f.catalog, f.blobs, "missing.txt", []byte("missing note"), "text/plain")
		require.NoError(t, f.blobs.Remove(mustVersion(t, f.catalog, missing.CurrentVersionID).BlobHash))
		covered := 0
		setup.OnCovered = func(string) error { covered++; return nil }
		defer startBuildingLocalText(t, setup)()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.True(t, setup.Service.Building())
		require.Zero(t, covered)

		storeFile(t, f.catalog, f.blobs, "new.txt", []byte("new note"), "text/plain")
		time.Sleep(10 * time.Second)
		synctest.Wait()
		publishLocalText(t, setup)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.False(t, setup.Service.Building())
		require.Equal(t, 1, covered)
	})
}

func TestLocalTextBackfillCoverageWithUnreadableFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		failure      document.RenditionErrorCode
		files        int
		embeddingErr error
	}{
		{"operator required", document.RenditionErrorAmbiguousSubmission, 2, nil},
		{"embedder unavailable", document.RenditionErrorTransient, 51, ErrEmbeddingRuntimeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader := &retryingLocalReader{workerProvider: newWorkerProvider(t), unreadable: make(map[string]bool), readErr: workerProviderError(t, tc.failure)}
				reader.descriptor.ID = document.PDFTextProviderID
				reader.descriptor = mustRenditionDescriptor(t, reader.descriptor)
				reader.textForSource = true
				var embeddingErr error
				embedder := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error { return embeddingErr }}
				fixture, setup := newLocalTextBackfillFixture(t, reader, embedder)
				mustTrash(t, fixture.catalog, mustVersion(t, fixture.catalog, fixture.versionID).NodeID, corestore.UnconditionalRev)
				if tc.embeddingErr != nil {
					// Without a published index, keyword fallback would hide a misclassified embedding failure.
					indexed := storeFile(t, fixture.catalog, fixture.blobs, "indexed.pdf", mediatest.PDF(), "application/pdf")
					selector := Selector{Profile: setup.Selected, NodeID: indexed.ID, ContentVersionID: indexed.CurrentVersionID}
					plan := mustPlan(t, setup.Service, selector)
					mustStart(t, setup.Service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
					_, err := fixture.catalog.ActiveVectorIndexHead(t.Context(), setup.Service.profiles[setup.Selected].vectorSpaces["chunk"])
					require.NoError(t, err)
					embeddingErr = tc.embeddingErr
				}
				for i := range tc.files {
					name := strconv.Itoa(i) + ".pdf"
					storeFile(t, fixture.catalog, fixture.blobs, name, append(mediatest.PDF(), "\n% "+name...), "application/pdf")
				}
				// Put the embedding failure on page one and only reader failures on page two.
				targets := mustTargets(t, setup, 100)
				require.Len(t, targets, tc.files)
				unread := targets[1:]
				for _, target := range unread {
					reader.unreadable[mustVersion(t, fixture.catalog, target.ContentVersionID).BlobHash] = true
				}
				covered := 0
				setup.OnCovered = func(string) error { covered++; return nil }
				defer startBuildingLocalText(t, setup)()
				time.Sleep(5 * time.Second)
				synctest.Wait()
				require.True(t, setup.Service.Building())
				require.Zero(t, covered)
				publishLocalText(t, setup)
				time.Sleep(5 * time.Second)
				synctest.Wait()
				if tc.embeddingErr != nil {
					// Let foreground retries finish so the backfill can scan both pages again.
					time.Sleep(4 * time.Minute)
					synctest.Wait()
					jobs := mustEmbeddingJobs(t, fixture.catalog, targets[0].ContentVersionID, setup.Service.profiles[setup.Selected].record.Fingerprint)
					require.Len(t, jobs, 1)
					require.Equal(t, processingstore.EmbeddingFailureProviderUnavailable, jobs[0].FailureCode)
					require.GreaterOrEqual(t, jobs[0].ClaimCount, processingstore.EmbeddingJobMaxClaims)
					require.True(t, setup.Service.Building())
					require.Zero(t, covered)
					require.Equal(t, targets, mustTargets(t, setup, 100))
					return
				}
				require.False(t, setup.Service.Building())
				require.Equal(t, 1, covered)
				require.Equal(t, unread, mustTargets(t, setup, 100))
			})
		})
	}
}

func TestLocalTextBackfillRetriesWhileSavingCoverageFails(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		_, setup, reader, _ := newRetryingLocalReaderFixture(t)
		attempts := 0
		setup.OnCovered = func(string) error {
			attempts++
			return errors.New("cannot save coverage")
		}
		defer startBuildingLocalText(t, setup)()
		publishLocalText(t, setup)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.Positive(t, attempts)
		reader.recovered.Store(true)
		time.Sleep(20 * time.Second)
		synctest.Wait()
		require.Empty(t, mustTargets(t, setup, 50))
		require.True(t, setup.Service.Building())
	})
}

func TestLocalTextBackfillWaitsForUnavailableIndex(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f, setup, _, _ := newRetryingLocalReaderFixture(t)
		defer startBuildingLocalText(t, setup)()
		space := setup.Service.profiles[setup.Selected].vectorSpaces["chunk"]
		source, err := f.catalog.CaptureVectorIndexSource(t.Context(), space)
		require.NoError(t, err)
		require.Len(t, source.Members, 1)
		require.NoError(t, f.blobs.Remove(source.Members[0].PayloadBlobHash))
		indexer, err := setup.Service.newVectorIndexWorker(func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			return f.catalog.ReadVectorIndexVectorSet(ctx, f.blobs, member)
		})
		require.NoError(t, err)
		report, err := indexer.Restore(t.Context())
		require.NoError(t, err)
		require.Len(t, report.Unavailable, 1)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.True(t, setup.Service.Building())
	})
}

func TestLocalTextBackfillMovesPastRetryingReader(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture, setup, reader, targets := newRetryingLocalReaderFixture(t)
		version := mustVersion(t, fixture.catalog, targets[0].ContentVersionID)
		node := mustNode(t, fixture.catalog, targets[0].NodeID)
		profile := setup.Service.profiles[setup.Selected]
		queued, _, err := setup.Service.enqueueRendition(t.Context(), node, version, profile, setup.Service.renditionConsentRequest(profile), "")
		require.NoError(t, err)
		covered := 0
		setup.OnCovered = func(string) error { covered++; return nil }
		defer startBuildingLocalText(t, setup)()
		embeddings := mustEmbeddingJobs(t, fixture.catalog, targets[1].ContentVersionID, profile.record.Fingerprint)
		require.Len(t, embeddings, 1)
		require.Equal(t, "completed", embeddings[0].State)
		require.Equal(t, targets[:1], mustTargets(t, setup, 50))

		require.True(t, setup.Service.Building())
		publishLocalText(t, setup)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.False(t, setup.Service.Building())
		require.Equal(t, 1, covered)
		job := mustRenditionJob(t, fixture.catalog, queued.ID)
		require.Equal(t, version.BlobHash, job.SourceSHA256)
		require.Equal(t, processingstore.RenditionJobRetryWait, job.State)
		require.Equal(t, processingstore.RenditionFailureTransient, job.FailureCode)
		require.Equal(t, 2, job.ProviderAttempts)
		require.Equal(t, targets[:1], mustTargets(t, setup, 50))

		reader.recovered.Store(true)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		view := mustActiveRendition(t, fixture.catalog, targets[0].ContentVersionID, profile.record.Fingerprint)
		require.Equal(t, job.ID, view.Build.ID)
		require.Equal(t, processingstore.RenditionJobCompleted, mustRenditionJob(t, fixture.catalog, job.ID).State)
		require.Empty(t, mustTargets(t, setup, 50))
		require.Equal(t, 1, covered)
	})
}

// docbank#2497: one rejected key stops setup before it sends another file.
func TestLocalTextSetupStopsAtRejectedKey(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renderer := newWorkerProvider(t)
		renderer.textForSource = true
		fixture, original := newLocalTextBackfillFixture(t, renderer)
		for i := range 2 {
			written := mustWriteBlob(t, fixture.blobs, bytes.NewReader(append(mediatest.PDF(), []byte("\n% doc "+strconv.Itoa(i))...)))
			mustFile(t, fixture.catalog, fixture.catalog.RootID(), "f"+strconv.Itoa(i)+".pdf", written.Hash, written.Size,
				"application/pdf", processingBlobPhysical(t, written))
		}
		renderer.renderErr = workerProviderError(t, document.RenditionErrorAuthentication)
		saved := "previous"
		setup := newLocalTextMoveSetup(t, original.Service, &saved)
		move, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		_, err = setup.Apply(t.Context(), "local", move.Fingerprint)
		require.ErrorIs(t, err, ErrConversionKeyRejected)
		require.Equal(t, 1, renderer.calls)
		require.Equal(t, "previous", saved)
	})
}

func TestLocalTextMoveWithPendingProviderFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var failing atomic.Bool
		var attempts atomic.Int64
		provider := &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error {
			if failing.Load() {
				attempts.Add(1)
				return errors.New("synthetic pending-document provider outage")
			}
			return nil
		}}
		renderer := newWorkerProvider(t)
		renderer.textForSource = true
		fixture, original := newLocalTextBackfillFixture(t, renderer, provider)
		source := original.Service
		indexed := storeFile(t, fixture.catalog, fixture.blobs, "indexed.pdf", mediatest.PDF(), "application/pdf")
		selector := Selector{Profile: "pdf", NodeID: indexed.ID, ContentVersionID: indexed.CurrentVersionID}
		plan := mustPlan(t, source, selector)
		mustStart(t, source, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		request := SearchRequest{Profile: "pdf", Query: "synthetic", Mode: "semantic", Limit: 10, AllLive: &querystore.SearchOptions{}}
		before := mustSearch(t, source, request)
		require.Len(t, before.Results, 1)
		saved := "previous-profile"
		setup := newLocalTextMoveSetup(t, source, &saved)
		move, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		require.Contains(t, move.VectorEffect, "processes 2 documents before setup returns")
		pending := mustWriteBlob(t, fixture.blobs, bytes.NewReader(append(mediatest.PDF(), []byte("\n% pending document")...)))
		mustFile(t, fixture.catalog, fixture.catalog.RootID(), "pending.pdf", pending.Hash, pending.Size, "application/pdf", processingBlobPhysical(t, pending))
		failing.Store(true)
		_, err = setup.Apply(t.Context(), "local", move.Fingerprint)
		require.ErrorIs(t, err, ErrConsentSaved)
		require.ErrorContains(t, err, string(processingstore.EmbeddingFailureProviderUnavailable))
		require.Equal(t, "previous-profile", saved)
		require.Positive(t, attempts.Load())
		failing.Store(false)
		after := mustSearch(t, source, request)
		require.Len(t, after.Results, 1)
		require.Equal(t, before.Results[0].Document, after.Results[0].Document)
	})
}

func TestLocalTextServerProbesMovedBinding(t *testing.T) {
	t.Parallel()
	descriptor := embeddingWorkerDescriptor(t)
	descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
	descriptor = mustEmbeddingDescriptor(t, descriptor)
	retainedDescriptor := descriptor
	retainedDescriptor.ModelRevision, retainedDescriptor.Fingerprint = "retained", ""
	retainedDescriptor = mustEmbeddingDescriptor(t, retainedDescriptor)
	var movedCalls, retainedCalls atomic.Int64
	moved := localTextEmbeddingProvider{descriptor: descriptor, embed: func(context.Context) error {
		movedCalls.Add(1)
		return errors.New("synthetic target unavailable")
	}}
	retained := localTextEmbeddingProvider{descriptor: retainedDescriptor, embed: func(context.Context) error {
		retainedCalls.Add(1)
		return nil
	}}
	fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t), moved)
	version := mustVersion(t, fixture.catalog, fixture.versionID)
	node := mustNode(t, fixture.catalog, version.NodeID)
	mustTrash(t, fixture.catalog, node.ID, node.Revision)
	target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
	saved := false
	var consent []processingstore.ProviderOperationAuthorizationRequest
	setup := &LocalTextSetup{Service: original.Service, Selected: "pdf"}
	setup.CandidateTarget = func(_ LocalTextTarget, name string) (*Service, []LocalTextRetained, error) {
		profile := original.Service.profiles[name]
		portable := profile.portable
		portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
		portable.Embeddings[0].AuthorizationFingerprint = processingstore.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
		media := portable.Embeddings[0]
		media.Name, media.InputKind = "aaa-media", document.EmbeddingInputOriginalFile
		media.Descriptor.Fingerprint = retainedDescriptor.Fingerprint
		media.AuthorizationFingerprint = workerHash("retained-auth")
		media.Chunk, media.MaxInputTokens = nil, 0
		portable.Embeddings = append(portable.Embeddings, media)
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": moved, "aaa-media": retained}, Tokenizers: profile.tokenizers}}})
		if err == nil {
			consent = service.profileConsentRequests(service.profiles[name])
		}
		return service, nil, err
	}
	setup.SaveTarget = func([]string, LocalTextTarget) error { saved = true; return nil }
	plan, err := setup.PlanTarget(t.Context(), target)
	require.NoError(t, err)
	require.Contains(t, plan.VectorEffect, "0 documents")
	_, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
	require.ErrorIs(t, err, ErrEmbeddingRuntimeUnavailable)
	require.EqualValues(t, 1, movedCalls.Load())
	require.Zero(t, retainedCalls.Load())
	require.False(t, saved)
	for _, request := range consent {
		_, err = fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
		require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
	}
}

func TestLocalTextServerRejectsRebuildFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		failure   error
		rendition bool
		probe     bool
		expected  string
	}{
		{"rendition", nil, true, false, ""},
		{"malformed", document.ErrEmbeddingInvalidResult, false, false, string(processingstore.EmbeddingFailureInvalidResponse)},
		{"rejected", errors.New("synthetic document rejection"), false, false, string(processingstore.EmbeddingFailureInputRejected)},
		{"probe", errors.New("synthetic probe failure"), false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				renderer := newWorkerProvider(t)
				if tc.rendition {
					renderer.renderErr = workerProviderError(t, document.RenditionErrorAuthentication)
				}
				descriptor := embeddingWorkerDescriptor(t)
				descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
				descriptor = mustEmbeddingDescriptor(t, descriptor)
				var calls atomic.Int64
				provider := localTextEmbeddingProvider{descriptor: descriptor, embed: func(context.Context) error {
					if calls.Add(1) > 1 || tc.probe {
						return tc.failure
					}
					return nil
				}}
				fixture, original := newLocalTextBackfillFixture(t, renderer, provider)
				written := mustWriteBlob(t, fixture.blobs, bytes.NewReader(mediatest.PDF()))
				version := mustVersion(t, fixture.catalog, fixture.versionID)
				node := mustNode(t, fixture.catalog, version.NodeID)
				mustReplace(t, fixture.catalog, node.ID, node.Revision, written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
				source := original.Service
				saved := false
				setup := &LocalTextSetup{Service: source, Selected: "pdf"}
				var consent []processingstore.ProviderOperationAuthorizationRequest
				setup.CandidateTarget = func(target LocalTextTarget, name string) (*Service, []LocalTextRetained, error) {
					profile := source.profiles["pdf"]
					portable := profile.portable
					portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
					portable.Embeddings[0].AuthorizationFingerprint = processingstore.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
					service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: profile.embedders, Tokenizers: profile.tokenizers, EmbeddingClassifiers: map[string]func(error) (EmbeddingProviderFailure, time.Duration){"chunk": func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderPermanent, 0 }}}}})
					if err == nil {
						consent = service.profileConsentRequests(service.profiles[name])
					}
					return service, nil, err
				}
				setup.SaveTarget = func([]string, LocalTextTarget) error { saved = true; return nil }
				target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
				plan, err := setup.PlanTarget(t.Context(), target)
				require.NoError(t, err)
				if tc.probe {
					for _, request := range consent {
						_, err = fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
						require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
					}
				}
				_, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
				if tc.probe {
					require.ErrorIs(t, err, ErrEmbeddingRuntimeUnavailable)
					require.NotErrorIs(t, err, ErrConsentSaved)
					for _, request := range consent {
						_, consentErr := fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
						require.ErrorIs(t, consentErr, processingstore.ErrProcessingConsentRequired)
					}
				} else if tc.rendition {
					require.ErrorIs(t, err, ErrRenditionFailed)
					require.ErrorIs(t, err, ErrConversionKeyRejected)
				} else {
					require.ErrorContains(t, err, tc.expected)
					require.Greater(t, calls.Load(), int64(1))
				}
				if !tc.probe {
					require.ErrorIs(t, err, ErrConsentSaved)
				}
				require.False(t, saved)
			})
		})
	}
}

type LocalTextLimitFixture struct {
	Setup     *LocalTextSetup
	StoreFile func(string, []byte, string) corestore.Node
	Limit     int
	Calls     *int
}

func NewLocalTextLimitFixture(t *testing.T, saved *string, output string, formats ...document.RenditionFormatCapability) LocalTextLimitFixture {
	t.Helper()
	renderer := newWorkerProvider(t)
	renderer.text = output
	renderer.descriptor.Fingerprint = ""
	renderer.descriptor.SupportedFormats = append(renderer.descriptor.SupportedFormats, formats...)
	renderer.descriptor = mustRenditionDescriptor(t, renderer.descriptor)
	fixture, original := newLocalTextBackfillFixture(t, renderer)
	return LocalTextLimitFixture{
		Setup: newLocalTextMoveSetup(t, original.Service, saved),
		StoreFile: func(name string, data []byte, mime string) corestore.Node {
			return storeFile(t, fixture.catalog, fixture.blobs, name, data, mime)
		},
		Limit: original.Service.profiles["pdf"].portable.EvidenceLexical.MaxDocumentChars,
		Calls: &renderer.calls,
	}
}

func setLocalTextCandidateTarget(t *testing.T, setup *LocalTextSetup) {
	t.Helper()
	source := setup.Service
	setup.CandidateTarget = func(target LocalTextTarget, name string) (*Service, []LocalTextRetained, error) {
		profile := source.profiles[name]
		portable := profile.portable
		portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
		portable.Embeddings[0].AuthorizationFingerprint = processingstore.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
		service, err := NewService(t.Context(), ServiceConfig{Catalog: source.catalog, Blobs: source.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: profile.embedders, Tokenizers: profile.tokenizers}}})
		return service, nil, err
	}
}

func TestLocalTextSetupMovesPastRetryingReader(t *testing.T) {
	t.Parallel()
	for _, server := range []bool{false, true} {
		t.Run("server="+strconv.FormatBool(server), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				descriptor := embeddingWorkerDescriptor(t)
				descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
				fixture, original, reader, targets := newRetryingLocalReaderFixture(t, localTextEmbeddingProvider{descriptor: mustEmbeddingDescriptor(t, descriptor)})
				first, second := targets[0], targets[1]

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
				defer cancel()
				var saved string
				setup := newLocalTextMoveSetup(t, original.Service, &saved)
				var logs bytes.Buffer
				setup.logger = slog.New(slog.NewJSONHandler(&logs, nil))
				var applied LocalTextPlan
				var switched *Service
				if server {
					setLocalTextCandidateTarget(t, setup)
					setup.SaveTarget = func([]string, LocalTextTarget) error { saved = "server"; return nil }
					target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
					plan, err := setup.PlanTarget(ctx, target)
					require.NoError(t, err)
					applied, err = setup.ApplyTarget(ctx, target, plan.Fingerprint)
					require.NoError(t, err)
					require.Equal(t, "server", saved)
					switched, _, err = setup.CandidateTarget(target, "pdf")
					require.NoError(t, err)
					t.Cleanup(switched.Stop)
				} else {
					plan, err := setup.Plan(ctx, "local")
					require.NoError(t, err)
					applied, err = setup.Apply(ctx, "local", plan.Fingerprint)
					require.NoError(t, err)
					require.Equal(t, "pdf", saved)
					switched, err = setup.Candidate("local", saved)
					require.NoError(t, err)
				}
				require.Equal(t, []LocalTextSkipped{{Path: "/" + first.Name, Code: "retry_wait"}}, applied.Skipped)
				require.Contains(t, logs.String(), `"code":"retry_wait"`)
				items, err := fixture.catalog.ResolveDocumentSummaries(ctx, []querystore.DocumentCatalogIdentity{{NodeID: first.NodeID, ContentVersionID: first.ContentVersionID, Path: "/" + first.Name}})
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.Equal(t, string(processingstore.RenditionJobRetryWait), items[0].LatestProcessingState)
				requireEmbedded := func(version string) {
					t.Helper()
					jobs := mustEmbeddingJobs(t, fixture.catalog, version, switched.profiles["pdf"].record.Fingerprint)
					require.Len(t, jobs, 1)
					require.Equal(t, "completed", jobs[0].State)
				}
				requireEmbedded(second.ContentVersionID)

				reader.recovered.Store(true)
				restarted := &LocalTextSetup{Service: switched, Selected: "pdf"}
				done := make(chan error, 1)
				go func() { done <- restarted.Backfill(ctx, nil) }()
				time.Sleep(10 * time.Second)
				synctest.Wait()
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
				requireEmbedded(first.ContentVersionID)
			})
		})
	}
}

// A file the provider refuses is listed, and setup still finishes.
func TestLocalTextSetupListsRefusedFile(t *testing.T) {
	t.Parallel()
	for _, server := range []bool{false, true} {
		t.Run("server="+strconv.FormatBool(server), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				renderer := newWorkerProvider(t)
				renderer.renderErr = workerProviderError(t, document.RenditionErrorUnsupportedInput)
				descriptor := embeddingWorkerDescriptor(t)
				descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
				descriptor = mustEmbeddingDescriptor(t, descriptor)
				fixture, original := newLocalTextBackfillFixture(t, renderer,
					localTextEmbeddingProvider{descriptor: descriptor})
				source := original.Service
				content := append(mediatest.PDF(), []byte("\n% refused")...)
				refused := storeFile(t, fixture.catalog, fixture.blobs, "refused.pdf", content, "application/pdf")
				folder, err := fixture.catalog.Mkdir(t.Context(), fixture.catalog.RootID(), "copies")
				require.NoError(t, err)
				written := mustWriteBlob(t, fixture.blobs, bytes.NewReader(content))
				mustFile(t, fixture.catalog, folder.ID, refused.Name, written.Hash, written.Size,
					"application/pdf", processingBlobPhysical(t, written))
				saved := "previous-profile"
				setup := newLocalTextMoveSetup(t, source, &saved)
				if server {
					// Both profiles move to the new server and share one conversion.
					source.profiles["other"] = source.profiles["pdf"]
					setLocalTextCandidateTarget(t, setup)
					setup.SaveTarget = func([]string, LocalTextTarget) error { saved = "server"; return nil }
				}
				callsPerRun := 2
				if server {
					callsPerRun = 4
				}
				for run := 1; run <= 2; run++ {
					saved = "previous-profile"
					var applied LocalTextPlan
					if server {
						target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
						plan, err := setup.PlanTarget(t.Context(), target)
						require.NoError(t, err)
						require.Len(t, plan.Profiles, 2)
						applied, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
						require.NoError(t, err)
					} else {
						plan, err := setup.Plan(t.Context(), "local")
						require.NoError(t, err)
						applied, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
						require.NoError(t, err)
					}
					require.NotEqual(t, "previous-profile", saved)
					require.Equal(t, run*callsPerRun, renderer.calls)
					require.Equal(t, []LocalTextSkipped{
						{Path: "/copies/refused.pdf", Code: "unsupported_input"},
						{Path: "/refused.pdf", Code: "unsupported_input"},
					}, applied.Skipped)
				}
			})
		})
	}
}

// A conversion whose result is unknown waits for an operator. Setup lists the
// file and finishes, on the first run and every later one. A changed copy is a
// new conversion.
func TestLocalTextSetupListsUnresolvedFile(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renderer := newWorkerProvider(t)
		renderer.renderErr = workerProviderError(t, document.RenditionErrorAmbiguousSubmission)
		fixture, original := newLocalTextBackfillFixture(t, renderer)
		file := storeFile(t, fixture.catalog, fixture.blobs, "unresolved.pdf",
			append(mediatest.PDF(), []byte("\n% unresolved")...), "application/pdf")
		saved := "previous-profile"
		setup := newLocalTextMoveSetup(t, original.Service, &saved)
		for run := range 2 {
			plan, err := setup.Plan(t.Context(), "local")
			require.NoError(t, err)
			applied, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
			require.NoError(t, err, run)
			require.Contains(t, applied.Skipped,
				LocalTextSkipped{Path: "/" + file.Name, Code: "operator_required"}, run)
		}
		require.Equal(t, 1, renderer.calls)
		renderer.renderErr, renderer.textForSource = nil, true
		storeFile(t, fixture.catalog, fixture.blobs, "exported-again.pdf",
			append(mediatest.PDF(), []byte("\n% exported again")...), "application/pdf")
		plan, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		applied, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
		require.NoError(t, err)
		require.Equal(t, 2, renderer.calls)
		require.Equal(t, []LocalTextSkipped{{Path: "/" + file.Name, Code: "operator_required"}}, applied.Skipped)
	})
}

// docbank#2497: a file that failed under a wrong key converts once the key is
// fixed and someone builds it again.
func TestFailedConversionRunsAgainOnRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		renderer := newWorkerProvider(t)
		renderer.renderErr = workerProviderError(t, document.RenditionErrorAuthentication)
		fixture, original := newLocalTextBackfillFixture(t, renderer,
			&localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)})
		source := original.Service
		var logged bytes.Buffer
		source.logger = slog.New(slog.NewTextHandler(&logged, nil))
		node := storeFile(t, fixture.catalog, fixture.blobs, "wrongkey.pdf", mediatest.PDF(), "application/pdf")
		selector := Selector{Profile: "pdf", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
		request := StartRequest{Selector: selector, PlanFingerprint: mustPlan(t, source, selector).Fingerprint, Consent: true}
		_, err := source.Start(t.Context(), request)
		require.ErrorIs(t, err, ErrRenditionFailed)
		require.ErrorContains(t, err, string(processingstore.RenditionFailureProviderAuthentication))
		require.Equal(t, 1, renderer.calls)
		require.Contains(t, logged.String(), "document conversion failed")
		renderer.renderErr = nil

		background := request
		background.runOptions = processingRunOptions{noTaskWait: true}
		_, err = source.Start(t.Context(), background)
		require.ErrorIs(t, err, ErrRenditionFailed)
		require.Equal(t, 1, renderer.calls, "a background lane must not send a failed file again")

		// A second build is a new request even at the same clock tick.
		mustStart(t, source, request)
		require.Equal(t, 2, renderer.calls)
	})
}
