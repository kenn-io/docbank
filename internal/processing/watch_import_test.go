package processing

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"path"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestWatchEmbeddingsEmbedOnlyAdmittedRenditions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	renderer := newWorkerProvider(t)
	fixture, original := newLocalTextBackfillFixture(t, renderer)
	base := original.Service.profiles["pdf"]
	embedder := base.embedders["chunk"]
	var bindings document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(embeddingWorkerProfile(t, embedder.Descriptor()).CanonicalProfile, &bindings))
	portable := base.portable
	portable.Embeddings = bindings.Embeddings
	directDescriptor := embedder.Descriptor()
	directDescriptor.ID = "synthetic-direct"
	directDescriptor.Fingerprint = ""
	directDescriptor = mustEmbeddingDescriptor(t, directDescriptor)
	portable.Embeddings[1].Descriptor = document.ProviderDescriptorV1{ID: directDescriptor.ID, Fingerprint: directDescriptor.Fingerprint}
	directCalls := 0
	direct := localTextEmbeddingProvider{descriptor: directDescriptor, embed: func(context.Context) error {
		directCalls++
		return nil
	}}
	service := mustService(t, ServiceConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
		WatchProfiles: []string{"pdf"},
		Profiles: map[string]ProfileConfig{"pdf": {
			Profile: portable, RenditionProvider: renderer, Tokenizers: base.tokenizers,
			EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": embedder, "direct": direct},
		}},
	})
	t.Cleanup(service.Stop)
	profile := service.profiles["pdf"]
	require.NoError(t, service.grantProfileConsent(ctx, profile, nil))
	watches := []config.WatchConfig{{Name: "inbox", Destination: "/", Profile: "pdf"}}
	lane := service.WatchEmbeddings("pdf", watches, false)
	coveredLane := service.WatchEmbeddings("pdf", watches, true)
	require.NotNil(t, lane)

	createFile := func(name string) corestore.Node {
		t.Helper()
		return importWatched(t, fixture, "inbox", "/", name, mediatest.PDF())
	}
	admitted, older := createFile("admitted.pdf"), createFile("older.pdf")
	service.profiles["pdf-alias"] = profile
	plan := mustPlan(t, service, Selector{Profile: "pdf-alias", NodeID: admitted.ID, ContentVersionID: admitted.CurrentVersionID})
	require.Equal(t, "active", plan.ConsentState)
	require.NotNil(t, plan.WatchEmbeddingConsent, "profile aliases share consent")
	require.Equal(t, "required", plan.WatchEmbeddingConsent.State)
	require.NotEqual(t, plan.Fingerprint, plan.WatchEmbeddingConsent.Fingerprint)
	worker := mustRenditionWorker(t, RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: service.renditions, Gate: service.gate,
		Owner: "synthetic-watch-worker", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
	})
	require.NoError(t, service.AdmitImportedRendition(ctx, admitted, "pdf"))
	items := mustTargets(t, lane, 10)
	require.Empty(t, items, "a queued rendition is not ready to embed")
	processed := mustRunRendition(t, worker)
	require.True(t, processed)
	require.Equal(t, 1, renderer.calls)
	before := mustActiveRendition(t, fixture.catalog, admitted.CurrentVersionID, profile.record.Fingerprint)
	admitted, _, err := fixture.catalog.Move(ctx, admitted.ID, fixture.catalog.RootID(), "renamed.pdf", corestore.UnconditionalRev)
	require.NoError(t, err)
	require.Equal(t, before.Attachment.ContentVersionID, admitted.CurrentVersionID)

	items = mustTargets(t, lane, 10)
	require.Empty(t, items, "build consent allows rendition admission but never the watch embedding backfill")
	require.NoError(t, lane.process(ctx, processingstore.DocumentSummary{NodeID: admitted.ID, ContentVersionID: admitted.CurrentVersionID, Name: admitted.Name}))
	jobs := mustEmbeddingJobs(t, fixture.catalog, admitted.CurrentVersionID, profile.record.Fingerprint)
	require.Empty(t, jobs)
	selector := Selector{Profile: "pdf-alias", NodeID: admitted.ID, ContentVersionID: admitted.CurrentVersionID}
	plan = mustPlan(t, service, selector)
	_, err = service.GrantConsent(ctx, ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, WatchEmbeddings: true})
	require.ErrorIs(t, err, ErrPlanChanged)
	_, err = service.GrantConsent(ctx, ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.WatchEmbeddingConsent.Fingerprint})
	require.ErrorIs(t, err, ErrPlanChanged)
	mustServiceConsent(t, service, ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.WatchEmbeddingConsent.Fingerprint, WatchEmbeddings: true})
	plan = mustPlan(t, service, selector)
	require.Equal(t, "active", plan.WatchEmbeddingConsent.State)

	items = mustTargets(t, coveredLane, 10)
	require.Empty(t, items, "an active vault-wide lane already covers these versions")
	items = mustTargets(t, lane, 10)
	require.Equal(t, []processingstore.DocumentSummary{{NodeID: admitted.ID, ContentVersionID: admitted.CurrentVersionID, Name: admitted.Name}}, items)
	require.NoError(t, lane.process(ctx, items[0]))
	require.Equal(t, 1, renderer.calls, "renaming after publication keeps the published rendition")
	after := mustActiveRendition(t, fixture.catalog, admitted.CurrentVersionID, profile.record.Fingerprint)
	require.Equal(t, before.Attachment, after.Attachment)
	require.Zero(t, directCalls)
	hasChunks, err := fixture.catalog.HasEmbeddingHeads(ctx, profile.record.Fingerprint, "chunk")
	require.NoError(t, err)
	require.True(t, hasChunks)
	hasOriginals, err := fixture.catalog.HasEmbeddingHeads(ctx, profile.record.Fingerprint, "direct")
	require.NoError(t, err)
	require.False(t, hasOriginals)
	jobs = mustEmbeddingJobs(t, fixture.catalog, admitted.CurrentVersionID, profile.record.Fingerprint)
	require.Len(t, jobs, 1)
	require.Equal(t, "chunk", jobs[0].BindingID)
	items = mustTargets(t, lane, 10)
	require.Empty(t, items, "an absent original-file head does not keep chunk work pending")

	_, err = fixture.catalog.ActiveRendition(ctx, older.CurrentVersionID, profile.record.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	jobs = mustEmbeddingJobs(t, fixture.catalog, older.CurrentVersionID, profile.record.Fingerprint)
	require.Empty(t, jobs)

	pending := createFile("pending.pdf")
	require.NoError(t, service.AdmitImportedRendition(ctx, pending, "pdf"))
	mustRunRendition(t, worker)
	items = mustTargets(t, lane, 10)
	require.Len(t, items, 1)
	require.Equal(t, pending.CurrentVersionID, items[0].ContentVersionID)
	mustServiceRevoke(t, service)
	require.NoError(t, service.grantProfileConsent(ctx, profile, nil))
	plan = mustPlan(t, service, selector)
	require.Equal(t, "active", plan.ConsentState)
	require.Equal(t, "revoked", plan.WatchEmbeddingConsent.State)
	items = mustTargets(t, lane, 10)
	require.Empty(t, items)
	require.NoError(t, lane.process(ctx, processingstore.DocumentSummary{NodeID: pending.ID, ContentVersionID: pending.CurrentVersionID, Name: pending.Name}))
	jobs = mustEmbeddingJobs(t, fixture.catalog, pending.CurrentVersionID, profile.record.Fingerprint)
	require.Empty(t, jobs, "revocation after listing fences work")

	mustServiceRevoke(t, service)
	require.NoError(t, service.grantWatchEmbeddingConsent(ctx, profile, nil))
	items = mustTargets(t, coveredLane, 10)
	require.Len(t, items, 1, "the watch grant covers published text while vault-wide processing lacks consent")
	require.Equal(t, pending.CurrentVersionID, items[0].ContentVersionID)
	require.NoError(t, coveredLane.process(ctx, items[0]))
}

