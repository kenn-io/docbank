package store_test

import (
	"bytes"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestVersionPruneBlobStatsBatchesCandidateHashes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	tx, err := s.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	// Finish before t.Context cancellation can start an asynchronous rollback.
	defer func() { require.NoError(t, tx.Rollback()) }()
	hashes := make([]string, 501)
	for index := range hashes {
		hashes[index] = fmt.Sprintf("%064x", index+1)
	}
	stats, err := store.VersionPruneBlobStatsTx(t.Context(), tx, hashes)
	require.NoError(t, err)
	assert.Empty(t, stats)
}

func TestPruneContentVersionsPreviewRunAndMetadataRoundTrip(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	created := storetest.MustFile(t, s, s.RootID(), "history.txt", storetest.FakeHash("a1"), 10, "text/plain")
	replaced, second := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.FakeHash("b2"), 20, "text/plain")
	replaced, current := storetest.MustReplace(t, s, created.ID, replaced.Revision, storetest.FakeHash("c3"), 30, "text/plain")

	_, beforePrune, err := s.VaultChanges(ctx, "", 500)
	require.NoError(t, err)
	preview, err := s.PruneContentVersions(ctx, created.ID, replaced.Revision,
		store.VersionPruneSelector{KeepNewest: 2}, false)
	require.NoError(t, err)
	assert.False(t, preview.Run)
	assert.False(t, preview.Changed)
	assert.Equal(t, int64(10), preview.LogicalBytes)
	assert.Equal(t, 1, preview.UniqueBlobs)
	assert.Equal(t, 1, preview.ReleasableBlobs)
	assert.Equal(t, int64(10), preview.ReleasableBytes)
	assert.Equal(t, 1, preview.LooseBlobsPendingGC)
	require.Len(t, preview.Candidates, 1)
	assert.Equal(t, created.CurrentVersionID, preview.Candidates[0].ID)
	changes, _, err := s.VaultChanges(ctx, beforePrune, 500)
	require.NoError(t, err)
	assert.Empty(t, changes, "dry runs must leave the feed unchanged")

	_, err = s.PruneContentVersions(ctx, created.ID, created.Revision,
		store.VersionPruneSelector{KeepNewest: 2}, true)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)

	receipt, err := s.PruneContentVersions(ctx, created.ID, replaced.Revision,
		store.VersionPruneSelector{KeepNewest: 2}, true)
	require.NoError(t, err)
	assert.True(t, receipt.Run)
	assert.True(t, receipt.Changed)
	assert.Equal(t, 1, receipt.DeletedVersions)
	assert.Equal(t, replaced.Revision+1, receipt.Node.Revision)
	assert.Equal(t, current.ID, receipt.Node.CurrentVersionID)
	assert.Nil(t, receipt.Checkpoint)
	changes, afterPrune, err := s.VaultChanges(ctx, beforePrune, 500)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Equal(t, "version_added", changes[0].Kind)
	assert.Equal(t, created.ID, changes[0].NodeID)
	assert.Equal(t, int64(4), changes[0].Revision)

	empty, err := s.PruneContentVersions(ctx, created.ID, receipt.Node.Revision,
		store.VersionPruneSelector{KeepNewest: 2}, true)
	require.NoError(t, err)
	assert.False(t, empty.Changed)
	changes, _, err = s.VaultChanges(ctx, afterPrune, 500)
	require.NoError(t, err)
	assert.Empty(t, changes, "empty candidate sets must leave the feed unchanged")
	_, err = s.ContentVersionByID(ctx, created.CurrentVersionID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	versions, total, err := s.ContentVersions(ctx, created.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, versions, 2)
	assert.Equal(t, current.ID, versions[0].ID)
	assert.Equal(t, second.ID, versions[1].ID)

	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	require.Len(t, unreachable, 1)
	assert.Equal(t, storetest.FakeHash("a1"), unreachable[0].Hash)

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	restoredNode := storetest.MustNodeAt(t, restored, "/history.txt")
	assert.Equal(t, receipt.Node.Revision, restoredNode.Revision)
	restoredVersions, restoredTotal, err := restored.ContentVersions(ctx, restoredNode.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, restoredTotal)
	assert.Equal(t, []string{current.ID, second.ID},
		[]string{restoredVersions[0].ID, restoredVersions[1].ID})
}

func TestPruneContentVersionsCancelsOrphanedRenditionJob(t *testing.T) {
	t.Parallel()
	checkPruneContentVersionsCancelsOrphanedRenditionJob(t, false)
}

func checkPruneContentVersionsCancelsOrphanedRenditionJob(t *testing.T, postgres bool) {
	t.Helper()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:version-prune")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	storetest.StageRenditionBuild(t, s, claim, profile, now)

	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.TestSHA256([]byte("pruned-job-current")), 24, "application/pdf")
	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	receipt, err := s.PruneContentVersions(ctx, node.ID, node.Revision,
		store.VersionPruneSelector{VersionIDs: []string{versions[0]}}, true)
	require.NoError(t, err)
	assert.Equal(t, 1, receipt.DeletedVersions)

	_, err = s.RenditionJobByID(ctx, job.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var waiters int
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM rendition_job_waiters WHERE job_id=$1`, job.ID,
	).Scan(&waiters))
	assert.Zero(t, waiters)
	var roots int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM current_rendition_roots
		WHERE root_id IN ($1,$2)`, processingstore.RenditionJobRootID("build", job.ID),
		processingstore.RenditionJobRootID("generation", job.ID)).Scan(&roots))
	assert.Zero(t, roots)
}

