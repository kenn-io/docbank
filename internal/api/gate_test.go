package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"

	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/blob"
	internalconfig "go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func TestGateFreezerBlocksMutationOnlyUntilEnd(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewOperationGate()
		freezer := &gateFreezer{gate: g}
		require.NoError(t, freezer.Begin(t.Context()))
		t.Cleanup(func() { _ = freezer.End(context.Background()) })

		mutated := make(chan struct{})
		go func() {
			_ = g.mutate(t.Context(), func() error {
				close(mutated)
				return nil
			})
		}()
		synctest.Wait()
		select {
		case <-mutated:
			t.Fatal("mutation passed while backup freeze was held")
		default:
		}

		require.NoError(t, freezer.End(context.Background()))
		synctest.Wait()
		select {
		case <-mutated:
		default:
			t.Fatal("mutation remained blocked after backup freeze ended")
		}
		require.Error(t, freezer.End(context.Background()))
	})
}

func TestBackupCaptureBlocksPlacementAuthorityCommit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewOperationGate()
		captureStarted := make(chan struct{})
		releaseCapture := make(chan struct{})
		captureDone := make(chan error, 1)
		go func() {
			captureDone <- g.CaptureContext(context.Background(), func() error {
				close(captureStarted)
				<-releaseCapture
				return nil
			})
		}()
		<-captureStarted

		commitStarted := make(chan struct{})
		commitDone := make(chan error, 1)
		go func() {
			commitDone <- g.PhysicalMutate(t.Context(), func() error {
				close(commitStarted)
				return nil
			})
		}()
		synctest.Wait()
		select {
		case <-commitStarted:
			t.Fatal("placement authority commit started during backup capture")
		default:
		}
		close(releaseCapture)
		require.NoError(t, <-captureDone)
		synctest.Wait()
		select {
		case <-commitStarted:
		default:
			t.Fatal("placement authority commit did not resume after backup capture")
		}
		require.NoError(t, <-commitDone)
	})
}

func TestQueuedMaintenanceRejectsRouteMutation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewOperationGate()
		mutationEntered := make(chan struct{})
		releaseMutation := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseMutation) }) })
		mutationDone := make(chan error, 1)
		go func() {
			mutationDone <- g.MutateContext(t.Context(), func() error {
				close(mutationEntered)
				<-releaseMutation
				return nil
			})
		}()
		<-mutationEntered

		maintenanceDone := make(chan error, 1)
		go func() {
			maintenanceDone <- g.MaintainContext(t.Context(), func() error { return nil })
		}()
		synctest.Wait()
		g.admission.RLock()
		maintenanceQueued := g.maintenance == 1
		g.admission.RUnlock()
		assert.True(t, maintenanceQueued)

		err := g.mutate(t.Context(), func() error {
			t.Fatal("route mutation ran while maintenance was queued")
			return nil
		})
		var apiErr *Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, "maintenance_busy", apiErr.Code)
		assert.Equal(t, http.StatusServiceUnavailable, apiErr.Status)

		releaseOnce.Do(func() { close(releaseMutation) })
		synctest.Wait()
		require.NoError(t, <-mutationDone)
		require.NoError(t, <-maintenanceDone)
	})
}

// Scheduled packing often waits behind a scheduled capture. That wait must not
// turn every upload and edit into maintenance_busy for the whole capture.
func TestMaintenanceWaitingForBackupCaptureAdmitsRouteMutation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewOperationGate()
		captureEntered := make(chan struct{})
		releaseCapture := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseCapture) }) })
		captureDone := make(chan error, 1)
		go func() {
			captureDone <- g.CaptureContext(t.Context(), func() error {
				close(captureEntered)
				<-releaseCapture
				return nil
			})
		}()
		<-captureEntered

		maintenanceRan := false
		maintenanceDone := make(chan error, 1)
		go func() {
			maintenanceDone <- g.MaintainContext(t.Context(), func() error { maintenanceRan = true; return nil })
		}()
		synctest.Wait()

		mutated := false
		require.NoError(t, g.mutate(t.Context(), func() error { mutated = true; return nil }))
		assert.True(t, mutated)
		assert.False(t, maintenanceRan, "maintenance must still wait for the capture")

		releaseOnce.Do(func() { close(releaseCapture) })
		synctest.Wait()
		require.NoError(t, <-captureDone)
		require.NoError(t, <-maintenanceDone)
		assert.True(t, maintenanceRan)
	})
}

