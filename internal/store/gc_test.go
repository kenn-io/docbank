package store_test

import (
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/pack"
)

func TestLifecycleMetadataRoundTripPreservesDurableRootsAndZeroSegmentMembership(t *testing.T) {
	t.Parallel()
	// Mutations caught: omitting durable retention/audit roots from JSONL loses
	// live authority on restore; rebuilding membership from FTS alone loses a
	// valid zero-segment build; exporting ephemeral roots resurrects unsafe pins.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	build.LexicalSegments = nil
	build.Units = nil
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generationID := storetest.FakeHash("8d")
	generation, err := s.StageLexicalGeneration(ctx, generationID)
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-23T11:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: "2026-08-23T11:01:00.000000000Z",
	}, generationID))

	for _, root := range []processingstore.CurrentRenditionRoot{
		{ID: "durable-retention", Kind: processingstore.RenditionRootRetention, TargetKind: processingstore.RenditionRootBuild,
			TargetID: build.ID, FencingToken: 3, RecordedAt: "2026-08-23T11:02:00.000000000Z"},
		{ID: "durable-audit", Kind: processingstore.RenditionRootAudit, TargetKind: processingstore.RenditionRootLexicalGeneration,
			TargetID: generationID, FencingToken: 4, RecordedAt: "2026-08-23T11:03:00.000000000Z"},
		{ID: "ephemeral-worker", Kind: processingstore.RenditionRootWorkerLease, TargetKind: processingstore.RenditionRootBuild,
			TargetID: build.ID, FencingToken: 5, RecordedAt: "2026-08-23T11:04:00.000000000Z",
			ExpiresAt: "2099-08-23T11:05:00.000000000Z"},
		{ID: "operational-backup", Kind: processingstore.RenditionRootBackupPin,
			TargetKind: processingstore.RenditionRootLexicalGeneration, TargetID: generationID,
			FencingToken: 6, RecordedAt: "2026-08-23T11:06:00.000000000Z"},
	} {
		require.NoError(t, s.PutCurrentRenditionRoot(ctx, root))
	}
	exported := storetest.ExportMetadata(t, s)
	assert.Contains(t, string(exported), `"root_id":"durable-retention"`)
	assert.Contains(t, string(exported), `"root_id":"durable-audit"`)
	assert.NotContains(t, string(exported), "ephemeral-worker")
	assert.NotContains(t, string(exported), "operational-backup")

	restored := storetest.RestoreMetadata(t, exported)
	require.NoError(t, restored.RebuildRenditionLexicalProjection(ctx))
	rebuilt, err := restored.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, rebuilt.BuildCount)
	assert.Equal(t, generation.ManifestDigest, rebuilt.ManifestDigest)
	var rootedGeneration string
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT target_id FROM current_rendition_roots
		WHERE root_id='durable-audit' AND active=1`).Scan(&rootedGeneration))
	assert.Equal(t, generationID, rootedGeneration)

	var membership int
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM rendition_lexical_generation_builds
		WHERE generation_id=? AND build_id=?`, rebuilt.ID, build.ID).Scan(&membership))
	assert.Equal(t, 1, membership)
	var durable, unsafe int
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM current_rendition_roots
		WHERE root_kind IN ('retention','audit')`).Scan(&durable))
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM current_rendition_roots
		WHERE root_kind NOT IN ('retention','audit')`).Scan(&unsafe))
	assert.Equal(t, 2, durable)
	assert.Zero(t, unsafe)
	require.NoError(t, restored.ValidateMetadata(ctx))
	roundTrip := storetest.ExportMetadata(t, restored)
	assert.Equal(t, string(exported), string(roundTrip))
}

func TestPageLimitWithSentinelRejectsOverflow(t *testing.T) {
	t.Parallel()
	_, err := store.PageLimitWithSentinel(math.MaxInt)
	require.ErrorContains(t, err, "too large")
	limit, err := store.PageLimitWithSentinel(10)
	require.NoError(t, err)
	assert.Equal(t, 11, limit)
}

func TestUnreachableBlobsPageBoundsCandidatesAcrossCatalogSizes(t *testing.T) {
	t.Parallel()
	for _, liveCount := range []int{3, 300} {
		t.Run(fmt.Sprintf("live=%d", liveCount), func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			for i := range liveCount {
				storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("live-%03d", i),
					fmt.Sprintf("%064x", 1000+i), 1, "application/octet-stream")
			}
			want := []string{
				fmt.Sprintf("%064x", 10), fmt.Sprintf("%064x", 20),
				fmt.Sprintf("%064x", 30), fmt.Sprintf("%064x", 40),
				fmt.Sprintf("%064x", 50), fmt.Sprintf("%064x", 60),
				fmt.Sprintf("%064x", 70),
			}
			for _, hash := range want {
				storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
					hash, "2026-01-01T00:00:00Z")
			}

			var got []string
			var after *string
			for {
				page, err := s.UnreachableBlobsPageFrom(ctx, after, 3)
				require.NoError(t, err)
				require.LessOrEqual(t, page.Examined, 3)
				for _, candidate := range page.Items {
					got = append(got, candidate.Hash)
				}
				if !page.More {
					break
				}
				require.Positive(t, page.Examined)
				after = &page.HighWater
			}
			assert.Equal(t, want, got)
		})
	}
}

func TestUnreachableBlobsRetainsCatalogedRenditionArtifacts(t *testing.T) {
	t.Parallel()
	// Mutation caught: checking only content_versions would let generic blob GC
	// revoke live normalized-evidence and sanitized-Markdown blob authority.
	s, _ := storetest.NewRenditionCatalogFixture(t)
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))

	unreachable, err := s.UnreachableBlobs(t.Context())
	require.NoError(t, err)
	assert.Empty(t, unreachable)

	page, err := s.UnreachableBlobsPageFrom(t.Context(), nil, 10)
	require.NoError(t, err)
	assert.Empty(t, page.Items)
}

func TestUnreachableBlobsRetainsStagedBuildSourcesWithoutVersionAttachment(t *testing.T) {
	t.Parallel()
	// Mutation caught: a staged provider build is backup authority even when its
	// original version was pruned; generic blob GC must not collect that exact
	// source out from under validation or backup closure.
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	stagedSource := storetest.FakeHash("17")
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, stagedSource, 23)
	}))
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	build.ID = storetest.CatalogBuildReplacement
	build.SourceSHA256 = stagedSource
	require.NoError(t, s.StageRenditionBuild(ctx, build))

	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.Empty(t, unreachable)
	page, err := s.UnreachableBlobsPageFrom(ctx, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, page.Items)
}

func TestDerivativeGCPlanSelectsOnlyUnrootedStagedBuilds(t *testing.T) {
	t.Parallel()
	// Mutation caught: treating staged immutable builds as permanently live
	// would leak their artifacts, units, segments, and provider receipts.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))

	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Builds, 1)
	assert.Equal(t, build.ID, plan.Builds[0].BuildID)
	assert.Equal(t, []string{storetest.CatalogMarkdownBlobHash, storetest.CatalogEvidenceBlobHash},
		plan.Builds[0].ArtifactBlobHashes)

	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
	plan, err = s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, plan.Builds, "a version attachment roots its shared build")
}

func TestDerivativeGCPlanHonorsEveryTypedBuildRootAndFencing(t *testing.T) {
	t.Parallel()
	// Mutation caught: omitting any current producer class, accepting a stale
	// release, or treating an expired lease as live can collect an exact build
	// that active work still requires or leak one after a crash.
	s, _ := storetest.NewRenditionCatalogFixture(t)
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))

	for index, kind := range []processingstore.CurrentRenditionRootKind{
		processingstore.RenditionRootRetention,
		processingstore.RenditionRootAudit,
		processingstore.RenditionRootJob,
		processingstore.RenditionRootReaderLease,
		processingstore.RenditionRootWorkerLease,
		processingstore.RenditionRootBackupPin,
	} {
		t.Run(string(kind), func(t *testing.T) {
			root := processingstore.CurrentRenditionRoot{
				ID: fmt.Sprintf("root-%d", index), Kind: kind,
				TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
				FencingToken: 7, RecordedAt: "2026-08-23T10:00:00.000000000Z",
			}
			if kind == processingstore.RenditionRootReaderLease || kind == processingstore.RenditionRootWorkerLease {
				root.ExpiresAt = "2099-08-23T10:05:00.000000000Z"
			}
			require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), root))
			plan, err := s.DerivativeGCPlan(t.Context())
			require.NoError(t, err)
			assert.Empty(t, plan.Builds)

			released, err := s.ReleaseCurrentRenditionRoot(t.Context(), root.ID, 6)
			require.NoError(t, err)
			assert.False(t, released, "a stale worker must not release a renewed root")
			plan, err = s.DerivativeGCPlan(t.Context())
			require.NoError(t, err)
			assert.Empty(t, plan.Builds)

			released, err = s.ReleaseCurrentRenditionRoot(t.Context(), root.ID, 7)
			require.NoError(t, err)
			assert.True(t, released)
		})
	}

	expired := processingstore.CurrentRenditionRoot{
		ID: "expired-worker", Kind: processingstore.RenditionRootWorkerLease,
		TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
		FencingToken: 8, RecordedAt: "2020-08-23T10:00:00.000000000Z",
		ExpiresAt: "2020-08-23T10:05:00.000000000Z",
	}
	require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), expired))
	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Builds, 1)
	assert.Equal(t, []string{"expired-worker"}, plan.ExpiredRootIDs)
}

func TestPurgeDerivativesRetainsActiveWorkerThenCollectsExpiredFence(t *testing.T) {
	t.Parallel()
	checkPurgeDerivativesRetainsActiveWorkerThenCollectsExpiredFence(t, false)
}

func checkPurgeDerivativesRetainsActiveWorkerThenCollectsExpiredFence(t *testing.T, postgres bool) {
	t.Helper()
	// Mutation caught: ignoring an active worker lease can remove its exact
	// staged build during maintenance; retaining an expired renewed fence leaks
	// a crashed worker's complete manifest forever.
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	root := processingstore.CurrentRenditionRoot{
		ID: "worker-claim-17", Kind: processingstore.RenditionRootWorkerLease,
		TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
		FencingToken: 17, RecordedAt: "2026-08-23T10:00:00.000000000Z",
		ExpiresAt: "2099-08-23T10:05:00.000000000Z",
	}
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, root))

	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Zero(t, report.RemovedBuilds)
	assert.Empty(t, report.RetainedBuildIDs,
		"ordinary collection does not report an unselected retained build")

	root.FencingToken = 18
	root.RecordedAt = "2026-08-23T10:01:00.000000000Z"
	root.ExpiresAt = "2020-08-23T10:05:00.000000000Z"
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, root))
	released, err := s.ReleaseCurrentRenditionRoot(ctx, root.ID, 17)
	require.NoError(t, err)
	assert.False(t, released, "stale completion cannot release a renewed worker fence")

	report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.ExpiredRootsRemoved)
	assert.Equal(t, 1, report.RemovedBuilds)
}