func TestWatchEmbeddingsRequiresChunkBinding(t *testing.T) {
	t.Parallel()
	service := &Service{profiles: map[string]configuredProfile{
		"direct": {portable: document.ProcessingProfileV1{
			Rendition: &document.RenditionBindingV1{
				AdapterContract: "synthetic/v1", AuthorizationFingerprint: workerHash("rendition-auth"),
				CredentialBinding: "credential:synthetic", DeploymentFingerprint: workerHash("deployment"),
				Descriptor:            document.ProviderDescriptorV1{ID: "synthetic-rendition", Fingerprint: workerHash("rendition-descriptor")},
				DisclosureFingerprint: workerHash("rendition-disclosure"), MaxDocumentBytes: 1 << 20,
				MaxResponseBytes: 1 << 20, MaxUnits: 100, Name: "synthetic",
				RequestedArtifacts: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
				TrustBoundary:      "local_process", UploadOptionsFingerprint: workerHash("upload-options"),
			},
			Embeddings: []document.EmbeddingBindingV1{{Name: "direct", InputKind: document.EmbeddingInputOriginalFile}},
		}},
	}}
	watches := []config.WatchConfig{{Name: "inbox", Profile: "direct"}}
	require.Nil(t, service.WatchEmbeddings("direct", watches, false))
}