func TestDaemonLogicalMutationDoesNotFailCloseRouteMutations(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewOperationGate()
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- g.MutateContext(t.Context(), func() error { close(entered); <-release; return nil }) }()
		<-entered
		reached := false
		require.NoError(t, g.mutate(t.Context(), func() error { reached = true; return nil }))
		assert.True(t, reached)
		close(release)
		synctest.Wait()
		require.NoError(t, <-done)
	})
}

func TestCanceledQueuedMaintenanceStopsRejectingRouteMutation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewOperationGate()
		mutationEntered := make(chan struct{})
		releaseMutation := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseMutation) }) })
		go func() {
			_ = g.MutateContext(t.Context(), func() error {
				close(mutationEntered)
				<-releaseMutation
				return nil
			})
		}()
		<-mutationEntered

		ctx, cancel := context.WithCancel(t.Context())
		maintenanceDone := make(chan error, 1)
		go func() {
			maintenanceDone <- g.maintainContext(ctx, func() error {
				t.Error("canceled maintenance entered")
				return nil
			})
		}()
		synctest.Wait()
		g.admission.RLock()
		maintenanceQueued := g.maintenance == 1
		g.admission.RUnlock()
		assert.True(t, maintenanceQueued)

		cancel()
		synctest.Wait()
		require.ErrorIs(t, <-maintenanceDone, context.Canceled)
		require.NoError(t, g.mutate(t.Context(), func() error { return nil }),
			"canceled maintenance must stop rejecting mutations before the held mutation finishes")
		releaseOnce.Do(func() { close(releaseMutation) })
		synctest.Wait()
	})
}

func TestTryMaintainDefersWithoutBlockingWrites(t *testing.T) {
	t.Parallel()
	holdMutation := func(t *testing.T, g *OperationGate) func() {
		t.Helper()
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- g.MutateContext(t.Context(), func() error { close(entered); <-release; return nil })
		}()
		<-entered
		return func() { close(release); require.NoError(t, <-done) }
	}
	tests := []struct {
		name string
		// hold occupies the gate and returns its release.
		hold func(t *testing.T, g *OperationGate) func()
		// queuedMaintenance is the explicit maintenance the hold leaves
		// queued; route mutations are rejected only because of it.
		queuedMaintenance bool
	}{
		{name: "held daemon mutation", hold: holdMutation},
		{
			name: "held backup capture",
			hold: func(t *testing.T, g *OperationGate) func() {
				t.Helper()
				entered := make(chan struct{})
				release := make(chan struct{})
				done := make(chan error, 1)
				go func() {
					done <- g.CaptureContext(t.Context(), func() error { close(entered); <-release; return nil })
				}()
				<-entered
				return func() { close(release); require.NoError(t, <-done) }
			},
		},
		{
			name:              "explicit maintenance queued behind a mutation",
			queuedMaintenance: true,
			hold: func(t *testing.T, g *OperationGate) func() {
				t.Helper()
				releaseMutation := holdMutation(t, g)
				done := make(chan error, 1)
				go func() { done <- g.MaintainContext(t.Context(), func() error { return nil }) }()
				synctest.Wait()
				return func() { releaseMutation(); require.NoError(t, <-done) }
			},
		},
		{
			// A route mutation parked behind a backup freeze holds admission's
			// read side. Waiting for admission would wait for that freeze.
			name: "route mutation waiting for its slot",
			hold: func(t *testing.T, g *OperationGate) func() {
				t.Helper()
				freezer := &gateFreezer{gate: g}
				require.NoError(t, freezer.Begin(t.Context()))
				done := make(chan error, 1)
				go func() { done <- g.mutate(t.Context(), func() error { return nil }) }()
				synctest.Wait()
				return func() {
					// The miss released preservation before the freeze ended.
					require.True(t, g.preservation.TryAcquire(operationGateExclusiveWeight))
					g.preservation.Release(operationGateExclusiveWeight)
					require.NoError(t, freezer.End(t.Context()))
					require.NoError(t, <-done)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				g := NewOperationGate()
				release := tt.hold(t, g)

				admitted, err := g.TryMaintainContext(t.Context(), func() error {
					t.Error("deferred maintenance ran")
					return nil
				})
				require.NoError(t, err)
				assert.False(t, admitted)
				g.admission.RLock()
				queued := g.maintenance
				g.admission.RUnlock()
				if tt.queuedMaintenance {
					assert.Equal(t, 1, queued, "only the explicit maintenance may block writes")
				} else {
					assert.Zero(t, queued, "a deferred pass must not block writes")
					mutated := make(chan error, 1)
					go func() { mutated <- g.mutate(t.Context(), func() error { return nil }) }()
					release()
					require.NoError(t, <-mutated)
				}
				if tt.queuedMaintenance {
					release()
				}

				// The miss left nothing behind, so an idle gate admits the next try.
				ran := false
				admitted, err = g.TryMaintainContext(t.Context(), func() error { ran = true; return nil })
				require.NoError(t, err)
				assert.True(t, admitted)
				assert.True(t, ran)
			})
		})
	}
}