func TestCurrentRenditionRootFencingSurvivesReleaseAndExpiry(t *testing.T) {
	t.Parallel()
	// Mutation caught: deleting the sole root row on release or expiry forgets
	// its token high-water and lets a stale producer reacquire exact authority.
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	kinds := []processingstore.CurrentRenditionRootKind{
		processingstore.RenditionRootAttachment, processingstore.RenditionRootHead, processingstore.RenditionRootRetention,
		processingstore.RenditionRootAudit, processingstore.RenditionRootJob, processingstore.RenditionRootReaderLease,
		processingstore.RenditionRootWorkerLease, processingstore.RenditionRootBackupPin,
	}
	for index, kind := range kinds {
		root := processingstore.CurrentRenditionRoot{
			ID: fmt.Sprintf("released-root-%d", index), Kind: kind,
			TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
			FencingToken: 7, RecordedAt: "2026-08-23T10:10:00.000000000Z",
		}
		if kind == processingstore.RenditionRootReaderLease || kind == processingstore.RenditionRootWorkerLease {
			root.ExpiresAt = "2099-08-23T10:15:00.000000000Z"
		}
		require.NoError(t, s.PutCurrentRenditionRoot(ctx, root), kind)
		released, err := s.ReleaseCurrentRenditionRoot(ctx, root.ID, root.FencingToken)
		require.NoError(t, err, kind)
		require.True(t, released, kind)
		require.ErrorIs(t, s.PutCurrentRenditionRoot(ctx, root),
			processingstore.ErrCurrentRenditionRootFenced, kind)
		root.FencingToken--
		require.ErrorIs(t, s.PutCurrentRenditionRoot(ctx, root),
			processingstore.ErrCurrentRenditionRootFenced, kind)
		root.FencingToken = 8
		root.RecordedAt = "2026-08-23T10:11:00.000000000Z"
		require.NoError(t, s.PutCurrentRenditionRoot(ctx, root), kind)
		released, err = s.ReleaseCurrentRenditionRoot(ctx, root.ID, root.FencingToken)
		require.NoError(t, err, kind)
		require.True(t, released, kind)
	}

	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "retains-expired-lease-target", Kind: processingstore.RenditionRootRetention,
		TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
		FencingToken: 1, RecordedAt: "2026-08-23T10:20:00.000000000Z",
	}))
	for index, kind := range []processingstore.CurrentRenditionRootKind{
		processingstore.RenditionRootReaderLease, processingstore.RenditionRootWorkerLease,
	} {
		root := processingstore.CurrentRenditionRoot{
			ID: fmt.Sprintf("expired-root-%d", index), Kind: kind,
			TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
			FencingToken: 9, RecordedAt: "2020-08-23T10:00:00.000000000Z",
			ExpiresAt: "2020-08-23T10:05:00.000000000Z",
		}
		require.NoError(t, s.PutCurrentRenditionRoot(ctx, root))
		report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
		require.NoError(t, err)
		require.Equal(t, 1, report.ExpiredRootsRemoved)
		require.ErrorIs(t, s.PutCurrentRenditionRoot(ctx, root),
			processingstore.ErrCurrentRenditionRootFenced, kind)
		root.FencingToken--
		require.ErrorIs(t, s.PutCurrentRenditionRoot(ctx, root),
			processingstore.ErrCurrentRenditionRootFenced, kind)
		root.FencingToken = 10
		root.RecordedAt = "2026-08-23T10:21:00.000000000Z"
		root.ExpiresAt = "2099-08-23T10:25:00.000000000Z"
		require.NoError(t, s.PutCurrentRenditionRoot(ctx, root), kind)
	}
}

func TestStageAndRootAPIsPublishNoCollectibleWindow(t *testing.T) {
	t.Parallel()
	// Mutation caught: staging and rooting in separate transactions exposes a
	// complete build or generation to maintenance before its producer's exact
	// fenced root becomes visible.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	buildRoot := processingstore.CurrentRenditionRoot{
		ID: "atomic-build-worker", Kind: processingstore.RenditionRootWorkerLease,
		TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
		FencingToken: 1, RecordedAt: "2026-08-23T10:30:00.000000000Z",
		ExpiresAt: "2099-08-23T10:35:00.000000000Z",
	}
	require.NoError(t, s.StageRenditionBuildWithRoot(ctx, build, buildRoot))
	plan, err := s.DerivativeGCPlan(ctx)
	require.NoError(t, err)
	assert.Empty(t, plan.Builds)

	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-23T10:31:00.000000000Z",
	}))
	generationID := storetest.FakeHash("8b")
	generationRoot := processingstore.CurrentRenditionRoot{
		ID: "atomic-generation-backup", Kind: processingstore.RenditionRootBackupPin,
		TargetKind: processingstore.RenditionRootLexicalGeneration, TargetID: generationID,
		FencingToken: 1, RecordedAt: "2026-08-23T10:32:00.000000000Z",
	}
	generation, err := s.StageLexicalGenerationWithRoot(ctx, generationID, generationRoot)
	require.NoError(t, err)
	assert.Equal(t, generationID, generation.ID)
	plan, err = s.DerivativeGCPlan(ctx)
	require.NoError(t, err)
	assert.Empty(t, plan.LexicalGenerations)

	invalid := storetest.CloneCatalogBuild(build)
	invalid.ID = storetest.FakeHash("8c")
	invalid.SourceSHA256 = storetest.FakeHash("19")
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, invalid.SourceSHA256, 19)
	}))
	badRoot := buildRoot
	badRoot.ID = "atomic-invalid-root"
	badRoot.Kind = "invalid"
	badRoot.TargetID = invalid.ID
	require.Error(t, s.StageRenditionBuildWithRoot(ctx, invalid, badRoot))
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := processingstore.LoadRenditionBuild(ctx, tx, invalid.ID)
		return err
	})
	assert.ErrorIs(t, err, corestore.ErrNotFound, "root failure must roll back staged build authority")
}

func TestDerivativeGCPlanPinsExactActiveAndLeasedLexicalGenerations(t *testing.T) {
	t.Parallel()
	// Mutation caught: following only the current lexical head would reclaim an
	// old exact generation while a reader still has it pinned.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	first, err := s.StageLexicalGeneration(t.Context(), storetest.FakeHash("81"))
	require.NoError(t, err)

	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{first.ID}, plan.LexicalGenerations,
		"an unreachable staged generation is collectible")

	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: "2026-08-23T11:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment,
		corestore.RenditionHeadRecord{
			ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: attachment.ID, PublishedAt: "2026-08-23T11:01:00.000000000Z",
		}, first.ID))
	lease, err := s.AcquireLexicalGeneration(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lease.Release()) })

	second, err := s.StageLexicalGeneration(t.Context(), storetest.FakeHash("82"))
	require.NoError(t, err)
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment,
		corestore.RenditionHeadRecord{
			ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: attachment.ID, PublishedAt: "2026-08-23T11:02:00.000000000Z",
		}, second.ID))

	plan, err = s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, plan.LexicalGenerations,
		"the active head and exact old reader lease root both generations")
	require.NoError(t, lease.Release())
	plan, err = s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{first.ID}, plan.LexicalGenerations)
}

func TestDerivativeGCPlanRetainsBuildManifestThroughRootedGeneration(t *testing.T) {
	t.Parallel()
	// Mutation caught: collecting an un-attached build while a backup-pinned
	// generation still contains its text would make the rooted projection's
	// manifest impossible to explain or restore.
	s, _ := storetest.NewRenditionCatalogFixture(t)
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	generation, err := s.StageLexicalGeneration(t.Context(), storetest.FakeHash("83"))
	require.NoError(t, err)
	require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), processingstore.CurrentRenditionRoot{
		ID: "backup-capture-1", Kind: processingstore.RenditionRootBackupPin,
		TargetKind: processingstore.RenditionRootLexicalGeneration, TargetID: generation.ID,
		FencingToken: 1, RecordedAt: "2026-08-23T11:10:00.000000000Z",
	}))

	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, plan.Builds)
	assert.Empty(t, plan.LexicalGenerations)
}

func TestDerivativeGCPlanRetainsZeroSegmentBuildThroughGenerationMembership(t *testing.T) {
	t.Parallel()
	// Mutation caught: inferring generation membership only from FTS rows drops
	// a valid zero-segment build from exact rooted-generation closure.
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	segmented := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, segmented))
	zeroSource := storetest.FakeHash("18")
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, zeroSource, 18)
	}))
	zero := storetest.CloneCatalogBuild(segmented)
	zero.ID = storetest.CatalogBuildReplacement
	zero.SourceSHA256 = zeroSource
	zero.ProviderOperationID = "synthetic-zero-segment"
	zero.LexicalSegments = nil
	require.NoError(t, s.StageRenditionBuild(ctx, zero))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("8a"))
	require.NoError(t, err)
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "zero-segment-generation-pin", Kind: processingstore.RenditionRootBackupPin,
		TargetKind: processingstore.RenditionRootLexicalGeneration, TargetID: generation.ID,
		FencingToken: 1, RecordedAt: "2026-08-23T11:20:00.000000000Z",
	}))

	plan, err := s.DerivativeGCPlan(ctx)
	require.NoError(t, err)
	assert.Empty(t, plan.Builds)
	assert.Empty(t, plan.LexicalGenerations)
}

func TestPurgeDerivativesRemovesCompleteLiveManifestButNeverOriginal(t *testing.T) {
	t.Parallel()
	checkPurgeDerivativesRemovesCompleteLiveManifestButNeverOriginal(t, false)
}

func checkPurgeDerivativesRemovesCompleteLiveManifestButNeverOriginal(t *testing.T, postgres bool) {
	t.Helper()
	// Mutation caught: deleting only Markdown or attachments would leave
	// normalized evidence, provider artifacts, units, segments, FTS rows,
	// legacy cache text, or the immutable build receipt in the live vault.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	storetest.PublishCatalogHead(t, s, versions[0], profile, storetest.FakeHash("84"))
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: storetest.CatalogSourceHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "portable legacy sensitive text",
	}))

	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: versions})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedHeads)
	assert.Equal(t, 1, report.RemovedAttachments)
	assert.Equal(t, 2, report.RemovedBuilds)
	assert.Equal(t, 2, report.RemovedArtifacts)
	assert.Equal(t, 2, report.RemovedUnits)
	assert.Equal(t, 2, report.RemovedLexicalSegments)
	assert.Equal(t, 1, report.RemovedLexicalGenerations,
		"the generation superseded by the legacy migration was collected at that head flip")
	assert.Equal(t, 2, report.RemovedLexicalRows, "one indexed row per purged build")
	assert.Equal(t, 1, report.RemovedLegacyCacheRows)
	assert.Equal(t, []string{storetest.CatalogMarkdownBlobHash, storetest.CatalogEvidenceBlobHash},
		report.PhysicalDerivativeBlobsPendingGC)
	assert.True(t, report.ImmutableBackupCopiesUntouched)

	for _, table := range []string{
		"rendition_heads", "rendition_attachments", "rendition_builds",
		"rendition_artifacts", "rendition_units", "rendition_lexical_segments",
		"rendition_lexical_heads", "rendition_lexical_generations",
		"rendition_lexical_generation_manifests", "rendition_lexical_index",
		"extracted_text", "content_fts",
	} {
		if postgres && table == "content_fts" {
			continue
		}
		var count int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count))
		assert.Zero(t, count, table)
	}
	_, err = s.BlobInfo(ctx, storetest.CatalogSourceHash)
	require.NoError(t, err, "purging derivatives must never revoke original blob authority")
	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.Empty(t, unreachable)
	exactPurge, err := s.UnreachableDerivativePurgeBlobs(ctx)
	require.NoError(t, err)
	require.Len(t, exactPurge, 2)
	assert.Equal(t, []string{storetest.CatalogMarkdownBlobHash, storetest.CatalogEvidenceBlobHash},
		[]string{exactPurge[0].Hash, exactPurge[1].Hash})

	replayed, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: versions})
	require.NoError(t, err)
	assert.Equal(t, peoplestore.PurgeReport{ImmutableBackupCopiesUntouched: true}, replayed)
	replayed, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, peoplestore.PurgeReport{
		PhysicalDerivativeBlobsPendingGC: []string{
			storetest.CatalogMarkdownBlobHash, storetest.CatalogEvidenceBlobHash,
		},
		ImmutableBackupCopiesUntouched: true,
	}, replayed, "ordinary GC must resume crash-durable physical targets")
}

