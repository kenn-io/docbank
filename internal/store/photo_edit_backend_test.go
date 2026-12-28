package store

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
	"go.kenn.io/docbank/internal/vaultrecord"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func checkPhotoXMPPublication(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := albumAsset(t, s, "capture.jpg")
	file := asset.Files[0]
	publishXMPOrientation(t, s, file.NodeID, fakeHash("ee"))
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("River"), Rating: new(3)}}})
	work, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.True(t, run)
	require.Nil(t, work.Sidecar)
	plan := photostore.PhotoXMPPlan{Work: work, Values: work.Original.Authored(), Keywords: []string{}, Packet: vaultrecord.PhotoXMPPacket{Rating: 3, Caption: "River", Present: vaultrecord.PhotoConfirmedRating | vaultrecord.PhotoConfirmedCaption, Keywords: []string{}}, Write: true}
	_, err = s.PublishPhotoXMP(ctx, plan, fakeHash("b2"), 12, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 12})
	require.NoError(t, err)
	require.Equal(t, photostore.PhotoXMPStateSynced, xmpState(t, s, file.ID).State)
	require.Empty(t, xmpTargets(t, s))
	_, err = s.PublishPhotoXMP(ctx, plan, fakeHash("c3"), 13, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 13})
	require.ErrorIs(t, err, corestore.ErrStaleRevision, "a second worker cannot publish an already settled plan")
	settled, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.False(t, run)
	require.NotNil(t, settled.Sidecar)
	require.Equal(t, "capture.jpg.xmp", settled.Sidecar.Node.Name)
	require.Equal(t, fakeHash("b2"), settled.Sidecar.Node.BlobHash)
	require.NoError(t, s.CheckPhotoXMPPairing(ctx, settled, "jpg"))
	checkRetentionMetadata(t, s)

	// A later edit replaces the sidecar; the previous packet stays retained.
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: settled.Original.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}}})
	work, run, err = s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.True(t, run)
	plan, mask := planXMP(work, settled.History.Settled.Packet, "")
	require.NotZero(t, mask)
	plan.Write = true
	plan.Packet.Rating = 5
	_, err = s.PublishPhotoXMP(ctx, plan, fakeHash("c3"), 13, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 13})
	require.NoError(t, err)
	require.Empty(t, xmpTargets(t, s))
	prior := mustVersion(t, s, settled.Sidecar.Node.CurrentVersionID)
	require.Equal(t, fakeHash("b2"), prior.BlobHash)

	// A detached generated sidecar is reused after an edit, without a second node.
	asset = mustAsset(t, s, asset.ID)
	mustDetach(t, s, asset.ID, asset.Revision, settled.Sidecar.FileID, photostore.PhotoDetachOptions{})
	_, run, err = s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.False(t, run)
	require.Empty(t, xmpTargets(t, s))
	current := mustPhotoFile(t, s, file.ID)
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: current.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Harbor")}}})
	resumed, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.True(t, run)
	require.NotNil(t, resumed.Sidecar)
	require.Equal(t, settled.Sidecar.Node.ID, resumed.Sidecar.Node.ID)
	checkRetentionMetadata(t, s)
}

