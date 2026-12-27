package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedlocal/embedassets"
)

func TestLocalTextStartupErrorSummary(t *testing.T) {
	t.Parallel()
	cause := errors.New("connection refused")
	failure := &LocalTextStartupError{Cause: &url.Error{Op: "Get", URL: "https://models.example/download", Err: fmt.Errorf("dial: %w", cause)}}
	require.Equal(t, "The model download from models.example failed (connection refused)", failure.Summary())
	failure.Cause = cause
	require.Equal(t, "Docbank couldn't download or start the model.", failure.Summary())
}

func localTextTestProfile(tb testing.TB, renderer document.RenditionProvider, embedder document.EmbeddingProvider) document.ProcessingProfileV1 {
	tb.Helper()
	var profile, embeddings document.ProcessingProfileV1
	require.NoError(tb, json.Unmarshal(workerProcessingProfile(tb, renderer.Descriptor()).CanonicalProfile, &profile))
	require.NoError(tb, json.Unmarshal(embeddingWorkerProfile(tb, embedder.Descriptor()).CanonicalProfile, &embeddings))
	profile.Rendition.TrustBoundary = string(renderer.Descriptor().TrustBoundary)
	profile.Embeddings = embeddings.Embeddings
	return profile
}

type localTextReranker struct{}

func (localTextReranker) Rerank(context.Context, retrieval.RerankingRequest) ([]retrieval.RerankScore, error) {
	return nil, errors.New("unexpected reranking during text setup")
}

func TestTurnOffDuringLocalTextApply(t *testing.T) {
	t.Parallel()
	var setup LocalTextSetup
	switched := errors.New("switched")
	setup.Switch = func(enabled bool) error {
		require.False(t, enabled)
		require.False(t, setup.mu.TryLock())
		return switched
	}
	require.ErrorIs(t, setup.SetEnabled(false), switched)
}

func TestLocalTextFailedConsentAndSavePreserveSelection(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	renderer, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	embedder := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)}
	portable := localTextTestProfile(t, renderer, embedder)
	portable.Embeddings = portable.Embeddings[:1]
	config := ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
		Profiles: map[string]ProfileConfig{"local-text": {Profile: portable, RenditionProvider: renderer,
			EmbeddingProviders:  map[string]document.EmbeddingProvider{"chunk": embedder},
			Tokenizers:          map[string]document.Tokenizer{"chunk": embeddingIntegrationTokenizer{}},
			RerankingProvider:   localTextReranker{},
			RerankingProfile:    retrieval.RerankingProfile{ID: "synthetic-reranker", MaxCandidates: 2, MaxExcerptBytes: 4096},
			RerankingDeadline:   time.Second,
			RerankingDisclosure: RuntimeDisclosure{ImmediateProcessor: "synthetic", UltimateProcessor: "synthetic", Endpoint: "https://rerank.example.invalid", Deployment: workerHash("reranker")},
		}}}
	service, err := NewService(t.Context(), config)
	require.NoError(t, err)
	defer service.Stop()
	profile := service.profiles["local-text"]
	binding := profile.portable.Embeddings[0]
	requests := service.profileConsentRequests(profile)
	require.Greater(t, len(requests), 1)
	for _, request := range requests[:len(requests)-1] {
		_, err = fixture.catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint, DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses, RetainedArtifactClasses: request.RetainedArtifactClasses})
		require.NoError(t, err)
	}
	full, err := service.ProfileConsentActive(t.Context(), "local-text")
	require.NoError(t, err)
	require.False(t, full)
	query, err := service.ProfileQueryConsentActive(t.Context(), "local-text", binding.Name)
	require.NoError(t, err)
	require.True(t, query)
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	setup := &LocalTextSetup{Service: service, Selected: "local-text"}
	gateFailure := errors.New("synthetic grant failure")
	saveFailure := errors.New("synthetic save failure")
	setup.Candidate = func(string, string) (*Service, error) {
		next := config
		next.Gate = &localTextGrantGate{workerTestGate: newWorkerTestGate(), err: gateFailure}
		return NewService(t.Context(), next)
	}
	setup.Startup = func(context.Context, bool, string) error { return nil }
	saved := "previous-profile"
	setup.Save = func(name, _ string) error { saved = name; return nil }
	// Preview and apply review the operation without reopening originals.
	plan, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.Len(t, plan.Flow, 4)
	require.Equal(t, "reranking", plan.Flow[3].Capability)
	_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
	require.ErrorIs(t, err, gateFailure)
	require.Equal(t, "previous-profile", saved)
	nextConfig := config
	setup.Candidate = func(string, string) (*Service, error) {
		return NewService(t.Context(), nextConfig)
	}
	changed := config.Profiles["local-text"]
	changed.Profile.Rendition = new(*changed.Profile.Rendition)
	changed.Profile.Rendition.AuthorizationFingerprint = workerHash("changed-before-approval")
	nextConfig.Profiles = map[string]ProfileConfig{"local-text": changed}
	_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
	require.ErrorIs(t, err, ErrPlanChanged)
	require.Equal(t, "previous-profile", saved)
	nextConfig = config
	startupFailure := fmt.Errorf("resolve model example: exit status 1: write /private/model: %s", strings.ToUpper(syscall.ENOSPC.Error()))
	setup.Startup = func(context.Context, bool, string) error { return startupFailure }
	_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
	require.ErrorIs(t, err, startupFailure)
	var failure *LocalTextStartupError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, fmt.Sprintf("Docbank couldn't download or start the model (%s).", syscall.ENOSPC), failure.Summary())
	require.Equal(t, "previous-profile", saved)
	for _, request := range service.profileConsentRequests(service.profiles["local-text"]) {
		_, err := fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
		require.Error(t, err, "startup failure must leave consent unsaved")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	setup.Startup = func(ctx context.Context, _ bool, model string) error {
		err := embedassets.DownloadAsset(ctx, server.Client(), t.TempDir(), embedassets.Asset{Name: "model", URL: server.URL}, nil)
		return fmt.Errorf("resolve model %s: %w", model, err)
	}
	_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "Docbank couldn't download or start the model (HTTP 403 Forbidden).", failure.Summary())
	setup.Startup = func(context.Context, bool, string) error { return nil }
	setup.Save = func(string, string) error { return saveFailure }
	_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
	require.ErrorIs(t, err, ErrConsentSaved)
	require.ErrorIs(t, err, saveFailure)
	require.Equal(t, "previous-profile", saved)
	for _, request := range service.profileConsentRequests(service.profiles["local-text"]) {
		_, err := fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
		require.NoError(t, err, "consent remains saved when the selection write fails")
	}
	setup.Save = func(name, _ string) error { saved = name; return nil }
	_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, "local-text", saved)
}

func TestProfilesReportWhatSkipsPDFs(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	plain, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	embedder := &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)}
	portable := localTextTestProfile(t, plain, embedder)
	pdfName, pdfProfile, err := NewPDFTextProfile()
	require.NoError(t, err)
	unread := portable // no text reader at all
	unread.Rendition = nil
	unread.RetentionDisclosure.RetainSanitizedMarkdown = false
	unread.RetentionDisclosure.RetainProviderMarkdown = false
	unread.Embeddings = slices.DeleteFunc(slices.Clone(portable.Embeddings), isChunkEmbedding)
	service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{
			pdfName:  pdfProfile,
			"unread": {Profile: unread, EmbeddingProviders: map[string]document.EmbeddingProvider{"direct": embedder}},
			"text": {Profile: portable, RenditionProvider: plain,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": embedder, "direct": embedder},
				Tokenizers:         map[string]document.Tokenizer{"chunk": embeddingIntegrationTokenizer{}}},
		}})
	require.NoError(t, err)
	t.Cleanup(service.Stop)
	profiles := service.Profiles()
	require.Len(t, profiles, 3)
	require.False(t, profiles[0].TextSkipsPDFs)
	require.True(t, profiles[1].TextSkipsPDFs)
	require.Equal(t, []string{"chunk"}, profiles[1].PDFSkippingBindings)
	require.True(t, profiles[2].TextSkipsPDFs)
	require.Empty(t, profiles[2].PDFSkippingBindings)
}

