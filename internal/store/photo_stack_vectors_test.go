package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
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
	f := newImageEmbeddingCatalogFixture(t)
	record, vector := f.publish(t)
	index := newCursorIndexFixture(f)
	index.add(record, vector)
	published := index.generation(t, "reader-image-generation")
	reader, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	require.Len(t, reader.indexes, 1)
	require.Equal(t, published.ID, reader.indexes[0].GenerationID())
	identity := vectorindex.RowIdentity{SetID: record.VectorSet.ID, InputKey: vector.InputKeys[0],
		InputChecksum: vector.InputChecksums[0]}
	rows, err := reader.indexes[0].RowVectors(t.Context(), []vectorindex.RowIdentity{identity})
	require.NoError(t, err)
	require.Equal(t, vector.Vectors[0], rows[identity], "SQLite returns the exact stored row")

	_, err = f.s.db.ExecContext(t.Context(), "DELETE FROM embedding_heads")
	require.NoError(t, err)
	require.NoError(t, f.s.RetireEmptyVectorIndexHead(t.Context(), index.space, time.Now()))
	retired, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	require.Empty(t, retired.indexes, "a retired head contributes no vectors")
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
			f := newImageEmbeddingCatalogFixture(t)
			ids := burstPhotos(t, f.s, 2)
			index := newCursorIndexFixture(f)
			for _, id := range ids {
				index.publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
			}
			before := index.generation(t, "unchanged-before")
			targets := preparedPhotoTargets(t.Context(), t, f.s, PhotoSetSelection{AssetIDs: ids, Limit: MaxPhotoStackTargets})
			vectors, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
			require.NoError(t, err)
			run, err := f.s.BeginIngest(t.Context(), "cli", "synthetic unrelated photo")
			require.NoError(t, err)
			unrelated := stackPhoto(t, f.s, run, "/other/unrelated.jpg", "2024-06-11T12:00:00Z", document.SourceMetadataPrecisionSecond)
			index.publish(t, unrelated, []float64{1, 0, 0, 0, 0, 0, 0, 0})
			decision := PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: targets, Decision: "current", CurrentID: ids[0]}
			after := index.publishGeneration(t, "unchanged-after", tc.rebuild)
			if tc.rebuild {
				require.NotEqual(t, before.ID, after.ID, "replacement must publish a new generation ID")
			} else {
				require.Equal(t, before.ID, after.ID, "in-place update keeps the generation ID")
			}
			_, err = f.s.decidePhotoStack(t.Context(), decision, vectors)
			require.NoError(t, err)
			flags, err := f.s.LookupPhotoFlags(t.Context(), ids)
			require.NoError(t, err)
			require.ElementsMatch(t, []PhotoFlagRow{{AssetID: ids[0], Flag: "pick"}, {AssetID: ids[1], Flag: "reject"}}, flags)
		})
	}
}