func checkPhotoXMPConflictResolution(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, choice := range []string{"sidecar", "catalog"} {
		t.Run(choice, func(t *testing.T) {
			s, _, file := xmpSidecarPhoto(t, newStore(t))
			ctx := t.Context()
			importXMP(t, s, file.ID, vaultrecord.PhotoAuthored{Rating: 3, Confirmed: vaultrecord.PhotoConfirmedRating}, "Travel")
			current := mustPhotoFile(t, s, file.ID)
			mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: current.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}}})
			prior, _, err := s.ClassifyPhotoXMP(ctx, file.ID)
			require.NoError(t, err)
			mustReplace(t, s, prior.Sidecar.Node.ID, prior.Sidecar.Node.Revision, fakeHash("d4"), 50, "application/rdf+xml")
			work, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
			require.NoError(t, err)
			require.True(t, run)
			packet := vaultrecord.PhotoXMPPacket{Rating: 4, Present: vaultrecord.PhotoConfirmedRating, Keywords: []string{"Travel"}}
			plan, _ := planXMP(work, packet, "")
			require.Equal(t, vaultrecord.PhotoConfirmedRating, plan.Conflicts)
			_, err = s.PublishPhotoXMP(ctx, plan, "", 0, corestore.BlobPhysical{})
			require.NoError(t, err)
			conflict := xmpState(t, s, file.ID)
			require.Equal(t, photostore.PhotoXMPStateConflict, conflict.State)
			require.Equal(t, []photostore.PhotoXMPRow{{Field: "Rating", Catalog: "5", Sidecar: "4"}}, conflict.Rows)
			work, err = s.PhotoXMPConflict(ctx, file.ID, conflict.ConflictID)
			require.NoError(t, err)
			plan, mask := planXMP(work, packet, choice)
			plan.Write = mask != 0
			if plan.Write {
				plan.Packet.Rating = 5
			}
			hash, size, rating := "", int64(0), 4
			if choice == "catalog" {
				hash, size, rating = fakeHash("e5"), 51, 5
			}
			_, err = s.PublishPhotoXMP(ctx, plan, hash, size, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: size})
			require.NoError(t, err)
			require.Equal(t, photostore.PhotoXMPStateSynced, xmpState(t, s, file.ID).State)
			require.Empty(t, xmpTargets(t, s))
			current = mustPhotoFile(t, s, file.ID)
			require.Equal(t, rating, current.Rating)
			_, err = s.PhotoXMPConflict(ctx, file.ID, conflict.ConflictID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			checkRetentionMetadata(t, s)
		})
	}
}

func checkPhotoEditRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := newTemplateDatabase(t)
	s := openPostgresStore(t, owner, login)
	ctx := t.Context()
	s, _, file := xmpSidecarPhoto(t, s)
	importXMP(t, s, file.ID, vaultrecord.PhotoAuthored{Rating: 3, Confirmed: vaultrecord.PhotoConfirmedRating}, "Travel")
	prepared := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{file.AssetID}})
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT current_user").Scan(&role))
	role = pgx.Identifier{role}.Sanitize()
	_, err := setup.ExecContext(ctx, "REVOKE INSERT ON documents.photo_change_receipts FROM "+role)
	require.NoError(t, err)
	_, err = s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{file.AssetID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}})
	require.ErrorContains(t, err, "permission denied for table photo_change_receipts")
	after := mustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{file.AssetID}})
	require.Equal(t, prepared, after)
	require.Empty(t, xmpTargets(t, s), "failed edits leave no export work")
	_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.photo_change_receipts TO "+role)
	require.NoError(t, err)
	current := mustPhotoFile(t, s, file.ID)
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: current.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}}})
	work, run, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.True(t, run)
	plan, mask := planXMP(work, work.History.Settled.Packet, "")
	require.NotZero(t, mask)
	plan.Write = true
	plan.Packet.Rating = 5
	_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.photo_change_receipts FROM "+role)
	require.NoError(t, err)
	_, err = s.PublishPhotoXMP(ctx, plan, fakeHash("e7"), 20, corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 20})
	require.ErrorContains(t, err, "permission denied for table photo_change_receipts")
	node := mustNode(t, s, work.Sidecar.Node.ID)
	require.Equal(t, work.Sidecar.Node, node)
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM blobs WHERE hash=$1`, fakeHash("e7")).Scan(&count))
	require.Zero(t, count)
	require.Equal(t, photostore.PhotoXMPStatePending, xmpState(t, s, file.ID).State)
	checkRetentionMetadata(t, s)
}

// Existing face and description records must not prevent a metadata edit. Their
// producers remain SQLite-only; all edits below run natively on each backend.
func checkPhotoEditRetainedSuggestionsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := newTestStore(t)
	ctx := t.Context()
	asset := albumAsset(t, source, "portrait.jpg")
	node := requireNodeByID(t, source, asset.Files[0].NodeID)
	publishPhotoDescription(t, source, asset, producerA, false, document.PhotoDescription{Caption: "River", Tags: []string{"Travel"}, Rotation: new(90)})
	require.NoError(t, source.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return source.PublishFaceDetectionTx(ctx, tx, node.CurrentVersionID, producerA, document.FaceDetection{Faces: []document.FaceObservation{{Box: document.FaceBox{X: .1, Y: .1, Width: .2, Height: .2}, Roll: new(1.5707963267948966)}}}, time.Now())
	}))
	require.NoError(t, source.ValidateMetadata(ctx))
	target, _ := copyRetentionStore(t, source)
	selection := photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}
	before := mustPrepareAuthored(t, source, selection)
	require.NotEmpty(t, before.Suggestions)
	actual := mustPrepareAuthored(t, target, selection)
	require.Equal(t, before, actual)
	for _, s := range []*Store{source, target} {
		tag, err := s.TagByName(ctx, "Travel")
		if errors.Is(err, corestore.ErrNotFound) {
			tag, err = s.CreateTag(ctx, "Travel")
		}
		require.NoError(t, err)
		mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, selection), Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("River"), Rotation: new(90)}, Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: true}}})
		prepared := mustPrepareAuthored(t, s, selection)
		require.Empty(t, prepared.Suggestions, "authored values suppress retained suggestions")
		checkRetentionMetadata(t, s)
	}
}

func checkPhotoPreparationSnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := newPostgresQueryStore(t)
	ctx := t.Context()
	asset := authoredPair(t, s)
	selection := photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}}
	before := mustPrepareAuthored(t, s, selection)
	targets := preparedPhotoTargets(ctx, t, s, selection)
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
	cfg.Tracer = &afterFirstSelect{run: func() {
		_, mutationErr = s.EditPhotoAuthoredBatch(ctx, photostore.PhotoAuthoredBatch{Targets: targets, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Later caption")}})
		changed = true
	}}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := New(&corestore.Core{DB: db, Root: s.Root, Vault: s.Vault, PostgresSchema: s.PostgresSchema})
	during, err := reader.PreparePhotoAuthored(ctx, selection)
	require.NoError(t, mutationErr)
	require.True(t, changed)
	require.NoError(t, err)
	require.Equal(t, before, during)
	after := mustPrepareAuthored(t, s, selection)
	for _, target := range after.Targets {
		require.Equal(t, "Later caption", target.Values.Caption)
	}
	require.NotEqual(t, before, after)
}

func checkPhotoXMPEmbeddedSourceClaim(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	run := mustIngestRun(t, s, "Embedded:agent", "synthetic source observation")
	photo := mustIngestExact(t, s, run, s.RootID(), "capture.jpg", fakeHash("a5"), 4, "image/jpeg", "/camera/unrelated.png", "")
	sidecar := mustIngestExact(t, s, run, s.RootID(), "capture.jpg.xmp", fakeHash("b5"), 4, "application/rdf+xml", "/camera/unrelated.png.xmp", "")
	asset := mustAssetOf(t, s, photo.ID)
	file := asset.Files[0]
	mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &file.ID)
	publishXMPOrientation(t, s, photo.ID, fakeHash("ee"))
	work, _, err := s.ClassifyPhotoXMP(ctx, file.ID)
	require.NoError(t, err)
	require.NoError(t, s.CheckPhotoXMPClaim(ctx, work, "/camera/unrelated.png.xmp", "jpg"))
	require.ErrorIs(t, s.CheckPhotoXMPClaim(ctx, work, "/camera/unrelated.png.xmp", "png"), vaultrecord.ErrInvalidPhotoAsset)
	require.NoError(t, s.CheckPhotoXMPPairing(ctx, work, "jpg"))
	require.ErrorIs(t, s.CheckPhotoXMPPairing(ctx, work, "png"), vaultrecord.ErrInvalidPhotoAsset)
}
