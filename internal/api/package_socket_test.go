package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/productionstore"
)

// packageSocket is an upload socket for a container that has been declared but
// not sent.
type packageSocket struct {
	conn        *websocket.Conn
	containerID string
	digest      string
	size        int
}

type packageReply struct {
	Type        string `json:"type"`
	Code        string `json:"code"`
	ContainerID string `json:"container_id"`
}

// openPackageSocket declares a container for expected under the owner's session,
// then opens an upload socket authenticated as socketToken.
func openPackageSocket(t *testing.T, srv *testServer, owner, socketToken, containerID string, expected []byte) packageSocket {
	t.Helper()
	hash := sha256.Sum256(expected)
	socket := packageSocket{containerID: containerID, digest: hex.EncodeToString(hash[:]), size: len(expected)}
	created := srv.call(t, http.MethodPost, "/api/v1/packages/containers", mustPackageJSON(t, map[string]any{
		"container_id": containerID, "sha256": socket.digest, "size": socket.size,
	}), map[string]string{"X-Api-Key": "", api.WebSessionHeader: owner})
	require.Equal(t, http.StatusCreated, created.Code, created.Body.String())
	// A bubble server is reachable only through its own client.
	conn, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(srv.ts.URL, "http")+"/api/daemon/web-upload", &websocket.DialOptions{
		HTTPClient: srv.ts.Client(),
		HTTPHeader: http.Header{"Origin": {strings.TrimSuffix(testWebURL, "/")}},
	})
	require.NoError(t, err)
	if response != nil && response.Body != nil {
		require.NoError(t, response.Body.Close())
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	socket.conn = conn
	reply := socket.exchange(t, map[string]any{"type": "authenticate", "token": socketToken, "nonce": "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE"})
	require.Equal(t, "authenticated", reply.Type)
	return socket
}

// exchange sends a control message and returns the reply.
func (s packageSocket) exchange(t *testing.T, message any) packageReply {
	t.Helper()
	require.NoError(t, wsjson.Write(t.Context(), s.conn, message))
	return s.read(t)
}

func (s packageSocket) read(t *testing.T) packageReply {
	t.Helper()
	var reply packageReply
	require.NoError(t, wsjson.Read(t.Context(), s.conn, &reply))
	return reply
}

func (s packageSocket) begin(t *testing.T, requestID string) packageReply {
	t.Helper()
	return s.exchange(t, map[string]any{"type": "begin", "request_id": requestID,
		"container_id": s.containerID, "expected_hash": s.digest, "expected_size": s.size})
}

func (s packageSocket) send(t *testing.T, chunk []byte) {
	t.Helper()
	require.NoError(t, s.conn.Write(t.Context(), websocket.MessageBinary, chunk))
}

func (s packageSocket) end(t *testing.T, requestID string) packageReply {
	t.Helper()
	return s.exchange(t, map[string]string{"type": "end", "request_id": requestID})
}

func TestBrowserPackageBytesUseOwnedSocketAndSeal(t *testing.T) {
	t.Parallel()
	srv, _ := newPackageTestServer(t)
	token := packageBrowserToken(t, srv)
	other := packageBrowserToken(t, srv)
	raw := []byte("synthetic ZIP payload")
	socket := openPackageSocket(t, srv, token, token, "browser-zip", raw)
	owned := map[string]string{"X-Api-Key": "", api.WebSessionHeader: token}
	foreign := srv.call(t, http.MethodGet, "/api/v1/packages/containers/browser-zip", "", map[string]string{"X-Api-Key": "", api.WebSessionHeader: other})
	require.Equal(t, 404, foreign.Code, foreign.Body.String())

	reply := socket.begin(t, "zip")
	require.Equal(t, "ready", reply.Type, reply.Code)
	socket.send(t, raw[:7])
	socket.send(t, raw[7:])
	reply = socket.end(t, "zip")
	require.Equal(t, "package_container_receipt", reply.Type, reply.Code)
	require.Equal(t, "browser-zip", reply.ContainerID)
	sealed := srv.call(t, http.MethodPost, "/api/v1/packages/containers/browser-zip/seal", "", owned)
	container := decodeRecorded[api.PackageContainer](t, 200, sealed)
	require.Equal(t, "sealed", container.State)
	require.Equal(t, "error", socket.begin(t, "sealed").Type)
	aborted := srv.call(t, http.MethodDelete, "/api/v1/packages/containers/browser-zip", "", owned)
	require.Equal(t, http.StatusConflict, aborted.Code, aborted.Body.String())
	retained := srv.call(t, http.MethodGet, "/api/v1/packages/containers/browser-zip", "", owned)
	require.Equal(t, http.StatusOK, retained.Code, retained.Body.String())
}

