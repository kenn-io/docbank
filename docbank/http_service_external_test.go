package docbank_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	docbank "go.kenn.io/docbank/docbank"
)

func newHTTPServiceVault(t *testing.T) *docbank.Vault {
	t.Helper()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	return vault
}

func serveVault(t *testing.T, service *docbank.HTTPService, method, target string, body *bytes.Buffer, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	if body == nil {
		body = &bytes.Buffer{}
	}
	request := httptest.NewRequestWithContext(t.Context(), method, target, body)
	maps.Copy(request.Header, header)
	response := httptest.NewRecorder()
	service.ServeHTTP(response, request)
	return response
}

func uploadToVault(t *testing.T, service *docbank.HTTPService, name, content string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", name)
	require.NoError(t, err)
	_, err = part.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	digest := sha256.Sum256([]byte(content))
	query := url.Values{"parent_path": {"/inbox"}, "name": {name}}
	return serveVault(t, service, http.MethodPost, "/api/v1/uploads?"+query.Encode(), &body, http.Header{
		"Content-Type":        {writer.FormDataContentType()},
		"X-Docbank-Blob-Hash": {hex.EncodeToString(digest[:])},
		"X-Docbank-Blob-Size": {strconv.Itoa(len(content))},
	})
}

type vaultNode struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

func TestHTTPServiceStoresAnUploadAndServesItBack(t *testing.T) {
	t.Parallel()
	vault := newHTTPServiceVault(t)
	service, err := vault.NewHTTPService(docbank.HTTPServiceOptions{
		Capabilities: []docbank.HTTPCapability{docbank.HTTPRead, docbank.HTTPUpload},
	})
	require.NoError(t, err)

	uploaded := uploadToVault(t, service, "note.txt", "hello vault")
	require.Equal(t, http.StatusCreated, uploaded.Code, uploaded.Body.String())

	resolved := serveVault(t, service, http.MethodGet, "/api/v1/path?path=/inbox/note.txt", nil, nil)
	require.Equal(t, http.StatusOK, resolved.Code, resolved.Body.String())
	var node vaultNode
	require.NoError(t, json.Unmarshal(resolved.Body.Bytes(), &node))
	assert.Equal(t, "note.txt", node.Name)
	assert.Equal(t, int64(len("hello vault")), node.Size)

	content := serveVault(t, service, http.MethodGet, "/api/v1/nodes/"+strconv.FormatInt(node.ID, 10)+"/content", nil, nil)
	require.Equal(t, http.StatusOK, content.Code, content.Body.String())
	assert.Equal(t, "hello vault", content.Body.String())

	assert.Equal(t, []docbank.HTTPRoute{
		{Method: "GET", Path: "/api/v1/content-references", Capability: docbank.HTTPRead},
		{Method: "GET", Path: "/api/v1/documents", Capability: docbank.HTTPRead},
		{Method: "POST", Path: "/api/v1/documents/resolve", Capability: docbank.HTTPRead},
		{Method: "GET", Path: "/api/v1/nodes/{id}", Capability: docbank.HTTPRead},
		{Method: "GET", Path: "/api/v1/nodes/{id}/children", Capability: docbank.HTTPRead},
		{Method: "GET", Path: "/api/v1/nodes/{id}/content", Capability: docbank.HTTPRead},
		{Method: "POST", Path: "/api/v1/nodes/{id}/verify", Capability: docbank.HTTPRead},
		{Method: "GET", Path: "/api/v1/nodes/{id}/versions", Capability: docbank.HTTPRead},
		{Method: "GET", Path: "/api/v1/path", Capability: docbank.HTTPRead},
		{Method: "GET", Path: "/api/v1/search", Capability: docbank.HTTPRead},
		{Method: "GET", Path: "/api/v1/search/text-coverage", Capability: docbank.HTTPRead},
		{Method: "POST", Path: "/api/v1/uploads", Capability: docbank.HTTPUpload},
		{Method: "GET", Path: "/api/v1/versions/{version_id}", Capability: docbank.HTTPRead},
		{Method: "GET", Path: "/api/v1/versions/{version_id}/content", Capability: docbank.HTTPRead},
	}, service.Routes())
}

