package processing

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/packstore"
)

func TestVectorIndexFailedReadReleasesBuildClaim(t *testing.T) {
	t.Parallel()
	checkVectorIndexFailedReadReleasesBuildClaim(t, newPublicationFixture)
}

func checkVectorIndexFailedReadReleasesBuildClaim(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, _, embedding, _ := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	_, err := embedding.ScanOnce(t.Context())
	require.NoError(t, err)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	failRead := true
	worker, err := NewIndexWorker(IndexWorkerConfig{
		Mutate:  newTestOperationGate().MutateContext,
		Catalog: fixture.catalog, Owner: "index-worker", BuildLease: 30 * time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
			if failRead {
				return nil, io.ErrUnexpectedEOF
			}
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	require.NoError(t, err)
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	failRead = false
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err, "a known failed attempt must release its claim immediately")
}

func TestVectorIndexRebuildWaitsForMaintenanceAdmission(t *testing.T) {
	t.Parallel()
	fixture, _, embedding, _ := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
	_, err := embedding.ScanOnce(t.Context())
	require.NoError(t, err)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	gate := newTestOperationGate()
	worker, err := NewIndexWorker(IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: gate.MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	require.NoError(t, err)
	require.NoError(t, gate.MaintainContext(t.Context(), func() error {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			defer cancel()
			_, err := worker.Rebuild(ctx, spaces[0])
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
		_, err = fixture.catalog.ActiveVectorIndexGeneration(t.Context(), spaces[0])
		require.ErrorIs(t, err, store.ErrNotFound)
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
	_, err := embedding.ScanOnce(t.Context())
	require.NoError(t, err)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	worker, err := NewIndexWorker(IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Second,
		ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	require.NoError(t, err)
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err)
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
		require.ErrorIs(t, err, store.ErrNotFound)
		require.Zero(t, supervisor.WorkIdleFor(), "retirement restarts the idle window")
		time.Sleep(time.Second)
		synctest.Wait()
		require.Positive(t, supervisor.WorkIdleFor(), "empty scans leave the window running")
		_, _, err = fixture.catalog.Restore(t.Context(), node.ID, store.UnconditionalRev)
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
	_, err := embedding.ScanOnce(t.Context())
	require.NoError(t, err)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	worker, err := NewIndexWorker(IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	require.NoError(t, err)
	active, err := worker.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err)
	_, _, err = fixture.catalog.TrashPath(t.Context(), "/synthetic.png")
	require.NoError(t, err)
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = fixture.catalog.ActiveVectorIndexGeneration(t.Context(), spaces[0])
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = fixture.catalog.LoadVectorIndexGeneration(t.Context(), active.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestVectorIndexMaintenanceCanRunDuringPayloadRead(t *testing.T) {
	t.Parallel()
	checkVectorIndexMaintenanceCanRunDuringPayloadRead(t, newPublicationFixture)
}

func checkVectorIndexMaintenanceCanRunDuringPayloadRead(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, _, embedding, _ := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	_, err := embedding.ScanOnce(t.Context())
	require.NoError(t, err)
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	gate := newTestOperationGate()
	worker, err := NewIndexWorker(IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: gate.MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
			maintenanceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := gate.MaintainContext(maintenanceCtx, func() error { return nil }); err != nil {
				return nil, err
			}
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	require.NoError(t, err)
	_, err = worker.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err, "payload reads must not hold maintenance admission")
}

func TestVectorIndexMissingPayloadWaitsForMaintenanceBeforeAbandoning(t *testing.T) {
	t.Parallel()
	fixture, _, embedding, _ := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
	_, err := embedding.ScanOnce(t.Context())
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		gate := newTestOperationGate()
		held, done := make(chan struct{}), make(chan error, 1)
		worker, err := NewIndexWorker(IndexWorkerConfig{
			Catalog: fixture.catalog, Mutate: gate.MutateContext, Owner: "index-worker", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
			ReadVectorSet: func(ctx context.Context, _ store.VectorIndexMember) ([]byte, error) {
				go func() {
					done <- gate.MaintainContext(ctx, func() error {
						close(held)
						time.Sleep(6 * time.Second)
						return nil
					})
				}()
				<-held
				return nil, store.ErrVectorSetUnavailable
			},
		})
		require.NoError(t, err)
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
			count, err := embedding.ScanOnce(t.Context())
			require.NoError(t, err)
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
			indexer, err := NewIndexWorker(IndexWorkerConfig{
				Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "restore-index",
				BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
				ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
					return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
				},
			})
			require.NoError(t, err)
			report, err := indexer.Restore(t.Context())
			require.NoError(t, err)
			require.Empty(t, report.Rebuilt)
			require.Len(t, report.Unavailable, 1)
			require.Equal(t, []store.VectorIndexUnavailableSet{{EmbeddingSetID: member.EmbeddingSetID, VectorSetID: member.VectorSetID, PayloadBlobHash: member.PayloadBlobHash}}, report.Unavailable[0].Missing)
			require.True(t, report.Unavailable[0].ExternalReembeddingRequired)
			pending, err := fixture.catalog.VectorIndexPublicationPending(t.Context(), space)
			require.NoError(t, err)
			require.False(t, pending)
			_, err = fixture.catalog.ActiveVectorIndexGeneration(t.Context(), space)
			require.ErrorIs(t, err, store.ErrNotFound)
			receipt, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(payload))
			require.NoError(t, err)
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

	indexer, err := NewIndexWorker(IndexWorkerConfig{
		Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "sqlite-recovery-index",
		BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond,
		ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
			return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
		},
	})
	require.NoError(t, err)

	first, err := indexer.Rebuild(ctx, space)
	require.NoError(t, err)

	rawDB, err := store.DefaultSQLiteDriver().Open(dbPath, docsqlite.OpenOptions{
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
	worker, err := service.newVectorIndexWorker(func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
		readCounts[member.VectorSetID]++
		if member.VectorSetID == failSetID {
			return nil, fmt.Errorf("temporary blob outage: %w", packstore.ErrStoreUnavailable)
		}
		return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
	})
	require.NoError(t, err)

	// Publish the initial generation for the first document.
	initial, err := worker.Rebuild(ctx, space)
	require.NoError(t, err)
	firstSource, err := fixture.catalog.CaptureVectorIndexSource(ctx, space)
	require.NoError(t, err)
	require.Len(t, firstSource.Members, 1)
	firstSetID := firstSource.Members[0].VectorSetID
	require.Equal(t, 1, readCounts[firstSetID])

	// Add a second document and publish its embeddings so the space has a small incremental update.
	receipt, err := fixture.blobs.WriteDetailedContext(ctx, bytes.NewReader([]byte("second document for incremental rebuild")))
	require.NoError(t, err)
	secondNode, err := fixture.catalog.CreateFile(ctx, fixture.catalog.RootID(), "second.txt", receipt.Hash, receipt.Size, "text/plain", processingBlobPhysical(t, receipt))
	require.NoError(t, err)
	sibling := request
	sibling.ContentVersionID = secondNode.CurrentVersionID
	sibling.InputGeneration.ID = workerHash("second-incremental-generation")
	sibling.InputGeneration.SourceVersionID = secondNode.CurrentVersionID
	sibling.InputGeneration.GenerationChecksum = receipt.Hash
	sibling.InputGeneration.Inputs = []store.EmbeddingInputReference{{ID: secondNode.CurrentVersionID, RenderedChecksum: receipt.Hash}}
	_, err = fixture.catalog.EnqueueEmbeddingJob(ctx, sibling)
	require.NoError(t, err)
	count, err = embedding.ScanOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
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
	_, err = worker.Rebuild(ctx, space)
	require.ErrorIs(t, err, packstore.ErrStoreUnavailable)
	active, err := fixture.catalog.ActiveVectorIndexGeneration(ctx, space)
	require.NoError(t, err)
	require.Equal(t, initial.ID, active.ID, "transient storage error must keep the existing generation")
	require.Equal(t, 1, readCounts[firstSetID], "transient storage error must not reread healthy first member")

	// Once storage recovers, Rebuild finishes in place using the same generation ID.
	failSetID = ""
	recovered, err := worker.Rebuild(ctx, space)
	require.NoError(t, err)
	require.Equal(t, initial.ID, recovered.ID, "recovery after transient failure must update the existing generation in place")
	require.Equal(t, 1, readCounts[firstSetID], "in-place recovery must not reread the healthy first member")
}
