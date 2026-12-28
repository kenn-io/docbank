package store

import (
	"bytes"
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
)

func savedQueryRunCount(t *testing.T, s *Store, id string, photos bool) int {
	t.Helper()
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM saved_query_runs WHERE saved_query_id=$1 AND photos=$2`, id, corestore.BoolInt(photos),
	).Scan(&count))
	return count
}

func persistedSavedQueryRun(t *testing.T, s *Store, id string) querystore.SavedQueryRun {
	t.Helper()
	run, err := querystore.ScanSavedQueryRun(s.DB.QueryRowContext(t.Context(), querystore.SavedQueryRunSelect+` WHERE run_id=$1`, id))
	require.NoError(t, err)
	return run
}

func TestSavedQueryRunRechecksPreserveResolverErrors(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	definition, err := s.CreateSavedQuery(t.Context(), "root", "", querystore.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	dependencies := []query.Dependency{{Kind: query.ReferenceSaved, ID: definition.ID, Revision: definition.Revision}}
	tx, err := s.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.InsertSavedQueryRunTx(canceled, tx, definition.ID, definition.Revision, querystore.SnapshotProjection{}, querystore.SnapshotPage{})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, s.RecheckSavedQueryRunDependencies(canceled, tx, dependencies), context.Canceled)

	mustExec(t, tx, `DELETE FROM saved_queries WHERE id=?`, definition.ID)
	_, err = s.InsertSavedQueryRunTx(t.Context(), tx, definition.ID, definition.Revision, querystore.SnapshotProjection{}, querystore.SnapshotPage{})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	require.ErrorIs(t, s.RecheckSavedQueryRunDependencies(t.Context(), tx, dependencies), corestore.ErrStaleRevision)

	require.NoError(t, tx.Rollback())
	_, err = s.InsertSavedQueryRunTx(t.Context(), tx, definition.ID, definition.Revision, querystore.SnapshotProjection{}, querystore.SnapshotPage{})
	require.ErrorIs(t, err, sql.ErrTxDone)
	require.ErrorIs(t, s.RecheckSavedQueryRunDependencies(t.Context(), tx, dependencies), sql.ErrTxDone)
}

func TestSavedQueryRunMaterializesBeforeEnteringMutationGate(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	mustFile(t, s, s.RootID(), "member.txt", fakeHash("receipt-gate"), 1, "text/plain")
	definition, err := s.CreateSavedQuery(t.Context(), "root", "", querystore.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	var materializedRows int64
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
		ChargeHook: func(_ context.Context, _ string, rows, _ int64) error {
			materializedRows += rows
			return nil
		},
	})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	_, page, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, querystore.SnapshotRequest{},
		func(_ context.Context, write func() error) error {
			assert.Equal(t, int64(1), materializedRows, "materialization must finish before mutation admission")
			assert.Zero(t, savedQueryRunCount(t, s, definition.ID, false), "receipt must not be written before mutation admission")
			return write()
		})
	require.NoError(t, err)
	assert.Equal(t, int64(1), page.Total)
	assert.Equal(t, 1, savedQueryRunCount(t, s, definition.ID, false))
}

func TestSavedQueryRunUsesSavedDefinitionAndRetainsComparisonReceipts(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			mustFile(t, s, s.RootID(), "first.txt", fakeHash("saved-run-first"), 7, "text/plain")
			browsePhotoNode(t, s, "visible.jpg", browseHash("saved-run-visible"), "image/jpeg")
			browsePhotoNode(t, s, "second.jpg", browseHash("saved-run-second-photo"), "image/jpeg")
			definition, err := s.CreateSavedQuery(t.Context(), "Everything", "", querystore.SavedQueryKindQuery, []byte(`{}`))
			require.NoError(t, err)

			now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
			service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
				Now: func() time.Time {
					result := now
					now = now.Add(time.Nanosecond)
					return result
				},
				Rand: bytes.NewReader(bytes.Join([][]byte{
					bytes.Repeat([]byte{0x41}, querystore.SnapshotIDBytes),
					bytes.Repeat([]byte{0x42}, querystore.SnapshotIDBytes),
					bytes.Repeat([]byte{0x43}, querystore.SnapshotIDBytes),
					bytes.Repeat([]byte{0x44}, querystore.SnapshotIDBytes),
					bytes.Repeat([]byte{0x45}, querystore.SnapshotIDBytes),
				}, nil)),
				HMACKey: bytes.Repeat([]byte{0x42}, 32),
			})
			t.Cleanup(func() { require.NoError(t, service.Close()) })

			first, firstPage, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision,
				querystore.SnapshotRequest{Query: snapshotTestQuery(t, `{"text":"must-not-override"}`)}, nil)
			require.NoError(t, err)
			assert.Equal(t, int64(3), first.Total)
			assert.Equal(t, first.SnapshotID, firstPage.SnapshotID)
			assert.Equal(t, definition.Fingerprint, first.QueryFingerprint)
			assert.Empty(t, first.PreviousRunID)
			assert.Equal(t, querystore.SavedQueryRunComparison{}, first.Comparison)
			photoFirst, photoPage, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision,
				querystore.SnapshotRequest{Photos: true}, nil)
			require.NoError(t, err)
			assert.True(t, photoFirst.Photos)
			assert.Equal(t, int64(2), photoFirst.Total)
			assert.Equal(t, definition.Fingerprint, photoPage.QueryFingerprint)
			assert.Empty(t, photoFirst.PreviousRunID)

			mustFile(t, s, s.RootID(), "second.txt", fakeHash("saved-run-second"), 11, "text/plain")
			second, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, querystore.SnapshotRequest{}, nil)
			require.NoError(t, err)
			assert.Equal(t, int64(4), second.Total)
			assert.Equal(t, first.RunID, second.PreviousRunID)
			assert.False(t, second.Comparison.DefinitionChanged)
			assert.True(t, second.Comparison.HashChanged)
			assert.Equal(t, int64(1), second.Comparison.TotalDelta)
			photoSecond, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision,
				querystore.SnapshotRequest{Photos: true}, nil)
			require.NoError(t, err)
			assert.Equal(t, photoFirst.RunID, photoSecond.PreviousRunID)
			assert.False(t, photoSecond.Comparison.HashChanged)
			updated, err := s.UpdateSavedQuery(t.Context(), definition.ID, definition.Revision,
				querystore.SavedQueryPatch{Payload: new([]byte(`{"sort":{"direction":"desc","field":"name"}}`))})
			require.NoError(t, err)
			third, _, err := service.RunSaved(t.Context(), "owner", updated.ID, updated.Revision, querystore.SnapshotRequest{}, nil)
			require.NoError(t, err)
			assert.Equal(t, second.RunID, third.PreviousRunID)
			assert.True(t, third.Comparison.DefinitionChanged)
			assert.False(t, third.Comparison.HashChanged)
			assert.Zero(t, third.Comparison.TotalDelta)

			assert.Equal(t, 3, savedQueryRunCount(t, s, definition.ID, false))
			assert.Equal(t, 2, savedQueryRunCount(t, s, definition.ID, true))
			assert.Equal(t, third, persistedSavedQueryRun(t, s, third.RunID))
			assert.Equal(t, photoSecond, persistedSavedQueryRun(t, s, photoSecond.RunID))
		})
	}
}

func TestSavedQueryRunRejectsStaleDefinitionAndChangedDependencyWithoutReceiptOrHandle(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		create func(*testing.T, *Store) (querystore.SavedQuery, func(*testing.T, *Store))
	}{
		{
			name: "root definition",
			create: func(t *testing.T, s *Store) (querystore.SavedQuery, func(*testing.T, *Store)) {
				t.Helper()
				root, err := s.CreateSavedQuery(t.Context(), "root", "", querystore.SavedQueryKindQuery, []byte(`{}`))
				require.NoError(t, err)
				return root, func(t *testing.T, s *Store) {
					t.Helper()
					_, err := s.UpdateSavedQuery(t.Context(), root.ID, root.Revision,
						querystore.SavedQueryPatch{Description: new("changed")})
					require.NoError(t, err)
				}
			},
		},
		{
			name: "nested dependency",
			create: func(t *testing.T, s *Store) (querystore.SavedQuery, func(*testing.T, *Store)) {
				t.Helper()
				child, err := s.CreateSavedQuery(t.Context(), "child", "", querystore.SavedQueryKindQuery, []byte(`{}`))
				require.NoError(t, err)
				root, err := s.CreateSavedQuery(t.Context(), "root", "", querystore.SavedQueryKindQuery,
					[]byte(`{"syntax":"advanced","text":"saved:child"}`))
				require.NoError(t, err)
				return root, func(t *testing.T, s *Store) {
					t.Helper()
					_, err := s.UpdateSavedQuery(t.Context(), child.ID, child.Revision,
						querystore.SavedQueryPatch{Description: new("changed")})
					require.NoError(t, err)
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestStore(t)
			mustFile(t, s, s.RootID(), "member.txt", fakeHash("saved-run-stale"), 1, "text/plain")
			definition, mutate := test.create(t, s)
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
				HMACKey: bytes.Repeat([]byte{0x43}, 32),
				ChargeHook: func(ctx context.Context, _ string, rows, _ int64) error {
					if rows == 0 {
						return nil
					}
					entered <- struct{}{}
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			})
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			result := make(chan error, 1)
			go func() {
				_, _, runErr := service.RunSaved(context.Background(), "owner", definition.ID,
					definition.Revision, querystore.SnapshotRequest{}, nil)
				result <- runErr
			}()
			<-entered
			mutate(t, s)
			close(release)
			require.ErrorIs(t, <-result, corestore.ErrStaleRevision)
			assert.Zero(t, savedQueryRunCount(t, s, definition.ID, false))
			assert.Equal(t, querystore.SnapshotCacheStats{}, service.Stats())
		})
	}
}

func TestSavedQueryRunConcurrentReceiptsFormOnePreviousRunChain(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	mustFile(t, s, s.RootID(), "member.txt", fakeHash("saved-run-concurrent"), 1, "text/plain")
	definition, err := s.CreateSavedQuery(t.Context(), "root", "", querystore.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{0x44}, 32)})
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	start := make(chan struct{})
	results := make(chan querystore.SavedQueryRun, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			run, _, runErr := service.RunSaved(context.Background(), "owner", definition.ID,
				definition.Revision, querystore.SnapshotRequest{}, nil)
			results <- run
			errs <- runErr
		})
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for runErr := range errs {
		require.NoError(t, runErr)
	}
	runs := make([]querystore.SavedQueryRun, 0, 2)
	for run := range results {
		runs = append(runs, run)
	}
	require.Len(t, runs, 2)
	ids := map[string]bool{runs[0].RunID: true, runs[1].RunID: true}
	linked := 0
	for _, run := range runs {
		if run.PreviousRunID != "" {
			linked++
			assert.True(t, ids[run.PreviousRunID])
			assert.NotEqual(t, run.RunID, run.PreviousRunID)
		}
	}
	assert.Equal(t, 1, linked)
}

func TestSavedQueryRunConcurrentCommitOrderChoosesPreviousChainHead(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	definition, err := s.CreateSavedQuery(t.Context(), "root", "", querystore.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var finalizers atomic.Int64
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
		HMACKey: bytes.Repeat([]byte{0x46}, 32),
		SavedRunBeforeCommitHook: func(context.Context) error {
			if finalizers.Add(1) == 1 {
				close(firstEntered)
				<-releaseFirst
			}
			return nil
		},
	})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	type result struct {
		run querystore.SavedQueryRun
		err error
	}
	firstResult := make(chan result, 1)
	go func() {
		run, _, runErr := service.RunSaved(context.Background(), "owner-a", definition.ID,
			definition.Revision, querystore.SnapshotRequest{}, nil)
		firstResult <- result{run: run, err: runErr}
	}()
	<-firstEntered
	second, _, err := service.RunSaved(t.Context(), "owner-b", definition.ID,
		definition.Revision, querystore.SnapshotRequest{}, nil)
	require.NoError(t, err)
	close(releaseFirst)
	first := <-firstResult
	require.NoError(t, first.err)
	assert.Equal(t, second.RunID, first.run.PreviousRunID)

	other, err := s.CreateSavedQuery(t.Context(), "other", "", querystore.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	unrelated, _, err := service.RunSaved(t.Context(), "owner-d", other.ID,
		other.Revision, querystore.SnapshotRequest{}, nil)
	require.NoError(t, err)
	assert.Empty(t, unrelated.PreviousRunID)

	third, _, err := service.RunSaved(t.Context(), "owner-c", definition.ID,
		definition.Revision, querystore.SnapshotRequest{}, nil)
	require.NoError(t, err)
	assert.Equal(t, first.run.RunID, third.PreviousRunID,
		"the next receipt must follow commit order even when materialization timestamps were inverted")
	assert.Equal(t, 3, savedQueryRunCount(t, s, definition.ID, false))
	assert.Equal(t, 1, savedQueryRunCount(t, s, other.ID, false))
	assert.Equal(t, unrelated, persistedSavedQueryRun(t, s, unrelated.RunID))
}

func TestSavedQueryRunCanceledAdmissionAndDefinitionDeletionLeaveNoAuthority(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	definition, err := s.CreateSavedQuery(t.Context(), "root", "", querystore.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{0x45}, 32)})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = service.RunSaved(canceled, "owner", definition.ID, definition.Revision, querystore.SnapshotRequest{}, nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, savedQueryRunCount(t, s, definition.ID, false))

	run, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, querystore.SnapshotRequest{}, nil)
	require.NoError(t, err)
	_, err = s.DeleteSavedQuery(t.Context(), definition.ID, definition.Revision)
	require.NoError(t, err)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM saved_query_runs WHERE run_id=?`, run.RunID).Scan(&count))
	assert.Zero(t, count, "deleting the definition must cascade its receipts")
}

