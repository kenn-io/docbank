package peoplestore_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestDocumentEventDeriverFingerprint(t *testing.T) {
	t.Parallel()
	sum := sha256.Sum256([]byte(peoplestore.DocumentEventsDeriverDescriptor))
	require.Equal(t, querystore.DocumentEventsDeriverFingerprint, hex.EncodeToString(sum[:]))
	require.Equal(t,
		"docbank-document-events:f10-metadata+content-version+provenance-binding+actor-evidence:v3",
		peoplestore.DocumentEventsDeriverDescriptor,
	)
}

func TestDirtyRevisionDoesNotInvalidateOtherVersions(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	a := storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("a1"), 1, "text/plain")
	b := storetest.MustFile(t, s, s.RootID(), "b.txt", storetest.FakeHash("b1"), 1, "text/plain")
	mark := func(id string) {
		require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
			return corestore.MarkDocumentEventDirtyTx(t.Context(), tx, id, "test")
		}))
	}
	mark(a.CurrentVersionID)
	mark(a.CurrentVersionID)
	var aRevision, bCount int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT revision FROM document_event_dirty WHERE content_version_id=$1`,
		a.CurrentVersionID,
	).Scan(&aRevision))
	require.GreaterOrEqual(t, aRevision, int64(2))
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM document_event_dirty WHERE content_version_id=$1`,
		b.CurrentVersionID,
	).Scan(&bCount))
	require.Zero(t, bCount)
}

