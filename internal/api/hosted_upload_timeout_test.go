package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/hostedvault"
)

type stubHostedUploadService struct {
	do func(ctx context.Context, req hostedvault.Request) (*http.Response, error)
}

func (s stubHostedUploadService) ListProviders() ([]hostedvault.ProviderSummary, error) {
	return nil, nil
}

func (s stubHostedUploadService) Discover(context.Context, string) (hostedvault.DiscoveryResult, error) {
	return hostedvault.DiscoveryResult{}, nil
}

func (s stubHostedUploadService) EnsureAccess(context.Context, string, uuid.UUID, string, bool) error {
	return nil
}

func (s stubHostedUploadService) CancelPendingUpload(context.Context, string, uuid.UUID) error {
	return nil
}

func (s stubHostedUploadService) Do(ctx context.Context, req hostedvault.Request) (*http.Response, error) {
	return s.do(ctx, req)
}

type stallingReceiptBody struct {
	ctx    context.Context
	prefix []byte
	done   chan struct{}
}

func (b *stallingReceiptBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	<-b.ctx.Done()
	select {
	case b.done <- struct{}{}:
	default:
	}
	return 0, b.ctx.Err()
}

func (b *stallingReceiptBody) Close() error { return nil }

func readHostedUploadTerminal(t *testing.T, conn *websocket.Conn, requestID string) (webUploadMessage, []int64) {
	t.Helper()
	var progress []int64
	var prev int64
	for {
		var msg webUploadMessage
		require.NoError(t, wsjson.Read(t.Context(), conn, &msg))
		if msg.Type == "upload_progress" {
			assert.Equal(t, requestID, msg.RequestID)
			assert.Greater(t, msg.VerifiedSize, prev)
			prev = msg.VerifiedSize
			progress = append(progress, msg.VerifiedSize)
			continue
		}
		return msg, progress
	}
}

func hostedUploadTestRequest(requestID, name string, payload []byte) hostedWebUploadRequest {
	sum := sha256.Sum256(payload)
	return hostedWebUploadRequest{
		requestID:      requestID,
		provider:       "work",
		vaultID:        uuid.MustParse("22222222-2222-4222-8222-abcdef012345"),
		configRevision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		parentID:       1,
		name:           name,
		mimeType:       "text/plain",
		expectedHash:   hex.EncodeToString(sum[:]),
		expectedSize:   int64(len(payload)),
	}
}

// hostedUpload runs streamHostedWebUpload behind a bubble WebSocket, bound to a
// browser session as the upload route binds it. done carries its keep-open result.
type hostedUpload struct {
	conn     *websocket.Conn
	done     chan bool
	sessions *webSessionRegistry
	token    string
}

func startHostedUpload(t *testing.T, svc stubHostedUploadService, req hostedWebUploadRequest) hostedUpload {
	t.Helper()
	sessions := newWebSessionRegistry(nil)
	t.Cleanup(func() { _ = sessions.closeAll(context.Background()) })
	token, _, err := sessions.issue()
	require.NoError(t, err)
	done := make(chan bool, 1)
	conn := dialBubbleWebSocket(t, func(w http.ResponseWriter, r *http.Request) {
		srvConn, acceptErr := websocket.Accept(w, r, nil)
		if acceptErr != nil {
			done <- false
			return
		}
		defer func() { _ = srvConn.CloseNow() }()
		if !sessions.bindUpload(token, srvConn) {
			done <- false
			return
		}
		defer sessions.releaseUpload(token, srvConn)
		done <- streamHostedWebUpload(r.Context(), srvConn, svc, req)
	})
	return hostedUpload{conn: conn, done: done, sessions: sessions, token: token}
}

func (u hostedUpload) send(t *testing.T, chunk []byte) {
	t.Helper()
	require.NoError(t, u.conn.Write(t.Context(), websocket.MessageBinary, chunk))
}

func (u hostedUpload) sendControl(t *testing.T, kind, requestID string) {
	t.Helper()
	require.NoError(t, wsjson.Write(t.Context(), u.conn, webUploadMessage{Type: kind, RequestID: requestID}))
}

