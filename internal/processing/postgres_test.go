package processing

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func postgresProcessingStore(tb testing.TB) *store.Store {
	tb.Helper()
	_, cfg, connection := pgstoretest.NewDatabase(tb)
	catalog, err := store.OpenPostgres(tb.Context(), connection, cfg, tb.TempDir())
	require.NoError(tb, err)
	return catalog
}

func postgresPublicationFixture(tb testing.TB) publicationFixture {
	tb.Helper()
	return publicationFixtureWithStore(tb, tb.TempDir(), postgresProcessingStore(tb))
}

func postgresEmailPipelineFixture(t *testing.T) emailPipelineFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return emailPipelineFixtureWithStore(t, root, postgresProcessingStore(t))
}

func TestProcessingWorkersPostgres(t *testing.T) {
	t.Parallel()
	t.Run("EmailSearchSenderSubjectAndBody", func(t *testing.T) {
		t.Parallel()
		checkEmailSearchSenderSubjectAndBody(t, postgresEmailPipelineFixture(t))
	})
	t.Run("RenditionWorkerPublishesNormalizedBuildAndAllAuthorizedWaiters", func(t *testing.T) {
		t.Parallel()
		checkRenditionWorkerPublishesNormalizedBuildAndAllAuthorizedWaiters(t, postgresPublicationFixture)
	})
	t.Run("RenditionWorkerPersistsAmbiguousOutcomeWithoutResubmission", func(t *testing.T) {
		t.Parallel()
		checkRenditionWorkerPersistsAmbiguousOutcomeWithoutResubmission(t, postgresPublicationFixture)
	})
	t.Run("RenditionWorkerRetainsProviderCheckpointAcrossLocalStagingFailure", func(t *testing.T) {
		t.Parallel()
		checkRenditionWorkerRetainsProviderCheckpointAcrossLocalStagingFailure(t, postgresPublicationFixture)
	})
	t.Run("RenditionWorkerResumesAmbiguousProviderOutcomeWithDurableHandle", func(t *testing.T) {
		t.Parallel()
		checkRenditionWorkerResumesAmbiguousProviderOutcomeWithDurableHandle(t, postgresPublicationFixture)
	})
	t.Run("RenditionWorkerReselectsAuthorizedWaiterWhenBeginConsentChanges", func(t *testing.T) {
		t.Parallel()
		checkRenditionWorkerReselectsAuthorizedWaiterWhenBeginConsentChanges(t, postgresPublicationFixture)
	})
	t.Run("RenditionWorkerFailsClosedWhenConsentIsRevokedBeforeEgress", func(t *testing.T) {
		t.Parallel()
		checkRenditionWorkerFailsClosedWhenConsentIsRevokedBeforeEgress(t, postgresPublicationFixture)
	})
	t.Run("RenditionWorkerReclaimsStagedBuildWithoutCallingProviderAgain", func(t *testing.T) {
		t.Parallel()
		checkRenditionWorkerReclaimsStagedBuildWithoutCallingProviderAgain(t, postgresPublicationFixture)
	})
	t.Run("RenditionWorkerRejectsChangedSourcesBeforeEgress", func(t *testing.T) {
		t.Parallel()
		checkRenditionWorkerRejectsChangedSourcesBeforeEgress(t, postgresPublicationFixture)
	})
	t.Run("RenditionWorkerRejectsResumeAfterSourceChanges", func(t *testing.T) {
		t.Parallel()
		checkRenditionWorkerRejectsResumeAfterSourceChanges(t, postgresPublicationFixture)
	})
	t.Run("MediaEnqueueAuthorizedReturnsBeforeProvider", func(t *testing.T) {
		t.Parallel()
		checkMediaEnqueueAuthorizedReturnsBeforeProvider(t, postgresPublicationFixture)
	})
	t.Run("MediaBackfillPreservesCompletedRevokedInput", func(t *testing.T) {
		t.Parallel()
		checkMediaBackfillPreservesCompletedRevokedInput(t, postgresPublicationFixture)
	})
	t.Run("MediaOperationStateFollowsJob", func(t *testing.T) { t.Parallel(); checkMediaOperationStateFollowsJob(t, postgresPublicationFixture) })
	t.Run("EmailPDFJobRetainsExactReceiptWithoutReplacingBodyHead", func(t *testing.T) {
		t.Parallel()
		checkEmailPDFJobRetainsExactReceiptWithoutReplacingBodyHead(t, postgresEmailPipelineFixture)
	})
	t.Run("ExportEmailPDFPinsRetainedReceiptAndArchive", func(t *testing.T) {
		t.Parallel()
		checkExportEmailPDFPinsRetainedReceiptAndArchive(t, postgresEmailPipelineFixture)
	})
	t.Run("ExportEmailPDFRecipeAcrossDistinctMessages", func(t *testing.T) {
		t.Parallel()
		checkExportEmailPDFRecipeAcrossDistinctMessages(t, postgresEmailPipelineFixture)
	})
}