func TestLocalTextSelection(t *testing.T) {
	t.Parallel()
	provider := &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)}
	fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t), provider)
	source := original.Service.profiles["pdf"]
	profileFor := func(name string) ProfileConfig {
		portable := source.portable
		portable.Rendition = new(*portable.Rendition)
		portable.Rendition.AuthorizationFingerprint = workerHash(name)
		return ProfileConfig{Profile: portable, RenditionProvider: source.provider,
			EmbeddingProviders: source.embedders, Tokenizers: source.tokenizers}
	}
	serviceFor := func(profiles map[string]ProfileConfig) *Service {
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
			Gate: newWorkerTestGate(), Profiles: profiles, SpoolDirectory: t.TempDir()})
		require.NoError(t, err)
		t.Cleanup(service.Stop)
		return service
	}
	service := serviceFor(map[string]ProfileConfig{"archive": profileFor("archive"),
		"aaa-unused": profileFor("unused"), "bbb-incompatible": profileFor("other")})
	setup := &LocalTextSetup{Service: service,
		Candidate: func(_ string, name string) (*Service, error) {
			if name == "" {
				name = "local-text"
			}
			if name == "bbb-incompatible" {
				return nil, ErrProfileNotConfigured
			}
			identity := name
			if name != "local-text" {
				identity += "-managed"
			}
			return serviceFor(map[string]ProfileConfig{name: profileFor(identity)}), nil
		}}
	written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDF()))
	require.NoError(t, err)
	node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "indexed.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
	require.NoError(t, err)
	process := func(service *Service, profile string) {
		selector := Selector{Profile: profile, NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
	}
	empty, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.Equal(t, "local-text (separate; adds missing content)", empty.VectorEffect)
	process(service, "bbb-incompatible")
	rebuild, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.Contains(t, rebuild.VectorEffect, "Adds separate index")
	setup.Selected = "local-text"
	continued, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.Equal(t, "local-text (separate; adds missing content)", continued.VectorEffect)
	setup.Selected = ""
	process(service, "archive")
	plan, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.Equal(t, "archive", plan.Profile, "skip an unindexed recipe")
	require.Equal(t, "Keep existing index; processes 2 documents before setup returns; embeds only new content", plan.VectorEffect)
	setup.Service, err = setup.Candidate("local", "archive")
	require.NoError(t, err)
	setup.Selected = "archive"
	beforeBackfill, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.Equal(t, "archive", beforeBackfill.Profile)
	setup.Service = service
	process(service, "aaa-unused")
	rerun, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.Equal(t, "archive", rerun.Profile, "keep the approved recipe when an earlier name gains an index")
	setup.Service, setup.Selected = service, "local-text"
	fallback, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	require.Equal(t, "aaa-unused", fallback.Profile, "a saved fallback never outranks an indexed configured recipe")
	require.Equal(t, "Keep existing index; replaces local-text for new imports; processes 2 documents before setup returns; embeds only new content", fallback.VectorEffect)
}

func TestLocalTextServerPlanCountsRebuildDocuments(t *testing.T) {
	t.Parallel()
	fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDF()))
	require.NoError(t, err)
	version, err := fixture.catalog.ContentVersionByID(t.Context(), fixture.versionID)
	require.NoError(t, err)
	original, err := fixture.catalog.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	_, _, err = fixture.catalog.ReplaceContent(t.Context(), original.ID, original.Revision, written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
	require.NoError(t, err)
	_, err = fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "another.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
	require.NoError(t, err)
	pending, err := setup.pendingTargets(t.Context(), "", 1000, false)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	for _, item := range pending {
		require.NoError(t, setup.process(t.Context(), item))
	}
	pending, err = setup.pendingTargets(t.Context(), "", 1000, false)
	require.NoError(t, err)
	require.Empty(t, pending)
	source := setup.Service.profiles["pdf"]
	setup.CandidateTarget = func(_ LocalTextTarget, name string) (*Service, []LocalTextRetained, error) {
		portable := source.portable
		portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
		portable.Embeddings[0].AuthorizationFingerprint = workerHash("candidate-auth")
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: source.provider, EmbeddingProviders: source.embedders, Tokenizers: source.tokenizers}}})
		return service, []LocalTextRetained{{Binding: "chunk", Reason: "some content stays"}}, err
	}
	plan, err := setup.PlanTarget(t.Context(), LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "synthetic-model", EmbeddingDimensions: 2})
	require.NoError(t, err)
	require.Equal(t, []string{"pdf: some content stays"}, plan.Retained)
	require.Contains(t, plan.VectorEffect, "rebuild pdf (2 documents) before setup finishes")
}

type localTextGrantGate struct {
	*workerTestGate

	err error
}

func (gate *localTextGrantGate) MutateContext(context.Context, func() error) error { return gate.err }

func newLocalTextMoveSetup(t *testing.T, source *Service, saved *string) *LocalTextSetup {
	t.Helper()
	current := source.profiles["pdf"]
	portable := current.portable
	portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
	portable.Embeddings[0].AuthorizationFingerprint = workerHash("moved-text-transport")
	return &LocalTextSetup{Service: source, Selected: "pdf", Candidate: func(string, string) (*Service, error) {
		service, err := NewService(t.Context(), ServiceConfig{Catalog: source.catalog, Blobs: source.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"pdf": {Profile: portable, RenditionProvider: current.provider, EmbeddingProviders: current.embedders, Tokenizers: current.tokenizers}}})
		if err == nil {
			t.Cleanup(service.Stop)
		}
		return service, err
	}, Startup: func(context.Context, bool, string) error { return nil }, Save: func(name, _ string) error { *saved = name; return nil }}
}

func newLocalTextBackfillFixture(tb testing.TB, renderer document.RenditionProvider, providers ...document.EmbeddingProvider) (publicationFixture, *LocalTextSetup) {
	tb.Helper()
	fixture := newPublicationFixture(tb)
	embedder := document.EmbeddingProvider(localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(tb)})
	if len(providers) != 0 {
		embedder = providers[0]
	}
	portable := localTextTestProfile(tb, renderer, embedder)
	portable.Embeddings = portable.Embeddings[:1]
	portable.Rendition.DiscloseFilename = true
	service, err := NewService(tb.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: tb.TempDir(),
		Profiles: map[string]ProfileConfig{"pdf": {Profile: portable, RenditionProvider: renderer,
			EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": embedder},
			Tokenizers:         map[string]document.Tokenizer{"chunk": embeddingIntegrationTokenizer{}},
		}}})
	require.NoError(tb, err)
	tb.Cleanup(service.Stop)
	require.NoError(tb, service.grantProfileConsent(tb.Context(), service.profiles["pdf"], nil))
	return fixture, &LocalTextSetup{Service: service, Selected: "pdf"}
}

func TestLocalTextBackfillAfterConsentRenewal(t *testing.T) {
	t.Parallel()
	for fail, name := range map[bool]string{false: "helper starts", true: "helper fails to start"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
				if !fail {
					setup.Service.profiles[config.LocalTextProfile] = setup.Service.profiles["pdf"]
					setup.Selected = config.LocalTextProfile
					version, err := fixture.catalog.ContentVersionByID(t.Context(), fixture.versionID)
					require.NoError(t, err)
					_, _, err = fixture.catalog.Trash(t.Context(), version.NodeID, store.UnconditionalRev)
					require.NoError(t, err)
				}
				_, err := setup.Service.RevokeConsent(t.Context())
				require.NoError(t, err)
				var startups atomic.Int64
				setup.Startup = func(context.Context, bool, string) error {
					if startups.Add(1) <= 2 && fail {
						return errors.New("helper needs replacement")
					}
					return nil
				}
				active, err := setup.InitializeInherited(t.Context(), true)
				require.NoError(t, err)
				require.False(t, active)
				require.Zero(t, startups.Load())
				setup.Service.SetBuilding(true)
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- setup.Backfill(ctx, nil) }()
				defer func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) }()
				synctest.Wait()
				require.Zero(t, startups.Load())
				require.True(t, setup.Service.Building())
				require.NoError(t, setup.Service.grantProfileConsent(t.Context(), setup.Service.profiles[setup.Selected], nil))
				for range 20 {
					synctest.Wait()
					if startups.Load() > 0 && (fail || !setup.Service.Building()) {
						break
					}
					time.Sleep(time.Second)
				}
				require.Equal(t, int64(1), startups.Load())
				if fail {
					pending, err := setup.Pending(t.Context())
					require.NoError(t, err)
					require.True(t, pending, "no document may be processed without the helper")
					for attempt := int64(1); attempt <= 2; attempt++ {
						time.Sleep(time.Minute - time.Second)
						synctest.Wait()
						require.Equal(t, attempt, startups.Load())
						time.Sleep(time.Second)
						synctest.Wait()
						require.Equal(t, attempt+1, startups.Load())
					}
					require.Nil(t, setup.skippedStartup)
				} else {
					require.False(t, setup.Service.Building())
				}
			})
		})
	}
}

func TestLocalTextIdleStopsCatalogScansAndWakesOnWrite(t *testing.T) {
	t.Parallel()
	fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	ctx := t.Context()
	supervisor := jobs.New(ctx, slog.New(slog.DiscardHandler))
	defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(ctx))) }()
	require.NoError(t, supervisor.StartWorker("local-text", func(ctx context.Context) error {
		return setup.Backfill(ctx, nil)
	}))
	require.NoError(t, supervisor.Settle(ctx))
	// An idle listing needs mu. Settle can finish with it held only if the
	// unchanged lane remains settled when the supervisor wakes it.
	setup.mu.Lock()
	settleCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := supervisor.Settle(settleCtx)
	cancel()
	setup.mu.Unlock()
	require.NoError(t, err, "an idle lane must stop listing the unchanged catalog")

	written, err := fixture.blobs.WriteDetailedContext(ctx, bytes.NewReader(mediatest.PDF()))
	require.NoError(t, err)
	node, err := fixture.catalog.CreateFile(ctx, fixture.catalog.RootID(), "new.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
	require.NoError(t, err)
	require.NoError(t, supervisor.Settle(ctx))
	profile := setup.Service.profiles[setup.Selected]
	embeddings, err := fixture.catalog.EmbeddingJobsForVersionProfile(ctx, node.CurrentVersionID, profile.record.Fingerprint)
	require.NoError(t, err)
	require.Len(t, embeddings, 1)
	require.Equal(t, "completed", embeddings[0].State)
}

