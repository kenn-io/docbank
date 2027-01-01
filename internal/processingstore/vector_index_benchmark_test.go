package processingstore_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vectorindex"
)

// Refresh an unchanged generation so preparation and publication both check
// every stamp without having to write new vectors.
func BenchmarkVectorIndexRefresh(b *testing.B) {
	for _, members := range []int{1000, 5000} {
		b.Run(fmt.Sprintf("members=%d", members), func(b *testing.B) {
			s, first, _ := storetest.NewPublishedVectorIndexFixture(b)
			storetest.PublishVectorIndexMembersForTest(b, s, first, members)
			space := first.VectorSpace.ID
			now := time.Now().UTC()
			head := storetest.PublishVectorIndexForTest(b, s, space, now, storetest.VectorIndexPublish{})
			require.Equal(b, members, head.RowCount)
			for b.Loop() {
				refreshed := storetest.PublishVectorIndexForTest(b, s, space, now, storetest.VectorIndexPublish{})
				require.Equal(b, head.ID, refreshed.ID)
			}
		})
	}
}

// Measure file ingestion while searches acquire, resolve, and release a generation.
func BenchmarkSemanticSearchIngestLatency(b *testing.B) {
	for _, members := range []int{1000, 4000, 16000} {
		b.Run(fmt.Sprintf("members=%d", members), func(b *testing.B) {
			s, first, _ := storetest.NewPublishedVectorIndexFixture(b)
			storetest.PublishVectorIndexMembersForTest(b, s, first, members)
			source, err := s.CaptureVectorIndexSource(b.Context(), first.VectorSpace.ID)
			require.NoError(b, err)
			require.Len(b, source.Members, members)
			storetest.PublishVectorIndexForTest(b, s, source.VectorSpaceID, time.Now().UTC(), storetest.VectorIndexPublish{})
			ctx, cancel := context.WithCancel(b.Context())
			done := make(chan error, 1)
			started := make(chan struct{})
			var searches atomic.Int64
			go func() {
				for ctx.Err() == nil {
					now := time.Now().UTC()
					lease, err := s.AcquireVectorIndexGeneration(ctx, source.VectorSpaceID, "benchmark", now, time.Minute)
					if err != nil {
						done <- err
						return
					}
					_, searchErr := s.ResolveSemanticCandidates(ctx, first.ProcessingProfileFingerprint, first.BindingID, first.InputKind, source.VectorSpaceID, source.ManifestChecksum,
						[]vectorindex.Neighbor{{SetID: first.VectorSet.ID, InputKey: first.InputGeneration.Inputs[0].ID, InputChecksum: first.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.8}}, 10, querystore.SearchOptions{}, nil)
					// Release must finish even when the benchmark cancels a search.
					cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					err = s.ReleaseVectorIndexGeneration(cleanupCtx, lease.ID, lease.FencingToken, time.Now().UTC())
					cleanupCancel()
					if err != nil {
						done <- err
						return
					}
					if searchErr != nil {
						done <- searchErr
						return
					}
					if searches.Add(1) == 1 {
						close(started)
					}
				}
				done <- ctx.Err()
			}()
			defer func() {
				cancel()
				err := <-done
				if err != nil && !errors.Is(err, context.Canceled) {
					b.Error(err)
				}
			}()
			select {
			case <-started:
			case err := <-done:
				// Leave the result available for the deferred join.
				done <- err
				b.Fatal(err)
			}
			before := searches.Load()
			i := 0
			for b.Loop() {
				storetest.MustFile(b, s, s.RootID(), fmt.Sprintf("ingest-%09d.bin", i), fmt.Sprintf("%064x", members+i+1), 8, "application/octet-stream")
				i++
			}
			completed := searches.Load() - before
			b.ReportMetric(float64(completed)/b.Elapsed().Seconds(), "searches/s")
		})
	}
}

