package processingstore_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vectorindex"
)

// BenchmarkSemanticSearchCoverage measures one search's store calls with a
// growing live scope and 10% embedded files. Fixture creation is excluded.
func BenchmarkSemanticSearchCoverage(b *testing.B) {
	for _, files := range []int{1000, 10000, 100000} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			s, record, _ := storetest.NewPublishedVectorIndexFixture(b)
			ctx := b.Context()
			profileFingerprint := record.ProcessingProfileFingerprint
			versionID := record.ContentVersionID
			versions := make([]string, 0, files/10-1)
			// The fixture includes one embedded file and one unembedded file.
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				for i := 2; i < files; i++ {
					_, version, err := s.CreateFileTx(ctx, tx, s.RootID(),
						fmt.Sprintf("coverage-%06d.pdf", i), storetest.CatalogSourceHash, 20, "application/pdf")
					if err != nil {
						return err
					}
					if i%10 == 0 {
						versions = append(versions, version.ID)
					}
				}
				return nil
			}))
			records := []processingstore.EmbeddingSetRecord{record}
			for _, id := range versions {
				next := storetest.EmbeddingSetFixture(ctx, s, id, profileFingerprint, record.InputKind, record.BindingID, "")
				require.NoError(b, s.StageEmbeddingSet(ctx, next))
				require.NoError(b, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{
					FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: id,
						BindingID: next.BindingID, InputKind: next.InputKind},
					SetID: next.ID, VectorSpaceID: next.VectorSpace.ID,
					ProcessingProfileFingerprint: profileFingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
				}))
				records = append(records, next)
			}
			vectors := make(map[string][][]float32, len(records))
			for _, embedded := range records {
				set, _, err := document.DecodeVectorSetV1(embedded.VectorSet.Payload, document.VectorBounds{
					MaxRows: 100, MaxDimension: embedded.VectorSpace.Descriptor.Dimension,
					MaxBytes: len(embedded.VectorSet.Payload),
				})
				require.NoError(b, err)
				vectors[embedded.VectorSet.ID] = set.Vectors
			}
			source, err := s.CaptureVectorIndexSource(ctx, record.VectorSpace.ID)
			require.NoError(b, err)
			require.Len(b, source.Members, files/10)
			storetest.PublishVectorIndexForTest(b, s, record.VectorSpace.ID, time.Now().UTC(), storetest.VectorIndexPublish{Vectors: vectors})
			neighbors := []vectorindex.Neighbor{{SetID: record.VectorSet.ID,
				InputKey:      record.InputGeneration.Inputs[0].ID,
				InputChecksum: record.InputGeneration.Inputs[0].RenderedChecksum, Score: 0.9}}
			version := storetest.MustVersion(b, s, versionID)
			requested := []querystore.SearchCandidateIdentity{{NodeID: version.NodeID, ContentVersionID: versionID,
				Evidence: []querystore.SearchEvidenceIdentity{{NodeID: version.NodeID, ContentVersionID: versionID,
					Kind: "embedding", VectorSpaceID: record.VectorSpace.ID, EmbeddingSetID: record.ID,
					InputGenerationID: record.InputGeneration.ID, InputID: record.InputGeneration.Inputs[0].ID,
					InputKind: record.InputKind, SourceManifestChecksum: source.ManifestChecksum}}}}
			b.ReportAllocs()
			for b.Loop() {
				now := time.Now().UTC()
				authority, err := s.AcquireSemanticSearchAuthority(ctx, profileFingerprint, record.BindingID,
					"coverage-benchmark", now, time.Minute, querystore.SearchOptions{})
				require.NoError(b, err)
				resolution, resolveErr := s.ResolveSemanticCandidates(ctx, profileFingerprint, record.BindingID,
					record.InputKind, record.VectorSpace.ID, source.ManifestChecksum, neighbors, 20, querystore.SearchOptions{}, nil)
				revalidation, revalidateErr := s.RevalidateSearchCandidates(ctx, requested, querystore.SearchOptions{}, profileFingerprint, record.BindingID)
				releaseErr := s.ReleaseVectorIndexGeneration(ctx, authority.Lease.ID, authority.Lease.FencingToken, now)
				require.NoError(b, resolveErr)
				require.NoError(b, revalidateErr)
				require.NoError(b, releaseErr)
				require.Len(b, resolution.Candidates, 1)
				require.Len(b, revalidation.Candidates, 1)
				require.Equal(b, &querystore.SearchCoverageSnapshot{ScopedDocuments: files, CompleteDocuments: files / 10}, revalidation.Coverage)
			}
		})
	}
}
