package peoplestore_test

import (
	"go.kenn.io/docbank/internal/storetest"
	"testing"
)

// backendSuites is the executable evidence inventory of this area, not a
// production capability switch. Each scenario runs once on each selected
// backend. Backend-specific cases keep their own fixtures; a copied catalog
// never qualifies its producer.
var backendSuites = []storetest.BackendSuite{
	{Name: "document-people", Postgres: "native operations", Scope: "Document-person inputs, immutable attribution publication, freshness, failure coverage and rebuilds; excludes general People discovery and public vault opening.", Scenarios: []storetest.BackendScenario{
		{Name: "RoleSearchCurrentPersonRelation", SQLite: checkRoleSearchCurrentPersonRelation, Postgres: nil},
		{Name: "AuthorityInputs", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleAuthorityInputs(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkDocumentPeopleAuthorityInputs(t, storetest.NewPostgresQueryStore) }},
		{Name: "EvidenceIDs", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleEvidenceIDs(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkDocumentPeopleEvidenceIDs(t, storetest.NewPostgresQueryStore) }},
		{Name: "Snapshots", SQLite: nil, Postgres: checkDocumentPeopleSnapshotsPostgres},
		{Name: "Rollback", SQLite: nil, Postgres: checkDocumentPeopleRollbackPostgres},
		{Name: "DocumentPeopleResolverInputsProvisionEligibleIdentityOnce", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleResolverInputsProvisionEligibleIdentityOnce(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleResolverInputsProvisionEligibleIdentityOnce(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleBoundsDerivedLabelsWithoutChangingEvidence", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleBoundsDerivedLabelsWithoutChangingEvidence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleBoundsDerivedLabelsWithoutChangingEvidence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleProvisioningKeepsPublishedVersionsCurrent", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleProvisioningKeepsPublishedVersionsCurrent(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleProvisioningKeepsPublishedVersionsCurrent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleNameAliasIsOnlyASuggestion", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleNameAliasIsOnlyASuggestion(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleNameAliasIsOnlyASuggestion(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleSkipsCandidateForControlCharacterAlias", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleSkipsCandidateForControlCharacterAlias(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleSkipsCandidateForControlCharacterAlias(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleReusedIdentitySuggestsOnlyActiveOwner", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleReusedIdentitySuggestsOnlyActiveOwner(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleReusedIdentitySuggestsOnlyActiveOwner(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleRetiredNameAliasKeepsUnassignedCandidate", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleRetiredNameAliasKeepsUnassignedCandidate(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleRetiredNameAliasKeepsUnassignedCandidate(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleDisplayOnlyActorRemainsUnresolved", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleDisplayOnlyActorRemainsUnresolved(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleDisplayOnlyActorRemainsUnresolved(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleLoadFailureHasNoPublishableInputs", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleLoadFailureHasNoPublishableInputs(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleLoadFailureHasNoPublishableInputs(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleDerivationDoesNotMutateAuditedAuthority", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleDerivationDoesNotMutateAuditedAuthority(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleDerivationDoesNotMutateAuditedAuthority(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleResolverInputsOpensNameOnlyCandidate", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleResolverInputsOpensNameOnlyCandidate(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleResolverInputsOpensNameOnlyCandidate(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleResolverInputsHonorsExternalUIDUnlink", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleResolverInputsHonorsExternalUIDUnlink(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleResolverInputsHonorsExternalUIDUnlink(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishDocumentPeopleRejectsChangedInputsBeforeWriting", SQLite: func(t *testing.T) {
			t.Helper()
			checkPublishDocumentPeopleRejectsChangedInputsBeforeWriting(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishDocumentPeopleRejectsChangedInputsBeforeWriting(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishDocumentPeopleReplayInputIdentity", SQLite: func(t *testing.T) { t.Helper(); checkPublishDocumentPeopleReplayInputIdentity(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishDocumentPeopleReplayInputIdentity(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFailureRemainsRetryableAndCannotEraseSuccess", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFailureRemainsRetryableAndCannotEraseSuccess(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFailureRemainsRetryableAndCannotEraseSuccess(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFailureReplacesOlderSuccessfulCoverage", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFailureReplacesOlderSuccessfulCoverage(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFailureReplacesOlderSuccessfulCoverage(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleReadsWithholdStaleAttributionAndRetainHistory", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleReadsWithholdStaleAttributionAndRetainHistory(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleReadsWithholdStaleAttributionAndRetainHistory(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleMembershipChangesInvalidateOnlyAffectedDocument", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleMembershipChangesInvalidateOnlyAffectedDocument(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleMembershipChangesInvalidateOnlyAffectedDocument(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleRebuildReplay", SQLite: func(t *testing.T) { t.Helper(); checkPeopleRebuildReplay(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPeopleRebuildReplay(t, storetest.NewPostgresQueryStore) }},
		{Name: "DocumentPeopleCoverageCountsCurrentVersionWaitingForEvents", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleCoverageCountsCurrentVersionWaitingForEvents(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleCoverageCountsCurrentVersionWaitingForEvents(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleRebuildWaitsForFailureRetryAndLateNodeRevision", SQLite: func(t *testing.T) {
			t.Helper()
			checkPeopleRebuildWaitsForFailureRetryAndLateNodeRevision(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleRebuildWaitsForFailureRetryAndLateNodeRevision(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleRebuildCountsFailureAfterNodeRevisionChanges", SQLite: func(t *testing.T) {
			t.Helper()
			checkPeopleRebuildCountsFailureAfterNodeRevisionChanges(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleRebuildCountsFailureAfterNodeRevisionChanges(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleRebuildStopsRetryingTerminalFailure", SQLite: func(t *testing.T) { t.Helper(); checkPeopleRebuildStopsRetryingTerminalFailure(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleRebuildStopsRetryingTerminalFailure(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "people-browsing", Postgres: "native operations", Scope: "Name and recent pages, Unicode prefixes, evidence visibility, identity labels and photo summaries.", Scenarios: []storetest.BackendScenario{
		{Name: "UnicodePrefixes", SQLite: func(t *testing.T) { t.Helper(); checkPeopleBrowseUnicode(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPeopleBrowseUnicode(t, storetest.NewPostgresQueryStore) }},
		{Name: "Snapshot", SQLite: nil, Postgres: checkPeopleBrowseSnapshotPostgres},
		{Name: "NameIndex", SQLite: nil, Postgres: checkPeopleBrowseNameIndexPostgres},
		{Name: "PeopleRecentFirstFollowsVisibleEvidence", SQLite: func(t *testing.T) { t.Helper(); checkPeopleRecentFirstFollowsVisibleEvidence(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleRecentFirstFollowsVisibleEvidence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleRecentIgnoresUnavailablePhotoEvidence", SQLite: func(t *testing.T) { t.Helper(); checkPeopleRecentIgnoresUnavailablePhotoEvidence(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleRecentIgnoresUnavailablePhotoEvidence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleRecentFirstAfterNaming", SQLite: func(t *testing.T) { t.Helper(); checkPeopleRecentFirstAfterNaming(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPeopleRecentFirstAfterNaming(t, storetest.NewPostgresQueryStore) }},
		{Name: "PeopleRecentPagingSkipsGroupsThatRiseAheadOfCursor", SQLite: func(t *testing.T) {
			t.Helper()
			checkPeopleRecentPagingSkipsGroupsThatRiseAheadOfCursor(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleRecentPagingSkipsGroupsThatRiseAheadOfCursor(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleByDisplayNameEvidenceVisibility", SQLite: func(t *testing.T) { t.Helper(); checkPeopleByDisplayNameEvidenceVisibility(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleByDisplayNameEvidenceVisibility(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleByDisplayNameOperatorCandidateAcceptance", SQLite: func(t *testing.T) { t.Helper(); checkPeopleByDisplayNameOperatorCandidateAcceptance(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleByDisplayNameOperatorCandidateAcceptance(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleByDisplayNameMatchesWordPrefixes", SQLite: func(t *testing.T) { t.Helper(); checkPeopleByDisplayNameMatchesWordPrefixes(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleByDisplayNameMatchesWordPrefixes(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeopleSearchIdentityLabelsRespectEvidenceVisibility", SQLite: func(t *testing.T) {
			t.Helper()
			checkPeopleSearchIdentityLabelsRespectEvidenceVisibility(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeopleSearchIdentityLabelsRespectEvidenceVisibility(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeoplePhotoSummary", SQLite: func(t *testing.T) { t.Helper(); checkPeoplePhotoSummary(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPeoplePhotoSummary(t, storetest.NewPostgresQueryStore) }},
		{Name: "PeoplePhotoSummaryEligibilityAcrossVisibilityAndOrder", SQLite: func(t *testing.T) {
			t.Helper()
			checkPeoplePhotoSummaryEligibilityAcrossVisibilityAndOrder(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeoplePhotoSummaryEligibilityAcrossVisibilityAndOrder(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeoplePhotoSummaryPairedSources", SQLite: func(t *testing.T) { t.Helper(); checkPeoplePhotoSummaryPairedSources(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeoplePhotoSummaryPairedSources(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PeoplePhotoSummarySharedPhotos", SQLite: func(t *testing.T) { t.Helper(); checkPeoplePhotoSummarySharedPhotos(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPeoplePhotoSummarySharedPhotos(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonNameSearchFollowsAuthority", SQLite: func(t *testing.T) { t.Helper(); checkPersonNameSearchFollowsAuthority(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonNameSearchFollowsAuthority(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "people-curation", Postgres: "native operations", Scope: "People, identities, custodians, candidates, face decisions, merge/split and undo; people-browsing covers discovery; document-people covers resolver production.", Scenarios: []storetest.BackendScenario{
		{Name: "FaceCandidateCurrentScope", SQLite: func(t *testing.T) { t.Helper(); checkFaceCandidateCurrentScope(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkFaceCandidateCurrentScope(t, storetest.NewPostgresQueryStore) }},
		{Name: "HiddenFaceCardCoverage", SQLite: func(t *testing.T) { t.Helper(); checkHiddenFaceCardCoverage(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkHiddenFaceCardCoverage(t, storetest.NewPostgresQueryStore) }},
		{Name: "Snapshots", SQLite: nil, Postgres: checkPeopleSnapshotsPostgres},
		{Name: "Rollback", SQLite: nil, Postgres: checkPeopleRollbackPostgres},
		{Name: "RetainedPackageCustody", SQLite: nil, Postgres: checkPeopleRetainedPackageCustodyPostgres},
		{Name: "PersonRevisionFence", SQLite: func(t *testing.T) { t.Helper(); checkPersonRevisionFence(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPersonRevisionFence(t, storetest.NewPostgresQueryStore) }},
		{Name: "PersonIdentityAuthorityAndSharedContactPoints", SQLite: func(t *testing.T) { t.Helper(); checkPersonIdentityAuthorityAndSharedContactPoints(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonIdentityAuthorityAndSharedContactPoints(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonEditsKeepOtherDocumentsCurrent", SQLite: func(t *testing.T) { t.Helper(); checkPersonEditsKeepOtherDocumentsCurrent(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonEditsKeepOtherDocumentsCurrent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "FaceDecisionGivesQueueSpaceToWaitingDocument", SQLite: func(t *testing.T) {
			t.Helper()
			checkFaceDecisionGivesQueueSpaceToWaitingDocument(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkFaceDecisionGivesQueueSpaceToWaitingDocument(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RetiringAPersonAdvancesBindingEpoch", SQLite: func(t *testing.T) { t.Helper(); checkRetiringAPersonAdvancesBindingEpoch(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRetiringAPersonAdvancesBindingEpoch(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonDetailResolvesAlias", SQLite: func(t *testing.T) { t.Helper(); checkPersonDetailResolvesAlias(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPersonDetailResolvesAlias(t, storetest.NewPostgresQueryStore) }},
		{Name: "RetirePersonTombstonesResolution", SQLite: func(t *testing.T) { t.Helper(); checkRetirePersonTombstonesResolution(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRetirePersonTombstonesResolution(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RetirePersonCutsOffInboundMergeAliases", SQLite: func(t *testing.T) { t.Helper(); checkRetirePersonCutsOffInboundMergeAliases(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRetirePersonCutsOffInboundMergeAliases(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RecordExternalUIDAliasesPreservesExistingHopBound", SQLite: func(t *testing.T) {
			t.Helper()
			checkRecordExternalUIDAliasesPreservesExistingHopBound(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRecordExternalUIDAliasesPreservesExistingHopBound(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonExternalIdentityLimitRejectsNewAndAllowsExistingUpdate", SQLite: func(t *testing.T) {
			t.Helper()
			checkPersonExternalIdentityLimitRejectsNewAndAllowsExistingUpdate(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonExternalIdentityLimitRejectsNewAndAllowsExistingUpdate(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonExternalIdentityForwardsAndHonorsUnlinkedTombstone", SQLite: func(t *testing.T) {
			t.Helper()
			checkPersonExternalIdentityForwardsAndHonorsUnlinkedTombstone(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonExternalIdentityForwardsAndHonorsUnlinkedTombstone(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RecordExternalUIDAliasesRetiresCurrentIdentity", SQLite: func(t *testing.T) { t.Helper(); checkRecordExternalUIDAliasesRetiresCurrentIdentity(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRecordExternalUIDAliasesRetiresCurrentIdentity(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "LinkExternalIdentityRejectsCurrentAlias", SQLite: func(t *testing.T) { t.Helper(); checkLinkExternalIdentityRejectsCurrentAlias(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkLinkExternalIdentityRejectsCurrentAlias(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonExternalCurrentIdentityRequiresAliasTransition", SQLite: func(t *testing.T) {
			t.Helper()
			checkPersonExternalCurrentIdentityRequiresAliasTransition(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonExternalCurrentIdentityRequiresAliasTransition(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonExternalIdentityCannotBeLinkedToAnotherPerson", SQLite: func(t *testing.T) {
			t.Helper()
			checkPersonExternalIdentityCannotBeLinkedToAnotherPerson(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonExternalIdentityCannotBeLinkedToAnotherPerson(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RecordExternalUIDAliasesRetargetsAfterSplit", SQLite: func(t *testing.T) { t.Helper(); checkRecordExternalUIDAliasesRetargetsAfterSplit(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRecordExternalUIDAliasesRetargetsAfterSplit(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonActorKeysPaginationValidatesCursor", SQLite: func(t *testing.T) { t.Helper(); checkPersonActorKeysPaginationValidatesCursor(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonActorKeysPaginationValidatesCursor(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RecordExternalUIDAliasesRejectsCycleAtomically", SQLite: func(t *testing.T) { t.Helper(); checkRecordExternalUIDAliasesRejectsCycleAtomically(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRecordExternalUIDAliasesRejectsCycleAtomically(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ActorKeysForPersonForwardsMergedPersonID", SQLite: func(t *testing.T) { t.Helper(); checkActorKeysForPersonForwardsMergedPersonID(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkActorKeysForPersonForwardsMergedPersonID(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CustodianPackageScopeKeepsDefaultAndRecordsSeparate", SQLite: func(t *testing.T) {
			t.Helper()
			checkCustodianPackageScopeKeepsDefaultAndRecordsSeparate(t, storetest.New)
		}, Postgres: nil},
		{Name: "CustodianAssignmentUsesRealVersion", SQLite: func(t *testing.T) { t.Helper(); checkCustodianAssignmentUsesRealVersion(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkCustodianAssignmentUsesRealVersion(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CustodianAdditionalRejectsDuplicateClaim", SQLite: func(t *testing.T) { t.Helper(); checkCustodianAdditionalRejectsDuplicateClaim(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkCustodianAdditionalRejectsDuplicateClaim(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CustodianCollectionAppliesOnlyToMembers", SQLite: func(t *testing.T) { t.Helper(); checkCustodianCollectionAppliesOnlyToMembers(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkCustodianCollectionAppliesOnlyToMembers(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CustodianCollectionRejectsCallerSuppliedProvenance", SQLite: func(t *testing.T) {
			t.Helper()
			checkCustodianCollectionRejectsCallerSuppliedProvenance(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkCustodianCollectionRejectsCallerSuppliedProvenance(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CustodiansIncludesRetiredPersonAsUnresolved", SQLite: func(t *testing.T) { t.Helper(); checkCustodiansIncludesRetiredPersonAsUnresolved(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkCustodiansIncludesRetiredPersonAsUnresolved(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CustodianMutationUsesRevisionFenceAndNullableCoordinates", SQLite: func(t *testing.T) {
			t.Helper()
			checkCustodianMutationUsesRevisionFenceAndNullableCoordinates(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkCustodianMutationUsesRevisionFenceAndNullableCoordinates(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CustodiansForVersionOrdersDocumentBeforeCollectionClaims", SQLite: func(t *testing.T) {
			t.Helper()
			checkCustodiansForVersionOrdersDocumentBeforeCollectionClaims(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkCustodiansForVersionOrdersDocumentBeforeCollectionClaims(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "ResolveCustodianPreservesSenderClaimAndResolvesAlias", SQLite: func(t *testing.T) {
			t.Helper()
			checkResolveCustodianPreservesSenderClaimAndResolvesAlias(t, storetest.New)
		}, Postgres: nil},
		{Name: "OperatorPackageCustodianDoesNotReplaceSenderPrimary", SQLite: func(t *testing.T) {
			t.Helper()
			checkOperatorPackageCustodianDoesNotReplaceSenderPrimary(t, storetest.New)
		}, Postgres: nil},
		{Name: "MergePersonsDeduplicatesAliasesAndReplaysReceipt", SQLite: func(t *testing.T) {
			t.Helper()
			checkMergePersonsDeduplicatesAliasesAndReplaysReceipt(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMergePersonsDeduplicatesAliasesAndReplaysReceipt(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MergePersonsRejectsMovedRecordsBeyondReceiptLimit", SQLite: func(t *testing.T) {
			t.Helper()
			checkMergePersonsRejectsMovedRecordsBeyondReceiptLimit(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMergePersonsRejectsMovedRecordsBeyondReceiptLimit(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MergeReceiptKeepsExternalTupleComponentsDistinct", SQLite: func(t *testing.T) {
			t.Helper()
			checkMergeReceiptKeepsExternalTupleComponentsDistinct(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMergeReceiptKeepsExternalTupleComponentsDistinct(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MergePersonsRejectsConflictingCurrentExternalUIDs", SQLite: func(t *testing.T) {
			t.Helper()
			checkMergePersonsRejectsConflictingCurrentExternalUIDs(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMergePersonsRejectsConflictingCurrentExternalUIDs(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MergePersonsPreservesExternalUIDTransitions", SQLite: func(t *testing.T) { t.Helper(); checkMergePersonsPreservesExternalUIDTransitions(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMergePersonsPreservesExternalUIDTransitions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MergePersonsRewritesAliasChainsToOneHop", SQLite: func(t *testing.T) { t.Helper(); checkMergePersonsRewritesAliasChainsToOneHop(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMergePersonsRewritesAliasChainsToOneHop(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SplitPersonMovesOnlyExplicitIdentitiesAndReplays", SQLite: func(t *testing.T) {
			t.Helper()
			checkSplitPersonMovesOnlyExplicitIdentitiesAndReplays(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSplitPersonMovesOnlyExplicitIdentitiesAndReplays(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "SplitPersonMovesCustodianAndExternalUID", SQLite: func(t *testing.T) { t.Helper(); checkSplitPersonMovesCustodianAndExternalUID(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkSplitPersonMovesCustodianAndExternalUID(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonSplitMissingAssertion", SQLite: func(t *testing.T) { t.Helper(); checkPersonSplitMissingAssertion(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPersonSplitMissingAssertion(t, storetest.NewPostgresQueryStore) }},
		{Name: "MergePersonsPreservesKeyFace", SQLite: func(t *testing.T) { t.Helper(); checkMergePersonsPreservesKeyFace(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkMergePersonsPreservesKeyFace(t, storetest.NewPostgresQueryStore) }},

		{Name: "DocumentPeopleFactsSensitiveUnresolvedActor", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleFactsSensitiveUnresolvedActor(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsSensitiveUnresolvedActor(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFactsCandidateQueueOverflow", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleFactsCandidateQueueOverflow(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsCandidateQueueOverflow(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFactsRetiredSender", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleFactsRetiredSender(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsRetiredSender(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFactsMergeResolvesCandidate", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleFactsMergeResolvesCandidate(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsMergeResolvesCandidate(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFactsLinkedCandidateAfterMergeAndSplit", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsLinkedCandidateAfterMergeAndSplit(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsLinkedCandidateAfterMergeAndSplit(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFactsRejectedCandidateKeepsName", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsRejectedCandidateKeepsName(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsRejectedCandidateKeepsName(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFactsSafeHiddenVisibilityUsesCallerSession", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsSafeHiddenVisibilityUsesCallerSession(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsSafeHiddenVisibilityUsesCallerSession(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentDateFactsNeverReturnsStaleClaims", SQLite: func(t *testing.T) { t.Helper(); checkDocumentDateFactsNeverReturnsStaleClaims(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentDateFactsNeverReturnsStaleClaims(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFactsPublicationAndFailure", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleFactsPublicationAndFailure(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsPublicationAndFailure(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFactsFiltersSensitiveEdge", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleFactsFiltersSensitiveEdge(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsFiltersSensitiveEdge(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentPeopleFactsAssertionsAndRetiredPerson", SQLite: func(t *testing.T) { t.Helper(); checkDocumentPeopleFactsAssertionsAndRetiredPerson(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentPeopleFactsAssertionsAndRetiredPerson(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "OpenCandidatesForVersionScopesOccurrences", SQLite: func(t *testing.T) {
			t.Helper()
			checkOpenCandidatesForVersionScopesOccurrences(t, false)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkOpenCandidatesForVersionScopesOccurrences(t, true)
		}},
		{Name: "OpenPersonCandidateReplaysDecisionAndSeparatesNewEvidence", SQLite: func(t *testing.T) {
			t.Helper()
			checkOpenPersonCandidateReplaysDecisionAndSeparatesNewEvidence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkOpenPersonCandidateReplaysDecisionAndSeparatesNewEvidence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DecidePersonCandidateLinksOnlyCapturedOccurrences", SQLite: func(t *testing.T) {
			t.Helper()
			checkDecidePersonCandidateLinksOnlyCapturedOccurrences(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDecidePersonCandidateLinksOnlyCapturedOccurrences(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DecidePersonCandidateCreatesCuratedPersonAtomically", SQLite: func(t *testing.T) {
			t.Helper()
			checkDecidePersonCandidateCreatesCuratedPersonAtomically(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDecidePersonCandidateCreatesCuratedPersonAtomically(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CandidateDecisionsAdvanceBindingEpochEvenWithoutNewAssertions", SQLite: func(t *testing.T) {
			t.Helper()
			checkCandidateDecisionsAdvanceBindingEpochEvenWithoutNewAssertions(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkCandidateDecisionsAdvanceBindingEpochEvenWithoutNewAssertions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "AssertDocumentPersonUsesRevisionFence", SQLite: func(t *testing.T) {
			t.Helper()
			checkAssertDocumentPersonUsesRevisionFence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkAssertDocumentPersonUsesRevisionFence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "OpenPersonCandidateReportsQueueCapacity", SQLite: func(t *testing.T) { t.Helper(); checkOpenPersonCandidateReportsQueueCapacity(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkOpenPersonCandidateReportsQueueCapacity(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CandidateAuthoritySurvivesPersonMerge", SQLite: func(t *testing.T) { t.Helper(); checkCandidateAuthoritySurvivesPersonMerge(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkCandidateAuthoritySurvivesPersonMerge(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CandidateRetirementPreservesAssertionsAndSupersedesSuggestions", SQLite: func(t *testing.T) {
			t.Helper()
			checkCandidateRetirementPreservesAssertionsAndSupersedesSuggestions(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkCandidateRetirementPreservesAssertionsAndSupersedesSuggestions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CandidateAssertionsMergeMatchingActions", SQLite: func(t *testing.T) { t.Helper(); checkCandidateAssertionsMergeMatchingActions(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkCandidateAssertionsMergeMatchingActions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "CandidateAuthorityPreventsMetadataImport", SQLite: func(t *testing.T) { t.Helper(); checkCandidateAuthorityPreventsMetadataImport(t, storetest.New) }, Postgres: nil},
		{Name: "CandidateLinksSkipPrunedVersions", SQLite: func(t *testing.T) { t.Helper(); checkCandidateLinksSkipPrunedVersions(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkCandidateLinksSkipPrunedVersions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonAssertionDeletionAdvancesBindingEpoch", SQLite: func(t *testing.T) { t.Helper(); checkPersonAssertionDeletionAdvancesBindingEpoch(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonAssertionDeletionAdvancesBindingEpoch(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "BrowserMergeHiddenCustodian", SQLite: func(t *testing.T) {
			t.Helper()
			checkBrowserMergeHiddenCustodian(t, storetest.New, []string{"document", "collection", "package", "package-snapshot", "package-record"})
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkBrowserMergeHiddenCustodian(t, storetest.NewPostgresQueryStore, []string{"document", "collection"})
		}},
		{Name: "BrowserMergeRequiresHiddenUnlock", SQLite: func(t *testing.T) { t.Helper(); checkBrowserMergeRequiresHiddenUnlock(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkBrowserMergeRequiresHiddenUnlock(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonFacePreviews", SQLite: func(t *testing.T) { t.Helper(); checkPersonFacePreviews(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPersonFacePreviews(t, storetest.NewPostgresQueryStore) }},
		{Name: "PersonFacePreviewsPreferAssignedSource", SQLite: func(t *testing.T) { t.Helper(); checkPersonFacePreviewsPreferAssignedSource(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonFacePreviewsPreferAssignedSource(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonPhotoPreviewSourceFollowsAssignment", SQLite: func(t *testing.T) { t.Helper(); checkPersonPhotoPreviewSourceFollowsAssignment(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonPhotoPreviewSourceFollowsAssignment(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "WholePhotoMarkCreatesPersonAtomically", SQLite: func(t *testing.T) { t.Helper(); checkWholePhotoMarkCreatesPersonAtomically(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkWholePhotoMarkCreatesPersonAtomically(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceManualNamesAndBoxValidation", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceManualNamesAndBoxValidation(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceManualNamesAndBoxValidation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceEarlierPeopleOnPairedFiles", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceEarlierPeopleOnPairedFiles(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceEarlierPeopleOnPairedFiles(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceMergeRetargetsDuplicateAssertions", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceMergeRetargetsDuplicateAssertions(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceMergeRetargetsDuplicateAssertions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceReplaysNamedFaceAfterPersonRetires", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceReplaysNamedFaceAfterPersonRetires(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceReplaysNamedFaceAfterPersonRetires(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceReplaysMergedPersonAfterSurvivorRetires", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceReplaysMergedPersonAfterSurvivorRetires(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceReplaysMergedPersonAfterSurvivorRetires(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceHiddenReadsAndWrites", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceHiddenReadsAndWrites(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPhotoFaceHiddenReadsAndWrites(t, storetest.NewPostgresQueryStore) }},
		{Name: "PhotoFaceAuditWritesFailClosed", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceAuditWritesFailClosed(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceAuditWritesFailClosed(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceBoxStaysStoredWhenPhotoRotationChanges", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceBoxStaysStoredWhenPhotoRotationChanges(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceBoxStaysStoredWhenPhotoRotationChanges(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceObservationTargetEligibility", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceObservationTargetEligibility(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceObservationTargetEligibility(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceReadIncludesSuppressedReference", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceReadIncludesSuppressedReference(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceReadIncludesSuppressedReference(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceGenericDepictedAuthorization", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceGenericDepictedAuthorization(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceGenericDepictedAuthorization(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MarkPersonInPhotoNamedRetryAfterMerge", SQLite: func(t *testing.T) { t.Helper(); checkMarkPersonInPhotoNamedRetryAfterMerge(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMarkPersonInPhotoNamedRetryAfterMerge(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionNameRetractUndo", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDecisionNameRetractUndo(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionNameRetractUndo(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionRejectDismissRename", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDecisionRejectDismissRename(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionRejectDismissRename(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionUndoFencesChangedRecords", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDecisionUndoFencesChangedRecords(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionUndoFencesChangedRecords(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionGroupedRejection", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDecisionGroupedRejection(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionGroupedRejection(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionUndoRejectsReusedPreviousKeyFace", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionUndoRejectsReusedPreviousKeyFace(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionUndoRejectsReusedPreviousKeyFace(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionWithdrawalMerge", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDecisionWithdrawalMerge(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionWithdrawalMerge(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionPhotoMarkMerge", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDecisionPhotoMarkMerge(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionPhotoMarkMerge(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionUndoClearRefusesRetiredPerson", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDecisionUndoClearRefusesRetiredPerson(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionUndoClearRefusesRetiredPerson(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceNamingPreservesReplayDigestsAndClearedPeople", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceNamingPreservesReplayDigestsAndClearedPeople(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceNamingPreservesReplayDigestsAndClearedPeople(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceCandidateAcceptanceClearsDecisions", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceCandidateAcceptanceClearsDecisions(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceCandidateAcceptanceClearsDecisions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionWithdrawalPreservesOpenSuggestion", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionWithdrawalPreservesOpenSuggestion(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionWithdrawalPreservesOpenSuggestion(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonAssertionSelectorsFilterBeforePaging", SQLite: func(t *testing.T) { t.Helper(); checkPersonAssertionSelectorsFilterBeforePaging(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonAssertionSelectorsFilterBeforePaging(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceCandidateReadsAndDecisionsRequireHiddenAccess", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceCandidateReadsAndDecisionsRequireHiddenAccess(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceCandidateReadsAndDecisionsRequireHiddenAccess(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionCandidateCapacity", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDecisionCandidateCapacity(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionCandidateCapacity(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceDecisionRepeatedGroupedDismissal", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceDecisionRepeatedGroupedDismissal(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceDecisionRepeatedGroupedDismissal(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonMergeBumpsAffectedFaceOnce", SQLite: func(t *testing.T) { t.Helper(); checkPersonMergeBumpsAffectedFaceOnce(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonMergeBumpsAffectedFaceOnce(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceMergeUnionsRejections", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceMergeUnionsRejections(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceMergeUnionsRejections(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceCandidateHistoryDoesNotFollowReusedFaceID", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceCandidateHistoryDoesNotFollowReusedFaceID(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceCandidateHistoryDoesNotFollowReusedFaceID(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "FaceCandidateRetainsMembershipForReusedFaceID", SQLite: func(t *testing.T) { t.Helper(); checkFaceCandidateRetainsMembershipForReusedFaceID(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkFaceCandidateRetainsMembershipForReusedFaceID(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PersonMergeIgnoresCandidateFromPrunedFaceVersion", SQLite: func(t *testing.T) {
			t.Helper()
			checkPersonMergeIgnoresCandidateFromPrunedFaceVersion(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPersonMergeIgnoresCandidateFromPrunedFaceVersion(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceMergeKeepsSurvivorSuggestion", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceMergeKeepsSurvivorSuggestion(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceMergeKeepsSurvivorSuggestion(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceNamingSupersedesOtherSuggestions", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceNamingSupersedesOtherSuggestions(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceNamingSupersedesOtherSuggestions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceWithdrawalUndoFencedByLaterRejection", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceWithdrawalUndoFencedByLaterRejection(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceWithdrawalUndoFencedByLaterRejection(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoFaceClearedKeyUndoIgnoresRequestPhoto", SQLite: func(t *testing.T) { t.Helper(); checkPhotoFaceClearedKeyUndoIgnoresRequestPhoto(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoFaceClearedKeyUndoIgnoresRequestPhoto(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "text-extraction", Postgres: "native operations", Scope: "Plain-text queue discovery, retries, results and rendition authority publication; excludes ranked search and recovery.", Scenarios: []storetest.BackendScenario{
		{Name: "PDFTextDiscovery", SQLite: func(t *testing.T) { t.Helper(); checkPDFTextDiscovery(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkPDFTextDiscovery(t, storetest.NewPostgresQueryStore) }},
		{Name: "HTMLDiscovery", SQLite: func(t *testing.T) { t.Helper(); checkHTMLDiscovery(t, storetest.New(t)) }, Postgres: func(t *testing.T) { t.Helper(); checkHTMLDiscovery(t, storetest.NewPostgresQueryStore(t)) }},
		{Name: "TextPublication", SQLite: nil, Postgres: checkTextPublicationPostgres},
		{Name: "TextChangedResult", SQLite: nil, Postgres: checkTextChangedResultPostgres},
		{Name: "TextPublicationRollback", SQLite: nil, Postgres: checkTextPublicationRollbackPostgres},
		{Name: "TextPurgeScopes", SQLite: nil, Postgres: checkTextPurgeScopesPostgres},
		{Name: "PendingAndFailedTextExtractions", SQLite: func(t *testing.T) { t.Helper(); checkPendingAndFailedTextExtractions(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkPendingAndFailedTextExtractions(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RecordExtractionNotifiesCurrentLiveNodesOnce", SQLite: func(t *testing.T) { t.Helper(); checkRecordExtractionNotifiesCurrentLiveNodesOnce(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkRecordExtractionNotifiesCurrentLiveNodesOnce(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "RecordExtractionRetiresFailureAfterLegacyMigration", SQLite: func(t *testing.T) {
			t.Helper()
			checkRecordExtractionRetiresFailureAfterLegacyMigration(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkRecordExtractionRetiresFailureAfterLegacyMigration(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PendingTextExtractionsSkipsSupersededQueuedContent", SQLite: func(t *testing.T) {
			t.Helper()
			checkPendingTextExtractionsSkipsSupersededQueuedContent(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPendingTextExtractionsSkipsSupersededQueuedContent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TextExtractionQueueDefersFailuresBehindReadyWork", SQLite: func(t *testing.T) {
			t.Helper()
			checkTextExtractionQueueDefersFailuresBehindReadyWork(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTextExtractionQueueDefersFailuresBehindReadyWork(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MigrateLegacyPlainTextRetryPreservesQueuedWork", SQLite: func(t *testing.T) { t.Helper(); checkMigrateLegacyPlainTextRetryPreservesQueuedWork(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkMigrateLegacyPlainTextRetryPreservesQueuedWork(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "email", Postgres: "native operations", Scope: "Native MIME inventories, body renditions, child documents, retention and relation reads; excludes plain-text extraction and recovery.", Scenarios: []storetest.BackendScenario{
		{Name: "EmailPublicationRollback", SQLite: nil, Postgres: checkEmailPublicationRollbackPostgres},
		{Name: "EmailPublicationBeginFailure", SQLite: nil, Postgres: checkEmailPublicationBeginFailurePostgres},
		{Name: "EmailBodyFirstPublicationMigratesLegacyText", SQLite: func(t *testing.T) { t.Helper(); checkEmailBodyFirstPublicationMigratesLegacyText(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailBodyFirstPublicationMigratesLegacyText(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailBodyPublication", SQLite: func(t *testing.T) { t.Helper(); checkEmailBodyPublication(t, storetest.New) }, Postgres: func(t *testing.T) { t.Helper(); checkEmailBodyPublication(t, storetest.NewPostgresQueryStore) }},

		{Name: "EmailDocumentsProcessingReportsServingRenditionOutcomes", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsProcessingReportsServingRenditionOutcomes(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsProcessingReportsServingRenditionOutcomes(t, storetest.NewPostgresQueryStore)
		}},

		{Name: "EmailPublicationSharesGenerationAndRetiresStaging", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailPublicationSharesGenerationAndRetiresStaging(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailPublicationSharesGenerationAndRetiresStaging(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailSupersededBeforeBodyPublication", SQLite: func(t *testing.T) { t.Helper(); checkEmailSupersededBeforeBodyPublication(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailSupersededBeforeBodyPublication(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailMissingStatesAndDeterministicRefusal", SQLite: func(t *testing.T) { t.Helper(); checkEmailMissingStatesAndDeterministicRefusal(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailMissingStatesAndDeterministicRefusal(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailPurgeSharedGenerationAndPendingSuppression", SQLite: func(t *testing.T) { t.Helper(); checkEmailPurgeSharedGenerationAndPendingSuppression(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailPurgeSharedGenerationAndPendingSuppression(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailTargetsKeysetRetriesPendingBodiesAndSuppressionWins", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailTargetsKeysetRetriesPendingBodiesAndSuppressionWins(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailTargetsKeysetRetriesPendingBodiesAndSuppressionWins(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailVersionPruneAndLastTrashLeaveOrphansForCollection", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailVersionPruneAndLastTrashLeaveOrphansForCollection(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailVersionPruneAndLastTrashLeaveOrphansForCollection(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailDocumentsPublicationRetryAndExactOccurrence", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsPublicationRetryAndExactOccurrence(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsPublicationRetryAndExactOccurrence(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailDocumentsAtomicStaleDestinationAndExplicitReuse", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsAtomicStaleDestinationAndExplicitReuse(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsAtomicStaleDestinationAndExplicitReuse(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailDocumentsExplicitRootAttachment", SQLite: func(t *testing.T) { t.Helper(); checkEmailDocumentsExplicitRootAttachment(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsExplicitRootAttachment(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailDocumentsDuplicateNamesBytesPartialAndAuditedCreation", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsDuplicateNamesBytesPartialAndAuditedCreation(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsDuplicateNamesBytesPartialAndAuditedCreation(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailDocumentsRetainReferencesAcrossTrashReprocessPruneAndPurge", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsRetainReferencesAcrossTrashReprocessPruneAndPurge(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsRetainReferencesAcrossTrashReprocessPruneAndPurge(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailDocumentsConcurrentReplayBoundedPagesAndRollback", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsConcurrentReplayBoundedPagesAndRollback(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsConcurrentReplayBoundedPagesAndRollback(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailDocumentsUnavailableOutcomesNeverCreateEmptyChildren", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsUnavailableOutcomesNeverCreateEmptyChildren(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsUnavailableOutcomesNeverCreateEmptyChildren(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "EmailDocumentsBulkPurgeSkipsRetainedInventory", SQLite: func(t *testing.T) { t.Helper(); checkEmailDocumentsBulkPurgeSkipsRetainedInventory(t, storetest.New) }, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsBulkPurgeSkipsRetainedInventory(t, storetest.NewPostgresQueryStore)
		}},

		{Name: "EmailDocumentsRepublishReleasedReceiptReportsConflict", SQLite: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsRepublishReleasedReceiptReportsConflict(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkEmailDocumentsRepublishReleasedReceiptReportsConflict(t, storetest.NewPostgresQueryStore)
		}},
	}},
	{Name: "metadata-events", Postgres: "native operations", Scope: "Source metadata, photo technical projections and document-event publication, attempts and rebuilds.", Scenarios: []storetest.BackendScenario{
		{Name: "SourceMetadataPhotoEffects", SQLite: nil, Postgres: checkSourceMetadataPhotoEffectsPostgres},
		{Name: "MetadataEventSnapshots", SQLite: nil, Postgres: checkMetadataEventSnapshotsPostgres},
		{Name: "MetadataPublicationRollback", SQLite: nil, Postgres: checkMetadataPublicationRollbackPostgres},
		{Name: "SourceMetadataRepublicationSelectsRecordedGeneration", SQLite: func(t *testing.T) {
			t.Helper()
			checkSourceMetadataRepublicationSelectsRecordedGeneration(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkSourceMetadataRepublicationSelectsRecordedGeneration(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "HistoricalSourceMetadataOmitsCurrentAttachmentFacts", SQLite: func(t *testing.T) {
			t.Helper()
			checkHistoricalSourceMetadataOmitsCurrentAttachmentFacts(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkHistoricalSourceMetadataOmitsCurrentAttachmentFacts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "TrashedSourceMetadataOmitsLiveAttachmentFacts", SQLite: func(t *testing.T) {
			t.Helper()
			checkTrashedSourceMetadataOmitsLiveAttachmentFacts(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkTrashedSourceMetadataOmitsLiveAttachmentFacts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "NodeSourceMetadataViewKeepsAttachmentCoordinatesTogether", SQLite: func(t *testing.T) {
			t.Helper()
			checkNodeSourceMetadataViewKeepsAttachmentCoordinatesTogether(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkNodeSourceMetadataViewKeepsAttachmentCoordinatesTogether(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MissingSourceMetadataTargetsAreFingerprintScopedAndResumable", SQLite: func(t *testing.T) {
			t.Helper()
			checkMissingSourceMetadataTargetsAreFingerprintScopedAndResumable(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMissingSourceMetadataTargetsAreFingerprintScopedAndResumable(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MissingSourceMetadataTargetsIncludeDistinctRetainedContent", SQLite: func(t *testing.T) {
			t.Helper()
			checkMissingSourceMetadataTargetsIncludeDistinctRetainedContent(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMissingSourceMetadataTargetsIncludeDistinctRetainedContent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoTechnicalMetadataRepublication", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoTechnicalMetadataRepublication(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoTechnicalMetadataRepublication(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PhotoTechnicalMetadataVersionBinding", SQLite: func(t *testing.T) {
			t.Helper()
			checkPhotoTechnicalMetadataVersionBinding(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPhotoTechnicalMetadataVersionBinding(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishDocumentEventsAcceptsCanonicalEmptyProjection", SQLite: func(t *testing.T) {
			t.Helper()
			checkPublishDocumentEventsAcceptsCanonicalEmptyProjection(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishDocumentEventsAcceptsCanonicalEmptyProjection(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishDocumentEventsFeedDetectsOutputChanges", SQLite: func(t *testing.T) {
			t.Helper()
			checkPublishDocumentEventsFeedDetectsOutputChanges(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishDocumentEventsFeedDetectsOutputChanges(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "PublishDocumentEventsRetainsActorEvidenceInProjections", SQLite: func(t *testing.T) {
			t.Helper()
			checkPublishDocumentEventsRetainsActorEvidenceInProjections(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkPublishDocumentEventsRetainsActorEvidenceInProjections(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentEventStateAndRecipeAreLazyAndIdempotent", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentEventStateAndRecipeAreLazyAndIdempotent(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentEventStateAndRecipeAreLazyAndIdempotent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "MissingDocumentEventTargetsUsesEpochRevisionAndUUIDCursor", SQLite: func(t *testing.T) {
			t.Helper()
			checkMissingDocumentEventTargetsUsesEpochRevisionAndUUIDCursor(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkMissingDocumentEventTargetsUsesEpochRevisionAndUUIDCursor(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentEventAttemptsFenceInputsAndStopTerminalRetry", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentEventAttemptsFenceInputsAndStopTerminalRetry(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentEventAttemptsFenceInputsAndStopTerminalRetry(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentEventRebuildReceiptIsAtomicAndIdempotent", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentEventRebuildReceiptIsAtomicAndIdempotent(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentEventRebuildReceiptIsAtomicAndIdempotent(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentEventBuildRefreshCountsCurrentTerminalAttempts", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentEventBuildRefreshCountsCurrentTerminalAttempts(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentEventBuildRefreshCountsCurrentTerminalAttempts(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "F10PublicationDirtiesOnlyWhenActiveHeadChanges", SQLite: func(t *testing.T) {
			t.Helper()
			checkF10PublicationDirtiesOnlyWhenActiveHeadChanges(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkF10PublicationDirtiesOnlyWhenActiveHeadChanges(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentEventPublicationRequiresCapturedManifestDigest", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentEventPublicationRequiresCapturedManifestDigest(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentEventPublicationRequiresCapturedManifestDigest(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentEventCoverageReportUsesOnlyFreshCurrentFileHeads", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentEventCoverageReportUsesOnlyFreshCurrentFileHeads(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentEventCoverageReportUsesOnlyFreshCurrentFileHeads(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "DocumentEventCoverageReportsFreshTerminalStates", SQLite: func(t *testing.T) {
			t.Helper()
			checkDocumentEventCoverageReportsFreshTerminalStates(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkDocumentEventCoverageReportsFreshTerminalStates(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "OlderCompleteReceiptCanCoexistWithNewerPendingCurrentCoverage", SQLite: func(t *testing.T) {
			t.Helper()
			checkOlderCompleteReceiptCanCoexistWithNewerPendingCurrentCoverage(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkOlderCompleteReceiptCanCoexistWithNewerPendingCurrentCoverage(t, storetest.NewPostgresQueryStore)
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
