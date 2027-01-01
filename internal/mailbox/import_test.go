package mailbox

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/productionstore"
)

func TestMailboxImportCompleteDistinctOccurrencesAndContinuation(t *testing.T) {
	checkMailboxImportCompleteDistinctOccurrencesAndContinuation(t, mailboxFixture(t))
}

func checkMailboxImportCompleteDistinctOccurrencesAndContinuation(t *testing.T, f *Service) {
	t.Helper()
	ctx := t.Context()
	message := separator + "Subject: Synthetic archive\nMessage-ID: <repeated@example.test>\nX-Gmail-Labels: Inbox,Project\nContent-Type: text/plain\n\nSynthetic body.\n"
	raw := []byte(message + message + message)
	c := productionstore.MailboxContainerRequest{ID: "archive", Owner: "one", SHA256: hashBytes(raw), Size: int64(len(raw)), Format: "mbox"}
	_, err := f.Store.BeginMailboxContainer(ctx, c)
	require.NoError(t, err)
	require.NoError(t, f.UploadChunk(ctx, "one", c.ID, 0, c.SHA256, c.Size, bytes.NewReader(raw)))
	_, err = f.Seal(ctx, "one", c.ID)
	require.NoError(t, err)
	request := productionstore.MailboxJobRequest{ID: "import", ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{DestinationID: f.Store.RootID()}}
	tag, err := f.Store.CreateTag(ctx, "Mapped project")
	require.NoError(t, err)
	request.Settings.LabelTags = map[string]string{"Project": tag.ID}
	for i := range 99 {
		request.Settings.LabelTags[fmt.Sprintf("%03d-%s", i, strings.Repeat("x", 248))] = tag.ID
	}
	_, err = f.Store.BeginMailboxJob(ctx, "one", request)
	require.NoError(t, err)
	job, err := f.Store.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.NoError(t, f.runJob(ctx, job, 2))
	partial, err := f.Store.MailboxJob(ctx, "one", job.ID)
	require.NoError(t, err)
	require.Equal(t, "partial", partial.State)
	require.False(t, partial.ScannedTail)
	require.Equal(t, int64(2), partial.Imported)
	_, err = f.Store.ResumeMailboxJob(ctx, "one", request, true)
	require.NoError(t, err)
	job, err = f.Store.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.NoError(t, f.RunJob(ctx, job))
	complete, err := f.Store.MailboxJob(ctx, "one", job.ID)
	require.NoError(t, err)
	require.Equal(t, "complete", complete.State)
	require.True(t, complete.ScannedTail)
	require.Equal(t, int64(3), complete.Imported)
	occurrences, err := f.Store.MailboxOccurrences(ctx, "one", job.ID, 0, 100)
	require.NoError(t, err)
	require.Len(t, occurrences, 3)
	require.Equal(t, []string{"Inbox", "Project"}, occurrences[0].Location.Labels)
	first, err := f.Store.MailboxTransfer(ctx, "one", "mailbox:"+job.CollectionID, "0:1")
	require.NoError(t, err)
	require.Equal(t, first.Target.SHA256, occurrences[0].Location.EMLSHA256)
	require.Equal(t, first.Target.Size, occurrences[0].Location.EMLSize)
	require.Equal(t, first.Target, *occurrences[0].Target)
	second, err := f.Store.MailboxTransfer(ctx, "one", "mailbox:"+job.CollectionID, "0:2")
	require.NoError(t, err)
	require.Equal(t, first.Target.SHA256, second.Target.SHA256)
	require.NotEqual(t, first.Target.NodeID, second.Target.NodeID)
	tags, _, err := f.Store.NodeTags(ctx, first.Target.NodeID, 100, 0)
	require.NoError(t, err)
	require.Len(t, tags, 1)
	require.Equal(t, tag.ID, tags[0].ID)
	require.NoError(t, f.Store.ValidateMetadata(ctx))
	checkMailboxCollectionArchive(t, f, complete, occurrences)
}

type mailboxArchiveGate struct{}

