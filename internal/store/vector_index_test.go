package store

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/kit/packstore"
)

func checkVectorIndexSourceCapturesExactEligibleMembership(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
		FencingToken: 1,
		Key: EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID,
			InputKind: record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))

	revision := s.WriteRevision()
	source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.NoError(t, err)
	assert.Equal(t, revision, s.WriteRevision(), "capturing membership must not wake mutation observers")
	assert.Equal(t, record.VectorSpace.ID, source.VectorSpaceID)
	set, _, err := document.DecodeVectorSetV1(record.VectorSet.Payload, document.VectorBounds{MaxRows: 100_000, MaxDimension: 1_048_576, MaxBytes: len(record.VectorSet.Payload)})
	require.NoError(t, err)
	assert.Equal(t, set.Dimension, source.Dimensions)
	assert.Equal(t, set.Metric, source.Metric)
	assert.Equal(t, set.Normalization, source.Normalization)
	assert.Equal(t, []VectorIndexMember{{
		EmbeddingSetID: record.ID, VectorSetID: record.VectorSet.ID,
		PayloadBlobHash: record.VectorSet.PayloadBlobHash, PayloadSize: int64(len(record.VectorSet.Payload)),
		RowCount: len(set.Vectors), Dimensions: set.Dimension,
	}}, source.Members)
	assert.Equal(t, vectorIndexSourceChecksum(source.Members), source.ManifestChecksum)

	_, _, trashErr := s.TrashPath(t.Context(), "/synthetic-source-a.pdf")
	require.NoError(t, trashErr)
	_, err = s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestReviewCaptureRejectsNewerDescriptor(t *testing.T) {
	t.Parallel()
	s, _, source := newPublishedVectorIndexFixture(t)
	// Simulate a retained descriptor written by a newer contract.
	_, err := s.db.ExecContext(t.Context(), `DROP TRIGGER embedding_vector_spaces_immutable_update`)
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE embedding_vector_spaces
		SET descriptor_json=replace(descriptor_json,'"contract_version":1','"contract_version":999')
		WHERE vector_space_id=?`, source.VectorSpaceID)
	require.NoError(t, err)
	require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		_, err := loadVectorSpaceTx(t.Context(), tx, source.VectorSpaceID)
		require.ErrorContains(t, err, "embedding descriptor contract version")
		return nil
	}))
	_, err = s.CaptureVectorIndexSource(t.Context(), source.VectorSpaceID)
	require.ErrorContains(t, err, "embedding descriptor contract version")
}

func TestReviewCaptureRejectsNewerVectorSet(t *testing.T) {
	t.Parallel()
	s, _, source := newPublishedVectorIndexFixture(t)
	_, err := s.db.ExecContext(t.Context(), `DROP TRIGGER embedding_vector_sets_immutable_update`)
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE embedding_vector_sets SET contract_version='vector-set/v999' WHERE vector_set_id=?`, source.Members[0].VectorSetID)
	require.NoError(t, err)
	_, err = s.CaptureVectorIndexSource(t.Context(), source.VectorSpaceID)
	require.ErrorContains(t, err, "unsupported vector set contract")
}

func TestImageEmbeddingEligibilityUsesVersionIndex(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	record, _ := f.publish(t)
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	require.NoError(t, err)
	plan := explainQueryPlan(t, f.s, `SELECT `+f.s.imageEmbeddingPreviewEligibilitySQL("embedding_generation_inputs", "?")+` FROM embedding_input_generations g WHERE g.generation_id=?`, fingerprints.GridRecipe, record.InputGeneration.ID)
	require.Contains(t, plan, "SEARCH n USING INTEGER PRIMARY KEY", plan)
}

func TestVectorIndexSourceRejectsFuturePreview(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	record, _ := f.publish(t)
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	require.NoError(t, err)
	require.NoError(t, f.s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		preview, err := visualPreviewGenerationByRecipeTx(t.Context(), tx, record.ContentVersionID, fingerprints.GridRecipe)
		require.NoError(t, err)
		// Retain a future writer's checksummed result and matching image identity.
		canonical := bytes.Replace(preview.CanonicalResult, []byte(`"contract_version":"visual-preview/v1"`), []byte(`"contract_version":"visual-preview/v999"`), 1)
		require.NotEqual(t, preview.CanonicalResult, canonical)
		checksum := testSHA256(canonical)
		generationID := ImageEmbeddingGenerationID(record.ContentVersionID, record.ProcessingProfileFingerprint, record.BindingID, checksum)
		previewID := visualPreviewGenerationID(record.ContentVersionID, fingerprints.GridRecipe, checksum)
		for _, query := range []string{
			`PRAGMA defer_foreign_keys=ON`,
			`DROP TRIGGER visual_preview_generations_immutable_update`,
			`DROP TRIGGER embedding_sets_immutable_update`,
		} {
			_, err = tx.ExecContext(t.Context(), query)
			require.NoError(t, err)
		}
		_, err = tx.ExecContext(t.Context(), `UPDATE visual_preview_heads SET generation_id=? WHERE generation_id=?`, previewID, preview.GenerationID)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `UPDATE visual_preview_generations SET generation_id=?,canonical_result=?,checksum=?,contract_version='visual-preview/v999' WHERE generation_id=?`, previewID, canonical, checksum, preview.GenerationID)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `INSERT INTO embedding_input_generations SELECT ?,generation_blob_hash,generation_encoded_size,generation_checksum,source_version_id,profile_fingerprint,?,tokenizer_fingerprint,chunk_policy_fingerprint,formatter_fingerprint,attachment_context_fingerprint,attachment_id,input_count,created_at FROM embedding_input_generations WHERE generation_id=?`, generationID, checksum, record.InputGeneration.ID)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `INSERT INTO embedding_generation_inputs SELECT ?,input_id,input_order,rendered_checksum FROM embedding_generation_inputs WHERE generation_id=?`, generationID, record.InputGeneration.ID)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `UPDATE embedding_sets SET input_generation_id=? WHERE embedding_set_id=?`, generationID, record.ID)
		require.NoError(t, err)
		_, err = visualPreviewGenerationByRecipeTx(t.Context(), tx, record.ContentVersionID, fingerprints.GridRecipe)
		require.ErrorContains(t, err, "visual preview failed canonical identity validation")
		return nil
	}))
	_, err = f.s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.ErrorIs(t, err, ErrNotFound, "unsupported previews must be excluded from index membership")
}