func TestWatchEmbeddingsProcessesReplacementAfterConsent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	renderer := newWorkerProvider(t)
	fixture, local := newLocalTextBackfillFixture(t, renderer)
	service := local.Service
	profile := service.profiles["pdf"]
	mustServiceRevoke(t, service)
	require.NoError(t, service.grantWatchEmbeddingConsent(ctx, profile, nil))
	source := mediatest.PDF()
	node := importWatched(t, fixture, "inbox", "/", "watched.pdf", source)
	require.NoError(t, service.AdmitImportedRendition(ctx, node, "pdf"))
	worker := mustRenditionWorker(t, RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: service.renditions, Gate: service.gate,
		Owner: "review-watch-update", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
	})
	worked := mustRunRendition(t, worker)
	require.False(t, worked, "watch embedding consent alone does not authorize a new rendition")
	require.NoError(t, service.grantProfileConsent(ctx, profile, nil))
	worked = mustRunRendition(t, worker)
	require.False(t, worked, "grant does not admit the skipped version")
	watches := []config.WatchConfig{{Name: "inbox", Destination: "/", Profile: "pdf"}}
	lane := service.WatchEmbeddings("pdf", watches, false)
	items := mustTargets(t, lane, 100)
	require.Empty(t, items)
	updated := mustWriteBlob(t, fixture.blobs, bytes.NewReader(append(bytes.Clone(source), '\n')))
	current, _, changed, err := fixture.catalog.SyncWatchedContent(ctx, "inbox", "watched.pdf", updated.Hash, updated.Size, "application/pdf", false, processingBlobPhysical(t, updated))
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEqual(t, node.CurrentVersionID, current.CurrentVersionID)
	require.NoError(t, service.AdmitImportedRendition(ctx, current, "pdf"))
	items = mustTargets(t, lane, 100)
	require.Empty(t, items)
	worked = mustRunRendition(t, worker)
	require.True(t, worked)
	items = mustTargets(t, lane, 100)
	require.Len(t, items, 1)
	require.Equal(t, current.CurrentVersionID, items[0].ContentVersionID)
	require.NoError(t, lane.process(ctx, items[0]))
	jobs := mustEmbeddingJobs(t, fixture.catalog, current.CurrentVersionID, profile.record.Fingerprint)
	require.Len(t, jobs, 1)
	require.Equal(t, "completed", jobs[0].State)
	require.Equal(t, 1, renderer.calls)
	items = mustTargets(t, service.WatchEmbeddings("pdf", watches, false), 100)
	require.Empty(t, items, "published work is settled in a fresh lane")
	_, err = fixture.catalog.ActiveRendition(ctx, node.CurrentVersionID, profile.record.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestWatchEmbeddingsEmbedOnlyFilesTheirWatchesImported(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	renderer := newWorkerProvider(t)
	var calls atomic.Int32
	embedder := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error {
		calls.Add(1)
		return nil
	}}
	fixture, local := newLocalTextBackfillFixture(t, renderer, embedder)
	service := local.Service
	require.NoError(t, service.grantWatchEmbeddingConsent(ctx, service.profiles["pdf"], nil))
	worker := mustRenditionWorker(t, RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: service.renditions, Gate: service.gate,
		Owner: "watch-scope", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
	})
	// Each file gets a published rendition head for the profile, as a manual
	// build or watch admission would leave it.
	render := func(node corestore.Node) corestore.Node {
		t.Helper()
		require.NoError(t, service.AdmitImportedRendition(ctx, node, "pdf"))
		worked := mustRunRendition(t, worker)
		require.True(t, worked)
		mustActiveRendition(t, fixture.catalog, node.CurrentVersionID, service.profiles["pdf"].record.Fingerprint)
		return node
	}
	content := func(label string) []byte { return append(bytes.Clone(mediatest.PDF()), "\n%"+label+"\n"...) }
	manual := func(directory, name string) corestore.Node {
		t.Helper()
		written := mustWriteBlob(t, fixture.blobs, bytes.NewReader(content(name)))
		parent, err := fixture.catalog.MkdirAll(ctx, directory)
		require.NoError(t, err)
		node := mustFile(t, fixture.catalog, parent.ID, name, written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
		return node
	}
	// The outer watch routes to pdf; a watch nested inside its destination
	// routes documents elsewhere.
	watches := []config.WatchConfig{
		{Name: "inbox", Destination: "/inbox", Profile: "pdf"},
		{Name: "nested", Destination: "/inbox/nested", Profiles: config.WatchProfiles{"document": "other"}},
	}
	outside := render(manual("/elsewhere", "outside.pdf"))
	uploaded := render(manual("/inbox", "uploaded.pdf"))
	nested := render(importWatched(t, fixture, "nested", "/inbox/nested", "deep.pdf", content("deep")))
	require.Nil(t, service.WatchEmbeddings("pdf", watches[1:], false), "a watch that routes elsewhere starts no lane")
	lane := service.WatchEmbeddings("pdf", watches, false)
	require.NotNil(t, lane)
	items := mustTargets(t, lane, 100)
	require.Empty(t, items, "manual renditions and other watches' files are not watch work")

	watched := render(importWatched(t, fixture, "inbox", "/inbox", "watched.pdf", content("watched")))
	items = mustTargets(t, lane, 100)
	require.Equal(t, []processingstore.DocumentSummary{{NodeID: watched.ID, ContentVersionID: watched.CurrentVersionID, Name: watched.Name}}, items)
	require.Zero(t, calls.Load())
	require.NoError(t, lane.process(ctx, items[0]))
	require.Positive(t, calls.Load(), "the watched file is embedded")
	fingerprint := service.profiles["pdf"].record.Fingerprint
	jobs := mustEmbeddingJobs(t, fixture.catalog, watched.CurrentVersionID, fingerprint)
	require.Len(t, jobs, 1)
	for name, node := range map[string]corestore.Node{"outside every watch": outside, "uploaded into the destination": uploaded, "imported by a nested watch": nested} {
		jobs := mustEmbeddingJobs(t, fixture.catalog, node.CurrentVersionID, fingerprint)
		require.Empty(t, jobs, name)
	}
	items = mustTargets(t, lane, 100)
	require.Empty(t, items)
}