func (mailboxArchiveGate) MutateContext(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

func checkMailboxCollectionArchive(t *testing.T, f *Service, job productionstore.MailboxJob, occurrences []productionstore.MailboxOccurrence) {
	t.Helper()
	ctx := t.Context()
	source, err := f.Store.CreateExportSource(ctx, job.Owner, bundle.SourceRequest{
		OperationID:  uuid.New().String(),
		Kind:         "mailbox_collection",
		CollectionID: job.CollectionID,
	}, nil)
	require.NoError(t, err)
	require.Equal(t, 3, source.Total)
	plan, err := f.Store.CreateExportPlan(ctx, job.Owner, bundle.PlanRequest{
		OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash,
		Roles: []bundle.RolePolicy{{Role: "original"}},
	})
	require.NoError(t, err)
	exportJob, err := f.Store.QueueExportJob(ctx, job.Owner, bundle.JobRequest{
		OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint,
	})
	require.NoError(t, err)
	w, err := processing.NewExportWorker(f.Store, f.Blobs, f.Spool, mailboxArchiveGate{})
	require.NoError(t, err)
	processed, err := w.RunOne(ctx)
	require.NoError(t, err)
	require.True(t, processed)

	file, receipt, release, err := w.Lease(ctx, job.Owner, exportJob.ID)
	require.NoError(t, err)
	defer release()
	archive, err := zip.NewReader(file, receipt.Size)
	require.NoError(t, err)
	want := make(map[string]string, len(occurrences))
	for _, o := range occurrences {
		require.NotNil(t, o.Target)
		path := fmt.Sprintf("documents/%d/%s/original", o.Target.NodeID, o.Target.VersionID)
		want[path] = o.Target.SHA256
	}
	got := make(map[string]string)
	for _, entry := range archive.File {
		if !strings.HasSuffix(entry.Name, "/original") {
			continue
		}
		body, err := entry.Open()
		require.NoError(t, err)
		data, readErr := io.ReadAll(body)
		require.NoError(t, errors.Join(readErr, body.Close()))
		require.Contains(t, string(data), "Synthetic body.")
		require.NotContains(t, got, entry.Name)
		got[entry.Name] = hashBytes(data)
	}
	require.Equal(t, want, got, "each occurrence retains its own exported original")
}

func TestMailboxPreviewBoundsEntryResults(t *testing.T) {
	f := mailboxFixture(t)
	ctx := t.Context()
	var raw bytes.Buffer
	z := zip.NewWriter(&raw)
	for i := range 101 {
		w, err := z.Create(fmt.Sprintf("Takeout/Mail/%03d.mbox", i))
		require.NoError(t, err)
		_, err = io.WriteString(w, separator+"Subject: Synthetic\n\nBody\n")
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	c := productionstore.MailboxContainerRequest{ID: "preview", Owner: "one", SHA256: hashBytes(raw.Bytes()), Size: int64(raw.Len()), Format: "zip"}
	_, err := f.Store.BeginMailboxContainer(ctx, c)
	require.NoError(t, err)
	require.NoError(t, f.UploadChunk(ctx, c.Owner, c.ID, 0, c.SHA256, c.Size, bytes.NewReader(raw.Bytes())))
	_, err = f.Seal(ctx, c.Owner, c.ID)
	require.NoError(t, err)
	preview, err := f.Preview(ctx, c.Owner, c.ID, "mboxrd")
	require.NoError(t, err)
	require.Len(t, preview.Entries, 100)
	require.Equal(t, 101, preview.EntryCount)
	require.Len(t, preview.Samples, 3)
	require.True(t, preview.HasMore)
}

func TestMailboxMalformedEntryReportsPartialCommittedWork(t *testing.T) {
	checkMailboxMalformedEntryReportsPartialCommittedWork(t, mailboxFixture(t))
}

func checkMailboxMalformedEntryReportsPartialCommittedWork(t *testing.T, f *Service) {
	t.Helper()
	ctx := t.Context()
	var raw bytes.Buffer
	z := zip.NewWriter(&raw)
	good := separator + "Subject: Synthetic\n\nBody\n"
	// The macOS metadata entries are skipped, so only 1.mbox fails.
	for _, file := range [][2]string{{"__MACOSX/._0.mbox", "metadata"}, {"0.mbox", good}, {"mail/._0.mbox", "metadata"}, {"1.mbox", "not a mailbox"}} {
		w, err := z.Create(file[0])
		require.NoError(t, err)
		_, err = io.WriteString(w, file[1])
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	c := productionstore.MailboxContainerRequest{ID: "partial-source", Owner: "one", SHA256: hashBytes(raw.Bytes()), Size: int64(raw.Len()), Format: "zip"}
	_, err := f.Store.BeginMailboxContainer(ctx, c)
	require.NoError(t, err)
	require.NoError(t, f.UploadChunk(ctx, c.Owner, c.ID, 0, c.SHA256, c.Size, bytes.NewReader(raw.Bytes())))
	_, err = f.Seal(ctx, c.Owner, c.ID)
	require.NoError(t, err)
	_, err = f.Store.BeginMailboxJob(ctx, c.Owner, productionstore.MailboxJobRequest{ID: "partial-job", ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{DestinationID: f.Store.RootID()}})
	require.NoError(t, err)
	j, err := f.Store.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	_, err = f.Preview(ctx, c.Owner, c.ID, "mboxrd")
	require.ErrorContains(t, err, `ZIP entry "1.mbox"`)
	require.ErrorContains(t, f.RunJob(ctx, j), `ZIP entry "1.mbox"`)
	got, err := f.Store.MailboxJob(ctx, c.Owner, j.ID)
	require.NoError(t, err)
	require.Equal(t, "partial", got.State)
	require.Equal(t, int64(1), got.Imported)
	require.False(t, got.ScannedTail)
	// Jobs from before macOS metadata was skipped hold a hash for every listed
	// entry. They resume only while a job still stores all of them.
	require.Len(t, got.EntryHashes, 4)
}

// A message cut off before its closing boundary keeps its original bytes and the
// parts that arrived. Any other incomplete inventory is still refused.
func TestMailboxTransferKeepsCutOffMessage(t *testing.T) {
	f := mailboxFixture(t)
	ctx := t.Context()
	require.NoError(t, f.Store.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "external", Owner: "one", Description: "Synthetic"}))
	transfer := func(reference, raw string) (productionstore.MailboxTransferReceipt, error) {
		return f.Transfer(ctx, "one", productionstore.MailboxTransferRequest{ArchiveID: "external", Reference: reference, SHA256: hashBytes([]byte(raw)), Size: int64(len(raw)), Settings: "v1", DestinationID: f.Store.RootID(), Name: reference + ".eml"}, strings.NewReader(raw))
	}
	const head = "Subject: Synthetic\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n"
	raw := head + "--m\r\nContent-Type: text/plain\r\n\r\nBody."
	receipt, err := transfer("cut-off", raw)
	require.NoError(t, err)
	require.Equal(t, hashBytes([]byte(raw)), receipt.Target.SHA256)
	view, err := f.Store.EmailMetadata(ctx, receipt.Target.VersionID)
	require.NoError(t, err)
	require.Equal(t, document.EmailInventoryPartial, view.Evidence.Inventory.State)
	body := view.Evidence.Inventory.Parts[1].BodyUTF8
	require.NotNil(t, body)
	stream, _, err := f.Blobs.OpenStreamContext(ctx, body.SHA256)
	require.NoError(t, err)
	text, err := io.ReadAll(stream)
	require.NoError(t, errors.Join(err, stream.Close()))
	require.Equal(t, "Body.", string(text))

	_, err = transfer("no-parts", head)
	require.ErrorIs(t, err, ErrRejected)
	_, err = transfer("too-deep", strings.Repeat("Content-Type: message/rfc822\r\n\r\n", 200)+"Body.")
	require.ErrorIs(t, err, ErrRejected)
	_, err = f.Store.MailboxTransfer(ctx, "one", "external", "too-deep")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestMailboxContinuesAfterCompressedAttachment(t *testing.T) {
	first := "Subject: Report\nContent-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nSee attached.\n--m\nContent-Type: text/csv\nContent-Disposition: attachment; filename=report.csv\n\n" +
		strings.Repeat("synthetic,2\n", 400) + "--m--\n"
	second := "Subject: Lunch\n\nFriday at noon.\n"
	t.Run("import", func(t *testing.T) {
		ctx := t.Context()
		f := mailboxFixture(t)
		queuedArchive(t, f, []byte(separator+first+separator+second), "mbox")
		job, err := f.Store.ClaimMailboxJob(ctx)
		require.NoError(t, err)
		require.NoError(t, f.RunJob(ctx, job))
		job, err = f.Store.MailboxJob(ctx, "one", job.ID)
		require.NoError(t, err)
		require.Equal(t, "complete", job.State)
		require.Equal(t, int64(2), job.Imported)
	})
	t.Run("transfer", func(t *testing.T) {
		ctx := t.Context()
		f := mailboxFixture(t)
		require.NoError(t, f.Store.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "external", Owner: "one", Description: "Synthetic"}))
		for i, raw := range []string{first, second} {
			name := fmt.Sprintf("message-%d.eml", i)
			request := productionstore.MailboxTransferRequest{ArchiveID: "external", Reference: name, SHA256: hashBytes([]byte(raw)), Size: int64(len(raw)), Settings: "v1", DestinationID: f.Store.RootID(), Name: name}
			receipt, err := f.Transfer(ctx, "one", request, strings.NewReader(raw))
			require.NoError(t, err)
			require.Equal(t, request.SHA256, receipt.Target.SHA256)
			if i == 0 {
				publication, err := f.Store.EmailDocumentPublication(ctx, receipt.DocumentPublicationID)
				require.NoError(t, err)
				require.Len(t, publication.Relations, 1)
			}
		}
	})
}