func TestPurgeDerivativesPreservesLiveContentBlobSharingArtifactHash(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	storetest.MustFile(t, s, s.RootID(), "ordinary.txt", storetest.CatalogEvidenceBlobHash,
		int64(len(storetest.CatalogBlobContents[storetest.CatalogEvidenceBlobHash])), "text/plain")

	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-24T10:00:00.000000000Z",
	}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{AttachmentIDs: []string{attachment.ID}})
	require.NoError(t, err)
	assert.Equal(t, []string{storetest.CatalogMarkdownBlobHash}, report.PhysicalDerivativeBlobsPendingGC)
	var pending int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT EXISTS(
		SELECT 1 FROM derivative_blob_purge_pending WHERE blob_hash=?)`,
		storetest.CatalogEvidenceBlobHash).Scan(&pending))
	assert.Zero(t, pending)
}

func TestExactNonLegacyPurgePreservesLegacySearchAuthority(t *testing.T) {
	t.Parallel()
	tests := map[string]func(processingstore.RenditionAttachmentRecord) processingstore.PurgeRequest{
		"attachment": func(attachment processingstore.RenditionAttachmentRecord) processingstore.PurgeRequest {
			return processingstore.PurgeRequest{AttachmentIDs: []string{attachment.ID}}
		},
		"build": func(attachment processingstore.RenditionAttachmentRecord) processingstore.PurgeRequest {
			return processingstore.PurgeRequest{BuildIDs: []string{attachment.BuildID}}
		},
	}
	for name, request := range tests {
		t.Run(name, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			const legacyText = "legacy searchable phrase"
			node := storetest.MustFile(t, s, s.RootID(), "legacy.txt", storetest.CatalogSourceHash,
				int64(len(legacyText)), "text/plain")
			require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				if err := s.EnsureBlobTx(t.Context(), tx, storetest.CatalogEvidenceBlobHash,
					int64(len(storetest.CatalogBlobContents[storetest.CatalogEvidenceBlobHash]))); err != nil {
					return err
				}
				return s.EnsureBlobTx(t.Context(), tx, storetest.CatalogMarkdownBlobHash,
					int64(len(storetest.CatalogBlobContents[storetest.CatalogMarkdownBlobHash])))
			}))
			require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
				BlobHash: storetest.CatalogSourceHash, Extractor: processingstore.LegacyPlainTextExtractor,
				ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: legacyText,
			}))
			profile := storetest.CatalogProcessingProfile(t, false)
			build := storetest.CatalogRenditionBuild(s, profile)
			require.NoError(t, s.StageRenditionBuild(ctx, build))
			attachment := processingstore.RenditionAttachmentRecord{
				ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID,
				BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-24T10:00:00.000000000Z",
			}
			require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))

			_, err := s.PurgeDerivatives(ctx, request(attachment))
			require.NoError(t, err)
			var searchableVersions int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM text_searchable_versions
				WHERE version_id=?`, node.CurrentVersionID).Scan(&searchableVersions))
			assert.Equal(t, 1, searchableVersions)
		})
	}
}

func TestPurgedExtractionStaysHiddenAfterHTMLCopy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ first, firstType, rename, second, secondType string }{
		{"page.txt", "text/plain", "", "page.html", "text/html"},
		{"page.html", "text/html", "", "page.txt", "text/plain"},
		{"a.html", "text/html", "a.txt", "b.txt", "text/plain"},
	} {
		t.Run(tc.first+" first", func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			ctx := t.Context()
			const page = "<p>sensitivephrase</p>"
			node, err := s.CreateFile(ctx, s.RootID(), tc.first, storetest.TestSHA256([]byte(page)), int64(len(page)), tc.firstType)
			require.NoError(t, err)
			result := peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: page}
			require.NoError(t, s.RecordExtraction(ctx, result))
			_, err = s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
			_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{node.CurrentVersionID}})
			require.NoError(t, err)
			hits, _, err := s.SearchPage(ctx, "sensitivephrase", 10)
			require.NoError(t, err)
			require.Empty(t, hits)

			if tc.rename != "" {
				_, _, err = s.Move(ctx, node.ID, s.RootID(), tc.rename, corestore.UnconditionalRev)
				require.NoError(t, err)
			}
			_, err = s.CreateFile(ctx, s.RootID(), tc.second, node.BlobHash, node.Size, tc.secondType)
			require.NoError(t, err)
			require.NoError(t, s.RecordExtraction(ctx, result))
			hits, _, err = s.SearchPage(ctx, "sensitivephrase", 10)
			require.NoError(t, err)
			require.Empty(t, hits, "replaying the purged extraction must not restore search hits")
		})
	}
}

func TestLateLegacyExtractionCannotRecreatePurgedDerivativeAfterRestore(t *testing.T) {
	t.Parallel()
	// A worker may finish after purge revoked its authority. The late result and
	// restore-time queue rebuild must both honor the durable suppression.
	s := storetest.New(t)
	ctx := t.Context()
	const text = "late-sensitive-derivative"
	hash := storetest.FakeHash("1b")
	node := storetest.MustFile(t, s, s.RootID(), "late.txt", hash, int64(len(text)), "text/plain")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: processingstore.LegacyPlainTextExtractor,
		ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: text,
	}))
	_, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: []string{node.CurrentVersionID},
	})
	require.NoError(t, err)

	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: processingstore.LegacyPlainTextExtractor,
		ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: text,
	}))
	assertNoLegacyDerivativeState(t, s, hash, text)

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	pending, err := restored.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, pending, "restore must not recreate suppressed extraction work")
	require.NoError(t, restored.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: processingstore.LegacyPlainTextExtractor,
		ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: text,
	}))
	assertNoLegacyDerivativeState(t, restored, hash, text)
}

func TestPurgeBeforeLegacyExtractionSuppressesQueuedAndRestoredWorkByVersion(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	const text = "queued-sensitive-derivative"
	hash := storetest.FakeHash("1f")
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", hash, int64(len(text)), "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", hash, int64(len(text)), "text/plain")

	_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: []string{first.CurrentVersionID},
	})
	require.NoError(t, err)
	var queued, searchable, suppressions int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM text_extraction_queue WHERE blob_hash=?),
		(SELECT COUNT(*) FROM text_searchable_versions WHERE version_id IN (?,?)),
		(SELECT COUNT(*) FROM derivative_purge_suppressions WHERE source_sha256=? AND active=1)`,
		hash, first.CurrentVersionID, second.CurrentVersionID, hash).Scan(
		&queued, &searchable, &suppressions))
	assert.Equal(t, []int{1, 1, 1}, []int{queued, searchable, suppressions},
		"shared work remains queued only for the unsuppressed version")

	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: []string{second.CurrentVersionID},
	})
	require.NoError(t, err)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM text_extraction_queue WHERE blob_hash=?),
		(SELECT COUNT(*) FROM text_searchable_versions WHERE version_id IN (?,?)),
		(SELECT COUNT(*) FROM derivative_purge_suppressions WHERE source_sha256=? AND active=1)`,
		hash, first.CurrentVersionID, second.CurrentVersionID, hash).Scan(
		&queued, &searchable, &suppressions))
	assert.Equal(t, []int{0, 0, 2}, []int{queued, searchable, suppressions})

	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: processingstore.LegacyPlainTextExtractor,
		ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: text,
	}))
	assertNoLegacyDerivativeState(t, s, hash, text)

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	require.NoError(t, restored.SeedTextExtractionQueue(
		ctx, processingstore.LegacyPlainTextExtractor, processingstore.LegacyPlainTextExtractorVersion))
	pending, err := restored.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func TestPurgeUnmigratedLegacyExtractionScopesSharedBlobByVersion(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	const text = "shared unmigrated sensitive derivative"
	hash := storetest.FakeHash("1c")
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", hash, int64(len(text)), "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", hash, int64(len(text)), "text/plain")
	storetest.SeedCachedPlainText(t, s, hash, text)

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: []string{first.CurrentVersionID},
	})
	require.NoError(t, err)
	assert.Zero(t, report.RemovedLegacyCacheRows,
		"a shared cache remains while another current version is authorized")
	hits, _, err := s.SearchPage(ctx, "unmigrated sensitive", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, second.ID, hits[0].Node.ID)

	require.NoError(t, s.SeedTextExtractionQueue(
		ctx, processingstore.LegacyPlainTextExtractor, processingstore.LegacyPlainTextExtractorVersion))
	hits, _, err = s.SearchPage(ctx, "unmigrated sensitive", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1, "startup seeding must not republish a suppressed version")
	assert.Equal(t, second.ID, hits[0].Node.ID)

	report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: []string{second.CurrentVersionID},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedLegacyCacheRows)
	assertNoLegacyDerivativeState(t, s, hash, text)
}

func TestPurgeHistoricalLegacyExtractionRemovesCacheWithoutCurrentConsumers(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	const text = "historical orphan sensitive derivative"
	hash := storetest.FakeHash("1d")
	node := storetest.MustFile(t, s, s.RootID(), "historical.txt", hash, int64(len(text)), "text/plain")
	storetest.SeedCachedPlainText(t, s, hash, text)
	storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("1e"), 12, "text/plain")

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: []string{node.CurrentVersionID},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedLegacyCacheRows)
	assertNoLegacyDerivativeState(t, s, hash, text)
}

func TestLegacyCacheRemainsUntilHistoricalAndCurrentSharedBlobScopesArePurged(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	const text = "retained history shared sensitive derivative"
	hash := storetest.FakeHash("20")
	node := storetest.MustFile(t, s, s.RootID(), "history.txt", hash, int64(len(text)), "text/plain")
	historicalVersion := node.CurrentVersionID
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("21"), 12, "text/plain")
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, hash, int64(len(text)), "text/plain")
	storetest.SeedCachedPlainText(t, s, hash, text)

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: []string{node.CurrentVersionID},
	})
	require.NoError(t, err)
	assert.Zero(t, report.RemovedLegacyCacheRows)
	var extracted int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM extracted_text WHERE blob_hash=?`, hash).Scan(&extracted))
	assert.Equal(t, 1, extracted, "the unsuppressed retained version still owns the shared cache")

	report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: []string{historicalVersion},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedLegacyCacheRows)
	assertNoLegacyDerivativeState(t, s, hash, text)
}

func assertNoLegacyDerivativeState(t *testing.T, s *store.Store, hash, text string) {
	t.Helper()
	var extracted, legacyFTS, queued int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM extracted_text WHERE blob_hash=?),
		(SELECT COUNT(*) FROM content_fts WHERE rowid IN (
			SELECT rowid FROM extracted_text WHERE blob_hash=?)),
		(SELECT COUNT(*) FROM text_extraction_queue WHERE blob_hash=?)`,
		hash, hash, hash).Scan(&extracted, &legacyFTS, &queued))
	assert.Equal(t, []int{0, 0, 0}, []int{extracted, legacyFTS, queued})
	hits, _, err := s.SearchPage(t.Context(), text, 10)
	require.NoError(t, err)
	assert.Empty(t, hits)
}

