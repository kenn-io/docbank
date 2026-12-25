package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
)

const syntheticMbox = "From sender@example.test Sat Sep 12 10:00:00 2026\nSubject: Synthetic\n\nSynthetic message.\n"

type mailboxCancelReader struct {
	cancel context.CancelFunc
	reads  int
}

func (r *mailboxCancelReader) Read(p []byte) (int, error) {
	r.reads++
	r.cancel()
	return copy(p, "synthetic"), nil
}

func TestMailboxHashStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := &mailboxCancelReader{cancel: cancel}
	_, err := hashMailboxSource(ctx, reader, 1<<30)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, reader.reads)
	_, err = hashMailboxSource(t.Context(), strings.NewReader("changed"), 3)
	require.Error(t, err)
}

func TestMailboxUploadReusesMatchingChunks(t *testing.T) {
	const hash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	for _, tc := range []struct {
		name         string
		chunks       []store.MailboxChunk
		wantUploads  int
		wantConflict bool
	}{
		{name: "missing", wantUploads: 1},
		{name: "saved", chunks: []store.MailboxChunk{{Index: 0, SHA256: hash, Size: 3}}},
		{name: "different hash", chunks: []store.MailboxChunk{{Index: 0, SHA256: strings.Repeat("a", 64), Size: 3}}, wantConflict: true},
		{name: "different size", chunks: []store.MailboxChunk{{Index: 0, SHA256: hash, Size: 2}}, wantConflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var uploads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				uploads.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != "abc" || r.URL.Path != "/api/v1/mailbox/containers/source/chunks/0" {
					t.Errorf("unexpected upload %s: %q, %v", r.URL.Path, body, err)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.MarshalWrite(w, store.MailboxChunk{Index: 0, SHA256: hash, Size: 3})
			}))
			defer server.Close()
			container := store.MailboxContainer{ID: "source", SHA256: hash, Size: 3, Format: "mbox", State: "uploading", Chunks: tc.chunks}
			err := uploadMailboxChunks(t.Context(), daemonconn.New(server.URL, "test-key"), strings.NewReader("abc"), container, io.Discard)
			if tc.wantConflict {
				require.ErrorIs(t, err, store.ErrMailboxConflict)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantUploads, int(uploads.Load()))
		})
	}
}