func TestLocalTextSkipsIneligibleSweepAndPrunesAbsentInputs(t *testing.T) {
	t.Parallel()
	const (
		pageSize  = 16
		batchSize = 10
		extra     = 24
	)
	fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	setup.pageSize = pageSize
	version, err := fixture.catalog.ContentVersionByID(t.Context(), fixture.versionID)
	require.NoError(t, err)
	for i := range extra {
		_, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), fmt.Sprintf("ineligible-%04d.pdf", i), version.BlobHash, version.Size, "application/pdf")
		require.NoError(t, err)
	}
	count, after := 0, ""
	for {
		targets, err := setup.targets(t.Context(), after, batchSize)
		require.NoError(t, err)
		if len(targets) == 0 {
			break
		}
		for _, target := range targets {
			require.NoError(t, setup.process(t.Context(), target))
		}
		count += len(targets)
		after = targets[len(targets)-1].ContentVersionID
		if len(targets) < batchSize {
			targets, err := setup.targets(t.Context(), after, batchSize)
			require.NoError(t, err)
			require.Empty(t, targets, "the last examined cursor stays at the end of the sweep")
			break
		}
	}
	require.Equal(t, extra+1, count)
	targets, err := setup.targets(t.Context(), "", batchSize)
	require.NoError(t, err)
	require.Empty(t, targets, "a fully ineligible sweep lets the lane idle")
	node, err := fixture.catalog.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	trashed, _, err := fixture.catalog.Trash(t.Context(), node.ID, node.Revision)
	require.NoError(t, err)
	targets, err = setup.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.Empty(t, targets)
	_, _, err = fixture.catalog.Restore(t.Context(), node.ID, trashed.Revision)
	require.NoError(t, err)
	targets, err = setup.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.Equal(t, []store.DocumentSummary{{NodeID: node.ID, ContentVersionID: version.ID, Name: node.Name}}, targets)
}

func TestLocalTextInspectionErrorsRemainRetryable(t *testing.T) {
	t.Parallel()
	fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	targets, err := setup.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	version, err := fixture.catalog.ContentVersionByID(t.Context(), fixture.versionID)
	require.NoError(t, err)
	require.NoError(t, fixture.blobs.Remove(version.BlobHash))
	require.Error(t, setup.process(t.Context(), targets[0]))
	retry, err := setup.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.Equal(t, targets, retry)
}

type localTextEmbeddingProvider struct {
	descriptor document.EmbeddingDescriptor
	embed      func(context.Context) error
	values     []float32
}

func (p localTextEmbeddingProvider) Descriptor() document.EmbeddingDescriptor { return p.descriptor }
func (p localTextEmbeddingProvider) Embed(ctx context.Context, inputs []document.EmbeddingInput, _ document.EmbeddingAuthorization) (document.EmbeddingResult, error) {
	if p.embed != nil {
		if err := p.embed(ctx); err != nil {
			return document.EmbeddingResult{}, err
		}
	}
	values := p.values
	if values == nil {
		values = []float32{1, 0}
	}
	result := document.EmbeddingResult{}
	for _, input := range inputs {
		result.Vectors = append(result.Vectors, document.EmbeddingVector{Key: input.Key, Values: values})
	}
	return result, nil
}

func TestLocalTextBackfillRecoversBesidePermanentFailure(t *testing.T) {
	t.Parallel()
	// The backfill's retry delays run on the bubble's clock.
	synctest.Test(t, func(t *testing.T) {
		var ready atomic.Bool
		var calls, clock atomic.Int64
		provider := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error {
			calls.Add(1)
			if !ready.Load() {
				return errors.New("synthetic server unavailable")
			}
			return nil
		}}
		fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t), provider)
		source := setup.Service.profiles["pdf"]
		descriptor := embeddingWorkerDescriptor(t)
		descriptor.ModelRevision = "malformed-sibling"
		descriptor, err := document.NewEmbeddingDescriptor(descriptor)
		require.NoError(t, err)
		binding := source.portable.Embeddings[0]
		binding.Name, binding.Descriptor.Fingerprint = "bad", descriptor.Fingerprint
		portable := source.portable
		portable.Embeddings = append(slices.Clone(portable.Embeddings), binding)
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
			Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"pdf": {
				Profile: portable, RenditionProvider: source.provider,
				EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": provider, "bad": &localTextEmbeddingProvider{descriptor: descriptor, values: []float32{1}}},
				Tokenizers:         map[string]document.Tokenizer{"chunk": source.tokenizers["chunk"], "bad": source.tokenizers["chunk"]},
			}}})
		require.NoError(t, err)
		t.Cleanup(service.Stop)
		setup.Service = service
		require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles["pdf"], nil))
		setup.Service.clock = func() time.Time {
			if calls.Load() == 0 {
				return time.Now().UTC()
			}
			return time.Now().UTC().Add(time.Duration(clock.Add(1)) * 10 * time.Second)
		}
		written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDF()))
		require.NoError(t, err)
		node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "outage.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- setup.Backfill(ctx, nil) }()
		defer func() {
			cancel()
			if done != nil {
				require.ErrorIs(t, <-done, context.Canceled)
			}
		}()
		profile := setup.Service.profiles["pdf"]
		// Provider retries back off on the bubble's clock, so advance it until
		// the job settles.
		settledJob := func(done func(store.EmbeddingJobStatus) bool) store.EmbeddingJobStatus {
			t.Helper()
			for range 600 {
				synctest.Wait()
				jobs, err := fixture.catalog.EmbeddingJobsForVersionProfile(ctx, node.CurrentVersionID, profile.record.Fingerprint)
				require.NoError(t, err)
				require.Len(t, jobs, len(profile.portable.Embeddings))
				for _, job := range jobs {
					if job.BindingID == "chunk" && done(job) {
						return job
					}
				}
				time.Sleep(time.Second)
			}
			require.FailNow(t, "embedding job never settled")
			return store.EmbeddingJobStatus{}
		}
		job := settledJob(func(job store.EmbeddingJobStatus) bool {
			return job.State == "retry_wait" && job.FailureCode == store.EmbeddingFailureProviderUnavailable && job.ClaimCount >= store.EmbeddingJobMaxClaims
		})
		require.Equal(t, store.EmbeddingFailureProviderUnavailable, job.FailureCode)
		before := calls.Load()
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, before, calls.Load(), "backfill must not reopen an exhausted retry")
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		done = nil
		ready.Store(true)
		_, rebuildErr := setup.rebuildTarget(t.Context(), setup.Service, "pdf")
		require.ErrorContains(t, rebuildErr, "invalid_response")
		require.Greater(t, calls.Load(), before, "an explicit move retries immediately")
	})
}

func TestLocalTextHoldsActivityUntilPublication(t *testing.T) {
	t.Parallel()
	for _, missing := range []bool{false, true} {
		name := "published"
		if missing {
			name = "missing_payload"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The backfill's idle delays run on the bubble's clock.
			synctest.Test(t, func(t *testing.T) {
				fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
				initial, err := setup.targets(t.Context(), "", 50)
				require.NoError(t, err)
				for _, item := range initial {
					require.NoError(t, setup.process(t.Context(), item))
				}
				written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDF()))
				require.NoError(t, err)
				node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "pending-index.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
				require.NoError(t, err)
				require.NoError(t, setup.process(t.Context(), store.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name}))
				space := setup.Service.profiles[setup.Selected].vectorSpaces["chunk"]
				if missing {
					source, err := fixture.catalog.CaptureVectorIndexSource(t.Context(), space)
					require.NoError(t, err)
					require.Len(t, source.Members, 1)
					require.NoError(t, fixture.blobs.Remove(source.Members[0].PayloadBlobHash))
					_, err = fixture.catalog.ReadVectorIndexVectorSet(t.Context(), fixture.blobs, source.Members[0])
					require.ErrorIs(t, err, store.ErrVectorSetUnavailable)
				}
				var active atomic.Int64
				setup.ActivityBegin = func() { active.Add(1) }
				setup.ActivityEnd = func() { active.Add(-1) }
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- setup.Backfill(ctx, nil) }()
				defer func() { cancel(); require.ErrorIs(t, <-done, ctx.Err()) }()
				synctest.Wait()
				require.Equal(t, int64(1), active.Load(), "completed embeddings still need a published vector generation")
				indexer, err := NewIndexWorker(IndexWorkerConfig{Catalog: fixture.catalog, ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
					return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
				}, Mutate: func(_ context.Context, fn func() error) error { return fn() }, Owner: "local-text-publication-test", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Second})
				require.NoError(t, err)
				if missing {
					indexed := make(chan error, 1)
					go func() { indexed <- indexer.Run(ctx) }()
					defer func() { cancel(); require.ErrorIs(t, <-indexed, ctx.Err()) }()
				} else {
					generation, err := indexer.Rebuild(ctx, space)
					require.NoError(t, err)
					require.Positive(t, generation.RowCount)
				}
				// The backfill re-lists after its idle delay and releases the hold.
				for i := 0; i < 60 && active.Load() != 0; i++ {
					time.Sleep(time.Second)
					synctest.Wait()
				}
				require.Zero(t, active.Load())
				pending, err := setup.Pending(ctx)
				require.NoError(t, err)
				require.False(t, pending, "external re-embedding does not count as active publication")
				if missing {
					_, err = fixture.catalog.ActiveVectorIndexGeneration(ctx, space)
					require.ErrorIs(t, err, store.ErrNotFound)
				}
			})
		})
	}
}