// ResolveSemanticCandidates includes the source fence and downstream eligibility
// work, so accidentally recapturing during search is included in these timings.
func BenchmarkVectorIndexSourceSearch(b *testing.B) {
	for _, heads := range []int{1000, 4000, 16000, 64000} {
		b.Run(fmt.Sprintf("heads=%d", heads), func(b *testing.B) {
			s, first, _ := storetest.NewPublishedVectorIndexFixture(b)
			storetest.PublishVectorIndexMembersForTest(b, s, first, heads)
			source, err := s.CaptureVectorIndexSource(b.Context(), first.VectorSpace.ID)
			require.NoError(b, err)
			storetest.PublishVectorIndexForTest(b, s, source.VectorSpaceID, time.Now().UTC(), storetest.VectorIndexPublish{})
			for _, warm := range []bool{false, true} {
				b.Run(fmt.Sprintf("warm=%t", warm), func(b *testing.B) {
					for b.Loop() {
						if !warm {
							clear(s.VectorSourceMemos)
						}
						_, err := s.ResolveSemanticCandidates(b.Context(), first.ProcessingProfileFingerprint, first.BindingID, first.InputKind, source.VectorSpaceID, source.ManifestChecksum,
							[]vectorindex.Neighbor{{SetID: first.VectorSet.ID, InputKey: first.InputGeneration.Inputs[0].ID, InputChecksum: first.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.8}}, 10, querystore.SearchOptions{}, nil)
						require.NoError(b, err)
					}
				})
			}
		})
	}
}

// BenchmarkVectorIndexIdleCheck measures an unchanged space's pending-work
// check (used by the daemon index worker and idle shutdown checks).
func BenchmarkVectorIndexIdleCheck(b *testing.B) {
	for _, members := range []int{4000, 16000} {
		b.Run(fmt.Sprintf("members=%d", members), func(b *testing.B) {
			s, first, _ := storetest.NewPublishedVectorIndexFixture(b)
			storetest.PublishVectorIndexMembersForTest(b, s, first, members)
			space := first.VectorSpace.ID
			storetest.PublishVectorIndexForTest(b, s, space, time.Now().UTC(), storetest.VectorIndexPublish{})
			for _, warm := range []bool{false, true} {
				b.Run(fmt.Sprintf("warm=%t", warm), func(b *testing.B) {
					if warm {
						require.NoError(b, s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
							_, err := s.VectorIndexSourceChecksumTx(b.Context(), tx, space)
							return err
						}))
					}
					for b.Loop() {
						if !warm {
							clear(s.VectorSourceMemos)
						}
						pending, err := s.VectorIndexPublicationPending(b.Context(), space)
						require.NoError(b, err)
						require.False(b, pending)
					}
				})
			}
		})
	}
}

// BenchmarkVectorIndexReclaimPartial measures generation reclamation when an
// unpublished partial generation exists, verifying reclaim reuses the warm
// checksum cache inside its write transaction.
func BenchmarkVectorIndexReclaimPartial(b *testing.B) {
	for _, members := range []int{4000, 16000} {
		b.Run(fmt.Sprintf("members=%d", members), func(b *testing.B) {
			s, first, _ := storetest.NewPublishedVectorIndexFixture(b)
			storetest.PublishVectorIndexMembersForTest(b, s, first, members)
			space := first.VectorSpace.ID
			now := time.Now().UTC()
			source, err := s.CaptureVectorIndexSource(b.Context(), space)
			require.NoError(b, err)
			claim, claimed, err := s.ClaimVectorIndexBuild(b.Context(), space, source.ManifestChecksum, "bench", now, time.Hour)
			require.NoError(b, err)
			require.True(b, claimed)
			storetest.StageVectorIndexForTest(b, s, claim, source, now, storetest.VectorIndexPublish{})
			require.NoError(b, s.AbandonVectorIndexBuild(b.Context(), claim, now))
			for b.Loop() {
				removed, err := s.ReclaimVectorIndexGenerations(b.Context(), now.Add(time.Minute))
				require.NoError(b, err)
				require.Zero(b, removed)
			}
		})
	}
}
