package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"

	"github.com/stretchr/testify/require"
)

func checkRetentionCleanupPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	file := storetest.MustFile(t, s, s.RootID(), "history.txt", storetest.FakeHash("a1"), 10, "text/plain")
	old := file.CurrentVersionID
	file, _ = storetest.MustReplace(t, s, file.ID, file.Revision, storetest.FakeHash("b2"), 20, "text/plain")
	preview, err := s.PruneContentVersions(ctx, file.ID, file.Revision, store.VersionPruneSelector{KeepNewest: 1}, false)
	require.NoError(t, err)
	require.Len(t, preview.Candidates, 1)
	require.Equal(t, old, preview.Candidates[0].ID)
	require.Equal(t, int64(10), preview.ReleasableBytes)
	result, err := s.PruneContentVersions(ctx, file.ID, file.Revision, store.VersionPruneSelector{KeepNewest: 1}, true)
	require.NoError(t, err)
	require.Equal(t, 1, result.DeletedVersions)
	_, err = s.ContentVersionByID(ctx, old)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	storetest.MustTrash(t, s, file.ID, result.Node.Revision)
	empty, err := s.TrashEmpty(ctx, 0, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), empty.Candidates)
	empty, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	require.Equal(t, int64(1), empty.Deleted)
	_, err = s.NodeByID(ctx, file.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	empty, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	require.Zero(t, empty.Candidates)
	require.Zero(t, empty.Deleted)
}

func checkRetainedCleanupFixturesPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	t.Run("PruneContentVersionsRetainsDependenciesAndCheckpointsAllPrior", func(t *testing.T) {
		t.Parallel()
		checkPruneContentVersionsRetainsDependenciesAndCheckpointsAllPrior(t, true)
	})
	t.Run("PruneContentVersionsAccountsForVisualPreviewOutputs", func(t *testing.T) { t.Parallel(); checkPruneContentVersionsAccountsForVisualPreviewOutputs(t, true) })
	t.Run("PruneContentVersionsAccountsForPageImages", func(t *testing.T) { t.Parallel(); checkPruneContentVersionsAccountsForPageImages(t, true) })
	t.Run("PruneContentVersionsReportsMixedLocationsAcrossStores", func(t *testing.T) { t.Parallel(); checkPruneContentVersionsReportsMixedLocationsAcrossStores(t, true) })
	t.Run("PruneContentVersionsCancelsOrphanedRenditionJob", func(t *testing.T) { t.Parallel(); checkPruneContentVersionsCancelsOrphanedRenditionJob(t, true) })
	t.Run("PruneContentVersionClearsDeletedAuthorityFromOperatorRequiredJob", func(t *testing.T) {
		t.Parallel()
		checkPruneContentVersionClearsDeletedAuthorityFromOperatorRequiredJob(t, true)
	})
	t.Run("PhotoTrashEmptyCompleteGroups", func(t *testing.T) { t.Parallel(); checkPhotoTrashEmptyCompleteGroups(t, true) })
	t.Run("SealedSnapshotRetainsSourceVersionDuringPrune", func(t *testing.T) { t.Parallel(); checkSealedSnapshotRetainsSourceVersionDuringPrune(t, true) })
	t.Run("TrashEmptySkipsSealedSnapshotSourceAndDeletesOtherTrash", func(t *testing.T) {
		t.Parallel()
		checkTrashEmptySkipsSealedSnapshotSourceAndDeletesOtherTrash(t, true)
	})
}

func checkCleanupSharedProcessingPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, stage := range []string{"provider", "build"} {
		t.Run(stage, func(t *testing.T) {
			source, versions := storetest.NewRenditionCatalogFixture(t)
			ctx := t.Context()
			profile := storetest.CatalogProcessingProfile(t, false)
			request := storetest.RenditionJobTestRequest(versions[0], profile)
			other := storetest.RenditionJobTestRequest(versions[1], profile)
			other.Authorization.Principal = "operator:remaining"
			storetest.GrantRenditionJobConsent(t, source, request)
			storetest.GrantRenditionJobConsent(t, source, other)
			job, waiter := storetest.MustEnqueueRendition(t, source, request)
			_, remaining := storetest.MustEnqueueRendition(t, source, other)
			now := time.Now().UTC()
			claim, err := source.ClaimRenditionJob(ctx, job.ID, "worker:cleanup", now, time.Minute, nil)
			require.NoError(t, err)
			_, err = source.BeginRenditionProvider(ctx, claim, waiter.ID, now, storetest.RenditionJobTestSnapshot(request))
			require.NoError(t, err)
			if stage == "provider" {
				require.NoError(t, source.CheckpointRenditionProvider(ctx, claim, "active-operation", now))
			} else {
				build := storetest.CatalogRenditionBuild(source, profile)
				build.ID = job.ID
				require.NoError(t, source.StageRenditionJobBuild(ctx, claim, build, now))
			}
			node := storetest.MustNodeAt(t, source, "/synthetic-source-a.pdf")
			node, _ = storetest.MustReplace(t, source, node.ID, node.Revision, storetest.FakeHash("d7"), 25, "application/pdf")
			target, _ := storetest.CopyRetentionStore(t, source)
			for _, s := range []*store.Store{source, target} {
				_, err = s.PruneContentVersions(ctx, node.ID, node.Revision, store.VersionPruneSelector{VersionIDs: []string{versions[0]}}, true)
				require.NoError(t, err)
				current, err := s.RenditionJobByID(ctx, job.ID)
				require.NoError(t, err)
				require.Equal(t, 1, current.WaiterCount)
				var selected, owner, handle sql.NullString
				require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT selected_waiter_id,claim_owner,provider_resume_handle FROM rendition_jobs WHERE job_id=$1`, job.ID).Scan(&selected, &owner, &handle))
				if stage == "provider" {
					require.Equal(t, processingstore.RenditionJobRunning, current.State)
					require.Equal(t, claim.Epoch, current.ClaimEpoch)
					require.Equal(t, remaining.ID, selected.String)
					require.Equal(t, claim.Owner, owner.String)
					require.Equal(t, "active-operation", handle.String)
				} else {
					require.Equal(t, processingstore.RenditionJobQueued, current.State)
					require.Equal(t, claim.Epoch+1, current.ClaimEpoch)
					require.False(t, selected.Valid)
					require.False(t, owner.Valid)
					var epoch int64
					var active bool
					require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT fencing_token,active FROM current_rendition_roots WHERE root_id=$1`, processingstore.RenditionJobRootID("build", job.ID)).Scan(&epoch, &active))
					require.True(t, active)
					require.Equal(t, current.ClaimEpoch, epoch)
				}
				storetest.CheckRetentionMetadata(t, s)
			}
		})
	}
}

func checkCleanupInvalidationAndRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	version := storetest.SeedDocumentPeopleEvent(t, source, "note.txt", "a1", nil)
	person := storetest.MustPerson(t, source, "Ada", "operator")
	_, err := source.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1})
	require.NoError(t, err)
	node := storetest.MustNode(t, source, version.NodeID)
	node, _ = storetest.MustReplace(t, source, node.ID, node.Revision, storetest.FakeHash("d8"), 20, "image/jpeg")
	target, setup := storetest.CopyRetentionStore(t, source)
	read := func(s *store.Store) [4]int64 {
		var out [4]int64
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT
   (SELECT binding_epoch FROM document_people_state),
   (SELECT publication_epoch FROM document_event_state),
   (SELECT count(*) FROM person_document_assertions),
   (SELECT count(*) FROM document_event_heads)`).Scan(&out[0], &out[1], &out[2], &out[3]))
		return out
	}
	before := read(target)
	require.Positive(t, before[2])
	require.Positive(t, before[3])
	var role string
	require.NoError(t, target.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	// Deny the final version deletion after the revision and epochs have changed.
	_, err = setup.ExecContext(ctx, `REVOKE DELETE ON documents.content_versions FROM `+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	selector := store.VersionPruneSelector{VersionIDs: []string{version.ID}}
	_, err = target.PruneContentVersions(ctx, node.ID, node.Revision, selector, true)
	require.ErrorContains(t, err, "permission denied for table content_versions")
	require.Equal(t, before, read(target))
	retained := storetest.MustNode(t, target, node.ID)
	require.Equal(t, node, retained)
	_, err = setup.ExecContext(ctx, `GRANT DELETE ON documents.content_versions TO `+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	for _, s := range []*store.Store{source, target} {
		_, err = s.PruneContentVersions(ctx, node.ID, node.Revision, selector, true)
		require.NoError(t, err)
		require.Equal(t, [4]int64{before[0] + 1, before[1] + 1, 0, 0}, read(s))
		storetest.CheckRetentionMetadata(t, s)
	}
}

func checkCleanupEmailRetentionPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	fixture := storetest.NewEmailFixture(t, source, "source.eml")
	view, err := source.PublishEmailGeneration(ctx, fixture.Publication)
	require.NoError(t, err)
	receipt, err := source.PublishEmailDocuments(ctx, storetest.AttachmentRequest(t, source, view, "retained"))
	require.NoError(t, err)
	parent, _ := storetest.MustReplace(t, source, view.Version.NodeID, corestore.UnconditionalRev, storetest.FakeHash("d1"), 8, "text/plain")
	child, _ := storetest.MustReplace(t, source, receipt.Relations[0].Child.NodeID, corestore.UnconditionalRev, storetest.FakeHash("d2"), 9, "text/plain")
	target, _ := storetest.CopyRetentionStore(t, source)
	for _, s := range []*store.Store{source, target} {
		for i, node := range []corestore.Node{parent, child} {
			version := []string{view.Version.ID, receipt.Relations[0].Child.VersionID}[i]
			_, err := s.PruneContentVersions(ctx, node.ID, node.Revision, store.VersionPruneSelector{VersionIDs: []string{version}}, true)
			require.ErrorIs(t, err, processingstore.ErrEmailDocumentConflict)
			require.ErrorContains(t, err, receipt.OperationID)
			retained := storetest.MustNode(t, s, node.ID)
			require.Equal(t, node, retained)
			storetest.MustTrash(t, s, node.ID, node.Revision)
		}
		other := storetest.MustFile(t, s, s.RootID(), "unrelated.txt", storetest.FakeHash("d3"), 10, "text/plain")
		storetest.MustTrash(t, s, other.ID, other.Revision)
		empty, err := s.TrashEmpty(ctx, 0, true)
		require.NoError(t, err)
		require.Equal(t, int64(2), empty.Retained)
		require.Equal(t, int64(1), empty.Deleted)
		storetest.CheckRetentionMetadata(t, s)
	}
}

func checkCleanupPhotoReceiptsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	asset, nodes := storetest.PhotoTrashFixture(t, source)
	raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
	storetest.ImportXMP(t, source, raw.ID, vaultrecord.PhotoAuthored{Rating: 3, Confirmed: vaultrecord.PhotoConfirmedRating}, "retained keyword")
	current := storetest.MustAsset(t, source, asset.ID)
	_, err := source.TrashPhotoAsset(ctx, asset.ID, current.Revision)
	require.NoError(t, err)
	target, setup := storetest.CopyRetentionStore(t, source)
	before := readTrashPhotoState(t, target, asset.ID)
	require.NotEmpty(t, before.Receipts)
	var role string
	require.NoError(t, target.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	_, err = setup.ExecContext(ctx, `REVOKE DELETE ON documents.nodes FROM `+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	_, err = target.TrashEmpty(ctx, 0, true)
	require.ErrorContains(t, err, "permission denied for table nodes")
	require.Equal(t, before, readTrashPhotoState(t, target, asset.ID))
	_, err = setup.ExecContext(ctx, `GRANT DELETE ON documents.nodes TO `+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	for _, s := range []*store.Store{source, target} {
		result, err := s.TrashEmptyBounded(ctx, 0, 1, true)
		require.NoError(t, err)
		require.Equal(t, int64(len(nodes)), result.Deleted)
		storetest.CheckRetentionMetadata(t, s)
	}
	require.Equal(t, readTrashPhotoState(t, source, asset.ID), readTrashPhotoState(t, target, asset.ID))
}

func checkCleanupEmbeddingAuthorityPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source, version, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	ctx := t.Context()
	request := storetest.EmbeddingJobTestRequest(t, source, version, profile, "cleanup")
	job := storetest.MustEnqueueEmbedding(t, source, request)
	storetest.ClaimEmbeddingWork(t, source, "worker:cleanup", time.Now().UTC(), time.Hour, request.Descriptor.Fingerprint)
	old := storetest.MustVersion(t, source, version)
	node, _ := storetest.MustReplace(t, source, old.NodeID, corestore.UnconditionalRev, storetest.FakeHash("e3"), 24, "application/pdf")
	target, _ := storetest.CopyRetentionStore(t, source)
	for _, s := range []*store.Store{source, target} {
		_, err := s.PruneContentVersions(ctx, node.ID, node.Revision, store.VersionPruneSelector{VersionIDs: []string{version}}, true)
		require.NoError(t, err)
		var jobs, roots, sets, attachments, generations int
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT
   (SELECT count(*) FROM embedding_jobs WHERE job_id=$1),
   (SELECT count(*) FROM current_rendition_roots WHERE root_id=$2),
   (SELECT count(*) FROM embedding_sets WHERE content_version_id=$3),
   (SELECT count(*) FROM rendition_attachments WHERE content_version_id=$3),
   (SELECT count(*) FROM embedding_input_generations WHERE generation_id=$4)`, job.ID, corestore.StoredString(s.PostgresSchema != "", job.ID), version, request.InputGeneration.ID).Scan(&jobs, &roots, &sets, &attachments, &generations))
		require.Zero(t, jobs)
		require.Zero(t, roots)
		require.Zero(t, sets)
		require.Zero(t, attachments)
		require.Equal(t, 1, generations, "immutable generation authority remains for derivative collection")
		storetest.CheckRetentionMetadata(t, s)
	}
}

func checkCleanupSidecarHistoryPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	asset := storetest.AuthoredPair(t, source)
	raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
	evidence := storetest.MustIngestRun(t, source, "Embedded:agent", "Sidecar evidence")
	sidecar, err := source.IngestFileExact(ctx, evidence, source.RootID(), "capture.xmp", storetest.FakeHash("c3"), 4, "application/rdf+xml", "/evidence/sidecar.xmp", "")
	require.NoError(t, err)
	_, err = source.AttachPhotoFile(ctx, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &raw.ID)
	require.NoError(t, err)
	storetest.ImportXMP(t, source, raw.ID, vaultrecord.PhotoAuthored{Rating: 4, Confirmed: vaultrecord.PhotoConfirmedRating})
	facts, err := source.NodeProvenance(ctx, sidecar.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, facts.Items, 1)
	require.Equal(t, "/evidence/sidecar.xmp", facts.Items[0].OriginalPath)
	sidecar = storetest.MustNode(t, source, sidecar.ID)
	current, _ := storetest.MustReplace(t, source, sidecar.ID, sidecar.Revision, storetest.FakeHash("e5"), 50, "application/rdf+xml")
	target, _ := storetest.CopyRetentionStore(t, source)
	for _, s := range []*store.Store{source, target} {
		outside, err := s.PhotoXMPSourceVersionsTx(ctx, s.DB, sidecar.ID)
		require.NoError(t, err)
		for _, observation := range outside {
			require.NotEqual(t, "/evidence/sidecar.xmp", observation.Path)
		}
		result, err := s.PruneContentVersions(ctx, current.ID, current.Revision, store.VersionPruneSelector{KeepNewest: 1}, true)
		require.NoError(t, err)
		require.Empty(t, result.Candidates)
		require.Len(t, result.DependencyRetained, 1)
		require.Equal(t, sidecar.CurrentVersionID, result.DependencyRetained[0].ID)
		retained := storetest.MustNode(t, s, current.ID)
		require.Equal(t, current, retained)
	}
}

func checkCleanupPhotoTimelinePostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	first := storetest.MustIngestRun(t, source, "cli", "Original observation")
	node, err := source.IngestFileExact(ctx, first, source.RootID(), "photo.jpg", storetest.FakeHash("a1"), 8, "image/jpeg", "/first/photo.jpg", "2024-01-02T03:04:05Z")
	require.NoError(t, err)
	node, _ = storetest.MustReplace(t, source, node.ID, node.Revision, storetest.FakeHash("b2"), 9, "image/jpeg")
	last := storetest.MustIngestRun(t, source, "cli", "Later observation")
	receipt, _, err := source.ReplaceContentForIngest(ctx, last, node.ID, node.Revision, storetest.FakeHash("a1"), 8, "image/jpeg", "/first/photo.jpg", "2024-03-04T05:06:07Z")
	require.NoError(t, err)
	target, _ := storetest.CopyRetentionStore(t, source)
	read := func(s *store.Store) [3]string {
		var out [3]string
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT c.original_path,c.original_mtime,t.day FROM photo_files f JOIN photo_source_claims c ON c.file_id=f.file_id JOIN photo_timeline t ON t.file_id=f.file_id WHERE f.node_id=$1`, node.ID).Scan(&out[0], &out[1], &out[2]))
		return out
	}
	require.Equal(t, [3]string{"/first/photo.jpg", "2024-01-02T03:04:05Z", "2024-01-02"}, read(target))
	for _, s := range []*store.Store{source, target} {
		result, err := s.PruneContentVersions(ctx, node.ID, receipt.Node.Revision, store.VersionPruneSelector{KeepNewest: 1}, true)
		require.NoError(t, err)
		require.Equal(t, 2, result.DeletedVersions)
		require.Equal(t, [3]string{"/first/photo.jpg", "2024-03-04T05:06:07Z", "2024-03-04"}, read(s))
		storetest.CheckRetentionMetadata(t, s)
	}
}