func TestMailboxTransferReplacesWithCompressedMessage(t *testing.T) {
	f := mailboxFixture(t)
	ctx := t.Context()
	require.NoError(t, f.Store.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "external", Owner: "one", Description: "Synthetic"}))
	raw := []byte("Subject: Minutes\n\nDraft.\n")
	request := productionstore.MailboxTransferRequest{ArchiveID: "external", Reference: "one", SHA256: hashBytes(raw), Size: int64(len(raw)), Settings: "v1", DestinationID: f.Store.RootID(), Name: "message.eml"}
	first, err := f.Transfer(ctx, "one", request, bytes.NewReader(raw))
	require.NoError(t, err)
	raw = append(raw, strings.Repeat("Project update for March.\n", 400)...)
	request.SHA256, request.Size = hashBytes(raw), int64(len(raw))
	request.ExpectedRevision = &first.TargetRevision
	next, err := f.Transfer(ctx, "one", request, bytes.NewReader(raw))
	require.NoError(t, err)
	require.Equal(t, first.Target.NodeID, next.Target.NodeID)
	require.Equal(t, request.SHA256, next.Target.SHA256)
}

func TestMailboxTransferMaintenanceFence(t *testing.T) {
	f := mailboxFixture(t)
	ctx := t.Context()
	require.NoError(t, f.Store.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "external", Owner: "one", Description: "Synthetic"}))
	raw := []byte("Subject: Synthetic\nContent-Type: text/plain\n\nBody.\n")
	blocked := errors.New("maintenance active")
	f.Mutate = func(context.Context, func() error) error { return blocked }
	_, err := f.Transfer(ctx, "one", productionstore.MailboxTransferRequest{ArchiveID: "external", Reference: "one", SHA256: hashBytes(raw), Size: int64(len(raw)), Settings: "v1", DestinationID: f.Store.RootID(), Name: "message.eml"}, bytes.NewReader(raw))
	require.ErrorIs(t, err, blocked)
	_, err = f.Store.MailboxTransfer(ctx, "one", "external", "one")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestMailboxGmailLabels(t *testing.T) {
	long := strings.Repeat("x", 257)
	many := make([]string, 101)
	for i := range many {
		many[i] = fmt.Sprintf("label-%d", i)
	}
	japanese := strings.TrimSuffix(strings.Repeat("仕事,", 40), ",")
	cases := []struct {
		name, header string
		want         []string
		note         string
	}{
		{"quoted comma", `Inbox,"Project, Alpha"`, []string{"Inbox", "Project, Alpha"}, ""},
		{"encoded word", "=?UTF-8?Q?Inbox,Caf=C3=A9?=", []string{"Inbox", "Café"}, ""},
		{"long encoded list", "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(japanese)) + "?=", strings.Split(japanese, ","), ""},
		{"too many", strings.Join(many, ","), many[:100], "not kept: 1 "},
		{"too long", "Inbox," + long, []string{"Inbox"}, "not kept: 1 "},
		{"undecodable bytes", "=?UTF-8?Q?=FF?=,Inbox", []string{"=?UTF-8?Q?=FF?=", "Inbox"}, ""},
	}
	var raw strings.Builder
	for _, tc := range cases {
		raw.WriteString(separator + "X-Gmail-Labels: " + tc.header + "\n\nBody\n")
	}
	f := mailboxFixture(t)
	ctx := t.Context()
	c := productionstore.MailboxContainerRequest{ID: "labels", Owner: "one", SHA256: hashBytes([]byte(raw.String())), Size: int64(raw.Len()), Format: "mbox"}
	_, err := f.Store.BeginMailboxContainer(ctx, c)
	require.NoError(t, err)
	require.NoError(t, f.UploadChunk(ctx, c.Owner, c.ID, 0, c.SHA256, c.Size, strings.NewReader(raw.String())))
	_, err = f.Seal(ctx, c.Owner, c.ID)
	require.NoError(t, err)
	_, err = f.Store.BeginMailboxJob(ctx, c.Owner, productionstore.MailboxJobRequest{ID: "labels", ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{DestinationID: f.Store.RootID()}})
	require.NoError(t, err)
	job, err := f.Store.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.NoError(t, f.RunJob(ctx, job))
	got, err := f.Store.MailboxOccurrences(ctx, c.Owner, job.ID, 0, 100)
	require.NoError(t, err)
	require.Len(t, got, len(cases))
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, "imported", got[i].Outcome)
			require.Equal(t, tc.want, got[i].Location.Labels)
			if tc.note == "" {
				require.Empty(t, got[i].Reason)
			} else {
				require.Contains(t, got[i].Reason, tc.note)
			}
		})
	}
	require.NoError(t, f.Store.ValidateMetadata(ctx))
}