func TestPurgeLegacyBuildRemovesCacheWhenNonLegacyBuildSharesSource(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	nonLegacy := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, nonLegacy))
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "non-legacy-source-root", Kind: processingstore.RenditionRootRetention,
		TargetKind: processingstore.RenditionRootBuild, TargetID: nonLegacy.ID, FencingToken: 1,
		RecordedAt: "2026-08-23T12:10:00.000000000Z",
	}))
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: storetest.CatalogSourceHash, Extractor: processingstore.LegacyPlainTextExtractor,
		ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK,
		Text: "legacy-only-sensitive-cache",
	}))
	_, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	var legacyBuildID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_builds
		WHERE source_sha256=? AND provider_operation_id=?`,
		storetest.CatalogSourceHash, processingstore.LegacyPlainTextProvider).Scan(&legacyBuildID))

	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{BuildIDs: []string{legacyBuildID}})
	require.NoError(t, err)
	var extracted int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM extracted_text WHERE blob_hash=?`,
		storetest.CatalogSourceHash).Scan(&extracted))
	assert.Zero(t, extracted, "a different provider build must not retain the legacy plaintext cache")
}

func TestPurgeSharedBuildSuppressesOnlySelectedAttachmentProfile(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	firstProfile := storetest.CatalogProcessingProfile(t, false)
	secondProfile := storetest.CatalogProcessingProfile(t, true)
	build := storetest.CatalogRenditionBuild(s, firstProfile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: firstProfile, AttachedAt: "2026-08-23T13:10:00.000000000Z",
	}))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[1],
		BuildID: build.ID, Profile: secondProfile, AttachedAt: "2026-08-23T13:11:00.000000000Z",
	}))

	_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	firstSuppressed, err := processingstore.LegacyDerivativeSuppressedTx(ctx, s.DB,
		storetest.CatalogSourceHash, versions[0], firstProfile.Fingerprint)
	require.NoError(t, err)
	secondSuppressed, err := processingstore.LegacyDerivativeSuppressedTx(ctx, s.DB,
		storetest.CatalogSourceHash, versions[1], secondProfile.Fingerprint)
	require.NoError(t, err)
	assert.True(t, firstSuppressed)
	assert.False(t, secondSuppressed,
		"a profile still attached to the shared build keeps independent rebuild authority")
	require.NoError(t, s.StageRenditionBuild(ctx, build),
		"the still-authoritative shared build remains exactly reusable")
}

func TestPurgeSharedBuildRejectsReattachingSuppressedProfile(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	firstProfile := storetest.CatalogProcessingProfile(t, false)
	secondProfile := storetest.CatalogProcessingProfile(t, true)
	build := storetest.CatalogRenditionBuild(s, firstProfile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: firstProfile, AttachedAt: "2026-08-23T13:10:00.000000000Z",
	}))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[1],
		BuildID: build.ID, Profile: secondProfile, AttachedAt: "2026-08-23T13:11:00.000000000Z",
	}))

	_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	reattachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.FakeHash("c2"), VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: firstProfile, AttachedAt: "2026-08-23T13:12:00.000000000Z",
	}
	err = storetest.PublishAttachmentForTest(t, s, reattachment)
	require.ErrorContains(t, err, "purge suppression")
	require.NoError(t, s.AuthorizeDerivativeRebuild(ctx, processingstore.DerivativeRebuildAuthorization{
		SourceSHA256: build.SourceSHA256, ProfileFingerprint: firstProfile.Fingerprint,
		ContentVersionID: versions[0],
		PurgedBuildID:    build.ID, SupersedingBuildID: build.ID,
		AuthorizedAt: "2026-08-23T13:13:00.000000000Z",
	}))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, reattachment))
}

func TestPurgeAttachmentSuppressionDoesNotBleedAcrossVersionsSharingBuildAndProfile(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	first := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-23T13:10:00.000000000Z",
	}
	second := first
	second.ID = storetest.CatalogAttachmentSecond
	second.ContentVersionID = versions[1]
	second.AttachedAt = "2026-08-23T13:11:00.000000000Z"
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, first))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, second))

	_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	active, err := s.ActiveRendition(ctx, versions[1], profile.Fingerprint)
	require.NoError(t, err,
		"a purge of one version must not suppress another version sharing source, profile, and build")
	assert.Equal(t, build.ID, active.Build.ID)

	first.ID = storetest.FakeHash("c8")
	first.AttachedAt = "2026-08-23T13:13:00.000000000Z"
	err = storetest.PublishAttachmentForTest(t, s, first)
	require.ErrorContains(t, err, "purge suppression")
}

func TestPurgeSharedBuildRejectsRepublishingSuppressedProfile(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	firstProfile := storetest.CatalogProcessingProfile(t, false)
	secondProfile := storetest.CatalogProcessingProfile(t, true)
	build := storetest.LexicalSearchBuild(s, firstProfile, storetest.CatalogBuildID, "shared retained phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("c4"))
	require.NoError(t, err)
	firstAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: firstProfile, AttachedAt: "2026-08-23T13:14:00.000000000Z",
	}
	secondAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[1],
		BuildID: build.ID, Profile: secondProfile, AttachedAt: "2026-08-23T13:15:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, firstAttachment,
		corestore.RenditionHeadRecord{
			ContentVersionID: versions[0], ProcessingProfileFingerprint: firstProfile.Fingerprint,
			AttachmentID: firstAttachment.ID, PublishedAt: "2026-08-23T13:16:00.000000000Z",
		}, generation.ID))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, secondAttachment))

	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	reattachment := firstAttachment
	reattachment.ID = storetest.FakeHash("c5")
	reattachment.AttachedAt = "2026-08-23T13:17:00.000000000Z"
	err = s.PublishRenditionAndLexicalHeads(ctx, reattachment,
		corestore.RenditionHeadRecord{
			ContentVersionID: versions[0], ProcessingProfileFingerprint: firstProfile.Fingerprint,
			AttachmentID: reattachment.ID, PublishedAt: "2026-08-23T13:18:00.000000000Z",
		}, generation.ID)
	require.ErrorContains(t, err, "purge suppression")
}

func TestPurgeNeverAttachedBuildSuppressesExactRestaging(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))

	_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{BuildIDs: []string{build.ID}})
	require.NoError(t, err)
	err = s.StageRenditionBuild(ctx, build)
	require.ErrorContains(t, err, "purge suppression")
	require.NoError(t, s.AuthorizeDerivativeRebuild(ctx, processingstore.DerivativeRebuildAuthorization{
		SourceSHA256: build.SourceSHA256, PurgedBuildID: build.ID,
		SupersedingBuildID: build.ID, AuthorizedAt: "2026-08-23T13:15:00.000000000Z",
	}))
	require.NoError(t, s.StageRenditionBuild(ctx, build))
}

func TestAuthorizeDerivativeRebuildRejectsContentVersionWithoutProfile(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))

	_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{BuildIDs: []string{build.ID}})
	require.NoError(t, err)
	err = s.AuthorizeDerivativeRebuild(ctx, processingstore.DerivativeRebuildAuthorization{
		SourceSHA256: build.SourceSHA256, ContentVersionID: versions[0],
		PurgedBuildID: build.ID, SupersedingBuildID: build.ID,
		AuthorizedAt: "2026-08-23T13:16:00.000000000Z",
	})
	require.Error(t, err)
	require.ErrorContains(t, s.StageRenditionBuild(ctx, build), "purge suppression",
		"invalid attachment-scoped authorization must not clear build-wide suppression")
}

func TestPurgeReplacesLexicalHeadWithoutSelectedBuild(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	first := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "purged mercury phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, first))
	second, secondVersion := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("bc"), "retained venus phrase",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, second))
	firstAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: first.ID, Profile: profile, AttachedAt: "2026-08-23T13:20:00.000000000Z",
	}
	secondAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: secondVersion,
		BuildID: second.ID, Profile: profile, AttachedAt: "2026-08-23T13:21:00.000000000Z",
	}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, firstAttachment))
	initial, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("bd"))
	require.NoError(t, err)
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, secondAttachment,
		corestore.RenditionHeadRecord{
			ContentVersionID: secondVersion, ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: secondAttachment.ID, PublishedAt: "2026-08-23T13:23:00.000000000Z",
		}, initial.ID))

	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, initial.ID, active.ID)
	var retainedBuildID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id
		FROM rendition_lexical_generation_builds WHERE generation_id=?`, active.ID,
	).Scan(&retainedBuildID))
	assert.Equal(t, second.ID, retainedBuildID)
	for query, want := range map[string]int{"mercury": 0, "venus": 1} {
		hits, _, searchErr := s.SearchPage(ctx, query, 10)
		require.NoError(t, searchErr)
		assert.Len(t, hits, want, query)
	}
}

func TestPurgeRootedBuildLeavesItPhysicalButRemovesItFromActiveLexicalHead(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	selected := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "rooted secret phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, selected))
	retained, retainedVersion := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("be"), "rooted retained phrase",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, retained))
	selectedAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: selected.ID, Profile: profile, AttachedAt: "2026-08-23T13:30:00.000000000Z",
	}
	retainedAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: retainedVersion,
		BuildID: retained.ID, Profile: profile, AttachedAt: "2026-08-23T13:31:00.000000000Z",
	}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, selectedAttachment))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("bf"))
	require.NoError(t, err)
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, retainedAttachment,
		corestore.RenditionHeadRecord{
			ContentVersionID: retainedVersion, ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: retainedAttachment.ID, PublishedAt: "2026-08-23T13:33:00.000000000Z",
		}, generation.ID))
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "selected-build-backup-pin", Kind: processingstore.RenditionRootBackupPin,
		TargetKind: processingstore.RenditionRootBuild, TargetID: selected.ID, FencingToken: 1,
		RecordedAt: "2026-08-23T13:34:00.000000000Z",
	}))

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: []string{versions[0]},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{selected.ID}, report.RetainedBuildIDs)
	var selectedBuilds int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds WHERE build_id=?`,
		selected.ID).Scan(&selectedBuilds))
	assert.Equal(t, 1, selectedBuilds, "the exact build pin retains physical authority")
	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	var selectedRows int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_lexical_generation_builds
		WHERE generation_id=? AND build_id=?`, active.ID, selected.ID).Scan(&selectedRows))
	assert.Zero(t, selectedRows, "a build-only pin must not preserve active search authority")
	hits, _, err := s.SearchPage(ctx, "retained", 10)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
}

func TestPurgeRootedBuildRejectsReattachmentUntilEverySuppressionIsAuthorized(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-23T13:35:00.000000000Z",
	}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "reattachment-build-pin", Kind: processingstore.RenditionRootBackupPin,
		TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID, FencingToken: 1,
		RecordedAt: "2026-08-23T13:36:00.000000000Z",
	}))

	_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	reattachment := attachment
	reattachment.ID = storetest.FakeHash("c3")
	reattachment.AttachedAt = "2026-08-23T13:37:00.000000000Z"
	err = storetest.PublishAttachmentForTest(t, s, reattachment)
	require.ErrorContains(t, err, "purge suppression")

	require.NoError(t, s.AuthorizeDerivativeRebuild(ctx, processingstore.DerivativeRebuildAuthorization{
		SourceSHA256: build.SourceSHA256, ProfileFingerprint: profile.Fingerprint,
		ContentVersionID: versions[0],
		PurgedBuildID:    build.ID, SupersedingBuildID: build.ID,
		AuthorizedAt: "2026-08-23T13:38:00.000000000Z",
	}))
	err = storetest.PublishAttachmentForTest(t, s, reattachment)
	require.ErrorContains(t, err, "purge suppression",
		"the independent exact-build suppression must still prevent reattachment")
	require.NoError(t, s.AuthorizeDerivativeRebuild(ctx, processingstore.DerivativeRebuildAuthorization{
		SourceSHA256: build.SourceSHA256, PurgedBuildID: build.ID,
		SupersedingBuildID: build.ID, AuthorizedAt: "2026-08-23T13:39:00.000000000Z",
	}))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, reattachment))
}

func TestOrdinaryDerivativeGCReplacesHeadBeforeCollectingUnrootedMemberBuild(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	live := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "live headed phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, live))
	orphan, _ := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("c0"), "orphan headed phrase",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, orphan))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("c1"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: live.ID, Profile: profile, AttachedAt: "2026-08-23T13:40:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, attachment,
		corestore.RenditionHeadRecord{
			ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: attachment.ID, PublishedAt: "2026-08-23T13:41:00.000000000Z",
		}, generation.ID))

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedBuilds)
	var orphanBuilds int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds WHERE build_id=?`,
		orphan.ID).Scan(&orphanBuilds))
	assert.Zero(t, orphanBuilds)
	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, generation.ID, active.ID)
	hits, _, err := s.SearchPage(ctx, "live", 10)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
}

