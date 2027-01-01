package processingstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestProcessingCoverageGroupsKeepOneSnapshot(t *testing.T) {
	t.Parallel()
	s, version, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	record := storetest.EmbeddingSetFixture(ctx, s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(ctx, record))
	require.NoError(t, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime, FencingToken: 1}))
	scope := processingstore.ProcessingCoverageScope{ContentVersionIDs: []string{version}, ProcessingProfileFingerprint: profile.Fingerprint, Bindings: []processingstore.ProcessingCoverageBinding{{BindingID: "optional"}}}
	ready := make(chan struct{})
	close(ready)
	queries := 0
	var purgeErr error
	// Purge after the first scope finishes and before the second reads.
	reader := store.New(&corestore.Core{DB: sql.OpenDB(storetest.PhotoSearchBeginConnector{Db: s.DB, Start: func() {}, Release: ready, Query: func(_ context.Context, query string) {
		if strings.Contains(query, "SELECT COALESCE(h.attachment_id,'')") {
			queries++
			if queries == 2 {
				_, purgeErr = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
			}
		}
	}}), PostgresSchema: s.PostgresSchema})
	t.Cleanup(func() { require.NoError(t, reader.DB.Close()) })
	groups, err := reader.ProcessingCoverageGroups(ctx, []processingstore.ProcessingCoverageScope{scope, scope})
	require.NoError(t, purgeErr)
	require.NoError(t, err)
	require.Equal(t, 2, queries)
	require.Len(t, groups, 2)
	require.Equal(t, groups[0], groups[1])
	require.Equal(t, 1, groups[0].Embeddings[0].Complete)
	current, err := s.ProcessingCoverage(ctx, scope)
	require.NoError(t, err)
	require.Zero(t, current.Embeddings[0].Complete)
}

func TestProcessingCoverageLargeFenceKeepsStatesDisjoint(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	const total = 16
	s.SetMaxSearchSourceFenceIDsForTest(total)
	ids := []string{versionID}
	for i := 1; i < total-1; i++ {
		node := storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("coverage-%04d.pdf", i), storetest.CatalogSourceHash, 20, "application/pdf")
		ids = append(ids, node.CurrentVersionID)
	}
	ids = append(ids, "00000000-0000-4000-8000-000000000001")
	for _, id := range ids[:2] {
		record := storetest.EmbeddingSetFixture(t.Context(), s, id, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
			FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: id, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID,
			ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
		}))
	}
	chunk := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), chunk))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: chunk.BindingID, InputKind: chunk.InputKind},
		SetID: chunk.ID, VectorSpaceID: chunk.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	for _, id := range []string{ids[0], ids[2]} {
		storetest.MustEnqueueEmbedding(t, s, storetest.EmbeddingJobTestRequest(t, s, id, profile, "coverage-rebuild-"+id))
	}
	coverage, err := s.ProcessingCoverage(t.Context(), processingstore.ProcessingCoverageScope{
		ContentVersionIDs: ids, ProcessingProfileFingerprint: profile.Fingerprint,
		Bindings: []processingstore.ProcessingCoverageBinding{{BindingID: "optional"}, {BindingID: "chunk"}},
	})
	require.NoError(t, err)
	assert.Equal(t, processingstore.ProcessingClassCoverage{Name: "rendition", State: "partial", Total: total,
		Complete: 1, Stale: 1, Unavailable: total - 2}, coverage.Renditions)
	require.Len(t, coverage.Embeddings, 2)
	assert.Equal(t, processingstore.ProcessingClassCoverage{Name: "optional", State: "rebuilding", Total: total,
		Complete: 1, Stale: 1, Unavailable: total - 4, Rebuilding: 2, PreviousGenerationServing: 1}, coverage.Embeddings[0])
	assert.Equal(t, processingstore.ProcessingClassCoverage{Name: "chunk", State: "partial", Total: total,
		Complete: 1, Stale: 1, Unavailable: total - 2}, coverage.Embeddings[1])
}

