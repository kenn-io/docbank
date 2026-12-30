package processingstore_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPagePublicationRollbackPostgres(t *testing.T) {
	t.Helper()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	request := storetest.PageStoreRequest(t, s)
	job, err := s.QueuePageJob(ctx, uuid.NewString(), request)
	require.NoError(t, err)
	claim, err := s.ClaimPageJob(ctx)
	require.NoError(t, err)
	frames := storetest.PageStoreFrames(t, request)
	require.NoError(t, s.PublishPageFrames(ctx, claim, frames))
	recipe := storetest.PageStoreRecipe()
	image := storetest.PageStoreImage(t, frames[0], recipe)
	before, err := s.PageInventory(ctx, request.Binding())
	require.NoError(t, err)
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	// The final job result fails after recipe, blob and image insertion.
	err = pgstoretest.RevokeColumnUpdates(ctx, setup, pgx.Identifier{role}.Sanitize(), "page_render_jobs", "results_json")
	require.NoError(t, err)
	require.ErrorContains(t, s.PublishPageImage(ctx, claim, image, recipe, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 10}), "permission denied")
	after, err := s.PageInventory(ctx, request.Binding())
	require.NoError(t, err)
	require.Equal(t, before, after)
	var blobs int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM blobs WHERE hash=$1`, image.SHA256).Scan(&blobs))
	require.Zero(t, blobs)
	_, err = setup.ExecContext(ctx, "GRANT UPDATE ON documents.page_render_jobs TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	for _, frame := range frames {
		require.NoError(t, s.PublishPageImage(ctx, claim, storetest.PageStoreImage(t, frame, recipe), recipe, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 10}))
	}
	require.NoError(t, s.FinishPageJob(ctx, claim, processingstore.PageJobCompleted, ""))
	done, err := s.PageJob(ctx, job.ID, request.Binding())
	require.NoError(t, err)
	require.Equal(t, processingstore.PageJobCompleted, done.State)
	require.Len(t, done.Results, 2)
	for _, frame := range frames {
		got, err := s.PageImage(ctx, request.Binding(), image.RecipeSHA256, frame.Page)
		require.NoError(t, err)
		require.Equal(t, storetest.PageStoreImage(t, frame, recipe), got.Image)
	}
	storetest.CheckRetentionMetadata(t, s)
}

func checkEmailPageSnapshotsPostgres(t *testing.T) {
	t.Helper()
	t.Run("email body", func(t *testing.T) {
		s := storetest.NewPostgresQueryStore(t)
		f := storetest.NewEmailFixture(t, s, "snapshot.eml")
		view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
		require.NoError(t, err)
		body := storetest.StageEmailBodyForTest(t, s, view)
		before, err := s.EmailMetadata(t.Context(), view.Version.ID)
		require.NoError(t, err)
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() { _, writeErr = s.PublishEmailBody(t.Context(), body) })
		during, err := reader.EmailMetadata(t.Context(), view.Version.ID)
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.Equal(t, before, during)
		after, err := s.EmailMetadata(t.Context(), view.Version.ID)
		require.NoError(t, err)
		require.Equal(t, "available", after.BodySearch.State)
		require.NotEqual(t, before, after)
	})
	t.Run("relation page", func(t *testing.T) {
		s := storetest.NewPostgresQueryStore(t)
		f := storetest.NewEmailFixture(t, s, "snapshot.eml")
		view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
		require.NoError(t, err)
		receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "snapshot"))
		require.NoError(t, err)
		query := document.EmailDocumentRelationQuery{ParentVersionID: view.Version.ID}
		before, err := s.EmailDocumentRelations(t.Context(), query)
		require.NoError(t, err)
		require.Equal(t, int64(1), before.Total)
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() {
			writeErr = s.RemoveEmailDocumentPublication(t.Context(), receipt.OperationID, receipt.RequestDigest)
		})
		during, err := reader.EmailDocumentRelations(t.Context(), query)
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.Equal(t, before, during)
		after, err := s.EmailDocumentRelations(t.Context(), query)
		require.NoError(t, err)
		require.Zero(t, after.Total)
		require.Empty(t, after.Items)
	})
	t.Run("page inventory", func(t *testing.T) {
		s := storetest.NewPostgresQueryStore(t)
		request := storetest.PageStoreRequest(t, s)
		_, err := s.QueuePageJob(t.Context(), uuid.NewString(), request)
		require.NoError(t, err)
		claim, err := s.ClaimPageJob(t.Context())
		require.NoError(t, err)
		frames := storetest.PageStoreFrames(t, request)
		require.NoError(t, s.PublishPageFrames(t.Context(), claim, frames))
		before, err := s.PageInventory(t.Context(), request.Binding())
		require.NoError(t, err)
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() {
			writeErr = s.PublishPageImage(t.Context(), claim, storetest.PageStoreImage(t, frames[0], storetest.PageStoreRecipe()), storetest.PageStoreRecipe(), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 10})
		})
		during, err := reader.PageInventory(t.Context(), request.Binding())
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.Equal(t, before, during)
		after, err := s.PageInventory(t.Context(), request.Binding())
		require.NoError(t, err)
		require.Len(t, after.Images, 1)
		require.NotEqual(t, before, after)
	})
}
