package processingstore_test

import (
	"bytes"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
)

func TestRenditionPublicationRevokesStaleChunkEmbeddingHead(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	chunk := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	direct := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	for _, record := range []processingstore.EmbeddingSetRecord{chunk, direct} {
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
			FencingToken: 1,
			Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
			ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
		}))
	}
	failure := processingstore.EmbeddingFailureRecord{
		ContentVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint,
		BindingID: chunk.BindingID, InputKind: chunk.InputKind, AttachmentID: attachmentID,
		FencingToken: 2, FailureCode: processingstore.EmbeddingFailureProviderUnavailable, FailedAt: storetest.EmbeddingCatalogTime,
	}
	unbound := failure
	unbound.AttachmentID = ""
	require.ErrorContains(t, s.RecordEmbeddingFailure(t.Context(), unbound), "attachment ID")
	require.NoError(t, s.RecordEmbeddingFailure(t.Context(), failure))
	directFailure := failure
	directFailure.BindingID, directFailure.InputKind = direct.BindingID, direct.InputKind
	require.ErrorContains(t, s.RecordEmbeddingFailure(t.Context(), directFailure), "must not name an attachment")
	directFailure.AttachmentID = ""
	require.NoError(t, s.RecordEmbeddingFailure(t.Context(), directFailure))
	build := storetest.CatalogRenditionBuild(s, profile)
	build.ID = storetest.TestSHA256([]byte("replacement-embedding-build"))
	build.CapturedArtifactPolicy = jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"provider_markdown"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
	build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	replacement := processingstore.RenditionAttachmentRecord{
		ID: storetest.TestSHA256([]byte("replacement-embedding-attachment")), VaultID: s.VaultID(), ContentVersionID: versionID,
		BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
	}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, replacement, storetest.EmbeddingCatalogTime,
		storetest.TestSHA256([]byte("replacement-embedding-lexical-generation"))))

	var headID string
	err := s.DB.QueryRowContext(t.Context(), `SELECT embedding_set_id FROM embedding_heads WHERE embedding_set_id=?`, chunk.ID).Scan(&headID)
	require.ErrorIs(t, err, sql.ErrNoRows)
	assert.Equal(t, direct.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, direct.BindingID, direct.InputKind))
	var failures int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_failures WHERE binding_id=?`, chunk.BindingID).Scan(&failures))
	assert.Zero(t, failures, "replacing the rendition clears its previous failure status")
	failure.FencingToken = 3
	require.ErrorContains(t, s.RecordEmbeddingFailure(t.Context(), failure), "attachment is not current")
	require.NoError(t, s.RecordEmbeddingFailure(t.Context(), directFailure), "original-file failure status is unchanged")
	currentFailure := failure
	currentFailure.AttachmentID = replacement.ID
	require.NoError(t, s.RecordEmbeddingFailure(t.Context(), currentFailure))
	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.EmbeddingSets, 1)
	assert.Equal(t, chunk.ID, plan.EmbeddingSets[0].SetID)

	// Retaining the old set is valid, but restoring its revoked head is not.
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	restored := storetest.RestoreMetadata(t, exported.Bytes())
	require.NoError(t, restored.RecordEmbeddingFailure(t.Context(), currentFailure))
	require.ErrorContains(t, restored.RecordEmbeddingFailure(t.Context(), failure), "attachment is not current")
	staleFailure := storetest.MutateFirstProcessingMetadataRecord(t, exported.Bytes(), processingstore.MetadataEmbeddingFailureType,
		func(fields map[string]jsontext.Value) { fields["attachment_id"] = jsonStringForTest(t, attachmentID) })
	rejectedFailure := storetest.New(t)
	require.ErrorContains(t, rejectedFailure.ImportMetadata(t.Context(), bytes.NewReader(staleFailure)), "attachment is not current")
	staleHead, err := json.Marshal(processingstore.MetadataEmbeddingHead{
		FencingToken: 1,
		Type:         processingstore.MetadataEmbeddingHeadType, ContentVersionID: versionID, BindingID: chunk.BindingID,
		InputKind: chunk.InputKind, SetID: chunk.ID, VectorSpaceID: chunk.VectorSpace.ID,
		ProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	})
	require.NoError(t, err)
	exported.Write(staleHead)
	exported.WriteByte('\n')
	rejected := storetest.New(t)
	require.ErrorContains(t, rejected.ImportMetadata(t.Context(), &exported), "attachment is not current")
}

func TestEmbeddingPublicationRejectsOlderWorker(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	older := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	newer := storetest.CloneEmbeddingSetRecord(older)
	newer.ID = storetest.TestSHA256([]byte("newer-worker-set"))
	newer.InputGeneration.ID = storetest.TestSHA256([]byte("newer-worker-generation"))
	for _, set := range []processingstore.EmbeddingSetRecord{older, newer} {
		require.NoError(t, s.StageEmbeddingSet(t.Context(), set))
	}
	head := processingstore.EmbeddingHeadRecord{
		FencingToken: 2,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: newer.BindingID, InputKind: newer.InputKind},
		SetID:        newer.ID, VectorSpaceID: newer.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint,
		PublishedAt: storetest.EmbeddingCatalogTime,
	}
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), head))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), head), "an exact retry is idempotent")
	stale := head
	stale.SetID, stale.FencingToken = older.ID, 1
	stale.PublishedAt = corestore.NowRFC3339()
	require.ErrorContains(t, s.PublishEmbeddingHead(t.Context(), stale), "fencing token")
	assert.Equal(t, newer.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, head.Key.BindingID, head.Key.InputKind))
	stale.FencingToken = head.FencingToken
	require.ErrorContains(t, s.PublishEmbeddingHead(t.Context(), stale), "fencing token", "one token cannot name two sets")

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), &exported))
	stale.FencingToken = 1
	require.ErrorContains(t, restored.PublishEmbeddingHead(t.Context(), stale), "fencing token")
	stale.FencingToken = 3
	require.NoError(t, restored.PublishEmbeddingHead(t.Context(), stale))
}

func TestEmbeddingFailureRejectsOlderWorkerAfterPublication(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	set := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), set))
	failure := processingstore.EmbeddingFailureRecord{
		FencingToken:     1,
		ContentVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint,
		BindingID: set.BindingID, InputKind: set.InputKind,
		FailureCode: processingstore.EmbeddingFailureProviderUnavailable, FailedAt: storetest.EmbeddingCatalogTime,
	}
	unfenced := failure
	unfenced.FencingToken = 0
	require.ErrorContains(t, s.RecordEmbeddingFailure(t.Context(), unfenced), "fencing token")
	require.NoError(t, s.RecordEmbeddingFailure(t.Context(), failure))
	head := processingstore.EmbeddingHeadRecord{
		FencingToken: 2,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: set.BindingID, InputKind: set.InputKind},
		SetID:        set.ID, VectorSpaceID: set.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint,
		PublishedAt: storetest.EmbeddingCatalogTime,
	}
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), head))
	failure.FailedAt = corestore.NowRFC3339()
	require.ErrorContains(t, s.RecordEmbeddingFailure(t.Context(), failure), "fencing token")
	var failures int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_failures`).Scan(&failures))
	assert.Zero(t, failures, "a late failure must not replace a newer successful outcome")
	assert.Equal(t, set.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, set.BindingID, set.InputKind))
	failure.FencingToken = head.FencingToken
	require.ErrorContains(t, s.RecordEmbeddingFailure(t.Context(), failure), "fencing token")
	failure.FencingToken = 3
	require.NoError(t, s.RecordEmbeddingFailure(t.Context(), failure), "a later attempt may fail without revoking the last good head")
	require.NoError(t, s.RecordEmbeddingFailure(t.Context(), failure), "an exact failure retry is idempotent")

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	require.NoError(t, restored.RecordEmbeddingFailure(t.Context(), failure))
	failure.FailureCode = processingstore.EmbeddingFailureInputRejected
	require.ErrorContains(t, restored.RecordEmbeddingFailure(t.Context(), failure), "fencing token", "a token cannot name two outcomes")
	failure.FencingToken = 1
	require.ErrorContains(t, restored.RecordEmbeddingFailure(t.Context(), failure), "fencing token")
	require.ErrorContains(t, restored.PublishEmbeddingHead(t.Context(), head), "fencing token", "an old success must not clear a newer failure")
	head.FencingToken = 4
	require.NoError(t, restored.PublishEmbeddingHead(t.Context(), head))
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_failures`).Scan(&failures))
	assert.Zero(t, failures)

	// Import must enforce the same ordering as live failure writes.
	stale := storetest.MutateFirstProcessingMetadataRecord(t, exported, processingstore.MetadataEmbeddingFailureType,
		func(fields map[string]jsontext.Value) { fields["fencing_token"] = jsontext.Value(`1`) })
	rejected := storetest.New(t)
	require.ErrorContains(t, rejected.ImportMetadata(t.Context(), bytes.NewReader(stale)), "fencing token")
}

func TestEmbeddingRestoreRetainsHeadsForNonLiveVersions(t *testing.T) {
	t.Parallel()
	for _, mutation := range []string{"trash", "replace"} {
		t.Run(mutation, func(t *testing.T) {
			s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
			chunk := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
			require.NoError(t, s.StageEmbeddingSet(t.Context(), chunk))
			require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
				Key:   processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: chunk.BindingID, InputKind: chunk.InputKind},
				SetID: chunk.ID, VectorSpaceID: chunk.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint,
				PublishedAt: storetest.EmbeddingCatalogTime, FencingToken: 1,
			}))
			var nodeID, revision int64
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, versionID).Scan(&nodeID, &revision))
			if mutation == "trash" {
				storetest.MustTrash(t, s, nodeID, revision)
			} else {
				hash := storetest.TestSHA256([]byte("replacement document"))
				require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
					return s.EnsureBlobTx(t.Context(), tx, hash, 20)
				}))
				storetest.MustReplace(t, s, nodeID, revision, hash, 20, "application/pdf")
			}
			var exported bytes.Buffer
			require.NoError(t, s.ExportMetadata(t.Context(), &exported))
			restored := storetest.New(t)
			require.NoError(t, restored.ImportMetadata(t.Context(), &exported))
			assert.Equal(t, chunk.ID, embeddingHeadSetIDForTest(t, restored, versionID,
				profile.Fingerprint, chunk.BindingID, chunk.InputKind))
		})
	}
}

func TestEmbeddingPurgeRejectsStalePublication(t *testing.T) {
	t.Parallel()
	for _, retained := range []bool{false, true} {
		name := "deleted"
		if retained {
			name = "retained by lease"
		}
		t.Run(name, func(t *testing.T) {
			s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
			record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
			require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
			head := processingstore.EmbeddingHeadRecord{
				FencingToken: 1,
				Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
				SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
				ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
			}
			require.NoError(t, s.PublishEmbeddingHead(t.Context(), head))
			if retained {
				require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), processingstore.CurrentRenditionRoot{
					ID: "purged-embedding-reader", Kind: processingstore.RenditionRootReaderLease,
					TargetKind: processingstore.RenditionRootEmbeddingSet, TargetID: record.ID, FencingToken: 1,
					RecordedAt: storetest.EmbeddingCatalogTime, ExpiresAt: "2099-08-25T10:00:00.000000000Z",
				}))
				storetest.SeedInitialAuditAuthority(t, s, s.RootID())
			}
			_, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{versionID}})
			require.NoError(t, err)
			require.ErrorContains(t, s.StageEmbeddingSet(t.Context(), record), "purge")
			require.Error(t, s.PublishEmbeddingHead(t.Context(), head))
			replacement := storetest.CloneEmbeddingSetRecord(record)
			replacement.ID = storetest.TestSHA256([]byte("authorized-embedding-replacement"))
			replacement.InputGeneration.ID = storetest.TestSHA256([]byte("replacement-original-input-generation"))
			require.ErrorContains(t, s.StageEmbeddingSet(t.Context(), replacement), "purge",
				"a different set ID must not evade the binding's purge")

			var exported bytes.Buffer
			require.NoError(t, s.ExportMetadata(t.Context(), &exported))
			restored := storetest.New(t)
			require.NoError(t, restored.ImportMetadata(t.Context(), &exported))
			require.ErrorContains(t, restored.StageEmbeddingSet(t.Context(), record), "purge")
			require.Error(t, restored.PublishEmbeddingHead(t.Context(), head))

			require.NoError(t, restored.AuthorizeEmbeddingRebuild(t.Context(), processingstore.EmbeddingRebuildAuthorization{
				Key: head.Key, ProcessingProfileFingerprint: profile.Fingerprint,
				SetID: replacement.ID, AuthorizedAt: corestore.NowRFC3339(),
			}))
			require.ErrorContains(t, restored.StageEmbeddingSet(t.Context(), record), "purge",
				"authorizing the replacement must not authorize stale work")
			require.NoError(t, restored.StageEmbeddingSet(t.Context(), replacement))
			head.SetID = replacement.ID
			require.NoError(t, restored.PublishEmbeddingHead(t.Context(), head))
			assert.Equal(t, replacement.ID, embeddingHeadSetIDForTest(t, restored, versionID,
				profile.Fingerprint, head.Key.BindingID, head.Key.InputKind))
			require.NoError(t, restored.ValidateMetadata(t.Context()))
			_, err = restored.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{versionID}})
			require.NoError(t, err)
			require.ErrorContains(t, restored.StageEmbeddingSet(t.Context(), replacement), "purge",
				"a later purge must revoke the earlier rebuild authorization")
		})
	}
}

func checkEmbeddingAttachmentPurgeLeavesDirectBindingPublishable(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, open(t))
	chunk := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	direct := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	for _, record := range []processingstore.EmbeddingSetRecord{chunk, direct} {
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	}
	_, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{AttachmentIDs: []string{attachmentID}})
	require.NoError(t, err)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), direct))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: direct.BindingID, InputKind: direct.InputKind},
		SetID:        direct.ID, VectorSpaceID: direct.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	assert.Equal(t, direct.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, direct.BindingID, direct.InputKind))
}

func checkEmbeddingPurgeFencesWorkBeforeStaging(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, all := range []bool{false, true} {
		name := "version"
		if all {
			name = "all"
		}
		t.Run(name, func(t *testing.T) {
			s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
			record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
			request := processingstore.PurgeRequest{ContentVersionIDs: []string{versionID}}
			if all {
				request = processingstore.PurgeRequest{All: true}
			}
			_, err := s.PurgeDerivatives(t.Context(), request)
			require.NoError(t, err)
			require.ErrorContains(t, s.StageEmbeddingSet(t.Context(), record), "purge")
		})
	}
}

func checkEmbeddingPurgeFencesUnstagedChunkBindings(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, selector := range []string{"attachment", "build"} {
		t.Run(selector, func(t *testing.T) {
			s, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, open(t))
			var buildID string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, attachmentID).Scan(&buildID))
			request := processingstore.PurgeRequest{AttachmentIDs: []string{attachmentID}}
			if selector == "build" {
				request = processingstore.PurgeRequest{BuildIDs: []string{buildID}}
			}
			_, err := s.PurgeDerivatives(t.Context(), request)
			require.NoError(t, err)
			// An unstaged binding must have a durable fence that an explicit
			// rebuild can supersede, even after its attachment has been removed.
			require.NoError(t, s.AuthorizeEmbeddingRebuild(t.Context(), processingstore.EmbeddingRebuildAuthorization{
				Key:                          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "chunk", InputKind: document.EmbeddingInputRenditionChunk},
				ProcessingProfileFingerprint: profile.Fingerprint, SetID: storetest.TestSHA256([]byte("unstaged-rebuild-set")),
				AuthorizedAt: corestore.NowRFC3339(),
			}))
		})
	}
}

func checkEmbeddingHistoricalRenditionPurgePreservesCurrentBinding(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, selector := range []string{"attachment", "build"} {
		t.Run(selector, func(t *testing.T) {
			s, versionID, profile, oldAttachmentID := storetest.SeedEmbeddingCatalog(t, open(t))
			var oldBuildID string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, oldAttachmentID).Scan(&oldBuildID))
			build := storetest.CatalogRenditionBuild(s, profile)
			build.ID = storetest.TestSHA256([]byte("replacement-embedding-build"))
			build.EvidenceChecksum = storetest.EmbeddingCatalogEvidence(t).Checksum
			build.CapturedArtifactPolicy = jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"provider_markdown"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
			build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)
			require.NoError(t, s.StageRenditionBuild(t.Context(), build))
			replacement := processingstore.RenditionAttachmentRecord{
				ID: storetest.TestSHA256([]byte("replacement-embedding-attachment")), VaultID: s.VaultID(), ContentVersionID: versionID,
				BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
			}
			require.NoError(t, storetest.PublishRenditionForTest(t, s, replacement, storetest.EmbeddingCatalogTime,
				storetest.TestSHA256([]byte("replacement-embedding-lexical-generation"))))
			set := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", replacement.ID)
			require.NoError(t, s.StageEmbeddingSet(t.Context(), set))
			head := processingstore.EmbeddingHeadRecord{
				Key:   processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: set.BindingID, InputKind: set.InputKind},
				SetID: set.ID, VectorSpaceID: set.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint,
				PublishedAt: storetest.EmbeddingCatalogTime, FencingToken: 1,
			}
			require.NoError(t, s.PublishEmbeddingHead(t.Context(), head))
			failure := processingstore.EmbeddingFailureRecord{
				ContentVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint,
				BindingID: set.BindingID, InputKind: set.InputKind, AttachmentID: replacement.ID,
				FencingToken: 2, FailureCode: processingstore.EmbeddingFailureProviderUnavailable, FailedAt: storetest.EmbeddingCatalogTime,
			}
			require.NoError(t, s.RecordEmbeddingFailure(t.Context(), failure))
			request := processingstore.PurgeRequest{AttachmentIDs: []string{oldAttachmentID}}
			if selector == "build" {
				request = processingstore.PurgeRequest{BuildIDs: []string{oldBuildID}}
			}
			_, err := s.PurgeDerivatives(t.Context(), request)
			require.NoError(t, err)
			var oldAttachments, failures int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_attachments WHERE attachment_id=$1`, oldAttachmentID).Scan(&oldAttachments))
			assert.Zero(t, oldAttachments, "the selected historical rendition is purged")
			assert.Equal(t, set.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, set.BindingID, set.InputKind))
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_failures WHERE attachment_id=$1`, replacement.ID).Scan(&failures))
			assert.Equal(t, 1, failures, "purging history must preserve current failure status")
			require.NoError(t, s.RecordEmbeddingFailure(t.Context(), failure))
			require.NoError(t, s.StageEmbeddingSet(t.Context(), set))
			head.FencingToken = 3
			require.NoError(t, s.PublishEmbeddingHead(t.Context(), head))
		})
	}
}

func checkEmbeddingHistoricalPurgeRemovesPendingChunkJobs(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, selector := range []string{"attachment", "build"} {
		for _, state := range []string{"queued", "running"} {
			t.Run(selector+"/"+state, func(t *testing.T) {
				s, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, open(t))
				var buildID string
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, attachmentID).Scan(&buildID))
				record, err := processingstore.NormalizeEmbeddingSetRecord(storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
					document.EmbeddingInputRenditionChunk, "chunk", attachmentID))
				require.NoError(t, err)
				binding := storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")
				consent := grantEmbeddingConsent(t, s, profile, binding, "operator:purge-test")
				job, err := s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{
					ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
					Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent,
				})
				require.NoError(t, err)
				at := time.Now().UTC()
				var claim processingstore.EmbeddingJobClaim
				var work processingstore.EmbeddingJobWork
				if state == "running" {
					var found bool
					claim, work, found, err = s.ClaimEmbeddingWork(t.Context(), job.ID, "purge-worker", at, time.Minute,
						[]string{record.VectorSpace.Descriptor.Fingerprint})
					require.NoError(t, err)
					require.True(t, found)
					require.NoError(t, s.ValidateEmbeddingWork(t.Context(), claim, work, at))
				}

				build := storetest.CatalogRenditionBuild(s, profile)
				build.ID = storetest.TestSHA256([]byte("pending-purge-replacement-build"))
				build.EvidenceChecksum = storetest.EmbeddingCatalogEvidence(t).Checksum
				build.CapturedArtifactPolicy = jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"provider_markdown"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
				build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)
				require.NoError(t, s.StageRenditionBuild(t.Context(), build))
				replacement := processingstore.RenditionAttachmentRecord{
					ID: storetest.TestSHA256([]byte("pending-purge-replacement-attachment")), VaultID: s.VaultID(),
					ContentVersionID: versionID, BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
				}
				require.NoError(t, storetest.PublishRenditionForTest(t, s, replacement, storetest.EmbeddingCatalogTime,
					storetest.TestSHA256([]byte("pending-purge-replacement-lexical"))))
				current, err := processingstore.NormalizeEmbeddingSetRecord(storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
					document.EmbeddingInputRenditionChunk, "chunk", replacement.ID))
				require.NoError(t, err)
				replacementJob, err := s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{
					ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
					Descriptor: current.VectorSpace.Descriptor, InputGeneration: current.InputGeneration, Authorization: consent,
				})
				require.NoError(t, err)

				// Neither job has staged a set; purge must select their input generations directly.
				request := processingstore.PurgeRequest{AttachmentIDs: []string{attachmentID}}
				if selector == "build" {
					request = processingstore.PurgeRequest{BuildIDs: []string{buildID}}
				}
				report, err := s.PurgeDerivatives(t.Context(), request)
				require.NoError(t, err)
				assert.Equal(t, 1, report.RemovedEmbeddingInputGenerations)
				_, err = s.EmbeddingJobByID(t.Context(), job.ID)
				require.ErrorIs(t, err, corestore.ErrNotFound)
				var generations, roots int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
					(SELECT COUNT(*) FROM embedding_input_generations WHERE generation_id=$1),
					(SELECT COUNT(*) FROM current_rendition_roots WHERE root_id=$2)`,
					record.InputGeneration.ID, job.ID).Scan(&generations, &roots))
				assert.Zero(t, generations)
				assert.Zero(t, roots)
				if state == "running" {
					require.ErrorIs(t, s.ValidateEmbeddingWork(t.Context(), claim, work, at), processingstore.ErrEmbeddingJobFenced)
				}
				currentClaim, currentWork, found, err := s.ClaimEmbeddingWork(t.Context(), replacementJob.ID,
					"replacement-worker", time.Now().UTC(), time.Minute, []string{current.VectorSpace.Descriptor.Fingerprint})
				require.NoError(t, err)
				require.True(t, found, "replacement job survives the historical purge")
				require.NoError(t, s.ValidateEmbeddingWork(t.Context(), currentClaim, currentWork, time.Now().UTC()))
			})
		}
	}
}

