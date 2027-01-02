package querystore_test

import (
	"go.kenn.io/docbank/internal/storetest"
	"testing"
)

// backendSuites is the executable evidence inventory of this area, not a
// production capability switch. Each scenario runs once on each selected
// backend. Backend-specific cases keep their own fixtures; a copied catalog
// never qualifies its producer.
var backendSuites = []storetest.BackendSuite{
	{Name: "document-catalog", Postgres: "native operations", Scope: "Live catalog pages and exact current document summaries; SQLite keeps its existing driver-matrix tests.", Scenarios: []storetest.BackendScenario{
		{Name: "DocumentCatalogSortsCurrentLiveFilesDeterministically", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogSortsCurrentLiveFilesDeterministically(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "CatalogPlan", SQLite: nil, Postgres: checkDocumentCatalogPlanPostgres},
		{Name: "BoundedTreePage", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogBoundedTreePage(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "Snapshot", SQLite: nil, Postgres: checkDocumentCatalogSnapshotPostgres},
		{Name: "PathBounds", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogRejectsUnboundedTraversal(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SourcePresent", SQLite: nil, Postgres: checkDocumentCatalogSourcePresentPostgres},
		{Name: "DerivedUploadsDoNotCountAsDocumentProcessing", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoDescriptionJobIsNeitherDocumentProcessingNorRebuildingCoverage(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "DocumentCatalogPaginationMatrix", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogPaginationMatrix(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentCatalogNormalizesPathPrefixAndUsesStableTies", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogNormalizesPathPrefixAndUsesStableTies(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "ResolveDocumentSummariesPreservesOrderAndRejectsStaleIdentity", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveDocumentSummariesPreservesOrderAndRejectsStaleIdentity(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "ResolveDocumentSummariesTracksLiveAncestors", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveDocumentSummariesTracksLiveAncestors(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "ResolveDocumentSummariesRejectsEntireStaleBatch", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveDocumentSummariesRejectsEntireStaleBatch(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "DocumentCatalogEmptyPagesHaveNoContinuations", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogEmptyPagesHaveNoContinuations(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "DocumentCatalogMaximumPathPositionTraversesBothDirections", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogMaximumPathPositionTraversesBothDirections(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "DocumentCatalogReturnsOnlySummaryProcessingAndActiveRenditionIdentity", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogReturnsOnlySummaryProcessingAndActiveRenditionIdentity(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "DocumentCatalogLatestProcessingStateUsesJobTransitionRecency", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogLatestProcessingStateUsesJobTransitionRecency(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "DocumentCatalogReturnsOnlyTheCurrentContentVersion", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogReturnsOnlyTheCurrentContentVersion(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "DocumentCatalogPreservesLongDirectoryNames", SQLite: nil, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentCatalogPreservesLongDirectoryNames(t, storetest.NewPostgresQueryStore(t))
		}},
	}},
	{Name: "lexical-search", Postgres: "native operations", Scope: "Document filename/current-text lexical retrieval, filtering, phrase/prefix queries, excerpts and result limits; native scoring differs from FTS5; excludes photo query compilation.", Scenarios: []storetest.BackendScenario{
		{Name: "PublishRenditionMigratesLegacyText", SQLite: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionMigratesLegacyText(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishRenditionMigratesLegacyText(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "LexicalGenerationReadSnapshotCannotMixPublicationEpochs", SQLite: func(t *testing.T) {
			t.Helper()
			checkLexicalGenerationReadSnapshotCannotMixPublicationEpochs(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkLexicalGenerationReadSnapshotCannotMixPublicationEpochs(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "LexicalSearchIndexes", SQLite: nil, Postgres: checkLexicalSearchIndexesPostgres},
		{Name: "LexicalExcerptsSnapshot", SQLite: nil, Postgres: checkLexicalExcerptsSnapshotPostgres},
		{Name: "LexicalExcerptsMarkStoredWords", SQLite: nil, Postgres: checkLexicalExcerptsMarkStoredWordsPostgres},
		{Name: "MatchExamplesInDocuments", SQLite: func(t *testing.T) { t.Helper(); checkMatchExamplesInDocuments(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkMatchExamplesInDocuments(t, storetest.NewPostgresQueryStore) }},
		{Name: "MatchExamplesInPeople", SQLite: func(t *testing.T) { t.Helper(); checkMatchExamplesInPeople(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkMatchExamplesInPeople(t, storetest.NewPostgresQueryStore) }},
		{Name: "PersonNamesWithNULMatchExactly", SQLite: func(t *testing.T) { t.Helper(); checkPersonNamesWithNULMatchExactly(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonNamesWithNULMatchExactly(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonFilterFollowsMatchRule", SQLite: func(t *testing.T) { t.Helper(); checkPersonFilterFollowsMatchRule(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPersonFilterFollowsMatchRule(t, storetest.NewPostgresQueryStore) }},

		{Name: "SearchTextCoverage", SQLite: func(t *testing.T) { t.Helper(); checkSearchTextCoverage(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkSearchTextCoverage(t, storetest.NewPostgresQueryStore) }},
		{Name: "SearchTextCoverageCandidateEvidence", SQLite: func(t *testing.T) { t.Helper(); checkSearchTextCoverageCandidateEvidence(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchTextCoverageCandidateEvidence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchTextCoverageLimitsEvidenceReads", SQLite: func(t *testing.T) { t.Helper(); checkSearchTextCoverageLimitsEvidenceReads(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchTextCoverageLimitsEvidenceReads(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchFindsLiveNodesOnly", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchFindsLiveNodesOnly(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchFindsLiveNodesOnly(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchPrefixAndRename", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchPrefixAndRename(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchPrefixAndRename(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchPreparedWordsAndPhrases", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchPreparedWordsAndPhrases(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchPreparedWordsAndPhrases(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchSurvivesOperatorInput", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchSurvivesOperatorInput(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchSurvivesOperatorInput(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchTieBreaksByName", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchTieBreaksByName(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchTieBreaksByName(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchPageReportsTruncation", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchPageReportsTruncation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchPageReportsTruncation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchPageFiltersNameAndContentMatchesByTag", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchPageFiltersNameAndContentMatchesByTag(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchPageFiltersNameAndContentMatchesByTag(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchPageFiltersCurrentMediaTypeWithParameters", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchPageFiltersCurrentMediaTypeWithParameters(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchPageFiltersCurrentMediaTypeWithParameters(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchPageFiltersDescendantsByStableDirectory", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchPageFiltersDescendantsByStableDirectory(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchPageFiltersDescendantsByStableDirectory(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchContentScopeFollowsMovedDirectories", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchContentScopeFollowsMovedDirectories(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchContentScopeFollowsMovedDirectories(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchPageFiltersByModificationTime", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchPageFiltersByModificationTime(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchPageFiltersByModificationTime(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchPageAllowsOnlyBoundedQuerylessFilters", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchPageAllowsOnlyBoundedQuerylessFilters(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchPageAllowsOnlyBoundedQuerylessFilters(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchExplainedLexicalCandidatesCitesActiveRenditionSegment", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedLexicalCandidatesCitesActiveRenditionSegment(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedLexicalCandidatesCitesActiveRenditionSegment(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchExplainedLexicalCandidatesIncludesNamePath", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedLexicalCandidatesIncludesNamePath(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedLexicalCandidatesIncludesNamePath(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchExplainedContentPathsFollowRankAndMoves", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedContentPathsFollowRankAndMoves(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedContentPathsFollowRankAndMoves(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchPathsPreserveResultOrder", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchPathsPreserveResultOrder(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchPathsPreserveResultOrder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchExplainedLexicalCandidatesBoundsLongNameExcerpt", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedLexicalCandidatesBoundsLongNameExcerpt(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedLexicalCandidatesBoundsLongNameExcerpt(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchExplainedLexicalCandidatesRanksFilteredNamesBeforeLimit", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedLexicalCandidatesRanksFilteredNamesBeforeLimit(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchExplainedLexicalCandidatesRanksFilteredNamesBeforeLimit(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchContentFollowsStableNameMatches", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchContentFollowsStableNameMatches(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchContentFollowsStableNameMatches(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchContentFirstDefaultParity", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstDefaultParity(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstDefaultParity(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchContentFirstPageBoundary", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstPageBoundary(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstPageBoundary(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchContentFirstFence", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstFence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstFence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchContentFirstNodeStates", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstNodeStates(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstNodeStates(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchContentFirstContentVersions", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstContentVersions(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstContentVersions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SearchContentFirstPriority", SQLite: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstPriority(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSearchContentFirstPriority(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "semantic-results", Postgres: "native operations", Scope: "Current original/chunk/image candidate resolution, scoped coverage, evidence revalidation and similar-document grouping; excludes lexical queries and face capture.", Scenarios: []storetest.BackendScenario{
		{Name: "SemanticResultsUseCurrentDerivedEvidence", SQLite: func(t *testing.T) {
			t.Helper()
			checkSemanticResultsUseCurrentDerivedEvidence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSemanticResultsUseCurrentDerivedEvidence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SemanticScopeFiltersAndExcerpts", SQLite: func(t *testing.T) {
			t.Helper()
			checkSemanticScopeFiltersAndExcerpts(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSemanticScopeFiltersAndExcerpts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SemanticResolutionSnapshot", SQLite: nil, Postgres: checkSemanticResolutionSnapshotPostgres},
		{Name: "SimilarSharedRowsExpandMembershipBeforeSourceExclusion", SQLite: func(t *testing.T) {
			t.Helper()
			checkSimilarSharedRowsExpandMembershipBeforeSourceExclusion(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSimilarSharedRowsExpandMembershipBeforeSourceExclusion(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SimilarDuplicateGroupUsesHighestScoringRepresentative", SQLite: func(t *testing.T) {
			t.Helper()
			checkSimilarDuplicateGroupUsesHighestScoringRepresentative(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSimilarDuplicateGroupUsesHighestScoringRepresentative(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SimilarMissingHeadBeforeLeaseAndSourceFenceBeforeCoverage", SQLite: func(t *testing.T) {
			t.Helper()
			checkSimilarMissingHeadBeforeLeaseAndSourceFenceBeforeCoverage(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSimilarMissingHeadBeforeLeaseAndSourceFenceBeforeCoverage(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SimilarOrdinarySemanticSearchPreservesIdenticalDocuments", SQLite: func(t *testing.T) {
			t.Helper()
			checkSimilarOrdinarySemanticSearchPreservesIdenticalDocuments(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSimilarOrdinarySemanticSearchPreservesIdenticalDocuments(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ResolveAndRevalidateSemanticCandidatesRespectScopeAndReportCoverage", SQLite: func(t *testing.T) {
			t.Helper()
			checkResolveAndRevalidateSemanticCandidatesRespectScopeAndReportCoverage(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveAndRevalidateSemanticCandidatesRespectScopeAndReportCoverage(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SelectedMediaEmbeddingBuildFence", SQLite: func(t *testing.T) {
			t.Helper()
			checkSelectedMediaEmbeddingBuildFence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSelectedMediaEmbeddingBuildFence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SelectedSemanticRowsAvailable", SQLite: func(t *testing.T) {
			t.Helper()
			checkSelectedSemanticRowsAvailable(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSelectedSemanticRowsAvailable(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ResolveAndRevalidateSemanticCandidatesIsolateSharedVectorSpaceAndCoverage", SQLite: func(t *testing.T) {
			t.Helper()
			checkResolveAndRevalidateSemanticCandidatesIsolateSharedVectorSpaceAndCoverage(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveAndRevalidateSemanticCandidatesIsolateSharedVectorSpaceAndCoverage(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ResolveSemanticCandidatesRejectsStaleSourceManifest", SQLite: func(t *testing.T) {
			t.Helper()
			checkResolveSemanticCandidatesRejectsStaleSourceManifest(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveSemanticCandidatesRejectsStaleSourceManifest(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RevalidateSearchCandidatesPreservesOrderAtTheCandidateLimit", SQLite: func(t *testing.T) {
			t.Helper()
			checkRevalidateSearchCandidatesPreservesOrderAtTheCandidateLimit(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRevalidateSearchCandidatesPreservesOrderAtTheCandidateLimit(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RevalidateSearchCandidatesRefreshesPathsAfterFiltering", SQLite: func(t *testing.T) {
			t.Helper()
			checkRevalidateSearchCandidatesRefreshesPathsAfterFiltering(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRevalidateSearchCandidatesRefreshesPathsAfterFiltering(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RevalidateSearchCandidatesAppliesCurrentScopeAndBlobEvidence", SQLite: func(t *testing.T) {
			t.Helper()
			checkRevalidateSearchCandidatesAppliesCurrentScopeAndBlobEvidence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRevalidateSearchCandidatesAppliesCurrentScopeAndBlobEvidence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "AcquireSemanticSearchAuthorityUsesStoredDescriptor", SQLite: func(t *testing.T) {
			t.Helper()
			checkAcquireSemanticSearchAuthorityUsesStoredDescriptor(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkAcquireSemanticSearchAuthorityUsesStoredDescriptor(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ResolveSemanticCandidatesPagesPastIneligibleNeighbors", SQLite: func(t *testing.T) {
			t.Helper()
			checkResolveSemanticCandidatesPagesPastIneligibleNeighbors(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkResolveSemanticCandidatesPagesPastIneligibleNeighbors(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "search-validity", Postgres: "native reads", Scope: "Reads direct in-scope validity; declaration writes remain SQLite-only.", Scenarios: []storetest.BackendScenario{
		{Name: "SearchValidity", SQLite: checkSearchValiditySQLite, Postgres: checkSearchValidityPostgres},
		{Name: "SearchValiditySnapshot", SQLite: nil, Postgres: checkSearchValiditySnapshotPostgres},
	}},
	{Name: "document-snapshots", Postgres: "native document workspaces", Scope: "Frozen document rows, structured selection and facets including media family, name and body terms, selected rendition mentions, person roles and saved run receipts. PDF fact filters use pdf-fact-search. NEAR uses SQLite.", Scenarios: []storetest.BackendScenario{
		{Name: "DocumentDatePublished", SQLite: func(t *testing.T) { t.Helper(); checkDocumentDateSearchPublishedEvent(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentDateSearchPublishedEvent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentDatePendingSort", SQLite: func(t *testing.T) { t.Helper(); checkDocumentDateSortKeepsPendingFileLast(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentDateSortKeepsPendingFileLast(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentDateAllDay", SQLite: func(t *testing.T) { t.Helper(); checkDocumentDateAllDayEventMatchesSecondDay(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentDateAllDayEventMatchesSecondDay(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "QueryDocumentIDs", SQLite: func(t *testing.T) { t.Helper(); checkQueryDocumentIDs(t, storetest.New(t)) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkQueryDocumentIDs(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "QueryPathReferences", SQLite: func(t *testing.T) { t.Helper(); checkQueryPathReferences(t, storetest.New(t)) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkQueryPathReferences(t, storetest.NewPostgresQueryStore(t))
		}},
		{Name: "DocumentSnapshotFrozenRowsAndReceipts", SQLite: func(t *testing.T) { t.Helper(); checkQuerySnapshotMaterializesFrozenRowsAndReceipts(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkQuerySnapshotMaterializesFrozenRowsAndReceipts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentSnapshotLexicalGenerationPinning", SQLite: func(t *testing.T) { t.Helper(); checkQuerySnapshotLexicalGenerationPinning(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkQuerySnapshotLexicalGenerationPinning(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentSnapshotSavedFacets", SQLite: func(t *testing.T) { t.Helper(); checkDocumentSnapshotSavedFacets(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkDocumentSnapshotSavedFacets(t, storetest.NewPostgresQueryStore) }},
		{Name: "DocumentSnapshotNativeTextCoverage", SQLite: func(t *testing.T) { t.Helper(); checkDocumentSnapshotNativeTextCoverage(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentSnapshotNativeTextCoverage(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentSnapshotLexicalTerms", SQLite: func(t *testing.T) { t.Helper(); checkDocumentSnapshotLexicalTerms(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkDocumentSnapshotLexicalTerms(t, storetest.NewPostgresQueryStore) }},
		{Name: "DocumentSnapshotLexicalNUL", SQLite: nil, Postgres: checkDocumentSnapshotLexicalNULPostgres},
		{Name: "DocumentSnapshotMediaFamilies", SQLite: func(t *testing.T) {
			t.Helper()
			checkMediaFamilyQueries(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMediaFamilyQueries(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentSnapshotRestoredMediaFamilies", SQLite: nil, Postgres: checkMediaFamilyRestorePostgres},
		{Name: "DocumentSnapshotPeopleFacet", SQLite: func(t *testing.T) { t.Helper(); checkRoleSearchMatchesAndPeopleFacet(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRoleSearchMatchesAndPeopleFacet(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentSnapshotPendingPeople", SQLite: func(t *testing.T) { t.Helper(); checkRoleSearchNegationWithPendingPeople(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRoleSearchNegationWithPendingPeople(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentSnapshotStructuredPeople", SQLite: func(t *testing.T) {
			t.Helper()
			checkRoleSearchSavedRunPreservesMergedDefinitionReceipt(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRoleSearchSavedRunPreservesMergedDefinitionReceipt(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentSnapshotMentionsSelectedRendition", SQLite: func(t *testing.T) { t.Helper(); checkRoleSearchMentionsSelectedRendition(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRoleSearchMentionsSelectedRendition(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "term-reports", Postgres: "native report preparation and history", Scope: "Frozen term matches and date evidence, exact selected versions, current attachment families, bounded history and metadata round trips.", Scenarios: []storetest.BackendScenario{
		{Name: "TermReportFrozenGenerationAndCurrentVersions", SQLite: func(t *testing.T) { t.Helper(); checkTermReportFrozenGenerationAndCurrentVersions(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkTermReportFrozenGenerationAndCurrentVersions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TermReportScopeAndEarliestAddition", SQLite: func(t *testing.T) { t.Helper(); checkTermReportScopeAndEarliestAddition(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkTermReportScopeAndEarliestAddition(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TermReportNativeTextProducesFrozenContentDate", SQLite: func(t *testing.T) { t.Helper(); checkTermReportNativeTextProducesFrozenContentDate(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkTermReportNativeTextProducesFrozenContentDate(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TermReportAllReadings", SQLite: func(t *testing.T) { t.Helper(); checkTermReportAllReadings(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkTermReportAllReadings(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TermReportMatchesSelectedProcessingProfile", SQLite: func(t *testing.T) { t.Helper(); checkTermReportMatchesSelectedProcessingProfile(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkTermReportMatchesSelectedProcessingProfile(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TermReportSelectedAdmission", SQLite: func(t *testing.T) { t.Helper(); checkTermReportSelectedAdmission(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkTermReportSelectedAdmission(t, storetest.NewPostgresQueryStore) }},
		{Name: "RefreshTermReportSelection", SQLite: func(t *testing.T) { t.Helper(); checkRefreshTermReportSelection(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkRefreshTermReportSelection(t, storetest.NewPostgresQueryStore) }},
		{Name: "TermReportFamilyFollowsSelectedChildToCurrentExternalParents", SQLite: func(t *testing.T) {
			t.Helper()
			checkTermReportFamilyFollowsSelectedChildToCurrentExternalParents(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTermReportFamilyFollowsSelectedChildToCurrentExternalParents(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TermReportHistoryRetainsReusableRequestAcrossMetadataRoundTrip", SQLite: func(t *testing.T) {
			t.Helper()
			checkTermReportHistoryRetainsReusableRequestAcrossMetadataRoundTrip(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTermReportHistoryRetainsReusableRequestAcrossMetadataRoundTrip(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TermReportHistoryBoundsRetentionAcrossRestore", SQLite: func(t *testing.T) { t.Helper(); checkTermReportHistoryBoundsRetentionAcrossRestore(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkTermReportHistoryBoundsRetentionAcrossRestore(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TermReportNativeTextBindsSelectedRow", SQLite: func(t *testing.T) { t.Helper(); checkTermReportNativeTextBindsSelectedRow(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkTermReportNativeTextBindsSelectedRow(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "pdf-fact-search", Postgres: "native PDF fact filters", Scope: "Current source evidence in document snapshots, saved runs and ordinary search. Logical restore rebuilds the PostgreSQL query projection.", Scenarios: []storetest.BackendScenario{
		{Name: "PDFFactSearchMatchesRecordedEvidence", SQLite: func(t *testing.T) {
			t.Helper()
			checkPDFFactSearchMatchesRecordedEvidence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPDFFactSearchMatchesRecordedEvidence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PDFFactSearchRestored", SQLite: nil, Postgres: checkPDFFactSearchRestoredPostgres},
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