func localTextOff(t *testing.T, fixture publicationFixture, setup *LocalTextSetup) *LocalTextSetup {
	t.Helper()
	profile := setup.Service.profiles[setup.Selected]
	return &LocalTextSetup{Selected: setup.Selected, Service: mustService(t, ServiceConfig{
		MeaningOff: true, Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
		Profiles: map[string]ProfileConfig{setup.Selected: {Profile: profile.portable, RenditionProvider: profile.provider,
			EmbeddingProviders: profile.embedders, Tokenizers: profile.tokenizers}},
	})}
}

func TestLocalTextOffSkipsConvertedTargets(t *testing.T) {
	t.Parallel()
	fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	off := localTextOff(t, fixture, setup)
	node := storeFile(t, fixture.catalog, fixture.blobs, "converted.pdf", mediatest.PDF(), "application/pdf")
	item := store.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name}
	targets, err := off.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.Contains(t, targets, item)
	require.NoError(t, off.process(t.Context(), item))
	targets, err = off.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.NotContains(t, targets, item)
}

func TestLocalTextPurgeSuppressionControlsTargets(t *testing.T) {
	t.Parallel()
	fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDF()))
	require.NoError(t, err)
	node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "purged.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
	require.NoError(t, err)
	item := store.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name}
	require.NoError(t, setup.process(t.Context(), item))
	profile := setup.Service.profiles[setup.Selected]
	jobs, err := fixture.catalog.EmbeddingJobsForVersionProfile(t.Context(), node.CurrentVersionID, profile.record.Fingerprint)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "completed", jobs[0].State)
	_, err = fixture.catalog.PurgeDerivatives(t.Context(), store.PurgeRequest{ContentVersionIDs: []string{node.CurrentVersionID}})
	require.NoError(t, err)
	targets, err := setup.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.NotContains(t, targets, item)
	off := localTextOff(t, fixture, setup)
	targets, err = off.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.NotContains(t, targets, item)
	binding := profile.portable.Embeddings[0]
	require.NoError(t, fixture.catalog.AuthorizeEmbeddingRebuild(t.Context(), store.EmbeddingRebuildAuthorization{
		Key: store.EmbeddingHeadKey{ContentVersionID: node.CurrentVersionID, BindingID: binding.Name, InputKind: binding.InputKind}, ProcessingProfileFingerprint: profile.record.Fingerprint, SetID: workerHash("authorized-local-text-replacement"), AuthorizedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00")}))
	targets, err = setup.targets(t.Context(), "", 50)
	require.NoError(t, err)
	require.Contains(t, targets, item)
}

func TestLocalTextPermanentFailureLeavesSweep(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"invalid_response", "rendition_failed", "stale_authority", "tokenizer_limit"} {
		t.Run(failure, func(t *testing.T) {
			renderer := newWorkerProvider(t)
			data, name, mime := mediatest.PDF(), "failed.pdf", "application/pdf"
			if failure == "rendition_failed" {
				renderer.renderErr = workerProviderError(t, document.RenditionErrorUnsupportedInput)
			}
			var calls int
			provider := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), values: []float32{1}, embed: func(context.Context) error { calls++; return nil }}
			fixture, setup := newLocalTextBackfillFixture(t, renderer, provider)
			if failure == "tokenizer_limit" {
				plain, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 16 << 20})
				require.NoError(t, err)
				cfg, err := config.Default().WithLocalText("")
				require.NoError(t, err)
				resolved, err := cfg.ProcessingProfile(config.LocalTextProfile)
				require.NoError(t, err)
				portable := resolved.Document
				portable.Embeddings = setup.Service.profiles[setup.Selected].portable.Embeddings
				portable.Embeddings[0].MaxInputBytes = 16 << 20
				service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"text": {Profile: portable, RenditionProvider: plain, EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)}}, Tokenizers: map[string]document.Tokenizer{"chunk": embeddingIntegrationTokenizer{}}}}})
				require.NoError(t, err)
				defer service.Stop()
				setup = &LocalTextSetup{Service: service, Selected: "text"}
				require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles["text"], nil))

				data, name, mime = []byte(strings.Repeat("word ", 250_001)), "large.txt", "text/plain"
			}
			initial, err := setup.targets(t.Context(), "", 50)
			require.NoError(t, err)
			for _, item := range initial {
				require.NoError(t, setup.process(t.Context(), item))
			}
			written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
			require.NoError(t, err)
			node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), name, written.Hash, written.Size, mime, processingBlobPhysical(t, written))
			require.NoError(t, err)
			item := store.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: name}
			if failure == "stale_authority" {
				profile := setup.Service.profiles[setup.Selected]
				version, err := fixture.catalog.ContentVersionByID(t.Context(), node.CurrentVersionID)
				require.NoError(t, err)
				_, err = setup.Service.runRendition(t.Context(), node, version, setup.Selected, profile, setup.Service.principal, setup.Service.scope, nil, nil, processingRunOptions{})
				require.NoError(t, err)
				binding := profile.portable.Embeddings[0]
				generation, err := setup.Service.chunkEmbeddingGeneration(t.Context(), version, profile, binding)
				require.NoError(t, err)
				job, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), store.EmbeddingJobRequest{ContentVersionID: version.ID, Profile: profile.record, BindingID: binding.Name, VectorSpaceID: profile.vectorSpaces[binding.Name], Descriptor: provider.Descriptor(), InputGeneration: generation,
					Authorization: store.ProviderOperationAuthorizationRequest{Principal: setup.Service.principal, Scope: setup.Service.scope, ProfileFingerprint: profile.record.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"}}})
				require.NoError(t, err)
				at := time.Now().UTC()
				claim, work, found, err := fixture.catalog.ClaimEmbeddingWork(t.Context(), job.ID, "stale-test", at, time.Minute, []string{provider.Descriptor().Fingerprint})
				require.NoError(t, err)
				require.True(t, found)
				require.NoError(t, fixture.catalog.FailEmbeddingWork(t.Context(), claim, work, store.EmbeddingFailureStaleAuthority, store.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
			}
			var logs bytes.Buffer
			setup.logger = slog.New(slog.NewTextHandler(&logs, nil))
			require.NoError(t, setup.process(t.Context(), item))
			logged := logs.String()
			require.Contains(t, logged, failure)
			targets, err := setup.targets(t.Context(), "", 50)
			require.NoError(t, err)
			require.Empty(t, targets)
			targets, err = setup.targets(t.Context(), "", 50)
			require.NoError(t, err)
			require.Empty(t, targets)
			require.Equal(t, logged, logs.String())
			if failure != "tokenizer_limit" {
				require.Equal(t, 1, renderer.calls)
			}
			if failure == "invalid_response" {
				require.Equal(t, 1, calls)
			}
			replacement, err := fixture.blobs.WriteDetailedContext(t.Context(), strings.NewReader("short replacement"))
			require.NoError(t, err)
			changed, _, err := fixture.catalog.ReplaceContent(t.Context(), node.ID, node.Revision, replacement.Hash, replacement.Size, mime, processingBlobPhysical(t, replacement))
			require.NoError(t, err)
			targets, err = setup.targets(t.Context(), "", 50)
			require.NoError(t, err)
			require.Equal(t, []store.DocumentSummary{{NodeID: changed.ID, ContentVersionID: changed.CurrentVersionID, Name: name}}, targets)
		})
	}
}

func BenchmarkLocalTextIdleSweep(b *testing.B) {
	fixture, setup := newLocalTextBackfillFixture(b, newWorkerProvider(b), localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(b)})
	version, err := fixture.catalog.ContentVersionByID(b.Context(), fixture.versionID)
	require.NoError(b, err)
	written, err := fixture.blobs.WriteDetailedContext(b.Context(), bytes.NewReader(mediatest.PDF()))
	require.NoError(b, err)
	setup.skips = map[localTextSkipKey]*localTextSkip{{version.ID, "source.pdf"}: {seen: true}}
	for i := range 19999 {
		name := fmt.Sprintf("input-%05d.pdf", i)
		if i < 18999 {
			node, err := fixture.catalog.CreateFile(b.Context(), fixture.catalog.RootID(), name, version.BlobHash, version.Size, "application/pdf")
			require.NoError(b, err)
			setup.skips[localTextSkipKey{node.CurrentVersionID, name}] = &localTextSkip{seen: true}
			continue
		}
		node, err := fixture.catalog.CreateFile(b.Context(), fixture.catalog.RootID(), name, written.Hash, written.Size, "application/pdf", processingBlobPhysical(b, written))
		require.NoError(b, err)
		selector := Selector{Profile: setup.Selected, NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
		plan, err := setup.Service.Plan(b.Context(), selector)
		require.NoError(b, err)
		job, err := setup.Service.Start(b.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint,
			runOptions: processingRunOptions{deferIndex: true}})
		require.NoError(b, err)
		require.Len(b, job.EmbeddingJobIDs, 1)
		status, err := fixture.catalog.EmbeddingJobByID(b.Context(), job.EmbeddingJobIDs[0])
		require.NoError(b, err)
		require.Equal(b, "completed", status.State)
	}
	b.ResetTimer()
	for b.Loop() {
		targets, err := setup.targets(b.Context(), "", 50)
		require.NoError(b, err)
		require.Empty(b, targets)
	}
}