func postgresPhotoDescriptionFixture(t *testing.T) *photoDescriptionFixture {
	t.Helper()
	return photoDescriptionFixtureWithStore(t, postgresProcessingStore(t))
}

func TestEmbeddingPhotoWorkersPostgres(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name  string
		check func(*testing.T, publicationFixtureFactory)
	}{
		{"EmbeddingWorkerPublishesThroughRealCatalogAndBlobStore", checkEmbeddingWorkerPublishesThroughRealCatalogAndBlobStore},
		{"EmbeddingWorkerFencesConsentThroughProviderCall", checkEmbeddingWorkerFencesConsentThroughProviderCall},
		{"EmbeddingWorkerRejectsConsentRevokedBeforeProviderCall", checkEmbeddingWorkerRejectsConsentRevokedBeforeProviderCall},
		{"EmbeddingWorkerTargetReportsSourceFence", checkEmbeddingWorkerTargetReportsSourceFence},
		{"EmbeddingWorkerAbandonsReplacedRendition", checkEmbeddingWorkerAbandonsReplacedRendition},
		{"EmbeddingWorkerRecoversConsentRevokedBeforePublication", checkEmbeddingWorkerRecoversConsentRevokedBeforePublication},
		{"EmbeddingWorkerCancellationDuringClaimPreservesQueuedWork", checkEmbeddingWorkerCancellationDuringClaimPreservesQueuedWork},
		{"EmbeddingWorkerReportsCancellationAndCleanupFailure", checkEmbeddingWorkerReportsCancellationAndCleanupFailure},
		{"EmbeddingWorkerStorageErrorsLeaveClaimsRecoverable", checkEmbeddingWorkerStorageErrorsLeaveClaimsRecoverable},
		{"EmbeddingWorkerRecoversProviderAuthorization", checkEmbeddingWorkerRecoversProviderAuthorization},
		{"EmbeddingHoldSurvivesAnEmptyQueue", checkEmbeddingHoldSurvivesAnEmptyQueue},
		{"EmbeddingWorkerRecordsClassifiedInvalidProviderResponse", checkEmbeddingWorkerRecordsClassifiedInvalidProviderResponse},
		{"EmbeddingWorkerWakesForConsentAndExpiry", checkEmbeddingWorkerWakesForConsentAndExpiry},
		{"EmbeddingWorkerRecoversBlobOperationContextErrors", checkEmbeddingWorkerRecoversBlobOperationContextErrors},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			scenario.check(t, postgresPublicationFixture)
		})
	}
	for _, scenario := range []struct {
		name  string
		check func(*testing.T, photoDescriptionFixtureFactory)
	}{
		{"PhotoDescriptionProfileCoverageHasNoRenditionClass", checkPhotoDescriptionProfileCoverageHasNoRenditionClass},
		{"PhotoDescriptionFlow", checkPhotoDescriptionFlow},
		{"PhotoDescriptionPlanDuringPreviewPublication", checkPhotoDescriptionPlanDuringPreviewPublication},
		{"PhotoDescriptionJobFailureIsLogged", checkPhotoDescriptionJobFailureIsLogged},
		{"PhotoDescriptionBackfillLoopAdmitsAndStops", checkPhotoDescriptionBackfillLoopAdmitsAndStops},
		{"PhotoDescriptionStartRefusesHiddenPhotoBeforeSavingConsent", checkPhotoDescriptionStartRefusesHiddenPhotoBeforeSavingConsent},
		{"PhotoDescriptionAutomaticAndExplicitRequestsShareOneProviderCall", checkPhotoDescriptionAutomaticAndExplicitRequestsShareOneProviderCall},
		{"PhotoDescriptionHiddenAtPublishRetriesOnceVisible", checkPhotoDescriptionHiddenAtPublishRetriesOnceVisible},
		{"PhotoDescriptionLimitUsesFinalUpload", checkPhotoDescriptionLimitUsesFinalUpload},
		{"PhotoFaceDetectionProfilesPlanAndFirstReadyTarget", checkPhotoFaceDetectionProfilesPlanAndFirstReadyTarget},
		{"PhotoFaceDetectionFlow", checkPhotoFaceDetectionFlow},
		{"PhotoFaceDetectionPublicationFailureKeepsWorkerRunning", checkPhotoFaceDetectionPublicationFailureKeepsWorkerRunning},
		{"PhotoFaceDetectionAuditRefusesEgress", checkPhotoFaceDetectionAuditRefusesEgress},
		{"ImageEmbeddingRuntimePreviewValidation", checkImageEmbeddingRuntimePreviewValidation},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			scenario.check(t, postgresPhotoDescriptionFixture)
		})
	}
}

