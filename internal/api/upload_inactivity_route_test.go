package api_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

func TestStalledUploadReleasesMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := api.NewOperationGate()
		server, store := newBubbleTestServer(t, func(d *api.Deps) { d.Gate = gate })
		reader, writer := io.Pipe()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/uploads?parent_id=%d&name=test.txt", server.URL, store.RootID()), reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		req.Header.Set(api.BlobHashHeader, uploadIdentity([]byte("hello world")))
		req.Header.Set(api.BlobSizeHeader, "11")
		uploadDone := make(chan struct{})
		go func() {
			resp, _ := server.Client().Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			close(uploadDone)
		}()
		_, err = io.WriteString(writer, "--test\r\nContent-Disposition: form-data; name=\"file\"; filename=\"test.txt\"\r\n\r\nhello")
		require.NoError(t, err)
		synctest.Wait()
		maintenance := make(chan error, 1)
		go func() { maintenance <- gate.MaintainContext(t.Context(), func() error { return nil }) }()
		synctest.Wait()
		select {
		case <-maintenance:
			t.Fatal("maintenance started during upload")
		default:
		}
		time.Sleep(5 * time.Minute)
		require.NoError(t, <-maintenance)
		_ = writer.Close()
		<-uploadDone
		resp, body := do(t, server, http.MethodPost, "/api/v1/nodes", nil, map[string]any{"parent_id": store.RootID(), "name": "after", "kind": "dir"})
		require.Equal(t, http.StatusCreated, resp.StatusCode, strings.TrimSpace(body))
	})
}

func TestStalledUploadHeaderReturnsRetryableTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, _ := newBubbleTestServer(t, nil)
		reader, writer := io.Pipe()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/push/uploads?parent_path=%2F&name=test.txt&push_name=laptop&source_ref=test.txt&run_id=00000000-0000-4000-8000-000000000001", reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		req.Header.Set(api.BlobHashHeader, uploadIdentity([]byte("hello")))
		req.Header.Set(api.BlobSizeHeader, "5")
		response := make(chan *http.Response, 1)
		go func() {
			resp, _ := server.Client().Do(req)
			response <- resp
		}()
		_, err = io.WriteString(writer, "--test\r\nContent-Disposition: form-data; name=")
		require.NoError(t, err)
		synctest.Wait()
		time.Sleep(5 * time.Minute)
		resp := <-response
		require.NotNil(t, resp)
		require.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
		_ = resp.Body.Close()
		_ = writer.Close()
	})
}

func TestStalledContentReplacementReleasesMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := api.NewOperationGate()
		server, store := newBubbleTestServer(t, func(d *api.Deps) { d.Gate = gate })
		node := createFileWithContent(t, server, store, "/test.txt", "old")
		reader, writer := io.Pipe()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, fmt.Sprintf("%s/api/v1/nodes/%d/content", server.URL, node.ID), reader)
		require.NoError(t, err)
		req.Header.Set("If-Match", fmt.Sprint(node.Revision))
		req.Header.Set(api.BlobHashHeader, uploadIdentity([]byte("hello world")))
		req.Header.Set(api.BlobSizeHeader, "11")
		uploadDone := make(chan struct{})
		go func() {
			resp, _ := server.Client().Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			close(uploadDone)
		}()
		_, err = io.WriteString(writer, "hello")
		require.NoError(t, err)
		synctest.Wait()
		maintenance := make(chan error, 1)
		go func() { maintenance <- gate.MaintainContext(t.Context(), func() error { return nil }) }()
		synctest.Wait()
		select {
		case <-maintenance:
			t.Fatal("maintenance started during replacement")
		default:
		}
		time.Sleep(5 * time.Minute)
		require.NoError(t, <-maintenance)
		_ = writer.Close()
		<-uploadDone
		resp, body := do(t, server, http.MethodPost, "/api/v1/nodes", nil, map[string]any{"parent_id": store.RootID(), "name": "after", "kind": "dir"})
		require.Equal(t, http.StatusCreated, resp.StatusCode, strings.TrimSpace(body))
	})
}