func TestLocalTextInheritedConsent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		revoke    bool
		partial   bool
		active    bool
		unmanaged bool
		previous  bool
	}{
		{name: "undecided", active: true},
		{name: "shared server", active: true, unmanaged: true},
		{name: "revoked before grant", revoke: true},
		{name: "revoked after grant", revoke: true},
		{name: "reapproved after revocation", revoke: true, active: true},
		{name: "failure"},
		{name: "revocation"},
		{name: "partial grant", partial: true},
		{name: "expired"},
		{name: "active", active: true},
		{name: "previous renewed", previous: true, revoke: true, active: true},
		{name: "previous expired", previous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
			original := setup.Service.profiles["pdf"]
			portable := original.portable
			portable.Rendition = new(*portable.Rendition)
			portable.Rendition.AuthorizationFingerprint = workerHash(tc.name)
			makeService := func() *Service {
				service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"inherited": {Profile: portable, RenditionProvider: original.provider, EmbeddingProviders: original.embedders, Tokenizers: original.tokenizers}}})
				require.NoError(t, err)
				t.Cleanup(service.Stop)
				return service
			}
			var err error
			service := makeService()
			var previous *Service
			if tc.previous {
				portable.Rendition = new(*portable.Rendition)
				portable.Rendition.AuthorizationFingerprint = workerHash("previous model")
				previous = makeService()
				var expiry *time.Time
				if tc.name == "previous expired" {
					expiry = new(time.Now().Add(-time.Hour))
				}
				require.NoError(t, previous.grantProfileConsent(t.Context(), previous.profiles["inherited"], expiry))
			}
			calls := 0
			setup = &LocalTextSetup{Service: service, Selected: "inherited", Startup: func(_ context.Context, managed bool, model string) error {
				require.Equal(t, !tc.unmanaged, managed)
				require.Equal(t, original.portable.Embeddings[0].Model, model)
				calls++
				if tc.name == "failure" {
					return errors.New("install failed")
				}
				if tc.name == "revocation" {
					_, err := service.RevokeConsent(t.Context())
					return err
				}
				return nil
			}}
			setup.Previous = previous
			if tc.name == "revoked after grant" {
				require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles["inherited"], nil))
			}
			if tc.revoke {
				_, err = service.RevokeConsent(t.Context())
				require.NoError(t, err)
			}
			if tc.name == "previous renewed" {
				require.NoError(t, previous.grantProfileConsent(t.Context(), previous.profiles["inherited"], nil))
			}
			if tc.name == "reapproved after revocation" {
				require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles["inherited"], nil))
			}
			if tc.partial {
				request := service.profileConsentRequests(service.profiles["inherited"])[0]
				_, err = fixture.catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint, DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses, RetainedArtifactClasses: request.RetainedArtifactClasses})
				require.NoError(t, err)
			}
			if tc.name == "expired" {
				expiry := time.Now().Add(-time.Hour)
				require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles["inherited"], &expiry))
			}
			if tc.name == "active" {
				require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles["inherited"], nil))
			}
			admitted, err := setup.InitializeInherited(t.Context(), !tc.unmanaged)
			if tc.name == "failure" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.active, admitted)
			expectedCalls := tc.active || tc.name == "failure" || tc.name == "revocation"
			require.Equal(t, expectedCalls, calls == 1)
			active, err := service.ProfileConsentActive(t.Context(), "inherited")
			require.NoError(t, err)
			require.Equal(t, tc.active, active)
		})
	}
}

func TestLocalTextStartsEachChunkModel(t *testing.T) {
	t.Parallel()
	var started []string
	setup := LocalTextSetup{Startup: func(_ context.Context, managed bool, model string) error {
		require.True(t, managed)
		started = append(started, model)
		return nil
	}}
	profile := configuredProfile{portable: document.ProcessingProfileV1{Embeddings: []document.EmbeddingBindingV1{
		{InputKind: document.EmbeddingInputImage, Model: "image"},
		{InputKind: document.EmbeddingInputRenditionChunk, Model: "nomic"},
		{InputKind: document.EmbeddingInputRenditionChunk, Model: "granite"},
		{InputKind: document.EmbeddingInputRenditionChunk, Model: "nomic"},
	}}}
	require.NoError(t, setup.startTextModels(t.Context(), true, profile))
	require.Equal(t, []string{"nomic", "granite"}, started)
}

func TestLocalTextInheritedStartupHoldsActivity(t *testing.T) {
	t.Parallel()
	_, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	var activity atomic.Int32
	setup.ActivityBegin = func() { activity.Add(1) }
	setup.ActivityEnd = func() { activity.Add(-1) }
	entered, release := make(chan struct{}), make(chan struct{})
	setup.Startup = func(ctx context.Context, _ bool, _ string) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := setup.InitializeInherited(t.Context(), true)
		done <- err
	}()
	<-entered
	held := activity.Load()
	close(release)
	require.NoError(t, <-done)
	require.EqualValues(t, 1, held, "startup must hold activity while installing")
	require.Zero(t, activity.Load(), "startup must release activity after installation")
}

func TestLocalTextInheritedGrantDoesNotUndoConcurrentRevocation(t *testing.T) {
	t.Parallel()
	fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	profile := original.Service.profiles["pdf"]
	portable := profile.portable
	portable.Rendition = new(*portable.Rendition)
	portable.Rendition.AuthorizationFingerprint = workerHash("inherited-revocation-race")
	service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"inherited": {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: profile.embedders, Tokenizers: profile.tokenizers}}})
	require.NoError(t, err)
	defer service.Stop()
	setup := &LocalTextSetup{Service: service, Selected: "inherited"}
	// InitializeInherited checks eligibility and grants in consecutive calls.
	// The daemon's shared mutation gate admits revocation between them.
	eligible, undecided, err := setup.inheritedConsent(t.Context())
	require.NoError(t, err)
	require.True(t, eligible)
	require.True(t, undecided)
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	granted, err := service.catalog.GrantConsentSetIfUndecided(t.Context(), service.profileConsentGrants(service.profiles["inherited"], nil))
	require.NoError(t, err)
	require.False(t, granted)
	active, err := service.ProfileConsentActive(t.Context(), "inherited")
	require.NoError(t, err)
	require.False(t, active, "a concurrent revocation must remain effective")
}