func checkProcessingCoverageReportsRebuildWhilePreviousGenerationServes(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	oldBuild, _ := storetest.PublishCatalogHead(t, s, versions[0], profile, storetest.TestSHA256([]byte("coverage-old-generation")))

	policy := []byte(storetest.CatalogCapturedPolicy)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	request.CapturedArtifactPolicy = policy
	job, waiter := storetest.QueueRendition(t, s, request)

	coverage, err := s.ProcessingCoverage(t.Context(), processingstore.ProcessingCoverageScope{
		ContentVersionIDs: []string{versions[0]}, ProcessingProfileFingerprint: profile.Fingerprint,
	})
	require.NoError(t, err)
	assert.Equal(t, "rebuilding", coverage.Renditions.State)
	assert.Equal(t, 1, coverage.Renditions.Rebuilding)
	assert.Equal(t, 1, coverage.Renditions.PreviousGenerationServing)
	assert.Zero(t, coverage.Renditions.Complete)

	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:coverage")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	newBuild := storetest.CloneCatalogBuild(oldBuild)
	newBuild.ID = job.ID
	newBuild.CapturedArtifactPolicy = policy
	newBuild.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(policy)
	require.NoError(t, s.StageRenditionJobBuild(t.Context(), claim, newBuild, now.Add(2*time.Second)))
	_, err = s.StageRenditionJobGeneration(t.Context(), claim,
		storetest.TestSHA256([]byte("coverage-new-generation")), now.Add(3*time.Second))
	require.NoError(t, err)
	_, err = s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
	require.NoError(t, err)

	coverage, err = s.ProcessingCoverage(t.Context(), processingstore.ProcessingCoverageScope{
		ContentVersionIDs: []string{versions[0]}, ProcessingProfileFingerprint: profile.Fingerprint,
	})
	require.NoError(t, err)
	assert.Equal(t, "complete", coverage.Renditions.State)
	assert.Equal(t, 1, coverage.Renditions.Complete)
	assert.Zero(t, coverage.Renditions.Rebuilding)
	assert.Zero(t, coverage.Renditions.PreviousGenerationServing)
}

func checkProcessingCoverageEmbeddingReplacementKeepsServingHead(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	old := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), old))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: old.BindingID, InputKind: old.InputKind},
		SetID:        old.ID, VectorSpaceID: old.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "coverage-replacement")
	job := storetest.MustEnqueueEmbedding(t, s, request)
	scope := processingstore.ProcessingCoverageScope{ContentVersionIDs: []string{versionID},
		ProcessingProfileFingerprint: profile.Fingerprint,
		Bindings:                     []processingstore.ProcessingCoverageBinding{{BindingID: "optional"}}}
	coverage, err := s.ProcessingCoverage(t.Context(), scope)
	require.NoError(t, err)
	require.Len(t, coverage.Embeddings, 1)
	assert.Equal(t, "rebuilding", coverage.Embeddings[0].State)
	assert.Equal(t, 1, coverage.Embeddings[0].Rebuilding)
	assert.Equal(t, 1, coverage.Embeddings[0].PreviousGenerationServing)
	assert.Zero(t, coverage.Embeddings[0].Complete)

	at := time.Now().UTC()
	claim, work, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "coverage-worker", at,
		time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureInputRejected,
		processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at.Add(time.Second)))
	coverage, err = s.ProcessingCoverage(t.Context(), scope)
	require.NoError(t, err)
	assert.Equal(t, "complete", coverage.Embeddings[0].State)
	assert.Equal(t, 1, coverage.Embeddings[0].Complete)
	assert.Zero(t, coverage.Embeddings[0].Rebuilding)
	assert.Zero(t, coverage.Embeddings[0].PreviousGenerationServing)

	version := storetest.MustVersion(t, s, versionID)
	node := storetest.MustNode(t, s, version.NodeID)
	storetest.MustTrash(t, s, node.ID, node.Revision)
	coverage, err = s.ProcessingCoverage(t.Context(), scope)
	require.NoError(t, err)
	assert.Equal(t, "stale", coverage.Renditions.State)
	assert.Equal(t, "stale", coverage.Embeddings[0].State)
	assert.Equal(t, 1, coverage.Embeddings[0].Stale)
}

func TestProcessingCoverageChunkRequiresCurrentEvidence(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	chunk := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), chunk))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: chunk.BindingID, InputKind: chunk.InputKind},
		SetID:        chunk.ID, VectorSpaceID: chunk.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	scope := processingstore.ProcessingCoverageScope{ContentVersionIDs: []string{versionID},
		ProcessingProfileFingerprint: profile.Fingerprint,
		Bindings:                     []processingstore.ProcessingCoverageBinding{{BindingID: "chunk"}}}
	coverage, err := s.ProcessingCoverage(t.Context(), scope)
	require.NoError(t, err)
	require.Equal(t, "complete", coverage.Embeddings[0].State)
	storetest.MustExec(t, s.DB, `DROP TRIGGER rendition_builds_immutable_update`)
	storetest.MustExec(t, s.DB, `UPDATE rendition_builds SET evidence_checksum=? WHERE build_id=(
		SELECT build_id FROM rendition_attachments WHERE attachment_id=?)`, storetest.TestSHA256([]byte("changed-evidence")), attachmentID)
	coverage, err = s.ProcessingCoverage(t.Context(), scope)
	require.NoError(t, err)
	assert.Equal(t, "unavailable", coverage.Embeddings[0].State)
	assert.Equal(t, 1, coverage.Embeddings[0].Unavailable)
	assert.Zero(t, coverage.Embeddings[0].Complete)
}

