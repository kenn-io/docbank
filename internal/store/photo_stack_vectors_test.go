package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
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

func TestPhotoStackPagesReuseOpenedGeneration(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	record, vector := f.publish(t)
	index := newCursorIndexFixture(f)
	index.add(record, vector)
	index.generation(t, "reused-image-generation")
	generationReads := 0
	q := &photoStackGenerationQuerier{DB: f.s.db, beforeLoad: func() { generationReads++ }}
	first, err := f.s.newPhotoStackVectorReader(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, first.indexes, 1)
	second, err := f.s.newPhotoStackVectorReader(t.Context(), q)
	require.NoError(t, err)
	require.Same(t, first.indexes[0], second.indexes[0], "the immutable generation is reused")
	require.Equal(t, 1, generationReads)
	authority, err := f.s.AcquireSemanticSearchAuthority(t.Context(), record.ProcessingProfileFingerprint, record.BindingID, "reader", time.Now(), time.Minute, SearchOptions{})
	require.NoError(t, err)
	require.Same(t, first.indexes[0], authority.Opened)
	require.NoError(t, f.s.ReleaseVectorIndexGeneration(t.Context(), authority.Lease.ID, authority.Lease.FencingToken, time.Now()))
	other, err := f.s.openVectorReader(t.Context(), f.s.db, map[string]string{})
	require.NoError(t, err)
	require.Empty(t, other.indexes)
	require.Same(t, first.indexes[0], f.s.photoStackVectors[index.space].index, "a request for another input kind retains an active generation")
	require.ErrorIs(t, f.s.PublishVectorIndexGeneration(t.Context(), VectorIndexBuildClaim{VectorSpaceID: index.space}, "missing", time.Now()), ErrVectorIndexBuildFenced)
	require.Same(t, first.indexes[0], f.s.photoStackVectors[index.space].index, "failed publication keeps the cached index")
	index.generation(t, "replacement-image-generation")
	source, err := f.s.CaptureVectorIndexSource(t.Context(), index.space)
	require.NoError(t, err)
	now := time.Now()
	claim, found, err := f.s.ClaimVectorIndexBuild(t.Context(), index.space, source.ManifestChecksum, "builder", now, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.s.PublishVectorIndexGeneration(t.Context(), claim, browseHash("replacement-image-generation"), now))
	require.Empty(t, f.s.photoStackVectors, "publication releases the old index")
	replacement, err := f.s.newPhotoStackVectorReader(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, replacement.indexes, 1)
	require.NotSame(t, first.indexes[0], replacement.indexes[0])
	require.Equal(t, 2, generationReads)
	require.Len(t, f.s.photoStackVectors, 1, "retain only the current generation per space")
	old, err := f.s.openVectorReader(t.Context(), f.s.db, first.heads)
	require.NoError(t, err)
	require.Len(t, old.indexes, 1)
	require.NotSame(t, replacement.indexes[0], old.indexes[0])
	require.Same(t, old.indexes[0], f.s.photoStackVectors[index.space].index)
	type result struct {
		reader *photoStackVectorReader
		err    error
	}
	results := make(chan result, 8)
	start := make(chan struct{})
	for range 8 {
		go func() {
			<-start
			reader, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
			results <- result{reader, err}
		}()
	}
	close(start)
	var readers []*photoStackVectorReader
	for range 8 {
		got := <-results
		require.NoError(t, got.err)
		readers = append(readers, got.reader)
	}
	for _, reader := range readers {
		require.Len(t, reader.indexes, 1)
		require.Equal(t, map[string]string{index.space: browseHash("replacement-image-generation")}, reader.heads)
		require.Same(t, readers[0].indexes[0], reader.indexes[0])
	}
	t.Run("cancellation", func(t *testing.T) {
		index.generation(t, "reader-errors")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reads := 0
		q := photoStackGenerationQuerier{DB: f.s.db, beforeLoad: func() {
			reads++
			cancel()
		}}
		reader, err := f.s.newPhotoStackVectorReader(ctx, q)
		require.Equal(t, 1, reads)
		require.Nil(t, reader)
		require.ErrorIs(t, err, context.Canceled)
	})
	_, err = f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	require.Len(t, f.s.photoStackVectors, 1)
	_, err = f.s.db.ExecContext(t.Context(), "DELETE FROM embedding_heads")
	require.NoError(t, err)
	require.NoError(t, f.s.RetireEmptyVectorIndexHead(t.Context(), index.space, time.Now()))
	require.Empty(t, f.s.photoStackVectors, "retirement releases the old index")
	retired, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	require.Empty(t, retired.indexes)
	require.Empty(t, f.s.photoStackVectors, "the retired generation must be released")
	require.NoError(t, f.s.Close())
	require.Empty(t, f.s.photoStackVectors)
}