func TestOpenBootstrapsMissingVectorMembershipEpochs(t *testing.T) {
	t.Parallel()
	s, _, source := newPublishedVectorIndexFixture(t)
	// Default-branch vaults at the current schema version predate this derived table.
	_, err := s.db.ExecContext(t.Context(), `DROP TABLE vector_membership_epochs`)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	reopened, err := Open(t.Context(), s.path, s.driver)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, reopened, source.VectorSpaceID))
}

func checkVectorIndexPublicationFencesMembershipDriftAndKeepsPriorHead(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	first := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), first))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
		FencingToken: 1,
		Key: EmbeddingHeadKey{ContentVersionID: versionID, BindingID: first.BindingID,
			InputKind: first.InputKind}, SetID: first.ID, VectorSpaceID: first.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	source, err := s.CaptureVectorIndexSource(t.Context(), first.VectorSpace.ID)
	require.NoError(t, err)
	now := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	claim, claimed, err := s.ClaimVectorIndexBuild(t.Context(), first.VectorSpace.ID,
		source.ManifestChecksum, "test-worker", now, time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	prior := vectorIndexGenerationFixture("prior", source, []byte("prior-generation"), now)
	require.NoError(t, s.StageVectorIndexGeneration(t.Context(), claim, prior, now))
	require.NoError(t, s.PublishVectorIndexGeneration(t.Context(), claim, prior.ID, now))

	staleClaim, claimed, err := s.ClaimVectorIndexBuild(t.Context(), first.VectorSpace.ID,
		source.ManifestChecksum, "stale-worker", now.Add(2*time.Minute), time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	stale := vectorIndexGenerationFixture("stale", source, []byte("stale-generation"), now)
	require.NoError(t, s.StageVectorIndexGeneration(t.Context(), staleClaim, stale, now.Add(2*time.Minute)))
	_, _, trashErr := s.TrashPath(t.Context(), "/synthetic-source-a.pdf")
	require.NoError(t, trashErr)

	err = s.PublishVectorIndexGeneration(t.Context(), staleClaim, stale.ID, now.Add(2*time.Minute))
	require.ErrorIs(t, err, ErrVectorIndexSourceStale)
	active, err := s.ActiveVectorIndexGeneration(t.Context(), first.VectorSpace.ID)
	require.NoError(t, err)
	assert.Equal(t, prior.ID, active.ID)
}

func checkVectorIndexReaderLeasePinsPriorGenerationAndExpiresWithFence(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, _, source := publishedVectorIndexFixture(t, open(t))
	now := time.Date(2026, 8, 26, 13, 0, 0, 0, time.UTC)
	space := source.VectorSpaceID
	first := VectorIndexGenerationRecord{ID: hashVectorIndexTest("generation-a"),
		VectorSpaceID: space, SourceManifestChecksum: source.ManifestChecksum,
		IndexManifestChecksum: hashVectorIndexTest("manifest-a"), Bytes: []byte("generation-a"),
		RowCount: 1, BuiltAt: metadataEmbeddingTimeForTest(now)}
	second := first
	second.ID, second.Bytes = hashVectorIndexTest("generation-b"), []byte("generation-b")
	require.NoError(t, putVectorIndexGenerationForTest(t, s, first))
	lease, err := s.AcquireVectorIndexGeneration(t.Context(), space, "reader", now, time.Minute)
	require.NoError(t, err)
	require.NoError(t, putVectorIndexGenerationForTest(t, s, second))

	reclaimed, err := s.ReclaimVectorIndexGenerations(t.Context(), now.Add(30*time.Second))
	require.NoError(t, err)
	assert.Zero(t, reclaimed)
	assert.True(t, vectorIndexGenerationExistsForTest(t, s, first.ID))

	err = s.ReleaseVectorIndexGeneration(t.Context(), lease.ID, lease.FencingToken, now.Add(2*time.Minute))
	require.ErrorIs(t, err, ErrVectorIndexLeaseFenced)
	reclaimed, err = s.ReclaimVectorIndexGenerations(t.Context(), now.Add(2*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 1, reclaimed)
	assert.False(t, vectorIndexGenerationExistsForTest(t, s, first.ID))
}

func TestVectorIndexProjectionStateIsExcludedFromPortableMetadata(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	record := VectorIndexGenerationRecord{ID: hashVectorIndexTest("local-generation"),
		VectorSpaceID:          hashVectorIndexTest("local-space"),
		SourceManifestChecksum: hashVectorIndexTest("local-source"),
		IndexManifestChecksum:  hashVectorIndexTest("local-index"), Bytes: []byte("local-generation"),
		RowCount: 1, BuiltAt: "2026-08-26T13:00:00.000000000Z"}
	require.NoError(t, putVectorIndexGenerationForTest(t, s, record))
	require.NoError(t, s.ReplaceVectorIndexUnavailableCoverage(t.Context(), []VectorIndexUnavailableCoverage{{
		VectorSpaceID: record.VectorSpaceID, SourceManifestChecksum: record.SourceManifestChecksum,
		Missing: []VectorIndexUnavailableSet{{EmbeddingSetID: hashVectorIndexTest("local-set"),
			VectorSetID: hashVectorIndexTest("local-vector-set"), PayloadBlobHash: hashVectorIndexTest("local-blob")}},
		ExternalReembeddingRequired: true,
	}}))

	var metadata bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &metadata))
	assert.NotContains(t, metadata.String(), "vector_index_generation")
	assert.NotContains(t, metadata.String(), record.ID)

	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(metadata.Bytes())))
	for _, table := range []string{"vector_index_generations", "vector_index_heads",
		"vector_index_build_jobs", "vector_index_reader_leases", "vector_index_unavailable_coverage"} {
		var count int
		require.NoError(t, restored.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&count))
		assert.Zero(t, count, table)
	}
}

func TestVectorIndexCoveragePreservesSkippedSpaces(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	space := hashVectorIndexTest("skipped-space")
	coverage := []VectorIndexUnavailableCoverage{{VectorSpaceID: space, SourceManifestChecksum: hashVectorIndexTest("source"), ExternalReembeddingRequired: true,
		Missing: []VectorIndexUnavailableSet{{EmbeddingSetID: hashVectorIndexTest("embedding"), VectorSetID: hashVectorIndexTest("set"), PayloadBlobHash: hashVectorIndexTest("blob")}}}}
	require.NoError(t, s.ReplaceVectorIndexUnavailableCoverage(t.Context(), coverage))
	require.NoError(t, s.ReplaceVectorIndexUnavailableCoverage(t.Context(), nil, space))
	var count int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_index_unavailable_coverage WHERE vector_space_id=?`, space).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, s.ReplaceVectorIndexUnavailableCoverage(t.Context(), nil))
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_index_unavailable_coverage WHERE vector_space_id=?`, space).Scan(&count))
	require.Zero(t, count)
}