func TestVectorIndexWorkersPostgres(t *testing.T) {
	t.Parallel()
	t.Run("EmbeddingSemanticSearchAfterSecondEndpointMove", func(t *testing.T) {
		t.Parallel()
		checkEmbeddingSemanticSearchAfterSecondEndpointMove(t, postgresPublicationFixture)
	})
	t.Run("EmbeddingUpgradeRetainsLocalSimilarityAfterConsentRevocation", func(t *testing.T) {
		t.Parallel()
		checkEmbeddingUpgradeRetainsLocalSimilarityAfterConsentRevocation(t, postgresPublicationFixture)
	})
	t.Run("ProcessingServiceCompletesImageEmbedding", func(t *testing.T) {
		t.Parallel()
		checkProcessingServiceCompletesImageEmbedding(t, postgresPhotoDescriptionFixture)
	})
	t.Run("VectorIndexRestoresRetainedVectors", func(t *testing.T) {
		t.Parallel()
		checkVectorIndexRestoresRetainedVectors(t, postgresPublicationFixture)
	})
	t.Run("ProcessingServiceCompletesEmbeddingAfterWorkerStops", func(t *testing.T) {
		t.Parallel()
		checkProcessingServiceCompletesEmbeddingAfterWorkerStops(t, postgresPublicationFixture)
	})
	t.Run("VectorIndexFailedReadReleasesBuildClaim", func(t *testing.T) {
		t.Parallel()
		checkVectorIndexFailedReadReleasesBuildClaim(t, postgresPublicationFixture)
	})
	t.Run("VectorIndexWorkerRetiresTrashedSource", func(t *testing.T) {
		t.Parallel()
		checkVectorIndexWorkerRetiresTrashedSource(t, postgresPublicationFixture)
	})
	t.Run("VectorIndexMaintenanceCanRunDuringPayloadRead", func(t *testing.T) {
		t.Parallel()
		checkVectorIndexMaintenanceCanRunDuringPayloadRead(t, postgresPublicationFixture)
	})
	t.Run("VectorIndexRebuildAndRestoreRecoverDeletedPostgresVectors", func(t *testing.T) {
		t.Parallel()
		checkVectorIndexRebuildAndRestoreRecoverDeletedPostgresVectors(t)
	})
}