func TestPruneContentVersionKeepsCheckpointedProviderClaimWhileReselectingWaiter(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], profile)
	secondRequest := storetest.RenditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:remaining-waiter"
	storetest.GrantRenditionJobConsent(t, s, firstRequest)
	storetest.GrantRenditionJobConsent(t, s, secondRequest)
	job, firstWaiter := storetest.MustEnqueueRendition(t, s, firstRequest)
	_, secondWaiter := storetest.MustEnqueueRendition(t, s, secondRequest)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:ambiguous-prune")
	storetest.BeginRendition(t, s, claim, firstWaiter.ID, firstRequest, now)
	require.NoError(t, s.CheckpointRenditionProvider(
		ctx, claim, "active-provider-handle", now.Add(2*time.Second)))

	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("ambiguous-prune-current"), 25, "application/pdf")
	_, err := s.PruneContentVersions(ctx, node.ID, node.Revision,
		store.VersionPruneSelector{VersionIDs: []string{versions[0]}}, true)
	require.NoError(t, err)

	current, err := s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobRunning, current.State)
	assert.Equal(t, claim.Epoch, current.ClaimEpoch)
	assert.Empty(t, current.FailureCode)
	assert.Equal(t, 1, current.WaiterCount)
	var selectedWaiter string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT selected_waiter_id FROM rendition_jobs WHERE job_id=?`, job.ID,
	).Scan(&selectedWaiter))
	assert.Equal(t, secondWaiter.ID, selectedWaiter)
	_, err = s.ClaimRenditionJob(
		ctx, job.ID, "worker:concurrent-resume", now.Add(3*time.Second), time.Minute, nil)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobLeaseHeld)
	require.NoError(t,
		s.CheckpointRenditionProvider(ctx, claim, "late-provider-handle", now.Add(4*time.Second)))
}

func TestPruneContentVersionClearsDeletedAuthorityFromOperatorRequiredJob(t *testing.T) {
	t.Parallel()
	checkPruneContentVersionClearsDeletedAuthorityFromOperatorRequiredJob(t, false)
}

func checkPruneContentVersionClearsDeletedAuthorityFromOperatorRequiredJob(t *testing.T, postgres bool) {
	t.Helper()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:operator-required-prune")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	require.NoError(t, s.MarkRenditionJobOperatorRequired(
		ctx, claim, now.Add(2*time.Second)))

	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.TestSHA256([]byte("operator-required-prune-current")),
		27, "application/pdf")
	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	_, err := s.PruneContentVersions(ctx, node.ID, node.Revision,
		store.VersionPruneSelector{VersionIDs: []string{versions[0]}}, true)
	require.NoError(t, err)

	current, err := s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobOperatorRequired, current.State)
	assert.Equal(t, processingstore.RenditionFailureAmbiguous, current.FailureCode)
	var selected, grant, incarnation sql.NullString
	var revocationFence sql.NullInt64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT selected_waiter_id,authorization_grant_id,
		authorization_incarnation_id,authorization_revocation_fence
		FROM rendition_jobs WHERE job_id=$1`, job.ID).Scan(
		&selected, &grant, &incarnation, &revocationFence))
	assert.False(t, selected.Valid)
	assert.False(t, grant.Valid)
	assert.False(t, incarnation.Valid)
	assert.False(t, revocationFence.Valid)
	if postgres {
		storetest.CheckRetentionMetadata(t, s)
	} else {
		storetest.ExportMetadata(t, s)
	}
}

func TestPruneContentVersionRequeuesSharedStagedJobAndRetainsRoot(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], profile)
	secondRequest := storetest.RenditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:remaining-staged-waiter"
	storetest.GrantRenditionJobConsent(t, s, firstRequest)
	storetest.GrantRenditionJobConsent(t, s, secondRequest)
	job, firstWaiter := storetest.MustEnqueueRendition(t, s, firstRequest)
	_, secondWaiter := storetest.MustEnqueueRendition(t, s, secondRequest)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:staged-prune")
	storetest.BeginRendition(t, s, claim, firstWaiter.ID, firstRequest, now)
	storetest.StageRenditionBuild(t, s, claim, profile, now)

	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.TestSHA256([]byte("shared staged prune current")),
		26, "application/pdf")
	_, err := s.PruneContentVersions(ctx, node.ID, node.Revision,
		store.VersionPruneSelector{VersionIDs: []string{versions[0]}}, true)
	require.NoError(t, err)

	current, err := s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobQueued, current.State)
	assert.Equal(t, processingstore.RenditionPhaseBuildStaged, current.Phase)
	assert.Equal(t, 1, current.WaiterCount)
	var active bool
	var rootEpoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT active FROM current_rendition_roots
		WHERE root_id=?`, processingstore.RenditionJobRootID("build", job.ID)).Scan(&active))
	assert.True(t, active)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT fencing_token FROM current_rendition_roots
		WHERE root_id=?`, processingstore.RenditionJobRootID("build", job.ID)).Scan(&rootEpoch))
	assert.Equal(t, current.ClaimEpoch, rootEpoch)
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported),
		"requeue must preserve backup and audit root invariants")
	require.ErrorIs(t,
		s.MarkRenditionJobFailed(ctx, claim, processingstore.RenditionFailureTerminal, now.Add(3*time.Second)),
		processingstore.ErrRenditionJobFenced)

	reclaimed, err := s.ClaimRenditionJob(
		ctx, job.ID, "worker:remaining-staged-prune", now.Add(4*time.Second), time.Minute, nil)
	require.NoError(t, err)
	work, err := s.RenditionJobWorkByClaim(ctx, reclaimed, now.Add(4*time.Second))
	require.NoError(t, err)
	assert.Equal(t, secondWaiter.ID, work.Waiter.ID)
}