type pausedVectorGenerationTx struct {
	*sql.Tx

	started chan struct{}
	resume  chan struct{}
}

func (q pausedVectorGenerationTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	close(q.started)
	select {
	case <-q.resume:
	case <-ctx.Done():
	}
	return q.Tx.QueryRowContext(ctx, query, args...)
}

func TestPhotoStackOldSnapshotUsesItsGeneration(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	record, vector := f.publish(t)
	index := newCursorIndexFixture(f)
	index.add(record, vector)
	index.generation(t, "snapshot-old")
	tx, err := f.s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	heads, err := vectorHeads(t.Context(), tx, "image")
	require.NoError(t, err)
	started, resume := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
	}()
	type result struct {
		reader *photoStackVectorReader
		err    error
	}
	results := make(chan result, 1)
	go func() {
		reader, err := f.s.openVectorReader(t.Context(), pausedVectorGenerationTx{tx, started, resume}, heads)
		results <- result{reader, err}
	}()
	<-started
	index.generation(t, "snapshot-new")
	source, err := f.s.CaptureVectorIndexSource(t.Context(), index.space)
	require.NoError(t, err)
	now := time.Now()
	claim, found, err := f.s.ClaimVectorIndexBuild(t.Context(), index.space, source.ManifestChecksum, "builder", now, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.s.PublishVectorIndexGeneration(t.Context(), claim, browseHash("snapshot-new"), now))
	close(resume)
	old := <-results
	require.NoError(t, old.err)
	require.Len(t, old.reader.indexes, 1)
	require.Empty(t, f.s.photoStackVectors)
	late, err := f.s.openVectorReader(t.Context(), tx, heads)
	require.NoError(t, err)
	require.Len(t, late.indexes, 1)
	require.Same(t, late.indexes[0], f.s.photoStackVectors[index.space].index)
	current, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	require.NotSame(t, current.indexes[0], late.indexes[0])
	require.Equal(t, browseHash("snapshot-new"), current.heads[index.space])
	require.Same(t, current.indexes[0], f.s.photoStackVectors[index.space].index)
}

func TestVectorCacheRetainsColdOpenAcrossOtherSpacePublication(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	record, vector := f.publish(t)
	index := newCursorIndexFixture(f)
	index.add(record, vector)
	index.generation(t, "unrelated-space-cold")

	other := embeddingSetFixture(t.Context(), f.s, record.ContentVersionID, embeddingCatalogProfile(t).Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NotEqual(t, index.space, other.VectorSpace.ID)
	require.NoError(t, f.s.StageEmbeddingSet(t.Context(), other))
	require.NoError(t, f.s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
		FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: other.ContentVersionID, BindingID: other.BindingID, InputKind: other.InputKind},
		SetID: other.ID, VectorSpaceID: other.VectorSpace.ID, ProcessingProfileFingerprint: other.ProcessingProfileFingerprint, PublishedAt: embeddingCatalogTime,
	}))
	source, err := f.s.CaptureVectorIndexSource(t.Context(), other.VectorSpace.ID)
	require.NoError(t, err)
	now := time.Now()
	generation := vectorIndexGenerationFixture("unrelated-space-new", source, []byte("index"), now)
	require.NoError(t, putVectorIndexGenerationForTest(t, f.s, generation))
	claim, found, err := f.s.ClaimVectorIndexBuild(t.Context(), other.VectorSpace.ID, source.ManifestChecksum, "builder", now, time.Minute)
	require.NoError(t, err)
	require.True(t, found)

	started, resume := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
	}()
	var loads atomic.Int64
	var once sync.Once
	q := photoStackGenerationQuerier{DB: f.s.db, beforeLoad: func() {
		loads.Add(1)
		once.Do(func() { close(started) })
		<-resume
	}}
	type result struct {
		opened photoStackOpenedGeneration
		err    error
	}
	results := make(chan result, 1)
	go func() {
		opened, err := f.s.openVectorGeneration(t.Context(), q, index.space, browseHash("unrelated-space-cold"))
		results <- result{opened, err}
	}()
	<-started
	require.NoError(t, f.s.PublishVectorIndexGeneration(t.Context(), claim, generation.ID, now))
	close(resume)
	first := <-results
	require.NoError(t, first.err)
	second, err := f.s.openVectorGeneration(t.Context(), q, index.space, browseHash("unrelated-space-cold"))
	require.NoError(t, err)
	require.Same(t, first.opened.index, second.index)
	require.EqualValues(t, 1, loads.Load())
}

