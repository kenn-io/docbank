package photostore_test

import (
	"fmt"
	"strconv"
	"testing"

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

func checkPreviewBatchRecipes(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	var versions []string
	recipes := make(map[string]string)
	expected := make(map[string]map[string]processingstore.VisualPreviewGeneration)
	for i := range 2 {
		node := storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("photo-%d.jpg", i), storetest.FakeHash(fmt.Sprintf("%02x", 0x41+i)), 12, "image/jpeg")
		versions = append(versions, node.CurrentVersionID)
		expected[node.CurrentVersionID] = make(map[string]processingstore.VisualPreviewGeneration)
		for j, edge := range []int{512, 2560, 4096} {
			recipe := storetest.VisualPreviewRecipe()
			recipe.MaxEdgePixels = edge
			canonical := storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.FakeHash("43"), 9, recipe)
			generation, err := s.PublishVisualPreviewGeneration(ctx, node.CurrentVersionID, canonical, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
			require.NoError(t, err)
			if j < 2 {
				recipes[strconv.Itoa(edge)] = generation.RecipeFingerprint
				expected[node.CurrentVersionID][generation.RecipeFingerprint] = generation
			}
		}
	}
	// Repeated and absent versions must not add results; unrequested recipes stay out.
	versions = append(versions, versions[0], "d7adc0ca-cfdc-4c33-a6d8-06a2b13c50bc")
	got, err := photostore.PhotoPreviewGenerations(ctx, s.DB, versions, recipes)
	require.NoError(t, err)
	require.Equal(t, expected, got)
}

func checkVisualPreviewPublicationRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("61"), 12, "image/jpeg")
	physical := &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9}
	first, err := s.PublishVisualPreview(ctx, node.CurrentVersionID, storetest.ReadyVisualPreview(t, node.BlobHash, storetest.FakeHash("62"), 9), physical)
	require.NoError(t, err)
	recipe := storetest.VisualPreviewRecipe()
	recipe.MaxEdgePixels = 512
	next := storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.FakeHash("63"), 9, recipe)
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	role = pgx.Identifier{role}.Sanitize()
	// Fail the head write after the output blob and generation have been inserted.
	err = pgstoretest.RevokeColumnUpdates(ctx, setup, role, "visual_preview_heads", "generation_id", "published_at")
	require.NoError(t, err)
	_, err = s.PublishVisualPreview(ctx, node.CurrentVersionID, next, physical)
	require.ErrorContains(t, err, "permission denied")
	view, err := s.ContentVersionVisualPreview(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	require.Equal(t, first.GenerationID, view.Generation.GenerationID)
	_, err = s.BlobInfo(ctx, storetest.FakeHash("63"))
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM visual_preview_generations`).Scan(&count))
	require.Equal(t, 1, count)
	_, err = setup.ExecContext(ctx, "GRANT UPDATE ON documents.visual_preview_heads TO "+role)
	require.NoError(t, err)
	second, err := s.PublishVisualPreview(ctx, node.CurrentVersionID, next, physical)
	require.NoError(t, err)
	view, err = s.ContentVersionVisualPreview(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	require.Equal(t, second.GenerationID, view.Generation.GenerationID)
	storetest.CheckRetentionMetadata(t, s)
}

func checkVisualEvidenceSnapshotsPostgres(t *testing.T) {
	t.Helper()
	for _, operation := range []string{"preview-head", "preview-recipe", "pdf-receipt", "pdf-receipts"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			s := storetest.NewPostgresQueryStore(t)
			ctx := t.Context()
			var read func(*store.Store) (any, error)
			var mutate func() error
			var versionID string
			if operation == "preview-head" || operation == "preview-recipe" {
				node := storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("71"), 12, "image/jpeg")
				versionID = node.CurrentVersionID
				mutate = func() error {
					updated, _, err := s.ReplaceContent(ctx, node.ID, node.Revision, storetest.FakeHash("73"), 12, "image/jpeg")
					if err != nil {
						return err
					}
					_, err = s.PruneContentVersions(ctx, node.ID, updated.Revision, store.VersionPruneSelector{VersionIDs: []string{versionID}}, true)
					return err
				}
				generation, err := s.PublishVisualPreview(ctx, versionID, storetest.ReadyVisualPreview(t, node.BlobHash, storetest.FakeHash("72"), 9), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
				require.NoError(t, err)
				read = func(reader *store.Store) (any, error) {
					if operation == "preview-head" {
						return reader.ContentVersionVisualPreview(ctx, versionID)
					}
					return reader.ContentVersionVisualPreviewByRecipe(ctx, versionID, generation.RecipeFingerprint)
				}
			} else {
				storetest.SeedRenditionCatalogVersions(t, s)
				attachment := storetest.StageEmailPDFFixture(t, s)
				require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
				versionID = attachment.ContentVersionID
				mutate = func() error {
					_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versionID}})
					return err
				}
				read = func(reader *store.Store) (any, error) {
					if operation == "pdf-receipt" {
						return reader.EmailPDFReceipt(ctx, versionID, attachment.Profile.Fingerprint)
					}
					return reader.EmailPDFReceipts(ctx, versionID)
				}
			}
			before, err := read(s)
			require.NoError(t, err)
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
				mutationErr = mutate()
				changed = true
			}}
			db := stdlib.OpenDB(*cfg)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			reader := store.New(&corestore.Core{DB: db, Root: s.Root, Vault: s.Vault, PostgresSchema: s.PostgresSchema})
			during, err := read(reader)
			require.NoError(t, mutationErr)
			require.True(t, changed)
			require.NoError(t, err)
			require.Equal(t, before, during)
			after, err := read(s)
			if operation == "pdf-receipts" {
				require.NoError(t, err)
				require.Empty(t, after)
			} else {
				require.ErrorIs(t, err, corestore.ErrNotFound)
			}
		})
	}
}