func TestLocalTextReportLanes(t *testing.T) {
	t.Parallel()
	newSetup := func(t *testing.T, provider document.EmbeddingProvider) (*LocalTextSetup, LocalTextTarget) {
		t.Helper()
		_, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t), provider)
		var saved string
		move := newLocalTextMoveSetup(t, setup.Service, &saved)
		setup.CandidateTarget = func(target LocalTextTarget, name string) (*Service, []LocalTextRetained, error) {
			service, err := move.Candidate(target.Server, name)
			return service, nil, err
		}
		return setup, LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
	}
	provider := func() document.EmbeddingProvider {
		return &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)}
	}
	t.Run("read-only report", func(t *testing.T) {
		var embeds atomic.Int32
		setup, target := newSetup(t, localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error { embeds.Add(1); return nil }})
		revision := setup.Service.catalog.WriteRevision()
		report, err := setup.ReportLanes(t.Context(), target)
		require.NoError(t, err)
		require.Equal(t, revision, setup.Service.catalog.WriteRevision())
		require.Zero(t, embeds.Load())
		require.Len(t, report.Lanes, 1)
		require.Equal(t, "pdf", report.Lanes[0].Profile)
		require.Equal(t, "chunk", report.Lanes[0].Binding)
		require.True(t, report.Lanes[0].Moves)
	})
	t.Run("candidate error propagation", func(t *testing.T) {
		setup, target := newSetup(t, provider())
		setup.CandidateTarget = func(LocalTextTarget, string) (*Service, []LocalTextRetained, error) {
			return nil, nil, errors.New("synthetic candidate failure")
		}
		_, err := setup.ReportLanes(t.Context(), target)
		require.EqualError(t, err, "synthetic candidate failure")
	})
	t.Run("incomplete target", func(t *testing.T) {
		setup, target := newSetup(t, provider())
		target.EmbeddingModel, target.EmbeddingDimensions = "", 0
		_, err := setup.PlanTarget(t.Context(), target)
		require.ErrorIs(t, err, ErrProfileNotConfigured)
		_, err = setup.ReportLanes(t.Context(), target)
		require.ErrorIs(t, err, ErrProfileNotConfigured)
	})
	t.Run("retained candidates", func(t *testing.T) {
		setup, target := newSetup(t, provider())
		setup.CandidateTarget = func(LocalTextTarget, string) (*Service, []LocalTextRetained, error) {
			return nil, []LocalTextRetained{{Binding: "chunk", Reason: "text stays with its provider"}}, ErrProfileNotConfigured
		}
		_, err := setup.PlanTarget(t.Context(), target)
		var retained *LocalTextRetainedError
		require.ErrorAs(t, err, &retained)
		require.Equal(t, []string{"pdf: text stays with its provider"}, retained.Reasons)
		report, err := setup.ReportLanes(t.Context(), target)
		require.NoError(t, err)
		require.Equal(t, "pdf: text stays with its provider", report.Reason)
		require.Len(t, report.Lanes, 1)
		require.False(t, report.Lanes[0].Moves)
		require.Equal(t, "text stays with its provider", report.Lanes[0].Reason)

		// With nothing to move and nothing to keep, name the first step.
		setup.CandidateTarget = func(LocalTextTarget, string) (*Service, []LocalTextRetained, error) {
			return nil, nil, ErrProfileNotConfigured
		}
		_, err = setup.PlanTarget(t.Context(), target)
		require.ErrorIs(t, err, ErrNothingToMove)
	})
	t.Run("new vault", func(t *testing.T) {
		// Every vault has the built-in face profile, so it must not hide the first step.
		profile, descriptor, err := config.LocalFaces()
		require.NoError(t, err)
		faces, err := document.NewLocalFaceProvider(descriptor, func(context.Context) (string, error) { return "", errors.New("not started") })
		require.NoError(t, err)
		fixture := newPublicationFixture(t)
		service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
			Profiles: map[string]ProfileConfig{config.LocalFacesProfile: {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{config.LocalFacesProfile: faces}}}})
		t.Cleanup(service.Stop)
		_, target := newSetup(t, provider())
		setup := &LocalTextSetup{Service: service, CandidateTarget: func(LocalTextTarget, string) (*Service, []LocalTextRetained, error) {
			return nil, nil, ErrProfileNotConfigured
		}}
		_, err = setup.PlanTarget(t.Context(), target)
		require.ErrorIs(t, err, ErrNothingToMove)
	})
	t.Run("new profile", func(t *testing.T) {
		_, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
		setup.Selected = ""
		source := setup.Service.profiles["pdf"]
		setup.Candidate = func(string, string) (*Service, error) {
			service, err := NewService(t.Context(), ServiceConfig{Catalog: setup.Service.catalog, Blobs: setup.Service.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{config.LocalTextProfile: {Profile: source.portable, RenditionProvider: source.provider, EmbeddingProviders: source.embedders, Tokenizers: source.tokenizers}}})
			if err == nil {
				t.Cleanup(service.Stop)
			}
			return service, err
		}
		report, err := setup.ReportLanes(t.Context(), LocalTextTarget{Server: "local"})
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(report.Lanes, func(row LocalTextLane) bool { return row.Profile == config.LocalTextProfile && row.Moves }))
	})
	t.Run("refusal reasons", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			target LocalTextTarget
			err    error
		}{
			{"restart pending", LocalTextTarget{Server: "auto", EmbeddingServer: "http://example.com/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}, ErrRestartPending},
			{"remote embedding selected", LocalTextTarget{Server: "auto"}, ErrRemoteEmbeddingSelected},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t), &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)})
				setup.RestartPending = func() bool { return errors.Is(tc.err, ErrRestartPending) }
				setup.CheckLocal = func() error { return tc.err }
				report, err := setup.ReportLanes(t.Context(), tc.target)
				require.NoError(t, err)
				require.Equal(t, tc.err.Error(), report.Reason)
				require.Len(t, report.Lanes, 1)
				require.False(t, report.Lanes[0].Moves)
				require.Equal(t, tc.err.Error(), report.Lanes[0].Reason)
			})
		}
	})
	t.Run("profile without candidate", func(t *testing.T) {
		_, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t), &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)})
		setup.Service.profiles["other"] = setup.Service.profiles["pdf"]
		inactive := setup.Service.profiles["pdf"]
		inactive.record.Fingerprint = workerHash("inactive-profile")
		setup.Service.profiles["inactive"] = inactive
		var saved string
		move := newLocalTextMoveSetup(t, setup.Service, &saved)
		setup.CandidateTarget = func(target LocalTextTarget, name string) (*Service, []LocalTextRetained, error) {
			if name == "other" {
				return nil, nil, ErrProfileNotConfigured
			}
			service, err := move.Candidate(target.Server, name)
			return service, nil, err
		}
		report, err := setup.ReportLanes(t.Context(), LocalTextTarget{Server: "auto", EmbeddingServer: "http://example.com/v1", EmbeddingModel: "model", EmbeddingDimensions: 2})
		require.NoError(t, err)
		require.Empty(t, report.Reason)
		require.Len(t, report.Lanes, 3)
		for _, lane := range report.Lanes {
			switch lane.Profile {
			case "other":
				require.False(t, lane.Moves)
				require.Equal(t, ErrProfileNotConfigured.Error(), lane.Reason)
			case "inactive":
				require.False(t, lane.Moves)
				require.Equal(t, "profile consent is not active", lane.Reason)
			case "pdf":
				require.True(t, lane.Moves)
			default:
				t.Fatalf("unexpected profile %q", lane.Profile)
			}
		}

		// A profile that makes embeddings exists, so a first setup is not the next step.
		delete(setup.Service.profiles, "other")
		delete(setup.Service.profiles, "pdf")
		_, err = setup.PlanTarget(t.Context(), LocalTextTarget{Server: "auto", EmbeddingServer: "http://example.com/v1", EmbeddingModel: "model", EmbeddingDimensions: 2})
		require.EqualError(t, err, "inactive: profile consent is not active")
	})
}

func TestLocalTextReportBindingMoves(t *testing.T) {
	t.Parallel()
	t.Run("changed", func(t *testing.T) {
		t.Parallel()
		fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t), &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)})
		source := original.Service.profiles["pdf"]
		portable := source.portable
		portable.Embeddings = append([]document.EmbeddingBindingV1(nil), portable.Embeddings...)
		second := portable.Embeddings[0]
		second.Name = "second"
		portable.Embeddings = append(portable.Embeddings, second)
		serviceFor := func(profile document.ProcessingProfileV1) *Service {
			service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"pdf": {Profile: profile, RenditionProvider: source.provider, EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": source.embedders["chunk"], "second": source.embedders["chunk"]}, Tokenizers: map[string]document.Tokenizer{"chunk": source.tokenizers["chunk"], "second": source.tokenizers["chunk"]}}}})
			require.NoError(t, err)
			t.Cleanup(service.Stop)
			return service
		}
		current := serviceFor(portable)
		require.NoError(t, current.grantProfileConsent(t.Context(), current.profiles["pdf"], nil))
		setup := &LocalTextSetup{Service: current}
		setup.CandidateTarget = func(LocalTextTarget, string) (*Service, []LocalTextRetained, error) {
			next := portable
			next.Embeddings = append([]document.EmbeddingBindingV1(nil), portable.Embeddings...)
			next.Embeddings[0].AuthorizationFingerprint = workerHash("changed-binding")
			return serviceFor(next), nil, nil
		}
		target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://example.com/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
		report, err := setup.ReportLanes(t.Context(), target)
		require.NoError(t, err)
		require.Len(t, report.Lanes, 2)
		for _, lane := range report.Lanes {
			if lane.Binding == "chunk" {
				require.True(t, lane.Moves)
			} else {
				require.False(t, lane.Moves)
				require.Equal(t, "This lane keeps its current provider binding.", lane.Reason)
			}
		}
	})
	t.Run("moving fallback note", func(t *testing.T) {
		for _, existingKit := range []bool{false, true} {
			t.Run(fmt.Sprintf("existing-kit=%t", existingKit), func(t *testing.T) {
				fixture, initial, original, _ := kitMediaFallbackFixture(t)
				source := initial.profiles["media"]
				portable := source.portable
				kit := portable.Embeddings[0]
				fallback := portable.Embeddings[1]
				kit.Name, kit.MediaFallbackBinding = "media-kit", "media"
				fallback.Name = "media"
				portable.Embeddings = []document.EmbeddingBindingV1{fallback}
				if existingKit {
					portable.Embeddings = append(portable.Embeddings, kit)
				}
				provider := source.embedders[original.BindingID]
				serviceFor := func(profile document.ProcessingProfileV1) *Service {
					service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"media": {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{"media": provider, "media-kit": provider}}}})
					require.NoError(t, err)
					t.Cleanup(service.Stop)
					return service
				}
				current := serviceFor(portable)
				require.NoError(t, current.grantProfileConsent(t.Context(), current.profiles["media"], nil))
				setup := &LocalTextSetup{Service: current}
				setup.CandidateTarget = func(_ LocalTextTarget, _ string) (*Service, []LocalTextRetained, error) {
					next := portable
					moved := kit
					moved.AuthorizationFingerprint = workerHash("moved-media")
					next.Embeddings = []document.EmbeddingBindingV1{fallback, moved}
					return serviceFor(next), []LocalTextRetained{{Binding: "media", Reason: "fallback coverage"}}, nil
				}
				target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://example.com/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
				report, err := setup.ReportLanes(t.Context(), target)
				require.NoError(t, err)
				kitIndex := slices.IndexFunc(report.Lanes, func(row LocalTextLane) bool { return row.Binding == "media-kit" })
				require.NotEqual(t, -1, kitIndex)
				require.True(t, report.Lanes[kitIndex].Moves)
				require.Equal(t, "fallback coverage", report.Lanes[kitIndex].Reason)
				if !existingKit {
					index := slices.IndexFunc(report.Lanes, func(row LocalTextLane) bool { return row.Binding == "media" })
					require.NotEqual(t, -1, index)
					require.True(t, report.Lanes[index].Moves)
					require.Equal(t, "fallback coverage", report.Lanes[index].Reason)
					require.True(t, report.Lanes[index].Existing)
					require.False(t, report.Lanes[kitIndex].Existing)
				}
			})
		}
	})
}

