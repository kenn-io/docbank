package photostore_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestPhotoHiddenLifecycle(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	now := time.Now().UTC()
	s.PhotoHiddenNow = func() time.Time { return now }
	node := storetest.MustFile(t, s, s.RootID(), "private.jpg", storetest.FakeHash("a1"), 4, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, node.ID)
	_, err := s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.ErrorIs(t, err, photostore.ErrHiddenNotConfigured)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	unchanged := storetest.MustHideAsset(t, s, asset.ID, asset.Revision, false)
	require.Equal(t, asset, unchanged)
	asset = storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	require.NotNil(t, asset.HiddenAt)
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision-1, true)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	value, err := query.Parse([]byte(`{"v":1,"syntax":"advanced","mode":"lexical","text":"","sort":{"field":"name","direction":"asc"}}`))
	require.NoError(t, err)
	page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value}, nil)
	assert.Empty(t, page.Items)
	assert.Zero(t, page.Total)
	_, err = s.ListPhotoAssets(ctx, photostore.PhotoBrowseRequest{Query: value, Hidden: true}, nil)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, err = s.PhotoAssetByID(ctx, asset.ID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, err = s.PhotoAssetForNode(ctx, node.ID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	storetest.MustNode(t, s, node.ID)
	unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	var receiptsBefore, receiptsAfter int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts`).Scan(&receiptsBefore))
	unchanged, err = s.SetPhotoAssetHidden(unlocked, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	require.Equal(t, asset, unchanged)
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts`).Scan(&receiptsAfter))
	require.Equal(t, receiptsBefore, receiptsAfter)
	_, err = s.PhotoAssetByID(unlocked, asset.ID)
	require.NoError(t, err)
	_, err = s.PhotoAssetForNode(unlocked, node.ID)
	require.NoError(t, err)
	page, err = s.ListPhotoAssets(unlocked, photostore.PhotoBrowseRequest{Query: value, Hidden: true}, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(1), page.Total)
	now = now.Add(5 * time.Minute)
	_, err = s.ListPhotoAssets(unlocked, photostore.PhotoBrowseRequest{Query: value, Hidden: true}, nil)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	require.NoError(t, s.ResetPhotoHidden(ctx))
	asset, err = photostore.PhotoAssetByIDQuery(ctx, s.DB, asset.ID)
	require.NoError(t, err)
	assert.NotNil(t, asset.HiddenAt)
	require.NoError(t, s.SetupPhotoHidden(ctx, "replacement"))
	require.NoError(t, s.DisablePhotoHidden(ctx, "replacement"))
	asset = storetest.MustAsset(t, s, asset.ID)
	assert.Nil(t, asset.HiddenAt)
	require.NoError(t, photostore.ValidatePhotoMetadataState(ctx, s.DB, vaultrecord.CurrentStorageSchemaVersion, false))
}

func checkPhotoHiddenPasscodeNormalization(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, passcode := range []string{"caf\u00e9", "cafe\u0301"} {
		t.Run(passcode, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			require.NoError(t, s.SetupPhotoHidden(ctx, passcode))
			_, _, err := s.UnlockPhotoHidden(ctx, "caf\u00e9")
			require.NoError(t, err)
			_, _, err = s.UnlockPhotoHidden(ctx, "cafe\u0301")
			require.NoError(t, err)
			require.NoError(t, s.ChangePhotoHidden(ctx, "cafe\u0301", "re\u0301placement"))
			_, _, err = s.UnlockPhotoHidden(ctx, "r\u00e9placement")
			require.NoError(t, err)
			_, _, err = s.UnlockPhotoHidden(ctx, "caf\u00e9")
			require.ErrorIs(t, err, photostore.ErrHiddenPasscode)
			require.NoError(t, s.DisablePhotoHidden(ctx, "r\u00e9placement"))
		})
	}
}