func checkDocumentEventStateAndRecipeAreLazyAndIdempotent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	firstFingerprint := storetest.FakeHash("f1")
	secondFingerprint := storetest.FakeHash("f2")

	state, err := s.DocumentEventStateRow(ctx, firstFingerprint)
	require.NoError(t, err)
	require.Equal(t, photostore.DocumentEventState{
		ContractVersion:    document.DocumentEventsContractV1,
		DeriverFingerprint: firstFingerprint,
		InputEpoch:         1,
		PublicationEpoch:   1,
	}, state)
	require.Zero(t, documentEventStateCount(t, s))

	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, firstFingerprint))
	require.Zero(t, documentEventStateCount(t, s), "an empty vault stays pristine")

	storetest.MustFile(t, s, s.RootID(), "recipe.txt", storetest.FakeHash("recipe"), 1, "text/plain")
	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, firstFingerprint))
	state, err = s.DocumentEventStateRow(ctx, firstFingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(1), state.InputEpoch)
	require.Equal(t, firstFingerprint, state.DeriverFingerprint)
	require.Equal(t, 1, documentEventStateCount(t, s))

	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, firstFingerprint))
	state, err = s.DocumentEventStateRow(ctx, firstFingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(1), state.InputEpoch, "same recipe must not bump")

	state, err = s.DocumentEventStateRow(ctx, secondFingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(2), state.InputEpoch, "read-only state projects a pending recipe change")
	require.Equal(t, secondFingerprint, state.DeriverFingerprint)
	var storedEpoch int64
	var storedFingerprint string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT input_epoch,deriver_fingerprint
		FROM document_event_state WHERE singleton=1`).Scan(&storedEpoch, &storedFingerprint))
	require.Equal(t, int64(1), storedEpoch)
	require.Equal(t, firstFingerprint, storedFingerprint)

	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, secondFingerprint))
	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, secondFingerprint))
	state, err = s.DocumentEventStateRow(ctx, secondFingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(2), state.InputEpoch, "a changed recipe bumps exactly once")
	require.Equal(t, secondFingerprint, state.DeriverFingerprint)
	epoch, err := s.BumpDocumentEventInputEpoch(ctx, firstFingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(3), epoch, "a rebuild that also changes recipe bumps only once")
	state, err = s.DocumentEventStateRow(ctx, firstFingerprint)
	require.NoError(t, err)
	require.Equal(t, firstFingerprint, state.DeriverFingerprint)
	require.Equal(t, epoch, state.InputEpoch)
}

func TestDocumentEventIdleMaintenanceNeedsNoWriteTransaction(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"empty", "installed", "running"} {
		t.Run(state, func(t *testing.T) {
			s := storetest.New(t)
			if state != "empty" {
				storetest.MustFile(t, s, s.RootID(), "idle.txt", storetest.FakeHash("de"), 1, "text/plain")
				require.NoError(t, s.EnsureDocumentEventRecipe(t.Context(), querystore.DocumentEventsDeriverFingerprint))
			}
			if state == "running" {
				_, err := s.StartDocumentEventRebuild(t.Context(),
					"94000000-0000-4000-8000-000000000009", storetest.FakeHash("db"))
				require.NoError(t, err)
			}
			_, err := s.WriteDB.ExecContext(t.Context(), `PRAGMA query_only=ON`)
			require.NoError(t, err)
			assert.NoError(t, s.EnsureDocumentEventRecipe(t.Context(), querystore.DocumentEventsDeriverFingerprint))
			assert.NoError(t, s.RefreshDocumentEventBuilds(t.Context()))
		})
	}
}

func checkMissingDocumentEventTargetsUsesEpochRevisionAndUUIDCursor(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", storetest.FakeHash("01"), 11, "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", storetest.FakeHash("02"), 12, "")
	fingerprint := storetest.FakeHash("f1")

	targets, err := s.MissingDocumentEventTargetsAfter(t.Context(), fingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	byID := make(map[string]peoplestore.DocumentEventTarget, len(targets))
	for _, target := range targets {
		byID[target.ContentVersionID] = target
		require.Equal(t, int64(1), target.InputEpoch)
		require.Zero(t, target.InputRevision)
	}
	require.Equal(t, first.ID, byID[first.CurrentVersionID].NodeID)
	require.Empty(t, byID[second.CurrentVersionID].MIMEType)

	_, err = s.MissingDocumentEventTargetsAfter(t.Context(), fingerprint, "not-a-uuid", 100)
	require.Error(t, err)
	_, err = s.MissingDocumentEventTargetsAfter(t.Context(), fingerprint, "", 0)
	require.Error(t, err)

	storetest.MustExec(t, s.DB, `INSERT INTO document_event_attempts(
		content_version_id,input_epoch,input_revision,inputs_sha256,state,diagnostic_json,attempted_at
	) VALUES($1,$2,$3,$4,$5,$6,$7)`, first.CurrentVersionID, 1, 0, storetest.FakeHash("a1"),
		"unavailable", []byte(`[]`), "2020-01-01T00:00:00Z")
	targets, err = s.MissingDocumentEventTargetsAfter(t.Context(), fingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, second.CurrentVersionID, targets[0].ContentVersionID)
	require.NoError(t, s.EnsureDocumentEventRecipe(t.Context(), fingerprint))
	storetest.MustExec(t, s.DB, `INSERT INTO document_event_attempts(
		content_version_id,input_epoch,input_revision,inputs_sha256,state,diagnostic_json,attempted_at
	) VALUES($1,$2,$3,$4,$5,$6,$7)`, second.CurrentVersionID, 1, 0, storetest.FakeHash("a2"),
		"failed", []byte(`[]`), "2020-01-01T00:00:00Z")
	targets, err = s.MissingDocumentEventTargetsAfter(t.Context(), fingerprint, "", 100)
	require.NoError(t, err)
	require.Empty(t, targets)
	targets, err = s.MissingDocumentEventTargetsAfter(t.Context(), storetest.FakeHash("f2"), "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 2, "a stale recipe fingerprint makes every target pending")
	for _, target := range targets {
		require.Equal(t, int64(2), target.InputEpoch)
	}

	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return corestore.MarkDocumentEventDirtyTx(t.Context(), tx, first.CurrentVersionID, "changed")
	}))
	targets, err = s.MissingDocumentEventTargetsAfter(t.Context(), fingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, int64(1), storetest.ByTargetID(targets, first.CurrentVersionID).InputRevision)

	after := targets[0].ContentVersionID
	targets, err = s.MissingDocumentEventTargetsAfter(t.Context(), fingerprint, after, 100)
	require.NoError(t, err)
	for _, target := range targets {
		require.Greater(t, target.ContentVersionID, after)
	}
}

func TestDocumentEventRecipeSerializesConcurrentSameRecipe(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "concurrent.txt", storetest.FakeHash("same"), 1, "text/plain")
	fingerprint := storetest.FakeHash("aa")

	const callers = 8
	errs := make(chan error, callers)
	var ready sync.WaitGroup
	ready.Add(callers)
	start := make(chan struct{})
	for range callers {
		go func() {
			ready.Done()
			<-start
			errs <- s.EnsureDocumentEventRecipe(context.Background(), fingerprint)
		}()
	}
	ready.Wait()
	close(start)
	for range callers {
		require.NoError(t, <-errs)
	}

	state, err := s.DocumentEventStateRow(t.Context(), fingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(1), state.InputEpoch)
	require.Equal(t, fingerprint, state.DeriverFingerprint)
}

func checkDocumentEventAttemptsFenceInputsAndStopTerminalRetry(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	version, _ := storetest.IngestDocumentEventTarget(t, s, "attempt.txt", "a4")
	fingerprint := querystore.DocumentEventsDeriverFingerprint
	require.NoError(t, s.EnsureDocumentEventRecipe(t.Context(), fingerprint))
	target := storetest.RequireDocumentEventTarget(t, s, version.ID)
	digest := storetest.RequireDocumentEventInputsSHA256(t, s, target)
	diagnostics := []byte(`[{"code":"input_too_large"}]`)

	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return corestore.MarkDocumentEventDirtyTx(t.Context(), tx, version.ID, "changed while deriving")
	}))
	err := s.RecordDocumentEventAttempt(t.Context(), target, digest, "unavailable", diagnostics)
	require.ErrorIs(t, err, peoplestore.ErrDocumentEventInputsChanged)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_event_attempts`).Scan(&count))
	require.Zero(t, count)

	record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "a")
	record.Diagnostics = []document.DocumentEventDiagnosticV1{{
		Code: "date_unparseable", Detail: "<synthetic>&\u2028\u2029", SourceKey: "metadata/a/created",
	}}
	canonical := storetest.MustMarshalDocumentEvents(t, record)
	_, err = s.PublishDocumentEvents(t.Context(), target, fingerprint, digest, canonical)
	require.ErrorIs(t, err, peoplestore.ErrDocumentEventInputsChanged)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_event_heads`).Scan(&count))
	require.Zero(t, count)

	target = storetest.RequireDocumentEventTarget(t, s, version.ID)
	require.NoError(t, s.RecordDocumentEventAttempt(
		t.Context(), target, digest, "unavailable", diagnostics,
	))
	targets, err := s.MissingDocumentEventTargetsAfter(t.Context(), fingerprint, "", 10)
	require.NoError(t, err)
	require.Empty(t, targets, "a matching terminal attempt must prevent hot retry")

	storetest.MustExec(t, s.DB, `UPDATE document_event_attempts SET attempted_at=$1 WHERE content_version_id=$2`,
		"2020-01-01T00:00:00Z", version.ID)
	require.NoError(t, s.RecordDocumentEventAttempt(
		t.Context(), target, digest, "unavailable", diagnostics,
	))
	var attemptedAt string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT attempted_at FROM document_event_attempts
		WHERE content_version_id=$1`, version.ID).Scan(&attemptedAt))
	require.Equal(t, "2020-01-01T00:00:00Z", attemptedAt, "unchanged replay must not churn")

	epoch, err := s.BumpDocumentEventInputEpoch(t.Context(), fingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(2), epoch)
	target = storetest.RequireDocumentEventTarget(t, s, version.ID)
	require.Equal(t, epoch, target.InputEpoch)
	generation, err := s.PublishDocumentEvents(t.Context(), target, fingerprint, digest, canonical)
	require.NoError(t, err)
	require.NotEmpty(t, generation.GenerationID)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_event_attempts
		WHERE content_version_id=$1 AND input_epoch=$2 AND input_revision=$3
		AND inputs_sha256=$4 AND state='indexed'`, version.ID, target.InputEpoch,
		target.InputRevision, digest).Scan(&count))
	require.Equal(t, 1, count)
	var indexedDiagnostics []byte
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT diagnostic_json FROM document_event_attempts
		WHERE content_version_id=$1`, version.ID).Scan(&indexedDiagnostics))
	require.JSONEq(t, `[{"code":"date_unparseable","detail":"\u003csynthetic\u003e\u0026\u2028\u2029","source_key":"metadata/a/created"}]`,
		string(indexedDiagnostics))
	targets, err = s.MissingDocumentEventTargetsAfter(t.Context(), fingerprint, "", 10)
	require.NoError(t, err)
	require.Empty(t, targets)

	state, err := s.DocumentEventStateRow(t.Context(), fingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(2), state.PublicationEpoch)
	_, err = s.PublishDocumentEvents(t.Context(), target, fingerprint, digest, canonical)
	require.NoError(t, err)
	replayedState, err := s.DocumentEventStateRow(t.Context(), fingerprint)
	require.NoError(t, err)
	require.Equal(t, state.PublicationEpoch, replayedState.PublicationEpoch)
}