func TestTryMaintainRunsWhenIdleAndRejectsRoutesWhileRunning(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewOperationGate()
		packFailed := errors.New("pack failed")
		var routeErr error
		daemonMutated := make(chan error, 1)
		admitted, err := g.TryMaintainContext(t.Context(), func() error {
			routeErr = g.mutate(t.Context(), func() error {
				t.Error("route mutation ran during admitted maintenance")
				return nil
			})
			go func() { daemonMutated <- g.MutateContext(t.Context(), func() error { return nil }) }()
			synctest.Wait()
			select {
			case err := <-daemonMutated:
				t.Errorf("daemon mutation ran during admitted maintenance: %v", err)
			default:
			}
			return packFailed
		})
		assert.True(t, admitted)
		require.ErrorIs(t, err, packFailed)
		var apiErr *Error
		require.ErrorAs(t, routeErr, &apiErr)
		assert.Equal(t, "maintenance_busy", apiErr.Code)
		assert.Equal(t, http.StatusServiceUnavailable, apiErr.Status)

		require.NoError(t, <-daemonMutated)
		require.NoError(t, g.mutate(t.Context(), func() error { return nil }))
	})
}

func TestTryMaintainCanceledContextDoesNotRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := NewOperationGate()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		admitted, err := g.TryMaintainContext(ctx, func() error {
			t.Error("canceled maintenance ran")
			return nil
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, admitted)

		require.NoError(t, g.mutate(t.Context(), func() error { return nil }))
		require.True(t, g.preservation.TryAcquire(operationGateExclusiveWeight))
		g.preservation.Release(operationGateExclusiveWeight)
		require.True(t, g.mu.TryAcquire(operationGateExclusiveWeight))
		g.mu.Release(operationGateExclusiveWeight)
	})
}

func TestScheduledPackRunnerKeepsDeferringWhenBacklogCheckFails(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		metadata, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
		require.NoError(t, err)
		blobsDir := filepath.Join(root, "blobs")
		require.NoError(t, os.MkdirAll(filepath.Join(blobsDir, "tmp"), 0o700))
		blobs, err := blob.New(store.NewPackCatalog(metadata), blobsDir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = blobs.Close() })
		// Close metadata so LooseBacklog fails while the pass's context is active.
		require.NoError(t, metadata.Close())

		g := NewOperationGate()
		entered := make(chan struct{})
		release := make(chan struct{})
		mutationDone := make(chan error, 1)
		go func() {
			mutationDone <- g.MutateContext(t.Context(), func() error {
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered

		var logOutput bytes.Buffer
		runPass := ScheduledPackRunner(g, metadata, blobs, 1<<20, slog.New(slog.NewTextHandler(&logOutput, nil)))
		report, err := runPass(t.Context())
		require.ErrorIs(t, err, processing.ErrPackDeferred)
		assert.True(t, report.More, "a failed backlog check must assume loose content waits")
		assert.Contains(t, logOutput.String(), "level=WARN")
		assert.Contains(t, logOutput.String(), `msg="automatic packing deferral backlog check failed; continuing to defer"`)

		logOutput.Reset()
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = runPass(canceledCtx)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, logOutput.String())

		close(release)
		require.NoError(t, <-mutationDone)
	})
}

