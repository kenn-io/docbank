package daemonconn_test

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
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/productionstore"
)

func TestMailboxTypedClientUploadPreviewAndDurableJob(t *testing.T) {
	c, s := newClient(t, serverKey)
	ctx := t.Context()
	raw := []byte("From synthetic@example.test Sat Sep 12 10:00:00 2026\nSubject: Synthetic\n\nBody\n")
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	const id = "mail/2024 %41?#"
	req := productionstore.MailboxContainerRequest{ID: id, SHA256: hash, Size: int64(len(raw)), Format: "mbox"}
	_, err := c.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	declared, err := c.MailboxContainer(ctx, id)
	require.NoError(t, err)
	require.Equal(t, id, declared.ID)
	require.NoError(t, c.UploadMailboxChunk(ctx, req.ID, 0, hash, req.Size, bytes.NewReader(raw)))
	sealed, err := c.SealMailboxContainer(ctx, req.ID)
	require.NoError(t, err)
	require.Equal(t, "sealed", sealed.State)
	preview, err := c.PreviewMailbox(ctx, req.ID, "mboxrd")
	require.NoError(t, err)
	require.Len(t, preview.Samples, 1)
	request := productionstore.MailboxJobRequest{ID: "client-job", ContainerID: req.ID, ContainerSHA256: hash, Settings: productionstore.MailboxSettings{DestinationID: s.RootID()}}
	job, err := c.BeginMailboxJob(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "queued", job.State)
	require.NoError(t, c.CancelMailboxJob(ctx, job.ID))
	got, err := c.MailboxJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, "canceled", got.State)
	var events []productionstore.MailboxJob
	require.NoError(t, c.WatchMailboxJob(ctx, job.ID, func(j productionstore.MailboxJob) error { events = append(events, j); return nil }))
	require.Len(t, events, 1)
	require.Equal(t, "canceled", events[0].State)
}

func TestMailboxClientReadsFullBoundedJobPage(t *testing.T) {
	c, s := newClient(t, serverKey)
	ctx := t.Context()
	owner := "vault:" + s.VaultID()
	request := productionstore.MailboxContainerRequest{ID: "source", Owner: owner, SHA256: strings.Repeat("a", 64), Size: 1, Format: "mbox"}
	_, err := s.BeginMailboxContainer(ctx, request)
	require.NoError(t, err)
	require.NoError(t, s.RecordRenditionBlob(ctx, request.SHA256, 1, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 1, PackEligible: true, Created: true}))
	require.NoError(t, s.PutMailboxChunk(ctx, owner, request.ID, productionstore.MailboxChunk{Index: 0, SHA256: request.SHA256, Size: 1}))
	_, err = s.SealMailboxContainer(ctx, owner, request.ID, request.SHA256, 1)
	require.NoError(t, err)
	tag, err := s.CreateTag(ctx, "Synthetic mailbox label")
	require.NoError(t, err)
	mapping := map[string]string{}
	for i := range 100 {
		mapping[fmt.Sprintf("%03d-%s", i, strings.Repeat("x", 248))] = tag.ID
	}
	for i := range 80 {
		id := fmt.Sprintf("job-%03d", i)
		_, err = s.BeginMailboxJob(ctx, owner, productionstore.MailboxJobRequest{ID: id, ContainerID: request.ID, ContainerSHA256: request.SHA256, Settings: productionstore.MailboxSettings{DestinationID: s.RootID(), LabelTags: mapping}})
		require.NoError(t, err)
		require.NoError(t, s.CancelMailboxJob(ctx, owner, id))
	}
	jobs, err := c.MailboxJobs(ctx, "", 100)
	require.NoError(t, err)
	require.Len(t, jobs, 80)
}

func TestMailboxClientStreamsEMLWithDurableReceipt(t *testing.T) {
	c, s := newClient(t, serverKey)
	ctx := t.Context()
	require.NoError(t, c.RegisterMailboxArchive(ctx, productionstore.MailboxArchive{ID: "synthetic-archive", Description: "Synthetic exported EML"}))
	raw := []byte("Subject: Synthetic transfer\r\nContent-Type: text/plain\r\n\r\nTransferred body\r\n")
	sum := sha256.Sum256(raw)
	request := productionstore.MailboxTransferRequest{
		ArchiveID: "synthetic-archive", Reference: "message-1", SHA256: hex.EncodeToString(sum[:]),
		Size: int64(len(raw)), Settings: "docbank-eml-transfer/v1", DestinationID: s.RootID(), Name: "message.eml",
	}
	receipt, err := c.TransferMailboxEML(ctx, request, bytes.NewReader(raw))
	require.NoError(t, err)
	stored, err := s.MailboxTransfer(ctx, "vault:"+s.VaultID(), request.ArchiveID, request.Reference)
	require.NoError(t, err)
	require.Equal(t, request.SHA256, stored.Target.SHA256)
	require.Equal(t, stored, receipt)
}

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
	_, err := daemonconn.HashMailboxSource(ctx, reader, 1<<30)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, reader.reads)
	_, err = daemonconn.HashMailboxSource(t.Context(), strings.NewReader("changed"), 3)
	require.Error(t, err)
}

func TestMailboxUploadReusesMatchingChunks(t *testing.T) {
	const hash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	for _, tc := range []struct {
		name         string
		chunks       []productionstore.MailboxChunk
		wantUploads  int
		wantConflict bool
	}{
		{name: "missing", wantUploads: 1},
		{name: "saved", chunks: []productionstore.MailboxChunk{{Index: 0, SHA256: hash, Size: 3}}},
		{name: "different hash", chunks: []productionstore.MailboxChunk{{Index: 0, SHA256: strings.Repeat("a", 64), Size: 3}}, wantConflict: true},
		{name: "different size", chunks: []productionstore.MailboxChunk{{Index: 0, SHA256: hash, Size: 2}}, wantConflict: true},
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
				_ = json.MarshalWrite(w, productionstore.MailboxChunk{Index: 0, SHA256: hash, Size: 3})
			}))
			defer server.Close()
			container := productionstore.MailboxContainer{ID: "source", SHA256: hash, Size: 3, Format: "mbox", State: "uploading", Chunks: tc.chunks}
			err := daemonconn.New(server.URL, "test-key").UploadMailboxChunks(t.Context(), strings.NewReader("abc"), container, io.Discard)
			if tc.wantConflict {
				require.ErrorIs(t, err, corestore.ErrMailboxConflict)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantUploads, int(uploads.Load()))
		})
	}
}

func TestMailboxDestinationsShareNewParent(t *testing.T) {
	c, _ := newClient(t, serverKey)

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
			job := productionstore.MailboxJob{ID: "earlier", ContainerSHA256: hash, Settings: productionstore.MailboxSettings{Dialect: "mboxrd", DestinationID: 1}, State: tc.state, Imported: tc.imported}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/earlier") {
					_ = json.MarshalWrite(w, job)
					return
				}
				_ = json.MarshalWrite(w, []productionstore.MailboxJob{job})
			}))
			defer server.Close()
			c := daemonconn.New(server.URL, "test-key")
			require.NoError(t, c.CheckMailboxRepeat(t.Context(), "earlier", hash, "mboxrd", 1), "same job ID")
			err := c.CheckMailboxRepeat(t.Context(), "", hash, "mboxrd", 1)
			if tc.refusal == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.refusal)
		})
	}
}