func checkDocumentEventRebuildReceiptIsAtomicAndIdempotent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	storetest.MustFile(t, s, s.RootID(), "rebuild.txt", storetest.FakeHash("b1"), 1, "text/plain")
	require.NoError(t, s.EnsureDocumentEventRecipe(t.Context(), storetest.FakeHash("a1")))
	operationID := "00000000-0000-4000-8000-000000000001"
	requestDigest := storetest.FakeHash("b1")

	first, err := s.StartDocumentEventRebuild(t.Context(), operationID, requestDigest)
	require.NoError(t, err)
	require.Equal(t, querystore.DocumentEventsDeriverFingerprint, first.DeriverFingerprint)
	require.Equal(t, "running", first.State)
	require.Equal(t, int64(2), first.TargetEpoch)
	require.Nil(t, first.FinishedAt)

	replayed, err := s.StartDocumentEventRebuild(t.Context(), operationID, requestDigest)
	require.NoError(t, err)
	require.Equal(t, first, replayed)
	state, err := s.DocumentEventStateRow(t.Context(), querystore.DocumentEventsDeriverFingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(2), state.InputEpoch, "receipt replay must not bump")

	_, err = s.StartDocumentEventRebuild(t.Context(), operationID, storetest.FakeHash("d2"))
	require.ErrorIs(t, err, peoplestore.ErrDocumentEventBuildConflict)
	state, err = s.DocumentEventStateRow(t.Context(), querystore.DocumentEventsDeriverFingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(2), state.InputEpoch)

	second, err := s.StartDocumentEventRebuild(t.Context(),
		"00000000-0000-4000-8000-000000000002", requestDigest)
	require.NoError(t, err)
	require.Equal(t, int64(3), second.TargetEpoch, "a new operation with the same request is legal")
	readBack, err := s.DocumentEventBuild(t.Context(), second.OperationID)
	require.NoError(t, err)
	require.Equal(t, second, readBack)

	_, err = s.DocumentEventBuild(t.Context(), "00000000-0000-4000-8000-000000000099")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestDocumentEventRebuildConcurrentReplayBumpsOnce(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "concurrent-rebuild.txt", storetest.FakeHash("c1"), 1, "text/plain")
	operationID := "10000000-0000-4000-8000-000000000001"
	digest := storetest.FakeHash("c1")

	const callers = 8
	builds := make(chan peoplestore.DocumentEventBuild, callers)
	errs := make(chan error, callers)
	var ready sync.WaitGroup
	ready.Add(callers)
	start := make(chan struct{})
	for range callers {
		go func() {
			ready.Done()
			<-start
			build, err := s.StartDocumentEventRebuild(context.Background(), operationID, digest)
			builds <- build
			errs <- err
		}()
	}
	ready.Wait()
	close(start)
	var first peoplestore.DocumentEventBuild
	for i := range callers {
		require.NoError(t, <-errs)
		build := <-builds
		if i == 0 {
			first = build
		} else {
			require.Equal(t, first, build)
		}
	}
	state, err := s.DocumentEventStateRow(t.Context(), querystore.DocumentEventsDeriverFingerprint)
	require.NoError(t, err)
	require.Equal(t, int64(2), state.InputEpoch)
}