func TestDuplicateQueuedEmbeddingCompletesWhenSiblingPublishesFirst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	renderer := newWorkerProvider(t)
	var calls atomic.Int32
	embedder := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error {
		calls.Add(1)
		return nil
	}}
	fixture, local := newLocalTextBackfillFixture(t, renderer, embedder)
	service := local.Service
	profile := service.profiles["pdf"]
	binding := profile.portable.Embeddings[0]
	require.NoError(t, service.grantProfileConsent(ctx, profile, nil))
	require.NoError(t, service.grantWatchEmbeddingConsent(ctx, profile, nil))

	worker := mustRenditionWorker(t, RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: service.renditions, Gate: service.gate,
		Owner: "duplicate-sibling-rendition", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
	})
	node := importWatched(t, fixture, "inbox", "/inbox", "shared.pdf", bytes.Clone(mediatest.PDF()))
	require.NoError(t, service.AdmitImportedRendition(ctx, node, "pdf"))
	worked := mustRunRendition(t, worker)
	require.True(t, worked)

	// Queue both a watch job and an explicit job for the exact same chunk
	// generation under their separate consent grants before either publishes.
	version := mustVersion(t, fixture.catalog, node.CurrentVersionID)
	generation, err := service.chunkEmbeddingGeneration(ctx, version, profile, binding)
	require.NoError(t, err)
	descriptor := profile.embedders[binding.Name].Descriptor()
	watchGeneration := generation
	watchGeneration.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginAutomaticWatch
	watchReq := embeddingConsentRequest(profile, binding, service.principal, service.scope, true)
	watchAuth, err := fixture.catalog.AuthorizeProviderOperation(ctx, watchReq)
	require.NoError(t, err)
	watchReq.PriorAuthorization = &watchAuth
	watchJob := mustEnqueueEmbedding(t, fixture.catalog, processingstore.EmbeddingJobRequest{
		ContentVersionID: version.ID, Profile: profile.record, BindingID: binding.Name,
		VectorSpaceID: profile.vectorSpaces[binding.Name], Descriptor: descriptor,
		InputGeneration: watchGeneration, Authorization: watchReq,
	})

	explicitGeneration := generation
	explicitGeneration.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginExplicit
	explicitReq := embeddingConsentRequest(profile, binding, service.principal, service.scope, false)
	explicitAuth, err := fixture.catalog.AuthorizeProviderOperation(ctx, explicitReq)
	require.NoError(t, err)
	explicitReq.PriorAuthorization = &explicitAuth
	explicitJob := mustEnqueueEmbedding(t, fixture.catalog, processingstore.EmbeddingJobRequest{
		ContentVersionID: version.ID, Profile: profile.record, BindingID: binding.Name,
		VectorSpaceID: profile.vectorSpaces[binding.Name], Descriptor: descriptor,
		InputGeneration: explicitGeneration, Authorization: explicitReq,
	})
	require.NotEqual(t, watchJob.ID, explicitJob.ID, "separate consent grants must create distinct jobs")

	// Publish via the watch job first, leaving the explicit job queued in the table.
	embedWorker := mustEmbeddingWorker(t, EmbeddingWorkerConfig{
		Catalog: fixture.catalog, Authority: fixture.catalog, Blobs: fixture.blobs,
		GenerationBlobs: fixture.blobs, Runtime: profile.embeddingRuntimes[binding.Name], Gate: service.gate,
		Owner: "duplicate-sibling-embedder", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		RetryLimit: 3, RetryBaseDelay: time.Millisecond, MaxRetryDelay: time.Second,
		AttemptLifetime: time.Minute, MaxRows: 1000, MaxDimensions: 1024, MaxVectorBlobBytes: 1 << 20,
		DescriptorFingerprints: []string{binding.Descriptor.Fingerprint},
	})
	ran, err := embedWorker.RunJob(ctx, watchJob.ID)
	require.NoError(t, err)
	require.True(t, ran)
	require.Equal(t, int32(1), calls.Load())

	// Status must report the queued explicit sibling as completed without mutating it.
	rawExplicit := mustEmbeddingJob(t, fixture.catalog, explicitJob.ID)
	require.Equal(t, "queued", rawExplicit.State)
	require.True(t, rawExplicit.Satisfied)
	status := mustStatus(t, service, explicitJob.ID)
	require.Equal(t, "completed", status.State)
	require.Equal(t, 1, status.CompletedBindings)

	// Targeted explicit execution must finish immediately, build the vector index,
	// and make no second provider call.
	plan := mustPlan(t, service, Selector{Profile: "pdf", NodeID: node.ID, ContentVersionID: version.ID})
	started := mustStart(t, service, StartRequest{
		Selector:        Selector{Profile: "pdf", NodeID: node.ID, ContentVersionID: version.ID},
		PlanFingerprint: plan.Fingerprint,
	})
	require.Contains(t, started.EmbeddingJobIDs, explicitJob.ID)
	require.Equal(t, int32(1), calls.Load(), "published sibling must not trigger a duplicate provider call")
	_, err = fixture.catalog.ActiveVectorIndexGeneration(ctx, profile.vectorSpaces[binding.Name])
	require.NoError(t, err, "targeted execution must still publish the required vector index")

	// A sibling that previously hit provider_unavailable (retry_wait) must
	// also report completed and finish targeted execution once the head exists.
	node2 := importWatched(t, fixture, "inbox", "/inbox", "shared-outage.pdf", append(bytes.Clone(mediatest.PDF()), "\n%outage\n"...))
	require.NoError(t, service.AdmitImportedRendition(ctx, node2, "pdf"))
	worked = mustRunRendition(t, worker)
	require.True(t, worked)
	version2 := mustVersion(t, fixture.catalog, node2.CurrentVersionID)
	gen2, err := service.chunkEmbeddingGeneration(ctx, version2, profile, binding)
	require.NoError(t, err)
	expReq2 := embeddingConsentRequest(profile, binding, service.principal, service.scope, false)
	expAuth2, err := fixture.catalog.AuthorizeProviderOperation(ctx, expReq2)
	require.NoError(t, err)
	expReq2.PriorAuthorization = &expAuth2
	expGen2 := gen2
	expGen2.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginExplicit
	failedJob := mustEnqueueEmbedding(t, fixture.catalog, processingstore.EmbeddingJobRequest{
		ContentVersionID: version2.ID, Profile: profile.record, BindingID: binding.Name,
		VectorSpaceID: profile.vectorSpaces[binding.Name], Descriptor: descriptor,
		InputGeneration: expGen2, Authorization: expReq2,
	})
	at := time.Now().UTC().Add(time.Second)
	claim, work, found := mustClaimEmbedding(t, fixture.catalog, failedJob.ID, "outage-worker", at, []string{descriptor.Fingerprint})
	require.True(t, found)
	require.NoError(t, fixture.catalog.FailEmbeddingWork(ctx, claim, work, processingstore.EmbeddingFailureProviderUnavailable,
		processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at))

	watchGen2 := gen2
	watchGen2.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginAutomaticWatch
	watchJob2 := mustEnqueueEmbedding(t, fixture.catalog, processingstore.EmbeddingJobRequest{
		ContentVersionID: version2.ID, Profile: profile.record, BindingID: binding.Name,
		VectorSpaceID: profile.vectorSpaces[binding.Name], Descriptor: descriptor,
		InputGeneration: watchGen2, Authorization: watchReq,
	})
	ran, err = embedWorker.RunJob(ctx, watchJob2.ID)
	require.NoError(t, err)
	require.True(t, ran)
	rawOutage := mustEmbeddingJob(t, fixture.catalog, failedJob.ID)
	require.Equal(t, "retry_wait", rawOutage.State)
	require.Equal(t, processingstore.EmbeddingFailureProviderUnavailable, rawOutage.FailureCode)
	require.True(t, rawOutage.Satisfied)
	outageStatus := mustStatus(t, service, failedJob.ID)
	require.Equal(t, "completed", outageStatus.State)
	require.Equal(t, 1, outageStatus.CompletedBindings)
}