func TestVectorCacheReusesGenerationPublishedByAnotherHandle(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	record, vector := f.publish(t)
	index := newCursorIndexFixture(f)
	index.add(record, vector)
	index.generation(t, "local-head")
	source, err := f.s.CaptureVectorIndexSource(t.Context(), index.space)
	require.NoError(t, err)
	now := time.Now()
	claim, found, err := f.s.ClaimVectorIndexBuild(t.Context(), index.space, source.ManifestChecksum, "local", now, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.s.PublishVectorIndexGeneration(t.Context(), claim, browseHash("local-head"), now))
	_, err = f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	other, err := Open(t.Context(), f.s.path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	generation, err := f.s.ActiveVectorIndexGeneration(t.Context(), index.space)
	require.NoError(t, err)
	generation.ID = browseHash("external-head")
	require.NoError(t, putVectorIndexGenerationForTest(t, other, generation))
	claim, found, err = other.ClaimVectorIndexBuild(t.Context(), index.space, source.ManifestChecksum, "other", now, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, other.PublishVectorIndexGeneration(t.Context(), claim, browseHash("external-head"), now))
	first, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	second, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	require.Len(t, first.indexes, 1)
	require.Len(t, second.indexes, 1)
	require.Same(t, first.indexes[0], second.indexes[0])
}

func TestPhotoStackColdReaderUsesOneConnection(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	record, vector := f.publish(t)
	index := newCursorIndexFixture(f)
	index.add(record, vector)
	index.generation(t, "one-connection")
	f.s.db.SetMaxOpenConns(1)
	require.NoError(t, f.s.withReadTx(t.Context(), func(tx *sql.Tx) error {
		reader, err := f.s.newPhotoStackVectorReader(t.Context(), tx)
		if err == nil {
			require.Len(t, reader.indexes, 1)
		}
		return err
	}))
}

func TestConcurrentColdVectorReadersShareLoad(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	record, vector := f.publish(t)
	index := newCursorIndexFixture(f)
	index.add(record, vector)
	index.generation(t, "concurrent-cold")
	synctest.Test(t, func(t *testing.T) {
		started, resume := make(chan struct{}), make(chan struct{})
		defer func() {
			select {
			case <-resume:
			default:
				close(resume)
			}
		}()
		var once sync.Once
		var loads atomic.Int64
		q := photoStackGenerationQuerier{DB: f.s.db, beforeLoad: func() {
			loads.Add(1)
			once.Do(func() { close(started) })
			<-resume
		}}
		type result struct {
			opened photoStackOpenedGeneration
			err    error
		}
		results := make(chan result, 8)
		read := func() {
			opened, err := f.s.openVectorGeneration(t.Context(), q, index.space, browseHash("concurrent-cold"))
			results <- result{opened, err}
		}
		go read()
		<-started
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := f.s.openVectorGeneration(canceled, q, index.space, browseHash("concurrent-cold"))
		require.ErrorIs(t, err, context.Canceled)
		for range 7 {
			go read()
		}
		synctest.Wait()
		close(resume)
		first := <-results
		require.NoError(t, first.err)
		for range 7 {
			other := <-results
			require.NoError(t, other.err)
			require.Same(t, first.opened.index, other.opened.index)
		}
		require.EqualValues(t, 1, loads.Load())
	})
}

func TestConcurrentColdVectorReaderRetriesCanceledLoader(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	record, vector := f.publish(t)
	index := newCursorIndexFixture(f)
	index.add(record, vector)
	index.generation(t, "canceled-loader")
	synctest.Test(t, func(t *testing.T) {
		started, resume := make(chan struct{}), make(chan struct{})
		defer func() {
			select {
			case <-resume:
			default:
				close(resume)
			}
		}()
		q := photoStackGenerationQuerier{DB: f.s.db, beforeLoad: func() {
			close(started)
			<-resume
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := make(chan error, 1)
		second := make(chan error, 1)
		go func() {
			_, err := f.s.openVectorGeneration(ctx, q, index.space, browseHash("canceled-loader"))
			first <- err
		}()
		<-started
		go func() {
			_, err := f.s.openVectorGeneration(t.Context(), f.s.db, index.space, browseHash("canceled-loader"))
			second <- err
		}()
		synctest.Wait()
		cancel()
		close(resume)
		require.ErrorIs(t, <-first, context.Canceled)
		require.NoError(t, <-second)
		require.NotNil(t, f.s.photoStackVectors[index.space].index)
	})
}

func TestPhotoStackDecisionKeepsUnchangedStackAcrossIndexPublication(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	ids := burstPhotos(t, f.s, 2)
	index := newCursorIndexFixture(f)
	for _, id := range ids {
		index.publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
	}
	index.generation(t, "unchanged-before")
	targets := preparedPhotoTargets(t.Context(), t, f.s, PhotoSetSelection{AssetIDs: ids, Limit: MaxPhotoStackTargets})
	vectors, err := f.s.newPhotoStackVectorReader(t.Context(), f.s.db)
	require.NoError(t, err)
	run, err := f.s.BeginIngest(t.Context(), "cli", "synthetic unrelated photo")
	require.NoError(t, err)
	unrelated := stackPhoto(t, f.s, run, "/other/unrelated.jpg", "2024-06-11T12:00:00Z", document.SourceMetadataPrecisionSecond)
	index.publish(t, unrelated, []float64{1, 0, 0, 0, 0, 0, 0, 0})
	decision := PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: targets, Decision: "current", CurrentID: ids[0]}
	index.generation(t, "unchanged-after")
	_, err = f.s.decidePhotoStack(t.Context(), decision, vectors)
	require.NoError(t, err)
	flags, err := f.s.LookupPhotoFlags(t.Context(), ids)
	require.NoError(t, err)
	require.ElementsMatch(t, []PhotoFlagRow{{AssetID: ids[0], Flag: "pick"}, {AssetID: ids[1], Flag: "reject"}}, flags)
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
			f := newImageEmbeddingCatalogFixture(t)
			f.request.Descriptor.Metric = metric
			var err error
			f.request.Descriptor, err = document.NewEmbeddingDescriptor(f.request.Descriptor)
			require.NoError(t, err)
			var profile document.ProcessingProfileV1
			require.NoError(t, json.Unmarshal(f.request.Profile.CanonicalProfile, &profile))
			for i := range profile.Embeddings {
				if profile.Embeddings[i].Name == f.binding.Name {
					profile.Embeddings[i].Metric = metric
					profile.Embeddings[i].Descriptor.Fingerprint = f.request.Descriptor.Fingerprint
				}
			}
			fingerprints := refingerprintImageEmbeddingProfile(t, &f, profile)
			_, err = f.s.GrantConsent(t.Context(), ProcessingConsentGrantRequest{Principal: f.request.Authorization.Principal, Scope: f.request.Authorization.Scope, ProfileFingerprint: fingerprints.Profile, DisclosureFingerprint: f.binding.DisclosureFingerprint, InputClasses: f.request.Authorization.InputClasses, RetainedArtifactClasses: f.request.Authorization.RetainedArtifactClasses})
			require.NoError(t, err)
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