// requireError reads the terminal message and requires this status and code.
func (u hostedUpload) requireError(t *testing.T, requestID string, status int, code string) {
	t.Helper()
	resp, _ := readHostedUploadTerminal(t, u.conn, requestID)
	assert.Equal(t, "error", resp.Type)
	assert.Equal(t, status, resp.Status)
	assert.Equal(t, code, resp.Code)
}

// requireReceipt requires an added receipt and returns the progress frames before it.
func (u hostedUpload) requireReceipt(t *testing.T, requestID string) []int64 {
	t.Helper()
	resp, progress := readHostedUploadTerminal(t, u.conn, requestID)
	assert.Equal(t, "receipt", resp.Type)
	require.NotNil(t, resp.Receipt)
	assert.Equal(t, "added", resp.Receipt.Status)
	return progress
}

func (u hostedUpload) requireBindingReleased(t *testing.T, message string) {
	t.Helper()
	replacement := new(websocket.Conn)
	assert.True(t, u.sessions.bindUpload(u.token, replacement), message)
	u.sessions.releaseUpload(u.token, replacement)
}

// stalledUpstream reads prefix bytes of the request, then stops consuming without
// closing the body, so the producer's next write blocks. A prefix of -1 reads the
// whole request and then never answers.
func stalledUpstream(prefix int) (svc stubHostedUploadService, entered, canceled chan struct{}) {
	entered, canceled = make(chan struct{}, 1), make(chan struct{}, 1)
	svc.do = func(ctx context.Context, hreq hostedvault.Request) (*http.Response, error) {
		if prefix < 0 {
			if _, err := io.Copy(io.Discard, hreq.Body); err != nil {
				return nil, err
			}
		} else {
			_, _ = io.ReadFull(hreq.Body, make([]byte, prefix))
		}
		entered <- struct{}{}
		<-ctx.Done()
		canceled <- struct{}{}
		return nil, ctx.Err()
	}
	return svc, entered, canceled
}

// addedReceipt is the upstream's 201 reply for req.
func addedReceipt(t *testing.T, req hostedWebUploadRequest) func() *http.Response {
	t.Helper()
	parentID := int64(1)
	receipt, err := json.Marshal(UploadReceipt{
		Status:       "added",
		ComputedHash: req.expectedHash,
		ComputedSize: req.expectedSize,
		Node: Node{
			ID:               10,
			ParentID:         &parentID,
			Name:             req.name,
			Kind:             hostedNodeKindFile,
			CurrentVersionID: "33333333-3333-4333-8333-333333333333",
			BlobHash:         req.expectedHash,
			Size:             req.expectedSize,
			MimeType:         req.mimeType,
			Revision:         1,
		},
	})
	require.NoError(t, err)
	return func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(receipt)),
		}
	}
}

func TestHostedWebUploadAllowsLongStreamingPastResponseTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		chunks := [][]byte{[]byte("part-1-"), []byte("part-2-"), []byte("part-3\n")}
		var full []byte
		for _, c := range chunks {
			full = append(full, c...)
		}
		req := hostedUploadTestRequest("req-long", "long.txt", full)
		reply := addedReceipt(t, req)
		upload := startHostedUpload(t, stubHostedUploadService{
			do: func(_ context.Context, hreq hostedvault.Request) (*http.Response, error) {
				if _, err := io.Copy(io.Discard, hreq.Body); err != nil {
					return nil, err
				}
				return reply(), nil
			},
		}, req)

		// Total upload duration (60s) exceeds hostedUploadResponseTimeout (45s),
		// while each gap (20s) stays below webUploadInactivity (30s).
		for _, chunk := range chunks {
			time.Sleep(20 * time.Second)
			upload.send(t, chunk)
		}
		upload.sendControl(t, "end", req.requestID)
		upload.requireReceipt(t, req.requestID)
		assert.True(t, <-upload.done)
	})
}

