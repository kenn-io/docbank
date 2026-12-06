package blob

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/store"
)

func TestPlacementKeepsSupervisorBusyDuringCommit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		metadata, blobs, runner, destination := placementTestVault(t)
		file, _ := placementTestFile(t, metadata, blobs, []byte("placement content"))
		plan, err := metadata.PlanPlacement(t.Context(), store.PlacementRequest{TargetNodeID: file.ID, SourceStoreID: metadata.PrimaryBlobStoreID(), DestinationStoreID: destination.ID})
		require.NoError(t, err)
		id := createPlacementOperation(t, metadata, plan)
		entered, release := make(chan struct{}), make(chan struct{})
		runner.Commit = func(ctx context.Context, fn func() error) error {
			select {
			case <-entered:
			default:
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return fn()
		}
		supervisor := jobs.New(t.Context(), nil)
		defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context()))) }()
		require.NoError(t, runner.Start(supervisor, id))
		<-entered
		idle := supervisor.WorkIdleFor()
		close(release)
		synctest.Wait()
		operation, err := metadata.StorageOperation(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, store.StorageOperationCompleted, operation.State)
		require.Zero(t, idle, "placement work must keep the daemon from idling out")
	})
}

func TestPlacementPauseAtObjectBoundaryThenCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		metadata, blobs, runner, destination := placementTestVault(t)
		first, _ := placementTestFile(t, metadata, blobs, []byte("first image"))
		_, _, err := metadata.Move(t.Context(), first.ID, metadata.RootID(), "first.txt", first.Revision)
		require.NoError(t, err)
		placementTestFile(t, metadata, blobs, []byte("second image"))
		plan, err := metadata.PlanPlacement(t.Context(), store.PlacementRequest{TargetNodeID: metadata.RootID(), SourceStoreID: metadata.PrimaryBlobStoreID(), DestinationStoreID: destination.ID})
		require.NoError(t, err)
		require.Len(t, plan.Hashes, 2)
		id := createPlacementOperation(t, metadata, plan)
		_, err = metadata.ClaimStorageOperation(t.Context(), id)
		require.NoError(t, err)
		control, err := metadata.SetLaneControl(t.Context(), store.LaneControl{Lane: "place", Paused: true, Concurrency: 1}, 1)
		require.NoError(t, err)
		paused := false
		runner.Commit = func(_ context.Context, fn func() error) error {
			if err := fn(); err != nil {
				return err
			}
			if !paused {
				paused = true
				current, err := metadata.LaneControl(t.Context(), "place")
				if err != nil {
					return err
				}
				current.Paused = true
				_, err = metadata.SetLaneControl(t.Context(), current, current.Revision)
				return err
			}
			return nil
		}
		// Paused admission parks the job on its lane poll timer.
		supervisor := jobs.New(t.Context(), nil)
		defer func() { require.NoError(t, supervisor.Shutdown(context.Background())) }()
		require.NoError(t, runner.Start(supervisor, id))
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		require.GreaterOrEqual(t, supervisor.WorkIdleFor(), time.Second)
		current, err := metadata.StorageOperation(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, store.StorageOperationQueued, current.State)
		require.Zero(t, current.CompletedObjects)
		control.Paused = false
		_, err = metadata.SetLaneControl(t.Context(), control, control.Revision)
		require.NoError(t, err)
		time.Sleep(jobs.LanePollInterval)
		synctest.Wait()
		current, err = metadata.StorageOperation(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, store.StorageOperationQueued, current.State)
		require.Equal(t, int64(1), current.CompletedObjects)
		require.Zero(t, supervisor.WorkIdleFor(), "completed work starts a new idle window")
		require.NotEmpty(t, current.ReceiptJSON)
		require.Empty(t, current.Error)
		require.NoError(t, metadata.RequestStorageOperationCancel(t.Context(), id))
		time.Sleep(jobs.LanePollInterval)
		synctest.Wait()
		current, err = metadata.StorageOperation(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, store.StorageOperationCancelled, current.State)
		require.Equal(t, int64(1), current.CompletedObjects)
	})
}

func TestPlacementDeferredRetryAllowsIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		metadata, _, runner, secondary := placementTestVault(t)
		plan, err := metadata.PlanPlacement(t.Context(), store.PlacementRequest{TargetNodeID: metadata.RootID(), SourceStoreID: secondary.ID, DestinationStoreID: metadata.PrimaryBlobStoreID(), RetireSource: true, Evacuate: true})
		require.NoError(t, err)
		require.NoError(t, metadata.BeginBlobStoreEvacuation(t.Context(), secondary.ID))
		id := createStorageOperation(t, metadata, "evacuate", plan)
		conflict, err := metadata.CreateStorageOperation(t.Context(), store.StorageOperationCreate{Kind: "repair", StoreReferences: []store.StorageOperationStoreReference{{StoreID: secondary.ID, Role: "source"}, {StoreID: metadata.PrimaryBlobStoreID(), Role: "destination"}}, RequestDigest: "abababababababababababababababababababababababababababababababab", RequestJSON: `{}`, PlanJSON: `{}`})
		require.NoError(t, err)
		_, err = metadata.ClaimStorageOperation(t.Context(), conflict.ID)
		require.NoError(t, err)
		supervisor := jobs.New(t.Context(), nil)
		defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context()))) }()
		require.NoError(t, runner.Start(supervisor, id))
		synctest.Wait()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.GreaterOrEqual(t, supervisor.WorkIdleFor(), 3*time.Second)
	})
}
