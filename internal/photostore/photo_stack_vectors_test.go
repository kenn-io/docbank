package photostore_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vectorindex"
)

type photoStackGenerationQuerier struct {
	*sql.DB

	beforeLoad func()
}

func (q photoStackGenerationQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if q.beforeLoad != nil {
		q.beforeLoad()
	}
	return q.DB.QueryRowContext(ctx, query, args...)
}

func TestPhotoStackVectorReaderFollowsPublishedHeads(t *testing.T) {
	t.Parallel()
	f := storetest.NewImageEmbeddingCatalogFixture(t)
	record, vector := f.Publish(t)
	index := storetest.NewCursorIndexFixture(f)
	index.Add(record, vector)
	published := index.Generation(t, "reader-image-generation")
	reader, err := f.S.NewPhotoStackVectorReader(t.Context(), f.S.DB)
	require.NoError(t, err)
	require.Len(t, reader.Indexes, 1)
	require.Equal(t, published.ID, reader.Indexes[0].GenerationID())
	identity := vectorindex.RowIdentity{SetID: record.VectorSet.ID, InputKey: vector.InputKeys[0],
		InputChecksum: vector.InputChecksums[0]}
	rows, err := reader.Indexes[0].RowVectors(t.Context(), []vectorindex.RowIdentity{identity})
	require.NoError(t, err)
	require.Equal(t, vector.Vectors[0], rows[identity], "SQLite returns the exact stored row")

	storetest.MustExec(t, f.S.DB, "DELETE FROM embedding_heads")
	require.NoError(t, f.S.RetireEmptyVectorIndexHead(t.Context(), index.Space, time.Now()))
	retired, err := f.S.NewPhotoStackVectorReader(t.Context(), f.S.DB)
	require.NoError(t, err)
	require.Empty(t, retired.Indexes, "a retired head contributes no vectors")
}

func TestPhotoStackDecisionKeepsUnchangedStackAcrossIndexPublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		rebuild bool
	}{
		{name: "in-place update", rebuild: false},
		{name: "generation replacement", rebuild: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := storetest.NewImageEmbeddingCatalogFixture(t)
			ids := storetest.BurstPhotos(t, f.S, 2)
			index := storetest.NewCursorIndexFixture(f)
			for _, id := range ids {
				index.Publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
			}
			before := index.Generation(t, "unchanged-before")
			targets := storetest.PreparedPhotoTargets(t.Context(), t, f.S, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets})
			vectors, err := f.S.NewPhotoStackVectorReader(t.Context(), f.S.DB)
			require.NoError(t, err)
			run := storetest.MustIngestRun(t, f.S, "cli", "synthetic unrelated photo")
			unrelated := storetest.StackPhoto(t, f.S, run, "/other/unrelated.jpg", "2024-06-11T12:00:00Z", document.SourceMetadataPrecisionSecond)
			index.Publish(t, unrelated, []float64{1, 0, 0, 0, 0, 0, 0, 0})
			decision := photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: targets, Decision: "current", CurrentID: ids[0]}
			after := index.PublishGeneration(t, "unchanged-after", tc.rebuild)
			if tc.rebuild {
				require.NotEqual(t, before.ID, after.ID, "replacement must publish a new generation ID")
			} else {
				require.Equal(t, before.ID, after.ID, "in-place update keeps the generation ID")
			}
			_, err = f.S.DecidePhotoStackWith(t.Context(), decision, vectors)
			require.NoError(t, err)
			flags, err := f.S.LookupPhotoFlags(t.Context(), ids)
			require.NoError(t, err)
			require.ElementsMatch(t, []photostore.PhotoFlagRow{{AssetID: ids[0], Flag: "pick"}, {AssetID: ids[1], Flag: "reject"}}, flags)
		})
	}
}