func TestHostedWebUploadResponseTimeoutCancelsStalledUpstream(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		stallBody bool
	}{
		{name: "before_headers", stallBody: false},
		{name: "mid_receipt_body", stallBody: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				payload := []byte("payload-" + tc.name)
				req := hostedUploadTestRequest("req-"+tc.name, tc.name+".txt", payload)
				bodyReceived := make(chan struct{}, 1)
				upstreamCanceled := make(chan struct{}, 1)

				svc := stubHostedUploadService{
					do: func(ctx context.Context, hreq hostedvault.Request) (*http.Response, error) {
						_, readErr := io.Copy(io.Discard, hreq.Body)
						if readErr != nil {
							return nil, readErr
						}
						bodyReceived <- struct{}{}
						if tc.stallBody {
							return &http.Response{
								StatusCode: http.StatusCreated,
								Header:     http.Header{"Content-Type": {"application/json"}},
								Body: &stallingReceiptBody{
									ctx:    ctx,
									prefix: []byte(`{"status":"add`),
									done:   upstreamCanceled,
								},
							}, nil
						}
						<-ctx.Done()
						upstreamCanceled <- struct{}{}
						return nil, ctx.Err()
					},
				}

				upload := startHostedUpload(t, svc, req)
				upload.send(t, payload)
				upload.sendControl(t, "end", req.requestID)
				<-bodyReceived
				synctest.Wait()

				// Upstream remains active up to the response timeout boundary.
				time.Sleep(hostedUploadResponseTimeout - time.Nanosecond)
				synctest.Wait()
				select {
				case <-upload.done:
					t.Fatal("upload timed out before hostedUploadResponseTimeout elapsed")
				default:
				}

				// Crossing the boundary cancels the upstream wait and sends 504 timeout.
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				<-upstreamCanceled
				upload.requireError(t, req.requestID, http.StatusGatewayTimeout, "timeout")
				assert.True(t, <-upload.done)
			})
		})
	}
}

func TestHostedWebUploadResponseTimeoutReleasesSessionBindingAfterDisconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		payload := []byte("disconnect-after-end")
		req := hostedUploadTestRequest("req-disconnect", "dropped.txt", payload)
		svc, bodyReceived, upstreamCanceled := stalledUpstream(-1)
		upload := startHostedUpload(t, svc, req)

		upload.send(t, payload)
		upload.sendControl(t, "end", req.requestID)
		<-bodyReceived
		// Drain the final upload_progress frame before disconnecting so the
		// disconnect simulates a browser timeout during the stalled upstream
		// response wait rather than racing the progress write itself.
		var progressMsg webUploadMessage
		require.NoError(t, wsjson.Read(t.Context(), upload.conn, &progressMsg))
		assert.Equal(t, "upload_progress", progressMsg.Type)
		assert.Equal(t, req.requestID, progressMsg.RequestID)
		assert.Equal(t, req.expectedSize, progressMsg.VerifiedSize)
		// Simulate the browser timing out and disconnecting while the host is stalled.
		require.NoError(t, upload.conn.CloseNow())
		synctest.Wait()

		// While still within the response timeout, the session binding stays busy.
		time.Sleep(hostedUploadResponseTimeout - time.Nanosecond)
		synctest.Wait()
		assert.False(t, upload.sessions.bindUpload(upload.token, new(websocket.Conn)))

		// Once hostedUploadResponseTimeout elapses, the handler cancels the stalled
		// upstream request, exits with keepOpen=false, and releases bindUpload.
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		<-upstreamCanceled
		assert.False(t, <-upload.done)
		upload.requireBindingReleased(t, "session upload binding must be released for reconnect")
	})
}

