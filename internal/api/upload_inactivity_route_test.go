package api_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/productionstore"
)

type failingDeadlineWriter struct {
	http.ResponseWriter

	fail  string
	zeros int
}

func (w *failingDeadlineWriter) SetReadDeadline(deadline time.Time) error {
	if deadline.IsZero() {
		w.zeros++
	}
	if w.fail == "install" && !deadline.IsZero() || w.fail == "probe" && w.zeros == 1 || w.fail == "clear" && w.zeros > 1 {
		return errors.New("deadline rejected")
	}
	return nil
}

func TestUploadInactivityDeadlineFailure(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"probe", "install", "clear"} {
		t.Run(failure, func(t *testing.T) {
			var logs bytes.Buffer
			server, key := newTestAPIServer(t, func(d *api.Deps) {
				d.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
			})
			body := "--test\r\nContent-Disposition: form-data; name=\"file\"; filename=\"test.txt\"\r\n\r\nhello\r\n--test--\r\n"
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("http://127.0.0.1/api/v1/uploads?parent_id=%d&name=test.txt", server.RootID()), strings.NewReader(body))
			req.Header.Set("X-Api-Key", key)
			req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
			req.Header.Set(api.BlobHashHeader, testHash("hello"))
			req.Header.Set(api.BlobSizeHeader, "5")
			recorder := httptest.NewRecorder()
			server.Server.Handler().ServeHTTP(&failingDeadlineWriter{ResponseWriter: recorder, fail: failure}, req)
			require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
			require.Contains(t, logs.String(), "upload inactivity limit unavailable")
			require.Contains(t, logs.String(), "route=/api/v1/uploads")
			wantBytes := 0
			if failure == "clear" {
				wantBytes = len(body)
			}
			require.Contains(t, logs.String(), fmt.Sprintf("bytes=%d", wantBytes))
		})
	}
}

