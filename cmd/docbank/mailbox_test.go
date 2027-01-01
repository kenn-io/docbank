package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/productionstore"
)

const syntheticMbox = "From sender@example.test Sat Sep 12 10:00:00 2026\nSubject: Synthetic\n\nSynthetic message.\n"

func TestMailboxImportReusesSourceWithSeparateJob(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "synthetic.mbox", syntheticMbox)
	_, err := runCLI(t, "email", "mailbox", "import", source, "--id", "source", "--dest", "/cases/Second", "--preview")
	require.NoError(t, err)
	_, err = runCLI(t, "ls", "/cases")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	var jobs []productionstore.MailboxJob
	for _, flags := range [][]string{{}, {}, {"--job-id", "second", "--dest", "/cases/Second"}} {
		command := newMailboxCommand()
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(io.Discard)
		command.SetArgs(append([]string{"import", source, "--id", "source"}, flags...))
		require.NoError(t, command.ExecuteContext(t.Context()))
		require.True(t, bytes.HasSuffix(out.Bytes(), []byte("\n")), "output must end its line")
		var job productionstore.MailboxJob
		require.NoError(t, json.Unmarshal(out.Bytes(), &job))
		jobs = append(jobs, job)
	}
	require.Equal(t, jobs[0].ID, jobs[1].ID)
	require.Equal(t, jobs[0].CollectionID, jobs[1].CollectionID)
	require.Equal(t, "second", jobs[2].ID)
	require.Equal(t, jobs[0].ContainerID, jobs[2].ContainerID)
	require.NotEqual(t, jobs[0].Settings.DestinationID, jobs[2].Settings.DestinationID)
	require.NotEqual(t, jobs[0].CollectionID, jobs[2].CollectionID)

	_, err = runCLI(t, "email", "mailbox", "import", source, "--id", "source", "--dest", "/other/mail")
	require.Error(t, err)
	_, err = runCLI(t, "ls", "/other")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestMailboxImportRejectsInvalidDestinationBeforeUpload(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "synthetic.mbox", syntheticMbox)
	_, err := runCLI(t, "email", "mailbox", "import", source, "--id", "source", "--dest", "/mail/../archive")
	require.Error(t, err)

	_, err = runCLI(t, "document", "add", source, "--dest", "/docs")
	require.NoError(t, err)
	_, err = runCLI(t, "email", "mailbox", "import", source, "--id", "source", "--dest", "/docs/synthetic.mbox")
	require.ErrorIs(t, err, corestore.ErrNotDir)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{t.TempDir()}, "is a folder"},
		{[]string{writeSourceFile(t, "empty.mbox", "")}, "is empty"},
		{[]string{source, "--dialect", "mboxcl"}, "use mboxrd or mboxo"},
	} {
		_, err = runCLI(t, append([]string{"email", "mailbox", "import", "--id", "source"}, tc.args...)...)
		require.ErrorContains(t, err, tc.want)
	}

	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	_, err = c.MailboxContainer(t.Context(), "source")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestMailboxDiscardRemovesUnfinishedUpload(t *testing.T) {
	setupVaultHome(t)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	_, err = c.BeginMailboxContainer(t.Context(), productionstore.MailboxContainerRequest{ID: "stuck", SHA256: strings.Repeat("a", 64), Size: 3, Format: "mbox"})
	require.NoError(t, err)

	out, err := runCLI(t, "email", "mailbox", "discard", "stuck")
	require.NoError(t, err)
	require.Empty(t, out)
	_, err = c.MailboxContainer(t.Context(), "stuck")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestMailboxDiscardRemovesUploadWithReservedCharactersInID(t *testing.T) {
	setupVaultHome(t)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	const id = "mail/2024 %41?#"
	_, err = c.BeginMailboxContainer(t.Context(), productionstore.MailboxContainerRequest{ID: id, SHA256: strings.Repeat("a", 64), Size: 3, Format: "mbox"})
	require.NoError(t, err)

	_, err = runCLI(t, "email", "mailbox", "discard", id)
	require.NoError(t, err)
	next, err := c.BeginMailboxContainer(t.Context(), productionstore.MailboxContainerRequest{ID: id, SHA256: strings.Repeat("b", 64), Size: 3, Format: "mbox"})
	require.NoError(t, err, "the discarded ID is free again")
	require.Equal(t, strings.Repeat("b", 64), next.SHA256)
}

func TestMailboxUploadCallsAcceptReservedCharactersInID(t *testing.T) {
	setupVaultHome(t)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	raw := []byte("From synthetic@example.test Sat Sep 12 10:00:00 2026\nSubject: Synthetic\n\nBody\n")
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	const id = "mail/2024 %41?#"
	size := int64(len(raw))
	_, err = c.BeginMailboxContainer(t.Context(), productionstore.MailboxContainerRequest{ID: id, SHA256: hash, Size: size, Format: "mbox"})
	require.NoError(t, err)

	got, err := c.MailboxContainer(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, id, got.ID)
	require.NoError(t, c.UploadMailboxChunk(t.Context(), id, 0, hash, size, bytes.NewReader(raw)))
	sealed, err := c.SealMailboxContainer(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, "sealed", sealed.State)
	preview, err := c.PreviewMailbox(t.Context(), id, "mboxrd")
	require.NoError(t, err)
	require.Len(t, preview.Samples, 1)
}

func TestMailboxImportRefusesCompletedRepeat(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "synthetic.mbox", syntheticMbox)
	run := func(args ...string) (string, error) {
		return runCLI(t, append([]string{"email", "mailbox"}, args...)...)
	}
	succeed := func(args ...string) string {
		out, err := run(args...)
		require.NoError(t, err)
		return out
	}
	refuse := func(args ...string) {
		_, err := run(args...)
		require.ErrorContains(t, err, "pass a new --job-id")
	}
	succeed("import", source, "--id", "first")
	succeed("watch", "first")
	refuse("import", source)
	refuse("import", source, "--id", "another")
	refuse("import", source, "--dialect=")
	succeed("import", source, "--id", "first")
	// The ID holds characters a request address reserves.
	succeed("import", source, "--id", "mail/2024 100%?#", "--dest", "/other")
	succeed("watch", "mail/2024 100%?#")

	// The empty second message is rejected, which leaves the import partial.
	rejecting := writeSourceFile(t, "rejecting.mbox", syntheticMbox+"\nFrom b@example.test Sat Sep 12 10:00:01 2026\n")
	succeed("import", rejecting, "--id", "rejecting")
	succeed("watch", "rejecting")
	require.Contains(t, succeed("status", "rejecting"), `"partial"`)
	refuse("import", rejecting, "--id", "rejecting-again")

	// Another dialect and a new job ID import again.
	succeed("import", source, "--dialect", "mboxo")
	succeed("import", source, "--job-id", "second")
}