func TestHTTPServiceServesOnlyItsCapabilities(t *testing.T) {
	t.Parallel()
	vault := newHTTPServiceVault(t)
	_, err := vault.Put(t.Context(), "/inbox/kept.txt", strings.NewReader("kept"), docbank.PutOptions{})
	require.NoError(t, err)

	readOnly, err := vault.NewHTTPService(docbank.HTTPServiceOptions{
		Capabilities: []docbank.HTTPCapability{docbank.HTTPRead},
	})
	require.NoError(t, err)
	refused := uploadToVault(t, readOnly, "blocked.txt", "blocked")
	assert.Equal(t, http.StatusNotFound, refused.Code, refused.Body.String())
	_, err = vault.Stat(t.Context(), "/inbox/blocked.txt")
	require.ErrorIs(t, err, docbank.ErrNotFound)
	assert.Equal(t, http.StatusOK,
		serveVault(t, readOnly, http.MethodGet, "/api/v1/path?path=/inbox/kept.txt", nil, nil).Code)

	uploadOnly, err := vault.NewHTTPService(docbank.HTTPServiceOptions{
		Capabilities: []docbank.HTTPCapability{docbank.HTTPUpload},
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound,
		serveVault(t, uploadOnly, http.MethodGet, "/api/v1/path?path=/inbox/kept.txt", nil, nil).Code)

	// The daemon's own routes are never part of the service.
	for _, target := range []string{"/api/v1/info", "/api/v1/backup/snapshots", "/health", "/openapi.json"} {
		assert.Equal(t, http.StatusNotFound,
			serveVault(t, readOnly, http.MethodGet, target, nil, nil).Code, target)
	}

	_, err = vault.NewHTTPService(docbank.HTTPServiceOptions{})
	require.Error(t, err)
	_, err = vault.NewHTTPService(docbank.HTTPServiceOptions{Capabilities: []docbank.HTTPCapability{"admin"}})
	require.Error(t, err)
}

func TestHTTPServiceAsksTheHostBeforeAnUploadCommits(t *testing.T) {
	t.Parallel()
	vault := newHTTPServiceVault(t)
	allow := false
	var held []string
	service, err := vault.NewHTTPService(docbank.HTTPServiceOptions{
		Capabilities: []docbank.HTTPCapability{docbank.HTTPRead, docbank.HTTPUpload},
		CommitUpload: func(_ context.Context, commit func() error) error {
			if !allow {
				return errors.New("access was withdrawn")
			}
			held = append(held, "locked")
			err := commit()
			held = append(held, "unlocked")
			return err
		},
	})
	require.NoError(t, err)

	refused := uploadToVault(t, service, "late.txt", "arrived after withdrawal")
	require.Equal(t, http.StatusForbidden, refused.Code, refused.Body.String())
	var problem struct {
		Code   string `json:"code"`
		Detail string `json:"detail"`
	}
	require.NoError(t, json.Unmarshal(refused.Body.Bytes(), &problem))
	assert.Equal(t, "upload_refused", problem.Code)
	assert.NotContains(t, refused.Body.String(), "withdrawn", "the host's reason stays with the host")
	_, err = vault.Stat(t.Context(), "/inbox/late.txt")
	require.ErrorIs(t, err, docbank.ErrNotFound)

	allow = true
	accepted := uploadToVault(t, service, "late.txt", "arrived after withdrawal")
	require.Equal(t, http.StatusCreated, accepted.Code, accepted.Body.String())
	assert.Equal(t, []string{"locked", "unlocked"}, held)
	node, err := vault.Stat(t.Context(), "/inbox/late.txt")
	require.NoError(t, err)
	assert.Equal(t, int64(len("arrived after withdrawal")), node.Size)
}

func TestHTTPServiceIsUnavailableAfterItsVaultCloses(t *testing.T) {
	t.Parallel()
	vault, err := docbank.New(t.Context(), docbank.Config{Root: t.TempDir()})
	require.NoError(t, err)
	service, err := vault.NewHTTPService(docbank.HTTPServiceOptions{
		Capabilities: []docbank.HTTPCapability{docbank.HTTPRead},
	})
	require.NoError(t, err)
	require.NoError(t, vault.Close())

	response := serveVault(t, service, http.MethodGet, "/api/v1/path?path=/", nil, nil)
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
}