func TestUploadInactivityRoutes(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"upload", "push", "replacement", "mailbox", "transfer", "package", "header-key"} {
		for _, stalled := range []bool{true, false} {
			if !stalled && kind == "header-key" {
				continue
			}
			name := "progress"
			if stalled {
				name = "stalled"
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var logs bytes.Buffer
					server, catalog := newBubbleTestServer(t, func(d *api.Deps) {
						d.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
					})
					raw := "Subject: Synthetic\r\n\r\nBody\r\n"
					hash := testHash(raw)
					method, path := http.MethodPut, ""
					headers := make(http.Header)
					headers.Set(api.BlobHashHeader, hash)
					headers.Set(api.BlobSizeHeader, strconv.Itoa(len(raw)))
					prefix, suffix := "", ""
					switch kind {
					case "upload", "push", "header-key":
						method = http.MethodPost
						path = fmt.Sprintf("/api/v1/uploads?parent_id=%d&name=test.txt", catalog.RootID())
						if kind != "upload" {
							path = "/api/v1/push/uploads?parent_path=%2F&name=test.txt&push_name=laptop&source_ref=test.txt&run_id=00000000-0000-4000-8000-000000000001"
						}
						headers.Set("Content-Type", "multipart/form-data; boundary=test")
						prefix = "--test\r\nContent-Disposition: form-data; name=\"file\"; filename=\"test.txt\"\r\n\r\n"
						suffix = "\r\n--test--\r\n"
					case "replacement":
						node := createFileWithContent(t, server, catalog, "/test.txt", "old")
						path = fmt.Sprintf("/api/v1/nodes/%d/content", node.ID)
						headers.Set("If-Match", strconv.FormatInt(node.Revision, 10))
					case "mailbox", "package":
						format := "mbox"
						path = "/api/v1/mailbox/containers/synthetic/chunks/0"
						if kind == "package" {
							format = "zip"
							path = "/api/v1/packages/containers/synthetic/chunks/0"
						}
						_, err := catalog.BeginMailboxContainer(t.Context(), productionstore.MailboxContainerRequest{ID: "synthetic", Owner: "vault:" + catalog.VaultID(), SHA256: hash, Size: int64(len(raw)), Format: format})
						require.NoError(t, err)
					case "transfer":
						method, path = http.MethodPost, "/api/v1/mailbox/transfers"
						require.NoError(t, catalog.RegisterMailboxArchive(t.Context(), productionstore.MailboxArchive{ID: "synthetic", Owner: "vault:" + catalog.VaultID(), Description: "Synthetic"}))
						declaration, err := json.Marshal(productionstore.MailboxTransferRequest{ArchiveID: "synthetic", Reference: "one", SHA256: hash, Size: int64(len(raw)), Settings: "synthetic", DestinationID: catalog.RootID(), Name: "one.eml"})
						require.NoError(t, err)
						headers.Set("X-Docbank-Transfer", base64.RawURLEncoding.EncodeToString(declaration))
					}
					reader, writer := io.Pipe()
					req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, reader)
					require.NoError(t, err)
					req.Header = headers
					response := make(chan *http.Response, 1)
					go func() { resp, _ := server.Client().Do(req); response <- resp }()
					partial := prefix + raw[:5]
					switch kind {
					case "header-key":
						partial = "--test\r\nContent-Disp"
					}
					_, err = io.WriteString(writer, partial)
					require.NoError(t, err)
					synctest.Wait()
					if stalled {
						gc := make(chan int, 1)
						if kind != "header-key" {
							gcReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/gc", strings.NewReader(`{"run":true}`))
							require.NoError(t, err)
							gcReq.Header.Set("Content-Type", "application/json")
							go func() {
								resp, err := server.Client().Do(gcReq)
								if err != nil {
									gc <- 0
									return
								}
								_ = resp.Body.Close()
								gc <- resp.StatusCode
							}()
							synctest.Wait()
							select {
							case <-gc:
								t.Fatal("GC finished during upload")
							default:
							}
						}
						time.Sleep(5 * time.Minute)
						synctest.Wait()
						var resp *http.Response
						select {
						case resp = <-response:
						default:
							t.Fatal("upload did not end after five minutes")
						}
						require.NotNil(t, resp)
						body, err := io.ReadAll(resp.Body)
						require.NoError(t, err)
						require.NoError(t, resp.Body.Close())
						require.Equal(t, http.StatusRequestTimeout, resp.StatusCode, string(body))
						require.Contains(t, string(body), "upload_timeout")
						require.Contains(t, logs.String(), "route="+strings.Split(path, "?")[0])
						require.Contains(t, logs.String(), fmt.Sprintf("bytes=%d", len(partial)))
						_ = writer.Close()
						if kind != "header-key" {
							require.Equal(t, http.StatusOK, <-gc)
							resp, bodyText := do(t, server, http.MethodPost, "/api/v1/nodes", nil, map[string]any{"parent_id": catalog.RootID(), "name": "after", "kind": "dir"})
							require.Equal(t, http.StatusCreated, resp.StatusCode, strings.TrimSpace(bodyText))
						}
					} else {
						time.Sleep(4 * time.Minute)
						_, err = io.WriteString(writer, raw[5:10])
						require.NoError(t, err)
						synctest.Wait()
						time.Sleep(4 * time.Minute)
						_, err = io.WriteString(writer, raw[10:]+suffix)
						require.NoError(t, err)
						require.NoError(t, writer.Close())
						resp := <-response
						require.NotNil(t, resp)
						body, err := io.ReadAll(resp.Body)
						require.NoError(t, err)
						require.NoError(t, resp.Body.Close())
						require.True(t, resp.StatusCode >= 200 && resp.StatusCode < 300, "%d: %s", resp.StatusCode, body)
					}
				})
			})
		}
	}
}

func TestPushUploadRejectsStalledInvalidLongName(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		server, _ := newBubbleTestServer(t, nil)
		reader, writer := io.Pipe()
		defer func() { _ = writer.Close() }()
		name := strings.Repeat("a", 4000) + "%2Fbad"
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/push/uploads?parent_path=%2F&name="+name, reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		req.Header.Set(api.BlobHashHeader, testHash("hello"))
		req.Header.Set(api.BlobSizeHeader, "5")
		done := make(chan *http.Response, 1)
		go func() { resp, _ := server.Client().Do(req); done <- resp }()
		_, err = io.WriteString(writer, "--test\r\n")
		require.NoError(t, err)
		synctest.Wait()
		select {
		case resp := <-done:
			require.NotNil(t, resp)
			require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
			_ = resp.Body.Close()
		case <-time.After(5 * time.Minute):
			_ = writer.Close()
			resp := <-done
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatal("server waited for the unfinished request body")
		}
	})
}