func checkPhotoHiddenRestorePreservesHidden(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset, nodes := storetest.PhotoTrashFixture(t, s)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	asset = storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	for _, node := range nodes {
		storetest.MustTrash(t, s, node.ID, node.Revision)
	}
	trashed := storetest.MustNode(t, s, nodes[0].ID)
	_, _, err := s.Restore(ctx, trashed.ID, trashed.Revision)
	require.NoError(t, err)
	current, err := photostore.PhotoAssetByIDQuery(ctx, s.DB, asset.ID)
	require.NoError(t, err)
	assert.Equal(t, asset.HiddenAt, current.HiddenAt)
	_, err = s.PhotoAssetByID(ctx, asset.ID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	storetest.CheckRetentionMetadata(t, s)
}

func TestPhotoHiddenChangeRevokesAndFailedDisableIsAtomic(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
	unlocked := storetest.UnlockedContext(ctx, t, s, "correct")
	require.NoError(t, s.ChangePhotoHidden(ctx, "correct", "replacement"))
	state, err := s.PhotoHiddenState(unlocked)
	require.NoError(t, err)
	assert.Nil(t, state.ExpiresAt)
	node := storetest.MustFile(t, s, s.RootID(), "private.jpg", storetest.FakeHash("a1"), 4, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, node.ID)
	asset = storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	_, err = s.WriteDB.ExecContext(t.Context(), `CREATE TRIGGER deny_unhide BEFORE UPDATE OF hidden_at ON photo_assets BEGIN SELECT RAISE(ABORT,'synthetic refusal'); END`)
	require.NoError(t, err)
	require.Error(t, s.DisablePhotoHidden(ctx, "replacement"))
	state, err = s.PhotoHiddenState(ctx)
	require.NoError(t, err)
	assert.True(t, state.Configured)
	asset, err = photostore.PhotoAssetByIDQuery(ctx, s.DB, asset.ID)
	require.NoError(t, err)
	assert.NotNil(t, asset.HiddenAt)
}

func TestPhotoHiddenValidatesBoundedHashesAndPasscodes(t *testing.T) {
	t.Parallel()
	for _, passcode := range []string{"", strings.Repeat("x", 1025), "\n", "\r", "secret\nword", "secret\rword", "secret\r\nword"} {
		require.ErrorIs(t, photostore.ValidHiddenPasscode(passcode), photostore.ErrInvalidHiddenPasscode)
	}
	for _, hash := range []string{
		"argon2id$m=19456,t=2,p=1$AA$AA",
		"argon2id$m=999999,t=2,p=1$AAECAwQFBgcICQoLDA0ODw$AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
	} {
		_, _, err := photostore.HiddenHashParts(hash)
		require.Error(t, err)
	}
	assert.Empty(t, photostore.HiddenTokenDigest("AAAA"))
	assert.Empty(t, photostore.HiddenTokenDigest(strings.Repeat("x", 1000)))
	_, _, err := storetest.New(t).UnlockPhotoHidden(t.Context(), "")
	require.ErrorIs(t, err, photostore.ErrInvalidHiddenPasscode)
}

func TestPhotoHiddenAlbumPopulationAndCursor(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	a := storetest.AlbumAsset(t, s, "first.jpg")
	b := storetest.AlbumAsset(t, s, "second.jpg")
	set := mustCreatePhotoSet(t, s, "Synthetic album")
	set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{a.ID, b.ID}})
	cover := &a.ID
	set, err := s.UpdatePhotoSet(ctx, set.ID, set.Revision, nil, nil, &cover)
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
	storetest.MustHideAsset(t, s, a.ID, a.Revision, true)
	summary := mustPhotoSet(t, s, set.ID, "")
	assert.Equal(t, int64(2), summary.MemberCount)
	assert.Equal(t, int64(1), summary.IncludedCount)
	require.Nil(t, summary.CoverAssetID)
	list, err := s.ListPhotoSets(ctx, "")
	require.NoError(t, err)
	require.Nil(t, list[0].CoverAssetID)
	set, err = s.UpdatePhotoSet(ctx, set.ID, set.Revision, nil, nil, nil)
	require.NoError(t, err)
	require.Nil(t, set.CoverAssetID)
	star := true
	set, err = s.UpdatePhotoSet(ctx, set.ID, set.Revision, nil, &star, nil)
	require.NoError(t, err)
	require.Nil(t, set.CoverAssetID)
	copied, err := s.DuplicatePhotoSet(ctx, set.ID, set.Revision, "Copy")
	require.NoError(t, err)
	require.Nil(t, copied.CoverAssetID)
	set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{b.ID}})
	require.Nil(t, set.CoverAssetID)
	visible := storetest.BrowsePhotoPage(t, s, `{"filters":{"set_ids":["`+set.ID+`"]},"sort":{"field":"name","direction":"asc"}}`)
	require.Len(t, visible.Items, 1)
	assert.Equal(t, b.ID, visible.Items[0].AssetID)
	duplicate := mustCreatePhotoSet(t, s, "Selected query")
	value := storetest.SnapshotTestQuery(t, `{}`)
	duplicate = mustChangeMembers(t, s, duplicate.ID, duplicate.Revision, true, photostore.PhotoSetSelection{Query: &value})
	ids, err := photostore.PhotoSetMemberIDs(ctx, s.DB, duplicate.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{b.ID}, ids)
	storetest.MustHideAsset(t, s, b.ID, b.Revision, true)
	token, _, err := s.UnlockPhotoHidden(ctx, "correct")
	require.NoError(t, err)
	unlocked := photostore.WithPhotoHiddenToken(ctx, token)
	summary, err = s.PhotoSet(unlocked, set.ID, "")
	require.NoError(t, err)
	require.Equal(t, &a.ID, summary.CoverAssetID)
	first, err := s.ListPhotoAssets(unlocked, photostore.PhotoBrowseRequest{Query: value, Hidden: true, PageSize: 1}, nil)
	require.NoError(t, err)
	require.NotNil(t, first.Next)
	_, err = s.ListPhotoAssets(unlocked, photostore.PhotoBrowseRequest{Query: value, PageSize: 1}, first.Next)
	require.ErrorIs(t, err, corestore.ErrInvalidPhotoCursor)
	require.NoError(t, s.LockPhotoHidden(ctx))
	_, err = s.ListPhotoAssets(unlocked, photostore.PhotoBrowseRequest{Query: value, Hidden: true, PageSize: 1}, first.Next)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
}

