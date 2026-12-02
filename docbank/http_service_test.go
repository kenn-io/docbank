package docbank

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/pgtest"
)

type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (w deadlineRecorder) SetReadDeadline(time.Time) error { return nil }

func TestHTTPServiceUploadDecisionSQLite(t *testing.T) {
	t.Parallel()
	vault, err := New(t.Context(), Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	checkHTTPServiceUploadDecision(t, vault)
}

func TestHTTPServiceUploadDecisionPostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	catalog := PostgresCatalog{Schema: "documents", SchemaOwner: owner}
	root := filepath.Join(t.TempDir(), "vault")
	release := pgtest.ReserveSchemaInstall(t)
	_, err := InitializePostgres(t.Context(), ownerDB, catalog, root)
	release()
	require.NoError(t, err)
	runtime := pgstoretest.RuntimeConfig(t, ownerDB, catalog.schemaConfig())
	vault, err := OpenPostgres(t.Context(), Config{Root: root}, catalog, runtime)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	checkHTTPServiceUploadDecision(t, vault)
}

// checkHTTPServiceUploadDecision uploads three HTML documents through one
// service whose host refuses the first, cannot decide the second, and accepts
// the third while holding its own lock.
func checkHTTPServiceUploadDecision(t *testing.T, vault *Vault) {
	t.Helper()
	decision := "refuse"
	var held []string
	service, err := vault.NewHTTPService(HTTPServiceOptions{
		Capabilities: []HTTPCapability{HTTPRead, HTTPUpload},
		CommitUpload: func(_ context.Context, commit func() error) error {
			switch decision {
			case "refuse":
				return nil
			case "undecided":
				return errors.New("authorization database timed out")
			}
			held = append(held, "locked")
			err := commit()
			held = append(held, "unlocked")
			return err
		},
	})
	require.NoError(t, err)
	upload := func(name, content string) (*httptest.ResponseRecorder, string) {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="file"; filename="` + name + `"`},
			"Content-Type":        {"text/html"},
		})
		require.NoError(t, err)
		_, err = part.Write([]byte(content))
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		digest := sha256.Sum256([]byte(content))
		hash := hex.EncodeToString(digest[:])
		query := url.Values{"parent_path": {"/inbox"}, "name": {name}}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/uploads?"+query.Encode(), &body)
		request.Header.Set("Content-Type", writer.FormDataContentType())
		request.Header.Set("X-Docbank-Blob-Hash", hash)
		request.Header.Set("X-Docbank-Blob-Size", strconv.Itoa(len(content)))
		response := httptest.NewRecorder()
		service.ServeHTTP(deadlineRecorder{response}, request)
		return response, hash
	}
	requireNothingStored := func(name, hash string) {
		_, err := vault.Stat(t.Context(), "/inbox/"+name)
		require.ErrorIs(t, err, ErrNotFound)
		// Reads go through the catalog, which never recorded these bytes, so
		// only the files on disk show whether they were removed.
		loose, err := vault.blobs.ListDetailed(t.Context())
		require.NoError(t, err)
		require.NotContains(t, loose, hash, "bytes of an upload that did not commit must be removed")
	}
	problemCode := func(response *httptest.ResponseRecorder) string {
		var problem struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &problem), response.Body.String())
		return problem.Code
	}

	refused, refusedHash := upload("refused.html", "<script>refused()</script>")
	require.Equal(t, http.StatusForbidden, refused.Code, refused.Body.String())
	assert.Equal(t, "upload_refused", problemCode(refused))
	requireNothingStored("refused.html", refusedHash)

	decision = "undecided"
	undecided, undecidedHash := upload("undecided.html", "<script>undecided()</script>")
	require.Equal(t, http.StatusServiceUnavailable, undecided.Code, undecided.Body.String())
	assert.Equal(t, "upload_undecided", problemCode(undecided))
	assert.NotContains(t, undecided.Body.String(), "timed out", "the host's reason stays with the host")
	requireNothingStored("undecided.html", undecidedHash)

	decision = "accept"
	const page = "<script>accepted()</script>"
	accepted, acceptedHash := upload("accepted.html", page)
	require.Equal(t, http.StatusCreated, accepted.Code, accepted.Body.String())
	assert.Equal(t, []string{"locked", "unlocked"}, held)
	node, err := vault.Stat(t.Context(), "/inbox/accepted.html")
	require.NoError(t, err)
	loose, err := vault.blobs.ListDetailed(t.Context())
	require.NoError(t, err)
	require.Contains(t, loose, acceptedHash, "the listing must be able to see an upload's bytes")

	// A browser must download the stored page, never render or sniff it.
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/nodes/"+strconv.FormatInt(node.ID, 10)+"/content", nil)
	content := httptest.NewRecorder()
	service.ServeHTTP(content, request)
	require.Equal(t, http.StatusOK, content.Code, content.Body.String())
	assert.Equal(t, page, content.Body.String())
	assert.Equal(t, acceptedHash, content.Header().Get("X-Docbank-Blob-Hash"))
	assert.Equal(t, "attachment", content.Header().Get("Content-Disposition"))
	assert.Equal(t, "nosniff", content.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "default-src 'none'; sandbox", content.Header().Get("Content-Security-Policy"))
}
