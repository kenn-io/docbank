package corestore_test

import (
	"go.kenn.io/docbank/internal/storetest"
	"testing"
)

// backendSuites is the executable evidence inventory of this area, not a
// production capability switch. Each scenario runs once on each selected
// backend. Backend-specific cases keep their own fixtures; a copied catalog
// never qualifies its producer.
var backendSuites = []storetest.BackendSuite{
	{Name: "tree-walk", Postgres: "native operations", Scope: "Pinned tree pages, ordered frontier and cancellation; SQLite retains its driver-matrix tests.", Scenarios: []storetest.BackendScenario{
		{Name: "WalkOrdersDuplicatePaths", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkWalkOrdersDuplicatePathsByNodeIDAndOptionallyIncludesTrash(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "WalkNonRootScopeNeverSeedsRequestedRootsSibling", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkWalkNonRootScopeNeverSeedsRequestedRootsSibling(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "WalkSetupAndPageWorkStayBoundedAcrossSubtreeSizes", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkWalkSetupAndPageWorkStayBoundedAcrossSubtreeSizes(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "WalkMidPageCancellationRollsBackFrontierAndStats", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkWalkMidPageCancellationRollsBackFrontierAndStats(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "WalkSnapshot", SQLite: nil, Postgres: checkWalkSnapshotPostgres},
		{Name: "WalkLongPathsAndByteOrder", SQLite: nil, Postgres: checkWalkLongPathsAndByteOrderPostgres},
		{Name: "WalkActiveQueryCancellation", SQLite: nil, Postgres: checkWalkActiveQueryCancellationPostgres},
		{Name: "WalkSeeks", SQLite: nil, Postgres: checkWalkSeeksPostgres},
	}},
	{Name: "history", Postgres: "native operations", Scope: "Content-version reads and repeatable-read snapshots.", Scenarios: []storetest.BackendScenario{
		{Name: "ContentVersionQueries", SQLite: checkContentVersionQueriesSQLite, Postgres: checkContentVersionQueriesPostgres},
		{Name: "ContentVersionSnapshot", SQLite: nil, Postgres: checkContentVersionSnapshotPostgres},
	}},
	{Name: "organization", Postgres: "native operations", Scope: "Tags, audited bulk edits and saved definitions. Query execution and saved runs use document-snapshots and photo-snapshots.", Scenarios: []storetest.BackendScenario{
		{Name: "BatchTagsMixedChangesNoOpsAndCallerOrder", SQLite: func(t *testing.T) {
			t.Helper()
			checkBatchTagsMixedChangesNoOpsAndCallerOrder(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatchTagsMixedChangesNoOpsAndCallerOrder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatchTagsAcceptsOneAndOneThousandTargets", SQLite: func(t *testing.T) {
			t.Helper()
			checkBatchTagsAcceptsOneAndOneThousandTargets(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBatchTagsAcceptsOneAndOneThousandTargets(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PreviewBatchTagsExactMembershipAndStaleFences", SQLite: func(t *testing.T) {
			t.Helper()
			checkPreviewBatchTagsExactMembershipAndStaleFences(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPreviewBatchTagsExactMembershipAndStaleFences(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BatchTagSnapshot", SQLite: nil, Postgres: checkBatchTagSnapshotPostgres},
		{Name: "SavedDefinitionRetainedRuns", SQLite: nil, Postgres: checkSavedDefinitionRetainedRunsPostgres},
		{Name: "TagPhotoReceipts", SQLite: nil, Postgres: checkTagPhotoReceiptsPostgres},
		{Name: "TagMailboxGuard", SQLite: nil, Postgres: checkTagMailboxGuardPostgres},
		{Name: "TagPhotoWork", SQLite: func(t *testing.T) {
			t.Helper()
			checkTagPhotoWork(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTagPhotoWork(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "AuditedTagWrites", SQLite: nil, Postgres: checkAuditedTagWritesPostgres},
		{Name: "TagLifecycleAndNodeRevisions", SQLite: func(t *testing.T) {
			t.Helper()
			checkTagLifecycleAndNodeRevisions(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTagLifecycleAndNodeRevisions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TagAssignmentCountsStayExact", SQLite: func(t *testing.T) {
			t.Helper()
			checkTagAssignmentCountsStayExact(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTagAssignmentCountsStayExact(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TagPagesKeepAssignmentCounts", SQLite: func(t *testing.T) {
			t.Helper()
			checkTagPagesKeepAssignmentCounts(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTagPagesKeepAssignmentCounts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TaggedNodePagesKeepCurrentMetadataAndTrashCounts", SQLite: func(t *testing.T) {
			t.Helper()
			checkTaggedNodePagesKeepCurrentMetadataAndTrashCounts(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTaggedNodePagesKeepCurrentMetadataAndTrashCounts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "LiveTaggedNodesMemoFeed", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkLiveTaggedNodesMemoFeed(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "LiveTaggedNodesMemoConcurrentChanges", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkLiveTaggedNodesMemoConcurrentChanges(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "LiveTaggedNodesMemoSubtree", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkLiveTaggedNodesMemoSubtree(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TagAssignmentPathUsesCurrentTopology", SQLite: func(t *testing.T) {
			t.Helper()
			checkTagAssignmentPathUsesCurrentTopology(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTagAssignmentPathUsesCurrentTopology(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SavedQueryLifecycleCanonicalizesAndFencesRevisions", SQLite: func(t *testing.T) {
			t.Helper()
			checkSavedQueryLifecycleCanonicalizesAndFencesRevisions(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSavedQueryLifecycleCanonicalizesAndFencesRevisions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SavedQueriesAreBoundedPhotoScopedFilteredAndNameSorted", SQLite: func(t *testing.T) {
			t.Helper()
			checkSavedQueriesAreBoundedPhotoScopedFilteredAndNameSorted(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSavedQueriesAreBoundedPhotoScopedFilteredAndNameSorted(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SavedQueryConcurrentSameNameCreateHasOneWinner", SQLite: func(t *testing.T) {
			t.Helper()
			checkSavedQueryConcurrentSameNameCreateHasOneWinner(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSavedQueryConcurrentSameNameCreateHasOneWinner(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SavedQueryConcurrentSameRevisionEditHasOneWinner", SQLite: func(t *testing.T) {
			t.Helper()
			checkSavedQueryConcurrentSameRevisionEditHasOneWinner(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSavedQueryConcurrentSameRevisionEditHasOneWinner(t, storetest.NewPostgresQueryStore)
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