func TestScheduledPackDefersDuringBackupCaptureAndPacksAfter(t *testing.T) {
	t.Parallel()
	warmPackEncoders()
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Backup snapshots record wall-clock times; start the fake clock at now.
		time.Sleep(time.Until(now))
		root := t.TempDir()
		metadata, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = metadata.Close() })
		blobsDir := filepath.Join(root, "blobs")
		require.NoError(t, os.MkdirAll(filepath.Join(blobsDir, "tmp"), 0o700))
		blobs, err := blob.New(store.NewPackCatalog(metadata), blobsDir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = blobs.Close() })

		hash, size, err := blobs.WriteContext(t.Context(), strings.NewReader("scheduled pack capture"))
		require.NoError(t, err)
		_, err = metadata.CreateFile(t.Context(), metadata.RootID(), "capture.txt", hash, size, "text/plain")
		require.NoError(t, err)
		repo, err := backup.Init(filepath.Join(root, "backup"))
		require.NoError(t, err)

		g := NewOperationGate()
		cfg := internalconfig.Default()
		cfg.Server.APIKey = "test-api-key"
		server := NewServer(Deps{
			Store: metadata, Blobs: blobs, VaultRoot: root, Cfg: cfg, Gate: g,
		})
		t.Cleanup(server.Close)

		captureDone := make(chan error, 1)
		metadataCaptured := make(chan struct{})
		releaseCapture := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseCapture) }) })
		go func() {
			var pauseOnce sync.Once
			_, captureErr := createBackupSnapshot(t.Context(), repo,
				Deps{Store: metadata, Blobs: blobs, Cfg: cfg}, g,
				backupCreateRequest{Jobs: 1}, func(event backup.ProgressEvent) {
					if event.Stage == backup.ProgressStageMetadata && event.Final {
						pauseOnce.Do(func() {
							close(metadataCaptured)
							<-releaseCapture
						})
					}
				})
			captureDone <- captureErr
		}()
		select {
		case <-metadataCaptured:
		case captureErr := <-captureDone:
			require.NoError(t, captureErr)
			require.FailNow(t, "backup capture finished before the preservation boundary")
		}

		type passResult struct {
			report processing.PackReport
			err    error
			at     time.Time
		}
		runPass := ScheduledPackRunner(g, metadata, blobs, 1<<20, slog.New(slog.DiscardHandler))
		passes := make(chan passResult, 4)
		schedulerCtx, cancelScheduler := context.WithCancel(t.Context())
		defer cancelScheduler()
		schedulerDone := make(chan error, 1)
		started := time.Now()
		go func() {
			schedulerDone <- processing.RunPackSchedule(schedulerCtx, time.Hour,
				func(runCtx context.Context) (processing.PackReport, error) {
					report, err := runPass(runCtx)
					passes <- passResult{report: report, err: err, at: time.Now()}
					return report, err
				}, slog.New(slog.DiscardHandler))
		}()

		deferred := <-passes
		require.ErrorIs(t, deferred.err, processing.ErrPackDeferred)
		assert.True(t, deferred.report.More, "the deferred pass reports the waiting loose blob")
		assert.Zero(t, deferred.at.Sub(started), "a busy gate must defer the pass without waiting")

		body := strings.NewReader(fmt.Sprintf(
			`{"parent_id":%d,"name":"during-capture","kind":"dir"}`,
			metadata.RootID(),
		))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/api/v1/nodes", body)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", cfg.Server.APIKey)
		resp := httptest.NewRecorder()
		server.Handler().ServeHTTP(resp, req)
		assert.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())

		releaseOnce.Do(func() { close(releaseCapture) })
		require.NoError(t, <-captureDone)
		synctest.Wait()
		select {
		case pass := <-passes:
			t.Fatalf("deferred pass retried before its delay: %+v", pass)
		default:
		}

		packed := <-passes
		require.NoError(t, packed.err)
		assert.Equal(t, time.Minute, packed.at.Sub(started))
		assert.Equal(t, 1, packed.report.Stats.BlobsPacked)

		cancelScheduler()
		require.ErrorIs(t, <-schedulerDone, context.Canceled)
	})
}

