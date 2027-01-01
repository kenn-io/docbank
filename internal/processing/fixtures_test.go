package processing

import (
	"bytes"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/packstore"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustWriteBlob(tb testing.TB, target *blob.Store, r io.Reader) blob.WriteReceipt {
	tb.Helper()
	result, err := target.WriteDetailedContext(tb.Context(), r)
	require.NoError(tb, err)
	return result
}

func mustPublishRendition(tb testing.TB, target *ArtifactPublisher, staged StagedRendition) PublishedRendition {
	tb.Helper()
	result, err := target.PublishRendition(tb.Context(), staged)
	require.NoError(tb, err)
	return result
}

func mustScanOnce(tb testing.TB, target *EmbeddingWorker) int {
	tb.Helper()
	result, err := target.ScanOnce(tb.Context())
	require.NoError(tb, err)
	return result
}

func mustRebuild(tb testing.TB, target *IndexWorker, vectorSpaceID string) processingstore.VectorIndexGenerationRecord {
	tb.Helper()
	result, err := target.Rebuild(tb.Context(), vectorSpaceID)
	require.NoError(tb, err)
	return result
}

// mustTargets returns the first page of targets.
func mustTargets(tb testing.TB, target *LocalTextSetup, limit int) []processingstore.DocumentSummary {
	tb.Helper()
	result, err := target.targets(tb.Context(), "", limit)
	require.NoError(tb, err)
	return result
}

func mustRunRendition(tb testing.TB, target *RenditionWorker) bool {
	tb.Helper()
	result, err := target.RunOne(tb.Context())
	require.NoError(tb, err)
	return result
}

func mustServiceConsent(tb testing.TB, target *Service, request ConsentGrantRequest) {
	tb.Helper()
	_, err := target.GrantConsent(tb.Context(), request)
	require.NoError(tb, err)
}

func mustImportRecordingArtifact(tb testing.TB, target *Service, request MediaArtifactRequest) MediaReceipt {
	tb.Helper()
	result, err := target.ImportRecordingArtifact(tb.Context(), request)
	require.NoError(tb, err)
	return result
}

// mustMediaTargets returns the first ten media targets.
func mustMediaTargets(tb testing.TB, target *Service) []processingstore.MediaPublicationReceipt {
	tb.Helper()
	result, err := target.MediaProcessingTargets(tb.Context(), "", 10)
	require.NoError(tb, err)
	return result
}

func mustMediaStatus(tb testing.TB, target *Service, sourceID string) MediaReceipt {
	tb.Helper()
	result, err := target.MediaStatus(tb.Context(), sourceID)
	require.NoError(tb, err)
	return result
}

func mustPlan(tb testing.TB, target *Service, selector Selector) Plan {
	tb.Helper()
	result, err := target.Plan(tb.Context(), selector)
	require.NoError(tb, err)
	return result
}

func mustPrepareNativePDF(tb testing.TB, target *Service, request RedactionPreparationRequest, runtime *pagerender.Runtime) RedactionPreparation {
	tb.Helper()
	result, err := target.PrepareNativePDF(tb.Context(), request, runtime)
	require.NoError(tb, err)
	return result
}

func mustResolveNativePDF(tb testing.TB, target *Service, request RedactionResolveRequest, runtime *pagerender.Runtime) RedactionReview {
	tb.Helper()
	result, err := target.ResolveNativePDF(tb.Context(), request, runtime)
	require.NoError(tb, err)
	return result
}

func mustServiceRevoke(tb testing.TB, target *Service) {
	tb.Helper()
	_, err := target.RevokeConsent(tb.Context())
	require.NoError(tb, err)
}

func mustSearch(tb testing.TB, target *Service, request SearchRequest) retrieval.Report {
	tb.Helper()
	result, err := target.Search(tb.Context(), request)
	require.NoError(tb, err)
	return result
}

func mustSearchPhotos(tb testing.TB, target *Service, request photostore.PhotoBrowseRequest) photostore.PhotoRanking {
	tb.Helper()
	result, err := target.SearchPhotos(tb.Context(), request)
	require.NoError(tb, err)
	return result
}

