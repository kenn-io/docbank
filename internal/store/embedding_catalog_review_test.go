package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
)

func checkEmbeddingCatalogHeadsAndFailuresAreProfileScoped(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, firstProfile, _ := seedEmbeddingCatalog(t, open(t))
	secondProfile := embeddingCatalogProfileVariant(t)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(t.Context(), tx, secondProfile, s.PostgresSchema != "")
	}))

	first := embeddingSetFixture(t.Context(), s, versionID, firstProfile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	second := embeddingSetFixture(t.Context(), s, versionID, secondProfile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	second.ID = testSHA256([]byte("second-profile-embedding-set"))
	second.InputGeneration.ID = testSHA256([]byte("second-profile-input-generation"))
	require.NoError(t, s.StageEmbeddingSet(t.Context(), first))
	require.NoError(t, s.StageEmbeddingSet(t.Context(), second))
	for _, item := range []struct {
		profile processingstore.ProcessingProfileRecord
		set     processingstore.EmbeddingSetRecord
	}{
		{profile: firstProfile, set: first},
		{profile: secondProfile, set: second},
	} {
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
			FencingToken: 1,
			Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "optional",
				InputKind: document.EmbeddingInputOriginalFile},
			SetID: item.set.ID, VectorSpaceID: item.set.VectorSpace.ID,
			ProcessingProfileFingerprint: item.profile.Fingerprint, PublishedAt: embeddingCatalogTime,
		}))
		require.NoError(t, s.RecordEmbeddingFailure(t.Context(), processingstore.EmbeddingFailureRecord{
			FencingToken:     1,
			ContentVersionID: versionID, ProcessingProfileFingerprint: item.profile.Fingerprint,
			BindingID: "required", InputKind: document.EmbeddingInputOriginalFile,
			FailureCode: processingstore.EmbeddingFailureProviderUnavailable, FailedAt: embeddingCatalogTime,
		}))
	}

	var heads, failures int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM embedding_heads WHERE content_version_id=$1),
		(SELECT COUNT(*) FROM embedding_failures WHERE content_version_id=$2)`,
		versionID, versionID).Scan(&heads, &failures))
	assert.Equal(t, 2, heads)
	assert.Equal(t, 2, failures)
}

func TestEmbeddingCatalogVocabularyIsValidatedOutsideSQLite(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name, dropTrigger, before, mutation, want string
	}{
		{
			name: "vector-space contract", dropTrigger: "embedding_vector_spaces_immutable_update",
			mutation: `UPDATE embedding_vector_spaces SET contract_version='embedding-vector-space/v999'`,
			want:     "vector-space contract version is unsupported",
		},
		{
			name: "vector-set contract", dropTrigger: "embedding_vector_sets_immutable_update",
			mutation: `UPDATE embedding_vector_sets SET contract_version='vector-set/v2'`,
			want:     "vector-set contract version is unsupported",
		},
		{
			name: "set input kind", dropTrigger: "embedding_sets_immutable_update",
			before:   `DELETE FROM embedding_heads`,
			mutation: `UPDATE embedding_sets SET input_kind='future_input'`,
			want:     "embedding input kind",
		},
		{
			name:     "head input kind",
			mutation: `UPDATE embedding_heads SET input_kind='future_input'`,
			want:     "embedding input kind",
		},
		{
			name:     "failure input kind",
			mutation: `UPDATE embedding_failures SET input_kind='future_input'`,
			want:     "embedding input kind",
		},
		{
			name:     "failure code",
			mutation: `UPDATE embedding_failures SET failure_code='future_failure'`,
			want:     "provider-neutral vocabulary",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
			record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
				document.EmbeddingInputOriginalFile, "optional", "")
			require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
			require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
				FencingToken: 1,
				Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID,
					InputKind: record.InputKind},
				SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
				ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
			}))
			require.NoError(t, s.RecordEmbeddingFailure(t.Context(), processingstore.EmbeddingFailureRecord{
				FencingToken:     1,
				ContentVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint,
				BindingID: "required", InputKind: document.EmbeddingInputOriginalFile,
				FailureCode: processingstore.EmbeddingFailureProviderUnavailable, FailedAt: embeddingCatalogTime,
			}))
			if testCase.dropTrigger != "" {
				mustExec(t, s.DB, `DROP TRIGGER `+testCase.dropTrigger)
			}
			if testCase.before != "" {
				mustExec(t, s.DB, testCase.before)
			}
			mustExec(t, s.DB, testCase.mutation)
			require.ErrorContains(t, s.ValidateMetadata(t.Context()), testCase.want)
		})
	}
}

func TestEmbeddingCatalogMetadataRejectsFailureOutsideProfile(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name, bindingID string
		inputKind       processingstore.EmbeddingInputKind
		want            string
	}{
		{name: "missing binding", bindingID: "missing", inputKind: document.EmbeddingInputOriginalFile,
			want: "processing profile binding"},
		{name: "wrong input kind", bindingID: "chunk", inputKind: document.EmbeddingInputOriginalFile,
			want: "does not match processing profile binding kind"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
			require.NoError(t, s.RecordEmbeddingFailure(t.Context(), processingstore.EmbeddingFailureRecord{
				FencingToken:     1,
				ContentVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint,
				BindingID: "required", InputKind: document.EmbeddingInputOriginalFile,
				FailureCode: processingstore.EmbeddingFailureProviderUnavailable, FailedAt: embeddingCatalogTime,
			}))
			mustExec(t, s.DB, `UPDATE embedding_failures SET binding_id=?,input_kind=?`,
				testCase.bindingID, testCase.inputKind)
			require.ErrorContains(t, s.ValidateMetadata(t.Context()), testCase.want)
		})
	}
}

func TestEmbeddingCatalogPolicyLimitsAreValidatedOutsideSQLite(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name, table, mutation, want string
		args                        []any
	}{
		{
			name: "descriptor bytes", table: "embedding_vector_spaces",
			mutation: `UPDATE embedding_vector_spaces SET descriptor_json=?`,
			args:     []any{strings.Repeat("x", (64<<10)+1)}, want: "descriptor JSON exceeds bounds",
		},
		{
			name: "projected text", table: "embedding_vector_spaces",
			mutation: `UPDATE embedding_vector_spaces SET provider_descriptor=?`,
			args:     []any{strings.Repeat("x", processingstore.MaxEmbeddingCatalogIDBytes+1)}, want: "provider descriptor",
		},
		{
			name: "dimensions", table: "embedding_vector_spaces",
			mutation: `UPDATE embedding_vector_spaces SET dimensions=?`,
			args:     []any{processingstore.MaxEmbeddingDimensions + 1}, want: "dimensions are invalid",
		},
		{
			name: "payload bytes", table: "embedding_vector_sets",
			mutation: `UPDATE embedding_vector_sets SET payload_size=?`,
			args:     []any{(64 << 20) + 1}, want: "payload size is invalid",
		},
		{
			name: "row count", table: "embedding_vector_sets",
			mutation: `UPDATE embedding_vector_sets SET row_count=?`,
			args:     []any{processingstore.MaxEmbeddingCatalogRows + 1}, want: "count or head authority is corrupt",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
			record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
				document.EmbeddingInputOriginalFile, "optional", "")
			require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
			mustExec(t, s.DB, `DROP TRIGGER embedding_`+strings.TrimPrefix(testCase.table, "embedding_")+`_immutable_update`)
			mustExec(t, s.DB, testCase.mutation, testCase.args...)
			require.ErrorContains(t, s.ValidateMetadata(t.Context()), testCase.want)
		})
	}
}

func TestEmbeddingCatalogVersionPruneRetainsPinnedArtifactsUntilGC(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	roots := []processingstore.CurrentRenditionRoot{
		{ID: "pruned-generation-reader", Kind: processingstore.RenditionRootReaderLease,
			TargetKind: processingstore.RenditionRootEmbeddingGeneration, TargetID: record.InputGeneration.ID,
			FencingToken: 1, RecordedAt: embeddingCatalogTime, ExpiresAt: "2099-08-25T10:00:00.000000000Z"},
		{ID: "pruned-vector-backup", Kind: processingstore.RenditionRootBackupPin,
			TargetKind: processingstore.RenditionRootEmbeddingVectorSet, TargetID: record.VectorSet.ID,
			FencingToken: 1, RecordedAt: embeddingCatalogTime},
	}
	for _, root := range roots {
		require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), root))
	}

	var nodeID, revision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`,
		versionID).Scan(&nodeID, &revision))
	replacementHash := fakeHash("pinned-authority-prune-replacement")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, replacementHash, 24)
	}))
	updated, _ := mustReplace(t, s, nodeID, revision, replacementHash, 24, "application/pdf")
	_, err := s.PruneContentVersions(t.Context(), nodeID, updated.Revision,
		VersionPruneSelector{VersionIDs: []string{versionID}}, true)
	require.NoError(t, err)

	var versionAndSet, artifacts, activeRoots int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM content_versions WHERE version_id=?) +
		(SELECT COUNT(*) FROM embedding_sets WHERE embedding_set_id=?),
		(SELECT COUNT(*) FROM embedding_input_generations WHERE generation_id=?) +
		(SELECT COUNT(*) FROM embedding_vector_sets WHERE vector_set_id=?),
		(SELECT COUNT(*) FROM current_rendition_roots WHERE root_id IN (?,?) AND active=1)`,
		versionID, record.ID, record.InputGeneration.ID, record.VectorSet.ID,
		roots[0].ID, roots[1].ID).Scan(&versionAndSet, &artifacts, &activeRoots))
	assert.Zero(t, versionAndSet)
	assert.Equal(t, 2, artifacts)
	assert.Equal(t, 2, activeRoots)

	for _, root := range roots {
		released, releaseErr := s.ReleaseCurrentRenditionRoot(t.Context(), root.ID, root.FencingToken)
		require.NoError(t, releaseErr)
		require.True(t, released)
	}
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM embedding_input_generations WHERE generation_id=?) +
		(SELECT COUNT(*) FROM embedding_vector_sets WHERE vector_set_id=?)`,
		record.InputGeneration.ID, record.VectorSet.ID).Scan(&artifacts))
	assert.Zero(t, artifacts)
}

