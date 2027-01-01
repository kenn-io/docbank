package store_test

import (
	"go.kenn.io/docbank/internal/storetest"
	"testing"
)

// backendSuites is the executable evidence inventory of this area, not a
// production capability switch. Each scenario runs once on each selected
// backend. Backend-specific cases keep their own fixtures; a copied catalog
// never qualifies its producer.
var backendSuites = []storetest.BackendSuite{
	{Name: "metadata-import", Postgres: "native operations", Scope: "Owner-only logical import into fresh PostgreSQL, SQLite round trips and derived-state recovery; excludes blob-byte verification, physical pack recovery and public opening.", Scenarios: []storetest.BackendScenario{
		{Name: "MetadataImportCatalogs", SQLite: nil, Postgres: checkMetadataImportCatalogsPostgres},
		{Name: "RetainedStringNativeWrites", SQLite: nil, Postgres: checkRetainedStringNativeWritesPostgres},
		{Name: "MetadataImportRollback", SQLite: nil, Postgres: checkMetadataImportRollbackPostgres},
		{Name: "MetadataImportAdmission", SQLite: nil, Postgres: checkMetadataImportAdmissionPostgres},
		{Name: "MetadataImportKeepsFreshConsent", SQLite: nil, Postgres: checkMetadataImportKeepsFreshConsentPostgres},
	}},
	{Name: "multi-store", Postgres: "native operations", Scope: "Secondary registry, inventory, placement, evacuation, storage jobs, cleanup and native repair/salvage; excludes deployment adapters, filesystem workers and metadata recovery.", Scenarios: []storetest.BackendScenario{
		{Name: "StorageRepairRollback", SQLite: nil, Postgres: checkStorageRepairRollbackPostgres},
		{Name: "MultiStorePhysicalRoundTrip", SQLite: nil, Postgres: checkMultiStorePhysicalRoundTripPostgres},
		{Name: "MultiStoreReadSnapshots", SQLite: nil, Postgres: checkMultiStoreReadSnapshotsPostgres},
		{Name: "PlacementPlanUsesRetainedSubtreeAndCompleteReferenceClosure", SQLite: func(t *testing.T) {
			t.Helper()
			checkPlacementPlanUsesRetainedSubtreeAndCompleteReferenceClosure(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPlacementPlanUsesRetainedSubtreeAndCompleteReferenceClosure(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PlacementCommitCannotExpandRetirementBeyondPreview", SQLite: func(t *testing.T) {
			t.Helper()
			checkPlacementCommitCannotExpandRetirementBeyondPreview(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPlacementCommitCannotExpandRetirementBeyondPreview(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PlacementCommitRejectsPlannedDestinationDrift", SQLite: func(t *testing.T) { t.Helper(); checkPlacementCommitRejectsPlannedDestinationDrift(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPlacementCommitRejectsPlannedDestinationDrift(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PlacementPlanPinsAuditedContentToPrimaryByDefault", SQLite: func(t *testing.T) {
			t.Helper()
			checkPlacementPlanPinsAuditedContentToPrimaryByDefault(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPlacementPlanPinsAuditedContentToPrimaryByDefault(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PlacementPlanRejectsContentMissingFromBothRequestedStores", SQLite: func(t *testing.T) {
			t.Helper()
			checkPlacementPlanRejectsContentMissingFromBothRequestedStores(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPlacementPlanRejectsContentMissingFromBothRequestedStores(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EvacuationPlansOnlyAuthorityHeldBySource", SQLite: func(t *testing.T) { t.Helper(); checkEvacuationPlansOnlyAuthorityHeldBySource(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEvacuationPlansOnlyAuthorityHeldBySource(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EvacuationPlansRetainedBlobsWithoutVersionReferences", SQLite: func(t *testing.T) {
			t.Helper()
			checkEvacuationPlansRetainedBlobsWithoutVersionReferences(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEvacuationPlansRetainedBlobsWithoutVersionReferences(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "S3PackedPlacementReportsContainerScratchAndEgress", SQLite: func(t *testing.T) {
			t.Helper()
			checkS3PackedPlacementReportsContainerScratchAndEgress(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkS3PackedPlacementReportsContainerScratchAndEgress(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PlacementExistingLocalDestinationReportsVerificationRead", SQLite: func(t *testing.T) {
			t.Helper()
			checkPlacementExistingLocalDestinationReportsVerificationRead(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPlacementExistingLocalDestinationReportsVerificationRead(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PlacementExistingS3PackReportsVerificationEgressAndScratch", SQLite: func(t *testing.T) {
			t.Helper()
			checkPlacementExistingS3PackReportsVerificationEgressAndScratch(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPlacementExistingS3PackReportsVerificationEgressAndScratch(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PlacementExistingS3LooseReportsPhysicalVerificationEgress", SQLite: func(t *testing.T) {
			t.Helper()
			checkPlacementExistingS3LooseReportsPhysicalVerificationEgress(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPlacementExistingS3LooseReportsPhysicalVerificationEgress(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SecondaryBlobStoreLifecycle", SQLite: func(t *testing.T) { t.Helper(); checkSecondaryBlobStoreLifecycle(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkSecondaryBlobStoreLifecycle(t, storetest.NewPostgresQueryStore) }},
		{Name: "BlobStoreRemovalRejectsActiveDestinationOperation", SQLite: func(t *testing.T) {
			t.Helper()
			checkBlobStoreRemovalRejectsActiveDestinationOperation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBlobStoreRemovalRejectsActiveDestinationOperation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BlobStoreRemovalRequiresEmptyDetachedSecondary", SQLite: func(t *testing.T) { t.Helper(); checkBlobStoreRemovalRequiresEmptyDetachedSecondary(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBlobStoreRemovalRequiresEmptyDetachedSecondary(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BlobStoreDetachRequiresCompletedPhysicalCleanup", SQLite: func(t *testing.T) { t.Helper(); checkBlobStoreDetachRequiresCompletedPhysicalCleanup(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBlobStoreDetachRequiresCompletedPhysicalCleanup(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EvacuationCleanupIncludesPackAfterMappingsAreRevoked", SQLite: func(t *testing.T) {
			t.Helper()
			checkEvacuationCleanupIncludesPackAfterMappingsAreRevoked(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEvacuationCleanupIncludesPackAfterMappingsAreRevoked(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BlobStoreInventoryReportsSoleAuthorityAndAffectedDocuments", SQLite: func(t *testing.T) {
			t.Helper()
			checkBlobStoreInventoryReportsSoleAuthorityAndAffectedDocuments(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBlobStoreInventoryReportsSoleAuthorityAndAffectedDocuments(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BlobStoreUnreadableObjectsAccountsForUnavailableReplicaSet", SQLite: func(t *testing.T) {
			t.Helper()
			checkBlobStoreUnreadableObjectsAccountsForUnavailableReplicaSet(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBlobStoreUnreadableObjectsAccountsForUnavailableReplicaSet(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BlobStoreRegistrationRejectsConflicts", SQLite: func(t *testing.T) { t.Helper(); checkBlobStoreRegistrationRejectsConflicts(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBlobStoreRegistrationRejectsConflicts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BlobStoreEvacuationRequiresVerifiedDestinationCoverage", SQLite: func(t *testing.T) {
			t.Helper()
			checkBlobStoreEvacuationRequiresVerifiedDestinationCoverage(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBlobStoreEvacuationRequiresVerifiedDestinationCoverage(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BlobStoreEvacuationBeginRejectsActiveDestinationOperation", SQLite: func(t *testing.T) {
			t.Helper()
			checkBlobStoreEvacuationBeginRejectsActiveDestinationOperation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBlobStoreEvacuationBeginRejectsActiveDestinationOperation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BlobStoreEvacuationFinalizationRejectsActiveSourceOperation", SQLite: func(t *testing.T) {
			t.Helper()
			checkBlobStoreEvacuationFinalizationRejectsActiveSourceOperation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBlobStoreEvacuationFinalizationRejectsActiveSourceOperation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmptyBlobStoreEvacuationFinalizationRejectsCancellation", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmptyBlobStoreEvacuationFinalizationRejectsCancellation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmptyBlobStoreEvacuationFinalizationRejectsCancellation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DetachedBlobStoreEvacuationFinalizationRejectsCancellation", SQLite: func(t *testing.T) {
			t.Helper()
			checkDetachedBlobStoreEvacuationFinalizationRejectsCancellation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDetachedBlobStoreEvacuationFinalizationRejectsCancellation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "StorageOperationPersistsProgressAndCancellation", SQLite: func(t *testing.T) { t.Helper(); checkStorageOperationPersistsProgressAndCancellation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkStorageOperationPersistsProgressAndCancellation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "StorageOperationRejectsConcurrentEvacuationsForOneStore", SQLite: func(t *testing.T) {
			t.Helper()
			checkStorageOperationRejectsConcurrentEvacuationsForOneStore(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkStorageOperationRejectsConcurrentEvacuationsForOneStore(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "StorageOperationRetryPreservesEvacuationFinalization", SQLite: func(t *testing.T) {
			t.Helper()
			checkStorageOperationRetryPreservesEvacuationFinalization(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkStorageOperationRetryPreservesEvacuationFinalization(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "StorageOperationRejectsCancellationAfterTerminalState", SQLite: func(t *testing.T) {
			t.Helper()
			checkStorageOperationRejectsCancellationAfterTerminalState(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkStorageOperationRejectsCancellationAfterTerminalState(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "StorageOperationCleanupPersistsUntilCompleted", SQLite: func(t *testing.T) { t.Helper(); checkStorageOperationCleanupPersistsUntilCompleted(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkStorageOperationCleanupPersistsUntilCompleted(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PruneExpiredStorageOperationsPreservesPendingCleanup", SQLite: func(t *testing.T) {
			t.Helper()
			checkPruneExpiredStorageOperationsPreservesPendingCleanup(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPruneExpiredStorageOperationsPreservesPendingCleanup(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "StorageRecoveryRejectsDestinationAuthorityChangedDuringPublication", SQLite: func(t *testing.T) {
			t.Helper()
			checkStorageRecoveryRejectsDestinationAuthorityChangedDuringPublication(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkStorageRecoveryRejectsDestinationAuthorityChangedDuringPublication(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "metadata-export", Postgres: "native operations", Scope: "Pinned logical metadata and backup-scoped export, audit verification and recovery into fresh SQLite; excludes PostgreSQL import, physical recovery and public opening.", Scenarios: []storetest.BackendScenario{
		{Name: "MetadataExportRecovery", SQLite: func(t *testing.T) { t.Helper(); checkMetadataExportRecovery(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkMetadataExportRecovery(t, storetest.NewPostgresQueryStore) }},
		{Name: "MetadataBackupAuthority", SQLite: func(t *testing.T) { t.Helper(); checkMetadataBackupAuthority(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkMetadataBackupAuthority(t, storetest.NewPostgresQueryStore) }},
		{Name: "MetadataExportFailures", SQLite: func(t *testing.T) { t.Helper(); checkMetadataExportFailures(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkMetadataExportFailures(t, storetest.NewPostgresQueryStore) }},
		{Name: "MetadataSnapshotPinned", SQLite: nil, Postgres: checkMetadataSnapshotPinnedPostgres},
		{Name: "MetadataRetainedCatalogs", SQLite: nil, Postgres: checkMetadataRetainedCatalogsPostgres},
		{Name: "MetadataProcessingJobs", SQLite: func(t *testing.T) { t.Helper(); checkMetadataProcessingJobs(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkMetadataProcessingJobs(t, storetest.NewPostgresQueryStore) }},
	}},
	{Name: "schema", Postgres: "installed catalog comparison", Scope: "Logical columns, keys and indexes; explicit engine differences.", Scenarios: []storetest.BackendScenario{{Name: "Schema", SQLite: nil, Postgres: checkBackendSchemaPostgres}}},
	{Name: "tree", Postgres: "native operations", Scope: "Node projections, directory pages, paths, names and snapshots.", Scenarios: []storetest.BackendScenario{
		{Name: "NodeQueries", SQLite: checkNodeQueriesSQLite, Postgres: checkNodeQueriesPostgres},
		{Name: "TrashEmptyRetainsHeldVersions", SQLite: func(t *testing.T) {
			t.Helper()
			checkTrashEmptyRetainsHeldVersions(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTrashEmptyRetainsHeldVersions(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "checksums", Postgres: "native operations", Scope: "Checksum recording and immutable readback.", Scenarios: []storetest.BackendScenario{
		{Name: "ChecksumRecording", SQLite: checkChecksumRecordingSQLite, Postgres: checkChecksumRecordingPostgres},
	}},
	{Name: "transactions", Postgres: "native operations", Scope: "Commit, rollback, cancellation, notifications, writer admission and schema isolation.", Scenarios: []storetest.BackendScenario{
		{Name: "StorageTransactions", SQLite: checkStorageTransactionsSQLite, Postgres: checkStorageTransactionsPostgres},
		{Name: "StorageWriterAdmission", SQLite: nil, Postgres: checkStorageWriterAdmissionPostgres},
		{Name: "StorageWritersSeparateSchemas", SQLite: nil, Postgres: checkStorageWritersSeparateSchemasPostgres},
	}},
	{Name: "documents", Postgres: "native operations", Scope: "Ordinary and audited creation, replacement, revert and moves; directory search-scope normalization; validity declarations; physical and photo effects.", Scenarios: []storetest.BackendScenario{
		{Name: "SearchUnderPathNormalization", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchUnderPathNormalization(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchUnderPathNormalization(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentWrites", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentWrites(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentWrites(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SupersessionLifecycle", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkSupersessionLifecycle(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "SupersessionMetadataGraphValidation", SQLite: nil, Postgres: checkSupersessionMetadataGraphValidationPostgres},
		{Name: "SupersessionRequeuesPhotoExport", SQLite: checkSupersessionRequeuesPhotoExportSQLite, Postgres: checkSupersessionRequeuesPhotoExportPostgres},
		{Name: "DocumentNegativeSize", SQLite: nil, Postgres: checkDocumentNegativeSizePostgres},
		{Name: "DocumentPhotoMaintenance", SQLite: nil, Postgres: checkDocumentPhotoMaintenancePostgres},
		{Name: "DocumentSidecarWork", SQLite: nil, Postgres: checkDocumentSidecarWorkPostgres},
		{Name: "DocumentTextSuppression", SQLite: nil, Postgres: checkDocumentTextSuppressionPostgres},
		{Name: "DocumentBlobPromotion", SQLite: nil, Postgres: checkDocumentBlobPromotionPostgres},
		{Name: "DocumentReintroducedPackMappings", SQLite: nil, Postgres: checkDocumentReintroducedPackMappingsPostgres},
	}},
	{Name: "imports", Postgres: "native operations", Scope: "Native document ingest, plans and watch/push observations; excludes grouped photo import.", Scenarios: []storetest.BackendScenario{
		{Name: "FindUploadedFile", SQLite: func(t *testing.T) { t.Helper(); checkFindUploadedFile(t, storetest.New(t)) }, Postgres: func(t *testing.T) { t.Helper(); checkFindUploadedFile(t, storetest.NewPostgresQueryStore(t)) }},
		{Name: "IngestOperations", SQLite: nil, Postgres: checkIngestOperationsPostgres},
		{Name: "IngestOverlappingRunsObserveCommitOrder", SQLite: func(t *testing.T) { t.Helper(); checkIngestOverlappingRunsObserveCommitOrder(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkIngestOverlappingRunsObserveCommitOrder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "IngestObservationCurrentVersionAndLabel", SQLite: func(t *testing.T) { t.Helper(); checkIngestObservationCurrentVersionAndLabel(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkIngestObservationCurrentVersionAndLabel(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PlannedIngest", SQLite: nil, Postgres: checkPlannedIngestPostgres},
		{Name: "WatchAndPush", SQLite: nil, Postgres: checkWatchAndPushPostgres},
		{Name: "PendingWatchImports", SQLite: func(t *testing.T) { t.Helper(); checkPendingWatchImports(t, storetest.New(t)) }, Postgres: func(t *testing.T) { t.Helper(); checkPendingWatchImports(t, storetest.NewPostgresQueryStore(t)) }},
	}},
	{Name: "sources", Postgres: "native operations", Scope: "Provenance, collections, labels and related photo/event effects.", Scenarios: []storetest.BackendScenario{
		{Name: "ProvenancePhotoEffects", SQLite: nil, Postgres: checkProvenancePhotoEffectsPostgres},
		{Name: "ProvenanceInvalidation", SQLite: nil, Postgres: checkProvenanceInvalidationPostgres},
		{Name: "ImportReadSnapshots", SQLite: nil, Postgres: checkImportReadSnapshotsPostgres},
		{Name: "ProvenanceRequeuesPhotoExport", SQLite: nil, Postgres: checkProvenanceRequeuesPhotoExportPostgres},
		{Name: "MixedCaseEmbeddedSource", SQLite: checkMixedCaseEmbeddedSourceSQLite, Postgres: checkMixedCaseEmbeddedSourcePostgres},
	}},
	{Name: "trash", Postgres: "native operations", Scope: "Recoverable document/folder/photo-group deletion and restore.", Scenarios: []storetest.BackendScenario{
		{Name: "TrashRestore", SQLite: nil, Postgres: checkTrashRestorePostgres},
		{Name: "TrashRestoreNames", SQLite: nil, Postgres: checkTrashRestoreNamesPostgres},
		{Name: "TrashPageSnapshot", SQLite: nil, Postgres: checkTrashPageSnapshotPostgres},
		{Name: "PhotoTrashRestore", SQLite: nil, Postgres: checkPhotoTrashRestorePostgres},
	}},
	{Name: "retention", Postgres: "native operations", Scope: "Permanent trash emptying and history pruning with retained dependencies.", Scenarios: []storetest.BackendScenario{
		{Name: "RetentionCleanup", SQLite: nil, Postgres: checkRetentionCleanupPostgres},
		{Name: "RetainedCleanupFixtures", SQLite: nil, Postgres: checkRetainedCleanupFixturesPostgres},
		{Name: "CleanupSharedProcessing", SQLite: nil, Postgres: checkCleanupSharedProcessingPostgres},
		{Name: "CleanupInvalidationAndRollback", SQLite: nil, Postgres: checkCleanupInvalidationAndRollbackPostgres},
		{Name: "CleanupEmailRetention", SQLite: nil, Postgres: checkCleanupEmailRetentionPostgres},
		{Name: "CleanupPhotoReceipts", SQLite: nil, Postgres: checkCleanupPhotoReceiptsPostgres},
		{Name: "CleanupEmbeddingAuthority", SQLite: nil, Postgres: checkCleanupEmbeddingAuthorityPostgres},
		{Name: "CleanupSidecarHistory", SQLite: nil, Postgres: checkCleanupSidecarHistoryPostgres},
		{Name: "CleanupPhotoTimeline", SQLite: nil, Postgres: checkCleanupPhotoTimelinePostgres},
	}},
	{Name: "derivatives", Postgres: "native operations", Scope: "Purge, retained roots, rebuild authorization, leases and rollback; excludes processing publication.", Scenarios: []storetest.BackendScenario{
		{Name: "DerivativeCleanup", SQLite: nil, Postgres: checkDerivativeCleanupPostgres},
		{Name: "DerivativeSharedLegacy", SQLite: nil, Postgres: checkDerivativeSharedLegacyPostgres},
		{Name: "DerivativeEmbeddingRoots", SQLite: nil, Postgres: checkDerivativeEmbeddingRootsPostgres},
		{Name: "DerivativeLexicalReplacement", SQLite: nil, Postgres: checkDerivativeLexicalReplacementPostgres},
		{Name: "DerivativeAuditRollback", SQLite: nil, Postgres: checkDerivativeAuditRollbackPostgres},
		{Name: "DerivativeEmailRetention", SQLite: nil, Postgres: checkDerivativeEmailRetentionPostgres},
		{Name: "DerivativeExportRetention", SQLite: nil, Postgres: checkDerivativeExportRetentionPostgres},
		{Name: "DerivativePlanSnapshot", SQLite: nil, Postgres: checkDerivativePlanSnapshotPostgres},
	}},
	{Name: "physical-storage", Postgres: "native operations", Scope: "Primary pack/repack, byte readback, GC catalogs and exact cleanup receipts; excludes multi-store jobs.", Scenarios: []storetest.BackendScenario{
		{Name: "PackCatalogContract", SQLite: checkPackCatalogContractSQLite, Postgres: checkPackCatalogContractPostgres},
		{Name: "PhysicalStorageLifecycle", SQLite: nil, Postgres: checkPhysicalStorageLifecyclePostgres},
		{Name: "PhysicalCleanupRecovery", SQLite: nil, Postgres: checkPhysicalCleanupRecoveryPostgres},
		{Name: "PackSummaryMutations", SQLite: nil, Postgres: checkPackSummaryMutationsPostgres},
		{Name: "PhysicalMaintenancePages", SQLite: nil, Postgres: checkPhysicalMaintenancePagesPostgres},
	}},
	{Name: "processing-publication", Postgres: "native rendition/embedding/photo workers", Scope: "internal/processing tests qualify shared-build publication, durable resume, consent/source fencing, email-PDF receipt/export, supplied-media continuation, direct original/chunk embedding-worker recovery, photo descriptions, face detection, face embedding, face-vector index capture, ranked people selection and suggestion rebuilding. Foreground direct-file/image completion and index recovery use vector-index-publication and internal/processing scenarios."},
	{Name: "batch-moves", Postgres: "native atomic reorganization", Scope: "Final topology, input-order receipts, stale-source and change-write rollback, and photo sidecar invalidation.", Scenarios: []storetest.BackendScenario{
		{Name: "BatchMoveAppliesFinalTopologyAtomically", SQLite: func(t *testing.T) {
			t.Helper()
			checkBatchMoveAppliesFinalTopologyAtomically(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatchMoveAppliesFinalTopologyAtomically(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatchMoveResolvesDestinationParentsInFinalTree", SQLite: func(t *testing.T) {
			t.Helper()
			checkBatchMoveResolvesDestinationParentsInFinalTree(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatchMoveResolvesDestinationParentsInFinalTree(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatchMoveFailureRollsBackWholePlan", SQLite: func(t *testing.T) {
			t.Helper()
			checkBatchMoveFailureRollsBackWholePlan(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatchMoveFailureRollsBackWholePlan(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatchMoveChangeWriteRollback", SQLite: nil, Postgres: checkBatchMoveChangeWriteRollbackPostgres},
		{Name: "PhotoXMPBatchRenameInvalidation", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoXMPBatchRenameInvalidation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoXMPBatchRenameInvalidation(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "photo-editing", Postgres: "unqualified", Scope: "Structured reject selection and movement use photo-browse. Explicit decisions use photo-review and people edits use people-curation. Structured frozen review sets use photo-snapshots."},
	{Name: "remote-recording-workflows", Postgres: "native processing service", Scope: "TestMediaWorkflowsPostgres qualifies reference retention, manual recording import, acquisition consent, exact transcript reads and source-selected lexical retrieval. Provider downloads and selected image-interpretation search are outside this qualification."},
	{Name: "search", Postgres: "native document retrieval", Scope: "lexical-search and semantic-results qualify document lexical, vector and hybrid retrieval. pdf-fact-search covers ordinary search with recorded PDF facts. TestMediaWorkflowsPostgres covers selected transcript retrieval. Photo lexical search and selected image-interpretation search remain unqualified."},
	{Name: "transfer-and-recovery", Postgres: "native backup capture and physical recovery", Scope: "internal/backupapp tests qualify repository capture, recovery into fresh SQLite and PostgreSQL vaults, loose/packed bytes, audited and photo recovery, source loss and missing-byte failure; metadata-export and metadata-import cover native logical transfer."},
	{Name: "organization-and-delivery", Postgres: "unqualified", Scope: "Query-selected albums remain unqualified; exports covers native explicit-source plans and jobs; sealed-delivery covers snapshots, package identity and Bates; received-packages covers native intake and completion; people-curation covers custodians."},
	{Name: "public-vault", Postgres: "unqualified", Scope: "Internal Store opening validates runtime credentials and pins the pool schema. Daemon and embedded Vault opening still use SQLite; there is no public PostgreSQL opener."},
}

func TestBackendContractsSQLite(t *testing.T) {
	t.Parallel()
	storetest.RunBackendContracts(t, backendSuites, false)
}

func TestBackendContractsPostgres(t *testing.T) {
	t.Parallel()
	storetest.RunBackendContracts(t, backendSuites, true)
}