func TestVectorIndexPublicationPendingSkipsOversizedSource(t *testing.T) {
	t.Parallel()
	s, _, source := newPublishedVectorIndexFixture(t)
	_, err := s.db.ExecContext(t.Context(), `DROP TRIGGER embedding_vector_sets_immutable_update`)
	require.NoError(t, err)
	rows := 1_000_001
	header := document.VectorSetV1HeaderLength(source.VectorSpaceID, source.Metric, source.Normalization)
	size := int64(header) + int64(rows)*int64(4*source.Dimensions+73)
	_, err = s.db.ExecContext(t.Context(), `UPDATE embedding_vector_sets SET row_count=?,payload_size=? WHERE vector_set_id=?`, rows, size, source.Members[0].VectorSetID)
	require.NoError(t, err)
	pending, err := s.VectorIndexPublicationPending(t.Context(), source.VectorSpaceID)
	require.NoError(t, err)
	require.False(t, pending)
	_, err = s.db.ExecContext(t.Context(), `UPDATE embedding_vector_sets SET row_count=?,payload_size=? WHERE vector_set_id=?`, source.Members[0].RowCount, source.Members[0].PayloadSize, source.Members[0].VectorSetID)
	require.NoError(t, err)
	pending, err = s.VectorIndexPublicationPending(t.Context(), source.VectorSpaceID)
	require.NoError(t, err)
	require.True(t, pending)
}

func checkVectorIndexCandidateCanBeRestagedAfterCrashedClaimExpires(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
		FencingToken: 1,
		Key: EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID,
			InputKind: record.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	source, err := s.CaptureVectorIndexSource(t.Context(), record.VectorSpace.ID)
	require.NoError(t, err)
	now := time.Date(2026, 8, 26, 15, 0, 0, 0, time.UTC)
	firstClaim, claimed, err := s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID,
		source.ManifestChecksum, "crashed\\worker\x00", now, time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	candidate := vectorIndexGenerationFixture("crash-retry", source, []byte("same-candidate"), now)
	require.NoError(t, s.StageVectorIndexGeneration(t.Context(), firstClaim, candidate, now))
	reclaimed, err := s.ReclaimVectorIndexGenerations(t.Context(), now.Add(30*time.Second))
	require.NoError(t, err)
	require.Zero(t, reclaimed, "a live builder owns its staged candidate")
	_, err = s.LoadVectorIndexGeneration(t.Context(), candidate.ID)
	require.NoError(t, err)

	secondClaim, claimed, err := s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID,
		source.ManifestChecksum, "replacement-worker", now.Add(2*time.Minute), time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	retry := candidate
	retry.BuiltAt = metadataEmbeddingTimeForTest(now.Add(2 * time.Minute))
	require.NoError(t, s.StageVectorIndexGeneration(t.Context(), secondClaim, retry, now.Add(2*time.Minute)))
	stored, err := s.LoadVectorIndexGeneration(t.Context(), candidate.ID)
	require.NoError(t, err)
	assert.Equal(t, candidate.BuiltAt, stored.BuiltAt, "the first complete candidate remains immutable")
}

func TestVectorIndexPayloadDistinguishesMissingFromCorruptAuthority(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	member := VectorIndexMember{EmbeddingSetID: record.ID, VectorSetID: record.VectorSet.ID,
		PayloadBlobHash: record.VectorSet.PayloadBlobHash, PayloadSize: int64(len(record.VectorSet.Payload))}

	layout, err := packstore.NewLayout(filepath.Join(filepath.Dir(s.path), "blobs"), packstore.LayoutOptions{
		Staging: packstore.StagingStoreDirectory, StagingDir: "tmp",
	})
	require.NoError(t, err)
	backend, err := packstore.NewFilesystemBackend(layout, packstore.FilesystemBackendOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	reader := &embeddingRestoreReader{store: s, backend: backend}
	_, err = s.ReadVectorIndexVectorSet(t.Context(), reader, member)
	require.ErrorIs(t, err, ErrVectorSetUnavailable)
	loose, err := packstore.NewLooseStore(layout)
	require.NoError(t, err)
	hash, err := packstore.ParseHash(member.PayloadBlobHash)
	require.NoError(t, err)
	_, err = loose.WriteBytes(t.Context(), record.VectorSet.Payload, packstore.WriteOptions{
		Durability: packstore.AtomicPublication, Dedup: packstore.VerifyFullHash,
		ExpectedHash: hash, ExpectedSize: member.PayloadSize, SizeKnown: true,
	})
	require.NoError(t, err)
	require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		return writeLooseLocationTx(t.Context(), tx, s.primaryStoreID, member.PayloadBlobHash,
			BlobPhysical{Encoding: string(packstore.LooseEncodingRaw), StoredBytes: member.PayloadSize,
				PackEligible: true})
	}))
	require.NoError(t, os.WriteFile(layout.LoosePath(hash), bytes.Repeat([]byte{'x'}, int(member.PayloadSize)), 0o600))

	_, err = s.ReadVectorIndexVectorSet(t.Context(), reader, member)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrVectorSetUnavailable)
}

func vectorIndexGenerationFixture(label string, source VectorIndexSource, data []byte, now time.Time) VectorIndexGenerationRecord {
	return VectorIndexGenerationRecord{ID: hashVectorIndexTest(label), VectorSpaceID: source.VectorSpaceID,
		SourceManifestChecksum: source.ManifestChecksum, IndexManifestChecksum: hashVectorIndexTest(label + "-manifest"),
		Bytes: data, RowCount: 1, BuiltAt: metadataEmbeddingTimeForTest(now)}
}

