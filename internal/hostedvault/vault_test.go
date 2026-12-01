package hostedvault_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	docbank "go.kenn.io/docbank/docbank"
)

// A caller of the daemon adds a file to a vault the service holds and finds
// it there, using Docbank's own upload and browse requests.
func TestForwarderAddsAndFindsAFileInAServedVault(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	served, err := vault.NewHTTPService(docbank.HTTPServiceOptions{
		Capabilities: []docbank.HTTPCapability{docbank.HTTPRead, docbank.HTTPUpload},
	})
	require.NoError(t, err)

	service := newHostingService(t)
	service.approved = true
	// The service admits a request as before, then hands it to the vault.
	mount := "/documents/" + service.vault.ID.String()
	admit := service.server.Config.Handler
	service.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, mount+"/api/v1/") {
			admit.ServeHTTP(w, r)
			return
		}
		service.mu.Lock()
		admitted := false
		for _, open := range service.opens {
			admitted = admitted || r.Header.Get("Authorization") == "Bearer "+open.credential
		}
		service.mu.Unlock()
		if !admitted {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.StripPrefix(mount, served).ServeHTTP(w, r)
	})
	forwarder := service.forwarder(t)

	const content = "hello vault"
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "note.txt")
	require.NoError(t, err)
	_, err = part.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	digest := sha256.Sum256([]byte(content))
	query := url.Values{"parent_path": {"/inbox"}, "name": {"note.txt"}}
	upload := httptest.NewRequestWithContext(t.Context(), http.MethodPost, service.path("/api/v1/uploads?"+query.Encode()), &body)
	upload.Header.Set("Content-Type", writer.FormDataContentType())
	upload.Header.Set("X-Docbank-Blob-Hash", hex.EncodeToString(digest[:]))
	upload.Header.Set("X-Docbank-Blob-Size", strconv.Itoa(len(content)))
	added := httptest.NewRecorder()
	forwarder.ServeHTTP(added, upload)
	require.Equal(t, http.StatusCreated, added.Code, added.Body.String())

	found := serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/inbox/note.txt"), "")
	require.Equal(t, http.StatusOK, found.Code, found.Body.String())
	require.Contains(t, found.Body.String(), `"note.txt"`)
	missing := serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/inbox/other.txt"), "")
	require.Equal(t, http.StatusNotFound, missing.Code, "the vault's own answers pass through")
}