func TestPhotoStackKeeperSuggestionsForImageSimilarity(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	run, err := f.s.BeginIngest(t.Context(), "cli", "synthetic image-linked keepers")
	require.NoError(t, err)
	ids := []string{
		stackPhoto(t, f.s, run, "/shots/one.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond),
		stackPhoto(t, f.s, run, "/shots/two.jpg", "2024-06-10T12:00:10Z", document.SourceMetadataPrecisionSecond),
	}
	require.Empty(t, stackIndexes(t, f.s, ids))
	index := newCursorIndexFixture(f)
	for _, id := range ids {
		index.publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
	}
	index.generation(t, "image-linked-keepers")
	require.Equal(t, [][]int{{0, 1}}, stackIndexes(t, f.s, ids))
	seedBestShots(t, f.s, ids)
	stacks := []PhotoStack{{AssetIDs: ids, RepresentativeID: ids[0]}}
	require.NoError(t, f.s.PhotoStackBestShots(t.Context(), stacks, false))
	require.Len(t, stacks[0].Proposals, 2)
	require.Equal(t, ids[0], stacks[0].Proposals[0].AssetID)
	require.Equal(t, "pick", stacks[0].Proposals[0].Flag)
	require.Equal(t, ids[1], stacks[0].Proposals[1].AssetID)
	require.Equal(t, "reject", stacks[0].Proposals[1].Flag)
	request := bestShotRequest(t, f.s, ids)
	require.Len(t, request.Responses, 2)
	receipt, err := f.s.DecidePhotoStack(t.Context(), request)
	require.NoError(t, err)
	require.NotEmpty(t, receipt.ReceiptID)
	flags, err := f.s.LookupPhotoFlags(t.Context(), ids)
	require.NoError(t, err)
	require.ElementsMatch(t, []PhotoFlagRow{{AssetID: ids[0], Flag: "pick"}, {AssetID: ids[1], Flag: "reject"}}, flags)
}

func TestPhotoStackDecisionRejectsGenerationThatSplitsStack(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	run, err := f.s.BeginIngest(t.Context(), "cli", "synthetic image-linked stack")
	require.NoError(t, err)
	ids := []string{
		stackPhoto(t, f.s, run, "/shots/one.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond),
		stackPhoto(t, f.s, run, "/shots/two.jpg", "2024-06-10T12:00:10Z", document.SourceMetadataPrecisionSecond),
	}
	index := newCursorIndexFixture(f)
	var record EmbeddingSetRecord
	for _, id := range ids {
		asset, err := f.s.PhotoAssetByID(t.Context(), id)
		require.NoError(t, err)
		node, err := f.s.NodeByID(t.Context(), asset.Files[0].NodeID)
		require.NoError(t, err)
		var vector document.VectorSetV1
		record, vector = f.forNode(t, node).publish(t, []float64{1, 0, 0, 0, 0, 0, 0, 0})
		index.add(record, vector)
	}
	index.generation(t, "decision-before")
	require.Equal(t, [][]int{{0, 1}}, stackIndexes(t, f.s, ids))
	targets := preparedPhotoTargets(t.Context(), t, f.s, PhotoSetSelection{AssetIDs: ids, Limit: MaxPhotoStackTargets})
	vectors, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	before, err := f.s.LookupPhotoFlags(t.Context(), ids)
	require.NoError(t, err)
	index.vectors[1].Vectors = [][]float32{{0, 1, 0, 0, 0, 0, 0, 0}}
	payload, checksum, err := document.EncodeVectorSetV1(index.vectors[1])
	require.NoError(t, err)
	record.ID = browseHash("orthogonal-image-vector-set")
	record.VectorSet.ID = checksum
	record.VectorSet.PayloadChecksum = checksum
	record.VectorSet.PayloadBlobHash = testSHA256(payload)
	record.VectorSet.Payload = payload
	require.NoError(t, f.s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		return f.s.EnsureBlobTx(t.Context(), tx, record.VectorSet.PayloadBlobHash, int64(len(payload)))
	}))
	require.NoError(t, f.s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, f.s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
		Key:   EmbeddingHeadKey{ContentVersionID: record.ContentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: record.ProcessingProfileFingerprint,
		PublishedAt: embeddingCatalogTime, FencingToken: 2,
	}))
	index.checksums[1] = checksum
	index.generation(t, "decision-after")
	_, err = f.s.decidePhotoStack(t.Context(), PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: targets, Decision: "current", CurrentID: ids[0]}, vectors)
	require.ErrorIs(t, err, ErrStalePhotoStack)
	after, err := f.s.LookupPhotoFlags(t.Context(), ids)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestPhotoStackVectorsUseOnlyCosineCompatibleSpaces(t *testing.T) {
	t.Parallel()
	for _, metric := range []string{document.VectorMetricDotProduct, document.VectorMetricL2} {
		t.Run(metric, func(t *testing.T) {
			f := imageFixtureWithMetric(t, newImageEmbeddingCatalogFixture(t), metric)
			run, err := f.s.BeginIngest(t.Context(), "cli", "synthetic metric stacks")
			require.NoError(t, err)
			ids := []string{
				stackPhoto(t, f.s, run, "/metric/one.jpg", "2024-06-10T12:00:00Z", document.SourceMetadataPrecisionSecond),
				stackPhoto(t, f.s, run, "/metric/two.jpg", "2024-06-10T12:00:30Z", document.SourceMetadataPrecisionSecond),
			}
			index := newCursorIndexFixture(f)
			for _, id := range ids {
				index.publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
			}
			index.generation(t, "metric-generation")
			groups, _, _, _, err := f.s.PhotoStackGroups(t.Context(), ids, false, "")
			require.NoError(t, err)
			if metric == document.VectorMetricL2 {
				require.Empty(t, groups)
			} else {
				require.Equal(t, [][]string{ids}, groups)
			}
		})
	}
}

func refingerprintImageEmbeddingProfile(t *testing.T, f *imageEmbeddingCatalogFixture, profile document.ProcessingProfileV1) document.FingerprintSet {
	t.Helper()
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(t, err)
	for _, binding := range profile.Embeddings {
		if binding.Name == f.binding.Name {
			f.binding = binding
		}
	}
	f.request.Profile.CanonicalProfile = canonical
	f.request.Profile.Fingerprint = fingerprints.Profile
	f.request.Profile.RenditionRequestFingerprint = fingerprints.RenditionRequest
	f.request.Profile.EvidenceLexicalFingerprint = fingerprints.EvidenceLexical
	f.request.Profile.RetentionDisclosureFingerprint = fingerprints.RetentionDisclosure
	f.request.Authorization.ProfileFingerprint = fingerprints.Profile
	f.request.InputGeneration.ProcessingProfileFingerprint = fingerprints.Profile
	return fingerprints
}