func TestMailboxImportReusesSourceWithSeparateJob(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "synthetic.mbox", syntheticMbox)
	_, err := runCLI(t, "email", "mailbox", "import", source, "--id", "source", "--dest", "/cases/Second", "--preview")
	require.NoError(t, err)
	_, err = runCLI(t, "ls", "/cases")
	require.ErrorIs(t, err, store.ErrNotFound)

	var jobs []store.MailboxJob
	for _, flags := range [][]string{{}, {}, {"--job-id", "second", "--dest", "/cases/Second"}} {
		command := newMailboxCommand()
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(io.Discard)
		command.SetArgs(append([]string{"import", source, "--id", "source"}, flags...))
		require.NoError(t, command.ExecuteContext(t.Context()))
		var job store.MailboxJob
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
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestMailboxImportRejectsInvalidDestinationBeforeUpload(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "synthetic.mbox", syntheticMbox)
	_, err := runCLI(t, "email", "mailbox", "import", source, "--id", "source", "--dest", "/mail/../archive")
	require.Error(t, err)

	_, err = runCLI(t, "document", "add", source, "--dest", "/docs")
	require.NoError(t, err)
	_, err = runCLI(t, "email", "mailbox", "import", source, "--id", "source", "--dest", "/docs/synthetic.mbox")
	require.ErrorIs(t, err, store.ErrNotDir)

	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	_, err = c.MailboxContainer(t.Context(), "source")
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestMailboxDiscardRemovesUnfinishedUpload(t *testing.T) {
	setupVaultHome(t)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	_, err = c.BeginMailboxContainer(t.Context(), store.MailboxContainerRequest{ID: "stuck", SHA256: strings.Repeat("a", 64), Size: 3, Format: "mbox"})
	require.NoError(t, err)

	out, err := runCLI(t, "email", "mailbox", "discard", "stuck")
	require.NoError(t, err)
	require.Empty(t, out)
	_, err = c.MailboxContainer(t.Context(), "stuck")
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestMailboxDiscardRemovesUploadWithReservedCharactersInID(t *testing.T) {
	setupVaultHome(t)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	const id = "mail/2024 %41?#"
	_, err = c.BeginMailboxContainer(t.Context(), store.MailboxContainerRequest{ID: id, SHA256: strings.Repeat("a", 64), Size: 3, Format: "mbox"})
	require.NoError(t, err)

	_, err = runCLI(t, "email", "mailbox", "discard", id)
	require.NoError(t, err)
	next, err := c.BeginMailboxContainer(t.Context(), store.MailboxContainerRequest{ID: id, SHA256: strings.Repeat("b", 64), Size: 3, Format: "mbox"})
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
	_, err = c.BeginMailboxContainer(t.Context(), store.MailboxContainerRequest{ID: id, SHA256: hash, Size: size, Format: "mbox"})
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

func TestMailboxDestinationsShareNewParent(t *testing.T) {
	setupVaultHome(t)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)

	const imports = 8
	errs := make([]error, imports)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range imports {
		wg.Go(func() {
			<-start
			_, errs[i] = c.MailboxDestination(t.Context(), fmt.Sprintf("/shared/%d", i/2), "")
		})
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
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

func TestMailboxRepeatRefusesByEarlierJobState(t *testing.T) {
	const (
		hash    = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
		added   = "job earlier already added messages from this mailbox to this folder; pass a new --job-id to import another copy"
		pending = "job earlier, which imports this mailbox into this folder, is still %s; pass a new --job-id to import another copy"
	)
	for _, tc := range []struct {
		state    string
		imported int64
		refusal  string
	}{
		{state: "queued", refusal: fmt.Sprintf(pending, "queued")},
		{state: "running", imported: 1, refusal: fmt.Sprintf(pending, "running")},
		{state: "complete", imported: 1, refusal: added},
		{state: "partial", imported: 1, refusal: added},
		{state: "failed", imported: 1, refusal: added},
		{state: "canceled", imported: 1, refusal: added},
		{state: "partial"},
		{state: "failed"},
		{state: "canceled"},
	} {
		t.Run(fmt.Sprintf("%s imported=%d", tc.state, tc.imported), func(t *testing.T) {
			job := store.MailboxJob{ID: "earlier", ContainerSHA256: hash, Settings: store.MailboxSettings{Dialect: "mboxrd", DestinationID: 1}, State: tc.state, Imported: tc.imported}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/earlier") {
					_ = json.MarshalWrite(w, job)
					return
				}
				_ = json.MarshalWrite(w, []store.MailboxJob{job})
			}))
			defer server.Close()
			c := daemonconn.New(server.URL, "test-key")
			require.NoError(t, checkMailboxRepeat(t.Context(), c, "earlier", hash, "mboxrd", 1), "same job ID")
			err := checkMailboxRepeat(t.Context(), c, "", hash, "mboxrd", 1)
			if tc.refusal == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.refusal)
		})
	}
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
	other := store.MailboxJobRequest{ID: "other", ContainerID: "other", ContainerSHA256: hex.EncodeToString(hash[:]), Settings: store.MailboxSettings{Dialect: "mboxrd", DestinationID: root.ID}}

	// The other import starts while this command is still uploading.
	resetFlags(rootCmd)
	rootCmd.SetOut(io.Discard)
	rootCmd.SetErr(onUpload(func() {
		_, err := c.BeginMailboxJob(t.Context(), other)
		require.NoError(t, err)
	}))
	rootCmd.SetArgs([]string{"email", "mailbox", "import", source})
	err = rootCmd.ExecuteContext(t.Context())
	rootCmd.SetArgs(nil)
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
	_, err = c.BeginMailboxContainer(t.Context(), store.MailboxContainerRequest{ID: "source", SHA256: hex.EncodeToString(hash[:]), Size: size, Format: "mbox"})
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