func TestPurgeDerivativesRetainsSharedBuildWhileAnyAttachmentRemains(t *testing.T) {
	t.Parallel()
	// Mutation caught: treating attachment deletion as build ownership would
	// erase shared derivatives still authorized for another content version.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	secondProfile := storetest.CatalogProcessingProfile(t, true)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	first := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-23T13:00:00.000000000Z",
	}
	second := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[1],
		BuildID: build.ID, Profile: secondProfile, AttachedAt: "2026-08-23T13:01:00.000000000Z",
	}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, first))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, second))

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedHeads)
	assert.Equal(t, 1, report.RemovedAttachments)
	assert.Zero(t, report.RemovedBuilds)
	assert.Equal(t, []string{build.ID}, report.RetainedBuildIDs)
	assert.Empty(t, report.PhysicalDerivativeBlobsPendingGC)
	_, err = s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	active, err := s.ActiveRendition(ctx, versions[1], secondProfile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, build.ID, active.Build.ID)
	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.Empty(t, unreachable)
}

func TestPurgeDerivativesKeepsServingGenerationForSharedBuildAttachment(t *testing.T) {
	t.Parallel()
	// Mutation caught: driving lexical revocation from every requested build
	// removes the serving generation even when another version attachment still
	// authorizes that exact shared build.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	secondProfile := storetest.CatalogProcessingProfile(t, true)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("90"))
	require.NoError(t, err)
	first := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-23T13:10:00.000000000Z",
	}
	second := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[1],
		BuildID: build.ID, Profile: secondProfile, AttachedAt: "2026-08-23T13:11:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, first,
		corestore.RenditionHeadRecord{
			ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: first.ID, PublishedAt: "2026-08-23T13:12:00.000000000Z",
		}, generation.ID))
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, second,
		corestore.RenditionHeadRecord{
			ContentVersionID: versions[1], ProcessingProfileFingerprint: secondProfile.Fingerprint,
			AttachmentID: second.ID, PublishedAt: "2026-08-23T13:13:00.000000000Z",
		}, generation.ID))

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	assert.Zero(t, report.RemovedBuilds)
	assert.Zero(t, report.RemovedLexicalGenerations)
	active, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, generation.ID, active.ID)
	remaining, err := s.ActiveRendition(ctx, versions[1], secondProfile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, build.ID, remaining.Build.ID)
}

func TestPurgeDerivativesDefersExactLiveBackupPinWithoutClaimingRepositoryErasure(t *testing.T) {
	t.Parallel()
	// Mutation caught: ignoring an active in-vault snapshot pin would collect
	// exact live bytes mid-capture; treating immutable repository copies as a
	// live root would make them mutable or claim erasure that never occurred.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build, generation := storetest.PublishCatalogHead(t, s, versions[0], profile, storetest.FakeHash("85"))
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "live-snapshot", Kind: processingstore.RenditionRootBackupPin,
		TargetKind: processingstore.RenditionRootLexicalGeneration, TargetID: generation.ID,
		FencingToken: 11, RecordedAt: "2026-08-23T14:02:00.000000000Z",
	}))

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	assert.Equal(t, []string{build.ID}, report.RetainedBuildIDs)
	assert.Equal(t, []string{generation.ID}, report.RetainedLexicalGenerations)
	assert.Zero(t, report.RemovedBuilds)
	assert.Zero(t, report.RemovedLexicalGenerations)
	assert.True(t, report.ImmutableBackupCopiesUntouched)

	released, err := s.ReleaseCurrentRenditionRoot(ctx, "live-snapshot", 11)
	require.NoError(t, err)
	assert.True(t, released)
	report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedBuilds)
	assert.Equal(t, 1, report.RemovedLexicalGenerations)
}

func TestPurgeDerivativesKeepsExactBuildButRevokesItsServingGeneration(t *testing.T) {
	t.Parallel()
	// A build pin retains physical authority, not attachment or active-search
	// authority after the selected version is purged.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build, _ := storetest.PublishCatalogHead(t, s, versions[0], profile, storetest.FakeHash("89"))
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "exact-build-backup-pin", Kind: processingstore.RenditionRootBackupPin,
		TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID,
		FencingToken: 1, RecordedAt: "2026-08-23T14:12:00.000000000Z",
	}))

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	assert.Equal(t, []string{build.ID}, report.RetainedBuildIDs)
	assert.Empty(t, report.RetainedLexicalGenerations)
	assert.Zero(t, report.RemovedBuilds)
	assert.Equal(t, 1, report.RemovedLexicalGenerations)
	_, err = s.ActiveLexicalGeneration(ctx)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPurgeDerivativesCannotCollectGenerationUnderActiveReader(t *testing.T) {
	t.Parallel()
	// Mutation caught: planning outside the reader-root mutex would allow
	// maintenance to delete an exact generation between acquire and query.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build, generation := storetest.PublishCatalogHead(t, s, versions[0], profile, storetest.FakeHash("86"))
	lease, err := s.AcquireLexicalGeneration(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lease.Release()) })

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.NoError(t, err)
	assert.Equal(t, []string{generation.ID}, report.RetainedLexicalGenerations)
	assert.Equal(t, []string{build.ID}, report.RetainedBuildIDs)
	assert.Zero(t, report.RemovedBuilds)
	assert.Zero(t, report.RemovedLexicalGenerations)
	assert.Equal(t, generation.ID, lease.Generation.ID)

	require.NoError(t, lease.Release())
	report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedBuilds)
	assert.Equal(t, 1, report.RemovedLexicalGenerations)
}

func TestPurgeDerivativesRollsBackEveryAuthorityOnManifestFailure(t *testing.T) {
	t.Parallel()
	// Mutation caught: deleting heads or lexical rows outside the catalog
	// transaction would leave a failed purge partially authoritative.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build, generation := storetest.PublishCatalogHead(t, s, versions[0], profile, storetest.FakeHash("87"))
	storetest.MustExec(t, s.DB, `CREATE TRIGGER fail_derivative_manifest_purge
		BEFORE DELETE ON rendition_artifacts BEGIN
		SELECT RAISE(ABORT, 'synthetic derivative purge failure'); END`)

	_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versions[0]}})
	require.ErrorContains(t, err, "synthetic derivative purge failure")
	active, err := s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, build.ID, active.Build.ID)
	activeGeneration, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, generation.ID, activeGeneration.ID)
	var builds, artifacts, attachments, heads, generations, lexicalRows int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM rendition_builds),
		(SELECT COUNT(*) FROM rendition_artifacts),
		(SELECT COUNT(*) FROM rendition_attachments),
		(SELECT COUNT(*) FROM rendition_heads),
		(SELECT COUNT(*) FROM rendition_lexical_generations),
		(SELECT COUNT(*) FROM rendition_lexical_index)`).Scan(
		&builds, &artifacts, &attachments, &heads, &generations, &lexicalRows))
	assert.Equal(t, []int{1, 2, 1, 1, 1, 1},
		[]int{builds, artifacts, attachments, heads, generations, lexicalRows})
}

func TestPurgeDerivativesRecordsAuditedSuppressionAndHonorsExactAuditRoot(t *testing.T) {
	t.Parallel()
	// Mutations caught: blanket-rejecting audited purge makes lifecycle policy
	// unavailable; bypassing audit loses replay; ignoring the exact audit root
	// collects protected authority while unrelated derivatives remain leaked.
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-23T16:10:00.000000000Z",
	}))
	otherSource := storetest.FakeHash("1a")
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, otherSource, 20)
	}))
	other := storetest.CloneCatalogBuild(build)
	other.ID = storetest.CatalogBuildReplacement
	other.SourceSHA256 = otherSource
	other.ProviderOperationID = "synthetic-unrelated-audited-purge"
	require.NoError(t, s.StageRenditionBuild(ctx, other))
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "exact-audit-build-root", Kind: processingstore.RenditionRootAudit,
		TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID, FencingToken: 1,
		RecordedAt: "2026-08-23T16:11:00.000000000Z",
	}))
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	var priorSequence int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT operation_sequence_high_water
		FROM audit_authority WHERE singleton=1`).Scan(&priorSequence))

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedAttachments)
	assert.Equal(t, 1, report.RemovedBuilds)
	assert.Equal(t, []string{build.ID}, report.RetainedBuildIDs)
	_, err = s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var builds, attachments, suppressions int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM rendition_builds),
		(SELECT COUNT(*) FROM rendition_attachments),
		(SELECT COUNT(*) FROM derivative_purge_suppressions WHERE active=1)`).Scan(
		&builds, &attachments, &suppressions))
	assert.Equal(t, []int{1, 0, 5}, []int{builds, attachments, suppressions},
		"all-version purge also fences both source versions before legacy extraction")
	var resultingSequence int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT operation_sequence_high_water
		FROM audit_authority WHERE singleton=1`).Scan(&resultingSequence))
	assert.Equal(t, priorSequence+1, resultingSequence)
	require.NoError(t, s.ValidateMetadata(ctx), "audited derivative purge must replay exactly")
	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	var replaySequence int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT operation_sequence_high_water
		FROM audit_authority WHERE singleton=1`).Scan(&replaySequence))
	assert.Equal(t, resultingSequence, replaySequence,
		"idempotent purge must not allocate empty audit history")
	authorization := processingstore.DerivativeRebuildAuthorization{
		SourceSHA256: otherSource, PurgedBuildID: other.ID, SupersedingBuildID: storetest.FakeHash("8e"),
		AuthorizedAt: "2026-08-23T16:20:00.000000000Z",
	}
	require.NoError(t, s.AuthorizeDerivativeRebuild(ctx, authorization))
	require.NoError(t, s.AuthorizeDerivativeRebuild(ctx, authorization))
	var authorizedSequence int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT operation_sequence_high_water
		FROM audit_authority WHERE singleton=1`).Scan(&authorizedSequence))
	assert.Equal(t, resultingSequence+1, authorizedSequence,
		"explicit suppression supersession is one idempotent audited transition")
	require.NoError(t, s.ValidateMetadata(ctx))
	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	require.NoError(t, restored.ValidateMetadata(ctx))
}