func TestRemovedOrReroutedWatchJobsStayExcludedFromGlobalClaims(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	renderer := newWorkerProvider(t)
	var calls atomic.Int32
	embedder := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error {
		calls.Add(1)
		return nil
	}}
	fixture, local := newLocalTextBackfillFixture(t, renderer, embedder)
	service := local.Service
	profile := service.profiles["pdf"]
	binding := profile.portable.Embeddings[0]
	descriptor := profile.embedders[binding.Name].Descriptor()
	require.NoError(t, service.grantWatchEmbeddingConsent(ctx, profile, nil))
	require.NoError(t, service.grantProfileConsent(ctx, profile, nil))

	renditionWorker := mustRenditionWorker(t, RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: service.renditions, Gate: service.gate,
		Owner: "watch-reroute-rendition", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
	})
	renderWatched := func(watchName, dir, name string, payload []byte) corestore.Node {
		t.Helper()
		node := importWatched(t, fixture, watchName, dir, name, payload)
		require.NoError(t, service.AdmitImportedRendition(ctx, node, "pdf"))
		worked, runErr := renditionWorker.RunOne(ctx)
		require.NoError(t, runErr)
		require.True(t, worked)
		return node
	}
	queuedNode := renderWatched("inbox", "/inbox", "queued.pdf", append(bytes.Clone(mediatest.PDF()), "\n%queued\n"...))
	retryingNode := renderWatched("inbox", "/inbox", "retrying.pdf", append(bytes.Clone(mediatest.PDF()), "\n%retrying\n"...))
	explicitNode := renderWatched("other", "/other", "explicit.pdf", append(bytes.Clone(mediatest.PDF()), "\n%explicit\n"...))

	enqueueWatch := func(node corestore.Node) processingstore.EmbeddingJob {
		t.Helper()
		version, verErr := fixture.catalog.ContentVersionByID(ctx, node.CurrentVersionID)
		require.NoError(t, verErr)
		gen, genErr := service.chunkEmbeddingGeneration(ctx, version, profile, binding)
		require.NoError(t, genErr)
		gen.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginAutomaticWatch
		req := embeddingConsentRequest(profile, binding, service.principal, service.scope, true)
		admitted, authErr := fixture.catalog.AuthorizeProviderOperation(ctx, req)
		require.NoError(t, authErr)
		req.PriorAuthorization = &admitted
		job, enqErr := fixture.catalog.EnqueueEmbeddingJob(ctx, processingstore.EmbeddingJobRequest{
			ContentVersionID: version.ID, Profile: profile.record, BindingID: binding.Name,
			VectorSpaceID: profile.vectorSpaces[binding.Name], Descriptor: descriptor,
			InputGeneration: gen, Authorization: req,
		})
		require.NoError(t, enqErr)
		return job
	}
	queuedWatchJob := enqueueWatch(queuedNode)
	retryingWatchJob := enqueueWatch(retryingNode)

	// Put the second watch job into retry_wait (provider_unavailable) as if
	// the previous daemon run hit a transient outage before restart.
	at := time.Now().UTC().Add(time.Second)
	claim, work, found := mustClaimEmbedding(t, fixture.catalog, retryingWatchJob.ID, "watch-reroute-fail", at, []string{descriptor.Fingerprint})
	require.True(t, found)
	require.NoError(t, fixture.catalog.FailEmbeddingWork(ctx, claim, work, processingstore.EmbeddingFailureProviderUnavailable,
		processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at))

	// Simulate restart after removing or rerouting watch "inbox" while profile
	// "pdf" and its watch consent remain active: global claims and retry checks
	// must skip both queued and retrying watch jobs.
	globalWorker := mustEmbeddingWorker(t, EmbeddingWorkerConfig{
		Catalog: fixture.catalog, Authority: fixture.catalog, Blobs: fixture.blobs,
		GenerationBlobs: fixture.blobs, Runtime: profile.embeddingRuntimes[binding.Name], Gate: service.gate,
		Owner: "global-embedding-worker", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		RetryLimit: 3, RetryBaseDelay: time.Millisecond, MaxRetryDelay: time.Second,
		AttemptLifetime: time.Minute, MaxRows: 1000, MaxDimensions: 1024, MaxVectorBlobBytes: 1 << 20,
		Clock:                  func() time.Time { return at.Add(time.Hour) },
		DescriptorFingerprints: []string{descriptor.Fingerprint},
	})
	worked := mustScanOnce(t, globalWorker)
	require.Zero(t, worked, "global worker must not claim watch-consent jobs without routing checks")
	require.Zero(t, calls.Load())
	pending, err := fixture.catalog.EmbeddingProviderRetryPending(ctx, []string{descriptor.Fingerprint})
	require.NoError(t, err)
	require.False(t, pending, "watch-consent retry_wait jobs must not keep global retry detection pending")

	// A rerouted watch ("inbox" now routed to "other") produces no targets for "pdf".
	rerouted := []config.WatchConfig{{Name: "inbox", Destination: "/inbox", Profile: "other"}}
	require.Nil(t, service.WatchEmbeddings("pdf", rerouted, false))

	// An independent explicit job on the same profile is still claimed globally.
	explicitVersion := mustVersion(t, fixture.catalog, explicitNode.CurrentVersionID)
	explicitGen, err := service.chunkEmbeddingGeneration(ctx, explicitVersion, profile, binding)
	require.NoError(t, err)
	explicitGen.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginExplicit
	expReq := embeddingConsentRequest(profile, binding, service.principal, service.scope, false)
	expAdmitted, err := fixture.catalog.AuthorizeProviderOperation(ctx, expReq)
	require.NoError(t, err)
	expReq.PriorAuthorization = &expAdmitted
	explicitJob := mustEnqueueEmbedding(t, fixture.catalog, processingstore.EmbeddingJobRequest{
		ContentVersionID: explicitVersion.ID, Profile: profile.record, BindingID: binding.Name,
		VectorSpaceID: profile.vectorSpaces[binding.Name], Descriptor: descriptor,
		InputGeneration: explicitGen, Authorization: expReq,
	})
	worked = mustScanOnce(t, globalWorker)
	require.Equal(t, 1, worked, "independent explicit jobs must still be claimed by the global worker")
	require.Equal(t, int32(1), calls.Load())
	explicitStatus := mustEmbeddingJob(t, fixture.catalog, explicitJob.ID)
	require.Equal(t, "completed", explicitStatus.State)
	queuedStatus := mustEmbeddingJob(t, fixture.catalog, queuedWatchJob.ID)
	require.Equal(t, "queued", queuedStatus.State)

	// When watch "inbox" IS still routed to "pdf", its watch lane resumes and
	// publishes the queued watch job through targeted execution.
	activeWatches := []config.WatchConfig{{Name: "inbox", Destination: "/inbox", Profile: "pdf"}}
	lane := service.WatchEmbeddings("pdf", activeWatches, false)
	require.NotNil(t, lane)
	targets := mustTargets(t, lane, 100)
	require.Len(t, targets, 2)
	require.NoError(t, lane.process(ctx, processingstore.DocumentSummary{
		NodeID: queuedNode.ID, ContentVersionID: queuedNode.CurrentVersionID, Name: queuedNode.Name,
	}))
	queuedStatus = mustEmbeddingJob(t, fixture.catalog, queuedWatchJob.ID)
	require.Equal(t, "completed", queuedStatus.State)
}

// importWatched records a new source the way the named watch imports it.
func importWatched(t *testing.T, fixture publicationFixture, watch, destination, sourceRef string, content []byte, mediaType ...string) corestore.Node {
	t.Helper()
	ctx := t.Context()
	written := mustWriteBlob(t, fixture.blobs, bytes.NewReader(content))
	parent, err := fixture.catalog.MkdirAll(ctx, path.Join(destination, path.Dir(sourceRef)))
	require.NoError(t, err)
	run, err := fixture.catalog.BeginIngest(ctx, "watch", watch)
	require.NoError(t, err)
	node, err := fixture.catalog.IngestFileExact(ctx, run, parent.ID, path.Base(sourceRef), written.Hash, written.Size, cmp.Or(append(mediaType, "application/pdf")...), sourceRef, "", processingBlobPhysical(t, written))
	require.NoError(t, err)
	return node
}
