package photostore_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func checkPhotoReviewRepresentatives(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	ids := storetest.BurstPhotos(t, s, 3)
	request := bestShotRequest(t, s, ids)
	request.Decision = "all"
	receipt := mustDecideStack(t, s, request)
	for _, id := range ids {
		asset := storetest.MustAsset(t, s, id)
		require.Equal(t, "pick", asset.Files[0].Flag)
	}
	mustUndoAuthored(t, s, receipt.ReceiptID)
	choose := func(id string) photostore.PhotoAuthoredReceipt {
		request := bestShotRequest(t, s, ids)
		request.Decision, request.CurrentID = "representative", id
		receipt := mustDecideStack(t, s, request)
		return receipt
	}
	first := choose(ids[0])
	second := choose(ids[1])
	require.EqualValues(t, 1, *first.Representatives[0].After)
	require.EqualValues(t, 2, *second.Representatives[0].After)
	undo := mustUndoAuthored(t, s, second.ReceiptID)
	require.Nil(t, undo.Representatives[0].After)
	third := choose(ids[1])
	require.EqualValues(t, 3, *third.Representatives[0].After, "undo never reuses an issued rank")
	_, err := s.UndoPhotoAuthored(ctx, undo.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	for _, id := range ids {
		asset := storetest.MustAsset(t, s, id)
		require.Empty(t, asset.Files[0].Flag, "representative choices leave file flags alone")
	}
	// Asset revisions participate in the export input even when flags did not change.
	storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: ids[:1]}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(3)}})
	file := bestShotPreparation(t, s, ids[:1]).Targets[0].FileID
	work, run, err := s.ClassifyPhotoXMP(ctx, file)
	require.NoError(t, err)
	require.True(t, run)
	plan, _ := photostore.PlanPhotoXMP(work, work.Steps(), "")
	plan.Packet = vaultrecord.PhotoXMPPacket{Rating: 3, Present: vaultrecord.PhotoConfirmedRating, Keywords: []string{}}
	plan.Write = true
	_, err = s.PublishPhotoXMP(ctx, plan, storetest.FakeHash("d4"), 8, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 8, Created: true})
	require.NoError(t, err)
	_, run, err = s.ClassifyPhotoXMP(ctx, file)
	require.NoError(t, err)
	require.False(t, run)
	target := photostore.PhotoSidecarTarget{FileID: file, NodeID: work.Node.ID, AssetID: ids[0]}
	require.NotContains(t, storetest.XMPTargets(t, s), target)
	choice := choose(ids[0])
	_, run, err = s.ClassifyPhotoXMP(ctx, file)
	require.NoError(t, err)
	require.True(t, run)
	require.Contains(t, storetest.XMPTargets(t, s), target)
	mustUndoAuthored(t, s, choice.ReceiptID)
	require.Contains(t, storetest.XMPTargets(t, s), target)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	audited := choose(ids[2])
	storetest.CheckRetentionMetadata(t, s)
	mustUndoAuthored(t, s, audited.ReceiptID)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoReviewHidden(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	ids := storetest.BurstPhotos(t, s, 2)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	for _, id := range ids {
		asset := storetest.MustAsset(t, s, id)
		storetest.MustHideAsset(t, s, id, asset.Revision, true)
	}
	groups, unavailable, _, _, err := s.PhotoStackGroups(ctx, ids, true, "")
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	require.Empty(t, groups)
	require.Empty(t, unavailable)
	token, _, err := s.UnlockPhotoHidden(ctx, "synthetic-passcode")
	require.NoError(t, err)
	unlocked := photostore.WithPhotoHiddenToken(ctx, token)
	groups, unavailable, _, _, err = s.PhotoStackGroups(unlocked, ids, true, "")
	require.NoError(t, err)
	require.Equal(t, [][]string{ids}, groups)
	require.Empty(t, unavailable)
	request := photostore.PhotoStackDecision{BurstGapSeconds: 2, Hidden: true, AssetIDs: ids, CurrentID: ids[0], Decision: "current",
		Targets: storetest.PreparedPhotoTargets(unlocked, t, s, photostore.PhotoSetSelection{AssetIDs: ids, Hidden: true})}
	receipt, err := s.DecidePhotoStack(unlocked, request)
	require.NoError(t, err)
	require.NoError(t, s.LockPhotoHidden(ctx))
	_, err = s.UndoPhotoAuthored(unlocked, receipt.ReceiptID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, err = s.DecidePhotoStack(unlocked, request)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	unlocked = storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	_, err = s.UndoPhotoAuthored(unlocked, receipt.ReceiptID)
	require.NoError(t, err)
	for _, id := range ids {
		asset, err := s.PhotoAssetByID(unlocked, id)
		require.NoError(t, err)
		require.Empty(t, asset.Files[0].Flag)
	}
}

func checkPhotoReviewRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, operation := range []string{"current", "best-shots", "representative", "undo"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			setup, owner, login := storetest.NewTemplateDatabase(t)
			s := storetest.OpenPostgresStore(t, owner, login)
			ctx := t.Context()
			ids := storetest.BurstPhotos(t, s, 2)
			if operation == "best-shots" {
				seedBestShots(t, s, ids)
			}
			storetest.SeedInitialAuditAuthority(t, s, s.RootID())
			request := bestShotRequest(t, s, ids)
			if operation != "best-shots" {
				request.Decision = operation
			}
			var undoID string
			if operation == "undo" {
				request.Decision = "representative"
				receipt := mustDecideStack(t, s, request)
				undoID = receipt.ReceiptID
			}
			before := bestShotPreparation(t, s, ids)
			burst, err := audithistory.PhotoBurstSettingsTx(ctx, s.DB)
			require.NoError(t, err)
			queue := storetest.XMPTargets(t, s)
			var receipts int
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts`).Scan(&receipts))
			var role string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
			_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.photo_change_receipts FROM "+pgx.Identifier{role}.Sanitize())
			require.NoError(t, err)
			events := storetest.WatchPhotoChanges(t, s)
			if operation == "undo" {
				_, err = s.UndoPhotoAuthored(ctx, undoID)
			} else {
				_, err = s.DecidePhotoStack(ctx, request)
			}
			require.ErrorContains(t, err, "permission denied for table photo_change_receipts")
			require.Empty(t, events)
			require.Equal(t, before, bestShotPreparation(t, s, ids))
			afterBurst, err := audithistory.PhotoBurstSettingsTx(ctx, s.DB)
			require.NoError(t, err)
			require.Equal(t, burst, afterBurst)
			require.Equal(t, queue, storetest.XMPTargets(t, s))
			var after int
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts`).Scan(&after))
			require.Equal(t, receipts, after)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func checkPhotoReviewSnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ids := storetest.BurstPhotos(t, s, 2)
	asset := storetest.MustAsset(t, s, ids[1])
	var writeErr error
	reader := storetest.PostgresSnapshotReader(t, s, func() {
		_, writeErr = s.SetPhotoAssetExcluded(t.Context(), asset.ID, asset.Revision, true)
	})
	groups, unavailable, _, _, err := reader.PhotoStackGroups(t.Context(), ids, false, "")
	require.NoError(t, err)
	require.NoError(t, writeErr)
	require.Equal(t, [][]string{ids}, groups)
	require.Empty(t, unavailable)
	groups, unavailable, _, _, err = s.PhotoStackGroups(t.Context(), ids, false, "")
	require.NoError(t, err)
	require.Empty(t, groups)
	require.Equal(t, ids[1:], unavailable)
}

func checkPhotoReviewRetainedVectorsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	source := storetest.New(t)
	source.Vault = s.Vault
	_, err := source.WriteDB.ExecContext(t.Context(), `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	f := storetest.SeedImageEmbeddingCatalog(t, source)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, f.S, "cli", "synthetic vector grouping")
	var ids []string
	index := storetest.NewCursorIndexFixture(f)
	for i := range 2 {
		id := storetest.StackPhoto(t, f.S, run, fmt.Sprintf("/photos/frame-%d.jpg", i), fmt.Sprintf("2024-06-10T12:00:%02dZ", i*10), document.SourceMetadataPrecisionSecond)
		ids = append(ids, id)
		index.Publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
	}
	tables := append(slices.Clone(storetest.PostgresEnrollmentCatalogs), "photo_source_claims", "photo_timeline")
	storetest.CopyStoreCatalogFixture(t, f.S, setup, tables)
	// PostgreSQL builds its own index from the copied membership.
	vectors := make(map[string][][]float32, len(index.Vectors))
	for i, set := range index.Vectors {
		vectors[index.Checksums[i]] = set.Vectors
	}
	storetest.PublishVectorIndexForTest(t, s, index.Space, time.Now().UTC(), storetest.VectorIndexPublish{Vectors: vectors})
	events := storetest.WatchPhotoChanges(t, s)
	groups, unavailable, _, _, err := s.PhotoStackGroups(ctx, ids, false, "")
	require.NoError(t, err)
	require.Empty(t, unavailable)
	require.Equal(t, [][]string{ids}, groups, "ten-second-separated frames require the retained vectors to group")
	require.Empty(t, events, "photo browsing must not emit photo change signals for temporary vector reader leases")
	request := bestShotRequest(t, s, ids)
	request.Decision = "current"
	mustDecideStack(t, s, request)
	requirePhotoSignal(t, events, "photo stack decision must still signal photo subscribers")

	// Reopening readers inside decidePhotoStack's PostgreSQL write transaction
	// after a concurrent image-index head replacement must not self-deadlock on
	// the advisory writer lock.
	staleReader, err := s.NewPhotoStackVectorReader(ctx, s.DB)
	require.NoError(t, err)
	defer func() { require.NoError(t, staleReader.Close(ctx)) }()
	replaced := storetest.PublishVectorIndexForTest(t, s, index.Space, time.Now().UTC().Add(500*time.Millisecond), storetest.VectorIndexPublish{
		Owner: "photo-review-replacement", Rebuild: true, Vectors: vectors,
	})
	require.NotEqual(t, staleReader.Heads[index.Space], replaced.ID)
	replaceReq := bestShotRequest(t, s, ids)
	replaceReq.Decision = "all"
	decideCtx, cancelDecide := context.WithTimeout(ctx, 10*time.Second)
	defer cancelDecide()
	_, err = s.DecidePhotoStackWith(decideCtx, replaceReq, staleReader)
	require.NoError(t, err, "decidePhotoStack must reopen changed image heads inside its write transaction without deadlocking")
	// An index that lost its vectors falls back to capture-time grouping,
	// reports damaged integrity, and recovers vector grouping once rebuilt.
	before, err := s.ActiveVectorIndexGeneration(ctx, index.Space)
	require.NoError(t, err)
	intact, err := s.VectorIndexGenerationIntact(ctx, before.ID)
	require.NoError(t, err)
	require.True(t, intact)
	var chunks string
	require.NoError(t, setup.QueryRowContext(ctx, `SELECT 'documents_vectors.vector_store_chunks_g'||id FROM documents.vector_store_generations WHERE state='active'`).Scan(&chunks))
	_, err = setup.ExecContext(ctx, `DELETE FROM `+chunks)
	require.NoError(t, err)
	intact, err = s.VectorIndexGenerationIntact(ctx, before.ID)
	require.NoError(t, err)
	require.False(t, intact, "deleting stored chunks must mark the published generation damaged")
	groups, unavailable, _, _, err = s.PhotoStackGroups(ctx, ids, false, "")
	require.NoError(t, err)
	require.Empty(t, groups)
	require.Empty(t, unavailable)
	recovered := storetest.PublishVectorIndexForTest(t, s, index.Space, time.Now().UTC().Add(time.Second), storetest.VectorIndexPublish{
		Owner: "photo-review-recovery", Rebuild: true, Vectors: vectors,
	})
	require.NotEqual(t, before.ID, recovered.ID)
	intact, err = s.VectorIndexGenerationIntact(ctx, recovered.ID)
	require.NoError(t, err)
	require.True(t, intact)
	groups, unavailable, _, _, err = s.PhotoStackGroups(ctx, ids, false, "")
	require.NoError(t, err)
	require.Empty(t, unavailable)
	require.Equal(t, [][]string{ids}, groups, "rebuilding after vector loss must restore vector-based photo grouping")
}