func TestPruneContentVersionRequeuesSafeFailedSharedJob(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code  processingstore.RenditionFailureCode
		phase processingstore.RenditionJobPhase
	}{
		{processingstore.RenditionFailureConsent, processingstore.RenditionPhaseBuildStaged},
		{processingstore.RenditionFailureStaleAuthority, processingstore.RenditionPhaseBuildStaged},
		{processingstore.RenditionFailurePDFPasswordRequired, processingstore.RenditionPhaseQueued},
	} {
		t.Run(string(tc.code), func(t *testing.T) {
			s, versions := storetest.NewRenditionCatalogFixture(t)
			ctx := t.Context()
			profile := storetest.CatalogProcessingProfile(t, false)
			firstRequest := storetest.RenditionJobTestRequest(versions[0], profile)
			secondRequest := storetest.RenditionJobTestRequest(versions[1], profile)
			secondRequest.Authorization.Principal = "operator:remaining-failed-waiter"
			storetest.GrantRenditionJobConsent(t, s, firstRequest)
			storetest.GrantRenditionJobConsent(t, s, secondRequest)
			job, firstWaiter := storetest.MustEnqueueRendition(t, s, firstRequest)
			_, secondWaiter := storetest.MustEnqueueRendition(t, s, secondRequest)
			claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:failed-staged-prune")
			work, err := s.RenditionJobWorkByClaim(ctx, claim, now.Add(time.Second))
			require.NoError(t, err)
			selectedRequest := firstRequest
			selectedPath := "/synthetic-source-a.pdf"
			remainingWaiter := secondWaiter
			if work.Waiter.ID == secondWaiter.ID {
				selectedRequest = secondRequest
				selectedPath = "/synthetic-source-b.pdf"
				remainingWaiter = firstWaiter
			}
			if tc.phase == processingstore.RenditionPhaseBuildStaged {
				_, err = s.BeginRenditionProvider(
					ctx, claim, work.Waiter.ID, now.Add(time.Second),
					storetest.RenditionJobTestSnapshot(selectedRequest))
				require.NoError(t, err)
				storetest.StageRenditionBuild(t, s, claim, profile, now)
			}
			require.NoError(t, s.MarkRenditionJobFailed(
				ctx, claim, tc.code, now.Add(3*time.Second)))

			node := storetest.MustNodeAt(t, s, selectedPath)
			node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.TestSHA256([]byte("failed staged prune current")),
				28, "application/pdf")
			_, err = s.PruneContentVersions(ctx, node.ID, node.Revision,
				store.VersionPruneSelector{VersionIDs: []string{selectedRequest.ContentVersionID}}, true)
			require.NoError(t, err)

			current, err := s.RenditionJobByID(ctx, job.ID)
			require.NoError(t, err)
			assert.Equal(t, processingstore.RenditionJobQueued, current.State)
			assert.Equal(t, tc.phase, current.Phase)
			assert.Empty(t, current.FailureCode)
			storetest.ExportMetadata(t, s)
			reclaimed, err := s.ClaimRenditionJob(
				ctx, job.ID, "worker:remaining-failed-staged", now.Add(4*time.Second), time.Minute, nil)
			require.NoError(t, err)
			reclaimedWork, err := s.RenditionJobWorkByClaim(
				ctx, reclaimed, now.Add(4*time.Second))
			require.NoError(t, err)
			assert.Equal(t, remainingWaiter.ID, reclaimedWork.Waiter.ID)
		})
	}
}