func TestHostedWebUploadStalledUpstreamWriteTimesOutAndReleasesBinding(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Payload spans multiple chunks so the browser does not send "end" while
		// the upstream stalls consuming chunk 1.
		chunk1 := bytes.Repeat([]byte("a"), 1024)
		chunk2 := bytes.Repeat([]byte("b"), 1024)
		full := append(append([]byte(nil), chunk1...), chunk2...)
		req := hostedUploadTestRequest("req-write-stall", "write-stall.bin", full)
		// Read only the multipart header so pipeWriter.Write blocks.
		svc, upstreamEntered, upstreamCanceled := stalledUpstream(32)
		upload := startHostedUpload(t, svc, req)

		upload.send(t, chunk1)
		<-upstreamEntered
		synctest.Wait()

		// Still active right up to the upstream stall boundary.
		time.Sleep(hostedUploadResponseTimeout - time.Nanosecond)
		synctest.Wait()
		select {
		case <-upload.done:
			t.Fatal("stalled upstream write timed out early")
		default:
		}

		// Crossing the boundary cancels the upstream write, sends 504 timeout,
		// closes the socket (no end frame), and releases bindUpload.
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		<-upstreamCanceled

		upload.requireError(t, req.requestID, http.StatusGatewayTimeout, "timeout")
		assert.False(t, <-upload.done)
		upload.requireBindingReleased(t, "session upload binding must be released after write stall timeout")
	})
}

func TestHostedWebUploadSlowProgressingUpstreamWriteSucceeds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		payload := bytes.Repeat([]byte("p"), 512)
		req := hostedUploadTestRequest("req-slow-upstream", "slow-upstream.bin", payload)
		reply := addedReceipt(t, req)

		svc := stubHostedUploadService{
			do: func(ctx context.Context, hreq hostedvault.Request) (*http.Response, error) {
				// Consume 128 bytes every 20s so total upstream write time exceeds
				// hostedUploadResponseTimeout (45s) while making steady progress.
				buf := make([]byte, 128)
				for {
					n, readErr := hreq.Body.Read(buf)
					if n > 0 {
						select {
						case <-time.After(20 * time.Second):
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					if readErr == io.EOF {
						break
					}
					if readErr != nil {
						return nil, readErr
					}
				}
				return reply(), nil
			},
		}
		upload := startHostedUpload(t, svc, req)

		upload.send(t, payload)
		upload.sendControl(t, "end", req.requestID)

		progress := upload.requireReceipt(t, req.requestID)
		require.GreaterOrEqual(t, len(progress), 2, "slow post-end upstream drain must emit periodic upload_progress frames")
		assert.Equal(t, req.expectedSize, progress[len(progress)-1])
		assert.True(t, <-upload.done)
	})
}

func TestHostedWebUploadBrowserDisconnectAndCancelUnblockStalledUpstreamImmediately(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"disconnect", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				chunk1 := bytes.Repeat([]byte("x"), 1024)
				chunk2 := bytes.Repeat([]byte("y"), 1024)
				full := append(append([]byte(nil), chunk1...), chunk2...)
				req := hostedUploadTestRequest("req-"+mode, mode+".bin", full)
				svc, upstreamEntered, upstreamCanceled := stalledUpstream(32)
				upload := startHostedUpload(t, svc, req)

				upload.send(t, chunk1)
				<-upstreamEntered
				synctest.Wait()

				// Act after only 1s (well before hostedUploadResponseTimeout = 45s).
				time.Sleep(time.Second)
				if mode == "disconnect" {
					require.NoError(t, upload.conn.CloseNow())
					synctest.Wait()
					<-upstreamCanceled
					assert.False(t, <-upload.done)
					upload.requireBindingReleased(t, "disconnect during stalled write must release bindUpload immediately")
					return
				}

				upload.sendControl(t, "cancel", req.requestID)
				synctest.Wait()
				<-upstreamCanceled

				upload.requireError(t, req.requestID, 499, "canceled")
				assert.True(t, <-upload.done)
			})
		})
	}
}