func checkVectorIndexRebuildAndRestoreRecoverDeletedPostgresVectors(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	setupDB, cfg, connection := pgstoretest.NewDatabase(t)
	catalog, err := store.OpenPostgres(ctx, connection, cfg, t.TempDir())
	require.NoError(t, err)
	fixture, _, embedding, _ := embeddingWorkerWithFixture(t, func(tb testing.TB) publicationFixture {
		tb.Helper()
		return publicationFixtureWithStore(tb, tb.TempDir(), catalog)
	}, document.EmbeddingInputOriginalFile)

	count, err := embedding.ScanOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(ctx)
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	space := spaces[0]
	source, err := fixture.catalog.CaptureVectorIndexSource(ctx, space)
	require.NoError(t, err)
	require.Len(t, source.Members, 1)
	member := source.Members[0]
	payload, err := fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
	require.NoError(t, err)
	set, _, err := document.DecodeVectorSetV1(payload, document.VectorBounds{MaxRows: 100_000, MaxDimension: 1_048_576, MaxBytes: len(payload)})
	require.NoError(t, err)

	indexer, err := NewIndexWorker(IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "pg-recovery-index",
		BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	require.NoError(t, err)

	first, err := indexer.Rebuild(ctx, space)
	require.NoError(t, err)

	// 1. Delete all rows from the active generation's pgvector chunk table while
	// leaving catalog heads and stamps unchanged.
	var chunksTable string
	require.NoError(t, setupDB.QueryRowContext(ctx,
		`SELECT 'documents_vectors.vector_store_chunks_g' || id FROM documents.vector_store_generations WHERE gen_key=$1`,
		first.ID).Scan(&chunksTable))
	_, err = setupDB.ExecContext(ctx, `DELETE FROM `+chunksTable)
	require.NoError(t, err)
	recovered, err := indexer.Rebuild(ctx, space)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, recovered.ID, "Rebuild must replace a PostgreSQL generation whose chunk rows disappeared")
	lease, err := indexer.Acquire(ctx, space, "pg-after-rebuild")
	require.NoError(t, err)
	hits, err := lease.Search(ctx, set.Vectors[0], 1)
	require.NoError(t, err)
	require.NoError(t, lease.Release(ctx))
	require.Len(t, hits, 1)
	require.Equal(t, member.VectorSetID, hits[0].SetID)

	// 2. Drop the active generation's chunk table completely and verify Restore recovers it.
	require.NoError(t, setupDB.QueryRowContext(ctx,
		`SELECT 'documents_vectors.vector_store_chunks_g' || id FROM documents.vector_store_generations WHERE gen_key=$1`,
		recovered.ID).Scan(&chunksTable))
	_, err = setupDB.ExecContext(ctx, "DROP TABLE "+chunksTable)
	require.NoError(t, err)
	report, err := indexer.Restore(ctx)
	require.NoError(t, err)
	require.Len(t, report.Rebuilt, 1)
	require.NotEqual(t, recovered.ID, report.Rebuilt[0].ID, "Restore must replace a PostgreSQL generation whose chunk table was dropped")
	lease, err = indexer.Acquire(ctx, space, "pg-after-restore")
	require.NoError(t, err)
	hits, err = lease.Search(ctx, set.Vectors[0], 1)
	require.NoError(t, err)
	require.NoError(t, lease.Release(ctx))
	require.Len(t, hits, 1)
	require.Equal(t, member.VectorSetID, hits[0].SetID)
}