func TestDocumentEventRebuildRollsBackEpochWhenReceiptInsertFails(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "rollback.txt", storetest.FakeHash("d1"), 1, "text/plain")
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_document_event_build
		BEFORE INSERT ON document_event_builds BEGIN SELECT RAISE(ABORT, 'reject build'); END`)

	_, err := s.StartDocumentEventRebuild(t.Context(),
		"20000000-0000-4000-8000-000000000001", storetest.FakeHash("d1"))
	require.ErrorContains(t, err, "reject build")
	require.Zero(t, documentEventStateCount(t, s), "epoch creation must roll back with receipt")
}

func checkDocumentEventBuildRefreshCountsCurrentTerminalAttempts(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	first := storetest.MustFile(t, s, s.RootID(), "first-build.txt", storetest.FakeHash("e1"), 1, "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second-build.txt", storetest.FakeHash("e2"), 1, "text/plain")
	build, err := s.StartDocumentEventRebuild(t.Context(),
		"30000000-0000-4000-8000-000000000001", storetest.FakeHash("e1"))
	require.NoError(t, err)

	firstTarget := storetest.RequireDocumentEventTarget(t, s, first.CurrentVersionID)
	secondTarget := storetest.RequireDocumentEventTarget(t, s, second.CurrentVersionID)
	firstCanonical := storetest.MustMarshalDocumentEvents(t,
		storetest.DocumentEventRecord(t, s.VaultID(), first.CurrentVersionID, "e"))
	_, err = s.PublishDocumentEvents(t.Context(), firstTarget, querystore.DocumentEventsDeriverFingerprint,
		storetest.RequireDocumentEventInputsSHA256(t, s, firstTarget), firstCanonical)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `DELETE FROM document_event_heads WHERE content_version_id=$1`,
		first.CurrentVersionID)
	targets, err := s.MissingDocumentEventTargetsAfter(
		t.Context(), querystore.DocumentEventsDeriverFingerprint, "", 10,
	)
	require.NoError(t, err)
	require.Equal(t, first.CurrentVersionID,
		storetest.ByTargetID(targets, first.CurrentVersionID).ContentVersionID,
		"an indexed attempt without its head must be eligible for derivation",
	)
	require.NoError(t, s.RefreshDocumentEventBuilds(t.Context()))
	build, err = s.DocumentEventBuild(t.Context(), build.OperationID)
	require.NoError(t, err)
	require.Zero(t, build.Scanned, "an indexed attempt without its valid head stays pending")
	require.Zero(t, build.Published)
	_, err = s.PublishDocumentEvents(t.Context(), firstTarget, querystore.DocumentEventsDeriverFingerprint,
		storetest.RequireDocumentEventInputsSHA256(t, s, firstTarget), firstCanonical)
	require.NoError(t, err)
	require.NoError(t, s.RefreshDocumentEventBuilds(t.Context()))
	build, err = s.DocumentEventBuild(t.Context(), build.OperationID)
	require.NoError(t, err)
	require.Equal(t, "running", build.State)
	require.Equal(t, int64(1), build.Scanned)
	require.Equal(t, int64(1), build.Published)
	require.Nil(t, build.FinishedAt)

	require.NoError(t, s.RecordDocumentEventAttempt(t.Context(), secondTarget,
		storetest.RequireDocumentEventInputsSHA256(t, s, secondTarget), "unavailable", []byte(`[{"code":"unsupported"}]`)))
	require.NoError(t, s.RefreshDocumentEventBuilds(t.Context()))
	build, err = s.DocumentEventBuild(t.Context(), build.OperationID)
	require.NoError(t, err)
	require.Equal(t, "failed", build.State)
	require.Equal(t, int64(2), build.Scanned)
	require.Equal(t, int64(1), build.Published)
	require.Equal(t, int64(1), build.Unavailable)
	require.NotNil(t, build.FinishedAt)

	newBuild, err := s.StartDocumentEventRebuild(t.Context(),
		"30000000-0000-4000-8000-000000000002", storetest.FakeHash("e2"))
	require.NoError(t, err)
	staleTarget := storetest.RequireDocumentEventTarget(t, s, second.CurrentVersionID)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return corestore.MarkDocumentEventDirtyTx(t.Context(), tx, second.CurrentVersionID, "changed")
	}))
	secondCanonical := storetest.MustMarshalDocumentEvents(t,
		storetest.DocumentEventRecord(t, s.VaultID(), second.CurrentVersionID, "f"))
	_, err = s.PublishDocumentEvents(t.Context(), staleTarget, querystore.DocumentEventsDeriverFingerprint,
		storetest.RequireDocumentEventInputsSHA256(t, s, staleTarget), secondCanonical)
	require.ErrorIs(t, err, peoplestore.ErrDocumentEventInputsChanged)
	require.NoError(t, s.RefreshDocumentEventBuilds(t.Context()))
	newBuild, err = s.DocumentEventBuild(t.Context(), newBuild.OperationID)
	require.NoError(t, err)
	require.Equal(t, "running", newBuild.State, "a stale terminal attempt cannot complete a build")
	require.Zero(t, newBuild.Scanned)
}

func documentEventStateCount(t *testing.T, s *store.Store) int {
	t.Helper()
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_event_state`).Scan(&count))
	return count
}

func TestDocumentEventAttemptValidation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	_, target := storetest.IngestDocumentEventTarget(t, s, "invalid-attempt.txt", "e6")
	digest := storetest.RequireDocumentEventInputsSHA256(t, s, target)
	err := s.RecordDocumentEventAttempt(t.Context(), target, digest, "indexed", []byte(`[]`))
	require.Error(t, err, "indexed attempts require atomic publication proof")
	err = s.RecordDocumentEventAttempt(t.Context(), target, digest, "retrying", []byte(`[]`))
	require.Error(t, err)
	err = s.RecordDocumentEventAttempt(t.Context(), target, digest, "failed", []byte(`[ ]`))
	require.Error(t, err, "diagnostics must use canonical JSON")
	err = s.RecordDocumentEventAttempt(t.Context(), target, digest, "failed",
		[]byte(`["`+strings.Repeat("x", peoplestore.MaxDocumentEventDiagnosticBytes)+`"]`))
	require.ErrorContains(t, err, "diagnostics exceed")
}