func hashVectorIndexTest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func metadataEmbeddingTimeForTest(value time.Time) string {
	return value.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func putVectorIndexGenerationForTest(tb testing.TB, s *Store, record VectorIndexGenerationRecord) error {
	tb.Helper()
	return s.withStorageTx(tb.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(tb.Context(), `INSERT INTO vector_index_generations(
			generation_id,vector_space_id,source_manifest_checksum,index_manifest_checksum,
			generation_bytes,byte_size,row_count,built_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, record.ID,
			record.VectorSpaceID, record.SourceManifestChecksum, record.IndexManifestChecksum,
			record.Bytes, len(record.Bytes), record.RowCount, record.BuiltAt); err != nil {
			return err
		}
		_, err := tx.ExecContext(tb.Context(), `INSERT INTO vector_index_heads(
			vector_space_id,generation_id,source_manifest_checksum) VALUES($1,$2,$3)
			ON CONFLICT(vector_space_id) DO UPDATE SET generation_id=excluded.generation_id,
			source_manifest_checksum=excluded.source_manifest_checksum`, record.VectorSpaceID,
			record.ID, record.SourceManifestChecksum)
		return err
	})
}

func vectorIndexGenerationExistsForTest(t *testing.T, s *Store, generationID string) bool {
	t.Helper()
	var present bool
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT EXISTS(
		SELECT 1 FROM vector_index_generations WHERE generation_id=$1)`, generationID).Scan(&present))
	return present
}

func checkVectorIndexChangedMembershipSupersedesLiveBuildClaim(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	first := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), first))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
		FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: versionID, BindingID: first.BindingID, InputKind: first.InputKind},
		SetID: first.ID, VectorSpaceID: first.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	source, err := s.CaptureVectorIndexSource(t.Context(), first.VectorSpace.ID)
	require.NoError(t, err)
	now := time.Now().UTC()
	old, claimed, err := s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID, source.ManifestChecksum, "worker", now, 30*time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	_, claimed, err = s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID, source.ManifestChecksum, "competitor", now, time.Minute)
	require.NoError(t, err)
	require.False(t, claimed)
	secondProfile := embeddingCatalogProfileVariant(t)
	require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		return ensureProcessingProfileTx(t.Context(), tx, secondProfile, s.postgresSchema != "")
	}))
	second := embeddingSetFixture(t.Context(), s, versionID, secondProfile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	second.ID = testSHA256([]byte("second-profile-index-set"))
	second.InputGeneration.ID = testSHA256([]byte("second-profile-index-input"))
	require.NoError(t, s.StageEmbeddingSet(t.Context(), second))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
		FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: versionID, BindingID: second.BindingID, InputKind: second.InputKind},
		SetID: second.ID, VectorSpaceID: second.VectorSpace.ID, ProcessingProfileFingerprint: secondProfile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	updated, err := s.CaptureVectorIndexSource(t.Context(), source.VectorSpaceID)
	require.NoError(t, err)
	next, claimed, err := s.ClaimVectorIndexBuild(t.Context(), updated.VectorSpaceID, updated.ManifestChecksum, "worker", now.Add(time.Second), time.Minute)
	require.NoError(t, err)
	require.True(t, claimed, "new membership must not wait for the old build lease")
	require.Greater(t, next.FencingToken, old.FencingToken)
	require.NoError(t, s.AbandonVectorIndexBuild(t.Context(), old, now.Add(2*time.Second)))
	candidate := vectorIndexGenerationFixture("updated", updated, []byte("new"), now)
	require.NoError(t, s.StageVectorIndexGeneration(t.Context(), next, candidate, now.Add(2*time.Second)))
	require.NoError(t, s.PublishVectorIndexGeneration(t.Context(), next, candidate.ID, now.Add(2*time.Second)))
	afterPublish, claimed, err := s.ClaimVectorIndexBuild(t.Context(), updated.VectorSpaceID, updated.ManifestChecksum, "worker", now.Add(3*time.Second), time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	require.Greater(t, afterPublish.FencingToken, next.FencingToken, "publication must preserve fencing history")
	require.ErrorIs(t, s.StageVectorIndexGeneration(t.Context(), old, vectorIndexGenerationFixture("obsolete", source, []byte("old"), now), now.Add(time.Second)), ErrVectorIndexBuildFenced)
	_, _, err = s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID, source.ManifestChecksum, "outdated-capture", now.Add(2*time.Second), time.Minute)
	require.ErrorIs(t, err, ErrVectorIndexSourceStale)
}

func newPublishedVectorIndexFixture(tb testing.TB) (*Store, EmbeddingSetRecord, VectorIndexSource) {
	tb.Helper()
	return publishedVectorIndexFixture(tb, newTestStore(tb))
}

func publishedVectorIndexFixture(tb testing.TB, catalog *Store) (*Store, EmbeddingSetRecord, VectorIndexSource) {
	tb.Helper()
	s, versionID, profile, _ := seedEmbeddingCatalog(tb, catalog)
	record := embeddingSetFixture(tb.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(tb, s.StageEmbeddingSet(tb.Context(), record))
	require.NoError(tb, s.PublishEmbeddingHead(tb.Context(), EmbeddingHeadRecord{
		FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	source, err := s.CaptureVectorIndexSource(tb.Context(), record.VectorSpace.ID)
	require.NoError(tb, err)
	return s, record, source
}

func TestVectorIndexAcquisitionRejectsTrashedMembership(t *testing.T) {
	t.Parallel()
	s, record, source := newPublishedVectorIndexFixture(t)
	now := time.Now().UTC()
	generation := vectorIndexGenerationFixture("active", source, []byte("index"), now)
	require.NoError(t, putVectorIndexGenerationForTest(t, s, generation))
	_, err := s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "before-trash", now, time.Minute)
	require.NoError(t, err)
	var nodeID int64
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT id FROM nodes WHERE current_version_id=?`, record.ContentVersionID).Scan(&nodeID))
	_, _, err = s.Trash(t.Context(), nodeID, UnconditionalRev)
	require.NoError(t, err)
	_, err = s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "after-trash", now, time.Minute)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestVectorIndexSweepIncludesSpacesAfterLastEmbeddingHeadIsRemoved(t *testing.T) {
	t.Parallel()
	s, _, source := newPublishedVectorIndexFixture(t)
	generation := vectorIndexGenerationFixture("active", source, []byte("index"), time.Now().UTC())
	require.NoError(t, putVectorIndexGenerationForTest(t, s, generation))
	require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM embedding_heads`)
		return err
	}))
	spaces, err := s.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Contains(t, spaces, source.VectorSpaceID)
}