func TestMailboxDeeplyForwardedMessage(t *testing.T) {
	forward := "Subject: Original\n\nBody\n"
	for i := range 8 {
		forward = fmt.Sprintf("Subject: Forward %d\nContent-Type: multipart/mixed; boundary=b%d\n\n--b%d\nContent-Type: text/plain\n\nSee attached.\n--b%d\nContent-Type: message/rfc822\nContent-Disposition: attachment\n\n%s\n--b%d--\n", i, i, i, i, forward, i)
	}
	forward = strings.TrimSuffix(forward, "--b7--\n") + "--b7\nContent-Type: text/plain\nContent-Disposition: attachment; filename=later.txt\n\nLater\n--b7--\n"
	const warning = "message nested too deep to open fully, so parts from that point on, including ordinary attachments, may not be saved separately (the original message is kept whole)"
	for _, mode := range []string{"new", "resume"} {
		t.Run(mode, func(t *testing.T) {
			message, reason := forward, warning
			if mode == "resume" {
				message = "X-Gmail-Labels: " + strings.Repeat("x", 257) + "\n" + message
				reason += "; source labels not kept: 1 (at most 100 labels of 256 bytes of readable text)"
			}
			raw := []byte(separator + "Subject: First\n\nOne\n" + separator + message + separator + "Subject: Third\n\nThree\n" + separator + "Subject: Fourth\n\nFour\n")
			ctx := t.Context()
			f := mailboxFixture(t)
			job := claimMailboxArchive(t, f, raw, mode == "resume")
			require.NoError(t, f.RunJob(ctx, job))
			job, err := f.Store.MailboxJob(ctx, job.Owner, job.ID)
			require.NoError(t, err)
			require.Equal(t, "complete", job.State)
			require.Equal(t, int64(4), job.Imported)
			occurrences, err := f.Store.MailboxOccurrences(ctx, job.Owner, job.ID, 0, 10)
			require.NoError(t, err)
			require.Len(t, occurrences, 4)
			require.NotNil(t, occurrences[1].Target)
			require.Equal(t, hashBytes([]byte(message)), occurrences[1].Target.SHA256)
			view, err := f.Store.EmailMetadata(ctx, occurrences[1].Target.VersionID)
			require.NoError(t, err)
			require.NotNil(t, view.Evidence.Inventory.Termination)
			require.Equal(t, document.EmailDiagnosticDepthLimit, view.Evidence.Inventory.Termination.Code)
			require.Equal(t, reason, occurrences[1].Reason)
		})
	}
}

