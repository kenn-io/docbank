package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func peopleBindingEpoch(t *testing.T, s *store.Store) int64 {
	t.Helper()
	var epoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
	return epoch
}

func rawRebuildTimes(t *testing.T, s *store.Store, table, operationID string) (updatedAt string, finishedAt *string) {
	t.Helper()
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT updated_at,finished_at FROM `+table+` WHERE operation_id=?`, operationID).
		Scan(&updatedAt, &finishedAt))
	return updatedAt, finishedAt
}

func TestDocumentPeopleRebuildConflictKeepsErrExists(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	operationID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.RebuildDocumentPeople(t.Context(), operationID)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE document_people_builds SET request_sha256=? WHERE operation_id=?`, storetest.FakeHash("f1"), operationID)
	epoch := peopleBindingEpoch(t, s)

	_, err = s.RebuildDocumentPeople(t.Context(), operationID)
	require.ErrorIs(t, err, corestore.ErrExists)
	require.ErrorContains(t, err, "document people rebuild operation conflicts")
	require.Equal(t, epoch, peopleBindingEpoch(t, s))
}

func TestDocumentPeopleRebuildRollsBackEpochWhenReceiptInsertFails(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_document_people_build
		BEFORE INSERT ON document_people_builds BEGIN SELECT RAISE(ABORT, 'reject build'); END`)
	epoch := peopleBindingEpoch(t, s)
	operationID, err := corestore.NewUUIDv4()
	require.NoError(t, err)

	_, err = s.RebuildDocumentPeople(t.Context(), operationID)
	require.ErrorContains(t, err, "reject build")
	require.Equal(t, epoch, peopleBindingEpoch(t, s), "the epoch bump must roll back with the receipt")
}

func TestPeopleRebuildReplayReturnsRefreshedReceipt(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "replay-refreshed.txt", "b1", nil)
	operationID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	started, err := s.RebuildDocumentPeople(t.Context(), operationID)
	require.NoError(t, err)
	input, err := s.PrepareDocumentPeopleInputs(t.Context(), version.ID)
	require.NoError(t, err)
	require.NoError(t, s.MarkDocumentPeopleFailed(t.Context(), input, "input_over_limit"))
	require.NoError(t, s.RefreshDocumentPeopleBuilds(t.Context()))
	refreshed, err := s.DocumentPeopleBuild(t.Context(), operationID)
	require.NoError(t, err)
	require.Equal(t, "failed", refreshed.State)
	epoch := peopleBindingEpoch(t, s)

	replayed, err := s.RebuildDocumentPeople(t.Context(), operationID)
	require.NoError(t, err)
	require.Equal(t, refreshed, replayed)
	require.NotEqual(t, started, replayed)
	require.Equal(t, epoch, peopleBindingEpoch(t, s))
}

func TestRebuildReceiptsKeepFinishedAtConventions(t *testing.T) {
	t.Parallel()
	t.Run("events", func(t *testing.T) {
		t.Parallel()
		s := storetest.New(t)
		node := storetest.MustFile(t, s, s.RootID(), "conventions.txt", storetest.FakeHash("c1"), 1, "text/plain")
		build, err := s.StartDocumentEventRebuild(t.Context(), "40000000-0000-4000-8000-000000000001", storetest.FakeHash("c1"))
		require.NoError(t, err)
		updatedAt, finishedAt := rawRebuildTimes(t, s, "document_event_builds", build.OperationID)
		require.Nil(t, finishedAt)

		require.NoError(t, s.RefreshDocumentEventBuilds(t.Context()))
		unchanged, finishedAt := rawRebuildTimes(t, s, "document_event_builds", build.OperationID)
		require.Equal(t, updatedAt, unchanged, "a no-change refresh leaves the receipt untouched")
		require.Nil(t, finishedAt)

		target := storetest.RequireDocumentEventTarget(t, s, node.CurrentVersionID)
		require.NoError(t, s.RecordDocumentEventAttempt(t.Context(), target,
			storetest.RequireDocumentEventInputsSHA256(t, s, target), "unavailable", []byte(`[{"code":"unsupported"}]`)))
		require.NoError(t, s.RefreshDocumentEventBuilds(t.Context()))
		_, finishedAt = rawRebuildTimes(t, s, "document_event_builds", build.OperationID)
		require.NotNil(t, finishedAt)
		require.NotEmpty(t, *finishedAt)
	})
	t.Run("people", func(t *testing.T) {
		t.Parallel()
		s := storetest.New(t)
		version := storetest.SeedDocumentPeopleEvent(t, s, "conventions.txt", "c2", nil)
		operationID, err := corestore.NewUUIDv4()
		require.NoError(t, err)
		_, err = s.RebuildDocumentPeople(t.Context(), operationID)
		require.NoError(t, err)
		updatedAt, finishedAt := rawRebuildTimes(t, s, "document_people_builds", operationID)
		require.NotNil(t, finishedAt)
		require.Empty(t, *finishedAt)

		require.NoError(t, s.RefreshDocumentPeopleBuilds(t.Context()))
		unchanged, finishedAt := rawRebuildTimes(t, s, "document_people_builds", operationID)
		require.Equal(t, updatedAt, unchanged, "a no-change refresh leaves the receipt untouched")
		require.NotNil(t, finishedAt)
		require.Empty(t, *finishedAt)

		input, err := s.PrepareDocumentPeopleInputs(t.Context(), version.ID)
		require.NoError(t, err)
		require.NoError(t, s.MarkDocumentPeopleFailed(t.Context(), input, "input_over_limit"))
		require.NoError(t, s.RefreshDocumentPeopleBuilds(t.Context()))
		_, finishedAt = rawRebuildTimes(t, s, "document_people_builds", operationID)
		require.NotNil(t, finishedAt)
		require.NotEmpty(t, *finishedAt)
	})
}

func TestRebuildReceiptsKeepProgressRules(t *testing.T) {
	t.Parallel()
	t.Run("events", func(t *testing.T) {
		t.Parallel()
		s := storetest.New(t)
		var targets []peoplestore.DocumentEventTarget
		for i, seed := range []string{"d1", "d2", "d3"} {
			node := storetest.MustFile(t, s, s.RootID(), []string{"indexed.txt", "failed.txt", "unavailable.txt"}[i], storetest.FakeHash(seed), 1, "text/plain")
			targets = append(targets, peoplestore.DocumentEventTarget{ContentVersionID: node.CurrentVersionID})
		}
		build, err := s.StartDocumentEventRebuild(t.Context(), "40000000-0000-4000-8000-000000000002", storetest.FakeHash("d1"))
		require.NoError(t, err)
		for i := range targets {
			targets[i] = storetest.RequireDocumentEventTarget(t, s, targets[i].ContentVersionID)
		}
		_, err = s.PublishDocumentEvents(t.Context(), targets[0], querystore.DocumentEventsDeriverFingerprint,
			storetest.RequireDocumentEventInputsSHA256(t, s, targets[0]),
			storetest.MustMarshalDocumentEvents(t, storetest.DocumentEventRecord(t, s.VaultID(), targets[0].ContentVersionID, "d")))
		require.NoError(t, err)
		require.NoError(t, s.RecordDocumentEventAttempt(t.Context(), targets[1],
			storetest.RequireDocumentEventInputsSHA256(t, s, targets[1]), "failed", []byte(`[{"code":"unsupported"}]`)))
		require.NoError(t, s.RecordDocumentEventAttempt(t.Context(), targets[2],
			storetest.RequireDocumentEventInputsSHA256(t, s, targets[2]), "unavailable", []byte(`[{"code":"unsupported"}]`)))
		require.NoError(t, s.RefreshDocumentEventBuilds(t.Context()))
		build, err = s.DocumentEventBuild(t.Context(), build.OperationID)
		require.NoError(t, err)
		require.Equal(t, "failed", build.State)
		require.Equal(t, int64(3), build.Scanned)
		require.Equal(t, int64(1), build.Published)
		require.Equal(t, int64(1), build.Failed)
		require.Equal(t, int64(1), build.Unavailable)
	})
	t.Run("people unavailable", func(t *testing.T) {
		t.Parallel()
		s := storetest.New(t)
		published := storetest.SeedDocumentPeopleEvent(t, s, "published.txt", "e1", nil)
		unavailable := storetest.SeedDocumentPeopleEvent(t, s, "unavailable.txt", "e2", nil)
		operationID, err := corestore.NewUUIDv4()
		require.NoError(t, err)
		_, err = s.RebuildDocumentPeople(t.Context(), operationID)
		require.NoError(t, err)
		input, err := s.PrepareDocumentPeopleInputs(t.Context(), published.ID)
		require.NoError(t, err)
		_, err = s.PublishDocumentPeople(t.Context(), storetest.DocumentPeoplePublicationForInput(t, input))
		require.NoError(t, err)
		input, err = s.PrepareDocumentPeopleInputs(t.Context(), unavailable.ID)
		require.NoError(t, err)
		require.NoError(t, s.MarkDocumentPeopleFailed(t.Context(), input, "input_over_limit"))
		require.NoError(t, s.RefreshDocumentPeopleBuilds(t.Context()))
		build, err := s.DocumentPeopleBuild(t.Context(), operationID)
		require.NoError(t, err)
		require.Equal(t, "failed", build.State)
		require.Equal(t, int64(2), build.Scanned)
		require.Equal(t, int64(1), build.Published)
		require.Equal(t, int64(1), build.Failed, "people fold unavailable heads into failed")
	})
	t.Run("people retrying", func(t *testing.T) {
		t.Parallel()
		s := storetest.New(t)
		version := storetest.SeedDocumentPeopleEvent(t, s, "retrying.txt", "e3", nil)
		operationID, err := corestore.NewUUIDv4()
		require.NoError(t, err)
		_, err = s.RebuildDocumentPeople(t.Context(), operationID)
		require.NoError(t, err)
		input, err := s.PrepareDocumentPeopleInputs(t.Context(), version.ID)
		require.NoError(t, err)
		require.NoError(t, s.MarkDocumentPeopleFailed(t.Context(), input, "derivation_failed"))
		require.NoError(t, s.RefreshDocumentPeopleBuilds(t.Context()))
		build, err := s.DocumentPeopleBuild(t.Context(), operationID)
		require.NoError(t, err)
		require.Equal(t, "running", build.State, "a retrying failed head keeps the build open")
		require.Equal(t, int64(1), build.Failed)
	})
}

func TestRebuildReceiptsRejectCorruptRows(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	peopleID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.RebuildDocumentPeople(t.Context(), peopleID)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE document_people_builds SET state='completed',finished_at='' WHERE operation_id=?`, peopleID)
	_, err = s.DocumentPeopleBuild(t.Context(), peopleID)
	require.ErrorIs(t, err, peoplestore.ErrDocumentPeopleCorrupt)

	events, err := s.StartDocumentEventRebuild(t.Context(), "40000000-0000-4000-8000-000000000003", storetest.FakeHash("a1"))
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE document_event_builds SET scanned=scanned+1 WHERE operation_id=?`, events.OperationID)
	_, err = s.DocumentEventBuild(t.Context(), events.OperationID)
	require.ErrorIs(t, err, peoplestore.ErrDocumentEventBuildInvalid)
}