func checkVectorIndexRetirementPreservesReadersUntilLeaseRelease(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, record, source := publishedVectorIndexFixture(t, open(t))
	now := time.Now().UTC()
	generation := vectorIndexGenerationFixture("retiring", source, []byte("index"), now)
	require.NoError(t, putVectorIndexGenerationForTest(t, s, generation))
	lease, err := s.AcquireVectorIndexGeneration(t.Context(), source.VectorSpaceID, "reader", now, time.Minute)
	require.NoError(t, err)
	require.ErrorIs(t, s.RetireEmptyVectorIndexHead(t.Context(), source.VectorSpaceID, now), ErrVectorIndexSourceStale)
	_, err = s.PurgeDerivatives(t.Context(), PurgeRequest{ContentVersionIDs: []string{record.ContentVersionID}})
	require.NoError(t, err)
	require.NoError(t, s.RetireEmptyVectorIndexHead(t.Context(), source.VectorSpaceID, now))
	_, err = s.ActiveVectorIndexGeneration(t.Context(), source.VectorSpaceID)
	require.ErrorIs(t, err, ErrNotFound)
	removed, err := s.ReclaimVectorIndexGenerations(t.Context(), now)
	require.NoError(t, err)
	require.Zero(t, removed)
	require.NoError(t, s.ReleaseVectorIndexGeneration(t.Context(), lease.ID, lease.FencingToken, now))
	removed, err = s.ReclaimVectorIndexGenerations(t.Context(), now)
	require.NoError(t, err)
	require.Equal(t, 1, removed)
}

func TestVectorIndexPayloadClassifiesBackendFailures(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		cause   error
		missing bool
	}{
		{"missing object", fmt.Errorf("remote object: %w", packstore.ErrPhysicalMissing), true},
		{"unavailable store", packstore.ErrStoreUnavailable, false},
		{"fenced store", packstore.ErrStoreFenced, false},
		{"corrupt object", packstore.ErrPhysicalCorrupt, false},
		{"missing and corrupt copies", errors.Join(packstore.ErrPhysicalMissing, packstore.ErrPhysicalCorrupt), false},
		{"missing and unavailable copies", errors.Join(packstore.ErrPhysicalMissing, packstore.ErrStoreUnavailable), false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			s, record, source := newPublishedVectorIndexFixture(t)
			reader := &embeddingRestoreReader{errorHash: record.VectorSet.PayloadBlobHash, readError: testCase.cause}
			_, err := s.ReadVectorIndexVectorSet(t.Context(), reader, source.Members[0])
			if testCase.missing {
				require.ErrorIs(t, err, ErrVectorSetUnavailable)
			} else {
				require.NotErrorIs(t, err, ErrVectorSetUnavailable)
				require.ErrorIs(t, err, testCase.cause)
			}
		})
	}
}