func claimMailboxArchive(t *testing.T, f *Service, raw []byte, resume bool) productionstore.MailboxJob {
	t.Helper()
	ctx := t.Context()
	request := queuedArchive(t, f, raw, "mbox")
	job, err := f.Store.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	if resume {
		// Stop with the second message pending, before publication.
		stop := errors.New("interrupted import")
		f.Mutate = func(ctx context.Context, fn func() error) error {
			if err := fn(); err != nil {
				return err
			}
			current, err := f.Store.MailboxJob(ctx, job.Owner, job.ID)
			if current.Imported == 1 && current.Pending == 1 {
				f.Mutate = nil
				return stop
			}
			return err
		}
		require.ErrorIs(t, f.RunJob(ctx, job), stop)
		_, err = f.Store.ResumeMailboxJob(ctx, job.Owner, request, true)
		require.NoError(t, err)
		job, err = f.Store.ClaimMailboxJob(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(1), job.Checkpoint)
	}
	return job
}

func TestMailboxContinuesPastMalformedMessage(t *testing.T) {
	const attached = "Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nBody\n--m\nContent-Type: message/rfc822\nContent-Disposition: attachment\n"
	const inlineImage = "Content-Type: multipart/related; boundary=r\n\n--r\nContent-Type: text/html\n\n<img src=cid:a>\n--r\nContent-Type: image/png\n"
	const badDate = "Date: 1 Jan 2026 12:00:00 \xff\n\nBody\n"
	longLine := "Content-Transfer-Encoding: quoted-printable\n\n" + strings.Repeat("x", (1<<20)+1) + "\n"
	related := "Content-Type: multipart/related; boundary=r\n" + strings.Repeat("bad header\n", 4093) + "\n--r\nContent-Type: text/html\n\nBody\n" + strings.Repeat("--r\nContent-Type: image/png\n\nimage\n", 4)
	for _, tc := range []struct {
		name, message string
		code          document.EmailDiagnosticCode
	}{
		{"unreadable zone", badDate, document.EmailDiagnosticDateInvalid},
		{"long quoted-printable attachment", "Content-Type: application/octet-stream\nContent-Disposition: attachment\n" + longLine, document.EmailDiagnosticTransferInvalid},
		{"duplicate content type", "Content-Type: text/plain\nContent-Type: text/html\n\nBody\n", document.EmailDiagnosticDuplicateHeader},
		{"duplicate transfer encoding", "Content-Transfer-Encoding: 7bit\nContent-Transfer-Encoding: base64\n\nQm9keQ==\n", document.EmailDiagnosticDuplicateHeader},
		{"invalid content ID", inlineImage + "Content-ID: <>\n\nimage\n--r--\n", document.EmailDiagnosticContentIDInvalid},
		{"repeated content ID", inlineImage + "Content-ID: <a>\nContent-ID: <b>\n\nimage\n--r--\n", document.EmailDiagnosticContentIDAmbiguous},
		{"unquoted filename", "Content-Type: application/pdf; name=My File.pdf\n\nPDF\n", document.EmailDiagnosticInvalidHeader},
		{"unsupported PDF encoding", "Content-Type: application/pdf\nContent-Disposition: attachment\nContent-Transfer-Encoding: x-uuencode\n\nPDF\n", document.EmailDiagnosticTransferUnsupported},
		{"unsupported attached message encoding", attached + "Content-Transfer-Encoding: x-uuencode\n\nPart\n--m--\n", document.EmailDiagnosticTransferUnsupported},
		{"invalid attached message encoding", attached + "Content-Transfer-Encoding: base64\n\n!!!!\n--m--\n", document.EmailDiagnosticTransferInvalid},
		{"missing root boundary", "Content-Type: multipart/mixed\n\nBody\n", document.EmailDiagnosticBoundaryMissing},
		{"unclosed related parts", related, document.EmailDiagnosticBoundaryUnclosed},
		{"unreadable separator", "X-Gmail-Labels: " + strings.Repeat("x", 257) + "\n\nBody\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sep := separator
			if tc.code == "" {
				sep = strings.Replace(separator, "sender", "send\xffer", 1)
			}
			raw := []byte(separator + "Subject: First\n\nOne\n" + sep + tc.message + separator + "Subject: Third\n\nThree\n")
			ctx := t.Context()
			f := mailboxFixture(t)
			job := claimMailboxArchive(t, f, raw, false)
			require.NoError(t, f.RunJob(ctx, job))
			job, err := f.Store.MailboxJob(ctx, job.Owner, job.ID)
			require.NoError(t, err)
			require.Equal(t, "complete", job.State)
			require.Equal(t, int64(3), job.Imported)
			occurrences, err := f.Store.MailboxOccurrences(ctx, job.Owner, job.ID, 0, 10)
			require.NoError(t, err)
			require.Len(t, occurrences, 3)
			middle := occurrences[1]
			if tc.code != "" {
				require.Equal(t, "message is malformed, so some details or parts may be missing (the original message is kept whole)", middle.Reason)
			}
			require.Empty(t, occurrences[0].Reason)
			require.Empty(t, occurrences[2].Reason)
			require.NotNil(t, middle.Target)
			require.Equal(t, hashBytes([]byte(tc.message)), middle.Target.SHA256)
			view, err := f.Store.EmailMetadata(ctx, middle.Target.VersionID)
			require.NoError(t, err)
			inv := view.Evidence.Inventory
			switch {
			case tc.code == "":
				require.Contains(t, middle.Location.Separator, "send?er")
				require.Equal(t, hashBytes([]byte(sep+tc.message)), middle.Location.RawSHA256)
				require.Contains(t, middle.Reason, "unreadable bytes")
				require.Contains(t, middle.Reason, "source labels not kept: 1")
			case tc.code == document.EmailDiagnosticBoundaryUnclosed, tc.code == document.EmailDiagnosticBoundaryMissing, strings.HasPrefix(tc.message, attached):
				require.NotNil(t, inv.Termination)
				require.Equal(t, tc.code, inv.Termination.Code)
			default:
				var codes []document.EmailDiagnosticCode
				part := inv.Parts[0]
				if strings.HasPrefix(tc.message, inlineImage) {
					require.Len(t, inv.Parts, 3)
					part = inv.Parts[2]
				}
				for _, diagnostics := range [][]document.EmailDiagnosticV1{inv.Messages[0].Date.Diagnostics, part.Diagnostics, part.Media.Diagnostics} {
					for _, d := range diagnostics {
						codes = append(codes, d.Code)
					}
				}
				require.Contains(t, codes, tc.code)
			}
			require.NoError(t, f.Store.ValidateMetadata(ctx))
		})
	}
}