func TestPurgeDerivativesCollectsUnheadedGenerationOverRetainedBuild(t *testing.T) {
	t.Parallel()
	// Mutation caught: tying generation collection only to build deletion would
	// leak interrupted or superseded FTS projections whose builds stay live.
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "retained-build", Kind: processingstore.RenditionRootRetention,
		TargetKind: processingstore.RenditionRootBuild, TargetID: build.ID, FencingToken: 1,
		RecordedAt: "2026-08-23T17:00:00.000000000Z",
	}))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("88"))
	require.NoError(t, err)

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Zero(t, report.RemovedBuilds)
	assert.Equal(t, 1, report.RemovedLexicalGenerations)
	assert.Equal(t, 1, report.RemovedLexicalRows)
	var builds, generations int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM rendition_builds),
		(SELECT COUNT(*) FROM rendition_lexical_generations)`).Scan(&builds, &generations))
	assert.Equal(t, 1, builds)
	assert.Zero(t, generations)
	assert.NotEmpty(t, generation.ID)
}

func TestBlobInventoryResumeQueriesUseIndexedHashRange(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	after := fmt.Sprintf("%064x", 900)
	tests := []struct {
		name        string
		query       func(*string, int) (string, []any)
		index       string
		rangeClause string
	}{
		{name: "verify inventory", query: store.BlobHashesPageQuery,
			index: "sqlite_autoindex_blobs_1", rangeClause: "(hash>?)"},
		{name: "unreachable inventory", query: store.UnreachableBlobScanQuery,
			index: "sqlite_autoindex_blobs_1", rangeClause: "(hash>?)"},
		{name: "pack mapping inventory", query: store.UnreferencedMappingScanQuery,
			index: "blob_pack_entries_store_hash", rangeClause: "(store_id=? AND blob_hash>?)"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			query, args := test.query(&after, 3)
			rows, err := s.DB.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			require.NoError(t, err)
			defer func() { require.NoError(t, rows.Close()) }()
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, rows.Err())
			plan := strings.Join(details, "\n")
			assert.Contains(t, plan, "SEARCH")
			assert.Contains(t, plan, test.index)
			assert.Contains(t, plan, test.rangeClause)
		})
	}
}

func TestBlobHashesPageNearEndUsesResumeKey(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	tx, err := s.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	const totalBlobs = 20
	for i := range totalBlobs {
		storetest.MustExec(t, tx, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
			fmt.Sprintf("%064x", i), "2026-01-01T00:00:00.000000000Z")
	}
	require.NoError(t, tx.Commit())

	after := fmt.Sprintf("%064x", totalBlobs-5)
	hashes, more, err := s.BlobHashesPageFrom(t.Context(), &after, 3)
	require.NoError(t, err)
	assert.True(t, more)
	assert.Equal(t, []string{
		fmt.Sprintf("%064x", totalBlobs-4),
		fmt.Sprintf("%064x", totalBlobs-3),
		fmt.Sprintf("%064x", totalBlobs-2),
	}, hashes)
}

func TestUnreachableBlobPageDistinguishesEmptyStoredKeyFromStart(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	later := "1000000000000000000000000000000000000000000000000000000000000000"
	for _, hash := range []string{"", later} {
		storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
			hash, "2026-01-01T00:00:00.000000000Z")
	}

	first, err := s.UnreachableBlobsPageFrom(t.Context(), nil, 1)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	assert.Empty(t, first.Items[0].Hash)
	assert.Empty(t, first.HighWater)
	require.True(t, first.More)

	after := first.HighWater
	second, err := s.UnreachableBlobsPageFrom(t.Context(), &after, 1)
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	assert.Equal(t, later, second.Items[0].Hash)
	assert.False(t, second.More)
}

func TestUnreachableBlobScanBoundsExaminedLiveRun(t *testing.T) {
	t.Parallel()
	for _, liveCount := range []int{8, 800} {
		t.Run(fmt.Sprintf("live=%d", liveCount), func(t *testing.T) {
			s := storetest.New(t)
			for i := 1; i <= liveCount; i++ {
				storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("live-%03d", i),
					fmt.Sprintf("%064x", i), 1, "application/octet-stream")
			}
			unreachable := "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
				unreachable, "2026-01-01T00:00:00.000000000Z")

			page, err := s.UnreachableBlobsPageFrom(t.Context(), nil, 4)
			require.NoError(t, err)
			assert.Empty(t, page.Items)
			assert.Equal(t, 4, page.Examined)
			assert.Equal(t, fmt.Sprintf("%064x", 4), page.HighWater)
			require.True(t, page.More)

			var got []string
			totalExamined := page.Examined
			for page.More {
				after := page.HighWater
				page, err = s.UnreachableBlobsPageFrom(t.Context(), &after, 4)
				require.NoError(t, err)
				require.LessOrEqual(t, page.Examined, 4)
				totalExamined += page.Examined
				for _, candidate := range page.Items {
					got = append(got, candidate.Hash)
				}
			}
			assert.Equal(t, []string{unreachable}, got)
			assert.Equal(t, liveCount+1, totalExamined)
		})
	}
}

func TestUnreferencedMappingScanBoundsExaminedLiveRun(t *testing.T) {
	t.Parallel()
	for _, liveCount := range []int{8, 800} {
		t.Run(fmt.Sprintf("live=%d", liveCount), func(t *testing.T) {
			s := storetest.New(t)
			packID := pack.NewPackID()
			addTestPack(t, s, packID, int64(liveCount+1), int64((liveCount+1)*5),
				"2026-01-01T00:00:00.000000000Z")
			tx, err := s.DB.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			for i := 1; i <= liveCount; i++ {
				hash := fmt.Sprintf("%064x", i)
				storetest.MustExec(t, tx, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
					hash, "2026-01-01T00:00:00.000000000Z")
				storetest.MustExec(t, tx, `
					INSERT INTO blob_pack_entries
						(blob_hash, store_id, pack_id, pack_offset, stored_len, raw_len, flags, crc32c)
					VALUES (?, ?, ?, ?, 5, 1, 0, 0)`, hash, s.PrimaryStoreID, packID,
					pack.MinEntryOffset+int64(i-1)*32)
			}
			dangling := "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			storetest.MustExec(t, tx, `
				INSERT INTO blob_pack_entries
					(blob_hash, store_id, pack_id, pack_offset, stored_len, raw_len, flags, crc32c)
				VALUES (?, ?, ?, ?, 5, 1, 0, 0)`, dangling, s.PrimaryStoreID, packID,
				pack.MinEntryOffset+int64(liveCount)*32)
			require.NoError(t, tx.Commit())

			page, err := s.UnreferencedPackMappingsPage(t.Context(), nil, 4)
			require.NoError(t, err)
			assert.Empty(t, page.Items)
			assert.Equal(t, 4, page.Examined)
			assert.Equal(t, fmt.Sprintf("%064x", 4), page.HighWater)
			require.True(t, page.More)

			var got []string
			totalExamined := page.Examined
			for page.More {
				after := page.HighWater
				page, err = s.UnreferencedPackMappingsPage(t.Context(), &after, 4)
				require.NoError(t, err)
				require.LessOrEqual(t, page.Examined, 4)
				totalExamined += page.Examined
				got = append(got, page.Items...)
			}
			assert.Equal(t, []string{dangling}, got)
			assert.Equal(t, liveCount+1, totalExamined)
		})
	}
}

func TestBlobPageUsesHashKeysetAcrossDeletionAndLowerInsertion(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash05 := fmt.Sprintf("%064x", 5)
	hash10 := fmt.Sprintf("%064x", 10)
	hash20 := fmt.Sprintf("%064x", 20)
	hash30 := fmt.Sprintf("%064x", 30)
	for _, hash := range []string{hash10, hash20, hash30} {
		storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
			hash, "2026-01-01T00:00:00.000000000Z")
	}

	first, more, err := s.BlobsPage(ctx, "", 1)
	require.NoError(t, err)
	require.True(t, more)
	require.Len(t, first, 1)
	assert.Equal(t, hash10, first[0].Hash)

	require.NoError(t, s.DeleteBlobRows(ctx, []string{hash10, hash20}))
	storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
		hash05, "2026-01-01T00:00:00Z")

	resumed, more, err := s.BlobsPage(ctx, hash10, 10)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, resumed, 1)
	assert.Equal(t, hash30, resumed[0].Hash,
		"a resumed cycle neither revisits deletions nor admits a new lower hash")

	fresh, more, err := s.BlobsPage(ctx, "", 10)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, fresh, 2)
	assert.Equal(t, []string{hash05, hash30}, []string{fresh[0].Hash, fresh[1].Hash})
}

func TestSparseRepackPageUsesCanonicalLiveHashKeyset(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	for i, hash := range []string{
		fmt.Sprintf("%064x", 30), fmt.Sprintf("%064x", 10), fmt.Sprintf("%064x", 20),
	} {
		storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
			hash, "2026-01-01T00:00:00Z")
		packID := pack.NewPackID()
		addTestPack(t, s, packID, 3, 30, "2026-01-01T00:00:00.000000000Z")
		addTestPackEntry(t, s, hash, packID, pack.MinEntryOffset+int64(i)*32, 5, 1)
	}

	first, more, err := s.SparseRepackPage(ctx, "", 2,
		time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC), time.Nanosecond, 1)
	require.NoError(t, err)
	require.True(t, more)
	require.Len(t, first, 2)
	assert.Equal(t, fmt.Sprintf("%064x", 10), first[0].Hash)
	assert.Equal(t, fmt.Sprintf("%064x", 20), first[1].Hash)

	second, more, err := s.SparseRepackPage(ctx, first[1].Hash, 2,
		time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC), time.Nanosecond, 1)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, second, 1)
	assert.Equal(t, fmt.Sprintf("%064x", 30), second[0].Hash)
}

func TestUnreferencedPackMappingsPageIsCanonicalAndBounded(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	packID := pack.NewPackID()
	addTestPack(t, s, packID, 4, 40, "2026-01-01T00:00:00.000000000Z")
	for i, hash := range []string{
		fmt.Sprintf("%064x", 40), fmt.Sprintf("%064x", 10),
		fmt.Sprintf("%064x", 30), fmt.Sprintf("%064x", 20),
	} {
		addTestPackEntry(t, s, hash, packID, pack.MinEntryOffset+int64(i)*32, 5, 1)
	}

	first, err := s.UnreferencedPackMappingsPage(ctx, nil, 2)
	require.NoError(t, err)
	assert.True(t, first.More)
	assert.Equal(t, []string{fmt.Sprintf("%064x", 10), fmt.Sprintf("%064x", 20)}, first.Items)

	removed, err := s.DeleteUnreferencedPackMappings(ctx, first.Items)
	require.NoError(t, err)
	assert.Equal(t, int64(2), removed)
	second, err := s.UnreferencedPackMappingsPage(ctx, &first.HighWater, 2)
	require.NoError(t, err)
	assert.False(t, second.More)
	assert.Equal(t, []string{fmt.Sprintf("%064x", 30), fmt.Sprintf("%064x", 40)}, second.Items)

	storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`, second.Items[0], corestore.NowRFC3339())
	removed, err = s.DeleteUnreferencedPackMappings(ctx, second.Items)
	require.NoError(t, err)
	assert.Equal(t, int64(1), removed, "a concurrently restored authority row protects its mapping")
}