func TestScheduledPackDefersDuringStorageLeaseAndPacksAfter(t *testing.T) {
	t.Parallel()
	warmPackEncoders()
	tests := []struct {
		name string
		hold func(context.Context, *blob.Store, func() error) error
	}{
		{
			name: "maintenance lease",
			hold: func(ctx context.Context, blobs *blob.Store, fn func() error) error {
				return blobs.WithMaintenance(ctx, fn)
			},
		},
		{
			name: "mutation lease",
			hold: func(ctx context.Context, blobs *blob.Store, fn func() error) error {
				return blobs.WithMutation(ctx, fn)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				metadata, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, metadata.Close()) })
				blobsDir := filepath.Join(root, "blobs")
				require.NoError(t, os.MkdirAll(filepath.Join(blobsDir, "tmp"), 0o700))
				blobs, err := blob.New(store.NewPackCatalog(metadata), blobsDir)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, blobs.Close()) })

				hash, size, err := blobs.WriteContext(t.Context(), strings.NewReader("scheduled pack lease content"))
				require.NoError(t, err)
				_, err = metadata.CreateFile(t.Context(), metadata.RootID(), "lease.txt", hash, size, "text/plain")
				require.NoError(t, err)

				g := NewOperationGate()
				cfg := internalconfig.Default()
				cfg.Server.APIKey = "test-api-key"
				server := NewServer(Deps{
					Store: metadata, Blobs: blobs, VaultRoot: root, Cfg: cfg, Gate: g,
				})
				t.Cleanup(server.Close)

				// Hold Kit's storage lease outside OperationGate, as placement and
				// evacuation source cleanup do.
				leaseHeld := make(chan struct{})
				releaseLease := make(chan struct{})
				var releaseOnce sync.Once
				t.Cleanup(func() { releaseOnce.Do(func() { close(releaseLease) }) })
				leaseDone := make(chan error, 1)
				go func() {
					leaseDone <- tt.hold(t.Context(), blobs, func() error {
						close(leaseHeld)
						<-releaseLease
						return nil
					})
				}()
				<-leaseHeld

				type passResult struct {
					report processing.PackReport
					err    error
					at     time.Time
				}
				runPass := ScheduledPackRunner(g, metadata, blobs, 1<<20, slog.New(slog.DiscardHandler))
				passes := make(chan passResult, 4)
				schedulerCtx, cancelScheduler := context.WithCancel(t.Context())
				defer cancelScheduler()
				schedulerDone := make(chan error, 1)
				started := time.Now()
				go func() {
					schedulerDone <- processing.RunPackSchedule(schedulerCtx, time.Hour,
						func(runCtx context.Context) (processing.PackReport, error) {
							report, err := runPass(runCtx)
							passes <- passResult{report: report, err: err, at: time.Now()}
							return report, err
						}, slog.New(slog.DiscardHandler))
				}()

				deferred := <-passes
				require.ErrorIs(t, deferred.err, processing.ErrPackDeferred)
				assert.True(t, deferred.report.More, "the deferred pass reports the waiting loose blob")
				assert.Zero(t, deferred.at.Sub(started), "a busy storage lease must defer without waiting")

				g.admission.RLock()
				queued := g.maintenance
				g.admission.RUnlock()
				assert.Zero(t, queued, "a pass deferred by Kit's storage lease must release the gate")

				body := strings.NewReader(fmt.Sprintf(
					`{"parent_id":%d,"name":"during-storage-lease","kind":"dir"}`,
					metadata.RootID(),
				))
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/api/v1/nodes", body)
				req.RemoteAddr = "127.0.0.1:1234"
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Api-Key", cfg.Server.APIKey)
				resp := httptest.NewRecorder()
				server.Handler().ServeHTTP(resp, req)
				assert.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())

				releaseOnce.Do(func() { close(releaseLease) })
				require.NoError(t, <-leaseDone)
				synctest.Wait()
				select {
				case pass := <-passes:
					t.Fatalf("deferred pass retried before its delay: %+v", pass)
				default:
				}

				packed := <-passes
				require.NoError(t, packed.err)
				assert.Equal(t, time.Minute, packed.at.Sub(started))
				assert.Equal(t, 1, packed.report.Stats.BlobsPacked)
				assert.False(t, packed.report.More)

				cancelScheduler()
				require.ErrorIs(t, <-schedulerDone, context.Canceled)
			})
		})
	}
}