func mustStart(tb testing.TB, target *Service, request StartRequest) Job {
	tb.Helper()
	result, err := target.Start(tb.Context(), request)
	require.NoError(tb, err)
	return result
}

func mustStatus(tb testing.TB, target *Service, jobID string) Status {
	tb.Helper()
	result, err := target.Status(tb.Context(), jobID)
	require.NoError(tb, err)
	return result
}

func mustSubmitRecording(tb testing.TB, target *Service, request RemoteRecordingRequest) MediaReceipt {
	tb.Helper()
	result, err := target.SubmitRemoteRecording(tb.Context(), request)
	require.NoError(tb, err)
	return result
}

func mustSubmitSuppliedMedia(tb testing.TB, target *Service, request SuppliedMediaRequest) MediaReceipt {
	tb.Helper()
	result, err := target.SubmitSuppliedMedia(tb.Context(), request)
	require.NoError(tb, err)
	return result
}

// mustPhotoVisionTargets returns the first photo targets.
func mustPhotoVisionTargets(tb testing.TB, target *Service, logger *slog.Logger, task string) []photoDescriptionTarget {
	tb.Helper()
	result, err := target.photoVisionTargets(tb.Context(), logger, "", 50, 4, task)
	require.NoError(tb, err)
	return result
}

func mustActiveRendition(tb testing.TB, target *store.Store, contentVersionID string, processingProfileFingerprint string) processingstore.RenditionView {
	tb.Helper()
	result, err := target.ActiveRendition(tb.Context(), contentVersionID, processingProfileFingerprint)
	require.NoError(tb, err)
	return result
}

// mustClaimEmbedding claims work under a one-minute lease.
func mustClaimEmbedding(tb testing.TB, target *store.Store, jobID string, owner string, at time.Time, fingerprints []string) (processingstore.EmbeddingJobClaim, processingstore.EmbeddingJobWork, bool) {
	tb.Helper()
	result1, result2, result3, err := target.ClaimEmbeddingWork(tb.Context(), jobID, owner, at, time.Minute, fingerprints)
	require.NoError(tb, err)
	return result1, result2, result3
}

func mustVersion(tb testing.TB, target *store.Store, id string) corestore.ContentVersion {
	tb.Helper()
	result, err := target.ContentVersionByID(tb.Context(), id)
	require.NoError(tb, err)
	return result
}

// mustExportPlan creates a plan for the owner "owner".
func mustExportPlan(tb testing.TB, target *store.Store, r bundle.PlanRequest) bundle.Plan {
	tb.Helper()
	result, err := target.CreateExportPlan(tb.Context(), "owner", r)
	require.NoError(tb, err)
	return result
}

func mustFile(tb testing.TB, target *store.Store, parentID int64, name string, blobHash string, size int64, mimeType string, physical ...corestore.BlobPhysical) corestore.Node {
	tb.Helper()
	result, err := target.CreateFile(tb.Context(), parentID, name, blobHash, size, mimeType, physical...)
	require.NoError(tb, err)
	return result
}

func mustEmbeddingJob(tb testing.TB, target *store.Store, id string) processingstore.EmbeddingJobStatus {
	tb.Helper()
	result, err := target.EmbeddingJobByID(tb.Context(), id)
	require.NoError(tb, err)
	return result
}

func mustEmbeddingJobs(tb testing.TB, target *store.Store, versionID string, profileFingerprint string) []processingstore.EmbeddingJobStatus {
	tb.Helper()
	result, err := target.EmbeddingJobsForVersionProfile(tb.Context(), versionID, profileFingerprint)
	require.NoError(tb, err)
	return result
}

func mustEnqueueEmbedding(tb testing.TB, target *store.Store, request processingstore.EmbeddingJobRequest) processingstore.EmbeddingJob {
	tb.Helper()
	result, err := target.EnqueueEmbeddingJob(tb.Context(), request)
	require.NoError(tb, err)
	return result
}

