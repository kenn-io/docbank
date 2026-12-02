package daemonconn

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUploadPreservesSourceReadFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		response bool
		mimeType string
	}{
		{name: "transport error", response: false, mimeType: "text/plain"},
		{name: "server rejection", response: true, mimeType: "text/plain"},
		{name: "detected media type transport error", response: false, mimeType: ""},
		{name: "detected media type server rejection", response: true, mimeType: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "notes.txt")
			require.NoError(t, os.WriteFile(path, []byte("abc"), 0o600))
			file, err := os.Open(path)
			require.NoError(t, err)
			require.NoError(t, file.Close())
			c := New("http://daemon.invalid", "synthetic-key")
			c.hc.Transport = failingRoundTripper(func(request *http.Request) (*http.Response, error) {
				defer func() { _ = request.Body.Close() }()
				_, readErr := io.Copy(io.Discard, request.Body)
				require.ErrorIs(t, readErr, os.ErrClosed)
				if !tc.response {
					return nil, readErr
				}
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"status":400,"detail":"incomplete upload"}`)),
				}, nil
			})
			_, err = c.Upload(t.Context(), 1, "notes.txt", tc.mimeType,
				"ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", 3, file)
			require.ErrorIs(t, err, os.ErrClosed, "the caller must be able to identify a local read failure")
			if tc.response {
				status, ok := ResponseStatus(err)
				assert.True(t, ok)
				assert.Equal(t, http.StatusBadRequest, status)
			}
		})
	}
}

func TestUploadTreatsUnusableSuccessReceiptAsUnknownOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty object", `{}`},
		{"truncated body", `{"status":"added"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New("http://daemon.invalid", "synthetic-key")
			c.hc.Transport = failingRoundTripper(func(request *http.Request) (*http.Response, error) {
				defer func() { _ = request.Body.Close() }()
				_, err := io.Copy(io.Discard, request.Body)
				require.NoError(t, err)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})
			receipt, err := c.Upload(t.Context(), 1, "notes.txt", "text/plain",
				"ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", 3, strings.NewReader("abc"))
			require.Error(t, err, "malformed HTTP 200 receipt must have an unknown outcome")
			assert.True(t, IsResponseDecodeError(err), "malformed success receipts must be classified as unknown outcomes")
			assert.True(t, IsRetryableMutationError(err), "unknown outcomes must retain the caller's retry ID")
			assert.Empty(t, receipt, "malformed success receipts must return no partial receipt")
		})
	}
}

type notifyReadReader struct {
	r      io.Reader
	onRead func()
}

func (n *notifyReadReader) Read(p []byte) (int, error) {
	if n.onRead != nil {
		n.onRead()
	}
	return n.r.Read(p)
}

