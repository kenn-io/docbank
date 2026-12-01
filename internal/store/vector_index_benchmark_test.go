package store

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/vectorindex"
)

// Measure file ingestion while searches acquire, resolve, and release a generation.
func BenchmarkSemanticSearchIngestLatency(b *testing.B) {
	for _, members := range []int{1000, 4000, 16000} {
		b.Run(fmt.Sprintf("members=%d", members), func(b *testing.B) {
			s, first, _ := newPublishedVectorIndexFixture(b)
			publishVectorIndexMembersForTest(b, s, first, members)
			source, err := s.CaptureVectorIndexSource(b.Context(), first.VectorSpace.ID)
			require.NoError(b, err)
			require.Len(b, source.Members, members)
			require.NoError(b, putVectorIndexGenerationForTest(b, s, vectorIndexGenerationFixture("benchmark", source, make([]byte, members*1536), time.Now().UTC())))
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
						[]vectorindex.Neighbor{{SetID: first.VectorSet.ID, InputKey: first.InputGeneration.Inputs[0].ID, InputChecksum: first.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.8}}, 10, SearchOptions{}, nil)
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
				_, err := s.CreateFile(b.Context(), s.RootID(), fmt.Sprintf("ingest-%09d.bin", i), fmt.Sprintf("%064x", members+i+1), 8, "application/octet-stream")
				require.NoError(b, err)
				i++
			}
			completed := searches.Load() - before
			b.ReportMetric(float64(completed)/b.Elapsed().Seconds(), "searches/s")
		})
	}
}

func publishVectorIndexMembersForTest(tb testing.TB, s *Store, first EmbeddingSetRecord, members int) {
	tb.Helper()
	for i := 1; i < members; i++ {
		node, err := s.CreateFile(tb.Context(), s.RootID(), fmt.Sprintf("member-%06d.pdf", i), fmt.Sprintf("%064x", i), 20, "application/pdf")
		require.NoError(tb, err)
		record := embeddingSetFixture(tb.Context(), s, node.CurrentVersionID, first.ProcessingProfileFingerprint, first.InputKind, first.BindingID, "")
		require.NoError(tb, s.StageEmbeddingSet(tb.Context(), record))
		require.NoError(tb, s.PublishEmbeddingHead(tb.Context(), EmbeddingHeadRecord{
			FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: node.CurrentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: record.ProcessingProfileFingerprint, PublishedAt: embeddingCatalogTime,
		}))
	}
}

// ResolveSemanticCandidates includes the source fence and downstream eligibility
// work, so accidentally recapturing during search is included in these timings.
func BenchmarkVectorIndexSourceSearch(b *testing.B) {
	for _, heads := range []int{1000, 4000, 16000, 64000} {
		b.Run(fmt.Sprintf("heads=%d", heads), func(b *testing.B) {
			s, first, _ := newPublishedVectorIndexFixture(b)
			publishVectorIndexMembersForTest(b, s, first, heads)
			source, err := s.CaptureVectorIndexSource(b.Context(), first.VectorSpace.ID)
			require.NoError(b, err)
			now := time.Now().UTC()
			claim, claimed, err := s.ClaimVectorIndexBuild(b.Context(), source.VectorSpaceID, source.ManifestChecksum, "benchmark", now, time.Minute)
			require.NoError(b, err)
			require.True(b, claimed)
			generation := vectorIndexGenerationFixture("benchmark", source, []byte("index"), now)
			require.NoError(b, s.StageVectorIndexGeneration(b.Context(), claim, generation, now))
			require.NoError(b, s.PublishVectorIndexGeneration(b.Context(), claim, generation.ID, now))
			for _, warm := range []bool{false, true} {
				b.Run(fmt.Sprintf("warm=%t", warm), func(b *testing.B) {
					for b.Loop() {
						if !warm {
							clear(s.vectorSourceMemos)
						}
						_, err := s.ResolveSemanticCandidates(b.Context(), first.ProcessingProfileFingerprint, first.BindingID, first.InputKind, source.VectorSpaceID, source.ManifestChecksum,
							[]vectorindex.Neighbor{{SetID: first.VectorSet.ID, InputKey: first.InputGeneration.Inputs[0].ID, InputChecksum: first.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.8}}, 10, SearchOptions{}, nil)
						require.NoError(b, err)
					}
				})
			}
		})
	}
}

func BenchmarkOpenedVectorGeneration(b *testing.B) {
	s, first, source := newPublishedVectorIndexFixture(b)
	var sets []document.VectorSetV1
	var ids []string
	values := make([]float32, 768)
	values[0] = 1
	for batch := range 20 {
		set := document.VectorSetV1{VectorSpaceFingerprint: source.VectorSpaceID, Metric: document.VectorMetricDotProduct,
			Normalization: document.VectorNormalizationNone, Dimension: 768}
		for row := range 1000 {
			i := batch*1000 + row
			set.InputKeys = append(set.InputKeys, fmt.Sprintf("row-%05d", i))
			set.InputChecksums = append(set.InputChecksums, fmt.Sprintf("%064x", i+1))
			set.Vectors = append(set.Vectors, values)
		}
		_, id, err := document.EncodeVectorSetV1(set)
		require.NoError(b, err)
		sets, ids = append(sets, set), append(ids, id)
	}
	manifest, err := vectorindex.NewManifest(ids)
	require.NoError(b, err)
	built, err := vectorindex.BuildGeneration(manifest, sets, vectorindex.Options{})
	require.NoError(b, err)
	record := VectorIndexGenerationRecord{ID: hashVectorIndexTest("opened-benchmark"), VectorSpaceID: first.VectorSpace.ID,
		SourceManifestChecksum: source.ManifestChecksum, IndexManifestChecksum: manifest.Checksum,
		Bytes: built.Bytes(), RowCount: built.Metadata().RowCount, BuiltAt: embeddingCatalogTime}
	require.NoError(b, putVectorIndexGenerationForTest(b, s, record))
	for _, cold := range []bool{true, false} {
		b.Run(fmt.Sprintf("cold=%t", cold), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if cold {
					s.photoStackVectorsMu.Lock()
					clear(s.photoStackVectors)
					s.photoStackVectorsMu.Unlock()
				}
				_, err := s.openVectorGeneration(b.Context(), s.db, source.VectorSpaceID, record.ID)
				require.NoError(b, err)
			}
		})
	}
}