func mustEnqueueRendition(tb testing.TB, target *store.Store, request processingstore.RenditionJobRequest) (processingstore.RenditionJob, processingstore.RenditionJobWaiter) {
	tb.Helper()
	result1, result2, err := target.EnqueueRenditionJob(tb.Context(), request)
	require.NoError(tb, err)
	return result1, result2
}

func mustConsent(tb testing.TB, target *store.Store, request processingstore.ProcessingConsentGrantRequest) {
	tb.Helper()
	_, err := target.GrantConsent(tb.Context(), request)
	require.NoError(tb, err)
}

func mustNode(tb testing.TB, target *store.Store, id int64) corestore.Node {
	tb.Helper()
	result, err := target.NodeByID(tb.Context(), id)
	require.NoError(tb, err)
	return result
}

func mustAssetOf(tb testing.TB, target *store.Store, nodeID int64) photostore.PhotoAsset {
	tb.Helper()
	result, err := target.PhotoAssetForNode(tb.Context(), nodeID)
	require.NoError(tb, err)
	return result
}

func mustRenditionJob(tb testing.TB, target *store.Store, id string) processingstore.RenditionJob {
	tb.Helper()
	result, err := target.RenditionJobByID(tb.Context(), id)
	require.NoError(tb, err)
	return result
}

func mustReplace(tb testing.TB, target *store.Store, nodeID int64, ifRev int64, blobHash string, size int64, mimeType string, physical ...corestore.BlobPhysical) (corestore.Node, corestore.ContentVersion) {
	tb.Helper()
	result1, result2, err := target.ReplaceContent(tb.Context(), nodeID, ifRev, blobHash, size, mimeType, physical...)
	require.NoError(tb, err)
	return result1, result2
}

// mustSearchPage returns the first ten hits.
func mustSearchPage(tb testing.TB, target *store.Store, query string) []querystore.SearchHit {
	tb.Helper()
	result, _, err := target.SearchPage(tb.Context(), query, 10)
	require.NoError(tb, err)
	return result
}

func mustTrash(tb testing.TB, target *store.Store, id int64, ifRev int64) corestore.Node {
	tb.Helper()
	result, _, err := target.Trash(tb.Context(), id, ifRev)
	require.NoError(tb, err)
	return result
}

func mustCanonicalProfile(tb testing.TB, profile document.ProcessingProfileV1) ([]byte, document.FingerprintSet) {
	tb.Helper()
	result1, result2, err := document.CanonicalProfile(profile)
	require.NoError(tb, err)
	return result1, result2
}

func mustEmbeddingDescriptor(tb testing.TB, value document.EmbeddingDescriptor) document.EmbeddingDescriptor {
	tb.Helper()
	result, err := document.NewEmbeddingDescriptor(value)
	require.NoError(tb, err)
	return result
}

func mustRenditionDescriptor(tb testing.TB, value document.RenditionDescriptor) document.RenditionDescriptor {
	tb.Helper()
	result, err := document.NewRenditionDescriptor(value)
	require.NoError(tb, err)
	return result
}

func mustBlobs(tb testing.TB, catalog packstore.Catalog, blobsDir string) *blob.Store {
	tb.Helper()
	result, err := blob.New(catalog, blobsDir)
	require.NoError(tb, err)
	return result
}

func mustCanonical(tb testing.TB, value any) []byte {
	tb.Helper()
	result, err := canonical.Marshal(value)
	require.NoError(tb, err)
	return result
}

func mustRedactionReview(tb testing.TB, prep RedactionPreparation, masks []RedactionMask, observedRevision int64, recipe redaction.Recipe) RedactionReview {
	tb.Helper()
	result, err := BuildRedactionReview(prep, masks, observedRevision, recipe)
	require.NoError(tb, err)
	return result
}

func mustDocumentEvents(tb testing.TB, input DocumentEventInput) document.DocumentEventsV1 {
	tb.Helper()
	result, _, err := DeriveDocumentEvents(input)
	require.NoError(tb, err)
	return result
}