func TestDeadPackUsagePageIsBounded(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for range 4 {
		addTestPack(t, s, pack.NewPackID(), 1, 20, "2026-01-01T00:00:00.000000000Z")
	}

	page, more, err := s.DeadPackUsagePage(t.Context(), 3)
	require.NoError(t, err)
	assert.True(t, more)
	assert.Len(t, page, 3)
}

func TestSparseRepackScanBoundsExaminedIneligiblePacks(t *testing.T) {
	t.Parallel()
	for _, total := range []int{8, 800} {
		t.Run(fmt.Sprintf("packs=%d", total), func(t *testing.T) {
			s := storetest.New(t)
			for i := range total {
				hash := fmt.Sprintf("%064x", i+1)
				packID := pack.NewPackID()
				storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
					hash, "2026-01-01T00:00:00.000000000Z")
				addTestPack(t, s, packID, 1, 5, "2026-01-01T00:00:00.000000000Z")
				addTestPackEntry(t, s, hash, packID, pack.MinEntryOffset, 5, 1)
			}

			page, err := s.SparseRepackScanPage(t.Context(), "", "", 4,
				time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC), time.Nanosecond, 1)
			require.NoError(t, err)
			assert.Len(t, page.Items, 4)
			assert.True(t, page.More)
			for _, item := range page.Items {
				assert.False(t, item.Eligible)
			}
			continued, err := s.SparseRepackScanPage(t.Context(),
				page.Items[len(page.Items)-1].Hash, page.Items[len(page.Items)-1].Usage.PackID, 4,
				time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC), time.Nanosecond, 1)
			require.NoError(t, err)
			require.Len(t, continued.Items, 4)
			assert.NotEqual(t, page.Items[0].Usage.PackID, continued.Items[0].Usage.PackID)
			assert.Equal(t, total > 8, continued.More)
		})
	}
}

func TestSparseRepackScanIncludesExactlyHalfLiveEvenPack(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	hash := fmt.Sprintf("%064x", 1)
	packID := pack.NewPackID()
	storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
		hash, "2026-01-01T00:00:00.000000000Z")
	addTestPack(t, s, packID, 2, 10, "2026-01-01T00:00:00.000000000Z")
	addTestPackEntry(t, s, hash, packID, pack.MinEntryOffset, 5, 1)

	page, err := s.SparseRepackScanPage(t.Context(), "", "", 1,
		time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC), time.Nanosecond, 1)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.True(t, page.Items[0].Eligible,
		"one live entry in a two-entry pack is exactly half live")
}

func TestSparseRepackScanKeyStaysStableWhenEarlierPackLosesLiveness(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	packIDs := []string{pack.NewPackID(), pack.NewPackID()}
	slices.Sort(packIDs)
	hashes := []string{
		"1000000000000000000000000000000000000000000000000000000000000000",
		"2000000000000000000000000000000000000000000000000000000000000000",
	}
	for i, packID := range packIDs {
		storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
			hashes[i], "2026-01-01T00:00:00.000000000Z")
		addTestPack(t, s, packID, 3, 30, "2026-01-01T00:00:00.000000000Z")
		addTestPackEntry(t, s, hashes[i], packID, pack.MinEntryOffset, 5, 1)
	}

	first, err := s.SparseRepackScanPage(t.Context(), "", "", 1,
		time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC), time.Nanosecond, 1)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.True(t, first.More)
	assert.Equal(t, packIDs[0], first.Items[0].Usage.PackID)
	assert.Equal(t, hashes[0], first.Items[0].Hash)

	storetest.MustExec(t, s.DB, `DELETE FROM blobs WHERE hash = ?`, hashes[0])
	var retainedScanHash string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT scan_hash FROM blob_packs WHERE pack_id = ?`, packIDs[0]).Scan(&retainedScanHash))
	assert.Equal(t, hashes[0], retainedScanHash)
	second, err := s.SparseRepackScanPage(t.Context(), first.Items[0].Hash,
		first.Items[0].Usage.PackID, 1,
		time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC), time.Nanosecond, 1)
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	assert.Equal(t, packIDs[1], second.Items[0].Usage.PackID,
		"the continuation key is immutable even when the earlier pack becomes dead")
}

func TestPackScanHashDoesNotChangeAfterPackCreation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	packID := pack.NewPackID()
	originalHash := "8000000000000000000000000000000000000000000000000000000000000000"
	laterHash := "1000000000000000000000000000000000000000000000000000000000000000"
	for _, hash := range []string{originalHash, laterHash} {
		storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
			hash, "2026-01-01T00:00:00.000000000Z")
	}
	addTestPack(t, s, packID, 2, 10, "2026-01-01T00:00:00.000000000Z", originalHash)
	addTestPackEntry(t, s, originalHash, packID, pack.MinEntryOffset, 5, 1)
	addTestPackEntry(t, s, laterHash, packID, pack.MinEntryOffset+32, 5, 1)

	var scanHash string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT scan_hash FROM blob_packs WHERE pack_id = ?`, packID).Scan(&scanHash))
	assert.Equal(t, originalHash, scanHash,
		"an established pack scan key remains immutable when mappings change")
}

func TestRepackSelectionQueriesUseSummaryIndexes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	tests := []struct {
		name      string
		query     string
		args      []any
		wantIndex string
	}{
		{name: "dead", query: s.DeadPackUsagePageSQL(), args: []any{2},
			wantIndex: "blob_packs_dead_scan"},
		{name: "sparse", query: s.SparseRepackScanPageSQL(), args: []any{"", "", "", 2},
			wantIndex: "blob_packs_live_scan"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows, err := s.DB.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+test.query, test.args...)
			require.NoError(t, err)
			defer func() { require.NoError(t, rows.Close()) }()
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, rows.Err())
			plan := strings.Join(details, "\n")
			assert.Contains(t, plan, test.wantIndex)
			assert.NotContains(t, plan, "blob_pack_entries")
			assert.NotContains(t, plan, "USE TEMP B-TREE")
		})
	}
}

func TestUnreachableBlobs(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	live := storetest.MustFile(t, s, s.RootID(), "live.txt", storetest.FakeHash("a1"), 1, "text/plain")
	trashed := storetest.MustFile(t, s, s.RootID(), "trashed.txt", storetest.FakeHash("b2"), 1, "text/plain")
	gone := storetest.MustFile(t, s, s.RootID(), "gone.txt", storetest.FakeHash("c3"), 1, "text/plain")

	// Replacing the current pointer leaves the original version as a root.
	storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 9, ?)`,
		storetest.FakeHash("d4"), "2026-01-01T00:00:00.000000000Z")
	storetest.MustExec(t, s.DB, `INSERT INTO content_versions (
			version_id, node_id, blob_hash, size, recorded_at, node_revision,
			introduced_operation_id, transition_kind
		) VALUES ('44444444-4444-4444-8444-444444444444', ?, ?, 9, ?, 2,
			'dddddddd-dddd-4ddd-8ddd-dddddddddddd', 'content_replace')`,
		live.ID, storetest.FakeHash("d4"), "2026-01-01T00:00:00.000000000Z")
	storetest.MustExec(t, s.DB, `UPDATE nodes SET current_version_id =
		'44444444-4444-4444-8444-444444444444', revision = 2 WHERE id = ?`, live.ID)

	// Nothing unreachable yet.
	un, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.Empty(t, un)

	// Trashed-but-not-emptied stays reachable.
	storetest.MustTrash(t, s, trashed.ID, -1)
	un, err = s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.Empty(t, un)

	// Hard-deleting a node makes its blob unreachable.
	storetest.MustTrash(t, s, gone.ID, -1)
	// Only 'gone' and 'trashed' are in the trash; empty just 'gone' by
	// deleting it directly (EmptyTrash cutoffs are time-based).
	storetest.MustExec(t, s.DB, `DELETE FROM nodes WHERE id = ?`, gone.ID)

	un, err = s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	require.Len(t, un, 1)
	assert.Equal(t, storetest.FakeHash("c3"), un[0].Hash)
}

func TestUnreachableBlobsKeepsRenditionBuildBytesReachable(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedRenditionCatalogVersions(t, s)
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))

	// Remove every content-version reference so the rendition build and its
	// artifacts are the only remaining authority for these three blobs.
	storetest.MustExec(t, s.DB, `DELETE FROM nodes WHERE parent_id IS NOT NULL`)
	orphan := storetest.FakeHash("f9")
	storetest.MustExec(t, s.DB, `INSERT INTO blobs(hash,size,created_at) VALUES(?,1,?)`,
		orphan, "2026-01-01T00:00:00.000000000Z")

	unreachable, err := s.UnreachableBlobs(t.Context())
	require.NoError(t, err)
	require.Len(t, unreachable, 1)
	assert.Equal(t, orphan, unreachable[0].Hash)

	page, err := s.UnreachableBlobsPageFrom(t.Context(), nil, 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, orphan, page.Items[0].Hash)
}

func TestDeleteBlobRows(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	packID := pack.NewPackID()

	storetest.MustExec(t, s.DB, `INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
		storetest.FakeHash("a1"), "2026-01-01T00:00:00Z")
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_packs(store_id,pack_id,entry_count,stored_bytes,created_at)
		VALUES(?,?,1,32,?)`,
		s.PrimaryStoreID, packID, "2026-01-01T00:00:00Z",
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_pack_entries(
			blob_hash,store_id,pack_id,pack_offset,stored_len,raw_len,flags,crc32c
		) VALUES(?,?,?,?,1,1,0,0)`,
		storetest.FakeHash("a1"), s.PrimaryStoreID, packID, pack.MinEntryOffset,
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,stored_size,pack_eligible
		) VALUES(?,?,?,'packed',1,1)`,
		storetest.FakeHash("a1"), s.PrimaryStoreID, "30000000-0000-4000-8000-000000000001",
	)
	storetest.MustExec(t, s.DB, `INSERT INTO extracted_text (blob_hash, extractor, extractor_version, status, attempts, text, extracted_at)
		 VALUES (?, 'plain-text', 1, 'ok', 1, 'searchable', ?)`,
		storetest.FakeHash("a1"), "2026-01-01T00:00:00Z")
	storetest.MustExec(t, s.DB, `INSERT INTO content_index(row_id,blob_hash,extractor,text)
		SELECT rowid,blob_hash,extractor,text FROM extracted_text WHERE blob_hash=?`, storetest.FakeHash("a1"))

	require.NoError(t, s.DeleteBlobRows(ctx, []string{storetest.FakeHash("a1")}))

	var n int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM blobs`).Scan(&n))
	assert.Equal(t, 0, n)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM extracted_text`).Scan(&n))
	assert.Equal(t, 0, n)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM content_fts`).Scan(&n))
	assert.Equal(t, 0, n)
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM blob_pack_entries WHERE blob_hash=?`,
		storetest.FakeHash("a1"),
	).Scan(&n))
	assert.Equal(t, 1, n, "dead packed entries remain cataloged until repack")
	var liveEntries int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT live_entries FROM blob_packs WHERE store_id=? AND pack_id=?`,
		s.PrimaryStoreID, packID,
	).Scan(&liveEntries))
	assert.Zero(t, liveEntries)
}

func TestAllBlobs(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	storetest.MustFile(t, s, s.RootID(), "b.txt", storetest.FakeHash("b2"), 2, "text/plain")
	storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("a1"), 1, "text/plain")

	blobs, err := s.AllBlobs(ctx)
	require.NoError(t, err)
	require.Len(t, blobs, 2)
	assert.Equal(t, storetest.FakeHash("a1"), blobs[0].Hash) // hash-ordered
	assert.Equal(t, int64(1), blobs[0].Size)
}

