package peoplestore_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
)

func checkEmailPublicationBeginFailurePostgres(t *testing.T) {
	t.Helper()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	f := storetest.NewEmailFixture(t, s, "begin-failure.eml")
	view, err := s.PublishEmailGeneration(ctx, f.Publication)
	require.NoError(t, err)
	receipt, err := s.PublishEmailDocuments(ctx, storetest.AttachmentRequest(t, s, view, "begin-failure"))
	require.NoError(t, err)

	var disconnected bool
	var disconnectErr error
	config := s.PostgresConfig.Copy()
	config.Tracer = storetest.RenditionQueryStart(func(ctx context.Context, conn *pgx.Conn, query pgx.TraceQueryStartData) {
		if !disconnected && strings.HasPrefix(query.SQL, "begin ") {
			disconnectErr = setup.QueryRowContext(ctx, `SELECT pg_terminate_backend($1,5000)`, conn.PgConn().PID()).Scan(&disconnected)
		}
	})
	s.WriteDB = stdlib.OpenDB(*config)

	err = s.RemoveEmailDocumentPublication(ctx, receipt.OperationID, receipt.RequestDigest)
	require.NoError(t, disconnectErr)
	require.True(t, disconnected)
	require.ErrorIs(t, err, corestore.ErrBeginTx)
	stored, err := s.EmailDocumentPublication(ctx, receipt.OperationID)
	require.NoError(t, err)
	require.Equal(t, receipt, stored)

	require.NoError(t, s.RemoveEmailDocumentPublication(ctx, receipt.OperationID, receipt.RequestDigest))
	_, err = s.EmailDocumentPublication(ctx, receipt.OperationID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkEmailPublicationRollbackPostgres(t *testing.T) {
	t.Helper()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	role = pgx.Identifier{role}.Sanitize()
	f := storetest.NewEmailFixture(t, s, "rollback.eml")
	before := emailTableCounts(t, s)
	_, err := setup.ExecContext(ctx, "REVOKE INSERT ON documents.email_heads FROM "+role)
	require.NoError(t, err)
	_, err = s.PublishEmailGeneration(ctx, f.Publication)
	require.ErrorContains(t, err, "permission denied")
	require.Equal(t, before, emailTableCounts(t, s), "inventory and staging roll back with the head")
	_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.email_heads TO "+role)
	require.NoError(t, err)
	view, err := s.PublishEmailGeneration(ctx, f.Publication)
	require.NoError(t, err)

	plan, err := s.PreviewInitialAudit(ctx, s.RootID(), "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(ctx, plan)
	require.NoError(t, err)
	// Fail after the child and its audited creation, before the publication receipt.
	beforeAudit, err := s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	var beforeNodes int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM nodes`).Scan(&beforeNodes))
	request := storetest.AttachmentRequest(t, s, view, "rollback-child")
	_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.email_document_publications FROM "+role)
	require.NoError(t, err)
	_, err = s.PublishEmailDocuments(ctx, request)
	require.ErrorContains(t, err, "permission denied")
	afterAudit, err := s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, beforeAudit, afterAudit)
	var afterNodes int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM nodes`).Scan(&afterNodes))
	require.Equal(t, beforeNodes, afterNodes)
	_, err = s.EmailDocumentPublication(ctx, request.OperationID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	storetest.CheckRetentionMetadata(t, s)
	_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.email_document_publications TO "+role)
	require.NoError(t, err)
	_, err = s.PublishEmailDocuments(ctx, request)
	require.NoError(t, err)

	// Fail after serving heads change, at the final body association write.
	body := storetest.StageEmailBodyForTest(t, s, view)
	_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.email_body_results FROM "+role)
	require.NoError(t, err)
	_, err = s.PublishEmailBody(ctx, body)
	require.ErrorContains(t, err, "permission denied")
	current, err := s.EmailMetadata(ctx, view.Version.ID)
	require.NoError(t, err)
	require.Equal(t, "pending", current.BodySearch.State)
	_, err = s.ActiveRendition(ctx, view.Version.ID, body.RenditionAttachment.Profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var heads int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM rendition_lexical_heads`).Scan(&heads))
	require.Zero(t, heads)
	_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.email_body_results TO "+role)
	require.NoError(t, err)
	_, err = s.PublishEmailBody(ctx, body)
	require.NoError(t, err)
	storetest.CheckRetentionMetadata(t, s)
}