func mustEmailTarget(tb testing.TB, catalog *store.Store, blobs *blob.Store, spoolParent string, targetValue peoplestore.EmailTarget) photostore.EmailMetadataView {
	tb.Helper()
	result, err := EnsureEmailTarget(tb.Context(), catalog, blobs, spoolParent, targetValue)
	require.NoError(tb, err)
	return result
}

func mustPublisher(tb testing.TB, catalog renditionPublicationCatalog, blobs renditionBlobWriter) *ArtifactPublisher {
	tb.Helper()
	result, err := NewArtifactPublisher(catalog, blobs)
	require.NoError(tb, err)
	return result
}

func mustEmbeddingWorker(tb testing.TB, config EmbeddingWorkerConfig) *EmbeddingWorker {
	tb.Helper()
	result, err := NewEmbeddingWorker(config)
	require.NoError(tb, err)
	return result
}

func mustIndexWorker(tb testing.TB, config IndexWorkerConfig) *IndexWorker {
	tb.Helper()
	result, err := NewIndexWorker(config)
	require.NoError(tb, err)
	return result
}

func mustPDFTextProfile(tb testing.TB) (string, ProfileConfig) {
	tb.Helper()
	result1, result2, err := NewPDFTextProfile()
	require.NoError(tb, err)
	return result1, result2
}

func mustRenditionWorker(tb testing.TB, config RenditionWorkerConfig) *RenditionWorker {
	tb.Helper()
	result, err := NewRenditionWorker(config)
	require.NoError(tb, err)
	return result
}

func mustService(tb testing.TB, config ServiceConfig) *Service {
	tb.Helper()
	result, err := NewService(tb.Context(), config)
	require.NoError(tb, err)
	return result
}

func mustSuppliedMediaProfile(tb testing.TB, catalog *store.Store, blobs *blob.Store, principal string) (string, ProfileConfig) {
	tb.Helper()
	result1, result2, err := NewSuppliedMediaProfile(catalog, blobs, principal)
	require.NoError(tb, err)
	return result1, result2
}

func mustVisualPreview(tb testing.TB, source io.ReadSeeker, targetValue VisualPreviewTarget) VisualPreviewProduct {
	tb.Helper()
	result, err := ProduceVisualPreview(tb.Context(), source, targetValue)
	require.NoError(tb, err)
	return result
}

func mustPublishEmail(tb testing.TB, catalog *store.Store, blobs *blob.Store, request document.EmailDocumentPublicationRequest) document.EmailDocumentPublicationReceipt {
	tb.Helper()
	result, err := PublishEmailDocuments(tb.Context(), catalog, blobs, request)
	require.NoError(tb, err)
	return result
}

// mustPhotoSourcePackets reads metadata packets and keeps keywords.
func mustPhotoSourcePackets(tb testing.TB, data []byte) photoPackets {
	tb.Helper()
	result, err := photoSourcePackets(tb.Context(), data, true, true)
	require.NoError(tb, err)
	return result
}

func mustPhotoExport(tb testing.TB, data []byte, input productionstore.PhotoExportInput, profile bundle.PhotoRenderProfile) ([]byte, bundle.PhotoRenderReceipt) {
	tb.Helper()
	result1, result2, err := renderPhotoExport(tb.Context(), data, input, profile)
	require.NoError(tb, err)
	return result1, result2
}

func mustOpenStore(tb testing.TB, path string, drivers ...sqlite.Driver) *store.Store {
	tb.Helper()
	result, err := store.Open(tb.Context(), path, drivers...)
	require.NoError(tb, err)
	return result
}

// storeFile writes content to the blob store and catalogs it under the root.
func storeFile(tb testing.TB, catalog *store.Store, blobs *blob.Store, name string, content []byte, mimeType string) corestore.Node {
	tb.Helper()
	written := mustWriteBlob(tb, blobs, bytes.NewReader(content))
	return mustFile(tb, catalog, catalog.RootID(), name, written.Hash, written.Size, mimeType, processingBlobPhysical(tb, written))
}
