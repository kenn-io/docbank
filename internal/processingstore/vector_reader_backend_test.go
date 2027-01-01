package processingstore_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkVectorReaderMemoTracksNativeWrites(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for _, change := range []string{"embedding replace", "trash restore", "content replace", "purge", "photo excluded", "photo hidden", "photo detach"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			s := open(t)
			var record processingstore.EmbeddingSetRecord
			var node corestore.Node
			if change == "photo excluded" || change == "photo hidden" || change == "photo detach" {
				f := storetest.SeedImageEmbeddingCatalog(t, s, document.EmbeddingInputOriginalFile, document.EmbeddingInputRenditionChunk, document.EmbeddingInputImage)
				record, _ = f.Publish(t)
				node = f.Node
			} else {
				s, record, _ = storetest.PublishedVectorIndexFixture(t, s)
				version := storetest.MustVersion(t, s, record.ContentVersionID)
				node = storetest.MustNode(t, s, version.NodeID)
			}
			retained := storetest.MustFile(t, s, s.RootID(), "retained-reader.pdf", storetest.HashVectorIndexTest("retained-reader"), 20, "application/pdf")
			binding := record.BindingID
			if record.InputKind == document.EmbeddingInputImage {
				binding = "required"
			}
			other := storetest.EmbeddingSetFixture(t.Context(), s, retained.CurrentVersionID, record.ProcessingProfileFingerprint, document.EmbeddingInputOriginalFile, binding, "")
			other.VectorSpace.Descriptor = record.VectorSpace.Descriptor
			require.Equal(t, record.VectorSpace.ID, other.VectorSpace.ID)
			require.NoError(t, s.StageEmbeddingSet(t.Context(), other))
			require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
				FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: other.ContentVersionID, BindingID: other.BindingID, InputKind: other.InputKind},
				SetID: other.ID, VectorSpaceID: other.VectorSpace.ID, ProcessingProfileFingerprint: other.ProcessingProfileFingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
			}))
			source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
			require.NoError(t, err)
			require.Len(t, source.Members, 2)
			storetest.PublishVectorIndexForTest(t, s, source.VectorSpaceID, time.Now().UTC(), storetest.VectorIndexPublish{})
			lease, err := s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "warm", time.Now(), time.Minute)
			require.NoError(t, err)
			require.NoError(t, s.ReleaseVectorIndexGeneration(t.Context(), lease.ID, lease.FencingToken, time.Now()))
			switch change {
			case "embedding replace":
				replacement := record
				replacement.ID = storetest.HashVectorIndexTest("replacement")
				replacement.InputGeneration.ID = storetest.HashVectorIndexTest("replacement-input")
				require.NoError(t, s.StageEmbeddingSet(t.Context(), replacement))
				require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
					FencingToken: 2, Key: processingstore.EmbeddingHeadKey{ContentVersionID: replacement.ContentVersionID, BindingID: replacement.BindingID, InputKind: replacement.InputKind},
					SetID: replacement.ID, VectorSpaceID: replacement.VectorSpace.ID, ProcessingProfileFingerprint: replacement.ProcessingProfileFingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
				}))
			case "trash restore":
				_, _, err = s.Trash(t.Context(), node.ID, corestore.UnconditionalRev)
			case "content replace":
				_, _, err = s.ReplaceContent(t.Context(), node.ID, corestore.UnconditionalRev, storetest.HashVectorIndexTest("reader-new-content"), 20, "application/pdf")
			case "purge":
				_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{record.ContentVersionID}})
			default:
				asset, loadErr := s.PhotoAssetForNode(t.Context(), node.ID)
				require.NoError(t, loadErr)
				switch change {
				case "photo excluded":
					_, err = s.SetPhotoAssetExcluded(t.Context(), asset.ID, asset.Revision, true)
				case "photo hidden":
					require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
					_, err = s.SetPhotoAssetHidden(t.Context(), asset.ID, asset.Revision, true)
				case "photo detach":
					_, err = s.DetachPhotoFile(t.Context(), asset.ID, asset.Revision, *asset.DisplayFileID, photostore.PhotoDetachOptions{})
				}
			}
			require.NoError(t, err)
			_, err = s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "stale", time.Now(), time.Minute)
			require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
			after, err := s.CaptureVectorIndexSource(t.Context(), source.VectorSpaceID)
			require.NoError(t, err)
			require.NotEqual(t, source.ManifestChecksum, after.ManifestChecksum)
			if change == "trash restore" {
				storetest.PublishVectorIndexForTest(t, s, after.VectorSpaceID, time.Now().UTC(), storetest.VectorIndexPublish{})
				_, err = s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "after-trash", time.Now(), time.Minute)
				require.NoError(t, err)
				_, _, err = s.Restore(t.Context(), node.ID, corestore.UnconditionalRev)
				require.NoError(t, err)
				_, err = s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "after-restore", time.Now(), time.Minute)
				require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
				require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
			}
		})
	}
}