func TestPruneContentVersionClearsDeletedAuthorityFromTerminalFailedJob(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], profile)
	secondRequest := storetest.RenditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:remaining-terminal-waiter"
	storetest.GrantRenditionJobConsent(t, s, firstRequest)
	storetest.GrantRenditionJobConsent(t, s, secondRequest)
	job, _ := storetest.MustEnqueueRendition(t, s, firstRequest)
	storetest.MustEnqueueRendition(t, s, secondRequest)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:terminal-prune")
	work, err := s.RenditionJobWorkByClaim(ctx, claim, now.Add(time.Second))
	require.NoError(t, err)
	selectedRequest := firstRequest
	selectedPath := "/synthetic-source-a.pdf"
	if work.Waiter.ContentVersionID == secondRequest.ContentVersionID {
		selectedRequest = secondRequest
		selectedPath = "/synthetic-source-b.pdf"
	}
	require.NoError(t, s.MarkRenditionJobFailed(
		ctx, claim, processingstore.RenditionFailureTerminal, now.Add(2*time.Second)))

	node := storetest.MustNodeAt(t, s, selectedPath)
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.TestSHA256([]byte("terminal failed prune current")),
		29, "application/pdf")
	_, err = s.PruneContentVersions(ctx, node.ID, node.Revision,
		store.VersionPruneSelector{VersionIDs: []string{selectedRequest.ContentVersionID}}, true)
	require.NoError(t, err)

	current, err := s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobFailed, current.State)
	assert.Equal(t, processingstore.RenditionPhaseQueued, current.Phase)
	assert.Equal(t, processingstore.RenditionFailureTerminal, current.FailureCode)
	var selected, grant, incarnation sql.NullString
	var revocationFence sql.NullInt64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT selected_waiter_id,authorization_grant_id,
		authorization_incarnation_id,authorization_revocation_fence
		FROM rendition_jobs WHERE job_id=?`, job.ID).Scan(
		&selected, &grant, &incarnation, &revocationFence))
	assert.False(t, selected.Valid)
	assert.False(t, grant.Valid)
	assert.False(t, incarnation.Valid)
	assert.False(t, revocationFence.Valid)
	storetest.ExportMetadata(t, s)
}

func TestPruneSelectedWaiterReleasesRootsWhenOnlyRejectedWaitersRemain(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], profile)
	firstRequest.Authorization.Principal = "operator:first-prune-candidate"
	secondRequest := storetest.RenditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:second-prune-candidate"
	storetest.GrantRenditionJobConsent(t, s, firstRequest)
	storetest.GrantRenditionJobConsent(t, s, secondRequest)
	job, firstWaiter := storetest.MustEnqueueRendition(t, s, firstRequest)
	_, secondWaiter := storetest.MustEnqueueRendition(t, s, secondRequest)
	rejectedRequest, selectedRequest := firstRequest, secondRequest
	selectedWaiter := secondWaiter
	selectedPath := "/synthetic-source-b.pdf"
	if secondWaiter.ID < firstWaiter.ID {
		rejectedRequest, selectedRequest = secondRequest, firstRequest
		selectedWaiter = firstWaiter
		selectedPath = "/synthetic-source-a.pdf"
	}
	storetest.RevokeConsentFor(t, s, rejectedRequest.Authorization)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:rejected-sibling-prune")
	work, err := s.RenditionJobWorkByClaim(ctx, claim, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, selectedWaiter.ID, work.Waiter.ID)
	_, err = s.BeginRenditionProvider(ctx, claim, selectedWaiter.ID,
		now.Add(2*time.Second), storetest.RenditionJobTestSnapshot(selectedRequest))
	require.NoError(t, err)
	build := storetest.CatalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(ctx, claim, build, now.Add(3*time.Second)))

	node := storetest.MustNodeAt(t, s, selectedPath)
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.TestSHA256([]byte("rejected sibling prune current")),
		27, "application/pdf")
	_, err = s.PruneContentVersions(ctx, node.ID, node.Revision,
		store.VersionPruneSelector{VersionIDs: []string{selectedRequest.ContentVersionID}}, true)
	require.NoError(t, err)

	current, err := s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobFailed, current.State)
	assert.Equal(t, processingstore.RenditionPhaseQueued, current.Phase)
	var activeRoots int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM current_rendition_roots
		WHERE root_id IN (?,?) AND active=1`, processingstore.RenditionJobRootID("build", job.ID),
		processingstore.RenditionJobRootID("generation", job.ID)).Scan(&activeRoots))
	assert.Zero(t, activeRoots)
	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	storetest.ExportMetadata(t, s)
}

func TestPruneAmbiguousJobSourceStats(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		shared     int
		releasable int
		bytes      int64
	}{
		{"last source", 0, 1, 20},
		{"shared source", 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			file := storetest.MustFile(t, s, s.RootID(), "source.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
			if tc.shared > 0 {
				storetest.MustFile(t, s, s.RootID(), "copy.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
			}
			request := storetest.RenditionJobTestRequest(file.CurrentVersionID, storetest.CatalogProcessingProfile(t, false))
			job, waiter := storetest.QueueRendition(t, s, request)
			claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:prune-stats")
			storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
			require.NoError(t, s.MarkRenditionJobOperatorRequired(ctx, claim, now.Add(2*time.Second)))

			node, _ := storetest.MustReplace(t, s, file.ID, file.Revision, storetest.TestSHA256([]byte("replacement")), 11, "application/pdf")
			selector := store.VersionPruneSelector{VersionIDs: []string{file.CurrentVersionID}}
			for _, run := range []bool{false, true} {
				result, err := s.PruneContentVersions(ctx, node.ID, node.Revision, selector, run)
				require.NoError(t, err)
				assert.Equal(t, tc.shared, result.SharedBlobs, "run=%t", run)
				assert.Equal(t, tc.releasable, result.ReleasableBlobs, "run=%t", run)
				assert.Equal(t, tc.bytes, result.ReleasableBytes, "run=%t", run)
			}
		})
	}
}