func TestMailboxReportsHeaderDamage(t *testing.T) {
	raw := separator + "Subject: =?x-nope?q?hello?=\n\nBody\n" +
		separator + "Subject: Caf\xe9\n\nBody\n" +
		separator + "From: Andr\xe9 <sender@example.test>\n\nBody\n" +
		separator + "Message-ID: <caf\xe9@example.test>\n\nBody\n" +
		separator + "In-Reply-To: <caf\xe9@example.test>\n\nBody\n" +
		separator + "Content-Disposition: inline\nContent-Disposition: attachment\n\nBody\n" +
		separator + "References: <caf\xe9@example.test>\n\nBody\n" +
		separator + "Content-Type: application/pdf\nContent-Disposition: attachment; filename*=x-nope''a.pdf\n\nPDF\n"
	ctx := t.Context()
	f := mailboxFixture(t)
	job := claimMailboxArchive(t, f, []byte(raw), false)
	require.NoError(t, f.RunJob(ctx, job))
	items, err := f.Store.MailboxOccurrences(ctx, job.Owner, job.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 8)
	for i, name := range []string{"readable fallback", "subject", "sender", "Message-ID", "In-Reply-To", "conflicting dispositions", "References", "attachment filename"} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, "imported", items[i].Outcome)
			if i == 0 {
				require.Empty(t, items[i].Reason)
			} else {
				require.NotEmpty(t, items[i].Reason)
			}
		})
	}
}