func checkVectorReaderMemoReusesUnchangedMembership(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	f := storetest.SeedImageEmbeddingCatalog(t, open(t))
	record, _ := f.Publish(t)
	s := f.S
	source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.NoError(t, err)
	now := time.Now().UTC()
	storetest.PublishVectorIndexForTest(t, s, source.VectorSpaceID, now, storetest.VectorIndexPublish{})
	captures := storetest.CountVectorSourceCaptures(t, s)
	acquire := func() {
		t.Helper()
		lease, err := s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "reader", now, time.Minute)
		require.NoError(t, err)
		require.NoError(t, s.ReleaseVectorIndexGeneration(t.Context(), lease.ID, lease.FencingToken, now))
		require.EqualValues(t, 1, captures.Load(), "unchanged membership must not rescan vectors")
	}
	acquire()
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 2, Key: processingstore.EmbeddingHeadKey{ContentVersionID: record.ContentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: record.ProcessingProfileFingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	acquire()
	asset := storetest.MustAssetOf(t, s, f.Node.ID)
	_, err = s.SetPhotoDisplay(t.Context(), asset.ID, asset.Revision, asset.DisplayFileID)
	require.NoError(t, err)
	acquire()
	storetest.MustFile(t, s, s.RootID(), "unrelated.txt", storetest.HashVectorIndexTest("unrelated"), 9, "text/plain")
	acquire()
	// A second vector space changes independently of the first one's reader cache.
	other := storetest.EmbeddingSetFixture(t.Context(), s, record.ContentVersionID, storetest.EmbeddingCatalogProfile(t).Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NotEqual(t, record.VectorSpace.ID, other.VectorSpace.ID)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), other))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: other.ContentVersionID, BindingID: other.BindingID, InputKind: other.InputKind},
		SetID: other.ID, VectorSpaceID: other.VectorSpace.ID, ProcessingProfileFingerprint: other.ProcessingProfileFingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	acquire()
}

func checkVectorReaderMemoUsesConsumerSnapshot(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, record, source := storetest.PublishedVectorIndexFixture(t, open(t))
	require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
	require.NoError(t, s.WithReadTx(t.Context(), func(tx *sql.Tx) error {
		var count int
		require.NoError(t, tx.QueryRowContext(t.Context(), `SELECT count(*) FROM embedding_heads`).Scan(&count))
		require.Equal(t, 1, count)
		replacement := record
		replacement.ID = storetest.HashVectorIndexTest("snapshot-replacement")
		replacement.InputGeneration.ID = storetest.HashVectorIndexTest("snapshot-replacement-input")
		require.NoError(t, s.StageEmbeddingSet(t.Context(), replacement))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
			FencingToken: 2, Key: processingstore.EmbeddingHeadKey{ContentVersionID: replacement.ContentVersionID, BindingID: replacement.BindingID, InputKind: replacement.InputKind},
			SetID: replacement.ID, VectorSpaceID: replacement.VectorSpace.ID, ProcessingProfileFingerprint: replacement.ProcessingProfileFingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
		}))
		after := memoVectorSourceChecksum(t, s, source.VectorSpaceID)
		require.NotEqual(t, source.ManifestChecksum, after)
		old, err := s.VectorIndexSourceChecksumTx(t.Context(), tx, source.VectorSpaceID)
		require.NoError(t, err)
		require.Equal(t, source.ManifestChecksum, old)
		captures := storetest.CountVectorSourceCaptures(t, s)
		require.Equal(t, after, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
		require.Zero(t, captures.Load(), "an old snapshot cannot overwrite the newer memo")
		return nil
	}))
}