func TestUploadOmittedMediaTypeDoesNotHangOnBlockingReader(t *testing.T) {
	t.Parallel()
	const hash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"

	t.Run("already canceled context", func(t *testing.T) {
		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close(); _ = pr.Close() })
		source := &notifyReadReader{r: pr, onRead: func() {
			t.Error("source reader should not be read for an already-canceled context")
		}}
		c := New("http://daemon.invalid", "synthetic-key")
		c.hc.Transport = failingRoundTripper(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("transport should not run for an already-canceled context")
			return nil, errors.New("unexpected transport call")
		})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		done := make(chan error, 1)
		go func() {
			_, err := c.Upload(ctx, 1, "notes.md", "", hash, 3, source)
			done <- err
		}()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("Upload hung on already-canceled context with blocking source reader")
		}
	})

	t.Run("transport failure before reading body", func(t *testing.T) {
		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close(); _ = pr.Close() })
		source := &notifyReadReader{r: pr, onRead: func() {
			t.Error("source reader should not be read when transport fails before reading body")
		}}
		dialErr := errors.New("connection refused")
		c := New("http://daemon.invalid", "synthetic-key")
		c.hc.Transport = failingRoundTripper(func(_ *http.Request) (*http.Response, error) {
			return nil, dialErr
		})

		done := make(chan error, 1)
		go func() {
			_, err := c.Upload(t.Context(), 1, "notes.md", "", hash, 3, source)
			done <- err
		}()
		select {
		case err := <-done:
			require.ErrorIs(t, err, dialErr)
		case <-time.After(2 * time.Second):
			t.Fatal("Upload hung on pre-body transport failure with blocking source reader")
		}
	})

	t.Run("cancellation while sniffing blocks on source", func(t *testing.T) {
		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close(); _ = pr.Close() })
		reading := make(chan struct{})
		source := &notifyReadReader{r: pr, onRead: func() {
			select {
			case <-reading:
			default:
				close(reading)
			}
		}}
		ctx, cancel := context.WithCancel(t.Context())
		c := New("http://daemon.invalid", "synthetic-key")
		c.hc.Transport = failingRoundTripper(func(request *http.Request) (*http.Response, error) {
			go func() {
				var buf [1]byte
				_, _ = request.Body.Read(buf[:])
			}()
			<-reading
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		})

		done := make(chan error, 1)
		go func() {
			_, err := c.Upload(ctx, 1, "notes.md", "", hash, 3, source)
			done <- err
		}()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("Upload hung when canceled while sniffing blocked on source reader")
		}
	})

	t.Run("early server rejection while sniffing blocks on source", func(t *testing.T) {
		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close(); _ = pr.Close() })
		reading := make(chan struct{})
		source := &notifyReadReader{r: pr, onRead: func() {
			select {
			case <-reading:
			default:
				close(reading)
			}
		}}
		c := New("http://daemon.invalid", "synthetic-key")
		c.hc.Transport = failingRoundTripper(func(request *http.Request) (*http.Response, error) {
			go func() {
				var buf [1]byte
				_, _ = request.Body.Read(buf[:])
			}()
			<-reading
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"status":401,"code":"unauthorized","detail":"rejected"}`)),
			}, nil
		})

		done := make(chan error, 1)
		go func() {
			_, err := c.Upload(t.Context(), 1, "notes.md", "", hash, 3, source)
			done <- err
		}()
		select {
		case err := <-done:
			status, ok := ResponseStatus(err)
			require.True(t, ok)
			assert.Equal(t, http.StatusUnauthorized, status)
		case <-time.After(2 * time.Second):
			t.Fatal("Upload hung on early server rejection while sniffing blocked on source reader")
		}
	})
}

type scriptedReadStep struct {
	data string
	err  error
}

type scriptedReader struct {
	steps []scriptedReadStep
	index int
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if r.index >= len(r.steps) {
		return 0, io.EOF
	}
	step := r.steps[r.index]
	r.index++
	n := copy(p, step.data)
	return n, step.err
}

func TestUploadOmittedMediaTypePreservesUnexpectedEOF(t *testing.T) {
	t.Parallel()
	const hash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"

	for _, tc := range []struct {
		name  string
		steps []scriptedReadStep
	}{
		{
			name:  "bytes and unexpected EOF together",
			steps: []scriptedReadStep{{data: "abc", err: io.ErrUnexpectedEOF}},
		},
		{
			name: "bytes then unexpected EOF",
			steps: []scriptedReadStep{
				{data: "abc", err: nil},
				{data: "", err: io.ErrUnexpectedEOF},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New("http://daemon.invalid", "synthetic-key")
			c.hc.Transport = failingRoundTripper(func(request *http.Request) (*http.Response, error) {
				defer func() { _ = request.Body.Close() }()
				_, readErr := io.Copy(io.Discard, request.Body)
				require.ErrorIs(t, readErr, io.ErrUnexpectedEOF)
				return nil, readErr
			})

			_, err := c.Upload(t.Context(), 1, "notes.md", "", hash, 3, &scriptedReader{steps: tc.steps})
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		})
	}

	t.Run("short file returning bytes with normal EOF succeeds", func(t *testing.T) {
		c := New("http://daemon.invalid", "synthetic-key")
		c.hc.Transport = failingRoundTripper(func(request *http.Request) (*http.Response, error) {
			defer func() { _ = request.Body.Close() }()
			body, readErr := io.ReadAll(request.Body)
			require.NoError(t, readErr)
			assert.Contains(t, string(body), "Content-Type: text/markdown")
			assert.Contains(t, string(body), "abc")
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"status":"added","ingest_id":"11111111-1111-4111-8111-111111111111","computed_hash":"` + hash + `","computed_size":3,"node":{"id":9,"parent_id":1,"name":"notes.md","kind":"file","current_version_id":"12345678-1234-4123-8123-123456789abc","blob_hash":"` + hash + `","size":3,"mime_type":"text/markdown","revision":1}}`,
				)),
			}, nil
		})

		receipt, err := c.Upload(t.Context(), 1, "notes.md", "", hash, 3, &scriptedReader{
			steps: []scriptedReadStep{{data: "abc", err: io.EOF}},
		})
		require.NoError(t, err)
		assert.Equal(t, "added", receipt.Status)
		assert.Equal(t, "text/markdown", receipt.Node.MimeType)
	})
}
