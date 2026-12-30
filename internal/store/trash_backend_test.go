package store_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func checkTrashRestorePostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, audited := range []bool{false, true} {
		name := "ordinary"
		if audited {
			name = "audited"
		}
		t.Run(name, func(t *testing.T) {
			s := storetest.NewPostgresQueryStore(t)
			ctx := t.Context()
			if audited {
				plan, err := s.PreviewInitialAudit(ctx, s.RootID(), "cli", nil)
				require.NoError(t, err)
				_, err = s.EnableInitialAudit(ctx, plan)
				require.NoError(t, err)
			}
			parent, _, err := s.MkdirPath(ctx, "/Documents")
			require.NoError(t, err)
			folder := storetest.MustDir(t, s, parent.ID, "Drafts")
			file := storetest.MustFile(t, s, folder.ID, "note.txt", storetest.FakeHash("a1"), 4, "text/plain")
			separate := storetest.MustFile(t, s, folder.ID, "old.txt", storetest.FakeHash("a2"), 4, "text/plain")
			separate = storetest.MustTrash(t, s, separate.ID, separate.Revision)
			folder = storetest.MustNode(t, s, folder.ID)
			trashed, original, err := s.TrashPathRevision(ctx, "/Documents/Drafts", folder.Revision)
			require.NoError(t, err)
			require.Equal(t, "/Documents/Drafts", original)
			require.Equal(t, new(s.RootID()), trashed.ParentID)
			child := storetest.MustNode(t, s, file.ID)
			require.Equal(t, trashed.TrashedAt, child.TrashedAt)
			require.Equal(t, file.Revision+1, child.Revision)
			_, err = s.NodeByPath(ctx, original)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			roots, err := s.TrashedRoots(ctx)
			require.NoError(t, err)
			require.Len(t, roots, 2)
			page, total, err := s.TrashedRootsPage(ctx, 1, 0)
			require.NoError(t, err)
			require.Equal(t, 2, total)
			require.Len(t, page, 1)
			require.Equal(t, folder.ID, page[0].ID)
			restored, path, err := s.Restore(ctx, folder.ID, trashed.Revision)
			require.NoError(t, err)
			cursorPage, _, more, err := s.TrashedRootsAfter(ctx, 1, store.TrashCursor{TrashedAt: *page[0].TrashedAt, ID: page[0].ID})
			require.NoError(t, err)
			require.False(t, more)
			require.Len(t, cursorPage, 1)
			require.Equal(t, separate.ID, cursorPage[0].ID)
			require.Equal(t, original, path)
			require.Nil(t, restored.TrashedAt)
			require.Equal(t, trashed.Revision+1, restored.Revision)
			trashedChildRev := child.Revision
			child = storetest.MustNodeAt(t, s, path+"/note.txt")
			require.Equal(t, file.ID, child.ID)
			require.Equal(t, trashedChildRev+1, child.Revision)
			require.Equal(t, file.CurrentVersionID, child.CurrentVersionID)
			retained := storetest.MustNode(t, s, separate.ID)
			require.Equal(t, separate, retained, "independently trashed files stay in trash")
			_, path, err = s.Restore(ctx, separate.ID, separate.Revision)
			require.NoError(t, err)
			require.Equal(t, "/Documents/Drafts/old.txt", path)
			require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				high, err := s.AuditNodeSequence(ctx, tx)
				if err != nil {
					return err
				}
				return s.ValidateMetadataState(ctx, tx, high)
			}))
		})
	}
}

func checkTrashRestoreNamesPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	parent := storetest.MustDir(t, s, s.RootID(), "Drafts")
	file := storetest.MustFile(t, s, parent.ID, "report.txt", storetest.FakeHash("b2"), 4, "text/plain")
	file = storetest.MustTrash(t, s, file.ID, file.Revision)
	// An unavailable original parent falls back to the root. Fill the first
	// two names and a later suffix to exercise the recursive first-gap query.
	storetest.MustTrash(t, s, parent.ID, corestore.UnconditionalRev)
	for _, name := range []string{"report.txt", "report (2).txt", "report (4).txt"} {
		storetest.MustFile(t, s, s.RootID(), name, file.BlobHash, file.Size, file.MimeType)
	}
	restored, path, err := s.Restore(ctx, file.ID, file.Revision)
	require.NoError(t, err)
	require.Equal(t, "/report (3).txt", path)
	require.Equal(t, new(s.RootID()), restored.ParentID)
	require.Equal(t, file.CurrentVersionID, restored.CurrentVersionID)
}

func checkTrashPageSnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	node := storetest.MustDir(t, s, s.RootID(), "recover")
	node = storetest.MustTrash(t, s, node.ID, node.Revision)
	conn, err := s.DB.Conn(ctx)
	require.NoError(t, err)
	var config *pgx.ConnConfig
	require.NoError(t, conn.Raw(func(driverConn any) error {
		pgConn, ok := driverConn.(interface{ Conn() *pgx.Conn })
		require.True(t, ok)
		config = pgConn.Conn().Config().Copy()
		return nil
	}))
	require.NoError(t, conn.Close())
	var writeErr error
	config.Tracer = &storetest.AfterFirstSelect{Run: func() {
		_, _, writeErr = s.Restore(ctx, node.ID, node.Revision)
	}}
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := store.New(&corestore.Core{DB: db, PostgresSchema: s.PostgresSchema, Root: s.RootID()})
	page, total, err := reader.TrashedRootsPage(ctx, 1, 0)
	require.NoError(t, writeErr)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, page, 1)
	require.Equal(t, node.ID, page[0].ID)
	page, total, err = s.TrashedRootsPage(ctx, 1, 0)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, page)
}

func checkPhotoTrashRestorePostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, audited := range []bool{false, true} {
		t.Run(fmt.Sprintf("audited=%t", audited), func(t *testing.T) {
			ctx := t.Context()
			setup, owner, login := storetest.NewTemplateDatabase(t)
			target := storetest.OpenPostgresStore(t, owner, login)
			source := storetest.New(t)
			source.Vault = target.Vault
			_, err := source.WriteDB.ExecContext(ctx, `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
			require.NoError(t, err)
			asset, nodes := storetest.PhotoTrashFixture(t, source)
			folder := storetest.MustDir(t, source, source.RootID(), "Photos")
			for _, node := range nodes {
				parent := storetest.MustNode(t, source, *node.ParentID)
				storetest.MustMove(t, source, parent.ID, folder.ID, parent.Name, parent.Revision)
			}
			raw := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW)
			storetest.ImportXMP(t, source, raw.ID, vaultrecord.PhotoAuthored{Rating: 3, Confirmed: vaultrecord.PhotoConfirmedRating}, "retained keyword")
			if audited {
				plan, err := source.PreviewInitialAudit(ctx, source.RootID(), "cli", nil)
				require.NoError(t, err)
				_, err = source.EnableInitialAudit(ctx, plan)
				require.NoError(t, err)
			}
			tables := append(append([]string{}, storetest.PostgresEnrollmentCatalogs...), "blob_locations", "blob_packs", "blob_pack_entries", "photo_source_claims", "photo_timeline")
			storetest.CopyStoreCatalogFixture(t, source, setup, tables)
			target.PrimaryStoreID = source.PrimaryStoreID
			// Compare real operations with SQLite's retained triggers, not a second
			// implementation of the queue or sidecar receipt rules.
			check := func() {
				require.Equal(t, readTrashPhotoState(t, source, asset.ID), readTrashPhotoState(t, target, asset.ID))
				for _, s := range []*store.Store{source, target} {
					require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
						high, err := s.AuditNodeSequence(ctx, tx)
						if err != nil {
							return err
						}
						return s.ValidateMetadataState(ctx, tx, high)
					}))
				}
			}
			check()
			for _, action := range []string{"sidecar revision drift", "member restore", "sidecar trash", "sidecar restore", "partial group", "whole group", "member restore", "folder trash", "folder restore", "complete subtree trash", "complete subtree restore"} {
				for _, s := range []*store.Store{source, target} {
					switch action {
					case "sidecar revision drift":
						_, err = s.TrashPhotoAsset(ctx, asset.ID, asset.Revision-1)
					case "sidecar trash":
						_, _, err = s.Trash(ctx, nodes[2].ID, corestore.UnconditionalRev)
					case "sidecar restore":
						_, _, err = s.Restore(ctx, nodes[2].ID, corestore.UnconditionalRev)
					case "partial group":
						_, _, err = s.Trash(ctx, nodes[1].ID, corestore.UnconditionalRev)
					case "whole group":
						current, e := photostore.PhotoAssetByIDQuery(ctx, s.DB, asset.ID)
						require.NoError(t, e)
						_, err = s.TrashPhotoAsset(ctx, asset.ID, current.Revision)
					case "member restore":
						_, _, err = s.Restore(ctx, raw.NodeID, corestore.UnconditionalRev)
					case "folder trash":
						_, _, err = s.Trash(ctx, *nodes[0].ParentID, corestore.UnconditionalRev)
					case "folder restore":
						_, _, err = s.Restore(ctx, raw.NodeID, corestore.UnconditionalRev)
					case "complete subtree trash":
						_, _, err = s.Trash(ctx, folder.ID, corestore.UnconditionalRev)
					case "complete subtree restore":
						_, _, err = s.Restore(ctx, folder.ID, corestore.UnconditionalRev)
					}
					require.NoError(t, err, action)
				}
				check()
				if action == "whole group" {
					page, total, err := target.TrashedRootsPage(ctx, 1, 0)
					require.NoError(t, err)
					require.Equal(t, 1, total)
					require.Len(t, page, 1)
					require.Equal(t, asset.ID, page[0].PhotoAssetID)
					require.Equal(t, 3, page[0].PhotoFileCount)
					display, ok := photostore.PhotoFileByID(asset.Files, *asset.DisplayFileID)
					require.True(t, ok)
					require.Equal(t, display.NodeID, page[0].ID)
				}
			}
			// The final receipt is written after node mutations and audit advancement.
			// Fail that write and verify the operation retains none of its earlier work.
			before := readTrashPhotoState(t, target, asset.ID)
			var records int
			require.NoError(t, target.DB.QueryRowContext(ctx, `SELECT count(*) FROM audit_records`).Scan(&records))
			var role string
			require.NoError(t, target.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
			_, err = setup.ExecContext(ctx, `REVOKE INSERT ON documents.photo_change_receipts FROM `+pgx.Identifier{role}.Sanitize())
			require.NoError(t, err)
			current, err := photostore.PhotoAssetByIDQuery(ctx, target.DB, asset.ID)
			require.NoError(t, err)
			_, err = target.TrashPhotoAsset(ctx, asset.ID, current.Revision)
			require.ErrorContains(t, err, "permission denied for table photo_change_receipts")
			require.Equal(t, before, readTrashPhotoState(t, target, asset.ID))
			var after int
			require.NoError(t, target.DB.QueryRowContext(ctx, `SELECT count(*) FROM audit_records`).Scan(&after))
			require.Equal(t, records, after)
		})
	}
}

type trashPhotoState struct {
	Nodes    []corestore.Node
	Asset    any
	Receipts []string
	Queue    []string
	Inputs   []string
}

func readTrashPhotoState(t *testing.T, s *store.Store, assetID string) trashPhotoState {
	t.Helper()
	ctx := t.Context()
	var out trashPhotoState
	require.NoError(t, corestore.QueryRows(ctx, s.DB, `SELECT `+corestore.NodeCols+` FROM `+corestore.NodeFrom+` ORDER BY n.id`, nil, func(rows *sql.Rows) error {
		node, err := corestore.ScanNode(rows)
		if err != nil {
			return err
		}
		// Separate executions have different clocks; identity, revisions, bytes,
		// topology and trash presence must still be equal.
		node.ModifiedAt = ""
		if node.TrashedAt != nil {
			node.TrashedAt = new("trashed")
		}
		out.Nodes = append(out.Nodes, node)
		return nil
	}))
	asset, err := photostore.PhotoAssetByIDQuery(ctx, s.DB, assetID)
	require.NoError(t, err)
	out.Asset = photostore.PhotoAssetState(asset, nil)
	for _, q := range []struct {
		sql  string
		dest *[]string
	}{
		{`SELECT operation||':'||before_json||':'||after_json FROM photo_change_receipts ORDER BY operation,before_revision,after_revision,before_json,after_json`, &out.Receipts},
		{`SELECT asset_id FROM photo_xmp_unsettled ORDER BY asset_id`, &out.Queue},
		{`SELECT file_id||':'||token FROM photo_xmp_inputs ORDER BY file_id`, &out.Inputs},
	} {
		require.NoError(t, corestore.QueryRows(ctx, s.DB, q.sql, nil, func(rows *sql.Rows) error {
			var value string
			if err := rows.Scan(&value); err != nil {
				return err
			}
			*q.dest = append(*q.dest, value)
			return nil
		}))
	}
	return out
}