func TestBackupCaptureBlocksGCButAllowsLiveDeletion(t *testing.T) {
	t.Parallel()
	warmPackEncoders()
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Backup snapshots record wall-clock times; start the fake clock at now.
		time.Sleep(time.Until(now))
		ctx := t.Context()
		d := backupTestDeps(t)
		root, metadata, blobs := d.VaultRoot, d.Store, d.Blobs

		source := filepath.Join(root, "source.txt")
		require.NoError(t, os.WriteFile(source, []byte("capture before collection"), 0o600))
		ing := &ingest.Ingester{Store: metadata, Blobs: blobs}
		require.NoError(t, blobs.WithMutation(ctx, func() error {
			report, err := ing.AddPaths(ctx, []string{source}, "/inbox")
			if err == nil {
				assert.Equal(t, 1, report.Added)
			}
			return err
		}))
		node, err := metadata.NodeByPath(ctx, "/inbox/source.txt")
		require.NoError(t, err)

		repo, err := backup.Init(filepath.Join(root, "backup"))
		require.NoError(t, err)
		g := d.Gate
		metadataCaptured := make(chan struct{})
		resumeBackup := make(chan struct{})
		var resumeOnce sync.Once
		t.Cleanup(func() { resumeOnce.Do(func() { close(resumeBackup) }) })
		type captureResult struct {
			snapshot BackupSnapshot
			err      error
		}
		captured := make(chan captureResult, 1)
		go func() {
			var pauseOnce sync.Once
			snapshot, err := createBackupSnapshot(ctx, repo, d, g,
				backupCreateRequest{Jobs: 1}, func(event backup.ProgressEvent) {
					if event.Stage == backup.ProgressStageMetadata && event.Final {
						pauseOnce.Do(func() {
							close(metadataCaptured)
							<-resumeBackup
						})
					}
				})
			captured <- captureResult{snapshot: snapshot, err: err}
		}()
		select {
		case <-metadataCaptured:
		case result := <-captured:
			require.NoError(t, result.err)
			t.Fatal("backup finished before the post-metadata capture boundary")
		}

		// The short exclusive freeze is over: an ordinary mutation can remove
		// the live node while the pinned snapshot still requires its blob.
		require.NoError(t, g.mutate(t.Context(), func() error {
			if _, _, err := metadata.Trash(ctx, node.ID, node.Revision); err != nil {
				return err
			}
			_, err := metadata.TrashEmpty(ctx, 0, true)
			return err
		}))

		maintenanceAttempted := make(chan struct{})
		maintenanceEntered := make(chan struct{})
		type gcResult struct {
			report GCReport
			err    error
		}
		collected := make(chan gcResult, 1)
		go func() {
			close(maintenanceAttempted)
			var report GCReport
			err := g.MaintainContext(t.Context(), func() error {
				close(maintenanceEntered)
				return blobs.WithMutation(ctx, func() error {
					var err error
					report, err = runGC(ctx, d, true)
					return err
				})
			})
			collected <- gcResult{report: report, err: err}
		}()
		<-maintenanceAttempted
		// GC now waits for maintenance admission behind the paused backup.
		synctest.Wait()
		select {
		case <-maintenanceEntered:
			t.Fatal("GC entered while the backup still required pinned content")
		default:
		}

		resumeOnce.Do(func() { close(resumeBackup) })
		result := <-captured
		require.NoError(t, result.err)
		assert.Equal(t, int64(1), result.snapshot.Files)

		gc := <-collected
		require.NoError(t, gc.err)
		assert.Equal(t, 1, gc.report.Removed)

		verified, err := backup.Verify(ctx, repo, backupapp.New("test"), backup.VerifyOptions{})
		require.NoError(t, err)
		assert.Empty(t, verified.Problems)
	})
}