// TestSearchUnavailableBackendPrecedesConsentPostgres verifies that semantic
// and hybrid searches on a nonempty PostgreSQL vault without pgvector report
// ErrVectorIndexBackendUnavailable even when query consent is missing, while
// lexical search still succeeds and an available backend still enforces
// consent.
func TestSearchUnavailableBackendPrecedesConsentPostgres(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	setup, cfg, connection := pgstoretest.NewDatabase(t)
	_, err := setup.ExecContext(ctx, `DROP SCHEMA IF EXISTS documents_vectors CASCADE; DROP TABLE IF EXISTS documents.vector_store_stamps, documents.vector_store_generations`)
	require.NoError(t, err)
	pgCatalog, err := store.OpenPostgres(ctx, connection, cfg, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pgCatalog.Close()) })

	f := newEmbeddingRecoveryFixture(t)
	f.profile.Embeddings[0].Activation = document.EmbeddingRequired
	availableProvider := newRecoveryProvider(t, f.request.Descriptor)
	availableService := f.service(t, availableProvider.Descriptor(), availableProvider)
	for _, mode := range []string{"semantic", "hybrid"} {
		_, err := availableService.Search(ctx, SearchRequest{
			Profile: "current", Query: "synthetic", Mode: mode, AllLive: &querystore.SearchOptions{},
		})
		require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired,
			"available backend with missing consent must still require consent in %s mode", mode)
	}

	f.catalog = pgCatalog
	receipt, err := f.blobs.WriteDetailedContext(ctx, strings.NewReader("synthetic document text"))
	require.NoError(t, err)
	node, err := pgCatalog.CreateFile(ctx, pgCatalog.RootID(), "note.txt", receipt.Hash, receipt.Size, "text/plain", processingBlobPhysical(t, receipt))
	require.NoError(t, err)
	unavailableProvider := newRecoveryProvider(t, f.request.Descriptor)
	unavailableService := f.service(t, unavailableProvider.Descriptor(), unavailableProvider)
	fence := SourceFence{VaultUID: pgCatalog.VaultID(), ContentVersionIDs: []string{node.CurrentVersionID}}
	for _, mode := range []string{"semantic", "hybrid"} {
		_, err := unavailableService.Search(ctx, SearchRequest{
			Profile: "current", Query: "synthetic", Mode: mode, AllLive: &querystore.SearchOptions{},
		})
		require.ErrorIs(t, err, processingstore.ErrVectorIndexBackendUnavailable,
			"all-live %s search without pgvector must report unavailable backend before asking for consent", mode)
		_, err = unavailableService.Search(ctx, SearchRequest{
			Profile: "current", Query: "synthetic", Mode: mode, Fence: fence,
		})
		require.ErrorIs(t, err, processingstore.ErrVectorIndexBackendUnavailable,
			"fenced %s search without pgvector must report unavailable backend before asking for consent", mode)
	}
	report, err := unavailableService.Search(ctx, SearchRequest{
		Profile: "current", Query: "synthetic", Mode: "lexical", AllLive: &querystore.SearchOptions{},
	})
	require.NoError(t, err, "lexical search must stay independent of pgvector availability")
	require.Equal(t, "lexical", string(report.ActualMode))
	require.Zero(t, unavailableProvider.calls.Load())
}

func TestHybridSearcherPostgres(t *testing.T) {
	t.Parallel()
	checkHybridSearcherUsesRealStoreBindingAuthority(t, postgresPublicationFixture)
}

func postgresFaceEmbeddingFixture(t *testing.T, unmatched bool) *faceEmbeddingFixture {
	t.Helper()
	return faceEmbeddingFixtureWithPhoto(t, unmatched, postgresPhotoDescriptionFixture(t))
}

