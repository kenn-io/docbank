package processing

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/pgstoretest"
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
			Profile: "current", Query: "synthetic", Mode: mode, AllLive: &store.SearchOptions{},
		})
		require.ErrorIs(t, err, store.ErrProcessingConsentRequired,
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
			Profile: "current", Query: "synthetic", Mode: mode, AllLive: &store.SearchOptions{},
		})
		require.ErrorIs(t, err, store.ErrVectorIndexBackendUnavailable,
			"all-live %s search without pgvector must report unavailable backend before asking for consent", mode)
		_, err = unavailableService.Search(ctx, SearchRequest{
			Profile: "current", Query: "synthetic", Mode: mode, Fence: fence,
		})
		require.ErrorIs(t, err, store.ErrVectorIndexBackendUnavailable,
			"fenced %s search without pgvector must report unavailable backend before asking for consent", mode)
	}
	report, err := unavailableService.Search(ctx, SearchRequest{
		Profile: "current", Query: "synthetic", Mode: "lexical", AllLive: &store.SearchOptions{},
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
		{"FaceEmbeddingCompletionStorageError", checkFaceEmbeddingCompletionStorageError},
		{"FaceMatchingInputsRejectTrashedPhoto", checkFaceMatchingInputsRejectTrashedPhoto},
		{"FaceProfileKeepsSourceEligibility", checkFaceProfileKeepsSourceEligibility},
		{"FaceSuggestionBatchesPublishThenCatchUp", checkFaceSuggestionBatchesPublishThenCatchUp},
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