func TestSavedQueryRunFinalizationCancellationBoundaries(t *testing.T) {
	t.Parallel()
	t.Run("revocation before commit rolls back receipt and reservation", func(t *testing.T) {
		s := newTestStore(t)
		definition, err := s.CreateSavedQuery(t.Context(), "root", "", querystore.SavedQueryKindQuery, []byte(`{}`))
		require.NoError(t, err)
		entered := make(chan struct{})
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			HMACKey: bytes.Repeat([]byte{0x61}, 32),
			SavedRunBeforeCommitHook: func(ctx context.Context) error {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		result := make(chan error, 1)
		go func() {
			_, _, runErr := service.RunSaved(context.Background(), "owner", definition.ID,
				definition.Revision, querystore.SnapshotRequest{}, nil)
			result <- runErr
		}()
		<-entered
		service.Revoke("owner")
		require.ErrorIs(t, <-result, context.Canceled)
		assert.Zero(t, savedQueryRunCount(t, s, definition.ID, false))
		assert.Equal(t, querystore.SnapshotCacheStats{}, service.Stats())
	})

	t.Run("shutdown after commit is bounded and leaves receipt gone", func(t *testing.T) {
		s := newTestStore(t)
		definition, err := s.CreateSavedQuery(t.Context(), "root", "", querystore.SavedQueryKindQuery, []byte(`{}`))
		require.NoError(t, err)
		committed := make(chan struct{})
		release := make(chan struct{})
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			HMACKey: bytes.Repeat([]byte{0x62}, 32),
			SavedRunCommittedHook: func() {
				close(committed)
				<-release
			},
		})
		result := make(chan struct {
			run  querystore.SavedQueryRun
			page querystore.SnapshotPage
			err  error
		}, 1)
		go func() {
			run, page, runErr := service.RunSaved(context.Background(), "owner", definition.ID,
				definition.Revision, querystore.SnapshotRequest{}, nil)
			result <- struct {
				run  querystore.SavedQueryRun
				page querystore.SnapshotPage
				err  error
			}{run, page, runErr}
		}()
		<-committed
		assert.Equal(t, 1, savedQueryRunCount(t, s, definition.ID, false), "receipt is durable before cache finalization")
		shutdownCtx, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, service.Shutdown(shutdownCtx), context.Canceled)
		close(release)
		got := <-result
		require.NoError(t, got.err)
		assert.Equal(t, got.run, persistedSavedQueryRun(t, s, got.run.RunID))
		assert.Equal(t, got.run.SnapshotID, got.page.SnapshotID)
		require.NoError(t, service.Close())
		_, err = service.Page(t.Context(), "owner", got.run.SnapshotID, "")
		require.ErrorIs(t, err, querystore.ErrSnapshotGone)
	})
}
