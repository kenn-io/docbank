package processing

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/packstore"
)

type vectorClaimGate struct {
	processingOperationGate

	mutate func(func() error) error
}

func (g vectorClaimGate) MutateContext(_ context.Context, fn func() error) error {
	return g.mutate(fn)
}

func vectorBuildToken(t *testing.T, fixture publicationFixture, space string) int {
	t.Helper()
	var token int
	require.NoError(t, fixture.catalog.DB.QueryRowContext(t.Context(), `SELECT fencing_token FROM vector_index_build_jobs WHERE vector_space_id=?`, space).Scan(&token))
	return token
}

func TestRequestedDocumentsShareNextVectorBuild(t *testing.T) {
	t.Parallel()
	fixture, _, embedding, _ := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
	mustScanOnce(t, embedding)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	captures := storetest.CountVectorSourceCaptures(t, fixture.catalog)
	_, err = fixture.catalog.CaptureVectorIndexSourceChecksum(t.Context(), spaces[0])
	require.NoError(t, err)
	captures.Store(0)
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		started, release := make(chan struct{}), make(chan struct{})
		firstErr := errors.New("first claim failed")
		gate := vectorClaimGate{mutate: func(fn func() error) error {
			if calls.Add(1) == 1 {
				close(started)
				<-release
				return firstErr
			}
			return fn()
		}}
		service := &Service{catalog: fixture.catalog, blobs: fixture.blobs, gate: gate}
		start := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() { done <- service.rebuildVectorSpaces(ctx, spaces) }()
			return done
		}
		first := start(t.Context())
		<-started
		a, b := start(t.Context()), start(t.Context())
		ctx, cancel := context.WithCancel(t.Context())
		waiter := start(ctx)
		synctest.Wait()
		beforeRelease := calls.Load()
		cancel()
		waitErr := <-waiter
		close(release)
		require.EqualValues(t, 1, beforeRelease, "overlapping requests must not compete for claims")
		require.ErrorIs(t, waitErr, context.Canceled)
		require.ErrorIs(t, <-first, firstErr)
		require.NoError(t, <-a)
		require.NoError(t, <-b)
		require.Equal(t, 1, vectorBuildToken(t, fixture, spaces[0]))
		require.EqualValues(t, 2, captures.Load(), "only the failed claim and its replacement need full membership")
	})
}

func embedSecondDocument(t *testing.T, fixture publicationFixture, embedding *EmbeddingWorker, sibling processingstore.EmbeddingJobRequest) {
	t.Helper()
	receipt := mustWriteBlob(t, fixture.blobs, bytes.NewReader([]byte("second document for incremental rebuild")))
	secondNode := mustFile(t, fixture.catalog, fixture.catalog.RootID(), "second.txt", receipt.Hash, receipt.Size, "text/plain", processingBlobPhysical(t, receipt))
	sibling.ContentVersionID = secondNode.CurrentVersionID
	sibling.InputGeneration.ID = workerHash("second-incremental-generation")
	sibling.InputGeneration.SourceVersionID = secondNode.CurrentVersionID
	sibling.InputGeneration.GenerationChecksum = receipt.Hash
	sibling.InputGeneration.Inputs = []processingstore.EmbeddingInputReference{{ID: secondNode.CurrentVersionID, RenderedChecksum: receipt.Hash}}
	mustEnqueueEmbedding(t, fixture.catalog, sibling)
	require.Equal(t, 1, mustScanOnce(t, embedding))
}