func TestLocalTextReportReleasesCandidateEndpoints(t *testing.T) {
	t.Parallel()
	fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t), &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)})
	source := setup.Service.profiles["pdf"]
	descriptor := embeddingWorkerDescriptor(t)
	descriptor.Fingerprint = ""
	descriptor.PolicyFingerprint = workerHash("candidate-policy")
	descriptor, err := document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	next := source.portable
	next.Embeddings = append([]document.EmbeddingBindingV1(nil), next.Embeddings...)
	next.Embeddings[0].Descriptor.Fingerprint = descriptor.Fingerprint
	setup.CandidateTarget = func(LocalTextTarget, string) (*Service, []LocalTextRetained, error) {
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), EmbeddingHoldsFrom: setup.Service, Profiles: map[string]ProfileConfig{"pdf": {Profile: next, RenditionProvider: source.provider, EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": &localTextEmbeddingProvider{descriptor: descriptor}}, Tokenizers: source.tokenizers}}})
		return service, nil, err
	}
	holds := setup.Service.embeddings.holds
	holds.mu.Lock()
	before := len(holds.endpoints)
	holds.mu.Unlock()
	for range 2 {
		report, err := setup.ReportLanes(t.Context(), LocalTextTarget{Server: "auto", EmbeddingServer: "http://example.com/v1", EmbeddingModel: "model", EmbeddingDimensions: 2})
		require.NoError(t, err)
		require.Len(t, report.Lanes, 1)
		require.True(t, report.Lanes[0].Moves)
	}
	holds.mu.Lock()
	after := len(holds.endpoints)
	holds.mu.Unlock()
	require.Equal(t, before, after)
}

type localTextReportedEndpoint struct {
	document.EmbeddingProvider

	endpoint string
}

func (provider localTextReportedEndpoint) EmbeddingEndpoint(context.Context) string {
	return provider.endpoint
}

func TestLocalTextReportManagedEndpoint(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"", "http://127.0.0.1:1234/v1"} {
		t.Run(fmt.Sprintf("running=%t", endpoint != ""), func(t *testing.T) {
			t.Parallel()
			_, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t), &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)})
			profile := setup.Service.profiles["pdf"]
			profile.embedders["chunk"] = localTextReportedEndpoint{EmbeddingProvider: profile.embedders["chunk"], endpoint: endpoint}
			profile.embedDisclosures["chunk"] = RuntimeDisclosure{Endpoint: "managed://kit-embed/local"}
			setup.CheckLocal = func() error { return ErrRemoteEmbeddingSelected }
			report, err := setup.ReportLanes(t.Context(), LocalTextTarget{Server: "local"})
			require.NoError(t, err)
			require.Len(t, report.Lanes, 1)
			want := endpoint
			if want == "" {
				want = "managed://kit-embed/local"
			}
			require.Equal(t, want, report.Lanes[0].Endpoint)
		})
	}
}

func TestCandidateEndpointRegistrationWaitsForActiveRun(t *testing.T) {
	t.Parallel()
	fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t), &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)})
	source := setup.Service.profiles["pdf"]
	candidate, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), EmbeddingHoldsFrom: setup.Service, Profiles: map[string]ProfileConfig{"pdf": {Profile: source.portable, RenditionProvider: source.provider, EmbeddingProviders: source.embedders, Tokenizers: source.tokenizers}}})
	require.NoError(t, err)
	_, finish, err := candidate.beginRun(t.Context())
	require.NoError(t, err)
	candidate.Stop()
	holds := setup.Service.embeddings.holds
	binding := source.portable.Embeddings[0]
	fingerprint := binding.Descriptor.Fingerprint
	key := holds.credentialForBinding(binding)
	holds.hold(key, time.Now().Add(time.Hour))
	holds.mu.Lock()
	before := holds.endpointRefs[fingerprint]
	holds.mu.Unlock()
	finish()
	holds.mu.Lock()
	after := holds.endpointRefs[fingerprint]
	_, present := holds.endpoints[fingerprint]
	holds.mu.Unlock()
	require.True(t, holds.held(holds.credentialForBinding(binding), time.Now()))
	setup.Service.Stop()
	holds.mu.Lock()
	_, remaining := holds.endpoints[fingerprint]
	holds.mu.Unlock()
	require.Equal(t, 2, before)
	require.Equal(t, 1, after)
	require.True(t, present)
	require.False(t, remaining)
}

func TestEmbeddingRetryEndpointFirstRegistrationWins(t *testing.T) {
	t.Parallel()
	holds := newEmbeddingAuthorizationHolds()
	binding := document.EmbeddingBindingV1{Descriptor: document.ProviderDescriptorV1{Fingerprint: "shared"}}
	holds.registerEndpoint("shared", "https://embed.example/v1")
	key := holds.credentialForBinding(binding)
	holds.hold(key, time.Now().Add(time.Hour))
	holds.registerEndpoint("shared", "https://embed.example:443/v1")
	require.True(t, holds.held(holds.credentialForBinding(binding), time.Now()))
}

func TestLocalTextBuildingGatesNamedSearch(t *testing.T) {
	t.Parallel()
	_, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	service := setup.Service
	service.profiles[config.LocalTextProfile] = service.profiles["pdf"]
	profile := service.profiles[config.LocalTextProfile]
	service.SetBuilding(true)
	for _, mode := range []string{"auto", "hybrid", "semantic"} {
		request := SearchRequest{Profile: config.LocalTextProfile, Query: "synthetic", Mode: mode, BindingID: "unknown", AllLive: &store.SearchOptions{}}
		require.ErrorIs(t, service.ValidateSearch(t.Context(), request), store.ErrNotFound, mode)
	}
	request := SearchRequest{Profile: config.LocalTextProfile, Query: "synthetic", Mode: "auto", AllLive: &store.SearchOptions{}}
	prepared, err := service.prepareSearch(request, profile)
	require.NoError(t, err)
	require.Equal(t, retrieval.ModeLexical, prepared.mode)
	require.False(t, prepared.hybridWhileBuilding)
	request.Mode = "semantic"
	err = service.ValidateSearch(t.Context(), request)
	require.ErrorIs(t, err, ErrSemanticNotReady)
	require.ErrorIs(t, err, ErrSemanticUnavailable)
	request.Mode = "hybrid"
	report, err := service.Search(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, retrieval.ModeLexical, report.ActualMode)
	require.Contains(t, report.Degradations, retrieval.Degradation("Search by meaning isn't ready. This search used keywords."))
	service.SetBuilding(false)
	prepared, err = service.prepareSearch(request, profile)
	require.NoError(t, err)
	require.Equal(t, retrieval.ModeHybrid, prepared.mode)
}

func TestLocalTextBuildingFinishes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), values: []float32{1}}
		fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t), provider)
		setup.Service.profiles[config.LocalTextProfile] = setup.Service.profiles["pdf"]
		setup.Selected = config.LocalTextProfile
		version, err := fixture.catalog.ContentVersionByID(t.Context(), fixture.versionID)
		require.NoError(t, err)
		_, _, err = fixture.catalog.Trash(t.Context(), version.NodeID, store.UnconditionalRev)
		require.NoError(t, err)
		written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDF()))
		require.NoError(t, err)
		node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "failed.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
		require.NoError(t, err)
		setup.Service.SetBuilding(true)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- setup.Backfill(ctx, nil) }()
		defer func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) }()
		for range 20 {
			synctest.Wait()
			if !setup.Service.building.Load() {
				break
			}
			time.Sleep(time.Second)
		}
		require.False(t, setup.Service.building.Load())
		jobs, err := fixture.catalog.EmbeddingJobsForVersionProfile(t.Context(), node.CurrentVersionID, setup.Service.profiles[setup.Selected].record.Fingerprint)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		require.Equal(t, "failed", jobs[0].State)
	})
}

func TestPhotoConsentAfterTextSearchReenabled(t *testing.T) {
	t.Parallel()
	fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	service := original.Service
	photo := service.profiles["pdf"]
	photo.record.Fingerprint = workerHash("photo-profile")
	service.profiles[config.LocalPhotosProfile] = photo
	for _, profile := range service.Profiles() {
		require.NotEqual(t, config.LocalPhotosProfile, profile.Name)
	}
	require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles[config.LocalPhotosProfile], nil))
	_, err := service.RevokeConsent(t.Context())
	require.NoError(t, err)
	textGrant := store.ProcessingConsentGrantRequest{Principal: service.principal, Scope: service.scope, ProfileFingerprint: workerHash("text-profile"), DisclosureFingerprint: workerHash("text-disclosure"), InputClasses: []string{"query_text"}}
	_, err = fixture.catalog.GrantConsent(t.Context(), textGrant)
	require.NoError(t, err)
	setup := &LocalTextSetup{Service: service, Selected: config.LocalPhotosProfile, Startup: func(context.Context, bool, string) error { return nil }, PhotoTextConsent: func(ctx context.Context) (bool, *time.Time, error) {
		authorization, err := fixture.catalog.AuthorizeProviderOperation(ctx, store.ProviderOperationAuthorizationRequest{Principal: textGrant.Principal, Scope: textGrant.Scope, ProfileFingerprint: textGrant.ProfileFingerprint, DisclosureFingerprint: textGrant.DisclosureFingerprint, InputClasses: textGrant.InputClasses})
		if errors.Is(err, store.ErrProcessingConsentRevoked) || errors.Is(err, store.ErrProcessingConsentRequired) {
			return false, nil, nil
		}
		return err == nil, authorization.ExpiresAt(), err
	}}
	eligible, err := setup.InheritedConsentEligible(t.Context())
	require.NoError(t, err)
	require.True(t, eligible)
	active, err := setup.InitializeInherited(t.Context(), true)
	require.NoError(t, err)
	require.True(t, active)
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	eligible, err = setup.InheritedConsentEligible(t.Context())
	require.NoError(t, err)
	require.False(t, eligible)
}