func TestVectorIndexAcquireRejectsHeadReplacedBeforeLease(t *testing.T) {
	t.Parallel()
	s, _, source := newPublishedVectorIndexFixture(t)
	now := time.Now().UTC()
	first := vectorIndexGenerationFixture("first", source, []byte("first"), now)
	second := vectorIndexGenerationFixture("second", source, []byte("second"), now)
	require.NoError(t, putVectorIndexGenerationForTest(t, s, first))
	require.NoError(t, putVectorIndexGenerationForTest(t, s, second))
	reclaimed, err := s.ReclaimVectorIndexGenerations(t.Context(), now)
	require.NoError(t, err)
	require.Equal(t, 1, reclaimed)
	lease := VectorIndexReaderLease{ID: "reader-race", Generation: first, FencingToken: 1, ExpiresAt: now.Add(time.Minute)}
	err = s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		return insertVectorIndexReaderLeaseTx(t.Context(), tx, lease, "reader", s.postgresSchema != "")
	})
	require.ErrorIs(t, err, ErrVectorIndexSourceStale)
	var count int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_index_reader_leases WHERE lease_id=?`, lease.ID).Scan(&count))
	require.Zero(t, count)
}

func checkVectorIndexSourceCaptureMatchesPerMemberRule(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	f := seedImageEmbeddingCatalog(t, open(t), document.EmbeddingInputOriginalFile, document.EmbeddingInputRenditionChunk, document.EmbeddingInputImage)
	image, _ := f.publish(t)
	s := f.s
	var err error
	space := image.VectorSpace.ID
	publish := func(record EmbeddingSetRecord) EmbeddingSetRecord {
		record.VectorSpace.Descriptor = f.request.Descriptor
		require.Equal(t, space, record.VectorSpace.ID)
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
			FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: record.ContentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: record.ProcessingProfileFingerprint, PublishedAt: embeddingCatalogTime,
		}))
		return record
	}
	check := func(name string, want ...string) {
		t.Run(name, func(t *testing.T) {
			got, err := s.CaptureVectorIndexSource(t.Context(), space)
			require.NoError(t, err)
			slices.Sort(want)
			var ids []string
			for _, member := range got.Members {
				ids = append(ids, member.EmbeddingSetID)
			}
			require.Equal(t, want, ids)
		})
	}
	originals := make([]EmbeddingSetRecord, 3)
	for i := range originals {
		sourceHash := hashVectorIndexTest(fmt.Sprintf("source-%d", i))
		if i == 0 {
			sourceHash = catalogSourceHash
		}
		node, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("source-%d.pdf", i), sourceHash, 20, "application/pdf")
		require.NoError(t, err)
		originals[i] = publish(embeddingSetFixture(t.Context(), s, node.CurrentVersionID, f.request.Profile.Fingerprint, document.EmbeddingInputOriginalFile, "required", ""))
		if i == 1 {
			_, _, err = s.Trash(t.Context(), node.ID, UnconditionalRev)
			require.NoError(t, err)
		}
		if i == 2 {
			_, _, err = s.ReplaceContent(t.Context(), node.ID, UnconditionalRev, hashVectorIndexTest("replacement"), 20, "application/pdf")
			require.NoError(t, err)
		}
	}
	check("live original with trashed and replaced heads", image.ID, originals[0].ID)

	build := catalogRenditionBuild(s, f.request.Profile)
	build.EvidenceChecksum = embeddingCatalogEvidence(t).Checksum
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := RenditionAttachmentRecord{ID: hashVectorIndexTest("capture-attachment"), VaultID: s.VaultID(), ContentVersionID: originals[0].ContentVersionID, BuildID: build.ID, Profile: f.request.Profile, AttachedAt: embeddingCatalogTime}
	require.NoError(t, publishRenditionForTest(t, s, attachment, embeddingCatalogTime, hashVectorIndexTest("capture-lexical")))
	chunk := publish(embeddingSetFixture(t.Context(), s, attachment.ContentVersionID, f.request.Profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachment.ID))
	check("current rendition attachment", image.ID, originals[0].ID, chunk.ID)

	photos := make([]EmbeddingSetRecord, 2)
	for i := range photos {
		node, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("source-%d.jpg", i), hashVectorIndexTest(fmt.Sprintf("photo-%d", i)), 20, "image/jpeg")
		require.NoError(t, err)
		photos[i], _ = f.forNode(t, node).publish(t)
		if i == 0 {
			require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
			asset, err := s.PhotoAssetForNode(t.Context(), node.ID)
			require.NoError(t, err)
			_, err = s.SetPhotoAssetHidden(t.Context(), asset.ID, asset.Revision, true)
			require.NoError(t, err)
		} else {
			_, _, err = s.Trash(t.Context(), node.ID, UnconditionalRev)
			require.NoError(t, err)
		}
	}
	check("mixed space with visible hidden and trashed photos", image.ID, originals[0].ID, chunk.ID)
	_, err = s.db.ExecContext(t.Context(), `DELETE FROM rendition_heads WHERE attachment_id=$1`, attachment.ID)
	require.NoError(t, err)
	check("removed rendition head", image.ID, originals[0].ID)
}

func newMixedVectorIndexFixture(t *testing.T) (imageEmbeddingCatalogFixture, EmbeddingSetRecord) {
	t.Helper()
	f := newImageEmbeddingCatalogFixture(t, document.EmbeddingInputOriginalFile, document.EmbeddingInputRenditionChunk, document.EmbeddingInputImage)
	image, _ := f.publish(t)
	return f, image
}

func TestVectorIndexSourceFenceRecapturesAfterMembershipWrites(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"head publish", "head replace", "head delete", "trash", "replace", "rendition publish", "rendition replace", "rendition delete", "photo hidden", "photo excluded", "preview delete", "ready preview", "photo file link", "photo file unlink"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, image := newMixedVectorIndexFixture(t)
			s := f.s
			exec := func(query string, args ...any) {
				t.Helper()
				require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(t.Context(), query, args...)
					return err
				}))
			}
			var version string
			require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE blob_hash=?`, catalogSourceHash).Scan(&version))
			original := embeddingSetFixture(t.Context(), s, version, f.request.Profile.Fingerprint, document.EmbeddingInputOriginalFile, "required", "")
			original.VectorSpace.Descriptor = f.request.Descriptor
			fencingToken := int64(1)
			publish := func(record EmbeddingSetRecord) {
				t.Helper()
				require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
					FencingToken: fencingToken, Key: EmbeddingHeadKey{ContentVersionID: record.ContentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
					SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: record.ProcessingProfileFingerprint, PublishedAt: embeddingCatalogTime,
				}))
			}
			require.NoError(t, s.StageEmbeddingSet(t.Context(), original))
			publish(original)
			target := image
			var attachment RenditionAttachmentRecord
			if name == "rendition publish" || name == "rendition replace" || name == "rendition delete" {
				build := catalogRenditionBuild(s, f.request.Profile)
				build.EvidenceChecksum = embeddingCatalogEvidence(t).Checksum
				require.NoError(t, s.StageRenditionBuild(t.Context(), build))
				attachment = RenditionAttachmentRecord{ID: hashVectorIndexTest("fence-attachment"), VaultID: s.VaultID(), ContentVersionID: version, BuildID: build.ID, Profile: f.request.Profile, AttachedAt: embeddingCatalogTime}
				require.NoError(t, publishRenditionForTest(t, s, attachment, embeddingCatalogTime, hashVectorIndexTest("fence-lexical")))
				target = embeddingSetFixture(t.Context(), s, version, f.request.Profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachment.ID)
				target.VectorSpace.Descriptor = f.request.Descriptor
				require.NoError(t, s.StageEmbeddingSet(t.Context(), target))
				publish(target)
			}
			if name == "head replace" {
				target = original
			}
			content, err := s.ContentVersionByID(t.Context(), target.ContentVersionID)
			require.NoError(t, err)
			asset, err := s.PhotoAssetForNode(t.Context(), f.node.ID)
			require.NoError(t, err)
			var preview VisualPreviewGeneration
			switch name {
			case "head publish":
				exec(`DELETE FROM embedding_heads WHERE embedding_set_id=?`, target.ID)
			case "rendition publish":
				exec(`DELETE FROM rendition_heads WHERE attachment_id=?`, attachment.ID)
			case "ready preview":
				fingerprints, err := document.CurrentPhotoQualityFingerprints()
				require.NoError(t, err)
				require.NoError(t, s.withReadTx(t.Context(), func(tx *sql.Tx) error {
					var err error
					preview, err = visualPreviewGenerationByRecipeTx(t.Context(), tx, target.ContentVersionID, fingerprints.GridRecipe)
					return err
				}))
				exec(`DELETE FROM visual_preview_generations WHERE content_version_id=?`, target.ContentVersionID)
			case "photo file link":
				asset, err = s.DetachPhotoFile(t.Context(), asset.ID, asset.Revision, *asset.DisplayFileID, PhotoDetachOptions{})
				require.NoError(t, err)
			}
			before, err := s.CaptureVectorIndexSource(t.Context(), image.VectorSpace.ID)
			require.NoError(t, err)
			require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, before.VectorSpaceID))
			switch name {
			case "head publish":
				publish(target)
			case "head replace":
				replacement := original
				replacement.ID = hashVectorIndexTest("replacement-set")
				replacement.InputGeneration.ID = hashVectorIndexTest("replacement-generation")
				require.NoError(t, s.StageEmbeddingSet(t.Context(), replacement))
				fencingToken++
				publish(replacement)
			case "head delete":
				exec(`DELETE FROM embedding_heads WHERE embedding_set_id=?`, target.ID)
			case "photo file unlink":
				exec(`DELETE FROM photo_files WHERE file_id=?`, asset.DisplayFileID)
			case "trash":
				_, _, err = s.Trash(t.Context(), content.NodeID, UnconditionalRev)
			case "replace":
				_, _, err = s.ReplaceContent(t.Context(), content.NodeID, UnconditionalRev, hashVectorIndexTest("fence-replacement"), 20, "image/jpeg")
			case "rendition publish":
				err = publishRenditionForTest(t, s, attachment, embeddingCatalogTime, hashVectorIndexTest("fence-lexical"))
			case "rendition replace":
				build := catalogRenditionBuild(s, f.request.Profile)
				build.ID = hashVectorIndexTest("replacement-rendition-build")
				build.EvidenceChecksum = embeddingCatalogEvidence(t).Checksum
				require.NoError(t, s.StageRenditionBuild(t.Context(), build))
				attachment.ID = hashVectorIndexTest("replacement-rendition-attachment")
				attachment.BuildID = build.ID
				err = publishRenditionForTest(t, s, attachment, embeddingCatalogTime, hashVectorIndexTest("replacement-lexical"))
			case "rendition delete":
				exec(`DELETE FROM rendition_heads WHERE attachment_id=?`, attachment.ID)
			case "photo hidden":
				require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
				_, err = s.SetPhotoAssetHidden(t.Context(), asset.ID, asset.Revision, true)
			case "photo excluded":
				_, err = s.SetPhotoAssetExcluded(t.Context(), asset.ID, asset.Revision, true)
			case "preview delete":
				exec(`DELETE FROM visual_preview_generations WHERE content_version_id=?`, target.ContentVersionID)
			case "ready preview":
				_, err = s.PublishVisualPreview(t.Context(), target.ContentVersionID, preview.CanonicalResult, &BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 9})
			case "photo file link":
				_, err = s.AttachPhotoFile(t.Context(), asset.ID, asset.Revision, f.node.ID, PhotoRoleImage, nil)
			}
			require.NoError(t, err)
			after, err := s.CaptureVectorIndexSource(t.Context(), before.VectorSpaceID)
			require.NoError(t, err)
			require.NotEqual(t, before.ManifestChecksum, after.ManifestChecksum)
			require.Equal(t, after.ManifestChecksum, memoVectorSourceChecksum(t, s, before.VectorSpaceID))
		})
	}
}