func TestRequestedDocumentAfterVectorPublication(t *testing.T) {
	t.Parallel()
	fixture, _, embedding, request := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
	mustScanOnce(t, embedding)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	space := spaces[0]
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		published, release := make(chan struct{}), make(chan struct{})
		var paused atomic.Bool
		gate := vectorClaimGate{mutate: func(fn func() error) error {
			if err := fn(); err != nil {
				return err
			}
			if _, err := fixture.catalog.ActiveVectorIndexHead(ctx, space); err == nil && paused.CompareAndSwap(false, true) {
				close(published)
				<-release
			}
			return nil
		}}
		service := &Service{catalog: fixture.catalog, blobs: fixture.blobs, gate: gate}
		done := make(chan error, 2)
		go func() { done <- service.rebuildVectorSpaces(ctx, spaces) }()
		<-published
		_, err := fixture.catalog.CaptureVectorIndexSourceChecksum(ctx, space)
		require.NoError(t, err)
		embedSecondDocument(t, fixture, embedding, request)
		go func() { done <- service.rebuildVectorSpaces(ctx, spaces) }()
		synctest.Wait()
		token := vectorBuildToken(t, fixture, space)
		close(release)
		require.Equal(t, 1, token)
		require.NoError(t, <-done)
		require.NoError(t, <-done)
		require.Equal(t, 2, vectorBuildToken(t, fixture, space))

		source, err := fixture.catalog.CaptureVectorIndexSource(ctx, space)
		require.NoError(t, err)
		require.Len(t, source.Members, 2)
		read := func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		}
		payload, err := read(ctx, source.Members[0])
		require.NoError(t, err)
		set, _, err := document.DecodeVectorSetV1(payload, document.VectorBounds{MaxRows: 100_000, MaxDimension: 1_048_576, MaxBytes: len(payload)})
		require.NoError(t, err)
		worker, err := service.newVectorIndexWorker(read)
		require.NoError(t, err)
		lease, err := worker.Acquire(ctx, space, "after-publication")
		require.NoError(t, err)
		hits, err := lease.Search(ctx, set.Vectors[0], 2)
		require.NoError(t, lease.Release(ctx))
		require.NoError(t, err)
		require.Len(t, hits, 2)
		require.ElementsMatch(t, []string{source.Members[0].VectorSetID, source.Members[1].VectorSetID}, []string{hits[0].SetID, hits[1].SetID})
	})
}

func TestVectorIndexFailedReadReleasesBuildClaim(t *testing.T) {
	t.Parallel()
	checkVectorIndexFailedReadReleasesBuildClaim(t, newPublicationFixture)
}

func checkVectorIndexFailedReadReleasesBuildClaim(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, _, embedding, _ := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	mustScanOnce(t, embedding)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	failRead := true
	worker := mustIndexWorker(t, IndexWorkerConfig{
		Mutate:  newTestOperationGate().MutateContext,
		Catalog: fixture.catalog, Owner: "index-worker", BuildLease: 30 * time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			if failRead {
				return nil, io.ErrUnexpectedEOF
			}
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	failRead = false
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err, "a known failed attempt must release its claim immediately")
}

func TestVectorIndexRebuildWaitsForMaintenanceAdmission(t *testing.T) {
	t.Parallel()
	fixture, _, embedding, _ := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
	mustScanOnce(t, embedding)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	gate := newTestOperationGate()
	worker := mustIndexWorker(t, IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: gate.MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	require.NoError(t, gate.MaintainContext(t.Context(), func() error {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			defer cancel()
			_, err := worker.Rebuild(ctx, spaces[0])
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
		_, err = fixture.catalog.ActiveVectorIndexGeneration(t.Context(), spaces[0])
		require.ErrorIs(t, err, corestore.ErrNotFound)
		return nil
	}))
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err, "rebuild resumes when maintenance releases admission")
}

func TestVectorIndexWorkerRetiresTrashedSource(t *testing.T) {
	t.Parallel()
	checkVectorIndexWorkerRetiresTrashedSource(t, newPublicationFixture)
}

func TestVectorIndexWorkerEmptySpaceAllowsIdleAndRecovers(t *testing.T) {
	t.Parallel()
	fixture, _, embedding, _ := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
	mustScanOnce(t, embedding)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	worker := mustIndexWorker(t, IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Second,
		ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	mustRebuild(t, worker, spaces[0])
	node, _, err := fixture.catalog.TrashPath(t.Context(), "/synthetic.png")
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var enteredOnce sync.Once
		mutate := worker.mutate
		worker.mutate = func(ctx context.Context, fn func() error) error {
			enteredOnce.Do(func() { close(entered) })
			select {
			case <-release:
				return mutate(ctx, fn)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		supervisor := jobs.New(t.Context(), nil)
		defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context()))) }()
		require.NoError(t, supervisor.StartWorker("vector-index", worker.Run))
		<-entered
		require.Zero(t, supervisor.WorkIdleFor(), "retirement is in progress")
		close(release)
		synctest.Wait()
		_, err := fixture.catalog.ActiveVectorIndexHead(t.Context(), spaces[0])
		require.ErrorIs(t, err, corestore.ErrNotFound)
		require.Zero(t, supervisor.WorkIdleFor(), "retirement restarts the idle window")
		time.Sleep(time.Second)
		synctest.Wait()
		require.Positive(t, supervisor.WorkIdleFor(), "empty scans leave the window running")
		_, _, err = fixture.catalog.Restore(t.Context(), node.ID, corestore.UnconditionalRev)
		require.NoError(t, err)
		time.Sleep(time.Second)
		synctest.Wait()
		_, err = fixture.catalog.ActiveVectorIndexHead(t.Context(), spaces[0])
		require.NoError(t, err)
		require.Zero(t, supervisor.WorkIdleFor(), "rebuilding restarts the idle window")
	})
}