func TestPruneSoleWaiterKeepsAmbiguousJobUntilLastSourceIsPruned(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	created := storetest.MustFile(t, s, s.RootID(), "single-waiter-source.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	other := storetest.MustFile(t, s, s.RootID(), "shared.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(created.CurrentVersionID, profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:sole-ambiguous-prune")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)

	node, _ := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.TestSHA256([]byte("sole-waiter-replacement")),
		21, "application/pdf")
	receipt, err := s.PruneContentVersions(ctx, node.ID, node.Revision,
		store.VersionPruneSelector{VersionIDs: []string{created.CurrentVersionID}}, true)
	require.NoError(t, err)
	assert.Equal(t, 1, receipt.SharedBlobs,
		"another version still uses the source")
	assert.Zero(t, receipt.ReleasableBlobs)
	assert.Zero(t, receipt.ReleasableBytes)
	current, err := s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobOperatorRequired, current.State)
	assert.Zero(t, current.WaiterCount)

	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	for _, candidate := range unreachable {
		assert.NotEqual(t, storetest.CatalogSourceHash, candidate.Hash,
			"an ambiguous tombstone retains exact source authority")
	}
	page, err := s.UnreachableBlobsPageFrom(ctx, nil, 100)
	require.NoError(t, err)
	for _, candidate := range page.Items {
		assert.NotEqual(t, storetest.CatalogSourceHash, candidate.Hash,
			"paged GC eligibility is shared by loose and packed storage")
	}
	storetest.MustExec(t, s.DB, `INSERT INTO derivative_blob_purge_pending(blob_hash) VALUES(?)`, storetest.CatalogSourceHash)
	exactPurge, err := s.UnreachableDerivativePurgeBlobs(ctx)
	require.NoError(t, err)
	assert.Empty(t, exactPurge,
		"exact derivative GC must retain source authority for an ambiguous job")

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	restoredJob, err := restored.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobOperatorRequired, restoredJob.State)
	assert.Zero(t, restoredJob.WaiterCount)

	retryFile := storetest.MustFile(t, restored, restored.RootID(), "same-source-retry.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	retryRequest := request
	retryRequest.ContentVersionID = retryFile.CurrentVersionID
	storetest.GrantRenditionJobConsent(t, restored, retryRequest)
	_, _, err = restored.EnqueueRenditionJob(ctx, retryRequest)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobOperatorRequired,
		"metadata restore must not join or restart a zero-waiter ambiguity fence")

	replacement, _ := storetest.MustReplace(t, s, other.ID, other.Revision, storetest.TestSHA256([]byte("other replacement")), 21, "application/pdf")
	_, err = s.PruneContentVersions(ctx, other.ID, replacement.Revision, store.VersionPruneSelector{VersionIDs: []string{other.CurrentVersionID}}, true)
	require.NoError(t, err)
	_, err = s.RenditionJobByID(ctx, job.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPruneSoleWaiterKeepsRetriedProviderResumeFence(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:retried-provider-prune")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	require.NoError(t, s.CheckpointRenditionProvider(
		ctx, claim, "retained-provider-handle", now.Add(2*time.Second)))
	require.NoError(t, s.MarkRenditionJobRetry(
		ctx, claim, processingstore.RenditionFailureTransient,
		now.Add(3*time.Second), now.Add(4*time.Second)))

	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.TestSHA256([]byte("retried-provider-prune-current")),
		21, "application/pdf")
	_, err := s.PruneContentVersions(ctx, node.ID, node.Revision,
		store.VersionPruneSelector{VersionIDs: []string{versions[0]}}, true)
	require.NoError(t, err)

	current, err := s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobOperatorRequired, current.State)
	assert.Equal(t, processingstore.RenditionPhaseProvider, current.Phase)
	assert.Equal(t, processingstore.RenditionFailureAmbiguous, current.FailureCode)
	var resumeHandle string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT provider_resume_handle FROM rendition_jobs WHERE job_id=?`, job.ID,
	).Scan(&resumeHandle))
	assert.Equal(t, "retained-provider-handle", resumeHandle)

	retryRequest := storetest.RenditionJobTestRequest(versions[1], profile)
	retryRequest.Authorization.Principal = "operator:retry-after-prune"
	retryRequest.ExplicitStart = true
	retryRequest.RetryUnknownOutcome = true
	storetest.GrantRenditionJobConsent(t, s, retryRequest)
	_, _, err = s.EnqueueRenditionJob(ctx, retryRequest)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobOperatorRequired,
		"fresh consent must not resubmit a provider operation with a durable handle")
}

func TestPruneContentVersionsRetainsDependenciesAndCheckpointsAllPrior(t *testing.T) {
	t.Parallel()
	checkPruneContentVersionsRetainsDependenciesAndCheckpointsAllPrior(t, false)
}

func checkPruneContentVersionsRetainsDependenciesAndCheckpointsAllPrior(t *testing.T, postgres bool) {
	t.Helper()
	s := storetest.New(t)
	ctx := t.Context()
	created := storetest.MustFile(t, s, s.RootID(), "reverted.txt", storetest.FakeHash("d4"), 40, "text/plain")
	replaced, replacement := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.FakeHash("e5"), 50, "text/markdown")
	reverted, revertVersion, _, err := s.RevertContent(
		ctx, created.ID, replaced.Revision, created.CurrentVersionID,
	)
	require.NoError(t, err)

	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	protected, err := s.PruneContentVersions(ctx, created.ID, reverted.Revision,
		store.VersionPruneSelector{VersionIDs: []string{created.CurrentVersionID}}, false)
	require.NoError(t, err)
	assert.Empty(t, protected.Candidates)
	require.Len(t, protected.DependencyRetained, 1)
	assert.Equal(t, created.CurrentVersionID, protected.DependencyRetained[0].ID)
	unchanged, err := s.PruneContentVersions(ctx, created.ID, reverted.Revision,
		store.VersionPruneSelector{VersionIDs: []string{created.CurrentVersionID}}, true)
	require.NoError(t, err)
	assert.False(t, unchanged.Changed)
	assert.Equal(t, reverted.Revision, unchanged.Node.Revision)

	preview, err := s.PruneContentVersions(ctx, created.ID, reverted.Revision,
		store.VersionPruneSelector{AllPrior: true}, false)
	require.NoError(t, err)
	assert.True(t, preview.CheckpointRequired)
	assert.Len(t, preview.Candidates, 3)
	assert.Equal(t, int64(130), preview.LogicalBytes)
	assert.Equal(t, 2, preview.UniqueBlobs)
	assert.Equal(t, 1, preview.SharedBlobs,
		"the checkpoint keeps the current/reverted blob reachable")
	assert.Equal(t, 1, preview.ReleasableBlobs)
	assert.Equal(t, int64(50), preview.LooseBytesPendingGC)

	receipt, err := s.PruneContentVersions(ctx, created.ID, reverted.Revision,
		store.VersionPruneSelector{AllPrior: true}, true)
	require.NoError(t, err)
	assert.True(t, receipt.Changed)
	assert.Equal(t, 3, receipt.DeletedVersions)
	require.NotNil(t, receipt.Checkpoint)
	assert.Equal(t, "content_replace", receipt.Checkpoint.TransitionKind)
	assert.Nil(t, receipt.Checkpoint.SourceVersionID)
	assert.Equal(t, created.BlobHash, receipt.Checkpoint.BlobHash)
	assert.Equal(t, reverted.Revision+1, receipt.Node.Revision)
	assert.Equal(t, receipt.Checkpoint.ID, receipt.Node.CurrentVersionID)

	versions, total, err := s.ContentVersions(ctx, created.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, versions, 1)
	assert.Equal(t, receipt.Checkpoint.ID, versions[0].ID)
	for _, id := range []string{created.CurrentVersionID, replacement.ID, revertVersion.ID} {
		_, err = s.ContentVersionByID(ctx, id)
		require.ErrorIs(t, err, corestore.ErrNotFound)
	}
	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	require.Len(t, unreachable, 1)
	assert.Equal(t, replacement.BlobHash, unreachable[0].Hash)
}

func TestPruneContentVersionsRemovesRenditionAttachment(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	versions, profiles, _ := storetest.SeedProcessingMetadataCatalog(t, s)
	node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	replaced, _ := storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("f7"), 21, "application/pdf")

	receipt, err := s.PruneContentVersions(
		t.Context(), node.ID, replaced.Revision,
		store.VersionPruneSelector{VersionIDs: []string{versions[0]}}, true,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, receipt.DeletedVersions)
	_, err = s.ActiveRendition(t.Context(), versions[0], profiles[0].Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPruneContentVersionsAccountsForVisualPreviewOutputs(t *testing.T) {
	t.Parallel()
	checkPruneContentVersionsAccountsForVisualPreviewOutputs(t, false)
}

func checkPruneContentVersionsAccountsForVisualPreviewOutputs(t *testing.T, postgres bool) {
	t.Helper()
	s := storetest.New(t)
	ctx := t.Context()
	created := storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("91"), 10, "image/jpeg")
	_, err := s.PublishVisualPreview(ctx, created.CurrentVersionID,
		storetest.ReadyVisualPreview(t, created.BlobHash, storetest.FakeHash("92"), 8),
		&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 8})
	require.NoError(t, err)

	replaced, historical := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.FakeHash("93"), 20, "image/jpeg")
	_, err = s.PublishVisualPreview(ctx, historical.ID,
		storetest.ReadyVisualPreview(t, historical.BlobHash, storetest.FakeHash("94"), 9),
		&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)

	current, currentVersion := storetest.MustReplace(t, s, created.ID, replaced.Revision, storetest.FakeHash("95"), 30, "image/jpeg")
	_, err = s.PublishVisualPreview(ctx, currentVersion.ID,
		storetest.ReadyVisualPreview(t, currentVersion.BlobHash, storetest.FakeHash("94"), 9),
		&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)

	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	preview, err := s.PruneContentVersions(ctx, created.ID, current.Revision,
		store.VersionPruneSelector{KeepNewest: 1}, false)
	require.NoError(t, err)
	assert.Equal(t, 4, preview.UniqueBlobs)
	assert.Equal(t, 1, preview.SharedBlobs)
	assert.Equal(t, 3, preview.ReleasableBlobs)
	assert.Equal(t, int64(38), preview.ReleasableBytes)
	assert.Equal(t, 3, preview.LooseBlobsPendingGC)
	assert.Equal(t, int64(38), preview.LooseBytesPendingGC)

	receipt, err := s.PruneContentVersions(ctx, created.ID, current.Revision,
		store.VersionPruneSelector{KeepNewest: 1}, true)
	require.NoError(t, err)
	assert.Equal(t, preview.UniqueBlobs, receipt.UniqueBlobs)
	assert.Equal(t, preview.SharedBlobs, receipt.SharedBlobs)
	assert.Equal(t, preview.ReleasableBlobs, receipt.ReleasableBlobs)
	assert.Equal(t, preview.ReleasableBytes, receipt.ReleasableBytes)

	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.Contains(t, unreachable, auditstore.BlobInfo{Hash: storetest.FakeHash("92"), Size: 8})
	assert.NotContains(t, unreachable, auditstore.BlobInfo{Hash: storetest.FakeHash("94"), Size: 9})
}

func TestPruneContentVersionsAccountsForPageImages(t *testing.T) {
	t.Parallel()
	checkPruneContentVersionsAccountsForPageImages(t, false)
}

func checkPruneContentVersionsAccountsForPageImages(t *testing.T, postgres bool) {
	t.Helper()
	s := storetest.New(t)
	ctx := t.Context()
	historical := storetest.PageStoreRequest(t, s)
	current, _ := storetest.MustReplace(t, s, historical.NodeID, historical.Revision,
		storetest.FakeHash("d1"), 20, "application/pdf")
	historical.Revision = current.Revision
	currentRequest := historical
	currentRequest.Source.VersionID = current.CurrentVersionID
	currentRequest.Source.SHA256 = current.BlobHash
	currentRequest.Source.Size = current.Size
	recipe := storetest.PageStoreRecipe()
	for index, request := range []processingstore.PageJobRequest{historical, currentRequest} {
		_, err := s.QueuePageJob(ctx, fmt.Sprintf("00000000-0000-4000-8000-%012d", index+1), request)
		require.NoError(t, err)
		claim, err := s.ClaimPageJob(ctx)
		require.NoError(t, err)
		frames := storetest.PageStoreFrames(t, request)
		require.NoError(t, s.PublishPageFrames(ctx, claim, frames))
		for _, frame := range frames {
			image := storetest.PageStoreImage(t, frame, recipe)
			if index == 0 && frame.Page == 1 {
				image.SHA256 = storetest.FakeHash("c2")
			}
			require.NoError(t, s.PublishPageImage(ctx, claim, image, recipe,
				&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: image.Size}))
		}
		require.NoError(t, s.FinishPageJob(ctx, claim, processingstore.PageJobCompleted, ""))
	}
	addTestPack(t, s, "page-image-pack", 1, 6, corestore.NowRFC3339())
	addTestPackEntry(t, s, storetest.FakeHash("c2"), "page-image-pack", 0, 6, 10)
	storetest.MustExec(t, s.DB, `UPDATE blob_locations SET kind='packed',encoding=NULL,stored_size=6
		WHERE blob_hash=$1 AND store_id=$2`, storetest.FakeHash("c2"), s.PrimaryStoreID)

	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	for _, run := range []bool{false, true} {
		result, err := s.PruneContentVersions(ctx, current.ID, current.Revision,
			store.VersionPruneSelector{KeepNewest: 1}, run)
		require.NoError(t, err)
		assert.Equal(t, 3, result.UniqueBlobs)
		assert.Equal(t, 1, result.SharedBlobs)
		assert.Equal(t, 2, result.ReleasableBlobs)
		assert.Equal(t, int64(133), result.ReleasableBytes)
		assert.Equal(t, 1, result.LooseBlobsPendingGC)
		assert.Equal(t, int64(123), result.LooseBytesPendingGC)
		assert.Equal(t, 1, result.PackedBlobsPendingRepack)
		assert.Equal(t, int64(6), result.PackedBytesPendingRepack)
	}
	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.Contains(t, unreachable, auditstore.BlobInfo{Hash: storetest.FakeHash("c2"), Size: 10})
	assert.NotContains(t, unreachable, auditstore.BlobInfo{Hash: storetest.FakeHash("c1"), Size: 10})
}

func TestPruneContentVersionsReportsPackedAndSharedConsequences(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	created := storetest.MustFile(t, s, s.RootID(), "packed.txt", storetest.FakeHash("f6"), 60, "text/plain")
	replaced, packedVersion := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.FakeHash("a7"), 70, "text/plain")
	replaced, _ = storetest.MustReplace(t, s, created.ID, replaced.Revision, storetest.FakeHash("b8"), 80, "text/plain")
	storetest.MustFile(t, s, s.RootID(), "shared.txt", created.BlobHash, created.Size, "text/plain")
	addTestPack(t, s, "pack-test", 1, 17, corestore.NowRFC3339())
	addTestPackEntry(t, s, packedVersion.BlobHash, "pack-test", 0, 17, packedVersion.Size)
	storetest.MustExec(t, s.DB, `
		UPDATE blob_locations
		SET kind='packed',encoding=NULL,stored_size=17
		WHERE blob_hash=? AND store_id=?`, packedVersion.BlobHash, s.PrimaryStoreID)

	preview, err := s.PruneContentVersions(ctx, created.ID, replaced.Revision,
		store.VersionPruneSelector{KeepNewest: 1}, false)
	require.NoError(t, err)
	assert.Len(t, preview.Candidates, 2)
	assert.Equal(t, 2, preview.UniqueBlobs)
	assert.Equal(t, 1, preview.SharedBlobs)
	assert.Equal(t, 1, preview.ReleasableBlobs)
	assert.Equal(t, 1, preview.PackedBlobsPendingRepack)
	assert.Equal(t, int64(17), preview.PackedBytesPendingRepack)
	assert.Zero(t, preview.LooseBytesPendingGC)
}

func TestPruneContentVersionsReportsMixedLocationsAcrossStores(t *testing.T) {
	t.Parallel()
	checkPruneContentVersionsReportsMixedLocationsAcrossStores(t, false)
}

func checkPruneContentVersionsReportsMixedLocationsAcrossStores(t *testing.T, postgres bool) {
	t.Helper()
	s := storetest.New(t)
	ctx := t.Context()
	created := storetest.MustFile(t, s, s.RootID(), "mixed.txt", storetest.FakeHash("d7"), 60, "text/plain")
	replaced, historical := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.FakeHash("e8"), 70, "text/plain")
	current, _ := storetest.MustReplace(t, s, created.ID, replaced.Revision, storetest.FakeHash("f9"), 80, "text/plain")

	addTestPack(t, s, "mixed-pack", 1, 17, corestore.NowRFC3339())
	addTestPackEntry(t, s, historical.BlobHash, "mixed-pack", 0, 17, historical.Size)
	storetest.MustExec(t, s.DB, `
		UPDATE blob_locations
		SET kind='packed',encoding=NULL,stored_size=17
		WHERE blob_hash=$1 AND store_id=$2`, historical.BlobHash, s.PrimaryStoreID)
	const secondaryID = "40000000-0000-4000-8000-000000000001"
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_stores(
			store_id,name,kind,role,lifecycle,binding,ownership_epoch,created_at
		) VALUES($1, 'archive', 'filesystem', 'secondary', 'active', 'archive', $2, $3)`,
		secondaryID, "40000000-0000-4000-8000-000000000002", corestore.NowRFC3339())
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES($1, $2, $3, 'loose', 'zstd', 11, 1)`, historical.BlobHash, secondaryID,
		"40000000-0000-4000-8000-000000000003")

	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	preview, err := s.PruneContentVersions(ctx, created.ID, current.Revision,
		store.VersionPruneSelector{VersionIDs: []string{historical.ID}}, false)
	require.NoError(t, err)
	assert.Equal(t, 1, preview.ReleasableBlobs)
	assert.Equal(t, 1, preview.LooseBlobsPendingGC)
	assert.Equal(t, int64(11), preview.LooseBytesPendingGC)
	assert.Equal(t, 1, preview.PackedBlobsPendingRepack)
	assert.Equal(t, int64(17), preview.PackedBytesPendingRepack)
	assert.Equal(t, 1, preview.MixedBlobsPendingMaintenance)
}

func TestPruneContentVersionsValidatesSelectorsAndTargets(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", storetest.FakeHash("c9"), 90, "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", storetest.FakeHash("da"), 100, "text/plain")

	for name, selector := range map[string]store.VersionPruneSelector{
		"none":       {},
		"several":    {KeepNewest: 1, AllPrior: true},
		"zero age":   {OlderThan: 0},
		"negative":   {KeepNewest: -1},
		"too many":   {VersionIDs: make([]string, store.MaxVersionPruneIDs+1)},
		"duplicate":  {VersionIDs: []string{second.CurrentVersionID, second.CurrentVersionID}},
		"invalid id": {VersionIDs: []string{"not-a-uuid"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, pruneErr := s.PruneContentVersions(ctx, second.ID, second.Revision, selector, false)
			require.Error(t, pruneErr)
		})
	}
	_, err := s.PruneContentVersions(ctx, second.ID, second.Revision,
		store.VersionPruneSelector{VersionIDs: []string{second.CurrentVersionID}}, false)
	require.ErrorIs(t, err, corestore.ErrVersionAlreadyCurrent)
	_, err = s.PruneContentVersions(ctx, second.ID, second.Revision,
		store.VersionPruneSelector{VersionIDs: []string{first.CurrentVersionID}}, false)
	require.ErrorIs(t, err, corestore.ErrVersionNodeMismatch)
	_, err = s.PruneContentVersions(ctx, second.ID, second.Revision,
		store.VersionPruneSelector{OlderThan: time.Hour}, false)
	require.NoError(t, err)

	replaced, _ := storetest.MustReplace(t, s, second.ID, second.Revision, storetest.FakeHash("eb"), 110, "text/plain")
	old := time.Now().UTC().Add(-2 * time.Hour).Format(corestore.TimestampLayout)
	storetest.MustExec(t, s.DB, `UPDATE content_versions SET recorded_at = ? WHERE version_id = ?`,
		old, second.CurrentVersionID)
	preview, err := s.PruneContentVersions(ctx, second.ID, replaced.Revision,
		store.VersionPruneSelector{OlderThan: time.Hour}, false)
	require.NoError(t, err)
	require.Len(t, preview.Candidates, 1)
	assert.Equal(t, second.CurrentVersionID, preview.Candidates[0].ID)
	assert.NotEmpty(t, preview.Cutoff)
}

func TestRetainMediaAuthorityVersionsBatchesCheckoutHolds(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "catalog.db"), driver.Driver)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			asset := storetest.AlbumAsset(t, s, "photo.jpg")
			node := storetest.MustNode(t, s, asset.Files[0].NodeID)
			_, _, _, err = s.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
			require.NoError(t, err)
			const (
				batchSize = 4
				extra     = 15
			)
			candidates := map[string]bool{node.CurrentVersionID: true}
			// "-" sorts before every hex digit, so the held UUID always lands
			// in the last batch.
			for i := range extra {
				candidates[fmt.Sprintf("-candidate-%05d", i)] = true
			}
			retained := map[string]bool{}
			tx, err := s.DB.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.NoError(t, store.RetainMediaAuthorityVersionsWithBatchSizeTx(t.Context(), tx, candidates, retained, batchSize))
			require.Equal(t, map[string]bool{node.CurrentVersionID: true}, retained)
			require.Len(t, candidates, extra)
			require.NotContains(t, candidates, node.CurrentVersionID)
		})
	}
}
