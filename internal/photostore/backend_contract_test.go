package photostore_test

import (
	"go.kenn.io/docbank/internal/storetest"
	"testing"
)

// backendSuites is the executable evidence inventory of this area, not a
// production capability switch. Each scenario runs once on each selected
// backend. Backend-specific cases keep their own fixtures; a copied catalog
// never qualifies its producer.
var backendSuites = []storetest.BackendSuite{
	{Name: "photo-review", Postgres: "native operations", Scope: "Explicit-selection grouping, keeper and representative decisions, best-shot responses and undo; query browsing and people curation remain separate.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoStackTimeRules", SQLite: func(t *testing.T) { t.Helper(); checkPhotoStackTimeRules(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoStackTimeRules(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoStackCameraSerialMatching", SQLite: func(t *testing.T) { t.Helper(); checkPhotoStackCameraSerialMatching(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoStackCameraSerialMatching(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoStackDecisionAfterSidecarPublication", SQLite: func(t *testing.T) { t.Helper(); checkPhotoStackDecisionAfterSidecarPublication(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoStackDecisionAfterSidecarPublication(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoStackRejectsStaleMembershipAndTargetsWithoutWrites", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoStackRejectsStaleMembershipAndTargetsWithoutWrites(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoStackRejectsStaleMembershipAndTargetsWithoutWrites(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoStackAutomaticDecisionsPreserveCompanionFlags", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoStackAutomaticDecisionsPreserveCompanionFlags(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoStackAutomaticDecisionsPreserveCompanionFlags(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoRepresentativeDecisionKeepsDefaultSettings", SQLite: func(t *testing.T) { t.Helper(); checkPhotoRepresentativeDecisionKeepsDefaultSettings(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoRepresentativeDecisionKeepsDefaultSettings(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoStackDecisionsRefuseStaleMetadata", SQLite: func(t *testing.T) { t.Helper(); checkPhotoStackDecisionsRefuseStaleMetadata(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoStackDecisionsRefuseStaleMetadata(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBestShotsDecisions", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBestShotsDecisions(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBestShotsDecisions(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoBestShotsReadsAndStaleOffers", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBestShotsReadsAndStaleOffers(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBestShotsReadsAndStaleOffers(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBestShotsFailedEnrichmentPublishesNothing", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBestShotsFailedEnrichmentPublishesNothing(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBestShotsFailedEnrichmentPublishesNothing(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBestShotsConfirmedWinner", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBestShotsConfirmedWinner(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBestShotsConfirmedWinner(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoReviewRepresentatives", SQLite: func(t *testing.T) { t.Helper(); checkPhotoReviewRepresentatives(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoReviewRepresentatives(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoReviewHidden", SQLite: func(t *testing.T) { t.Helper(); checkPhotoReviewHidden(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoReviewHidden(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoReviewRollback", SQLite: nil, Postgres: checkPhotoReviewRollbackPostgres},
		{Name: "PhotoReviewSnapshot", SQLite: nil, Postgres: checkPhotoReviewSnapshotPostgres},
		{Name: "PhotoReviewRetainedVectors", SQLite: nil, Postgres: checkPhotoReviewRetainedVectorsPostgres},
	}},
	{Name: "photo-albums", Postgres: "native operations", Scope: "Album lifecycle, explicit membership and cover summaries. Structured query membership uses photo-browse. Create an album from a structured frozen selection through photo-snapshots.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoSetLifecycle", SQLite: func(t *testing.T) { t.Helper(); checkPhotoSetLifecycle(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoSetLifecycle(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoSetCovers", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			s, _, _ := photoSetCoverScenario(t, storetest.NewPostgresQueryStore)
			storetest.CheckRetentionMetadata(t, s)
		}},
		{Name: "PhotoHiddenCoverAndPromoteAuthorization", SQLite: func(t *testing.T) { t.Helper(); checkPhotoHiddenCoverAndPromoteAuthorization(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoHiddenCoverAndPromoteAuthorization(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoSetReceiptsAndOrdering", SQLite: func(t *testing.T) { t.Helper(); checkPhotoSetReceiptsAndOrdering(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoSetReceiptsAndOrdering(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoSetHiddenSummaries", SQLite: func(t *testing.T) { t.Helper(); checkPhotoSetHiddenSummaries(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoSetHiddenSummaries(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoSetSnapshots", SQLite: nil, Postgres: checkPhotoSetSnapshotsPostgres},
		{Name: "PhotoSetRollback", SQLite: nil, Postgres: checkPhotoSetRollbackPostgres},
	}},
	{Name: "photo-quality-hidden", Postgres: "native operations", Scope: "Quality publication, hidden sessions and photo settings; excludes query browsing and people curation.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoQualityLifecycle", SQLite: func(t *testing.T) { t.Helper(); checkPhotoQualityLifecycle(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoQualityLifecycle(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoQualityDetectedInputs", SQLite: func(t *testing.T) { t.Helper(); checkPhotoQualityDetectedInputs(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoQualityDetectedInputs(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoHiddenLifecycle", SQLite: nil, Postgres: checkPhotoHiddenLifecyclePostgres},
		{Name: "PhotoSettingsRecomputeInheritedAssets", SQLite: func(t *testing.T) { t.Helper(); checkPhotoSettingsRecomputeInheritedAssets(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoSettingsRecomputeInheritedAssets(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoQualityRetainedDismissal", SQLite: nil, Postgres: checkPhotoQualityRetainedDismissalPostgres},
		{Name: "PhotoQualityHiddenSnapshots", SQLite: nil, Postgres: checkPhotoQualityHiddenSnapshotsPostgres},
		{Name: "PhotoQualityHiddenRollback", SQLite: nil, Postgres: checkPhotoQualityHiddenRollbackPostgres},
		{Name: "PhotoQualityDisplayAndPublicationFence", SQLite: func(t *testing.T) { t.Helper(); checkPhotoQualityDisplayAndPublicationFence(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoQualityDisplayAndPublicationFence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoHiddenPasscodeNormalization", SQLite: func(t *testing.T) { t.Helper(); checkPhotoHiddenPasscodeNormalization(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoHiddenPasscodeNormalization(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoHiddenRestorePreservesHidden", SQLite: func(t *testing.T) { t.Helper(); checkPhotoHiddenRestorePreservesHidden(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoHiddenRestorePreservesHidden(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoHiddenVisibilityChangeID", SQLite: func(t *testing.T) { t.Helper(); checkPhotoHiddenVisibilityChangeID(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoHiddenVisibilityChangeID(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoHiddenDisableRecordsEveryAsset", SQLite: func(t *testing.T) { t.Helper(); checkPhotoHiddenDisableRecordsEveryAsset(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoHiddenDisableRecordsEveryAsset(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoHiddenMutationGate", SQLite: func(t *testing.T) { t.Helper(); checkPhotoHiddenMutationGate(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoHiddenMutationGate(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoHiddenUnlockLifetimeOverride", SQLite: func(t *testing.T) { t.Helper(); checkPhotoHiddenUnlockLifetimeOverride(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoHiddenUnlockLifetimeOverride(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "photo-analysis", Postgres: "native operations", Scope: "Description and face-detection jobs and suggestion responses; excludes provider network calls and people curation.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoFaceDetectionJob", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDetectionJob(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoFaceDetectionJob(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoAnalysisTargetPlan", SQLite: func(t *testing.T) { t.Helper(); checkPhotoAnalysisTargetPlan(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoAnalysisTargetPlan(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoAnalysisPublicationRollback", SQLite: nil, Postgres: checkPhotoAnalysisPublicationRollbackPostgres},
		{Name: "PhotoSuggestionResponseRollback", SQLite: nil, Postgres: checkPhotoSuggestionResponseRollbackPostgres},
		{Name: "PhotoFaceDetectionStableOverlap", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDetectionStableOverlap(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDetectionStableOverlap(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDetectionProtectsCandidatesAndUndoReceipts", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDetectionProtectsCandidatesAndUndoReceipts(t, false) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoFaceDetectionProtectsCandidatesAndUndoReceipts(t, true) }},
		{Name: "PhotoDescriptionTargetsRespectActiveTaskScope", SQLite: func(t *testing.T) { t.Helper(); checkPhotoDescriptionTargetsRespectActiveTaskScope(t, false) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoDescriptionTargetsRespectActiveTaskScope(t, true) }},

		{Name: "PhotoSuggestionAcceptsSelectedFieldsAndDismissesTheRest", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoSuggestionAcceptsSelectedFieldsAndDismissesTheRest(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoSuggestionAcceptsSelectedFieldsAndDismissesTheRest(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoSuggestionResponseChecksTheAssetItWasReviewedUnder", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoSuggestionResponseChecksTheAssetItWasReviewedUnder(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoSuggestionResponseChecksTheAssetItWasReviewedUnder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoSuggestionOffersNothingTheOwnerAlreadyHas", SQLite: func(t *testing.T) { t.Helper(); checkPhotoSuggestionOffersNothingTheOwnerAlreadyHas(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoSuggestionOffersNothingTheOwnerAlreadyHas(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoDescriptionJobPublishesOneSuggestionAndSettles", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionJobPublishesOneSuggestionAndSettles(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionJobPublishesOneSuggestionAndSettles(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoDescriptionTargetsReadsOnePageInOrder", SQLite: func(t *testing.T) { t.Helper(); checkPhotoDescriptionTargetsReadsOnePageInOrder(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionTargetsReadsOnePageInOrder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoDescriptionExpiredGrantOverlappedByRenewalPublishesNothing", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionExpiredGrantOverlappedByRenewalPublishesNothing(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionExpiredGrantOverlappedByRenewalPublishesNothing(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoDescriptionWaitersKeepTheirOwnDismissalRule", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionWaitersKeepTheirOwnDismissalRule(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionWaitersKeepTheirOwnDismissalRule(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoDescriptionLeaseExpiryRetriesInsteadOfQuarantining", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionLeaseExpiryRetriesInsteadOfQuarantining(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionLeaseExpiryRetriesInsteadOfQuarantining(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoRotationResponses", SQLite: func(t *testing.T) { t.Helper(); checkPhotoRotationResponses(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoRotationResponses(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoRotationResetsOnRepublish", SQLite: func(t *testing.T) { t.Helper(); checkPhotoRotationResetsOnRepublish(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoRotationResetsOnRepublish(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoRotationResponseRequiresCurrentProposal", SQLite: func(t *testing.T) { t.Helper(); checkPhotoRotationResponseRequiresCurrentProposal(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoRotationResponseRequiresCurrentProposal(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoDescriptionExplicitRefreshKeepsTextDecisions", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionExplicitRefreshKeepsTextDecisions(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionExplicitRefreshKeepsTextDecisions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDetectionCapacityRollback", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDetectionCapacityRollback(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDetectionCapacityRollback(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "photo-checkout", Postgres: "native operations", Scope: "Checkout selection, publication, observation, commit-back and retirement; excludes public vault opening and filesystem workers.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoCheckoutCommitAndRebind", SQLite: func(t *testing.T) { t.Helper(); checkPhotoCheckoutCommitAndRebind(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoCheckoutCommitAndRebind(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoCheckoutAlbumSelection", SQLite: nil, Postgres: checkPhotoCheckoutAlbumSelectionPostgres},
		{Name: "PhotoCheckoutPublicationRecovery", SQLite: nil, Postgres: checkPhotoCheckoutPublicationRecoveryPostgres},
		{Name: "PhotoCheckoutCommitRollback", SQLite: nil, Postgres: checkPhotoCheckoutCommitRollbackPostgres},
		{Name: "PhotoCheckoutCommitSnapshot", SQLite: nil, Postgres: checkPhotoCheckoutCommitSnapshotPostgres},
		{Name: "PhotoCheckoutObservationBatches", SQLite: nil, Postgres: checkPhotoCheckoutObservationBatchesPostgres},
		{Name: "PreserveUncertainPhotoCheckoutHoldsSurvivesClearedPublication", SQLite: func(t *testing.T) {
			t.Helper()
			checkPreserveUncertainPhotoCheckoutHoldsSurvivesClearedPublication(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPreserveUncertainPhotoCheckoutHoldsSurvivesClearedPublication(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutCreateValidation", SQLite: func(t *testing.T) { t.Helper(); checkPhotoCheckoutCreateValidation(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoCheckoutCreateValidation(t, storetest.NewPostgresQueryStore) }},

		{Name: "PhotoCheckoutStatusTracksOperationAcrossPauseAndFinish", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutStatusTracksOperationAcrossPauseAndFinish(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutStatusTracksOperationAcrossPauseAndFinish(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutConflictsAndEntryPaths", SQLite: func(t *testing.T) { t.Helper(); checkPhotoCheckoutConflictsAndEntryPaths(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutConflictsAndEntryPaths(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutPreservesNodeBasenameWithoutProvenance", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutPreservesNodeBasenameWithoutProvenance(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutPreservesNodeBasenameWithoutProvenance(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutSkipsNamesTooLongForTheDestination", SQLite: func(t *testing.T) { t.Helper(); checkPhotoCheckoutSkipsNamesTooLongForTheDestination(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutSkipsNamesTooLongForTheDestination(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutNamesURLImportsByDocument", SQLite: func(t *testing.T) { t.Helper(); checkPhotoCheckoutNamesURLImportsByDocument(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutNamesURLImportsByDocument(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutEntryRequiresFrozenEligibleSource", SQLite: func(t *testing.T) { t.Helper(); checkPhotoCheckoutEntryRequiresFrozenEligibleSource(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutEntryRequiresFrozenEligibleSource(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutRetireAfterAuditActivation", SQLite: func(t *testing.T) { t.Helper(); checkPhotoCheckoutRetireAfterAuditActivation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutRetireAfterAuditActivation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutYearFolderUsesTimelineDay", SQLite: func(t *testing.T) { t.Helper(); checkPhotoCheckoutYearFolderUsesTimelineDay(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutYearFolderUsesTimelineDay(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutCreationRejectsSelectionPurgedBeforeCommit", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutCreationRejectsSelectionPurgedBeforeCommit(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutCreationRejectsSelectionPurgedBeforeCommit(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutSkipsDuplicateNamesWithBoundedDetails", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutSkipsDuplicateNamesWithBoundedDetails(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutSkipsDuplicateNamesWithBoundedDetails(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoCheckoutScanOrCommitRequiresReservation", SQLite: func(t *testing.T) { t.Helper(); checkPhotoCheckoutScanOrCommitRequiresReservation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoCheckoutScanOrCommitRequiresReservation(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "photo-import", Postgres: "native operations", Scope: "Grouped RAW/JPEG/sidecar ingestion, source replay, explicit pairing, decisions carried to a joining file, browser continuation and import progress; excludes authored editing and XMP publication.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoJoiningFileFillsOnlyMissingDecisions", SQLite: func(t *testing.T) { t.Helper(); checkPhotoJoiningFileFillsOnlyMissingDecisions(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoJoiningFileFillsOnlyMissingDecisions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BrowserPhotoRecovery", SQLite: func(t *testing.T) { t.Helper(); checkBrowserPhotoRecovery(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkBrowserPhotoRecovery(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoImportRollback", SQLite: nil, Postgres: checkPhotoImportRollbackPostgres},
		{Name: "PhotoImportAcceptedSidecar", SQLite: nil, Postgres: checkPhotoImportAcceptedSidecarPostgres},
		{Name: "PhotoImportEmbeddedObservation", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportEmbeddedObservation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportEmbeddedObservation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "OrdinaryPhotoMediaEnrollment", SQLite: func(t *testing.T) { t.Helper(); checkOrdinaryPhotoMediaEnrollment(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkOrdinaryPhotoMediaEnrollment(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoImportLateSidecarUpdatesLockedHiddenAsset", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportLateSidecarUpdatesLockedHiddenAsset(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportLateSidecarUpdatesLockedHiddenAsset(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportAtomicGroup", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportAtomicGroup(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoImportAtomicGroup(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoImportQualifiedSidecarTargets", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportQualifiedSidecarTargets(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportQualifiedSidecarTargets(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportSeparatePhotosAreReported", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportSeparatePhotosAreReported(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportSeparatePhotosAreReported(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportMultipleRAWsImportAlone", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportMultipleRAWsImportAlone(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportMultipleRAWsImportAlone(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportLoneSidecarWaitsForItsImage", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportLoneSidecarWaitsForItsImage(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportLoneSidecarWaitsForItsImage(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportOperatorPairedRAWsAreSettled", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportOperatorPairedRAWsAreSettled(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportOperatorPairedRAWsAreSettled(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportDedupObservation", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportDedupObservation(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoImportDedupObservation(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoImportReusesOrdinaryRAWInAnotherFolder", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportReusesOrdinaryRAWInAnotherFolder(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportReusesOrdinaryRAWInAnotherFolder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportEditedSourceBecomesNewVersion", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportEditedSourceBecomesNewVersion(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportEditedSourceBecomesNewVersion(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportReusedMemoryCardPreservesDistinctPhotos", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoImportReusedMemoryCardPreservesDistinctPhotos(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportReusedMemoryCardPreservesDistinctPhotos(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportCreateOnlyPreservesGroupContent", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportCreateOnlyPreservesGroupContent(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportCreateOnlyPreservesGroupContent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportEditedSourceLeavesSharedNodeAlone", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportEditedSourceLeavesSharedNodeAlone(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportEditedSourceLeavesSharedNodeAlone(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportUnchangedSourceKeepsEdit", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportUnchangedSourceKeepsEdit(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportUnchangedSourceKeepsEdit(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportSourceChangedBackInstalls", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportSourceChangedBackInstalls(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportSourceChangedBackInstalls(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportDuplicateRawNextToSeparateJPEGIsReported", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoImportDuplicateRawNextToSeparateJPEGIsReported(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportDuplicateRawNextToSeparateJPEGIsReported(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportVideoWithSameNameJPEG", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportVideoWithSameNameJPEG(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportVideoWithSameNameJPEG(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportSidecarDedupStaysWithinSourceGroup", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportSidecarDedupStaysWithinSourceGroup(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportSidecarDedupStaysWithinSourceGroup(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoSidecarImageTarget", SQLite: func(t *testing.T) { t.Helper(); checkPhotoSidecarImageTarget(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoSidecarImageTarget(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoImportNodeStates", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportNodeStates(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoImportNodeStates(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoImportVersionStates", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportVersionStates(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoImportVersionStates(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoImportOperationLifecycle", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportOperationLifecycle(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoImportOperationLifecycle(t, storetest.NewPostgresQueryStore) }},
		{Name: "FinalizeLocalOperationSettlesCancelRace", SQLite: func(t *testing.T) { t.Helper(); checkFinalizeLocalOperationSettlesCancelRace(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkFinalizeLocalOperationSettlesCancelRace(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportRefusesAuditedVault", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportRefusesAuditedVault(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportRefusesAuditedVault(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportDestinationCreatesAndReusesPath", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportDestinationCreatesAndReusesPath(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportDestinationCreatesAndReusesPath(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportDestinationRollsBackOnInvalidComponent", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoImportDestinationRollsBackOnInvalidComponent(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportDestinationRollsBackOnInvalidComponent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoImportDestinationRejectsAuditedVault", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportDestinationRejectsAuditedVault(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoImportDestinationRejectsAuditedVault(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PreparePhotoImportDestination", SQLite: func(t *testing.T) { t.Helper(); checkPreparePhotoImportDestination(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPreparePhotoImportDestination(t, storetest.NewPostgresQueryStore) }},
		{Name: "BrowserPhotoDirectoryContinuation", SQLite: func(t *testing.T) { t.Helper(); checkBrowserPhotoDirectoryContinuation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBrowserPhotoDirectoryContinuation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BrowserPhotoSizeCandidates", SQLite: func(t *testing.T) { t.Helper(); checkBrowserPhotoSizeCandidates(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkBrowserPhotoSizeCandidates(t, storetest.NewPostgresQueryStore) }},
	}},
	{Name: "photo-edit", Postgres: "native operations", Scope: "Explicit photo metadata edits, keywords and undo; XMP classification, conflicts and sidecar publication. Excludes ranked photo selection and people curation.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoXMPEmbeddedSourceClaim", SQLite: func(t *testing.T) { t.Helper(); checkPhotoXMPEmbeddedSourceClaim(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoXMPEmbeddedSourceClaim(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoEditRollback", SQLite: nil, Postgres: checkPhotoEditRollbackPostgres},
		{Name: "PhotoPreparationSnapshot", SQLite: nil, Postgres: checkPhotoPreparationSnapshotPostgres},
		{Name: "PhotoEditRetainedSuggestions", SQLite: nil, Postgres: checkPhotoEditRetainedSuggestionsPostgres},
		{Name: "PhotoXMPPublication", SQLite: func(t *testing.T) { t.Helper(); checkPhotoXMPPublication(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoXMPPublication(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoXMPConflictResolution", SQLite: func(t *testing.T) { t.Helper(); checkPhotoXMPConflictResolution(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoXMPConflictResolution(t, storetest.NewPostgresQueryStore) }},

		{Name: "PhotoAuthoredBatchRotationDeltaPreservesMemberDifferencesAndUndo", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredBatchRotationDeltaPreservesMemberDifferencesAndUndo(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredBatchRotationDeltaPreservesMemberDifferencesAndUndo(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoAuthoredBatchConflictsAndAtomicFailure", SQLite: func(t *testing.T) { t.Helper(); checkPhotoAuthoredBatchConflictsAndAtomicFailure(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredBatchConflictsAndAtomicFailure(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoAuthoredBatchViewedContent", SQLite: func(t *testing.T) { t.Helper(); checkPhotoAuthoredBatchViewedContent(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredBatchViewedContent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoAuthoredBatchRevisionGroups", SQLite: func(t *testing.T) { t.Helper(); checkPhotoAuthoredBatchRevisionGroups(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredBatchRevisionGroups(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoKeywordEditNoop", SQLite: func(t *testing.T) { t.Helper(); checkPhotoKeywordEditNoop(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoKeywordEditNoop(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoKeywordUndo", SQLite: func(t *testing.T) { t.Helper(); checkPhotoKeywordUndo(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoKeywordUndo(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoAuthoredInitialDecisionUndoRestoresConfirmation", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredInitialDecisionUndoRestoresConfirmation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredInitialDecisionUndoRestoresConfirmation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoAuthoredBatchTargetChecksFollowRequestOrder", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredBatchTargetChecksFollowRequestOrder(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredBatchTargetChecksFollowRequestOrder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoAuthoredBatchEditsTargetsAcrossLoadChunks", SQLite: func(t *testing.T) { t.Helper(); checkPhotoAuthoredBatchEditsTargetsAcrossLoadChunks(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoAuthoredBatchEditsTargetsAcrossLoadChunks(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoXMPTargetCursorVisitsEveryOriginalOnce", SQLite: func(t *testing.T) { t.Helper(); checkPhotoXMPTargetCursorVisitsEveryOriginalOnce(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoXMPTargetCursorVisitsEveryOriginalOnce(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoXMPInvalidation", SQLite: func(t *testing.T) { t.Helper(); checkPhotoXMPInvalidation(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoXMPInvalidation(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoXMPInputEligibilityMatchesTargetRoles", SQLite: func(t *testing.T) { t.Helper(); checkPhotoXMPInputEligibilityMatchesTargetRoles(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoXMPInputEligibilityMatchesTargetRoles(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoXMPURLSidecarPairingAndClaim", SQLite: func(t *testing.T) { t.Helper(); checkPhotoXMPURLSidecarPairingAndClaim(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoXMPURLSidecarPairingAndClaim(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoXMPReceiptLimit", SQLite: func(t *testing.T) { t.Helper(); checkPhotoXMPReceiptLimit(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoXMPReceiptLimit(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoXMPAuditClassification", SQLite: func(t *testing.T) { t.Helper(); checkPhotoXMPAuditClassification(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoXMPAuditClassification(t, storetest.NewPostgresQueryStore) }},
	}},
	{Name: "visual-evidence", Postgres: "native operations", Scope: "Preview publication, exact-version reads, image preparation and retained email PDF evidence; excludes renderer executables and photo/person workflows.", Scenarios: []storetest.BackendScenario{
		{Name: "VisualEvidenceSnapshots", SQLite: nil, Postgres: checkVisualEvidenceSnapshotsPostgres},
		{Name: "VisualPreviewPublicationRollback", SQLite: nil, Postgres: checkVisualPreviewPublicationRollbackPostgres},
		{Name: "PreviewBatchRecipes", SQLite: func(t *testing.T) { t.Helper(); checkPreviewBatchRecipes(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPreviewBatchRecipes(t, storetest.NewPostgresQueryStore) }},
		{Name: "FaceCandidateCatalogReads", SQLite: func(t *testing.T) { t.Helper(); checkFaceCandidateCatalogReads(t, false) }, Postgres: func(t *testing.T) { t.Helper(); checkFaceCandidateCatalogReads(t, true) }},
		{Name: "FaceMemberGridPreviews", SQLite: func(t *testing.T) { t.Helper(); checkFaceMemberGridPreviews(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkFaceMemberGridPreviews(t, storetest.NewPostgresQueryStore) }},
		{Name: "MissingPhotoVisualPreviewTargetsAfter", SQLite: func(t *testing.T) { t.Helper(); checkMissingPhotoVisualPreviewTargetsAfter(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMissingPhotoVisualPreviewTargetsAfter(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VisualPreviewPublicationIsExactVersionAndIdempotent", SQLite: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewPublicationIsExactVersionAndIdempotent(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewPublicationIsExactVersionAndIdempotent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VisualPreviewHeadAdvancesOnFirstRecordingAndHoldsOnRepublication", SQLite: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewHeadAdvancesOnFirstRecordingAndHoldsOnRepublication(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewHeadAdvancesOnFirstRecordingAndHoldsOnRepublication(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VisualPreviewHeadAppearsWhenMissingForRecordedGeneration", SQLite: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewHeadAppearsWhenMissingForRecordedGeneration(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewHeadAppearsWhenMissingForRecordedGeneration(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VisualPreviewTerminalHeadsHoldOnRepublication", SQLite: func(t *testing.T) { t.Helper(); checkVisualPreviewTerminalHeadsHoldOnRepublication(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewTerminalHeadsHoldOnRepublication(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VisualPreviewRecordsDeterministicFailureWithoutBlobAuthority", SQLite: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewRecordsDeterministicFailureWithoutBlobAuthority(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewRecordsDeterministicFailureWithoutBlobAuthority(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VisualPreviewLifecycleFollowsExactContentVersion", SQLite: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewLifecycleFollowsExactContentVersion(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewLifecycleFollowsExactContentVersion(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RefreshCR2Previews", SQLite: func(t *testing.T) { t.Helper(); checkRefreshCR2Previews(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkRefreshCR2Previews(t, storetest.NewPostgresQueryStore) }},
		{Name: "VisualPreviewGenerationByRecipe", SQLite: func(t *testing.T) { t.Helper(); checkVisualPreviewGenerationByRecipe(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewGenerationByRecipe(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VisualPreviewNonActiveRecipesKeepLargeHead", SQLite: func(t *testing.T) { t.Helper(); checkVisualPreviewNonActiveRecipesKeepLargeHead(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkVisualPreviewNonActiveRecipesKeepLargeHead(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingReconciliationRestoresPendingImageGenerationInMixedProfile", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingReconciliationRestoresPendingImageGenerationInMixedProfile(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingReconciliationRestoresPendingImageGenerationInMixedProfile(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingReconciliationPreparesEachImageOnce", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingReconciliationPreparesEachImageOnce(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingReconciliationPreparesEachImageOnce(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailPDFAttachmentNotifiesOnce", SQLite: func(t *testing.T) { t.Helper(); checkEmailPDFAttachmentNotifiesOnce(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailPDFAttachmentNotifiesOnce(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "retained-face-metadata", Postgres: "retained-data validation", Scope: "Validates copied face metadata; does not qualify PostgreSQL detection/publication.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoFaceMetadata", SQLite: nil, Postgres: checkPhotoFaceMetadataPostgres},
	}},
	{Name: "photo-browse", Postgres: "native structured photo pages", Scope: "Structured photo filters including media family, orders, live cursors, facets, display previews, burst pages, album and export selection, and reject preflight and move. Lexical and semantic photo retrieval and PDF facts remain separate. The photo-snapshots suite uses the structured population.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoBrowseStructuredFilterPages", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseStructuredFilterPages(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowseStructuredFilterPages(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowseISOAndAssetPredicates", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseISOAndAssetPredicates(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowseISOAndAssetPredicates(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowseMissingDisplayMediaType", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseMissingDisplayMediaType(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowseMissingDisplayMediaType(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowsePagesPastLongSortKeys", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowsePagesPastLongSortKeys(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowsePagesPastLongSortKeys(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowsePagination", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowsePagination(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBrowsePagination(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoBrowseSnapshotAndCursorBinding", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseSnapshotAndCursorBinding(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowseSnapshotAndCursorBinding(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowseDuplicateScope", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseDuplicateScope(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBrowseDuplicateScope(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoBrowseDuplicateCopies", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseDuplicateCopies(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBrowseDuplicateCopies(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoBrowseDuplicateStacksAndCounts", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseDuplicateStacksAndCounts(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowseDuplicateStacksAndCounts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowseSavedDuplicateScope", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseSavedDuplicateScope(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowseSavedDuplicateScope(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowsePreviewStates", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowsePreviewStates(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBrowsePreviewStates(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoBrowseReadSnapshot", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseReadSnapshot(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBrowseReadSnapshot(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoBrowseLocalCaptureDate", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseLocalCaptureDate(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBrowseLocalCaptureDate(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoBrowseCameraAndLensIgnoreCase", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseCameraAndLensIgnoreCase(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowseCameraAndLensIgnoreCase(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowseContinuationRetainsFirstTotal", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseContinuationRetainsFirstTotal(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowseContinuationRetainsFirstTotal(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowseEligibility", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseEligibility(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBrowseEligibility(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoFacetsCountSharedValuesOnce", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFacetsCountSharedValuesOnce(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFacetsCountSharedValuesOnce(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoPreviewGenerationBinding", SQLite: func(t *testing.T) { t.Helper(); checkPhotoPreviewGenerationBinding(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoPreviewGenerationBinding(t, storetest.NewPostgresQueryStore) }},
		{Name: "LookupPhotoFlags", SQLite: func(t *testing.T) { t.Helper(); checkLookupPhotoFlags(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkLookupPhotoFlags(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoBrowseDisplayAuthorityAndRotation", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseDisplayAuthorityAndRotation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowseDisplayAuthorityAndRotation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowseCurrentLiveMembers", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseCurrentLiveMembers(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBrowseCurrentLiveMembers(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoImportCaptureTime", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportCaptureTime(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoImportCaptureTime(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoImportDescription", SQLite: func(t *testing.T) { t.Helper(); checkPhotoImportDescription(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoImportDescription(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoBrowsePlacesUndatedPhotosByFileModifiedTime", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowsePlacesUndatedPhotosByFileModifiedTime(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoBrowsePlacesUndatedPhotosByFileModifiedTime(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoStackDescendingTimestampTies", SQLite: func(t *testing.T) { t.Helper(); checkPhotoStackDescendingTimestampTies(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoStackDescendingTimestampTies(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoStackCursorMembershipFrontier", SQLite: func(t *testing.T) { t.Helper(); checkPhotoStackCursorMembershipFrontier(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoStackCursorMembershipFrontier(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoSetSelectionMatchesGroupedAndCollapsedBrowse", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoSetSelectionMatchesGroupedAndCollapsedBrowse(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoSetSelectionMatchesGroupedAndCollapsedBrowse(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoBrowseMediaTypeCursors", SQLite: func(t *testing.T) { t.Helper(); checkPhotoBrowseMediaTypeCursors(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoBrowseMediaTypeCursors(t, storetest.NewPostgresQueryStore) }},
		{Name: "StructuredPhotoExportMembers", SQLite: func(t *testing.T) { t.Helper(); checkStructuredPhotoExportMembers(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkStructuredPhotoExportMembers(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoRejectsMoveGuards", SQLite: func(t *testing.T) { t.Helper(); checkPhotoRejectsMoveGuards(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoRejectsMoveGuards(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoRejectsMoveWaitsForSidecarSync", SQLite: func(t *testing.T) { t.Helper(); checkPhotoRejectsMoveWaitsForSidecarSync(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoRejectsMoveWaitsForSidecarSync(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoRejectsMixedAndUnchanged", SQLite: func(t *testing.T) { t.Helper(); checkPhotoRejectsMixedAndUnchanged(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoRejectsMixedAndUnchanged(t, storetest.NewPostgresQueryStore) }},
	}},
	{Name: "photo-snapshots", Postgres: "native structured photo workspaces", Scope: "Frozen membership and order, current display rows, album creation, saved run receipts, capture-day facets and stale-member checks.", Scenarios: []storetest.BackendScenario{
		{Name: "PhotoSnapshotPageChecksRequestedMembershipAndPreservesFrozenRows", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoSnapshotPageChecksRequestedMembershipAndPreservesFrozenRows(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoSnapshotPageChecksRequestedMembershipAndPreservesFrozenRows(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoSnapshotRunRejectsMemberLeavingLibrary", SQLite: func(t *testing.T) { t.Helper(); checkPhotoSnapshotRunRejectsMemberLeavingLibrary(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoSnapshotRunRejectsMemberLeavingLibrary(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "StructuredPhotoWorkspace", SQLite: func(t *testing.T) { t.Helper(); checkStructuredPhotoWorkspace(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkStructuredPhotoWorkspace(t, storetest.NewPostgresQueryStore) }},
	}},
}

func TestBackendContractsSQLite(t *testing.T) {
	t.Parallel()
	storetest.RunBackendContracts(t, backendSuites, false)
}

func TestBackendContractsPostgres(t *testing.T) {
	t.Parallel()
	storetest.RunBackendContracts(t, backendSuites, true)
}