func checkVectorIndexWorkerRetiresTrashedSource(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, _, embedding, _ := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	mustScanOnce(t, embedding)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	worker := mustIndexWorker(t, IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	active := mustRebuild(t, worker, spaces[0])
	_, _, err = fixture.catalog.TrashPath(t.Context(), "/synthetic.png")
	require.NoError(t, err)
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = fixture.catalog.ActiveVectorIndexGeneration(t.Context(), spaces[0])
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = fixture.catalog.LoadVectorIndexGeneration(t.Context(), active.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestVectorIndexMaintenanceCanRunDuringPayloadRead(t *testing.T) {
	t.Parallel()
	checkVectorIndexMaintenanceCanRunDuringPayloadRead(t, newPublicationFixture)
}

func checkVectorIndexMaintenanceCanRunDuringPayloadRead(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, _, embedding, _ := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	mustScanOnce(t, embedding)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	gate := newTestOperationGate()
	worker := mustIndexWorker(t, IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: gate.MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			maintenanceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := gate.MaintainContext(maintenanceCtx, func() error { return nil }); err != nil {
				return nil, err
			}
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err, "payload reads must not hold maintenance admission")
}

func TestVectorIndexMissingPayloadWaitsForMaintenanceBeforeAbandoning(t *testing.T) {
	t.Parallel()
	fixture, _, embedding, _ := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
	mustScanOnce(t, embedding)
	synctest.Test(t, func(t *testing.T) {
		gate := newTestOperationGate()
		held, done := make(chan struct{}), make(chan error, 1)
		worker := mustIndexWorker(t, IndexWorkerConfig{
			Catalog: fixture.catalog, Mutate: gate.MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
			ReadVectorSet: func(ctx context.Context, _ processingstore.VectorIndexMember) ([]byte, error) {
				go func() {
					done <- gate.MaintainContext(ctx, func() error {
						close(held)
						time.Sleep(6 * time.Second)
						return nil
					})
				}()
				<-held
				return nil, processingstore.ErrVectorSetUnavailable
			},
		})
		report, restoreErr := worker.Restore(t.Context())
		require.NoError(t, <-done)
		require.NoError(t, restoreErr, "maintenance admission must not turn unavailable coverage into a terminal cleanup timeout")
		require.Len(t, report.Unavailable, 1)
	})
}

func TestVectorIndexRestoresRetainedVectors(t *testing.T) {
	t.Parallel()
	checkVectorIndexRestoresRetainedVectors(t, newPublicationFixture)
}

func checkVectorIndexRestoresRetainedVectors(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	for _, kind := range []document.EmbeddingInputKind{document.EmbeddingInputOriginalFile, document.EmbeddingInputRenditionChunk} {
		t.Run(string(kind), func(t *testing.T) {
			fixture, provider, embedding, _ := embeddingWorkerWithFixture(t, makeFixture, kind)
			count := mustScanOnce(t, embedding)
			require.Equal(t, 1, count)
			calls := provider.runtime.calls()
			spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
			require.NoError(t, err)
			require.Len(t, spaces, 1)
			space := spaces[0]
			source, err := fixture.catalog.CaptureVectorIndexSource(t.Context(), space)
			require.NoError(t, err)
			require.Len(t, source.Members, 1)
			member := source.Members[0]
			payload, err := fixture.catalog.ReadVectorIndexVectorSet(t.Context(), fixture.blobs, member)
			require.NoError(t, err)
			require.NoError(t, fixture.blobs.Remove(member.PayloadBlobHash))
			indexer := mustIndexWorker(t, IndexWorkerConfig{
				Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "restore-index",
				BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
				ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
					return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
				},
			})
			report, err := indexer.Restore(t.Context())
			require.NoError(t, err)
			require.Empty(t, report.Rebuilt)
			require.Len(t, report.Unavailable, 1)
			require.Equal(t, []processingstore.VectorIndexUnavailableSet{{EmbeddingSetID: member.EmbeddingSetID, VectorSetID: member.VectorSetID, PayloadBlobHash: member.PayloadBlobHash}}, report.Unavailable[0].Missing)
			require.True(t, report.Unavailable[0].ExternalReembeddingRequired)
			pending, err := fixture.catalog.VectorIndexPublicationPending(t.Context(), space)
			require.NoError(t, err)
			require.False(t, pending)
			_, err = fixture.catalog.ActiveVectorIndexGeneration(t.Context(), space)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			receipt := mustWriteBlob(t, fixture.blobs, bytes.NewReader(payload))
			require.Equal(t, member.PayloadBlobHash, receipt.Hash)
			report, err = indexer.Restore(t.Context())
			require.NoError(t, err)
			require.Empty(t, report.Unavailable)
			require.Len(t, report.Rebuilt, 1)
			active, err := fixture.catalog.ActiveVectorIndexGeneration(t.Context(), space)
			require.NoError(t, err)
			require.Equal(t, report.Rebuilt[0], active)
			// The stored rows answer a search for their own vector.
			set, _, err := document.DecodeVectorSetV1(payload, document.VectorBounds{MaxRows: 100_000, MaxDimension: 1_048_576, MaxBytes: len(payload)})
			require.NoError(t, err)
			lease, err := indexer.Acquire(t.Context(), space, "restore-reader")
			require.NoError(t, err)
			hits, err := lease.Search(t.Context(), set.Vectors[0], 1)
			require.NoError(t, err)
			require.NoError(t, lease.Release(t.Context()))
			require.Len(t, hits, 1)
			require.Equal(t, member.VectorSetID, hits[0].SetID)
			// Rows equal to the query tie; the lowest identity wins.
			want := 0
			for i, row := range set.Vectors {
				if slices.Equal(row, set.Vectors[0]) && cmp.Or(strings.Compare(set.InputKeys[i], set.InputKeys[want]),
					strings.Compare(set.InputChecksums[i], set.InputChecksums[want])) < 0 {
					want = i
				}
			}
			require.Equal(t, set.InputKeys[want], hits[0].InputKey)
			require.Equal(t, set.InputChecksums[want], hits[0].InputChecksum)
			require.Equal(t, calls, provider.runtime.calls(), "index recovery must not invoke the provider")
		})
	}
}

func TestVectorIndexRebuildAndRestoreRecoverDeletedSQLiteVectors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	dbPath := filepath.Join(root, "docbank.db")
	catalog, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	fixture, _, embedding, _ := embeddingWorkerWithFixture(t, func(tb testing.TB) publicationFixture {
		tb.Helper()
		return publicationFixtureWithStore(tb, root, catalog)
	}, document.EmbeddingInputOriginalFile)
	count, err := embedding.ScanOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(ctx)
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	space := spaces[0]
	source, err := fixture.catalog.CaptureVectorIndexSource(ctx, space)
	require.NoError(t, err)
	require.Len(t, source.Members, 1)
	member := source.Members[0]
	payload, err := fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
	require.NoError(t, err)
	set, _, err := document.DecodeVectorSetV1(payload, document.VectorBounds{MaxRows: 100_000, MaxDimension: 1_048_576, MaxBytes: len(payload)})
	require.NoError(t, err)

	indexer := mustIndexWorker(t, IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "sqlite-recovery-index",
		BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})

	first, err := indexer.Rebuild(ctx, space)
	require.NoError(t, err)

	rawDB, err := corestore.DefaultSQLiteDriver().Open(dbPath, docsqlite.OpenOptions{
		Access: docsqlite.Create, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rawDB.Close()) })

	// 1. Delete stored chunk mappings while leaving vector_index_heads and stamps intact.
	_, err = rawDB.ExecContext(ctx, `DELETE FROM vector_store_chunks`)
	require.NoError(t, err)
	recovered, err := indexer.Rebuild(ctx, space)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, recovered.ID, "Rebuild must replace a generation whose SQLite vector chunks disappeared")
	lease, err := indexer.Acquire(ctx, space, "after-rebuild")
	require.NoError(t, err)
	hits, err := lease.Search(ctx, set.Vectors[0], 1)
	require.NoError(t, err)
	require.NoError(t, lease.Release(ctx))
	require.Len(t, hits, 1)
	require.Equal(t, member.VectorSetID, hits[0].SetID)

	// 2. Drop the active generation's vec0 table while leaving catalog head intact.
	var ord int64
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT ordinal FROM vector_store_generations WHERE gen_key=?`, recovered.ID).Scan(&ord))
	_, err = rawDB.ExecContext(ctx, fmt.Sprintf(`DROP TABLE vector_store_v%d`, ord))
	require.NoError(t, err)
	report, err := indexer.Restore(ctx)
	require.NoError(t, err)
	require.Len(t, report.Rebuilt, 1)
	require.NotEqual(t, recovered.ID, report.Rebuilt[0].ID, "Restore must replace a generation whose vec0 table disappeared")
	lease, err = indexer.Acquire(ctx, space, "after-restore")
	require.NoError(t, err)
	hits, err = lease.Search(ctx, set.Vectors[0], 1)
	require.NoError(t, err)
	require.NoError(t, lease.Release(ctx))
	require.Len(t, hits, 1)
	require.Equal(t, member.VectorSetID, hits[0].SetID)
}

func TestServiceRebuildVectorSpacesPreservesGenerationOnTransientFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture, _, embedding, request := embeddingWorkerWithFixture(t, newPublicationFixture, document.EmbeddingInputOriginalFile)
	count, err := embedding.ScanOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(ctx)
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	space := spaces[0]

	service := &Service{catalog: fixture.catalog, blobs: fixture.blobs, gate: newTestOperationGate()}
	readCounts := map[string]int{}
	var failSetID string
	worker, err := service.newVectorIndexWorker(func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
		readCounts[member.VectorSetID]++
		if member.VectorSetID == failSetID {
			return nil, fmt.Errorf("temporary blob outage: %w", packstore.ErrStoreUnavailable)
		}
		return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
	})
	require.NoError(t, err)

	// Publish the initial generation for the first document.
	initial, err := worker.sync(ctx, space)
	require.NoError(t, err)
	firstSource, err := fixture.catalog.CaptureVectorIndexSource(ctx, space)
	require.NoError(t, err)
	require.Len(t, firstSource.Members, 1)
	firstSetID := firstSource.Members[0].VectorSetID
	require.Equal(t, 1, readCounts[firstSetID])

	embedSecondDocument(t, fixture, embedding, request)
	secondSource, err := fixture.catalog.CaptureVectorIndexSource(ctx, space)
	require.NoError(t, err)
	require.Len(t, secondSource.Members, 2)
	for _, m := range secondSource.Members {
		if m.VectorSetID != firstSetID {
			failSetID = m.VectorSetID
		}
	}
	require.NotEmpty(t, failSetID)

	// A transient unavailable read must fail without triggering a replacement rebuild.
	_, err = worker.sync(ctx, space)
	require.ErrorIs(t, err, packstore.ErrStoreUnavailable)
	active, err := fixture.catalog.ActiveVectorIndexGeneration(ctx, space)
	require.NoError(t, err)
	require.Equal(t, initial.ID, active.ID, "transient storage error must keep the existing generation")
	require.Equal(t, 1, readCounts[firstSetID], "transient storage error must not reread healthy first member")

	// Once storage recovers, sync finishes in place using the same generation ID.
	failSetID = ""
	recovered, err := worker.sync(ctx, space)
	require.NoError(t, err)
	require.Equal(t, initial.ID, recovered.ID, "recovery after transient failure must update the existing generation in place")
	require.Equal(t, 1, readCounts[firstSetID], "in-place recovery must not reread the healthy first member")
}
