package peoplestore_test

import (
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestEmailDocumentsReleaseUsesRetryingBegin(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := storetest.New(t)
		f := storetest.NewEmailFixture(t, s, "source.eml")
		view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
		require.NoError(t, err)
		receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "contended-publication"))
		require.NoError(t, err)
		lock := storetest.HoldTestSQLiteWriter(t, s)
		done := make(chan error, 1)
		go func() {
			done <- s.RemoveEmailDocumentPublication(t.Context(), receipt.OperationID, receipt.RequestDigest)
		}()
		// The release's BEGIN has failed busy; only a retry can finish it.
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("release returned while the writer lock was held: %v", err)
		default:
		}
		require.NoError(t, lock.Rollback())
		require.NoError(t, <-done)
	})
}

// Losing the response must not duplicate children, and changing retry input
// must never reinterpret the original operation.
func checkEmailDocumentsPublicationRetryAndExactOccurrence(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "source.eml")
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	req := storetest.AttachmentRequest(t, s, view, "mail-publication-1")
	receipt, err := s.PublishEmailDocuments(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "complete", receipt.InventoryState)
	require.Len(t, receipt.Relations, 1)
	rel := receipt.Relations[0]
	require.Equal(t, "1.2", rel.PartPath)
	require.Equal(t, req.Parent, rel.Parent)
	require.NotNil(t, rel.Child)
	require.Equal(t, int64(4), rel.Child.Size)
	require.Equal(t, "decoded", rel.Outcome)
	require.NotEqual(t, rel.Parent.NodeID, rel.Child.NodeID)
	again, err := s.PublishEmailDocuments(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, receipt, again)
	req.DestinationRevision++
	_, err = s.PublishEmailDocuments(t.Context(), req)
	require.ErrorIs(t, err, processingstore.ErrEmailDocumentConflict)
	storetest.CheckRetentionMetadata(t, s)
}

func checkEmailDocumentsAtomicStaleDestinationAndExplicitReuse(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "source.eml")
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	req := storetest.AttachmentRequest(t, s, view, "mail-stale")
	req.DestinationRevision++
	_, err = s.PublishEmailDocuments(t.Context(), req)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM email_document_publications").Scan(&count))
	require.Zero(t, count)
	req = storetest.AttachmentRequest(t, s, view, "mail-first")
	first, err := s.PublishEmailDocuments(t.Context(), req)
	require.NoError(t, err)
	req = storetest.AttachmentRequest(t, s, view, "mail-second")
	second, err := s.PublishEmailDocuments(t.Context(), req)
	require.NoError(t, err)
	require.NotEqual(t, first.Relations[0].Child.NodeID, second.Relations[0].Child.NodeID)
	require.Equal(t, first.Relations[0].Child.SHA256, second.Relations[0].Child.SHA256)
	child := storetest.MustNode(t, s, first.Relations[0].Child.NodeID)
	other := storetest.MustFile(t, s, s.RootID(), "other-parent.eml", view.Version.BlobHash, view.Version.Size, "message/rfc822")
	otherPublication := f.Publication
	otherPublication.ContentVersionID = other.CurrentVersionID
	otherView, err := s.PublishEmailGeneration(t.Context(), otherPublication)
	require.NoError(t, err)
	req = storetest.AttachmentRequest(t, s, otherView, "mail-reuse")
	req.Reuse = []document.EmailDocumentReuse{{PartPath: "1.2", Child: *first.Relations[0].Child, Revision: child.Revision}}
	reused, err := s.PublishEmailDocuments(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, first.Relations[0].Child, reused.Relations[0].Child)
	page, err := s.EmailDocumentRelations(t.Context(), document.EmailDocumentRelationQuery{ChildVersionID: child.CurrentVersionID})
	require.NoError(t, err)
	require.Equal(t, int64(2), page.Total)
	require.NotEqual(t, page.Items[0].Relation.Parent.VersionID, page.Items[1].Relation.Parent.VersionID)
	storetest.CheckRetentionMetadata(t, s)
}

func TestEmailDocumentsAttachmentMediaTypes(t *testing.T) {
	t.Parallel()
	const pdf = "%PDF-1.4\nSynthetic attachment\n%%EOF\n"
	const raw = "Content-Type: multipart/mixed; boundary=mixed\n\n" +
		"--mixed\nContent-Type: text/plain\n\nSynthetic body\n" +
		"--mixed\nContent-Type: application/octet-stream\nContent-Disposition: attachment; filename=generic.pdf\n\n" + pdf +
		"--mixed\nContent-Type: text/csv\nContent-Disposition: attachment; filename=table.csv\n\n" + pdf +
		"--mixed\nContent-Type: application/vnd.ms-excel\nContent-Disposition: attachment; filename=report.CSV\n\nitem,count\nsynthetic,2\n" +
		"--mixed\nContent-Type: application/vnd.ms-excel\nContent-Disposition: attachment; filename=book.xls\n\nSynthetic workbook\n" +
		"--mixed\nContent-Type: application/csv\nContent-Disposition: attachment; filename=orders.csv\n\nitem,count\npear,3\n" +
		"--mixed\nContent-Type: application/x-msexcel\nContent-Disposition: attachment; filename=orders.tsv\n\nitem\tcount\nplum\t4\n" +
		// A real workbook under a .csv name keeps its type.
		"--mixed\nContent-Type: application/excel\nContent-Disposition: attachment; filename=renamed.csv\nContent-Transfer-Encoding: base64\n\n0M8R4KGxGuEAAAAAAAAAAA==\n" +
		"--mixed--\n"
	s := storetest.New(t)
	f := storetest.NewEmailSourceFixture(t, s, "generic.eml", strings.ReplaceAll(raw, "\n", "\r\n"))
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "generic-media"))
	require.NoError(t, err)
	media := map[string]string{}
	for _, rel := range receipt.Relations {
		require.NotNil(t, rel.Child, rel.PartPath)
		child := storetest.MustNode(t, s, rel.Child.NodeID)
		media[rel.Filename] = child.MimeType
	}
	require.Equal(t, map[string]string{
		"generic.pdf": "application/pdf",
		"table.csv":   "text/csv",
		"report.CSV":  "text/csv",
		"book.xls":    "application/vnd.ms-excel",
		"orders.csv":  "text/csv",
		"orders.tsv":  "text/tab-separated-values",
		"renamed.csv": "application/excel",
	}, media)
}

