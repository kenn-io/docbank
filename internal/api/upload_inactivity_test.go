package api

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUploadInactivity(t *testing.T) {
	for _, stalled := range []bool{true, false} {
		t.Run(map[bool]string{true: "stalled", false: "progress"}[stalled], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&logs, nil))
				done := make(chan error, 1)
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					limitUploadInactivity(w, r, logger)
					_, err := io.Copy(io.Discard, r.Body)
					done <- err
				}))
				reader, writer := io.Pipe()
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.com/api/v1/uploads", reader)
				require.NoError(t, err)
				response := make(chan error, 1)
				go func() {
					resp, err := server.Client().Do(request)
					if resp != nil {
						_ = resp.Body.Close()
					}
					response <- err
				}()
				_, err = writer.Write([]byte("first"))
				require.NoError(t, err)
				synctest.Wait()
				time.Sleep(4 * time.Minute)
				if stalled {
					select {
					case <-done:
						t.Fatal("upload ended before five minutes")
					default:
					}
					time.Sleep(time.Minute)
					require.Error(t, <-done)
					require.Contains(t, logs.String(), "route=/api/v1/uploads")
					require.Contains(t, logs.String(), "bytes=5")
				} else {
					_, err = writer.Write([]byte("second"))
					require.NoError(t, err)
					synctest.Wait()
					time.Sleep(4 * time.Minute)
					require.NoError(t, writer.Close())
					require.NoError(t, <-done)
					require.False(t, strings.Contains(logs.String(), "inactivity"))
				}
				_ = writer.Close()
				<-response
			})
		})
	}
}