func TestMailboxImportsUUCPAndQuotedSenderMessagesSeparately(t *testing.T) {
	raw := "From alice Sat Sep 12 10:00:00 2026 remote from mail.example.com\n" +
		"Subject: First\n\nOne\n" +
		`From "john smith"@example.com Tue Mar  5 10:15:00 2024` + "\n" +
		"Subject: Second\n\nTwo\n" +
		"From bob Sat Sep 12 10:02:00 2026 remote from relay.example.com\n" +
		"Subject: Third\n\nThree\n"
	ctx := t.Context()
	f := mailboxFixture(t)
	job := claimMailboxArchive(t, f, []byte(raw), false)
	require.NoError(t, f.RunJob(ctx, job))
	finished, err := f.Store.MailboxJob(ctx, job.Owner, job.ID)
	require.NoError(t, err)
	require.Equal(t, "complete", finished.State)
	require.Equal(t, int64(3), finished.Imported)
	require.Equal(t, int64(0), finished.Rejected)
	items, err := f.Store.MailboxOccurrences(ctx, job.Owner, job.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, items, 3)
}

func TestMailboxRecordsRejectedMessageSummaryAndFiltersByOutcome(t *testing.T) {
	// Over-limit header block (> 1 MiB) triggers rejection after folded RFC 2047 headers.
	hugeHeader := "Subject: =?UTF-8?Q?Quarterly_report?=\r\n\t=?UTF-8?Q?_Q4?=\n" +
		"From: Finance Team <finance@example.test>\n" +
		"Date: Sat, 12 Sep 2026 10:05:00 +0000\n" +
		"X-Padding: " + strings.Repeat("a", (1<<20)+1024) + "\n\nBody\n"
	// Too many MIME parts (> 1,000) triggers part_count_limit rejection with decoded headers.
	manyParts := "Subject: Too many attachments\n" +
		"From: Alerts <alerts@example.test>\n" +
		"Date: Sat, 12 Sep 2026 10:06:00 +0000\n" +
		"Content-Type: multipart/mixed; boundary=p\n\n" +
		strings.Repeat("--p\nContent-Type: text/plain\n\nx\n", 1005) +
		"--p--\n"

	raw := separator + "Subject: First good\n\nOne\n" +
		separator + hugeHeader +
		"From empty-sender@example.test Sat Sep 12 10:07:00 2026\n" +
		separator + manyParts +
		separator + "Subject: Last good\n\nTwo\n"

	ctx := t.Context()
	f := mailboxFixture(t)
	job := claimMailboxArchive(t, f, []byte(raw), false)
	require.NoError(t, f.RunJob(ctx, job))
	finished, err := f.Store.MailboxJob(ctx, job.Owner, job.ID)
	require.NoError(t, err)
	require.Equal(t, "partial", finished.State)
	require.True(t, finished.ScannedTail)
	require.Equal(t, int64(2), finished.Imported)
	require.Equal(t, int64(3), finished.Rejected)

	rejected, err := f.Store.MailboxOccurrencesWithOutcome(ctx, job.Owner, job.ID, 0, 10, "rejected")
	require.NoError(t, err)
	require.Len(t, rejected, 3)

	require.Equal(t, int64(2), rejected[0].Ordinal)
	require.Equal(t, "Quarterly report Q4", rejected[0].Subject)
	require.Equal(t, "Finance Team <finance@example.test>", rejected[0].From)
	require.Equal(t, "Sat, 12 Sep 2026 10:05:00 +0000", rejected[0].Date)
	require.Equal(t, "message header block exceeds the size limit", rejected[0].Reason)

	require.Equal(t, int64(3), rejected[1].Ordinal)
	require.Empty(t, rejected[1].Subject)
	require.Equal(t, "empty-sender@example.test", rejected[1].From)
	require.Equal(t, "Sat Sep 12 10:07:00 2026", rejected[1].Date)
	require.Equal(t, "message is empty", rejected[1].Reason)

	require.Equal(t, int64(4), rejected[2].Ordinal)
	require.Equal(t, "Too many attachments", rejected[2].Subject)
	require.Equal(t, "Alerts <alerts@example.test>", rejected[2].From)
	require.NotEmpty(t, rejected[2].Date)
	require.Equal(t, "message has too many MIME parts", rejected[2].Reason)

	// Paginating filtered outcomes skips imported messages cleanly.
	page1, err := f.Store.MailboxOccurrencesWithOutcome(ctx, job.Owner, job.ID, 0, 2, "rejected")
	require.NoError(t, err)
	require.Len(t, page1, 2)
	page2, err := f.Store.MailboxOccurrencesWithOutcome(ctx, job.Owner, job.ID, page1[1].Ordinal, 2, "rejected")
	require.NoError(t, err)
	require.Len(t, page2, 1)
	require.Equal(t, rejected[2].Ordinal, page2[0].Ordinal)

	imported, err := f.Store.MailboxOccurrencesWithOutcome(ctx, job.Owner, job.ID, 0, 10, "imported")
	require.NoError(t, err)
	require.Len(t, imported, 2)
	require.Equal(t, []int64{1, 5}, []int64{imported[0].Ordinal, imported[1].Ordinal})

	require.NoError(t, f.Store.ValidateMetadata(ctx))
}