func TestFaceWorkersPostgres(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name  string
		check func(*testing.T, faceEmbeddingFixtureFactory)
	}{
		{"FaceEmbeddingBoxesAndNilResults", checkFaceEmbeddingBoxesAndNilResults},
		{"CaptureVectorIndexSourceRechecksFaces", checkCaptureVectorIndexSourceRechecksFaces},
		{"FaceEmbeddingCompletionStorageError", checkFaceEmbeddingCompletionStorageError},
		{"FaceMatchingInputsRejectTrashedPhoto", checkFaceMatchingInputsRejectTrashedPhoto},
		{"FaceMatchingInputsFenceRepairedPhoto", checkFaceMatchingInputsFenceRepairedPhoto},
		{"FaceProfileKeepsSourceEligibility", checkFaceProfileKeepsSourceEligibility},
		{"FaceSuggestionBatchesPublishThenCatchUp", checkFaceSuggestionBatchesPublishThenCatchUp},
		{"FaceSuggestionLaneCatchesUpAfterMidPassWrite", checkFaceSuggestionLaneCatchesUpAfterMidPassWrite},
		{"FaceSuggestionsPublishDuringImports", checkFaceSuggestionsPublishDuringImports},
		{"FaceMissingPreviewDoesNotBlockOtherPhotos", checkFaceMissingPreviewDoesNotBlockOtherPhotos},
		{"FacePeopleRankingPrecedesPagingAndKeepsNamesakes", checkFacePeopleRankingPrecedesPagingAndKeepsNamesakes},
		{"FacePeopleRankingObeysHiddenScope", checkFacePeopleRankingObeysHiddenScope},
		{"FacePickerPayloadScopeAndIndexFreshness", checkFacePickerPayloadScopeAndIndexFreshness},
		{"VisibleFaceSuggestionUsesVisibleNamedEvidence", checkVisibleFaceSuggestionUsesVisibleNamedEvidence},
		{"VisibleUnnamedGroupSurvivesHiddenMatch", checkVisibleUnnamedGroupSurvivesHiddenMatch},
		{"FaceSetupDisclosesScopeAndRequiresCurrentConsent", checkFaceSetupDisclosesScopeAndRequiresCurrentConsent},
		{"FaceRankingContinuationRejectsChangedCentroids", checkFaceRankingContinuationRejectsChangedCentroids},
		{"FaceSuggestionSurvivesOtherPersonRejectionWithHiddenLocked", checkFaceSuggestionSurvivesOtherPersonRejectionWithHiddenLocked},
		{"FaceWorkerAbandonsDisappearedSource", checkFaceWorkerAbandonsDisappearedSource},
		{"HealthyFacesSurviveUnavailableVectorPayload", checkHealthyFacesSurviveUnavailableVectorPayload},
		{"ExactGroupRejectionAllowsLargerNamedGroup", checkExactGroupRejectionAllowsLargerNamedGroup},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			scenario.check(t, postgresFaceEmbeddingFixture)
		})
	}
}

func TestMediaWorkflowsPostgres(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name  string
		check func(*testing.T, publicationFixtureFactory)
	}{
		{"MediaAcquisitionPlanBindsCurrentPolicyPrincipalIncarnationAndExpiry", checkMediaAcquisitionPlanBindsCurrentPolicyPrincipalIncarnationAndExpiry},
		{"RemoteRecordingReplaysBeforeOriginAdmission", checkRemoteRecordingReplaysBeforeOriginAdmission},
		{"RemoteRecordingManualReference", checkRemoteRecordingManualReference},
		{"RegisteredCapOriginSubmission", checkRegisteredCapOriginSubmission},
		{"RemoteRecordingManualImport", checkRemoteRecordingManualImport},
		{"RemoteRecordingManualIsolation", checkRemoteRecordingManualIsolation},
		{"RemoteRecordingManualStatus", checkRemoteRecordingManualStatus},
		{"RemoteRecordingEqualBytesKeepTranscriptBindingsBySource", checkRemoteRecordingEqualBytesKeepTranscriptBindingsBySource},
		{"MediaTranscriptMismatchedContentVersionReturnsStaleWithoutText", checkMediaTranscriptMismatchedContentVersionReturnsStaleWithoutText},
		{"MediaTranscriptFollowsCoverageAndTheCurrentFile", checkMediaTranscriptFollowsCoverageAndTheCurrentFile},
		{"MediaTranscriptGeneratedBuildHasNoSuppliedInput", checkMediaTranscriptGeneratedBuildHasNoSuppliedInput},
		{"MediaTranscriptSharedRecordingKeepsForeignCaptionOut", checkMediaTranscriptSharedRecordingKeepsForeignCaptionOut},
		{"MediaSearchSelectsCoveringBuildBeforeLimits", checkMediaSearchSelectsCoveringBuildBeforeLimits},
		{"MediaSearchKeepsHealthyMatchesDuringSourceChanges", checkMediaSearchKeepsHealthyMatchesDuringSourceChanges},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			scenario.check(t, postgresPublicationFixture)
		})
	}
}