func TestPhotoHiddenAuditRestartAndDurableLockout(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	now := time.Now().UTC()
	s.PhotoHiddenNow = func() time.Time { return now }
	node := storetest.MustFile(t, s, s.RootID(), "private.jpg", storetest.FakeHash("a1"), 4, "image/jpeg")
	asset := storetest.MustAssetOf(t, s, node.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	_, err := s.InitializeAuditAuthority(ctx, s.RootID(), "api", nil)
	require.NoError(t, err)
	reopen := func() {
		path, driver := s.DBPath, s.Driver
		require.NoError(t, s.Close())
		s, err = store.Open(t.Context(), path, driver)
		require.NoError(t, err)
		s.PhotoHiddenNow = func() time.Time { return now }
	}
	reopen()
	defer func() { require.NoError(t, s.Close()) }()
	token, _, err := s.UnlockPhotoHidden(ctx, "correct")
	require.NoError(t, err)
	_, err = s.PhotoAssetByID(photostore.WithPhotoHiddenToken(ctx, token), asset.ID)
	require.NoError(t, err)
	reopen()
	_, err = s.PhotoAssetByID(photostore.WithPhotoHiddenToken(ctx, token), asset.ID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	token, _, err = s.UnlockPhotoHidden(ctx, "correct")
	require.NoError(t, err)
	require.NoError(t, s.LockPhotoHidden(ctx))
	_, err = s.PhotoAssetByID(photostore.WithPhotoHiddenToken(ctx, token), asset.ID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	for range 4 {
		_, _, err = s.UnlockPhotoHidden(ctx, "wrong")
		require.ErrorIs(t, err, photostore.ErrHiddenPasscode)
	}
	reopen()
	var lockout *photostore.HiddenLockoutError
	_, _, err = s.UnlockPhotoHidden(ctx, "wrong")
	require.ErrorAs(t, err, &lockout)
	reopen()
	_, _, err = s.UnlockPhotoHidden(ctx, "correct")
	require.ErrorAs(t, err, &lockout)
	now = now.Add(90*time.Second + time.Second/2)
	state, err := s.PhotoHiddenState(ctx)
	require.NoError(t, err)
	require.NotNil(t, state.LockedFor)
	assert.Equal(t, int64(210), *state.LockedFor, "remaining lockout rounds up to whole seconds")
	now = now.Add(time.Hour)
	state, err = s.PhotoHiddenState(ctx)
	require.NoError(t, err)
	assert.Nil(t, state.LockedUntil)
	assert.Nil(t, state.LockedFor)
	token, _, err = s.UnlockPhotoHidden(ctx, "correct")
	require.NoError(t, err)
	state, err = s.PhotoHiddenState(photostore.WithPhotoHiddenToken(ctx, token))
	require.NoError(t, err)
	require.NotNil(t, state.ExpiresIn)
	assert.Equal(t, int64(300), *state.ExpiresIn)
	now = now.Add(299*time.Second + time.Second/5)
	state, err = s.PhotoHiddenState(photostore.WithPhotoHiddenToken(ctx, token))
	require.NoError(t, err)
	require.NotNil(t, state.ExpiresIn)
	assert.Equal(t, int64(1), *state.ExpiresIn)
	now = now.Add(time.Second)
	state, err = s.PhotoHiddenState(photostore.WithPhotoHiddenToken(ctx, token))
	require.NoError(t, err)
	assert.Nil(t, state.ExpiresAt)
	assert.Nil(t, state.ExpiresIn)
	token, _, err = s.UnlockPhotoHidden(ctx, "correct")
	require.NoError(t, err)
	_, err = s.PhotoAssetByID(photostore.WithPhotoHiddenToken(ctx, token), asset.ID)
	require.NoError(t, err)
	var backup bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &backup))
	require.Contains(t, backup.String(), "photo_hidden_credential")
	require.Contains(t, backup.String(), `"hidden_at"`)
	require.Contains(t, backup.String(), `"operation":"hide"`)
	require.NotContains(t, backup.String(), token)
	require.NotContains(t, backup.String(), photostore.HiddenTokenDigest(token))
	require.NotContains(t, backup.String(), "photo_hidden_session")
	_, err = s.VerifyAudit(ctx, nil)
	require.NoError(t, err)
	target := storetest.New(t)
	target.PhotoHiddenNow = func() time.Time { return now }
	require.NoError(t, target.ImportMetadata(ctx, &backup))
	_, err = target.PhotoAssetByID(photostore.WithPhotoHiddenToken(ctx, token), asset.ID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	restored, err := target.PhotoAssetByID(storetest.UnlockedContext(ctx, t, target, "correct"), asset.ID)
	require.NoError(t, err)
	require.NotNil(t, restored.HiddenAt)
}

func checkPhotoHiddenVisibilityChangeID(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "private.jpg")
	require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
	initial, err := s.PhotoHiddenState(ctx)
	require.NoError(t, err)
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	before, err := s.PhotoHiddenState(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, before.ChangeID)
	require.NotEqual(t, initial.ChangeID, before.ChangeID)
	other := storetest.AlbumAsset(t, s, "visible.jpg")
	other = storetest.MustSetDisplay(t, s, other.ID, other.Revision, &other.Files[0].ID)
	other = mustExclude(t, s, other.ID, other.Revision)
	mustTrashAsset(t, s, other.ID, other.Revision)
	after, err := s.PhotoHiddenState(ctx)
	require.NoError(t, err)
	require.Equal(t, before.ChangeID, after.ChangeID)
}

func TestPhotoHiddenLockoutMetadata(t *testing.T) {
	t.Parallel()
	for _, failures := range []int{4, 5} {
		t.Run(strconv.Itoa(failures), func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
			for range failures {
				_, _, err := s.UnlockPhotoHidden(ctx, "wrong")
				require.Error(t, err)
			}
			var backup bytes.Buffer
			require.NoError(t, s.ExportMetadata(ctx, &backup))
			require.Contains(t, backup.String(), "photo_hidden_failure")
			data := backup.String()
			if failures == 5 {
				rejected := storetest.New(t)
				require.Error(t, rejected.ImportMetadata(ctx, strings.NewReader(strings.Replace(data, `"locked_until":"`, `"locked_until":"invalid`, 1))))
				for _, invalid := range []string{
					strings.Replace(data, `"failure_id":1`, `"failure_id":0`, 1),
					strings.Replace(data, `"occurred_at":"`, `"occurred_at":"invalid`, 1),
				} {
					rejected := storetest.New(t)
					require.Error(t, rejected.ImportMetadata(ctx, strings.NewReader(invalid)))
				}
			}
			target := storetest.New(t)
			require.NoError(t, target.ImportMetadata(ctx, &backup))
			var count int
			require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_hidden_failures`).Scan(&count))
			require.Equal(t, failures, count)
			var lockout *photostore.HiddenLockoutError
			_, _, err := target.UnlockPhotoHidden(ctx, "wrong")
			require.ErrorAs(t, err, &lockout)
			_, _, err = target.UnlockPhotoHidden(ctx, "correct")
			require.ErrorAs(t, err, &lockout)
		})
	}
}

func checkPhotoHiddenDisableRecordsEveryAsset(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
	for i := range 3 {
		storetest.AlbumAsset(t, s, fmt.Sprintf("synthetic-%d.jpg", i))
	}
	storetest.MustExec(t, s.DB, `UPDATE photo_assets SET hidden_at=$1`, time.Now().UTC().Format(corestore.TimestampLayout))
	require.NoError(t, s.DisablePhotoHidden(ctx, "correct"))
	var hidden, receipts int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_assets WHERE hidden_at IS NOT NULL`).Scan(&hidden))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_change_receipts WHERE operation='unhide'`).Scan(&receipts))
	require.Zero(t, hidden)
	require.Equal(t, 3, receipts)
}

func checkPhotoHiddenMutationGate(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "private.jpg")
	require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
	asset = storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	var receipts int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_change_receipts`).Scan(&receipts))
	mutations := []func() (photostore.PhotoAsset, error){
		func() (photostore.PhotoAsset, error) {
			return s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, false)
		},
		func() (photostore.PhotoAsset, error) {
			return s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
		},
		func() (photostore.PhotoAsset, error) {
			return s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
		},
		func() (photostore.PhotoAsset, error) { return s.TrashPhotoAsset(ctx, asset.ID, asset.Revision) },
		func() (photostore.PhotoAsset, error) {
			return s.PromotePhotoNode(ctx, asset.Files[0].NodeID, &asset.Revision, "", "")
		},
	}
	for _, mutate := range mutations {
		_, err := mutate()
		require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	}
	var afterReceipts int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_change_receipts`).Scan(&afterReceipts))
	require.Equal(t, receipts, afterReceipts)
	stored, err := photostore.PhotoAssetByIDQuery(ctx, s.DB, asset.ID)
	require.NoError(t, err)
	require.Equal(t, asset, stored)
}

func checkPhotoHiddenCoverAndPromoteAuthorization(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "private.jpg")
	target := storetest.AlbumAsset(t, s, "target.jpg")
	checkOwner := func(ctx context.Context, want error) {
		_, err := s.CreatePhotoAsset(ctx, asset.Files[0].NodeID, "", "")
		require.ErrorIs(t, err, want)
		if errors.Is(want, photostore.ErrHiddenLocked) {
			require.NotContains(t, err.Error(), asset.ID)
		} else {
			require.ErrorContains(t, err, asset.ID)
		}
		_, err = s.AttachPhotoFile(ctx, target.ID, target.Revision, asset.Files[0].NodeID, "", nil)
		require.ErrorIs(t, err, want)
		if errors.Is(want, photostore.ErrHiddenLocked) {
			require.NotContains(t, err.Error(), asset.ID)
		} else {
			require.ErrorContains(t, err, asset.ID)
		}
		unchanged, err := s.PhotoAssetByID(ctx, target.ID)
		require.NoError(t, err)
		require.Equal(t, target, unchanged)
	}
	checkOwner(ctx, corestore.ErrPhotoNodeOwned)
	album, err := s.CreatePhotoSet(ctx, "Synthetic")
	require.NoError(t, err)
	album, err = s.ChangePhotoSetMembers(ctx, album.ID, album.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	require.NoError(t, err)
	cover := &target.ID
	_, err = s.UpdatePhotoSet(ctx, album.ID, album.Revision, nil, nil, &cover)
	require.ErrorIs(t, err, photostore.ErrInvalidPhotoAlbum)
	require.NoError(t, s.SetupPhotoHidden(ctx, "correct"))
	asset, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	checkOwner(ctx, photostore.ErrHiddenLocked)
	cover = &asset.ID
	_, err = s.UpdatePhotoSet(ctx, album.ID, album.Revision, nil, nil, &cover)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	other, err := s.CreatePhotoSet(ctx, "Empty")
	require.NoError(t, err)
	_, err = s.UpdatePhotoSet(ctx, other.ID, other.Revision, nil, nil, &cover)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	token, _, err := s.UnlockPhotoHidden(ctx, "correct")
	require.NoError(t, err)
	unlocked := photostore.WithPhotoHiddenToken(ctx, token)
	checkOwner(unlocked, corestore.ErrPhotoNodeOwned)
	_, err = s.UpdatePhotoSet(unlocked, other.ID, other.Revision, nil, nil, &cover)
	require.ErrorIs(t, err, photostore.ErrInvalidPhotoAlbum)
	_, err = s.PromotePhotoNode(ctx, asset.Files[0].NodeID, nil, "", "")
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, err = s.PromotePhotoNode(unlocked, asset.Files[0].NodeID, nil, "", "")
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	require.ErrorContains(t, err, "needs its revision")
	_, err = s.UpdatePhotoSet(unlocked, album.ID, album.Revision, nil, nil, &cover)
	require.NoError(t, err)
	asset, err = s.SetPhotoAssetHidden(unlocked, asset.ID, asset.Revision, false)
	require.NoError(t, err)
	require.Nil(t, asset.HiddenAt)
}

func checkPhotoHiddenUnlockLifetimeOverride(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	now := time.Now().UTC()
	s.PhotoHiddenNow = func() time.Time { return now }
	require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
	settings := mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{HiddenUnlockLifetimeSeconds: new(int64(900))})
	_, expiry, err := s.UnlockPhotoHidden(t.Context(), "synthetic-passcode")
	require.NoError(t, err)
	require.Equal(t, now.Add(15*time.Minute), expiry)
	mustSetPhotoSettings(t, s, settings.Revision, photostore.PhotoSettingsUpdate{ResetHiddenUnlockLifetime: true})
	_, expiry, err = s.UnlockPhotoHidden(t.Context(), "synthetic-passcode")
	require.NoError(t, err)
	require.Equal(t, now.Add(5*time.Minute), expiry)
}
