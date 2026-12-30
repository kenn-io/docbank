package processingstore_test

import (
	"go.kenn.io/docbank/internal/storetest"
	"testing"
)

// backendSuites is the executable evidence inventory of this area, not a
// production capability switch. Each scenario runs once on each selected
// backend. Backend-specific cases keep their own fixtures; a copied catalog
// never qualifies its producer.
var backendSuites = []storetest.BackendSuite{
	{Name: "vector-index-publication", Postgres: "native operations", Scope: "Original/chunk/image source membership, fenced publication and recovery, reader leases and per-space source memoization; excludes face-member capture; native worker/service completion and reconstruction run in internal/processing.", Scenarios: []storetest.BackendScenario{
		{Name: "VectorIndexSourceCapturesExactEligibleMembership", SQLite: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexSourceCapturesExactEligibleMembership(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexSourceCapturesExactEligibleMembership(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexPublicationFencesMembershipDriftAndKeepsPriorHead", SQLite: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexPublicationFencesMembershipDriftAndKeepsPriorHead(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexPublicationFencesMembershipDriftAndKeepsPriorHead(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexCandidateCanBeRestagedAfterCrashedClaimExpires", SQLite: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexCandidateCanBeRestagedAfterCrashedClaimExpires(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexCandidateCanBeRestagedAfterCrashedClaimExpires(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexChangedMembershipSupersedesLiveBuildClaim", SQLite: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexChangedMembershipSupersedesLiveBuildClaim(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexChangedMembershipSupersedesLiveBuildClaim(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexSourceCaptureMatchesPerMemberRule", SQLite: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexSourceCaptureMatchesPerMemberRule(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			t.Parallel()
			checkVectorIndexSourceCaptureMatchesPerMemberRule(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorReaderAcceptedOwnersAndBookkeeping", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorReaderAcceptedOwnersAndBookkeeping(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorReaderAcceptedOwnersAndBookkeeping(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorReaderMemoTracksNativeWrites", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorReaderMemoTracksNativeWrites(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorReaderMemoTracksNativeWrites(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorReaderMemoReusesUnchangedMembership", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorReaderMemoReusesUnchangedMembership(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorReaderMemoReusesUnchangedMembership(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorReaderMemoTracksPhotoDisplay", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorReaderMemoTracksPhotoDisplay(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorReaderMemoTracksPhotoDisplay(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorReaderMemoTracksRenditionChanges", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorReaderMemoTracksRenditionChanges(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorReaderMemoTracksRenditionChanges(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorReaderMemoUsesConsumerSnapshot", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorReaderMemoUsesConsumerSnapshot(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexReaderLeasePinsPriorGenerationAndExpiresWithFence", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexReaderLeasePinsPriorGenerationAndExpiresWithFence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexReaderLeasePinsPriorGenerationAndExpiresWithFence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexRetirementPreservesReadersUntilLeaseRelease", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexRetirementPreservesReadersUntilLeaseRelease(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexRetirementPreservesReadersUntilLeaseRelease(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorReaderRejectsConcurrentHeadReplacement", SQLite: nil, Postgres: checkVectorReaderRejectsConcurrentHeadReplacementPostgres},
		{Name: "VectorReaderInvalidationRollback", SQLite: nil, Postgres: checkVectorReaderInvalidationRollbackPostgres},
		{Name: "VectorIndexPublicationRollback", SQLite: nil, Postgres: checkVectorIndexPublicationRollbackPostgres},
		{Name: "VectorIndexGenerationSnapshot", SQLite: nil, Postgres: checkVectorIndexGenerationSnapshotPostgres},
		{Name: "VectorIndexViewOrdersEqualScoresByIdentity", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexViewOrdersEqualScoresByIdentity(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexViewOrdersEqualScoresByIdentity(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexUpdatesPublishedGenerationInPlace", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexUpdatesPublishedGenerationInPlace(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexUpdatesPublishedGenerationInPlace(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexRebuildKeepsLeasedGenerationSearchable", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexRebuildKeepsLeasedGenerationSearchable(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexRebuildKeepsLeasedGenerationSearchable(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexConcurrencyAndIsolation", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexConcurrencyAndIsolation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexConcurrencyAndIsolation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexLifecycleConform", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexLifecycleConform(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexLifecycleConform(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexPurgeFencesLeasedReader", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexPurgeFencesLeasedReader(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexPurgeFencesLeasedReader(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexSearchRowsAndSimilarRowsExactPostgres", SQLite: nil, Postgres: checkVectorIndexSearchRowsAndSimilarRowsExactPostgres},
		{Name: "VectorIndexHalfvecOverflowPostgres", SQLite: nil, Postgres: checkVectorIndexHalfvecOverflowPostgres},
		{Name: "VectorIndexBrowseSnapshotConsistency", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexBrowseSnapshotConsistency(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexBrowseSnapshotConsistency(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexPhotoReaderSurvivesReclaim", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexPhotoReaderSurvivesReclaim(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexPhotoReaderSurvivesReclaim(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexIncrementalUpdateReplacesMissingStorage", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexIncrementalUpdateReplacesMissingStorage(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexIncrementalUpdateReplacesMissingStorage(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "VectorIndexResumeRejectsPartialStorageLoss", SQLite: func(t *testing.T) {
			t.Helper()
			checkVectorIndexResumeRejectsPartialStorageLoss(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkVectorIndexResumeRejectsPartialStorageLoss(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DecidePersonCandidatePublishedFaceIndexPostgres", SQLite: nil, Postgres: checkDecidePersonCandidatePublishedFaceIndexPostgres},
		{Name: "VectorIndexOrphanKitReclaimPostgres", SQLite: nil, Postgres: checkVectorIndexOrphanKitReclaimPostgres},
		{Name: "VectorIndexWithoutPgvector", SQLite: nil, Postgres: checkVectorIndexWithoutPgvectorPostgres},
	}},
	{Name: "pages", Postgres: "native operations", Scope: "Native page job replay, claims, cancellation, frames and image publication; excludes rendering processes and recovery.", Scenarios: []storetest.BackendScenario{
		{Name: "PagePublicationRollback", SQLite: nil, Postgres: checkPagePublicationRollbackPostgres},
		{Name: "EmailPageSnapshots", SQLite: nil, Postgres: checkEmailPageSnapshotsPostgres},
		{Name: "PagePublicationFencesClaimsAndPreservesPartialAuthority", SQLite: func(t *testing.T) {
			t.Helper()
			checkPagePublicationFencesClaimsAndPreservesPartialAuthority(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPagePublicationFencesClaimsAndPreservesPartialAuthority(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PageJobRestartCannotPublishAnOldClaim", SQLite: func(t *testing.T) { t.Helper(); checkPageJobRestartCannotPublishAnOldClaim(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPageJobRestartCannotPublishAnOldClaim(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PageJobNewOperationRetriesFailedAndCanceledRequests", SQLite: func(t *testing.T) {
			t.Helper()
			checkPageJobNewOperationRetriesFailedAndCanceledRequests(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPageJobNewOperationRetriesFailedAndCanceledRequests(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PageJobStaleCompletionRetiresClaim", SQLite: func(t *testing.T) { t.Helper(); checkPageJobStaleCompletionRetiresClaim(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPageJobStaleCompletionRetiresClaim(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PageJobStaleCompletionRetiresOnlyItsOwnedClaim", SQLite: func(t *testing.T) { t.Helper(); checkPageJobStaleCompletionRetiresOnlyItsOwnedClaim(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPageJobStaleCompletionRetiresOnlyItsOwnedClaim(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PageJobsConcurrentIdentityLimitsAndSourceFences", SQLite: func(t *testing.T) { t.Helper(); checkPageJobsConcurrentIdentityLimitsAndSourceFences(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPageJobsConcurrentIdentityLimitsAndSourceFences(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "media", Postgres: "native operations", Scope: "Media source retention, input artifacts, occurrence visibility and operation receipts; excludes provider execution.", Scenarios: []storetest.BackendScenario{
		{Name: "MediaConsentAndContinuations", SQLite: func(t *testing.T) { t.Helper(); checkMediaConsentAndContinuations(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkMediaConsentAndContinuations(t, storetest.NewPostgresQueryStore) }},
		{Name: "MediaPublicationRollback", SQLite: nil, Postgres: checkMediaPublicationRollbackPostgres},
		{Name: "MediaSnapshots", SQLite: nil, Postgres: checkMediaSnapshotsPostgres},
		{Name: "MediaRevocationRemovesInputBoundRendition", SQLite: func(t *testing.T) { t.Helper(); checkMediaRevocationRemovesInputBoundRendition(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMediaRevocationRemovesInputBoundRendition(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MediaIdentityConflicts", SQLite: nil, Postgres: checkMediaIdentityConflictsPostgres},
		{Name: "RetainSuppliedMediaReusesCallerRevisionAcrossOperations", SQLite: func(t *testing.T) {
			t.Helper()
			checkRetainSuppliedMediaReusesCallerRevisionAcrossOperations(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRetainSuppliedMediaReusesCallerRevisionAcrossOperations(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ImportMediaInputArtifactRejectsChangedImmutableAuthority", SQLite: func(t *testing.T) {
			t.Helper()
			checkImportMediaInputArtifactRejectsChangedImmutableAuthority(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkImportMediaInputArtifactRejectsChangedImmutableAuthority(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RecordingTrashTakesItsText", SQLite: func(t *testing.T) { t.Helper(); checkRecordingTrashTakesItsText(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRecordingTrashTakesItsText(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SuppliedInputSelectorsFilterKind", SQLite: func(t *testing.T) { t.Helper(); checkSuppliedInputSelectorsFilterKind(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkSuppliedInputSelectorsFilterKind(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MediaSourcesPageSelectsNewestVisibleOccurrences", SQLite: func(t *testing.T) { t.Helper(); checkMediaSourcesPageSelectsNewestVisibleOccurrences(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMediaSourcesPageSelectsNewestVisibleOccurrences(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MediaSourceVersionSelectsTheExactVisibleRevision", SQLite: func(t *testing.T) {
			t.Helper()
			checkMediaSourceVersionSelectsTheExactVisibleRevision(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMediaSourceVersionSelectsTheExactVisibleRevision(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RetainRemoteRecordingMedia", SQLite: func(t *testing.T) { t.Helper(); checkRetainRemoteRecordingMedia(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkRetainRemoteRecordingMedia(t, storetest.NewPostgresQueryStore) }},
		{Name: "MediaRevokeIsPrincipalScopedAndIdempotent", SQLite: func(t *testing.T) { t.Helper(); checkMediaRevokeIsPrincipalScopedAndIdempotent(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMediaRevokeIsPrincipalScopedAndIdempotent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MediaOccurrenceRejectsChangedClaimsAndKeepsOtherPrincipalVisible", SQLite: func(t *testing.T) {
			t.Helper()
			checkMediaOccurrenceRejectsChangedClaimsAndKeepsOtherPrincipalVisible(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMediaOccurrenceRejectsChangedClaimsAndKeepsOtherPrincipalVisible(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MediaOccurrenceConcurrentDeclarationCreatesOneRevision", SQLite: func(t *testing.T) {
			t.Helper()
			checkMediaOccurrenceConcurrentDeclarationCreatesOneRevision(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMediaOccurrenceConcurrentDeclarationCreatesOneRevision(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishMediaSourceVersionBindsOnlyUnboundOccurrences", SQLite: func(t *testing.T) {
			t.Helper()
			checkPublishMediaSourceVersionBindsOnlyUnboundOccurrences(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishMediaSourceVersionBindsOnlyUnboundOccurrences(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MediaOperationReplaysWithoutRepeatingMutation", SQLite: func(t *testing.T) { t.Helper(); checkMediaOperationReplaysWithoutRepeatingMutation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMediaOperationReplaysWithoutRepeatingMutation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MediaOperationConcurrentReplayRunsMutationOnce", SQLite: func(t *testing.T) { t.Helper(); checkMediaOperationConcurrentReplayRunsMutationOnce(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMediaOperationConcurrentReplayRunsMutationOnce(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RemoteRecordingReceiptScopesPrincipalAndVerb", SQLite: func(t *testing.T) { t.Helper(); checkRemoteRecordingReceiptScopesPrincipalAndVerb(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRemoteRecordingReceiptScopesPrincipalAndVerb(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "embeddings", Postgres: "native operations", Scope: "Document embedding catalogs, job claims, consent, reconciliation and publication; includes native image preparation; excludes ranked search.", Scenarios: []storetest.BackendScenario{
		{Name: "WatchedRenditionEmbeddingTargets", SQLite: func(t *testing.T) {
			t.Helper()
			checkLocalTextEmbeddingHeads(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkLocalTextEmbeddingHeads(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingWriteRevision", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingWriteRevision(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkEmbeddingWriteRevision(t, storetest.NewPostgresQueryStore) }},
		{Name: "EmbeddingAttachmentPurgeLeavesDirectBindingPublishable", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingAttachmentPurgeLeavesDirectBindingPublishable(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingAttachmentPurgeLeavesDirectBindingPublishable(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingPurgeFencesWorkBeforeStaging", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingPurgeFencesWorkBeforeStaging(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingPurgeFencesWorkBeforeStaging(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingPurgeFencesUnstagedChunkBindings", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingPurgeFencesUnstagedChunkBindings(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingPurgeFencesUnstagedChunkBindings(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingHistoricalRenditionPurgePreservesCurrentBinding", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingHistoricalRenditionPurgePreservesCurrentBinding(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingHistoricalRenditionPurgePreservesCurrentBinding(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingHistoricalPurgeRemovesPendingChunkJobs", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingHistoricalPurgeRemovesPendingChunkJobs(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingHistoricalPurgeRemovesPendingChunkJobs(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingCatalogHeadsAndFailuresAreProfileScoped", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingCatalogHeadsAndFailuresAreProfileScoped(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingCatalogHeadsAndFailuresAreProfileScoped(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingLegacyProfilesReuseOnlyMatchingProducer", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingLegacyProfilesReuseOnlyMatchingProducer(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingLegacyProfilesReuseOnlyMatchingProducer(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingPublication", SQLite: nil, Postgres: checkEmbeddingPublicationPostgres},
		{Name: "ImageEmbeddingPublication", SQLite: nil, Postgres: checkImageEmbeddingPublicationPostgres},
		{Name: "EmbeddingCoverageSnapshot", SQLite: nil, Postgres: checkEmbeddingCoverageSnapshotPostgres},
		{Name: "ProcessingCoverageReportsRebuildWhilePreviousGenerationServes", SQLite: func(t *testing.T) {
			t.Helper()
			checkProcessingCoverageReportsRebuildWhilePreviousGenerationServes(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkProcessingCoverageReportsRebuildWhilePreviousGenerationServes(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ProcessingCoverageEmbeddingReplacementKeepsServingHead", SQLite: func(t *testing.T) {
			t.Helper()
			checkProcessingCoverageEmbeddingReplacementKeepsServingHead(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkProcessingCoverageEmbeddingReplacementKeepsServingHead(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ProcessingCoverageSharedBuildKeepsVersionStates", SQLite: func(t *testing.T) { t.Helper(); checkProcessingCoverageSharedBuildKeepsVersionStates(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkProcessingCoverageSharedBuildKeepsVersionStates(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingCatalogDeduplicatesExactSetsButFencesAttachmentContext", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingCatalogDeduplicatesExactSetsButFencesAttachmentContext(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingCatalogDeduplicatesExactSetsButFencesAttachmentContext(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingCatalogLeasedStageAndPublishAreAtomicallyFenced", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingCatalogLeasedStageAndPublishAreAtomicallyFenced(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingCatalogLeasedStageAndPublishAreAtomicallyFenced(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobCatalogClaimsExactRequestedJob", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingJobCatalogClaimsExactRequestedJob(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobCatalogClaimsExactRequestedJob(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobReconciliationRequiresCurrentAuthorityAndFreshConsent", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobReconciliationRequiresCurrentAuthorityAndFreshConsent(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobReconciliationRequiresCurrentAuthorityAndFreshConsent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobReconciliationRequiresExactChunkBindingPolicy", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobReconciliationRequiresExactChunkBindingPolicy(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobReconciliationRequiresExactChunkBindingPolicy(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingWatchReconciliationBlocksWatchOnlyAndPreservesExplicitRestore", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingWatchReconciliationBlocksWatchOnlyAndPreservesExplicitRestore(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingWatchReconciliationBlocksWatchOnlyAndPreservesExplicitRestore(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobLeaseCannotRenewAfterExpiry", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingJobLeaseCannotRenewAfterExpiry(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobLeaseCannotRenewAfterExpiry(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingRetryLookupSkipsStaleVectorSpaces", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingRetryLookupSkipsStaleVectorSpaces(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingRetryLookupSkipsStaleVectorSpaces(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobProviderUnavailableRetryBudgetIsDurable", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobProviderUnavailableRetryBudgetIsDurable(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobProviderUnavailableRetryBudgetIsDurable(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobExistingStaleHeadDoesNotSuppressReplacement", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobExistingStaleHeadDoesNotSuppressReplacement(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobExistingStaleHeadDoesNotSuppressReplacement(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobsRetainQueuedInputsUntilExplicitPurge", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobsRetainQueuedInputsUntilExplicitPurge(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobsRetainQueuedInputsUntilExplicitPurge(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobReleaseSemantics", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingJobReleaseSemantics(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobReleaseSemantics(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingAuthorizationRequeueResetsClaimCount", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingAuthorizationRequeueResetsClaimCount(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingAuthorizationRequeueResetsClaimCount(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobAbandonmentPreservesSuccessorClaim", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingJobAbandonmentPreservesSuccessorClaim(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobAbandonmentPreservesSuccessorClaim(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingEgressKeepsOriginalConsentAcrossBatches", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingEgressKeepsOriginalConsentAcrossBatches(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingEgressKeepsOriginalConsentAcrossBatches(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobReplacementConsentCannotRebindAdmittedWork", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobReplacementConsentCannotRebindAdmittedWork(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobReplacementConsentCannotRebindAdmittedWork(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobReconciliationCreatesSuccessorForFreshGrant", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobReconciliationCreatesSuccessorForFreshGrant(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobReconciliationCreatesSuccessorForFreshGrant(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingGCReleasesTerminalJobArtifacts", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingGCReleasesTerminalJobArtifacts(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingGCReleasesTerminalJobArtifacts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobEnqueueRejectsStaleSource", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingJobEnqueueRejectsStaleSource(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobEnqueueRejectsStaleSource(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobsResumeAfterSourceRestoration", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingJobsResumeAfterSourceRestoration(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobsResumeAfterSourceRestoration(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingReconciliationSkipsSuppressedRetainedGeneration", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingReconciliationSkipsSuppressedRetainedGeneration(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingReconciliationSkipsSuppressedRetainedGeneration(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "AutomaticVideoEmbeddingReconciliation", SQLite: func(t *testing.T) {
			t.Helper()
			checkAutomaticVideoEmbeddingReconciliation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkAutomaticVideoEmbeddingReconciliation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingReconciliationSkipsExistingTerminalJob", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingReconciliationSkipsExistingTerminalJob(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingReconciliationSkipsExistingTerminalJob(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingReconciliationAdvancesPastUnreadableGeneration", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmbeddingReconciliationAdvancesPastUnreadableGeneration(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingReconciliationAdvancesPastUnreadableGeneration(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmbeddingJobExpiredClaimsPastBudgetAreReclaimed", SQLite: func(t *testing.T) { t.Helper(); checkEmbeddingJobExpiredClaimsPastBudgetAreReclaimed(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmbeddingJobExpiredClaimsPastBudgetAreReclaimed(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "renditions", Postgres: "native operations", Scope: "Original-file consent, jobs, leases, staging, publication and exact text readback; excludes derived-photo jobs and search.", Scenarios: []storetest.BackendScenario{
		{Name: "RenditionRetryErrors", SQLite: nil, Postgres: checkRenditionRetryErrorsPostgres},
		{Name: "RenditionConnectionFailure", SQLite: nil, Postgres: checkRenditionConnectionFailurePostgres},
		{Name: "RenditionArtifactStaging", SQLite: func(t *testing.T) { t.Helper(); checkRenditionArtifactStaging(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkRenditionArtifactStaging(t, storetest.NewPostgresQueryStore) }},
		{Name: "RenditionReplacementEmbeddings", SQLite: nil, Postgres: checkRenditionReplacementEmbeddingsPostgres},
		{Name: "RenditionSnapshots", SQLite: nil, Postgres: checkRenditionSnapshotsPostgres},
		{Name: "RenditionPublicationRollback", SQLite: nil, Postgres: checkRenditionPublicationRollbackPostgres},
		{Name: "CompatibleRenditions", SQLite: func(t *testing.T) { t.Helper(); checkCompatibleRenditions(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkCompatibleRenditions(t, storetest.NewPostgresQueryStore) }},
		{Name: "RenditionWorkerResume", SQLite: func(t *testing.T) { t.Helper(); checkRenditionWorkerResume(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkRenditionWorkerResume(t, storetest.NewPostgresQueryStore) }},
		{Name: "WorkerFailedTaskRetry", SQLite: func(t *testing.T) { t.Helper(); checkWorkerFailedTaskRetry(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkWorkerFailedTaskRetry(t, storetest.NewPostgresQueryStore) }},
		{Name: "FailedRenditionRetryOnRequest", SQLite: func(t *testing.T) { t.Helper(); checkFailedRenditionRetryOnRequest(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkFailedRenditionRetryOnRequest(t, storetest.NewPostgresQueryStore) }},

		{Name: "ProcessingConsentAuthorizesOnlyExactCurrentGrant", SQLite: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentAuthorizesOnlyExactCurrentGrant(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentAuthorizesOnlyExactCurrentGrant(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ProcessingConsentSetAuthorizesItsExactSiblingGrant", SQLite: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentSetAuthorizesItsExactSiblingGrant(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentSetAuthorizesItsExactSiblingGrant(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ProcessingConsentRejectsExpiredAndDriftedOperations", SQLite: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentRejectsExpiredAndDriftedOperations(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentRejectsExpiredAndDriftedOperations(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ProcessingConsentRevocationFencesSubmissionAndPublication", SQLite: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentRevocationFencesSubmissionAndPublication(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentRevocationFencesSubmissionAndPublication(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ProcessingConsentRevocationIsCheckedInPublicationTransaction", SQLite: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentRevocationIsCheckedInPublicationTransaction(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkProcessingConsentRevocationIsCheckedInPublicationTransaction(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobsDeduplicateSharedBuildAndFenceLeaseTheft", SQLite: func(t *testing.T) {
			t.Helper()
			checkRenditionJobsDeduplicateSharedBuildAndFenceLeaseTheft(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobsDeduplicateSharedBuildAndFenceLeaseTheft(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobWaiterCannotAdoptReplacementConsent", SQLite: func(t *testing.T) { t.Helper(); checkRenditionJobWaiterCannotAdoptReplacementConsent(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobWaiterCannotAdoptReplacementConsent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobsSeparateDifferentExecutionIdentities", SQLite: func(t *testing.T) {
			t.Helper()
			checkRenditionJobsSeparateDifferentExecutionIdentities(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobsSeparateDifferentExecutionIdentities(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobsUseCapturedPolicyToSeparateRetentionOutputs", SQLite: func(t *testing.T) {
			t.Helper()
			checkRenditionJobsUseCapturedPolicyToSeparateRetentionOutputs(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobsUseCapturedPolicyToSeparateRetentionOutputs(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EnqueueRenditionJobRejectsFilenameDisclosureIdentityDrift", SQLite: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobRejectsFilenameDisclosureIdentityDrift(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobRejectsFilenameDisclosureIdentityDrift(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EnqueueRenditionJobRefusesUnfinishedJobAfterProfileChange", SQLite: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobRefusesUnfinishedJobAfterProfileChange(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobRefusesUnfinishedJobAfterProfileChange(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EnqueueRenditionJobRefusesReopenWhileAnotherProfileIsUnfinished", SQLite: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobRefusesReopenWhileAnotherProfileIsUnfinished(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobRefusesReopenWhileAnotherProfileIsUnfinished(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EnqueueRenditionJobReusesAndRootsExistingSharedBuild", SQLite: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobReusesAndRootsExistingSharedBuild(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobReusesAndRootsExistingSharedBuild(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EnqueueCompletedRenditionJobRestoresSupersededHeadWithoutProviderEgress", SQLite: func(t *testing.T) {
			t.Helper()
			checkEnqueueCompletedRenditionJobRestoresSupersededHeadWithoutProviderEgress(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEnqueueCompletedRenditionJobRestoresSupersededHeadWithoutProviderEgress(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PurgeDerivativesCancelsQueuedRenditionJobAndSuppressesReenqueue", SQLite: func(t *testing.T) {
			t.Helper()
			checkPurgeDerivativesCancelsQueuedRenditionJobAndSuppressesReenqueue(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPurgeDerivativesCancelsQueuedRenditionJobAndSuppressesReenqueue(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EnqueueRenditionJobRejectsNewWaiterForTerminalBuild", SQLite: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobRejectsNewWaiterForTerminalBuild(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobRejectsNewWaiterForTerminalBuild(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EnqueueRenditionJobReopensFailedScannedPDF", SQLite: func(t *testing.T) { t.Helper(); checkEnqueueRenditionJobReopensFailedScannedPDF(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobReopensFailedScannedPDF(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EnqueueRenditionJobRejectsUnauthorizedWaiter", SQLite: func(t *testing.T) { t.Helper(); checkEnqueueRenditionJobRejectsUnauthorizedWaiter(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEnqueueRenditionJobRejectsUnauthorizedWaiter(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobWorkChoosesAnAuthorizedWaiter", SQLite: func(t *testing.T) { t.Helper(); checkRenditionJobWorkChoosesAnAuthorizedWaiter(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobWorkChoosesAnAuthorizedWaiter(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobsRecoverAmbiguousProviderWork", SQLite: func(t *testing.T) {
			t.Helper()
			checkRenditionJobsRecoverAmbiguousProviderWork(t, storetest.New, true)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobsRecoverAmbiguousProviderWork(t, storetest.NewPostgresQueryStore, false)
		}},
		{Name: "RenditionJobNoHandleRetryKeepsAdmissionAuthority", SQLite: func(t *testing.T) {
			t.Helper()
			checkRenditionJobNoHandleRetryKeepsAdmissionAuthority(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobNoHandleRetryKeepsAdmissionAuthority(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionWorkerSkipsScans", SQLite: func(t *testing.T) { t.Helper(); checkRenditionWorkerSkipsScans(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionWorkerSkipsScans(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobsHoldDoclingRecordings", SQLite: func(t *testing.T) { t.Helper(); checkRenditionJobsHoldDoclingRecordings(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobsHoldDoclingRecordings(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ReopenableStagedFailureRetainsBuildAcrossDerivativeSweep", SQLite: func(t *testing.T) {
			t.Helper()
			checkReopenableStagedFailureRetainsBuildAcrossDerivativeSweep(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkReopenableStagedFailureRetainsBuildAcrossDerivativeSweep(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobStagingIsIdempotentWithinOneClaim", SQLite: func(t *testing.T) { t.Helper(); checkRenditionJobStagingIsIdempotentWithinOneClaim(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobStagingIsIdempotentWithinOneClaim(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionPublicationPreservesLegacyText", SQLite: func(t *testing.T) { t.Helper(); checkRenditionPublicationPreservesLegacyText(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionPublicationPreservesLegacyText(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishRenditionJobAtomicallyActivatesAuthorizedWaiters", SQLite: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionJobAtomicallyActivatesAuthorizedWaiters(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionJobAtomicallyActivatesAuthorizedWaiters(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishRenditionJobFencesLeaseTheft", SQLite: func(t *testing.T) { t.Helper(); checkPublishRenditionJobFencesLeaseTheft(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionJobFencesLeaseTheft(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobPublishesCurrentLexicalGenerationWithoutRepeatingEgress", SQLite: func(t *testing.T) {
			t.Helper()
			checkRenditionJobPublishesCurrentLexicalGenerationWithoutRepeatingEgress(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobPublishesCurrentLexicalGenerationWithoutRepeatingEgress(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobPublicationCollectsSupersededGenerations", SQLite: func(t *testing.T) {
			t.Helper()
			checkRenditionJobPublicationCollectsSupersededGenerations(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobPublicationCollectsSupersededGenerations(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishRenditionJobRejectsRevokedEgressAndPreservesPreviousHead", SQLite: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionJobRejectsRevokedEgressAndPreservesPreviousHead(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionJobRejectsRevokedEgressAndPreservesPreviousHead(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishRenditionJobAllowsDegradedActivationForRevokedWaiter", SQLite: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionJobAllowsDegradedActivationForRevokedWaiter(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionJobAllowsDegradedActivationForRevokedWaiter(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RenditionJobFencesDisclosedFilenameAfterRename", SQLite: func(t *testing.T) { t.Helper(); checkRenditionJobFencesDisclosedFilenameAfterRename(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRenditionJobFencesDisclosedFilenameAfterRename(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishRenditionJobPersistsRejectionsOnFailure", SQLite: func(t *testing.T) { t.Helper(); checkPublishRenditionJobPersistsRejectionsOnFailure(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionJobPersistsRejectionsOnFailure(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ResolveRenditionTextOmissionOnlyPDF", SQLite: func(t *testing.T) { t.Helper(); checkResolveRenditionTextOmissionOnlyPDF(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveRenditionTextOmissionOnlyPDF(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmptyPDFChunkSettlement", SQLite: func(t *testing.T) { t.Helper(); checkEmptyPDFChunkSettlement(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkEmptyPDFChunkSettlement(t, storetest.NewPostgresQueryStore) }},
		{Name: "ResolveRenditionTextReportsExactFailedAttempts", SQLite: func(t *testing.T) { t.Helper(); checkResolveRenditionTextReportsExactFailedAttempts(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveRenditionTextReportsExactFailedAttempts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ResolveRenditionTextBindsLiveNodeSourceHeadAndGeneration", SQLite: func(t *testing.T) {
			t.Helper()
			checkResolveRenditionTextBindsLiveNodeSourceHeadAndGeneration(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveRenditionTextBindsLiveNodeSourceHeadAndGeneration(t, storetest.NewPostgresQueryStore)
		}},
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
