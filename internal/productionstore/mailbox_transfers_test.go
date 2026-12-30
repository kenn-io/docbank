package productionstore_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestMailboxTransferAtomicPublicationAndConcurrentRetry(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	f := storetest.NewEmailFixture(t, s, "seed.eml")
	require.NoError(t, s.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "external-synthetic", Owner: "one", Description: "Synthetic exported EML"}))
	run := storetest.MustIngestRun(t, s, "mailbox", "Synthetic EML transfer")
	p := productionstore.MailboxTransferPublication{Owner: "one", Run: run, Request: productionstore.MailboxTransferRequest{ArchiveID: "external-synthetic", Reference: "message-1", SHA256: storetest.FakeHash("00"), Size: 1, Settings: "settings-v1", DestinationID: s.RootID(), Name: "message.eml"}, Email: f.Publication}
	source, err := photostore.EmailVersion(ctx, s.DB, f.Publication.ContentVersionID)
	require.NoError(t, err)
	p.Request.SHA256 = source.BlobHash
	p.Request.Size = source.Size
	var before int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM nodes`).Scan(&before))
	storetest.MustExec(t, s.DB, `CREATE TRIGGER fail_mailbox_receipt BEFORE INSERT ON mailbox_transfer_receipts BEGIN SELECT RAISE(ABORT,'synthetic rollback between message and receipt'); END`)
	_, err = s.PublishMailboxTransfer(ctx, p)
	require.Error(t, err)
	var after int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM nodes`).Scan(&after))
	require.Equal(t, before, after)
	storetest.MustExec(t, s.DB, `DROP TRIGGER fail_mailbox_receipt`)
	var wg sync.WaitGroup
	results := make([]productionstore.MailboxTransferReceipt, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() { results[i], errs[i] = s.PublishMailboxTransfer(ctx, p) })
	}
	wg.Wait()
	for i := range 4 {
		require.NoError(t, errs[i])
		require.Equal(t, results[0], results[i])
	}
	receipt := results[0]
	require.NotEmpty(t, receipt.EmailAttachmentID)
	require.NotEmpty(t, receipt.DocumentPublicationID)
	children, err := s.EmailDocumentPublication(ctx, receipt.DocumentPublicationID)
	require.NoError(t, err)
	require.Len(t, children.Relations, 1)
	require.NoError(t, s.ValidateMetadata(ctx))
	out := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, out)
	again, err := restored.PublishMailboxTransfer(ctx, p)
	require.NoError(t, err)
	require.Equal(t, receipt, again)
	p.Request.Reference = "message-2"
	second, err := s.PublishMailboxTransfer(ctx, p)
	require.NoError(t, err)
	require.NotEqual(t, receipt.Target.NodeID, second.Target.NodeID)
	require.Equal(t, receipt.Target.SHA256, second.Target.SHA256)
}