func TestHostedWebUploadQueuedChunksCancelAndDisconnectUnderBackpressure(t *testing.T) {
	t.Parallel()
	for _, upstreamMode := range []string{"stalled", "slow_progressing"} {
		for _, action := range []string{"disconnect", "cancel"} {
			t.Run(upstreamMode+"_"+action, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					chunk0 := bytes.Repeat([]byte("0"), 1024)
					chunk1 := bytes.Repeat([]byte("1"), 1024)
					chunk2 := bytes.Repeat([]byte("2"), 1024)
					chunk3 := bytes.Repeat([]byte("3"), 1024)
					full := bytes.Join([][]byte{chunk0, chunk1, chunk2, chunk3}, nil)
					req := hostedUploadTestRequest("req-"+upstreamMode+"-"+action, upstreamMode+".bin", full)

					svc, upstreamEntered, upstreamCanceled := stalledUpstream(32)
					if upstreamMode == "slow_progressing" {
						svc.do = slowUpstreamDo(upstreamEntered, upstreamCanceled)
					}
					upload := startHostedUpload(t, svc, req)

					// Write chunk0 so the producer blocks in pipeWriter.Write, then fill
					// multiple queued frames behind it (within hostedUploadMaxWindowFrames).
					upload.send(t, chunk0)
					<-upstreamEntered
					upload.send(t, chunk1)
					upload.send(t, chunk2)
					synctest.Wait()

					time.Sleep(time.Second)
					actionStart := time.Now()
					if action == "disconnect" {
						require.NoError(t, upload.conn.CloseNow())
						synctest.Wait()
						<-upstreamCanceled
						assert.Zero(t, time.Since(actionStart), "disconnect must cancel queued upload immediately without waiting for upstream or watchdog")
						assert.False(t, <-upload.done)
						upload.requireBindingReleased(t, "session upload binding must be released immediately on disconnect")
						return
					}

					upload.sendControl(t, "cancel", req.requestID)
					synctest.Wait()
					<-upstreamCanceled
					assert.Zero(t, time.Since(actionStart), "cancel must abort queued upload immediately without waiting for upstream or watchdog")

					upload.requireError(t, req.requestID, 499, "canceled")
					assert.True(t, <-upload.done)
				})
			})
		}
	}
}

// slowUpstreamDo reads 128 bytes every 15s, so the 45s watchdog never fires
// while it drains several chunks.
func slowUpstreamDo(entered, canceled chan struct{}) func(context.Context, hostedvault.Request) (*http.Response, error) {
	return func(ctx context.Context, hreq hostedvault.Request) (*http.Response, error) {
		buf := make([]byte, 128)
		signaled := false
		for {
			n, readErr := hreq.Body.Read(buf)
			if n > 0 {
				if !signaled {
					signaled = true
					entered <- struct{}{}
				}
				select {
				case <-time.After(15 * time.Second):
				case <-ctx.Done():
					canceled <- struct{}{}
					return nil, ctx.Err()
				}
			}
			if readErr != nil {
				if ctx.Err() != nil {
					canceled <- struct{}{}
				}
				return nil, readErr
			}
		}
	}
}

func TestHostedWebUploadWindowOverflowFailsImmediatelyWithoutBlockingReader(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		chunk := bytes.Repeat([]byte("w"), 1024)
		totalChunks := hostedUploadMaxWindowFrames + 3
		full := bytes.Repeat(chunk, totalChunks)
		req := hostedUploadTestRequest("req-overflow", "overflow.bin", full)
		svc, upstreamEntered, upstreamCanceled := stalledUpstream(32)
		upload := startHostedUpload(t, svc, req)

		upload.send(t, chunk)
		<-upstreamEntered
		start := time.Now()
		// Exceed the bounded frame queue without waiting for upload_progress.
		for range hostedUploadMaxWindowFrames + 1 {
			_ = upload.conn.Write(t.Context(), websocket.MessageBinary, chunk)
		}
		synctest.Wait()
		<-upstreamCanceled
		assert.Zero(t, time.Since(start), "window overflow must fail immediately instead of blocking conn.Read")

		upload.requireError(t, req.requestID, http.StatusUnprocessableEntity, "validation")
		assert.False(t, <-upload.done)
		upload.requireBindingReleased(t, "session upload binding must be released after protocol overflow")
	})
}