func TestSelectedDerivativePurgeLeavesUnrelatedGarbageForGC(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	unrelated := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, unrelated))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("fa"))
	require.NoError(t, err)
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "expired-unrelated-worker", Kind: processingstore.RenditionRootWorkerLease,
		TargetKind: processingstore.RenditionRootBuild, TargetID: unrelated.ID, FencingToken: 1,
		RecordedAt: "2020-01-01T00:00:00.000000000Z", ExpiresAt: "2020-01-02T00:00:00.000000000Z",
	}))
	selected := storetest.CloneCatalogBuild(unrelated)
	selected.ID = storetest.CatalogBuildReplacement
	require.NoError(t, s.StageRenditionBuild(ctx, selected))
	request := processingstore.PurgeRequest{BuildIDs: []string{selected.ID}}
	before, err := s.DerivativePurgeFingerprint(ctx, request)
	require.NoError(t, err)
	staged := storetest.FakeHash("fb")
	require.NoError(t, s.RecordRenditionBlob(ctx, staged, 12, corestore.BlobPhysical{Created: true, Encoding: "raw", StoredBytes: 12}))
	after, err := s.DerivativePurgeFingerprint(ctx, request)
	require.NoError(t, err)
	require.Equal(t, before, after)
	report, err := s.PurgeDerivatives(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedBuilds)
	assert.Zero(t, report.ExpiredRootsRemoved)
	assert.NotContains(t, report.PhysicalDerivativeBlobsPendingGC, staged)
	var builds, generations, activeRoots int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
 (SELECT COUNT(*) FROM rendition_builds WHERE build_id=?),
 (SELECT COUNT(*) FROM rendition_lexical_generations WHERE generation_id=?),
 (SELECT active FROM current_rendition_roots WHERE root_id='expired-unrelated-worker')`,
		unrelated.ID, generation.ID).Scan(&builds, &generations, &activeRoots))
	assert.Equal(t, 1, builds)
	assert.Equal(t, 1, generations)
	assert.Equal(t, 1, activeRoots)
	// The separate ordinary GC pass still reclaims abandoned work.
	report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedBuilds)
	assert.Contains(t, report.PhysicalDerivativeBlobsPendingGC, staged)
}

func TestSelectedDerivativePurgeLeavesUnrelatedEmbeddingArtifactsForGC(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	ctx := t.Context()
	selected := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, "original_file", "optional", "")
	require.NoError(t, s.StageEmbeddingSet(ctx, selected))
	other := storetest.MustFile(t, s, s.RootID(), "unrelated.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	unrelated := storetest.EmbeddingSetFixture(t.Context(), s, other.CurrentVersionID, profile.Fingerprint, "original_file", "optional", "")
	require.NoError(t, s.StageEmbeddingSet(ctx, unrelated))
	storetest.MustReplace(t, s, other.ID, corestore.UnconditionalRev, storetest.FakeHash("fd"), 20, "application/pdf")
	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versionID}})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedEmbeddingSets)
	var remaining int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
 (SELECT COUNT(*) FROM embedding_sets WHERE embedding_set_id=?) +
 (SELECT COUNT(*) FROM embedding_input_generations WHERE generation_id=?) +
 (SELECT COUNT(*) FROM embedding_vector_sets WHERE vector_set_id=?)`,
		unrelated.ID, unrelated.InputGeneration.ID, unrelated.VectorSet.ID).Scan(&remaining))
	assert.Equal(t, 3, remaining)
	report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedEmbeddingSets)
	assert.Equal(t, 1, report.RemovedEmbeddingInputGenerations)
	assert.Equal(t, 1, report.RemovedEmbeddingVectorSets)
}

func TestAllDerivativePurgeCollectsVectorsAfterVersionPrune(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	ctx := t.Context()
	set := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, "original_file", "optional", "")
	require.NoError(t, s.StageEmbeddingSet(ctx, set))
	version := storetest.MustVersion(t, s, versionID)
	node, _ := storetest.MustReplace(t, s, version.NodeID, corestore.UnconditionalRev, storetest.FakeHash("fe"), 20, "application/pdf")
	_, err := s.PruneContentVersions(ctx, node.ID, node.Revision, store.VersionPruneSelector{VersionIDs: []string{versionID}}, true)
	require.NoError(t, err)
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, processingstore.CurrentRenditionRoot{
		ID: "expired-vector-reader", Kind: processingstore.RenditionRootReaderLease,
		TargetKind: processingstore.RenditionRootEmbeddingVectorSet, TargetID: set.VectorSet.ID, FencingToken: 1,
		RecordedAt: "2020-01-01T00:00:00.000000000Z", ExpiresAt: "2020-01-02T00:00:00.000000000Z",
	}))
	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	assert.Zero(t, report.RemovedEmbeddingSets, "version pruning already removed the owning set")
	assert.Equal(t, 1, report.RemovedEmbeddingVectorSets)
	assert.Contains(t, report.PhysicalDerivativeBlobsPendingGC, set.VectorSet.PayloadBlobHash)
}

// Metadata JSONL keeps a superseded lexical generation while a durable root
// holds it, but not the marker that lets publication collect it. Import must
// mark it again, or releasing the root leaves it behind until a purge.
func TestImportedSupersededLexicalGenerationIsCollectedAfterRootRelease(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	selected := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "superseded phrase")
	require.NoError(t, s.StageRenditionBuild(ctx, selected))
	replacement, replacementVersion := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("be"), "current phrase",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, replacement))
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: selected.ID, Profile: profile, AttachedAt: "2026-08-23T13:30:00.000000000Z",
	}))
	superseded, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	root := processingstore.CurrentRenditionRoot{
		ID: "superseded-audit", Kind: processingstore.RenditionRootAudit,
		TargetKind: processingstore.RenditionRootLexicalGeneration, TargetID: superseded.ID,
		FencingToken: 1, RecordedAt: "2026-08-23T13:31:00.000000000Z",
	}
	require.NoError(t, s.PutCurrentRenditionRoot(ctx, root))
	current, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("bf"))
	require.NoError(t, err)
	replacementAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: replacementVersion,
		BuildID: replacement.ID, Profile: profile, AttachedAt: "2026-08-23T13:32:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, replacementAttachment,
		corestore.RenditionHeadRecord{
			ContentVersionID: replacementVersion, ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID: replacementAttachment.ID, PublishedAt: "2026-08-23T13:33:00.000000000Z",
		}, current.ID))

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	countGeneration := func(id string) int {
		var count int
		require.NoError(t, restored.DB.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM rendition_lexical_generations WHERE generation_id=?`, id).Scan(&count))
		return count
	}
	require.Equal(t, 1, countGeneration(superseded.ID), "the durable root keeps the generation in JSONL")

	released, err := restored.ReleaseCurrentRenditionRoot(ctx, root.ID, root.FencingToken)
	require.NoError(t, err)
	require.True(t, released)
	var removed int
	require.NoError(t, restored.WithStorageTx(ctx, func(tx *sql.Tx) error {
		removed, err = restored.CollectSupersededLexicalGenerationsTx(ctx, tx)
		return err
	}))
	assert.Equal(t, 1, removed)
	assert.Zero(t, countGeneration(superseded.ID))
	assert.Equal(t, 1, countGeneration(current.ID), "the head is never collected")
}

func TestPostCutoverPurgePreservesSearchSnapshots(t *testing.T) {
	t.Parallel()
	t.Run("pinned reader reimport", func(t *testing.T) {
		ctx := t.Context()
		s := storetest.New(t)
		storetest.SeedLegacyMigrationRow(t, s, "a.txt", "a1", peoplestore.ExtractionResult{
			Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "aauthority",
		})
		_, err := s.MigrateLegacyPlainText(ctx)
		require.NoError(t, err)
		first, err := s.AcquireLexicalGeneration(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, first.Release()) })
		firstMembers, err := photostore.LexicalGenerationBuildIDsTx(ctx, s.DB, first.Generation.ID)
		require.NoError(t, err)
		require.Len(t, firstMembers, 1)
		b, err := s.CreateFile(ctx, s.RootID(), "b.txt", storetest.FakeHash("b1"), 10, "text/plain")
		require.NoError(t, err)
		extraction := peoplestore.ExtractionResult{
			BlobHash: b.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
			Status: processingstore.ExtractionOK, Text: "bauthority",
		}
		require.NoError(t, s.RecordExtraction(ctx, extraction))
		lease, err := s.AcquireLexicalGeneration(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lease.Release()) })
		before, err := photostore.LexicalGenerationBuildIDsTx(ctx, s.DB, lease.Generation.ID)
		require.NoError(t, err)
		require.Len(t, before, 2)
		replaced, _, err := s.ReplaceContent(ctx, b.ID, b.Revision, storetest.FakeHash("b2"), 10, "application/octet-stream")
		require.NoError(t, err)
		_, err = s.PruneContentVersions(ctx, b.ID, replaced.Revision, store.VersionPruneSelector{AllPrior: true}, true)
		require.NoError(t, err)
		_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
		require.NoError(t, err)
		head, err := s.ActiveLexicalGeneration(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, head.BuildCount)
		_, err = s.CreateFile(ctx, s.RootID(), "reimport.txt", extraction.BlobHash, 10, "text/plain")
		require.NoError(t, err)
		require.NoError(t, s.RecordExtraction(ctx, extraction))
		hits, _, err := s.SearchPage(ctx, "bauthority", 20)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Equal(t, "/reimport.txt", hits[0].Path)
		assert.Equal(t, querystore.SearchMatchContent, hits[0].Match)
		members, err := photostore.LexicalGenerationBuildIDsTx(ctx, s.DB, lease.Generation.ID)
		require.NoError(t, err)
		assert.Equal(t, before, members)
		members, err = photostore.LexicalGenerationBuildIDsTx(ctx, s.DB, first.Generation.ID)
		require.NoError(t, err)
		assert.Equal(t, firstMembers, members, "the first reader keeps exactly A")
	})
	t.Run("purge without reader", func(t *testing.T) {
		ctx := t.Context()
		s := storetest.New(t)
		for _, name := range []string{"a", "b"} {
			storetest.SeedLegacyMigrationRow(t, s, name+".txt", name+"1", peoplestore.ExtractionResult{
				Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: name + "authority",
			})
		}
		_, err := s.MigrateLegacyPlainText(ctx)
		require.NoError(t, err)
		fresh, err := s.CreateFile(ctx, s.RootID(), "c.txt", storetest.FakeHash("c1"), 10, "text/plain")
		require.NoError(t, err)
		require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
			BlobHash: fresh.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
			Status: processingstore.ExtractionOK, Text: "cauthority",
		}))
		hits, _, err := s.SearchPage(ctx, "cauthority", 20)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.Equal(t, "/c.txt", hits[0].Path)
		_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{fresh.CurrentVersionID}})
		require.NoError(t, err)
		hits, _, err = s.SearchPage(ctx, "cauthority", 20)
		require.NoError(t, err)
		require.Empty(t, hits)
		for _, name := range []string{"a", "b"} {
			hits, _, err := s.SearchPage(ctx, name+"authority", 20)
			require.NoError(t, err)
			require.Len(t, hits, 1)
			assert.Equal(t, "/"+name+".txt", hits[0].Path)
			assert.Equal(t, querystore.SearchMatchContent, hits[0].Match)
		}
	})
}