// memoVectorSourceChecksum exercises the same snapshot path as search checkpoints.
func memoVectorSourceChecksum(t *testing.T, s *Store, space string) string {
	t.Helper()
	var checksum string
	require.NoError(t, s.withReadTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		checksum, err = s.vectorIndexSourceChecksumTx(t.Context(), tx, space)
		return err
	}))
	return checksum
}

func countVectorSourceCaptures(t *testing.T, s *Store) *atomic.Int64 {
	t.Helper()
	var captures atomic.Int64
	release := make(chan struct{})
	close(release)
	readDB := s.db
	s.db = sql.OpenDB(photoSearchBeginConnector{db: readDB, start: func() {}, release: release, query: func(query string) {
		if strings.Contains(query, "JOIN embedding_vector_sets") {
			captures.Add(1)
		}
	}})
	t.Cleanup(func() {
		require.NoError(t, s.db.Close())
		require.NoError(t, readDB.Close())
	})
	return &captures
}

func TestVectorIndexSourceMemoSurvivesUnrelatedWrites(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	image, _ := f.publish(t)
	s := f.s
	source, err := s.CaptureVectorIndexSource(t.Context(), image.VectorSpace.ID)
	require.NoError(t, err)
	require.NoError(t, putVectorIndexGenerationForTest(t, s, vectorIndexGenerationFixture("memo", source, []byte("index"), time.Now().UTC())))
	captures := countVectorSourceCaptures(t, s)
	require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
	require.EqualValues(t, 1, captures.Load())
	var version string
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE blob_hash=?`, catalogSourceHash).Scan(&version))
	profile := embeddingCatalogProfile(t)
	other := embeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NotEqual(t, source.VectorSpaceID, other.VectorSpace.ID)
	asset, err := s.PhotoAssetForNode(t.Context(), f.node.ID)
	require.NoError(t, err)
	for _, name := range []string{"other space", "unembedded photo", "identical publication", "same display"} {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "other space":
				require.NoError(t, s.StageEmbeddingSet(t.Context(), other))
				require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
					FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: other.ContentVersionID, BindingID: other.BindingID, InputKind: other.InputKind},
					SetID: other.ID, VectorSpaceID: other.VectorSpace.ID, ProcessingProfileFingerprint: other.ProcessingProfileFingerprint, PublishedAt: embeddingCatalogTime,
				}))
			case "unembedded photo":
				_, err := s.CreateFile(t.Context(), s.RootID(), "unembedded.jpg", hashVectorIndexTest("unembedded-photo"), 20, "image/jpeg")
				require.NoError(t, err)
			case "identical publication":
				require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
					FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: image.ContentVersionID, BindingID: image.BindingID, InputKind: image.InputKind},
					SetID: image.ID, VectorSpaceID: image.VectorSpace.ID, ProcessingProfileFingerprint: image.ProcessingProfileFingerprint, PublishedAt: embeddingCatalogTime,
				}))
			case "same display":
				_, err := s.SetPhotoDisplay(t.Context(), asset.ID, asset.Revision, asset.DisplayFileID)
				require.NoError(t, err)
			}
			require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
			require.EqualValues(t, 1, captures.Load(), "unchanged membership must reuse the memo")
		})
	}
	t.Run("unrelated preview", func(t *testing.T) {
		recipe, err := document.BuiltInVisualPreviewRecipe("large")
		require.NoError(t, err)
		canonical := readyVisualPreviewWithRecipe(t, f.node.BlobHash, hashVectorIndexTest("large-preview"), 9, recipe)
		preview, err := s.PublishVisualPreviewGeneration(t.Context(), image.ContentVersionID, canonical, &BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 9})
		require.NoError(t, err)
		require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
		require.EqualValues(t, 1, captures.Load(), "an unrelated preview must reuse the memo")
		after, err := s.CaptureVectorIndexSource(t.Context(), source.VectorSpaceID)
		require.NoError(t, err)
		require.Equal(t, source.ManifestChecksum, after.ManifestChecksum)
		before := captures.Load()
		_, err = s.db.ExecContext(t.Context(), `DELETE FROM visual_preview_generations WHERE generation_id=?`, preview.GenerationID)
		require.NoError(t, err)
		require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
		require.Equal(t, before, captures.Load(), "deleting an unrelated preview must reuse the memo")
	})
	t.Run("unrelated rendition", func(t *testing.T) {
		require.NoError(t, s.StageEmbeddingSet(t.Context(), other))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
			FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: other.ContentVersionID, BindingID: other.BindingID, InputKind: other.InputKind},
			SetID: other.ID, VectorSpaceID: other.VectorSpace.ID, ProcessingProfileFingerprint: other.ProcessingProfileFingerprint, PublishedAt: embeddingCatalogTime,
		}))
		before, err := s.CaptureVectorIndexSource(t.Context(), other.VectorSpace.ID)
		require.NoError(t, err)
		require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, other.VectorSpace.ID))
		captured := captures.Load()
		build := catalogRenditionBuild(s, profile)
		build.ID = hashVectorIndexTest("unrelated-rendition-build")
		build.EvidenceChecksum = embeddingCatalogEvidence(t).Checksum
		require.NoError(t, s.StageRenditionBuild(t.Context(), build))
		attachment := RenditionAttachmentRecord{ID: hashVectorIndexTest("unrelated-attachment"), VaultID: s.VaultID(), ContentVersionID: version, BuildID: build.ID, Profile: profile, AttachedAt: embeddingCatalogTime}
		require.NoError(t, publishRenditionForTest(t, s, attachment, embeddingCatalogTime, hashVectorIndexTest("unrelated-lexical")))
		require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, other.VectorSpace.ID))
		require.Equal(t, captured, captures.Load(), "original-file embeddings must ignore rendition publication")
		after, err := s.CaptureVectorIndexSource(t.Context(), other.VectorSpace.ID)
		require.NoError(t, err)
		require.Equal(t, before.ManifestChecksum, after.ManifestChecksum)
		captured = captures.Load()
		_, err = s.db.ExecContext(t.Context(), `DELETE FROM rendition_heads WHERE attachment_id=?`, attachment.ID)
		require.NoError(t, err)
		require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, other.VectorSpace.ID))
		require.Equal(t, captured, captures.Load(), "original-file embeddings must ignore rendition deletion")
		require.NoError(t, publishRenditionForTest(t, s, attachment, embeddingCatalogTime, hashVectorIndexTest("unrelated-lexical-republication")))
		require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, other.VectorSpace.ID))
		require.Equal(t, captured, captures.Load(), "original-file embeddings must ignore rendition insertion")
	})
	t.Run("original photo metadata", func(t *testing.T) {
		original := embeddingSetFixture(t.Context(), s, image.ContentVersionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "required", "")
		require.NoError(t, s.StageEmbeddingSet(t.Context(), original))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
			FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: original.ContentVersionID, BindingID: original.BindingID, InputKind: original.InputKind},
			SetID: original.ID, VectorSpaceID: original.VectorSpace.ID, ProcessingProfileFingerprint: original.ProcessingProfileFingerprint, PublishedAt: embeddingCatalogTime,
		}))
		before, err := s.CaptureVectorIndexSource(t.Context(), original.VectorSpace.ID)
		require.NoError(t, err)
		require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, original.VectorSpace.ID))
		for _, query := range []string{
			`UPDATE photo_assets SET hidden_at='2026-08-22T09:00:00Z' WHERE asset_id=?`,
			`UPDATE photo_assets SET excluded_at='2026-08-22T09:00:00Z' WHERE asset_id=?`,
			`DELETE FROM photo_files WHERE asset_id=?`,
		} {
			captured := captures.Load()
			_, err := s.db.ExecContext(t.Context(), query, asset.ID)
			require.NoError(t, err)
			require.Equal(t, before.ManifestChecksum, memoVectorSourceChecksum(t, s, original.VectorSpace.ID))
			require.Equal(t, captured, captures.Load(), "original-file embeddings must ignore photo metadata")
			after, err := s.CaptureVectorIndexSource(t.Context(), original.VectorSpace.ID)
			require.NoError(t, err)
			require.Equal(t, before.ManifestChecksum, after.ManifestChecksum)
		}
	})
}

func TestVectorIndexSourceMemoRestart(t *testing.T) {
	t.Parallel()
	s, _, source := newPublishedVectorIndexFixture(t)
	require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
	reopened, err := Open(t.Context(), s.path, s.driver)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	captures := countVectorSourceCaptures(t, reopened)
	require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, reopened, source.VectorSpaceID))
	require.EqualValues(t, 1, captures.Load(), "a new Store starts with an empty memo")
	require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, reopened, source.VectorSpaceID))
	require.EqualValues(t, 1, captures.Load())
}

func TestVectorIndexSourceMemoKeepsNewerSnapshot(t *testing.T) {
	t.Parallel()
	f, image := newMixedVectorIndexFixture(t)
	s := f.s
	var version string
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE blob_hash=?`, catalogSourceHash).Scan(&version))
	record := embeddingSetFixture(t.Context(), s, version, f.request.Profile.Fingerprint, document.EmbeddingInputOriginalFile, "required", "")
	record.VectorSpace.Descriptor = f.request.Descriptor
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), EmbeddingHeadRecord{
		FencingToken: 1, Key: EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: record.ProcessingProfileFingerprint, PublishedAt: embeddingCatalogTime,
	}))
	before, err := s.CaptureVectorIndexSource(t.Context(), image.VectorSpace.ID)
	require.NoError(t, err)
	require.NoError(t, s.withReadTx(t.Context(), func(tx *sql.Tx) error {
		// Pin the old snapshot before the membership write and newer search.
		old, err := s.captureVectorIndexSourceTx(t.Context(), tx, image.VectorSpace.ID)
		require.NoError(t, err)
		require.Equal(t, before.ManifestChecksum, old.ManifestChecksum)
		_, _, err = s.Trash(t.Context(), f.node.ID, UnconditionalRev)
		require.NoError(t, err)
		after := memoVectorSourceChecksum(t, s, image.VectorSpace.ID)
		require.NotEqual(t, before.ManifestChecksum, after)
		checksum, err := s.vectorIndexSourceChecksumTx(t.Context(), tx, image.VectorSpace.ID)
		require.NoError(t, err)
		require.Equal(t, before.ManifestChecksum, checksum)
		captures := countVectorSourceCaptures(t, s)
		require.Equal(t, after, memoVectorSourceChecksum(t, s, image.VectorSpace.ID))
		require.Zero(t, captures.Load(), "an older snapshot must not replace the newer memo")
		return nil
	}))
}
