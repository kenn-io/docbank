package productionstore_test

import (
	"go.kenn.io/docbank/internal/storetest"
	"testing"
)

// backendSuites is the executable evidence inventory of this area, not a
// production capability switch. Each scenario runs once on each selected
// backend. Backend-specific cases keep their own fixtures; a copied catalog
// never qualifies its producer.
var backendSuites = []storetest.BackendSuite{
	{Name: "received-packages", Postgres: "native operations", Scope: "Received-package admission, leased staging, immutable records and labels, completion, cancellation and retained browsing; excludes filesystem workers and portable recovery.", Scenarios: []storetest.BackendScenario{
		{Name: "ReceivedPackageStagingAndRetention", SQLite: func(t *testing.T) { t.Helper(); checkReceivedPackageStagingAndRetention(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkReceivedPackageStagingAndRetention(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ReceivedPackageAdmissionRollback", SQLite: nil, Postgres: checkReceivedPackageAdmissionRollbackPostgres},
		{Name: "ReceivedPackagePublicationRollback", SQLite: nil, Postgres: checkReceivedPackagePublicationRollbackPostgres},
		{Name: "ReceivedPackageReadSnapshots", SQLite: nil, Postgres: checkReceivedPackageReadSnapshotsPostgres},

		{Name: "CommitPackageRecordWithLeaseReplaysExactPayload", SQLite: func(t *testing.T) { t.Helper(); checkCommitPackageRecordWithLeaseReplaysExactPayload(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkCommitPackageRecordWithLeaseReplaysExactPayload(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportJobAdmissionReplaysExactOperation", SQLite: func(t *testing.T) { t.Helper(); checkPackageImportJobAdmissionReplaysExactOperation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportJobAdmissionReplaysExactOperation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportJobAdmissionRejectsSecondOperationForPackage", SQLite: func(t *testing.T) {
			t.Helper()
			checkPackageImportJobAdmissionRejectsSecondOperationForPackage(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportJobAdmissionRejectsSecondOperationForPackage(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "AdmitPackageImportPublishesIngestPackageAndJobAtomically", SQLite: func(t *testing.T) {
			t.Helper()
			checkAdmitPackageImportPublishesIngestPackageAndJobAtomically(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkAdmitPackageImportPublishesIngestPackageAndJobAtomically(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportJobCancelFencesStaleFinalization", SQLite: func(t *testing.T) { t.Helper(); checkPackageImportJobCancelFencesStaleFinalization(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportJobCancelFencesStaleFinalization(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportLeaseReclaimInvalidatesEarlierToken", SQLite: func(t *testing.T) {
			t.Helper()
			checkPackageImportLeaseReclaimInvalidatesEarlierToken(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportLeaseReclaimInvalidatesEarlierToken(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportGapReceiptIsFencedAndIdempotent", SQLite: func(t *testing.T) { t.Helper(); checkPackageImportGapReceiptIsFencedAndIdempotent(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportGapReceiptIsFencedAndIdempotent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportProgressIncludesGapsOnCommittedRecords", SQLite: func(t *testing.T) {
			t.Helper()
			checkPackageImportProgressIncludesGapsOnCommittedRecords(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportProgressIncludesGapsOnCommittedRecords(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportProgressNamesRejectedRecordWithEmptyGapArray", SQLite: func(t *testing.T) {
			t.Helper()
			checkPackageImportProgressNamesRejectedRecordWithEmptyGapArray(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportProgressNamesRejectedRecordWithEmptyGapArray(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportLeaseMayBeReleasedForImmediateRetry", SQLite: func(t *testing.T) {
			t.Helper()
			checkPackageImportLeaseMayBeReleasedForImmediateRetry(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportLeaseMayBeReleasedForImmediateRetry(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "StalePackageWorkerCannotCommitARecordAfterCancel", SQLite: func(t *testing.T) {
			t.Helper()
			checkStalePackageWorkerCannotCommitARecordAfterCancel(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkStalePackageWorkerCannotCommitARecordAfterCancel(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportFinishRejectsUnrelatedSnapshot", SQLite: func(t *testing.T) { t.Helper(); checkPackageImportFinishRejectsUnrelatedSnapshot(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportFinishRejectsUnrelatedSnapshot(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportFinishPublishesOnlyMatchingReceiptSnapshot", SQLite: func(t *testing.T) {
			t.Helper()
			checkPackageImportFinishPublishesOnlyMatchingReceiptSnapshot(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportFinishPublishesOnlyMatchingReceiptSnapshot(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RevokePackageImportOwnerCancelsQueuedWork", SQLite: func(t *testing.T) { t.Helper(); checkRevokePackageImportOwnerCancelsQueuedWork(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRevokePackageImportOwnerCancelsQueuedWork(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageImportDiscardRepairsOrRetainsPhotoAssets", SQLite: func(t *testing.T) { t.Helper(); checkPackageImportDiscardRepairsOrRetainsPhotoAssets(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageImportDiscardRepairsOrRetainsPhotoAssets(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ReceivedLabelLookupRequiresScopeWhenSenderReusesIt", SQLite: func(t *testing.T) {
			t.Helper()
			checkReceivedLabelLookupRequiresScopeWhenSenderReusesIt(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkReceivedLabelLookupRequiresScopeWhenSenderReusesIt(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ReceivedLabelLookupTreatsDocumentAndPageEndpointsAsOneOccurrence", SQLite: func(t *testing.T) {
			t.Helper()
			checkReceivedLabelLookupTreatsDocumentAndPageEndpointsAsOneOccurrence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkReceivedLabelLookupTreatsDocumentAndPageEndpointsAsOneOccurrence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageRecordRejectsVersionOutsideItsIngest", SQLite: func(t *testing.T) { t.Helper(); checkPackageRecordRejectsVersionOutsideItsIngest(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageRecordRejectsVersionOutsideItsIngest(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageCommittedReceiptsPageByRowID", SQLite: func(t *testing.T) {
			t.Helper()
			checkPackageCommittedReceiptsPageByRowID(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageCommittedReceiptsPageByRowID(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageTimelineInputsPreserveRawDateAndDeclaredZone", SQLite: func(t *testing.T) {
			t.Helper()
			checkPackageTimelineInputsPreserveRawDateAndDeclaredZone(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageTimelineInputsPreserveRawDateAndDeclaredZone(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageLabelCandidatesPublishedBates", SQLite: func(t *testing.T) { t.Helper(); checkPackageLabelCandidatesPublishedBates(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageLabelCandidatesPublishedBates(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageLabelCandidatesPreserveByteKeys", SQLite: func(t *testing.T) { t.Helper(); checkPackageLabelCandidatesPreserveByteKeys(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageLabelCandidatesPreserveByteKeys(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageLabelCandidatesPageAmbiguousSenderLabels", SQLite: func(t *testing.T) { t.Helper(); checkPackageLabelCandidatesPageAmbiguousSenderLabels(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageLabelCandidatesPageAmbiguousSenderLabels(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "exports", Postgres: "native operations", Scope: "Explicit/node/chunk and completed-mailbox sources, pinned output plans, previews, export-job lifecycle and retained-output inspection; excludes query source selection and recovery; stored-original ZIP workers run in the exporter package.", Scenarios: []storetest.BackendScenario{
		{Name: "ExportWorkerFailureAndCapacity", SQLite: func(t *testing.T) { t.Helper(); checkExportWorkerFailureAndCapacity(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportWorkerFailureAndCapacity(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportDiscoverySnapshots", SQLite: nil, Postgres: checkExportDiscoverySnapshotsPostgres},

		{Name: "ExportEmailInspection", SQLite: func(t *testing.T) { t.Helper(); checkExportEmailInspection(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkExportEmailInspection(t, storetest.NewPostgresQueryStore) }},
		{Name: "ExportFinishRollback", SQLite: nil, Postgres: checkExportFinishRollbackPostgres},
		{Name: "ExplicitPhotoExport", SQLite: nil, Postgres: checkExplicitPhotoExportPostgres},

		{Name: "ExportJobPublicationAndRelease", SQLite: func(t *testing.T) { t.Helper(); checkExportJobPublicationAndRelease(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportJobPublicationAndRelease(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportRestartRevocationAndCleanup", SQLite: func(t *testing.T) { t.Helper(); checkExportRestartRevocationAndCleanup(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportRestartRevocationAndCleanup(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportFailedResolutionKeepsReservation", SQLite: func(t *testing.T) { t.Helper(); checkExportFailedResolutionKeepsReservation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportFailedResolutionKeepsReservation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportPlanRollback", SQLite: nil, Postgres: checkExportPlanRollbackPostgres},
		{Name: "ExportReadSnapshots", SQLite: nil, Postgres: checkExportReadSnapshotsPostgres},
		{Name: "ExportChunksSealExactVersionsAndRejectChangedRetries", SQLite: func(t *testing.T) {
			t.Helper()
			checkExportChunksSealExactVersionsAndRejectChangedRetries(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportChunksSealExactVersionsAndRejectChangedRetries(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportSealReportsFirstFailureInMemberOrder", SQLite: func(t *testing.T) { t.Helper(); checkExportSealReportsFirstFailureInMemberOrder(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportSealReportsFirstFailureInMemberOrder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportPlanFailureRollsBackAdmissionAndAllowsRetry", SQLite: func(t *testing.T) {
			t.Helper()
			checkExportPlanFailureRollsBackAdmissionAndAllowsRetry(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportPlanFailureRollsBackAdmissionAndAllowsRetry(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportPlanOptionalPagesRespectMetadataBounds", SQLite: func(t *testing.T) { t.Helper(); checkExportPlanOptionalPagesRespectMetadataBounds(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportPlanOptionalPagesRespectMetadataBounds(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportPlanPinsRolesAndCannotInventMissingText", SQLite: func(t *testing.T) { t.Helper(); checkExportPlanPinsRolesAndCannotInventMissingText(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportPlanPinsRolesAndCannotInventMissingText(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportPreviewUsesFrozenReceiptsAndOwner", SQLite: func(t *testing.T) { t.Helper(); checkExportPreviewUsesFrozenReceiptsAndOwner(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportPreviewUsesFrozenReceiptsAndOwner(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportCompletedMailboxCollectionPinsImportedVersions", SQLite: func(t *testing.T) {
			t.Helper()
			checkExportCompletedMailboxCollectionPinsImportedVersions(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportCompletedMailboxCollectionPinsImportedVersions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportPublicationReleasedOnlyAfterRetentionCleanup", SQLite: func(t *testing.T) {
			t.Helper()
			checkExportPublicationReleasedOnlyAfterRetentionCleanup(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportPublicationReleasedOnlyAfterRetentionCleanup(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportSourceRetryFreezesHistoricalMembershipAndProtectsPrune", SQLite: func(t *testing.T) {
			t.Helper()
			checkExportSourceRetryFreezesHistoricalMembershipAndProtectsPrune(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportSourceRetryFreezesHistoricalMembershipAndProtectsPrune(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExportUploadMultiChunkRequiresEveryChunkAndExactDigest", SQLite: func(t *testing.T) {
			t.Helper()
			checkExportUploadMultiChunkRequiresEveryChunkAndExactDigest(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkExportUploadMultiChunkRequiresEveryChunkAndExactDigest(t, storetest.NewPostgresQueryStore)
		}}}},
	{Name: "sealed-delivery", Postgres: "native operations", Scope: "Inline and streaming sealed snapshots, package identity and preflights, Bates reservations and verified artifacts with history and custodian evidence; excludes query selection, received-package imports and filesystem delivery.", Scenarios: []storetest.BackendScenario{
		{Name: "SealedDeliveryReservationRollback", SQLite: nil, Postgres: checkSealedDeliveryReservationRollbackPostgres},
		{Name: "SealedDeliveryArtifactRollback", SQLite: nil, Postgres: checkSealedDeliveryArtifactRollbackPostgres},
		{Name: "SealedDeliveryConcurrentReservations", SQLite: nil, Postgres: checkSealedDeliveryConcurrentReservationsPostgres},
		{Name: "BatesEvidenceSnapshots", SQLite: nil, Postgres: checkBatesEvidenceSnapshotsPostgres},
		{Name: "BatesNamespaceSnapshot", SQLite: nil, Postgres: checkBatesNamespaceSnapshotPostgres},
		{Name: "BatesCollectionEvidenceFollowsFrozenSources", SQLite: func(t *testing.T) { t.Helper(); checkBatesCollectionEvidenceFollowsFrozenSources(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatesCollectionEvidenceFollowsFrozenSources(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatesNamespaceDetailCursor", SQLite: func(t *testing.T) { t.Helper(); checkBatesNamespaceDetailCursor(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkBatesNamespaceDetailCursor(t, storetest.NewPostgresQueryStore) }},
		{Name: "BatesSnapshotReservationRechecksLiveSource", SQLite: func(t *testing.T) { t.Helper(); checkBatesSnapshotReservationRechecksLiveSource(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatesSnapshotReservationRechecksLiveSource(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackagePreflightOwnerBlockingAndExpiry", SQLite: func(t *testing.T) { t.Helper(); checkPackagePreflightOwnerBlockingAndExpiry(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackagePreflightOwnerBlockingAndExpiry(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SealCollectionSnapshotFreezesExactVersion", SQLite: func(t *testing.T) { t.Helper(); checkSealCollectionSnapshotFreezesExactVersion(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkSealCollectionSnapshotFreezesExactVersion(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SnapshotSourceCollectionsFreezeMembership", SQLite: func(t *testing.T) { t.Helper(); checkSnapshotSourceCollectionsFreezeMembership(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkSnapshotSourceCollectionsFreezeMembership(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SnapshotValidationReportsFirstFailureInMemberOrder", SQLite: func(t *testing.T) {
			t.Helper()
			checkSnapshotValidationReportsFirstFailureInMemberOrder(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSnapshotValidationReportsFirstFailureInMemberOrder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SnapshotSelectedPagesUseVerifiedFullPDF", SQLite: func(t *testing.T) { t.Helper(); checkSnapshotSelectedPagesUseVerifiedFullPDF(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkSnapshotSelectedPagesUseVerifiedFullPDF(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SnapshotSourceBatchChecksOverlappingMembershipInOneQuery", SQLite: func(t *testing.T) {
			t.Helper()
			checkSnapshotSourceBatchChecksOverlappingMembershipInOneQuery(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSnapshotSourceBatchChecksOverlappingMembershipInOneQuery(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SealCollectionSnapshotStreamAcceptsLargeManifestAndMatchesCanonicalDigest", SQLite: func(t *testing.T) {
			t.Helper()
			checkSealCollectionSnapshotStreamAcceptsLargeManifestAndMatchesCanonicalDigest(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSealCollectionSnapshotStreamAcceptsLargeManifestAndMatchesCanonicalDigest(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SealCollectionSnapshotStreamRollsBackAndReplaysExactly", SQLite: func(t *testing.T) {
			t.Helper()
			checkSealCollectionSnapshotStreamRollsBackAndReplaysExactly(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSealCollectionSnapshotStreamRollsBackAndReplaysExactly(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SealCollectionSnapshotStreamValidatesFamilyAcrossBatches", SQLite: func(t *testing.T) {
			t.Helper()
			checkSealCollectionSnapshotStreamValidatesFamilyAcrossBatches(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSealCollectionSnapshotStreamValidatesFamilyAcrossBatches(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageIdentityIsIdempotentAndImmutable", SQLite: func(t *testing.T) { t.Helper(); checkPackageIdentityIsIdempotentAndImmutable(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageIdentityIsIdempotentAndImmutable(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackagesListsStablePagesAndFiltersDirection", SQLite: func(t *testing.T) { t.Helper(); checkPackagesListsStablePagesAndFiltersDirection(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackagesListsStablePagesAndFiltersDirection(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ExpiredPreflightsAreSweptAndUnexpiredOnesSurvive", SQLite: func(t *testing.T) {
			t.Helper()
			checkExpiredPreflightsAreSweptAndUnexpiredOnesSurvive(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkExpiredPreflightsAreSweptAndUnexpiredOnesSurvive(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatesPreviewIsTentativeAndRepeatable", SQLite: func(t *testing.T) { t.Helper(); checkBatesPreviewIsTentativeAndRepeatable(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatesPreviewIsTentativeAndRepeatable(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ABFixtureAllocatesFortyOneToFortyThree", SQLite: func(t *testing.T) { t.Helper(); checkABFixtureAllocatesFortyOneToFortyThree(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkABFixtureAllocatesFortyOneToFortyThree(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "NamespaceUniquenessOverflowAndUnverifiedPages", SQLite: func(t *testing.T) { t.Helper(); checkNamespaceUniquenessOverflowAndUnverifiedPages(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkNamespaceUniquenessOverflowAndUnverifiedPages(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatesGlobalLabelCollisionRollsBackCursor", SQLite: func(t *testing.T) { t.Helper(); checkBatesGlobalLabelCollisionRollsBackCursor(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatesGlobalLabelCollisionRollsBackCursor(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatesArtifactReceiptsMustNameTheSealedSourcePDF", SQLite: func(t *testing.T) { t.Helper(); checkBatesArtifactReceiptsMustNameTheSealedSourcePDF(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatesArtifactReceiptsMustNameTheSealedSourcePDF(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatesExplicitPagesMatchASealedPDFWithoutPageDocument", SQLite: func(t *testing.T) {
			t.Helper()
			checkBatesExplicitPagesMatchASealedPDFWithoutPageDocument(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatesExplicitPagesMatchASealedPDFWithoutPageDocument(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatesRefusesToReserveASourceTooLargeToStamp", SQLite: func(t *testing.T) { t.Helper(); checkBatesRefusesToReserveASourceTooLargeToStamp(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatesRefusesToReserveASourceTooLargeToStamp(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatesRefusesAnEmptySource", SQLite: func(t *testing.T) { t.Helper(); checkBatesRefusesAnEmptySource(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkBatesRefusesAnEmptySource(t, storetest.NewPostgresQueryStore) }},
		{Name: "FindBatesArtifactsReturnsCandidatesForExactlyOneSelector", SQLite: func(t *testing.T) {
			t.Helper()
			checkFindBatesArtifactsReturnsCandidatesForExactlyOneSelector(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkFindBatesArtifactsReturnsCandidatesForExactlyOneSelector(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "FindBatesArtifactEvidenceContinuesWithoutChangingCandidate", SQLite: func(t *testing.T) {
			t.Helper()
			checkFindBatesArtifactEvidenceContinuesWithoutChangingCandidate(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkFindBatesArtifactEvidenceContinuesWithoutChangingCandidate(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PackageMembersReadSealedOccurrenceThroughPackageID", SQLite: func(t *testing.T) {
			t.Helper()
			checkPackageMembersReadSealedOccurrenceThroughPackageID(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPackageMembersReadSealedOccurrenceThroughPackageID(t, storetest.NewPostgresQueryStore)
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