type onUpload func()

func (f onUpload) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte("Uploaded ")) {
		f()
	}
	return len(p), nil
}

func TestMailboxImportRefusesRepeatStartedDuringUpload(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "synthetic.mbox", syntheticMbox)
	_, err := runCLI(t, "email", "mailbox", "import", source, "--id", "other", "--preview")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	root, err := c.MailboxDestination(t.Context(), "/", "")
	require.NoError(t, err)
	hash := sha256.Sum256([]byte(syntheticMbox))
	other := productionstore.MailboxJobRequest{ID: "other", ContainerID: "other", ContainerSHA256: hex.EncodeToString(hash[:]), Settings: productionstore.MailboxSettings{Dialect: "mboxrd", DestinationID: root.ID}}

	// The other import starts while this command is still uploading.
	// Use a fresh command tree: Cobra retains its context after execution,
	// and this test's context is canceled before the next test runs.
	command := newMailboxCommand()
	command.SetOut(io.Discard)
	command.SetErr(onUpload(func() {
		_, err := c.BeginMailboxJob(t.Context(), other)
		require.NoError(t, err)
	}))
	command.SetArgs([]string{"import", source})
	err = command.ExecuteContext(t.Context())
	require.ErrorContains(t, err, "job other")
	require.ErrorContains(t, err, "pass a new --job-id")
}

func TestMailboxInterruptedUploadSuggestsJobIDOnlyWhenPassed(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "synthetic.mbox", syntheticMbox)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	hash := sha256.Sum256([]byte(syntheticMbox))
	size := int64(len(syntheticMbox))
	_, err = c.BeginMailboxContainer(t.Context(), productionstore.MailboxContainerRequest{ID: "source", SHA256: hex.EncodeToString(hash[:]), Size: size, Format: "mbox"})
	require.NoError(t, err)

	// A saved chunk that differs from the source stops the upload.
	saved := []byte(strings.Repeat("x", len(syntheticMbox)))
	savedHash := sha256.Sum256(saved)
	require.NoError(t, c.UploadMailboxChunk(t.Context(), "source", 0, hex.EncodeToString(savedHash[:]), size, bytes.NewReader(saved)))

	// A suggested --job-id would skip the repeat check.
	_, err = runCLI(t, "email", "mailbox", "import", source, "--id", "source")
	require.ErrorContains(t, err, "retry with --id source: ")
	_, err = runCLI(t, "email", "mailbox", "import", source, "--id", "source", "--job-id", "second")
	require.ErrorContains(t, err, "retry with --id source --job-id second: ")
}