func TestEmbeddingScopedPurgeClearsAndFencesFailures(t *testing.T) {
	t.Parallel()
	for _, selector := range []string{"attachment", "build", "version", "all"} {
		t.Run(selector, func(t *testing.T) {
			s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
			var buildID string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=?`, attachmentID).Scan(&buildID))
			chunk := processingstore.EmbeddingFailureRecord{
				FencingToken:     1,
				ContentVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint,
				BindingID: "chunk", InputKind: document.EmbeddingInputRenditionChunk, AttachmentID: attachmentID,
				FailureCode: processingstore.EmbeddingFailureProviderUnavailable, FailedAt: storetest.EmbeddingCatalogTime,
			}
			direct := chunk
			direct.AttachmentID = ""
			direct.BindingID, direct.InputKind = "optional", document.EmbeddingInputOriginalFile
			for _, failure := range []processingstore.EmbeddingFailureRecord{chunk, direct} {
				require.NoError(t, s.RecordEmbeddingFailure(t.Context(), failure))
			}
			requests := map[string]processingstore.PurgeRequest{
				"attachment": {AttachmentIDs: []string{attachmentID}},
				"build":      {BuildIDs: []string{buildID}},
				"version":    {ContentVersionIDs: []string{versionID}},
				"all":        {All: true},
			}
			// A failed attempt need not have staged a set. Its attachment/profile
			// scope must still be cleared and fenced by the purge.
			_, err := s.PurgeDerivatives(t.Context(), requests[selector])
			require.NoError(t, err)
			var chunkFailures int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_failures
				WHERE content_version_id=? AND profile_fingerprint=? AND binding_id='chunk'`,
				versionID, profile.Fingerprint).Scan(&chunkFailures))
			assert.Zero(t, chunkFailures)
			require.ErrorContains(t, s.RecordEmbeddingFailure(t.Context(), chunk), "purge suppression")
			var directFailures int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_failures
				WHERE content_version_id=? AND profile_fingerprint=? AND binding_id='optional'`,
				versionID, profile.Fingerprint).Scan(&directFailures))
			if selector == "attachment" || selector == "build" {
				assert.Equal(t, 1, directFailures, "scoped rendition purge must leave original-file failures alone")
				require.NoError(t, s.RecordEmbeddingFailure(t.Context(), direct))
			} else {
				assert.Zero(t, directFailures)
				require.ErrorContains(t, s.RecordEmbeddingFailure(t.Context(), direct), "purge suppression")
			}
			var exported bytes.Buffer
			require.NoError(t, s.ExportMetadata(t.Context(), &exported))
			restored := storetest.New(t)
			require.NoError(t, restored.ImportMetadata(t.Context(), &exported))
			require.ErrorContains(t, restored.RecordEmbeddingFailure(t.Context(), chunk), "purge suppression")
			require.NoError(t, restored.AuthorizeEmbeddingRebuild(t.Context(), processingstore.EmbeddingRebuildAuthorization{
				Key:                          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: chunk.BindingID, InputKind: chunk.InputKind},
				ProcessingProfileFingerprint: profile.Fingerprint, SetID: storetest.TestSHA256([]byte("failure-rebuild-set")),
				AuthorizedAt: corestore.NowRFC3339(),
			}))
			chunk.FailedAt = corestore.NowRFC3339()
			require.ErrorContains(t, restored.RecordEmbeddingFailure(t.Context(), chunk), "attachment is not current",
				"rebuild authorization does not make a purged rendition current again")
		})
	}
}

func TestEmbeddingWritesRequirePhysicalBlobAuthority(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"stage", "publish"} {
		for _, missing := range []string{"source", "vectors", "generation", "evidence"} {
			t.Run(operation+"/"+missing, func(t *testing.T) {
				s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
				record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
				if operation == "publish" {
					require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
				}
				var exported bytes.Buffer
				require.NoError(t, s.ExportMetadata(t.Context(), &exported))
				restored := storetest.New(t)
				require.NoError(t, restored.ImportMetadata(t.Context(), &exported))
				blobs := map[string]string{"source": storetest.CatalogSourceHash, "vectors": record.VectorSet.PayloadBlobHash,
					"generation": record.InputGeneration.GenerationBlobHash, "evidence": storetest.TestSHA256(record.InputGeneration.EvidenceJSON)}
				var size int64
				require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT size FROM blobs WHERE hash=?`, blobs[missing]).Scan(&size))
				hash, err := packstore.ParseHash(blobs[missing])
				require.NoError(t, err)
				packID := pack.NewPackID()
				catalog := store.NewPackCatalog(restored)
				require.NoError(t, catalog.RecordPack(t.Context(), packstore.PackRecord{
					PackID: packID, EntryCount: 1, StoredBytes: size + pack.MinEntryOffset,
					CreatedAt: time.Now().UTC(),
				}, []packstore.Adoption{{Entry: packstore.IndexEntry{
					Hash: hash, PackID: packID, Offset: pack.MinEntryOffset, StoredLen: size, RawLen: size,
				}}}))
				require.NoError(t, catalog.DeleteIndexEntry(t.Context(), hash))
				_, err = restored.PhysicalContent(t.Context(), blobs[missing])
				require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
				write := func() error {
					if operation == "stage" {
						return restored.StageEmbeddingSet(t.Context(), record)
					}
					return restored.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
						FencingToken: 1,
						Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
						SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
						ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
					})
				}
				require.ErrorIs(t, write(), corestore.ErrPhysicalAuthorityMissing)
				_, err = restored.RepairBlobAuthority(t.Context(), blobs[missing], size, corestore.BlobPhysical{Encoding: "raw", StoredBytes: size})
				require.NoError(t, err)
				require.NoError(t, write())
			})
		}
	}
}