func TestBrowserPackageSocketRefusesDifferentOwner(t *testing.T) {
	t.Parallel()
	srv, _ := newPackageTestServer(t)
	owner := packageBrowserToken(t, srv)
	other := packageBrowserToken(t, srv)
	reply := openPackageSocket(t, srv, owner, other, "private-zip", []byte("zip")).begin(t, "foreign")
	require.Equal(t, "error", reply.Type)
	require.Equal(t, "not_found", reply.Code)
}

func TestBrowserPackageSocketSplitsOneMiBFramesAt64MiBBoundary(t *testing.T) {
	t.Parallel()
	srv, db := newPackageTestServer(t)
	token := packageBrowserToken(t, srv)
	raw := bytes.Repeat([]byte("Z"), int(productionstore.MailboxChunkBytes)+17)
	socket := openPackageSocket(t, srv, token, token, "split-zip", raw)
	reply := socket.begin(t, "split")
	require.Equal(t, "ready", reply.Type, reply.Code)
	for offset := 0; offset < len(raw); offset += 1 << 20 {
		socket.send(t, raw[offset:min(offset+(1<<20), len(raw))])
	}
	reply = socket.end(t, "split")
	require.Equal(t, "package_container_receipt", reply.Type, reply.Code)
	owner := sha256.Sum256([]byte(token))
	container, err := db.MailboxContainer(t.Context(), hex.EncodeToString(owner[:]), "split-zip")
	require.NoError(t, err)
	require.Len(t, container.Chunks, 2)
	require.Equal(t, productionstore.MailboxChunkBytes, container.Chunks[0].Size)
	require.EqualValues(t, 17, container.Chunks[1].Size)
}

func TestBrowserPackageSocketRejectsOversizedFrame(t *testing.T) {
	t.Parallel()
	srv, _ := newPackageTestServer(t)
	token := packageBrowserToken(t, srv)
	raw := bytes.Repeat([]byte("F"), (1<<20)+1)
	socket := openPackageSocket(t, srv, token, token, "frame-zip", raw)
	require.Equal(t, "ready", socket.begin(t, "frame").Type)
	socket.send(t, raw)
	// Read the rejection before another write can race the server closing the socket.
	reply := socket.read(t)
	require.Equal(t, "error", reply.Type)
	require.Equal(t, "validation", reply.Code)
}

func TestBrowserPackageSocketRejectsChangedBytes(t *testing.T) {
	t.Parallel()
	srv, _ := newPackageTestServer(t)
	token := packageBrowserToken(t, srv)
	socket := openPackageSocket(t, srv, token, token, "changed-zip", []byte("expected zip"))
	require.Equal(t, "ready", socket.begin(t, "changed").Type)
	socket.send(t, []byte("altered  zip"))
	reply := socket.end(t, "changed")
	require.Equal(t, "error", reply.Type)
	require.Equal(t, "mailbox_conflict", reply.Code)
}

func TestBrowserPackageSocketAbandonsIncompleteUpload(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"cancel", "disconnect"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The bubble's in-memory network lets synctest.Wait observe the
				// handler finishing its cleanup.
				ts, _ := newBubbleTestServer(t, nil)
				srv := &testServer{ts: ts}
				token := packageBrowserToken(t, srv)
				headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: token}
				raw := []byte("synthetic ZIP payload")
				socket := openPackageSocket(t, srv, token, token, "incomplete-zip", raw)
				require.Equal(t, "ready", socket.begin(t, "incomplete").Type)
				socket.send(t, raw)
				if outcome == "cancel" {
					reply := socket.exchange(t, map[string]string{"type": "cancel", "request_id": "incomplete"})
					require.Equal(t, "canceled", reply.Code)
				} else {
					require.NoError(t, socket.conn.CloseNow())
				}
				synctest.Wait()
				got := srv.call(t, http.MethodGet, "/api/v1/packages/containers/incomplete-zip", "", headers)
				require.Equal(t, http.StatusNotFound, got.Code, got.Body.String())
			})
		})
	}
}