func TestPhotoConsentInheritsTextExpiryAndResumes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t))
		service := original.Service
		photo := service.profiles["pdf"]
		photo.record.Fingerprint = workerHash("photo-profile")
		service.profiles[config.LocalPhotosProfile] = photo
		expiry := time.Now().UTC().Add(time.Hour)
		textGrant := store.ProcessingConsentGrantRequest{Principal: service.principal, Scope: service.scope, ProfileFingerprint: workerHash("text-profile"), DisclosureFingerprint: workerHash("text-disclosure"), InputClasses: []string{"query_text"}, ExpiresAt: &expiry}
		_, err := fixture.catalog.GrantConsent(t.Context(), textGrant)
		require.NoError(t, err)
		setup := &LocalTextSetup{Service: service, Selected: config.LocalPhotosProfile, Startup: func(context.Context, bool, string) error { return nil }, PhotoTextConsent: func(ctx context.Context) (bool, *time.Time, error) {
			authorization, err := fixture.catalog.AuthorizeProviderOperation(ctx, store.ProviderOperationAuthorizationRequest{Principal: textGrant.Principal, Scope: textGrant.Scope, ProfileFingerprint: textGrant.ProfileFingerprint, DisclosureFingerprint: textGrant.DisclosureFingerprint, InputClasses: textGrant.InputClasses})
			if errors.Is(err, store.ErrProcessingConsentExpired) || errors.Is(err, store.ErrProcessingConsentRequired) {
				return false, nil, nil
			}
			return err == nil, authorization.ExpiresAt(), err
		}}
		active, err := setup.InitializeInherited(t.Context(), true)
		require.NoError(t, err)
		require.True(t, active)
		for _, request := range service.profileConsentRequests(photo) {
			authorization, err := fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
			require.NoError(t, err)
			require.NotNil(t, authorization.ExpiresAt())
			require.True(t, expiry.Equal(*authorization.ExpiresAt()))
		}
		time.Sleep(time.Hour)
		active, err = service.ProfileConsentActive(t.Context(), config.LocalPhotosProfile)
		require.NoError(t, err)
		require.False(t, active)
		eligible, err := setup.InheritedConsentEligible(t.Context())
		require.NoError(t, err)
		require.False(t, eligible)
		textGrant.ExpiresAt = nil
		_, err = fixture.catalog.GrantConsent(t.Context(), textGrant)
		require.NoError(t, err)
		active, err = setup.InitializeInherited(t.Context(), true)
		require.NoError(t, err)
		require.True(t, active)
	})
}

// RunNextRendition runs the next ready conversion, as the daemon's worker does.
func RunNextRendition(t *testing.T, setup *LocalTextSetup) {
	t.Helper()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{Catalog: setup.Service.catalog, Blobs: setup.Service.blobs,
		Runtime: setup.Service.renditions, Gate: newWorkerTestGate(), Owner: "daemon-rendition-worker",
		LeaseDuration: 5 * time.Minute, IdleDelay: time.Second})
	require.NoError(t, err)
	_, err = worker.RunOne(t.Context())
	require.NoError(t, err)
}

// TwoFileLocalText returns a consented indexer over two new PDFs rendered by
// provider. indexed counts the files it has queued for embedding, and
// transcribeLast processes, outside setup, the file setup reaches last. As in
// the daemon, setup's own services have only that profile; other gives the
// running service a second one, which transcribeLast then uses.
func TwoFileLocalText(t *testing.T, provider document.RenditionProvider, other ...document.RenditionProvider) (
	_ *LocalTextSetup, indexed func() int, transcribeLast func(context.Context) error,
) {
	t.Helper()
	fixture := newPublicationFixture(t)
	embedder := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t)}
	var portable, embeddings document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(workerProcessingProfile(t, provider.Descriptor()).CanonicalProfile, &portable))
	require.NoError(t, json.Unmarshal(embeddingWorkerProfile(t, embedder.Descriptor()).CanonicalProfile, &embeddings))
	portable.Embeddings = embeddings.Embeddings[:1]
	portable.Rendition.TrustBoundary = string(provider.Descriptor().TrustBoundary)
	portable.Rendition.RequestedArtifacts = provider.Descriptor().ArtifactRoles
	profileConfig := func(portable document.ProcessingProfileV1) map[string]ProfileConfig {
		return map[string]ProfileConfig{"pdf": {Profile: portable, RenditionProvider: provider,
			RenditionDisclosure: RuntimeDisclosure{Endpoint: "http://127.0.0.1:5001"},
			EmbeddingProviders:  map[string]document.EmbeddingProvider{"chunk": embedder},
			Tokenizers:          map[string]document.Tokenizer{"chunk": embeddingIntegrationTokenizer{}},
		}}
	}
	running := profileConfig(portable)
	transcribing := "pdf"
	if len(other) != 0 {
		transcribing = "second"
		running[transcribing] = twoProfiles(t, [2]document.RenditionProvider{other[0], other[0]})[transcribing]
	}
	newService := func(profiles map[string]ProfileConfig, live *Service) (*Service, error) {
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
			Profiles: profiles, EmbeddingHoldsFrom: live})
		if err == nil {
			t.Cleanup(service.Stop)
		}
		return service, err
	}
	service, err := newService(running, nil)
	require.NoError(t, err)
	// Setup saves its own embedding settings, so its profile differs.
	moved := portable
	moved.Embeddings = append(moved.Embeddings[:0:0], moved.Embeddings...)
	moved.Embeddings[0].AuthorizationFingerprint = workerHash("moved-text-transport")
	candidateProfiles := profileConfig(moved)
	candidate, err := newService(candidateProfiles, service)
	require.NoError(t, err)
	for name := range running {
		require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles[name], nil))
	}
	extension, mediaType := ".pdf", "application/pdf"
	first, second := mediatest.PDF(), append(mediatest.PDF(), "\n%second file\n"...)
	if provider.Descriptor().SupportedFormats[0].MediaFamily == "audio" {
		extension, mediaType = ".wav", "audio/wav"
		first, second = mediatest.WAV(), mediatest.WAV()
		second[len(second)-1] ^= 1
	}
	nodes := []store.Node{
		importWatched(t, fixture, "inbox", "/", "first"+extension, first, mediaType),
		importWatched(t, fixture, "inbox", "/", "second"+extension, second, mediaType),
	}
	setup := &LocalTextSetup{Service: service, Selected: "pdf",
		Candidate: func(string, string) (*Service, error) { return newService(candidateProfiles, service) },
		Startup:   func(context.Context, bool, string) error { return nil },
		Save:      func(string, string) error { return nil },
	}
	indexed = func() (count int) {
		for _, node := range nodes {
			for _, profile := range []configuredProfile{service.profiles["pdf"], candidate.profiles["pdf"]} {
				queued, err := fixture.catalog.EmbeddingJobsForVersionProfile(t.Context(), node.CurrentVersionID,
					profile.record.Fingerprint)
				if errors.Is(err, store.ErrNotFound) {
					continue // no work stored under this profile yet
				}
				require.NoError(t, err)
				count += len(queued)
			}
		}
		return count
	}
	last := slices.MaxFunc(nodes, func(a, b store.Node) int { return strings.Compare(a.CurrentVersionID, b.CurrentVersionID) })
	transcribeLast = func(ctx context.Context) error {
		selector := Selector{Profile: transcribing, NodeID: last.ID, ContentVersionID: last.CurrentVersionID}
		plan, err := service.Plan(ctx, selector)
		if err != nil {
			return err
		}
		_, err = service.Start(ctx, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
		return err
	}
	return setup, indexed, transcribeLast
}

// TwoProfileRecordings returns, for two profiles with their own providers, a
// call each that transcribes that profile's own recording.
// removeFirst restarts the service without the first profile.
func TwoProfileRecordings(t *testing.T, providers [2]document.RenditionProvider) (
	transcribe [2]func(context.Context) error, removeFirst func(),
) {
	t.Helper()
	fixture := newPublicationFixture(t)
	names := [2]string{"first", "second"}
	profiles := twoProfiles(t, providers)
	var service *Service
	start := func() {
		var err error
		service, err = NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
			Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: profiles})
		require.NoError(t, err)
		t.Cleanup(service.Stop)
	}
	start()
	for i, name := range names {
		require.NoError(t, service.grantProfileConsent(t.Context(), service.profiles[name], nil))
		recording := mediatest.WAV()
		recording[len(recording)-1] ^= byte(i)
		node := importWatched(t, fixture, "inbox", "/", name+".wav", recording, "audio/wav")
		transcribe[i] = func(ctx context.Context) error {
			selector := Selector{Profile: name, NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
			plan, err := service.Plan(ctx, selector)
			if err != nil {
				return err
			}
			_, err = service.Start(ctx, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
			return err
		}
	}
	return transcribe, func() {
		service.Stop()
		delete(profiles, names[0])
		start()
	}
}

func twoProfiles(t *testing.T, providers [2]document.RenditionProvider) map[string]ProfileConfig {
	t.Helper()
	profiles := make(map[string]ProfileConfig, len(providers))
	for i, name := range [2]string{"first", "second"} {
		var portable document.ProcessingProfileV1
		require.NoError(t, json.Unmarshal(workerProcessingProfile(t, providers[i].Descriptor()).CanonicalProfile, &portable))
		portable.Rendition.TrustBoundary = string(providers[i].Descriptor().TrustBoundary)
		portable.Rendition.RequestedArtifacts = providers[i].Descriptor().ArtifactRoles
		profiles[name] = ProfileConfig{Profile: portable, RenditionProvider: providers[i],
			RenditionDisclosure: RuntimeDisclosure{Endpoint: "http://127.0.0.1:5001"}}
	}
	return profiles
}