func checkVectorReaderMemoTracksRenditionChanges(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, attachment := storetest.SeedEmbeddingCatalog(t, open(t))
	publish := func(record processingstore.EmbeddingSetRecord, fence int64) {
		t.Helper()
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
			FencingToken: fence, Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
		}))
	}
	original := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	chunk := storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachment)
	require.Equal(t, original.VectorSpace.ID, chunk.VectorSpace.ID)
	publish(original, 1)
	publish(chunk, 1)
	before, err := s.CaptureVectorIndexSource(t.Context(), original.VectorSpace.ID)
	require.NoError(t, err)
	require.Len(t, before.Members, 2)
	require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, before.VectorSpaceID))
	build := storetest.CatalogRenditionBuild(s, profile)
	build.ID = storetest.HashVectorIndexTest("reader-replacement-build")
	build.EvidenceChecksum = storetest.EmbeddingCatalogEvidence(t).Checksum
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	next := processingstore.RenditionAttachmentRecord{ID: storetest.HashVectorIndexTest("reader-replacement-attachment"), VaultID: s.VaultID(), ContentVersionID: version, BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, next, storetest.EmbeddingCatalogTime, storetest.HashVectorIndexTest("reader-replacement-lexical")))
	after, err := s.CaptureVectorIndexSource(t.Context(), before.VectorSpaceID)
	require.NoError(t, err)
	require.Len(t, after.Members, 1)
	require.NotEqual(t, before.ManifestChecksum, after.ManifestChecksum)
	require.Equal(t, after.ManifestChecksum, memoVectorSourceChecksum(t, s, before.VectorSpaceID))
	chunk = storetest.EmbeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", next.ID)
	publish(chunk, 2)
	before, err = s.CaptureVectorIndexSource(t.Context(), before.VectorSpaceID)
	require.NoError(t, err)
	require.Len(t, before.Members, 2)
	require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, before.VectorSpaceID))
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{AttachmentIDs: []string{next.ID}})
	require.NoError(t, err)
	after, err = s.CaptureVectorIndexSource(t.Context(), before.VectorSpaceID)
	require.NoError(t, err)
	require.Len(t, after.Members, 1)
	require.NotEqual(t, before.ManifestChecksum, after.ManifestChecksum)
	require.Equal(t, after.ManifestChecksum, memoVectorSourceChecksum(t, s, before.VectorSpaceID))
}

func checkVectorReaderMemoTracksPhotoDisplay(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	f := storetest.SeedImageEmbeddingCatalog(t, open(t))
	s := f.S
	first, _ := f.Publish(t)
	node := storetest.MustFile(t, s, s.RootID(), "second-display.jpg", storetest.HashVectorIndexTest("second-display"), 20, "image/jpeg")
	second, _ := f.ForNode(t, node).Publish(t)
	asset := storetest.MustAssetOf(t, s, f.Node.ID)
	asset, err := s.SetPhotoDisplay(t.Context(), asset.ID, asset.Revision, asset.DisplayFileID)
	require.NoError(t, err)
	other := storetest.MustAssetOf(t, s, node.ID)
	_, err = s.DetachPhotoFile(t.Context(), other.ID, other.Revision, *other.DisplayFileID, photostore.PhotoDetachOptions{})
	require.NoError(t, err)
	asset, err = s.AttachPhotoFile(t.Context(), asset.ID, asset.Revision, node.ID, photostore.PhotoRoleImage, nil)
	require.NoError(t, err)
	before, err := s.CaptureVectorIndexSource(t.Context(), first.VectorSpace.ID)
	require.NoError(t, err)
	require.Len(t, before.Members, 1)
	require.Equal(t, first.ID, before.Members[0].EmbeddingSetID)
	require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, before.VectorSpaceID))
	var secondFile string
	for _, file := range asset.Files {
		if file.NodeID == node.ID {
			secondFile = file.ID
		}
	}
	require.NotEmpty(t, secondFile)
	_, err = s.SetPhotoDisplay(t.Context(), asset.ID, asset.Revision, &secondFile)
	require.NoError(t, err)
	after, err := s.CaptureVectorIndexSource(t.Context(), first.VectorSpace.ID)
	require.NoError(t, err)
	require.Len(t, after.Members, 1)
	require.Equal(t, second.ID, after.Members[0].EmbeddingSetID)
	require.NotEqual(t, before.ManifestChecksum, after.ManifestChecksum)
	require.Equal(t, after.ManifestChecksum, memoVectorSourceChecksum(t, s, after.VectorSpaceID))
}
