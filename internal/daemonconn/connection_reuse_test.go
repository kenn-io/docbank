package daemonconn

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type delayedDataWriteConn struct {
	net.Conn

	writes     atomic.Int32
	afterWrite func()
}

func (c *delayedDataWriteConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		return n, fmt.Errorf("writing daemon request: %w", err)
	}
	if c.writes.Add(1) == 2 {
		c.afterWrite()
	}
	return n, nil
}

func TestProvenClientDelayedDataWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const token = "synthetic-proof-token"
		var dials atomic.Int32
		writeDone := make(chan struct{})
		dial := func(context.Context, string, string) (net.Conn, error) {
			first := dials.Add(1) == 1
			client, server := net.Pipe()
			go func() {
				defer func() { _ = server.Close() }()
				reader := bufio.NewReader(server)
				for {
					req, err := http.ReadRequest(reader)
					if err != nil {
						return
					}
					body := []byte(`{"status":"ok"}`)
					if req.URL.Path == "/api/daemon/challenge" {
						body = challengeResponse(t, req, token)
					} else {
						assert.Equal(t, "synthetic-api-key", req.Header.Get("X-Api-Key"))
					}
					if _, err := fmt.Fprintf(server, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
						return
					}
				}
			}()
			if first {
				return &delayedDataWriteConn{Conn: client, afterWrite: func() {
					// Finish the authenticated write after net/http's 50 ms
					// write-completion wait, with the bytes already delivered.
					time.Sleep(100 * time.Millisecond)
					close(writeDone)
				}}, nil
			}
			return client, nil
		}
		rec := NewRecord("127.0.0.1:1", "synthetic-api-key", token, "")
		c, err := newProvenClientForDial(t.Context(), rec, dial)
		require.NoError(t, err)
		defer func() { require.NoError(t, c.Close()) }()
		_, err = c.API().Health(t.Context())
		<-writeDone
		require.NoError(t, err)
		_, err = c.API().Health(t.Context())
		require.NoError(t, err)
		require.Equal(t, int32(2), dials.Load())
	})
}

func TestProvenClientRejectsReplacementWithoutProof(t *testing.T) {
	const token = "synthetic-proof-token"
	var proofs, authenticated atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/daemon/challenge" {
			if proofs.Add(1) == 1 {
				_, _ = w.Write(challengeResponse(t, r, token))
			} else {
				assert.Empty(t, r.Header.Get("X-Api-Key"))
				_, _ = w.Write([]byte(`{"proof":"unproven"}`))
			}
			return
		}
		authenticated.Add(1)
		w.Header().Set("Connection", "close")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	t.Cleanup(server.Close)
	rec := NewRecord(strings.TrimPrefix(server.URL, "http://"), "synthetic-api-key", token, "")
	c, err := NewProvenClientFor(t.Context(), rec)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	_, err = c.API().Health(t.Context())
	require.NoError(t, err)
	_, err = c.API().Health(t.Context())
	require.ErrorContains(t, err, "daemon endpoint failed ownership proof")
	require.Equal(t, int32(2), proofs.Load())
	require.Equal(t, int32(1), authenticated.Load())
}