func TestPhotoStackKeeperSuggestionsForImageSimilarity(t *testing.T) {
	t.Parallel()
	f := storetest.NewImageEmbeddingCatalogFixture(t)
	run := storetest.MustIngestRun(t, f.S, "cli", "synthetic image-linked keepers")
	ids := []string{
		storetest.StackPhoto(t, f.S, run, "/shots/one.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond),
		storetest.StackPhoto(t, f.S, run, "/shots/two.jpg", "2024-06-10T12:00:10Z", document.SourceMetadataPrecisionSecond),
	}
	require.Empty(t, stackIndexes(t, f.S, ids))
	index := storetest.NewCursorIndexFixture(f)
	for _, id := range ids {
		index.Publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
	}
	index.Generation(t, "image-linked-keepers")
	require.Equal(t, [][]int{{0, 1}}, stackIndexes(t, f.S, ids))
	seedBestShots(t, f.S, ids)
	stacks := []photostore.PhotoStack{{AssetIDs: ids, RepresentativeID: ids[0]}}
	require.NoError(t, f.S.PhotoStackBestShots(t.Context(), stacks, false))
	require.Len(t, stacks[0].Proposals, 2)
	require.Equal(t, ids[0], stacks[0].Proposals[0].AssetID)
	require.Equal(t, "pick", stacks[0].Proposals[0].Flag)
	require.Equal(t, ids[1], stacks[0].Proposals[1].AssetID)
	require.Equal(t, "reject", stacks[0].Proposals[1].Flag)
	request := bestShotRequest(t, f.S, ids)
	require.Len(t, request.Responses, 2)
	receipt := mustDecideStack(t, f.S, request)
	require.NotEmpty(t, receipt.ReceiptID)
	flags, err := f.S.LookupPhotoFlags(t.Context(), ids)
	require.NoError(t, err)
	require.ElementsMatch(t, []photostore.PhotoFlagRow{{AssetID: ids[0], Flag: "pick"}, {AssetID: ids[1], Flag: "reject"}}, flags)
}

func TestPhotoStackDecisionRejectsGenerationThatSplitsStack(t *testing.T) {
	t.Parallel()
	f := storetest.NewImageEmbeddingCatalogFixture(t)
	run := storetest.MustIngestRun(t, f.S, "cli", "synthetic image-linked stack")
	ids := []string{
		storetest.StackPhoto(t, f.S, run, "/shots/one.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond),
		storetest.StackPhoto(t, f.S, run, "/shots/two.jpg", "2024-06-10T12:00:10Z", document.SourceMetadataPrecisionSecond),
	}
	index := storetest.NewCursorIndexFixture(f)
	var record processingstore.EmbeddingSetRecord
	for _, id := range ids {
		asset := storetest.MustAsset(t, f.S, id)
		node := storetest.MustNode(t, f.S, asset.Files[0].NodeID)
		var vector document.VectorSetV1
		record, vector = f.ForNode(t, node).Publish(t, []float64{1, 0, 0, 0, 0, 0, 0, 0})
		index.Add(record, vector)
	}
	index.Generation(t, "decision-before")
	require.Equal(t, [][]int{{0, 1}}, stackIndexes(t, f.S, ids))
	targets := storetest.PreparedPhotoTargets(t.Context(), t, f.S, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets})
	vectors, err := f.S.NewPhotoStackVectorReader(t.Context(), f.S.DB)
	require.NoError(t, err)
	before, err := f.S.LookupPhotoFlags(t.Context(), ids)
	require.NoError(t, err)
	index.Vectors[1].Vectors = [][]float32{{0, 1, 0, 0, 0, 0, 0, 0}}
	payload, checksum, err := document.EncodeVectorSetV1(index.Vectors[1])
	require.NoError(t, err)
	record.ID = storetest.BrowseHash("orthogonal-image-vector-set")
	record.VectorSet.ID = checksum
	record.VectorSet.PayloadChecksum = checksum
	record.VectorSet.PayloadBlobHash = storetest.TestSHA256(payload)
	record.VectorSet.Payload = payload
	require.NoError(t, f.S.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return f.S.EnsureBlobTx(t.Context(), tx, record.VectorSet.PayloadBlobHash, int64(len(payload)))
	}))
	require.NoError(t, f.S.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, f.S.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		Key:   processingstore.EmbeddingHeadKey{ContentVersionID: record.ContentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: record.ProcessingProfileFingerprint,
		PublishedAt: storetest.EmbeddingCatalogTime, FencingToken: 2,
	}))
	index.Checksums[1] = checksum
	index.Generation(t, "decision-after")
	_, err = f.S.DecidePhotoStackWith(t.Context(), photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: targets, Decision: "current", CurrentID: ids[0]}, vectors)
	require.ErrorIs(t, err, photostore.ErrStalePhotoStack)
	after, err := f.S.LookupPhotoFlags(t.Context(), ids)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestPhotoStackVectorsUseOnlyCosineCompatibleSpaces(t *testing.T) {
	t.Parallel()
	for _, metric := range []string{document.VectorMetricDotProduct, document.VectorMetricL2} {
		t.Run(metric, func(t *testing.T) {
			f := storetest.ImageFixtureWithMetric(t, storetest.NewImageEmbeddingCatalogFixture(t), metric)
			run := storetest.MustIngestRun(t, f.S, "cli", "synthetic metric stacks")
			ids := []string{
				storetest.StackPhoto(t, f.S, run, "/metric/one.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond),
				storetest.StackPhoto(t, f.S, run, "/metric/two.jpg", "2024-06-10T12:00:30Z", document.SourceMetadataPrecisionSecond),
			}
			index := storetest.NewCursorIndexFixture(f)
			for _, id := range ids {
				index.Publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
			}
			index.Generation(t, "metric-generation")
			groups, _, _, _, err := f.S.PhotoStackGroups(t.Context(), ids, false, "")
			require.NoError(t, err)
			if metric == document.VectorMetricL2 {
				require.Empty(t, groups)
			} else {
				require.Equal(t, [][]string{ids}, groups)
			}
		})
	}
}