func TestMailboxImportExplainsUnsupportedFiles(t *testing.T) {
	setupVaultHome(t)
	eml := writeSourceFile(t, "single.eml", "From: sender@example.test\nSubject: Single\n\nBody\n")
	pst := writeSourceFile(t, "outlook.pst", "!BDNsynthetic")

	_, err := runCLI(t, "email", "mailbox", "import", eml, "--id", "eml-upload")
	require.ErrorContains(t, err, "single .eml message")
	require.ErrorContains(t, err, "docbank document add")

	_, err = runCLI(t, "email", "mailbox", "import", pst, "--id", "pst-upload")
	require.ErrorContains(t, err, "Outlook .pst")

	// Rejected before creating any upload container on the daemon.
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	for _, id := range []string{"eml-upload", "pst-upload"} {
		_, err = c.MailboxContainer(t.Context(), id)
		require.ErrorIs(t, err, corestore.ErrNotFound)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("mail/one.eml")
	require.NoError(t, err)
	_, err = io.WriteString(w, "From: sender@example.test\nSubject: One\n\nHi\n")
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	emlZip := writeSourceFile(t, "eml-only.zip", buf.String())

	_, err = runCLI(t, "email", "mailbox", "import", emlZip, "--id", "eml-zip")
	require.ErrorContains(t, err, "ZIP archive has no .mbox files")
	require.ErrorContains(t, err, "docbank document add")
}

func TestMailboxReceiptsFilterRejectedWithSummary(t *testing.T) {
	setupVaultHome(t)
	raw := syntheticMbox +
		"From empty-sender@example.test Sat Sep 12 10:01:00 2026\n" +
		syntheticMbox
	source := writeSourceFile(t, "mixed.mbox", raw)
	_, err := runCLI(t, "email", "mailbox", "import", source, "--id", "mixed")
	require.NoError(t, err)
	_, err = runCLI(t, "email", "mailbox", "watch", "mixed")
	require.NoError(t, err)

	out, err := runCLI(t, "email", "mailbox", "receipts", "mixed", "--outcome", "rejected")
	require.NoError(t, err)
	var rejected []productionstore.MailboxOccurrence
	require.NoError(t, json.Unmarshal([]byte(out), &rejected))
	require.Len(t, rejected, 1)
	require.Equal(t, int64(2), rejected[0].Ordinal)
	require.Equal(t, "empty-sender@example.test", rejected[0].From)
	require.Equal(t, "Sat Sep 12 10:01:00 2026", rejected[0].Date)
	require.Equal(t, "message is empty", rejected[0].Reason)

	_, err = runCLI(t, "email", "mailbox", "receipts", "mixed", "--outcome", "bogus")
	require.ErrorContains(t, err, "unknown --outcome")
}

func TestMailboxTransferCreatesMissingDestinationFolder(t *testing.T) {
	setupVaultHome(t)
	eml := writeSourceFile(t, "message.eml", "From: sender@example.test\r\nSubject: Transferred\r\n\r\nHello\r\n")
	empty := writeSourceFile(t, "empty.eml", "")
	_, err := runCLI(t, "email", "mailbox", "register", "case-archive", "Synthetic archive")
	require.NoError(t, err)

	// Invalid file or settings fail before creating the destination folder.
	_, err = runCLI(t, "email", "mailbox", "transfer", empty, "--archive", "case-archive", "--reference", "r0", "--dest", "/never/created")
	require.Error(t, err)
	_, err = runCLI(t, "email", "mailbox", "transfer", eml, "--archive", "case-archive", "--reference", "r0", "--settings", "", "--dest", "/never/created")
	require.Error(t, err)
	_, err = runCLI(t, "email", "mailbox", "transfer", eml, "--archive", "case-archive", "--reference", "r0", "--settings", strings.Repeat("s", 24000), "--dest", "/never/created")
	require.Error(t, err)
	_, err = runCLI(t, "ls", "/never")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	out, err := runCLI(t, "email", "mailbox", "transfer", eml, "--archive", "case-archive", "--reference", "r1", "--dest", "/cases/new/sub")
	require.NoError(t, err)
	var receipt productionstore.MailboxTransferReceipt
	require.NoError(t, json.Unmarshal([]byte(out), &receipt))
	require.Equal(t, "imported", receipt.Outcome)

	lsOut, err := runCLI(t, "ls", "/cases/new/sub")
	require.NoError(t, err)
	require.Contains(t, lsOut, ".eml")

	// Existing file as --dest is refused with ErrNotDir.
	_, err = runCLI(t, "document", "add", eml, "--dest", "/docs")
	require.NoError(t, err)
	_, err = runCLI(t, "email", "mailbox", "transfer", eml, "--archive", "case-archive", "--reference", "r2", "--dest", "/docs/message.eml")
	require.ErrorIs(t, err, corestore.ErrNotDir)
}
