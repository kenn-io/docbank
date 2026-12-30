package photostore_test

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func checkPhotoXMPPublication(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "capture.jpg")
	file := asset.Files[0]
	storetest.PublishXMPOrientation(t, s, file.NodeID, storetest.FakeHash("ee"))
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("River"), Rating: new(3)}}})
	work, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.True(t, run)
	require.Nil(t, work.Sidecar)
	plan := photostore.PhotoXMPPlan{Work: work, Values: work.Original.Authored(), Keywords: []string{}, Packet: vaultrecord.PhotoXMPPacket{Rating: 3, Caption: "River", Present: vaultrecord.PhotoConfirmedRating | vaultrecord.PhotoConfirmedCaption, Keywords: []string{}}, Write: true}
	_, err = s.PublishPhotoXMP(ctx, plan, storetest.FakeHash("b2"), 12, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 12})
	require.NoError(t, err)
	require.Equal(t, photostore.PhotoXMPStateSynced, storetest.XMPState(t, s, file.ID).State)
	require.Empty(t, storetest.XMPTargets(t, s))
	_, err = s.PublishPhotoXMP(ctx, plan, storetest.FakeHash("c3"), 13, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 13})
	require.ErrorIs(t, err, corestore.ErrStaleRevision, "a second worker cannot publish an already settled plan")
	settled, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.False(t, run)
	require.NotNil(t, settled.Sidecar)
	require.Equal(t, "capture.jpg.xmp", settled.Sidecar.Node.Name)
	require.Equal(t, storetest.FakeHash("b2"), settled.Sidecar.Node.BlobHash)
	require.NoError(t, s.CheckPhotoXMPPairing(ctx, settled, "jpg"))
	storetest.CheckRetentionMetadata(t, s)

	// A later edit replaces the sidecar; the previous packet stays retained.
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: settled.Original.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}}})
	work, run, err = s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.True(t, run)
	plan, mask := storetest.PlanXMP(work, settled.History.Settled.Packet, "")
	require.NotZero(t, mask)
	plan.Write = true
	plan.Packet.Rating = 5
	_, err = s.PublishPhotoXMP(ctx, plan, storetest.FakeHash("c3"), 13, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 13})
	require.NoError(t, err)
	require.Empty(t, storetest.XMPTargets(t, s))
	prior := storetest.MustVersion(t, s, settled.Sidecar.Node.CurrentVersionID)
	require.Equal(t, storetest.FakeHash("b2"), prior.BlobHash)

	// A detached generated sidecar is reused after an edit, without a second node.
	asset = storetest.MustAsset(t, s, asset.ID)
	storetest.MustDetach(t, s, asset.ID, asset.Revision, settled.Sidecar.FileID, photostore.PhotoDetachOptions{})
	_, run, err = s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.False(t, run)
	require.Empty(t, storetest.XMPTargets(t, s))
	current := mustPhotoFile(t, s, file.ID)
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: current.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Harbor")}}})
	resumed, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.True(t, run)
	require.NotNil(t, resumed.Sidecar)
	require.Equal(t, settled.Sidecar.Node.ID, resumed.Sidecar.Node.ID)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoXMPConflictResolution(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, choice := range []string{"sidecar", "catalog"} {
		t.Run(choice, func(t *testing.T) {
			s, _, file := storetest.XMPSidecarPhoto(t, newStore(t))
			ctx := t.Context()
			storetest.ImportXMP(t, s, file.ID, vaultrecord.PhotoAuthored{Rating: 3, Confirmed: vaultrecord.PhotoConfirmedRating}, "Travel")
			current := mustPhotoFile(t, s, file.ID)
			mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: current.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}}})
			prior, _, err := s.ClassifyPhotoXMP(ctx, file.ID)
			require.NoError(t, err)
			storetest.MustReplace(t, s, prior.Sidecar.Node.ID, prior.Sidecar.Node.Revision, storetest.FakeHash("d4"), 50, "application/rdf+xml")
			work, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
			require.NoError(t, err)
			require.True(t, run)
			packet := vaultrecord.PhotoXMPPacket{Rating: 4, Present: vaultrecord.PhotoConfirmedRating, Keywords: []string{"Travel"}}
			plan, _ := storetest.PlanXMP(work, packet, "")
			require.Equal(t, vaultrecord.PhotoConfirmedRating, plan.Conflicts)
			_, err = s.PublishPhotoXMP(ctx, plan, "", 0, corestore.BlobPhysical{})
			require.NoError(t, err)
			conflict := storetest.XMPState(t, s, file.ID)
			require.Equal(t, photostore.PhotoXMPStateConflict, conflict.State)
			require.Equal(t, []photostore.PhotoXMPRow{{Field: "Rating", Catalog: "5", Sidecar: "4"}}, conflict.Rows)
			work, err = s.PhotoXMPConflict(ctx, file.ID, conflict.ConflictID)
			require.NoError(t, err)
			plan, mask := storetest.PlanXMP(work, packet, choice)
			plan.Write = mask != 0
			if plan.Write {
				plan.Packet.Rating = 5
			}
			hash, size, rating := "", int64(0), 4
			if choice == "catalog" {
				hash, size, rating = storetest.FakeHash("e5"), 51, 5
			}
			_, err = s.PublishPhotoXMP(ctx, plan, hash, size, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: size})
			require.NoError(t, err)
			require.Equal(t, photostore.PhotoXMPStateSynced, storetest.XMPState(t, s, file.ID).State)
			require.Empty(t, storetest.XMPTargets(t, s))
			current = mustPhotoFile(t, s, file.ID)
			require.Equal(t, rating, current.Rating)
			_, err = s.PhotoXMPConflict(ctx, file.ID, conflict.ConflictID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func checkPhotoEditRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	s, _, file := storetest.XMPSidecarPhoto(t, s)
	storetest.ImportXMP(t, s, file.ID, vaultrecord.PhotoAuthored{Rating: 3, Confirmed: vaultrecord.PhotoConfirmedRating}, "Travel")
	prepared := storetest.MustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{file.AssetID}})
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT current_user").Scan(&role))
	role = pgx.Identifier{role}.Sanitize()
	_, err := setup.ExecContext(ctx, "REVOKE INSERT ON documents.photo_change_receipts FROM "+role)
	require.NoError(t, err)
	_, err = s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{file.AssetID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}})
	require.ErrorContains(t, err, "permission denied for table photo_change_receipts")
	after := storetest.MustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{file.AssetID}})
	require.Equal(t, prepared, after)
	require.Empty(t, storetest.XMPTargets(t, s), "failed edits leave no export work")
	_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.photo_change_receipts TO "+role)
	require.NoError(t, err)
	current := mustPhotoFile(t, s, file.ID)
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: current.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}}})
	work, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.True(t, run)
	plan, mask := storetest.PlanXMP(work, work.History.Settled.Packet, "")
	require.NotZero(t, mask)
	plan.Write = true
	plan.Packet.Rating = 5
	_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.photo_change_receipts FROM "+role)
	require.NoError(t, err)
	_, err = s.PublishPhotoXMP(ctx, plan, storetest.FakeHash("e7"), 20, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 20})
	require.ErrorContains(t, err, "permission denied for table photo_change_receipts")
	node := storetest.MustNode(t, s, work.Sidecar.Node.ID)
	require.Equal(t, work.Sidecar.Node, node)
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM blobs WHERE hash=$1`, storetest.FakeHash("e7")).Scan(&count))
	require.Zero(t, count)
	require.Equal(t, photostore.PhotoXMPStatePending, storetest.XMPState(t, s, file.ID).State)
	storetest.CheckRetentionMetadata(t, s)
}

// Existing face and description records must not prevent a metadata edit. Their
// producers remain SQLite-only; all edits below run natively on each backend.
func checkPhotoEditRetainedSuggestionsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, source, "portrait.jpg")
	node := storetest.RequireNodeByID(t, source, asset.Files[0].NodeID)
	storetest.PublishPhotoDescription(t, source, asset, storetest.ProducerA, false, document.PhotoDescription{Caption: "River", Tags: []string{"Travel"}, Rotation: new(90)})
	require.NoError(t, source.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return source.PublishFaceDetectionTx(ctx, tx, node.CurrentVersionID, storetest.ProducerA, document.FaceDetection{Faces: []document.FaceObservation{{Box: document.FaceBox{X: .1, Y: .1, Width: .2, Height: .2}, Roll: new(1.5707963267948966)}}}, time.Now())
	}))
	require.NoError(t, source.ValidateMetadata(ctx))
	target, _ := storetest.CopyRetentionStore(t, source)
	selection := photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}
	before := storetest.MustPrepareAuthored(t, source, selection)
	require.NotEmpty(t, before.Suggestions)
	actual := storetest.MustPrepareAuthored(t, target, selection)
	require.Equal(t, before, actual)
	for _, s := range []*store.Store{source, target} {
		tag, err := s.TagByName(ctx, "Travel")
		if errors.Is(err, corestore.ErrNotFound) {
			tag, err = s.CreateTag(ctx, "Travel")
		}
		require.NoError(t, err)
		storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, selection), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("River"), Rotation: new(90)}, Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: true}}})
		prepared := storetest.MustPrepareAuthored(t, s, selection)
		require.Empty(t, prepared.Suggestions, "authored values suppress retained suggestions")
		storetest.CheckRetentionMetadata(t, s)
	}
}

func checkPhotoPreparationSnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	asset := storetest.AuthoredPair(t, s)
	selection := photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}
	before := storetest.MustPrepareAuthored(t, s, selection)
	targets := storetest.PreparedPhotoTargets(ctx, t, s, selection)
	conn, err := s.DB.Conn(ctx)
	require.NoError(t, err)
	var cfg *pgx.ConnConfig
	err = conn.Raw(func(raw any) error {
		pg, ok := raw.(interface{ Conn() *pgx.Conn })
		if !ok {
			return fmt.Errorf("unexpected PostgreSQL connection %T", raw)
		}
		cfg = pg.Conn().Config().Copy()
		return nil
	})
	require.NoError(t, conn.Close())
	require.NoError(t, err)
	var changed bool
	var mutationErr error
	cfg.Tracer = &storetest.AfterFirstSelect{Run: func() {
		_, mutationErr = s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: targets, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Later caption")}})
		changed = true
	}}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := store.New(&corestore.Core{DB: db, Root: s.Root, Vault: s.Vault, PostgresSchema: s.PostgresSchema})
	during, err := reader.PreparePhotoAuthored(ctx, selection)
	require.NoError(t, mutationErr)
	require.True(t, changed)
	require.NoError(t, err)
	require.Equal(t, before, during)
	after := storetest.MustPrepareAuthored(t, s, selection)
	for _, target := range after.Targets {
		require.Equal(t, "Later caption", target.Values.Caption)
	}
	require.NotEqual(t, before, after)
}

func checkPhotoXMPEmbeddedSourceClaim(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "Embedded:agent", "synthetic source observation")
	photo := storetest.MustIngestExact(t, s, run, s.RootID(), "capture.jpg", storetest.FakeHash("a5"), 4, "image/jpeg", "/camera/unrelated.png", "")
	sidecar := storetest.MustIngestExact(t, s, run, s.RootID(), "capture.jpg.xmp", storetest.FakeHash("b5"), 4, "application/rdf+xml", "/camera/unrelated.png.xmp", "")
	asset := storetest.MustAssetOf(t, s, photo.ID)
	file := asset.Files[0]
	storetest.MustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &file.ID)
	storetest.PublishXMPOrientation(t, s, photo.ID, storetest.FakeHash("ee"))
	work, _, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.NoError(t, s.CheckPhotoXMPClaim(ctx, work, "/camera/unrelated.png.xmp", "jpg"))
	require.ErrorIs(t, s.CheckPhotoXMPClaim(ctx, work, "/camera/unrelated.png.xmp", "png"), vaultrecord.ErrInvalidPhotoAsset)
	require.NoError(t, s.CheckPhotoXMPPairing(ctx, work, "jpg"))
	require.ErrorIs(t, s.CheckPhotoXMPPairing(ctx, work, "png"), vaultrecord.ErrInvalidPhotoAsset)
}