func TestEmailDocumentsEncryptedAncestry(t *testing.T) {
	t.Parallel()
	const encrypted = "Content-Type: multipart/encrypted; boundary=encrypted; protocol=\"application/pgp-encrypted\"\n\n" +
		"--encrypted\nContent-Type: application/pgp-encrypted\n\nVersion: 1\n" +
		"--encrypted\nContent-Type: application/octet-stream\nContent-Disposition: attachment; filename=encrypted.asc\n\nSynthetic ciphertext\n" +
		"--encrypted--\n"
	const nested = "Content-Type: multipart/mixed; boundary=nested\n\n" +
		"--nested\nContent-Type: text/plain\n\nSynthetic body\n" +
		"--nested\n" + encrypted +
		"--nested\nContent-Type: message/rfc822\nContent-Disposition: attachment; filename=forwarded.eml\n\n" + encrypted +
		"--nested\nContent-Type: application/pdf\nContent-Disposition: attachment; filename=plain.pdf\n\n%PDF-1.4\n" +
		"--nested--\n"
	for _, tc := range []struct {
		name     string
		source   string
		outcomes map[string]string
	}{
		{"root", encrypted, map[string]string{"1.1": "encrypted", "1.2": "encrypted"}},
		{"nested", nested, map[string]string{"1.2.1": "encrypted", "1.2.2": "encrypted", "1.3": "decoded", "1.4": "decoded"}},
		{"encrypted attached message", "Content-Type: multipart/encrypted; boundary=outer\n\n--outer\n" + nested + "--outer--\n", map[string]string{
			"1.1.1": "encrypted", "1.1.2.1": "encrypted", "1.1.2.2": "encrypted", "1.1.3": "encrypted", "1.1.4": "encrypted",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := storetest.New(t)
			f := storetest.NewEmailSourceFixture(t, s, "encrypted.eml", strings.ReplaceAll(tc.source, "\n", "\r\n"))
			view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
			require.NoError(t, err)
			receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "encrypted-publication"))
			require.NoError(t, err)
			require.Len(t, receipt.Relations, len(tc.outcomes))
			for _, rel := range receipt.Relations {
				require.Equal(t, tc.outcomes[rel.PartPath], rel.Outcome, rel.PartPath)
				if rel.Outcome == "encrypted" {
					require.Nil(t, rel.Child, rel.PartPath)
				} else {
					require.NotNil(t, rel.Child, rel.PartPath)
				}
			}
			document.EmailAttachmentParts(view.Evidence)
			for _, part := range view.Evidence.Inventory.Parts {
				if *part.Media.Declared != "multipart/encrypted" {
					require.Equal(t, document.EmailProtectionNone, part.Protection, "retained MIME protection changed at %s", part.Path)
				}
			}
			require.NoError(t, s.ValidateMetadata(t.Context()))
		})
	}
}

func checkEmailDocumentsExplicitRootAttachment(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	const payload = "%PDF-1.4\r\nSynthetic attachment\r\n%%EOF\r\n"
	for _, explicit := range []bool{false, true} {
		name := "body"
		raw := "Content-Type: text/plain\r\n\r\nSynthetic body\r\n"
		if explicit {
			name = "attachment"
			raw = "Content-Type: application/pdf\r\nContent-Disposition: attachment; filename=root.pdf\r\n\r\n" + payload
		}
		t.Run(name, func(t *testing.T) {
			s := open(t)
			f := storetest.NewEmailSourceFixture(t, s, "root.eml", raw)
			view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
			require.NoError(t, err)
			receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "root-publication"))
			require.NoError(t, err)
			if !explicit {
				require.Empty(t, receipt.Relations)
				return
			}
			require.Len(t, receipt.Relations, 1)
			relation := receipt.Relations[0]
			require.Equal(t, "1", relation.PartPath)
			require.Equal(t, "decoded", relation.Outcome)
			require.NotNil(t, relation.Child)
			require.Equal(t, []byte(payload), f.Bytes[relation.Child.SHA256])
			require.Equal(t, int64(len(payload)), relation.Child.Size)
			require.NotEqual(t, view.Version.BlobHash, relation.Child.SHA256)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}