func TestMailboxV1JobResumesAcrossUUCPSeparator(t *testing.T) {
	first := separator + "Subject: First\n\nOne\n"
	secondMerged := separator + "Subject: Second\n\nBody before UUCP\n" +
		"From alice Sat Sep 12 10:01:00 2026 remote from mail.example.com\n" +
		"Subject: Merged in v1\n\nBody after UUCP\n"
	raw := []byte(first + secondMerged)
	ctx := t.Context()
	f := mailboxFixture(t)
	request := queuedArchive(t, f, raw, "mbox")
	job, err := f.Store.ClaimMailboxJob(ctx)
	require.NoError(t, err)

	// Rewrite the job to a v1 recipe as if it started before v2 separator support.
	v1Recipe := strings.Replace(job.Settings.Recipe, "docbank-mailbox/v2:", productionstore.MailboxFormatV1, 1)
	_, err = f.Store.DB.ExecContext(ctx, `UPDATE mailbox_jobs SET job_json=replace(job_json,?,?) WHERE id=?`, job.Settings.Recipe, v1Recipe, job.ID)
	require.NoError(t, err)
	request.Settings.Recipe = v1Recipe

	// Interrupt after recording occurrence 2 as pending under v1 boundaries.
	stop := errors.New("interrupted import")
	f.Mutate = func(ctx context.Context, fn func() error) error {
		if err := fn(); err != nil {
			return err
		}
		current, err := f.Store.MailboxJob(ctx, job.Owner, job.ID)
		if current.Imported == 1 && current.Pending == 1 {
			f.Mutate = nil
			return stop
		}
		return err
	}
	v1Job, err := f.Store.MailboxJob(ctx, job.Owner, job.ID)
	require.NoError(t, err)
	v1Job.Claim = job.Claim
	require.ErrorIs(t, f.RunJob(ctx, v1Job), stop)

	_, err = f.Store.ResumeMailboxJob(ctx, job.Owner, request, true)
	require.NoError(t, err)
	resumed, err := f.Store.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.NoError(t, f.RunJob(ctx, resumed))

	done, err := f.Store.MailboxJob(ctx, job.Owner, job.ID)
	require.NoError(t, err)
	require.Equal(t, "complete", done.State)
	require.Equal(t, int64(2), done.Imported)
	require.Equal(t, int64(0), done.Pending)
}