func checkProcessingCoverageSharedBuildKeepsVersionStates(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	for i, version := range versions {
		require.NoError(t, storetest.PublishRenditionForTest(t, s, processingstore.RenditionAttachmentRecord{
			ID: fmt.Sprintf("%064x", i+1), VaultID: s.VaultID(), ContentVersionID: version,
			BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
		}, corestore.NowRFC3339(), storetest.FakeHash("c1")))
	}
	missing := storetest.MustFile(t, s, s.RootID(), "unprocessed.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	storetest.GrantRenditionJobConsent(t, s, request)
	storetest.MustEnqueueRendition(t, s, request)
	scope := processingstore.ProcessingCoverageScope{
		ContentVersionIDs:            append(versions, missing.CurrentVersionID, "00000000-0000-4000-8000-000000000001"),
		ProcessingProfileFingerprint: profile.Fingerprint,
	}
	coverage, err := s.ProcessingCoverage(t.Context(), scope)
	require.NoError(t, err)
	assert.Equal(t, processingstore.ProcessingClassCoverage{Name: "rendition", State: "rebuilding", Total: 4,
		Complete: 1, Rebuilding: 1, PreviousGenerationServing: 1, Unavailable: 1, Stale: 1}, coverage.Renditions)

	version := storetest.MustVersion(t, s, versions[1])
	node := storetest.MustNode(t, s, version.NodeID)
	storetest.MustTrash(t, s, node.ID, node.Revision)
	coverage, err = s.ProcessingCoverage(t.Context(), scope)
	require.NoError(t, err)
	assert.Equal(t, processingstore.ProcessingClassCoverage{Name: "rendition", State: "rebuilding", Total: 4,
		Rebuilding: 1, PreviousGenerationServing: 1, Unavailable: 1, Stale: 2}, coverage.Renditions)
}

func TestProcessingCoverageValidatesEachBuildAndSnapshot(t *testing.T) {
	t.Parallel()
	for _, corruptBuild := range []string{storetest.CatalogBuildID, storetest.CatalogBuildReplacement} {
		t.Run(corruptBuild, func(t *testing.T) {
			s, versions := storetest.NewRenditionCatalogFixture(t)
			profile := storetest.CatalogProcessingProfile(t, false)
			for _, id := range []string{storetest.CatalogBuildID, storetest.CatalogBuildReplacement} {
				build := storetest.CatalogRenditionBuild(s, profile)
				build.ID = id
				require.NoError(t, s.StageRenditionBuild(t.Context(), build))
			}
			for i, id := range []string{storetest.CatalogBuildID, storetest.CatalogBuildReplacement} {
				require.NoError(t, storetest.PublishRenditionForTest(t, s, processingstore.RenditionAttachmentRecord{
					ID: fmt.Sprintf("%064x", i+1), VaultID: s.VaultID(), ContentVersionID: versions[i],
					BuildID: id, Profile: profile, AttachedAt: corestore.NowRFC3339(),
				}, corestore.NowRFC3339(), storetest.FakeHash("c1")))
			}
			scope := processingstore.ProcessingCoverageScope{ContentVersionIDs: versions, ProcessingProfileFingerprint: profile.Fingerprint}
			coverage, err := s.ProcessingCoverage(t.Context(), scope)
			require.NoError(t, err)
			assert.Equal(t, 2, coverage.Renditions.Complete)
			// Deliberately corrupt retained text after a successful read. Coverage
			// must still validate every distinct build in the new snapshot.
			storetest.MustExec(t, s.DB, `DROP TRIGGER rendition_lexical_segments_immutable_update`)
			storetest.MustExec(t, s.DB, `UPDATE rendition_lexical_segments SET char_end=999 WHERE build_id=?`, corruptBuild)
			_, err = s.ProcessingCoverage(t.Context(), scope)
			require.ErrorContains(t, err, "rendition lexical segment 0 is invalid")
		})
	}
}

func TestProcessingCoverageQueuedEmbedding(t *testing.T) {
	t.Parallel()
	f := storetest.NewImageEmbeddingCatalogFixture(t)
	_, err := f.S.EnqueueEmbeddingJob(t.Context(), f.Request)
	require.NoError(t, err)
	coverage, err := f.S.ProcessingCoverage(t.Context(), processingstore.ProcessingCoverageScope{ContentVersionIDs: []string{f.Node.CurrentVersionID}, ProcessingProfileFingerprint: f.Request.Profile.Fingerprint, Bindings: []processingstore.ProcessingCoverageBinding{{BindingID: f.Request.BindingID}}})
	require.NoError(t, err)
	require.Len(t, coverage.Embeddings, 1)
	assert.Equal(t, "rebuilding", coverage.Embeddings[0].State)
	assert.Equal(t, 1, coverage.Embeddings[0].Rebuilding)
	assert.Zero(t, coverage.Embeddings[0].Unavailable)
}
