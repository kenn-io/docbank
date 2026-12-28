package photostore_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkoutForCommit(t *testing.T, s *store.Store) (photostore.PhotoCheckout, photostore.PhotoCheckoutEntry, corestore.Node) {
	t.Helper()
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "working.jpg")
	node := storetest.MustNode(t, s, asset.Files[0].NodeID)
	c, op, _, err := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, t.TempDir(), "directory-identity", 0)
	require.NoError(t, err)
	require.NoError(t, s.ClaimPhotoCheckout(ctx, c.ID, op.ID))
	entries := mustCheckoutEntries(t, s, c.ID)
	require.Len(t, entries, 1)
	require.NoError(t, s.PublishPhotoCheckoutEntry(ctx, entries[0], func() (bool, error) { return true, nil }))
	require.NoError(t, s.FinishPhotoCheckout(ctx, c.ID, op.ID, store.StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour)))
	c, op, err = s.PreparePhotoCheckoutOperation(ctx, photostore.PhotoCheckoutInspection{CheckoutID: c.ID}, processingstore.StorageOperationKindPhotoCheckoutCommit)
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(t.Context(), op.ID)
	require.NoError(t, err)
	return c, entries[0], node
}

func checkPhotoCheckoutCommitAndRebind(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	c, original, node := checkoutForCommit(t, s)
	hash := storetest.BrowseHash("working edit")
	observation := photostore.PhotoCheckoutObservation{FileID: original.FileID, Identity: "file-identity", Hash: hash, Size: 23, State: "edited"}
	require.NoError(t, s.ObservePhotoCheckoutEntries(ctx, c.ID, c.DestinationIdentity, []photostore.PhotoCheckoutObservation{observation}))
	counts, _, err := s.PhotoCheckoutWorkingSummary(ctx, c.ID, 10)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"edited": 1}, counts)
	committed, err := s.CheckPhotoCheckoutCommitEntry(ctx, c, original)
	require.NoError(t, err)
	require.False(t, committed)
	physical := corestore.BlobPhysical{Encoding: "raw", StoredBytes: 23}
	require.NoError(t, s.CommitPhotoCheckoutEntry(ctx, c, original, hash, 23, "image/jpeg", physical))
	first := storetest.MustNode(t, s, node.ID)
	require.NoError(t, s.CommitPhotoCheckoutEntry(ctx, c, original, hash, 23, "image/jpeg", physical))
	committed, err = s.CheckPhotoCheckoutCommitEntry(ctx, c, original)
	require.NoError(t, err)
	require.True(t, committed)
	changed := storetest.MustNode(t, s, node.ID)
	require.Equal(t, first, changed)
	require.Greater(t, changed.Revision, node.Revision)
	require.Equal(t, hash, changed.BlobHash)
	entries := mustCheckoutEntries(t, s, c.ID)
	require.Equal(t, changed.CurrentVersionID, entries[0].VersionID)
	require.Equal(t, "clean", entries[0].WorkingState)
	op, err := s.StorageOperation(ctx, c.LastOperationID)
	require.NoError(t, err)
	require.EqualValues(t, 1, op.CopiedObjects)
	require.EqualValues(t, 23, op.CopiedBytes)
	require.NoError(t, s.ReportPhotoCheckoutProgress(ctx, op.ID, 1, `{"files":1}`))
	require.NoError(t, s.FinishPhotoCheckoutOperation(ctx, c, store.StorageOperationCompleted, `{"files":1}`, ""))
	c, op, err = s.PreparePhotoCheckoutOperation(ctx, photostore.PhotoCheckoutInspection{CheckoutID: c.ID}, processingstore.StorageOperationKindPhotoCheckoutRebind)
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(t.Context(), op.ID)
	require.NoError(t, err)
	require.NoError(t, s.BindPhotoCheckout(ctx, c.ID, t.TempDir(), "rebound-identity", op.ID, []photostore.PhotoCheckoutObservation{observation}))
	require.NoError(t, s.FinishPhotoCheckoutOperation(ctx, c, store.StorageOperationCompleted, `{"files":1}`, ""))
	rebound, err := s.PhotoCheckout(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "rebound-identity", rebound.DestinationIdentity)
	require.ErrorIs(t, s.ObservePhotoCheckoutEntries(ctx, c.ID, c.DestinationIdentity, []photostore.PhotoCheckoutObservation{observation}), photostore.ErrInvalidPhotoCheckout)
	retired, err := s.RetirePhotoCheckout(ctx, c.ID)
	require.NoError(t, err)
	require.NotNil(t, retired.RetiredAt)
	require.False(t, retired.DestinationReserved)
	require.NoError(t, s.ReleaseCheckoutDestination(ctx, c.ID))
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoCheckoutCommitRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	c, e, node := checkoutForCommit(t, s)
	before := mustCheckoutEntries(t, s, c.ID)
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	err := pgstoretest.RevokeColumnUpdates(ctx, setup, pgx.Identifier{role}.Sanitize(), "photo_checkout_entries", "version_id")
	require.NoError(t, err)
	hash := storetest.BrowseHash("rejected checkout edit")
	require.ErrorContains(t, s.CommitPhotoCheckoutEntry(ctx, c, e, hash, 23, "image/jpeg", corestore.BlobPhysical{Encoding: "raw", StoredBytes: 23}), "permission denied")
	after := storetest.MustNode(t, s, node.ID)
	require.Equal(t, node, after)
	entries := mustCheckoutEntries(t, s, c.ID)
	require.Equal(t, before, entries)
	committed, err := s.CheckPhotoCheckoutCommitEntry(ctx, c, e)
	require.NoError(t, err)
	require.False(t, committed)
	var blobs int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM blobs WHERE hash=$1`, hash).Scan(&blobs))
	require.Zero(t, blobs)
	op, err := s.StorageOperation(ctx, c.LastOperationID)
	require.NoError(t, err)
	require.Zero(t, op.CopiedObjects)
	_, err = setup.ExecContext(ctx, "GRANT UPDATE ON documents.photo_checkout_entries TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	require.NoError(t, s.CommitPhotoCheckoutEntry(ctx, c, e, hash, 23, "image/jpeg", corestore.BlobPhysical{Encoding: "raw", StoredBytes: 23}))
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoCheckoutCommitSnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	c, e, _ := checkoutForCommit(t, s)
	conn, err := s.DB.Conn(ctx)
	require.NoError(t, err)
	var cfg *pgx.ConnConfig
	err = conn.Raw(func(driver any) error {
		pgconn, ok := driver.(interface{ Conn() *pgx.Conn })
		require.True(t, ok)
		cfg = pgconn.Conn().Config().Copy()
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	cfg.Tracer = &storetest.AfterFirstSelect{Run: func() {
		require.NoError(t, s.CommitPhotoCheckoutEntry(ctx, c, e, storetest.BrowseHash("concurrent checkout edit"), 23, "image/jpeg", corestore.BlobPhysical{Encoding: "raw", StoredBytes: 23}))
	}}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := store.New(&corestore.Core{DB: db, PostgresSchema: s.PostgresSchema})
	committed, err := reader.CheckPhotoCheckoutCommitEntry(ctx, c, e)
	require.NoError(t, err)
	require.False(t, committed, "admission reads the state before the concurrent commit")
	committed, err = s.CheckPhotoCheckoutCommitEntry(ctx, c, e)
	require.NoError(t, err)
	require.True(t, committed, "the next admission sees the completed commit")
}

func checkPhotoCheckoutObservationBatchesPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	for i := range 258 {
		storetest.AlbumAsset(t, s, fmt.Sprintf("photo-%03d.jpg", i))
	}
	c := mustCheckout(t, s, photostore.PhotoCheckoutSelection{All: true}, "checkout", "directory-identity", 1<<30)
	entries := mustCheckoutEntries(t, s, c.ID)
	var observations []photostore.PhotoCheckoutObservation
	for _, e := range entries {
		observations = append(observations, photostore.PhotoCheckoutObservation{FileID: e.FileID, Identity: "copy", Hash: e.Hash, Size: e.Size, State: "edited"})
	}
	require.NoError(t, s.ObservePhotoCheckoutEntries(ctx, c.ID, c.DestinationIdentity, observations))
	counts, _, err := s.PhotoCheckoutWorkingSummary(ctx, c.ID, 10)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"clean": 258}, counts)
	observations[0].State = "missing"
	observations[257].Identity = strings.Repeat("x", 128<<10)
	require.ErrorContains(t, s.ObservePhotoCheckoutEntries(ctx, c.ID, c.DestinationIdentity, observations), "batch exceeds")
	counts, _, err = s.PhotoCheckoutWorkingSummary(ctx, c.ID, 10)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"clean": 258}, counts, "the first batch rolls back when the second cannot be recorded")
}

func checkPhotoCheckoutAlbumSelectionPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	included := storetest.AlbumAsset(t, s, "included.jpg")
	excluded := storetest.AlbumAsset(t, s, "excluded.jpg")
	other := storetest.AlbumAsset(t, s, "other.jpg")
	mustExclude(t, s, excluded.ID, excluded.Revision)
	// An existing album is input to checkout selection; this does not qualify
	// the separate album editing or query-selection operations.
	setID := uuid.NewString()
	_, err := setup.ExecContext(ctx, `INSERT INTO documents.photo_sets(set_id,name,created_at,updated_at) VALUES($1,'Album',$2,$2)`, setID, corestore.NowRFC3339())
	require.NoError(t, err)
	for _, asset := range []photostore.PhotoAsset{included, excluded} {
		_, err = setup.ExecContext(ctx, `INSERT INTO documents.photo_set_members(set_id,asset_id,added_at) VALUES($1,$2,$3)`, setID, asset.ID, corestore.NowRFC3339())
		require.NoError(t, err)
	}
	c, _, estimate, err := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AlbumIDs: []string{setID, setID}, AssetIDs: []string{other.ID}}, t.TempDir(), "identity", 0)
	require.NoError(t, err)
	require.EqualValues(t, 2, estimate.Assets)
	entries := mustCheckoutEntries(t, s, c.ID)
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.AssetID)
	}
	require.ElementsMatch(t, []string{included.ID, other.ID}, ids)
	_, err = setup.ExecContext(ctx, `UPDATE documents.photo_sets SET deleted_at=$1 WHERE set_id=$2`, corestore.NowRFC3339(), setID)
	require.NoError(t, err)
	_, err = s.EstimatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AlbumIDs: []string{setID}})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkPhotoCheckoutPublicationRecoveryPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "copy.jpg")
	node := storetest.MustNode(t, s, asset.Files[0].NodeID)
	c, op, _, err := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, t.TempDir(), "identity", 0)
	require.NoError(t, err)
	require.NoError(t, s.ClaimPhotoCheckout(ctx, c.ID, op.ID))
	entries := mustCheckoutEntries(t, s, c.ID)
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	err = pgstoretest.RevokeColumnUpdates(ctx, setup, pgx.Identifier{role}.Sanitize(), "photo_checkout_entries", "published")
	require.NoError(t, err)
	called := false
	err = s.PublishPhotoCheckoutEntry(ctx, entries[0], func() (bool, error) {
		intent, err := s.StorageOperation(ctx, op.ID)
		require.NoError(t, err)
		require.Equal(t, entries[0].FileID, intent.Cursor, "intent is committed before the external copy")
		// External publication cannot roll back with the database transaction.
		called = true
		return true, nil
	})
	require.True(t, called)
	require.ErrorIs(t, err, photostore.ErrPhotoCheckoutPublicationUnrecorded)
	intent, err := s.StorageOperation(ctx, op.ID)
	require.NoError(t, err)
	require.Equal(t, entries[0].FileID, intent.Cursor)
	_, err = setup.ExecContext(ctx, "GRANT UPDATE ON documents.photo_checkout_entries TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	require.NoError(t, s.FinishPhotoCheckout(ctx, c.ID, op.ID, store.StorageOperationFailed, "{}", "recording copy failed", time.Now().Add(time.Hour)))
	changed, _ := storetest.MustReplace(t, s, node.ID, node.Revision, storetest.BrowseHash("new copy"), 23, "image/jpeg")
	pruned := storetest.MustPrune(t, s, node.ID, changed.Revision, store.VersionPruneSelector{VersionIDs: []string{node.CurrentVersionID}})
	require.Zero(t, pruned.DeletedVersions)
	require.Len(t, pruned.DependencyRetained, 1)
	_, err = s.RetirePhotoCheckout(ctx, c.ID)
	require.NoError(t, err)
	pruned = storetest.MustPrune(t, s, node.ID, changed.Revision, store.VersionPruneSelector{VersionIDs: []string{node.CurrentVersionID}})
	require.Equal(t, 1, pruned.DeletedVersions)
}