func TestEmbeddingCatalogRejectsCorruptStoredRows(t *testing.T) {
	t.Parallel()
	for _, damage := range []string{"manifest", "input count"} {
		t.Run(damage, func(t *testing.T) {
			t.Parallel()
			s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
			record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
				document.EmbeddingInputOriginalFile, "optional", "")
			require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
			if damage == "input count" {
				require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(t.Context(), `DROP TRIGGER embedding_input_generations_immutable_update`); err != nil {
						return err
					}
					_, err := tx.ExecContext(t.Context(), `UPDATE embedding_input_generations SET input_count=input_count+1 WHERE generation_id=$1`, record.InputGeneration.ID)
					return err
				}))
				err := s.WithReadTx(t.Context(), func(tx *sql.Tx) error {
					_, err := processingstore.LoadInputGenerationTx(t.Context(), tx, record.InputGeneration.ID)
					return err
				})
				require.EqualError(t, err, "embedding input generation count is corrupt")
				return
			}
			require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(t.Context(), `DELETE FROM embedding_sets WHERE embedding_set_id=?`, record.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(t.Context(), `DROP TRIGGER embedding_vector_rows_immutable_update`); err != nil {
					return err
				}
				_, err := tx.ExecContext(t.Context(), `UPDATE embedding_vector_rows SET checksum=? WHERE vector_set_id=?`,
					fakeHash("corrupt-stored-vector-row"), record.VectorSet.ID)
				return err
			}))

			require.ErrorContains(t, s.ValidateMetadata(t.Context()), "manifest")
		})
	}
}

func embeddingCatalogProfileVariant(t *testing.T) processingstore.ProcessingProfileRecord {
	t.Helper()
	base := embeddingCatalogProfile(t)
	var profile document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(base.CanonicalProfile, &profile))
	profile.Retrieval.VectorLimit++
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(t, err)
	return processingstore.ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: canonical,
		RenditionRequestFingerprint:    fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary,
	}
}
