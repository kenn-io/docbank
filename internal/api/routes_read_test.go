// internal/api/routes_read_test.go
package api_test

import (
	"crypto/md5" //nolint:gosec // Test coverage for explicitly auxiliary interoperability metadata.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/blobtest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func TestStatByIDAndPath(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	d, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)

	resp, body := get(t, ts, fmt.Sprintf("/api/v1/nodes/%d", d.ID), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var n api.Node
	require.NoError(t, json.Unmarshal([]byte(body), &n))
	assert.Equal(t, d.ID, n.ID)
	assert.Empty(t, n.BlobHash)
	assert.Equal(t, "/docs", n.Path)
	assert.Equal(t, fmt.Sprintf("%q", strconv.FormatInt(d.Revision, 10)), resp.Header.Get("ETag"))

	resp, body = get(t, ts, "/api/v1/path?path=%2Fdocs", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal([]byte(body), &n))
	assert.Equal(t, d.ID, n.ID)

	// Root stats fine; relative and missing paths are rejected.
	resp, _ = get(t, ts, "/api/v1/path?path=%2F", nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp, body = get(t, ts, "/api/v1/path?path=docs", nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"validation"`)
	resp, body = get(t, ts, "/api/v1/path?path=%2Fnope", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Contains(t, body, `"code":"not_found"`)
}

func TestStatAndContentVersionDetailExposeActiveSourceMetadata(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	node, err := s.CreateFile(t.Context(), s.RootID(), "report.pdf", testHash("metadata"), 9, "application/pdf")
	require.NoError(t, err)
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{
			{Key: "email.bcc", Namespace: "email", Sensitive: true, SourceField: "Bcc",
				Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("Hidden recipient")}},
			{Key: "title", Namespace: "pdf.info", SourceField: "Title",
				Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("Synthetic report")}},
		}})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(t.Context(), node.BlobHash, testHash("extractor"), canonical)
	require.NoError(t, err)

	paths := []string{fmt.Sprintf("/api/v1/nodes/%d", node.ID), "/api/v1/versions/" + node.CurrentVersionID}
	for _, path := range paths {
		resp, body := get(t, ts, path, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Contains(t, body, `"source_metadata"`)
		assert.Contains(t, body, "Synthetic report")
		assert.Contains(t, body, "Hidden recipient")
		assert.Contains(t, body, `"filename":"report.pdf"`)
	}

	resp, body := do(t, ts, http.MethodPost, "/api/daemon/web-session", nil, nil)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var issued struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &issued))
	require.NotEmpty(t, issued.Token)
	webHeaders := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issued.Token}
	resp, body = get(t, ts, paths[0], webHeaders)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Contains(t, body, "Synthetic report")
	assert.NotContains(t, body, "Hidden recipient")
	assert.NotContains(t, body, `"sensitive":true`)
}

func TestStatTrashedNodeHasNoLivePath(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	node, err := s.Mkdir(ctx, s.RootID(), "archived")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, node.ID, node.Revision)
	require.NoError(t, err)

	resp, body := get(t, ts, fmt.Sprintf("/api/v1/nodes/%d", node.ID), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var got api.Node
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	assert.Equal(t, node.ID, got.ID)
	assert.NotEmpty(t, got.TrashedAt)
	assert.Empty(t, got.Path)
}

func TestChildrenPagination(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	for i := range 5 {
		_, err := s.Mkdir(ctx, s.RootID(), fmt.Sprintf("d%d", i))
		require.NoError(t, err)
	}
	resp, body := get(t, ts, fmt.Sprintf("/api/v1/nodes/%d/children?limit=2&offset=4", s.RootID()), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var page struct {
		Directory api.Node   `json:"directory"`
		Items     []api.Node `json:"items"`
		Total     int        `json:"total"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &page))
	assert.Equal(t, 5, page.Total)
	assert.Len(t, page.Items, 1) // offset 4 of 5
	assert.Equal(t, s.RootID(), page.Directory.ID)
	assert.Equal(t, "/", page.Directory.Path)

	// The order applies to the whole directory before the limit does.
	createFileWithContent(t, ts, s, "/a.txt", "a")
	createFileWithContent(t, ts, s, "/z.txt", "the largest")
	resp, body = get(t, ts, fmt.Sprintf("/api/v1/nodes/%d/children?limit=1&offset=5&sort=size&direction=desc", s.RootID()), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &page))
	require.Len(t, page.Items, 1)
	assert.Equal(t, "z.txt", page.Items[0].Name)
	resp, body = get(t, ts, fmt.Sprintf("/api/v1/nodes/%d/children?sort=owner", s.RootID()), nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
}

func TestChildrenRefreshReturnsCurrentDirectoryAuthority(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	dir, err := s.Mkdir(ctx, s.RootID(), "old")
	require.NoError(t, err)
	_, err = s.Mkdir(ctx, dir.ID, "child")
	require.NoError(t, err)

	_, _, err = s.Move(ctx, dir.ID, s.RootID(), "current", corestore.UnconditionalRev)
	require.NoError(t, err)
	resp, body := get(t, ts,
		fmt.Sprintf("/api/v1/nodes/%d/children?limit=10&offset=0", dir.ID), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var page api.NodePage
	require.NoError(t, json.Unmarshal([]byte(body), &page))
	assert.Equal(t, dir.ID, page.Directory.ID)
	assert.Equal(t, "/current", page.Directory.Path)
	require.Len(t, page.Items, 1)

	current, err := s.NodeByID(ctx, dir.ID)
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, dir.ID, current.Revision)
	require.NoError(t, err)
	resp, body = get(t, ts,
		fmt.Sprintf("/api/v1/nodes/%d/children?limit=10&offset=0", dir.ID), nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"not_found"`)
}

func TestContentStreamsBlob(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	// Write a real blob through the test server's blob dir, then link it.
	n := createFileWithContent(t, ts, s, "/hello.txt", "hello world")
	resp, body := get(t, ts, fmt.Sprintf("/api/v1/nodes/%d/content", n.ID), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "hello world", body)
	assert.Contains(t, resp.Header.Get("Content-Type"), "text/plain")
	assert.Equal(t, n.BlobHash, resp.Header.Get(api.BlobHashHeader))
	assert.Equal(t, n.CurrentVersionID, resp.Header.Get(api.ContentVersionHeader))
	assert.Equal(t, strconv.FormatInt(n.Size, 10), resp.Header.Get(api.BlobSizeHeader))
	assert.Empty(t, resp.Header.Get("Content-Length"), "fixed length would suppress the digest trailer on HTTP/1.1")
	sum := sha256.Sum256([]byte("hello world"))
	assert.Equal(t, "sha-256=:"+base64.StdEncoding.EncodeToString(sum[:])+":",
		resp.Trailer.Get("Content-Digest"))
}

func TestContentDigestRequiresVerifiedBytes(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	n := createFileWithContent(t, ts, s, "/content.txt", "original bytes")
	paths := []string{
		fmt.Sprintf("/api/v1/nodes/%d/content", n.ID),
		"/api/v1/versions/" + n.CurrentVersionID + "/content",
	}
	for _, path := range paths {
		resp, body := get(t, ts, path, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "original bytes", body)
		require.NotEmpty(t, resp.Trailer.Get("Content-Digest"))
	}

	// A same-length edit reaches the streaming verifier rather than failing
	// the size check when the blob is opened.
	corrupt := []byte("modified bytes")
	require.Len(t, corrupt, int(n.Size))
	require.NoError(t, os.WriteFile(filepath.Join(s.BlobsDir,
		n.BlobHash[:2], n.BlobHash), corrupt, 0o600))
	for _, path := range paths {
		resp, body := get(t, ts, path, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, string(corrupt), body)
		require.Empty(t, resp.Trailer.Get("Content-Digest"))
	}
}

func TestFileNodeExposesBlobIdentity(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	n := createFileWithChecksum(t, s, "identity.txt", "identity")
	resp, body := get(t, ts, fmt.Sprintf("/api/v1/nodes/%d", n.ID), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got api.Node
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	assert.Equal(t, n.BlobHash, got.BlobHash)
	md5sum := md5.Sum([]byte("identity")) //nolint:gosec // Explicit auxiliary MD5 assertion.
	assert.Equal(t, hex.EncodeToString(md5sum[:]), got.MD5)
	assert.Equal(t, n.Size, got.Size)
	assert.Equal(t, n.CurrentVersionID, got.CurrentVersionID)
}

func TestContentVersionListMetadataAndPackedBytes(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	n := createFileWithChecksum(t, s, "versioned.txt", "stable version bytes")
	require.NotEmpty(t, n.CurrentVersionID)

	resp, body := get(t, ts,
		fmt.Sprintf("/api/v1/nodes/%d/versions?limit=1&offset=0", n.ID), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var page api.ContentVersionPage
	require.NoError(t, json.Unmarshal([]byte(body), &page))
	assert.Equal(t, 1, page.Total)
	assert.Equal(t, 1, page.Limit)
	require.Len(t, page.Items, 1)
	version := page.Items[0]
	assert.Equal(t, n.CurrentVersionID, version.ID)
	assert.Equal(t, n.ID, version.NodeID)
	assert.Equal(t, n.BlobHash, version.BlobHash)
	md5sum := md5.Sum([]byte("stable version bytes")) //nolint:gosec // Explicit auxiliary MD5 assertion.
	assert.Equal(t, hex.EncodeToString(md5sum[:]), version.MD5)
	assert.Equal(t, "content_create", version.TransitionKind)
	assert.Equal(t, int64(1), version.NodeRevision)

	resp, body = get(t, ts, "/api/v1/versions/"+version.ID, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var byID api.ContentVersion
	require.NoError(t, json.Unmarshal([]byte(body), &byID))
	assert.Equal(t, version, byID)

	packed, err := s.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, packed.BlobsPacked)
	resp, body = get(t, ts, "/api/v1/versions/"+version.ID+"/content", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, "stable version bytes", body)
	assert.Equal(t, version.ID, resp.Header.Get(api.ContentVersionHeader))
	assert.Equal(t, version.BlobHash, resp.Header.Get(api.BlobHashHeader))
	assert.NotEmpty(t, resp.Trailer.Get("Content-Digest"))

	resp, body = get(t, ts, "/api/v1/nodes/"+strconv.FormatInt(s.RootID(), 10)+"/versions", nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"not_file"`)
}

func TestContentVersionByteRanges(t *testing.T) {
	t.Parallel()
	for _, storage := range []string{"raw", "zstd", "packed"} {
		t.Run(storage, func(t *testing.T) {
			for _, content := range []string{strings.Repeat("raw original bytes", 512), ""} {
				t.Run(strconv.Itoa(len(content)), func(t *testing.T) {
					var writer *blob.Store
					ts, s := newTestServer(t, func(d *api.Deps) {
						if storage == "zstd" {
							var err error
							writer, err = blob.NewWithOptions(store.NewPackCatalog(d.Store), filepath.Join(d.VaultRoot, "blobs"), blob.ManagedOptions())
							require.NoError(t, err)
							t.Cleanup(func() { require.NoError(t, writer.Close()) })
							d.Blobs = writer
						}
					})
					if writer != nil {
						s.Blobs = writer
					}
					n := createFileWithChecksum(t, s, "range.txt", content)
					if storage == "zstd" && len(content) > 0 {
						hash, err := packstore.ParseHash(n.BlobHash)
						require.NoError(t, err)
						locations, err := s.ResolveBlobLocations(t.Context(), hash)
						require.NoError(t, err)
						require.Len(t, locations.Candidates, 1)
						require.NotNil(t, locations.Candidates[0].Loose)
						require.Equal(t, packstore.LooseEncodingZstd, locations.Candidates[0].Loose.Encoding)
					}
					path := "/api/v1/versions/" + n.CurrentVersionID + "/content"
					if storage == "packed" {
						result, err := s.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
						require.NoError(t, err)
						if len(content) > 0 {
							require.Equal(t, 1, result.BlobsPacked)
						}
					}
					if len(content) > 0 {
						resp, body := get(t, ts, path, map[string]string{"Range": "bytes=3-8"})
						require.Equal(t, http.StatusPartialContent, resp.StatusCode, body)
						require.Equal(t, content[3:9], body)
						require.Equal(t, fmt.Sprintf("bytes 3-8/%d", len(content)), resp.Header.Get("Content-Range"))
						require.Equal(t, n.CurrentVersionID, resp.Header.Get(api.ContentVersionHeader))
						require.Equal(t, n.BlobHash, resp.Header.Get(api.BlobHashHeader))
						require.Equal(t, strconv.Itoa(len(content)), resp.Header.Get(api.BlobSizeHeader))
						digest := sha256.Sum256([]byte(content[3:9]))
						require.Equal(t, "sha-256=:"+base64.StdEncoding.EncodeToString(digest[:])+":", resp.Trailer.Get("Content-Digest"))
					}
					resp, body := get(t, ts, path, map[string]string{"Range": fmt.Sprintf("bytes=%d-", len(content))})
					require.Equal(t, http.StatusRequestedRangeNotSatisfiable, resp.StatusCode, body)
					require.Contains(t, body, `"code":"invalid_content_range"`)
					resp, body = get(t, ts, path, nil)
					require.Equal(t, http.StatusOK, resp.StatusCode, body)
					require.Equal(t, content, body)
				})
			}
		})
	}
}

// A store that cannot be reached is not damaged content, so no read route may
// answer with an internal error.
func TestContentReadsReportDisconnectedStore(t *testing.T) {
	t.Parallel()
	dir, namespaces := t.TempDir(), t.TempDir()
	var secondary corestore.BlobStore
	var bindings map[string]config.StoreBindingConfig
	var blobs *blob.Store
	withSecondary := func(d *api.Deps) {
		if bindings == nil {
			var secondaries []corestore.BlobStore
			secondaries, bindings = blobtest.Secondaries(t, d.Store, namespaces,
				blob.EnsureFilesystemNamespace, blob.NewFilesystemBackend, "archive")
			secondary = secondaries[0]
		}
		registry := blob.NewRegistry(t.Context(), d.Store.VaultID(), bindings, []blob.StoreSpec{{
			ID: secondary.ID, Kind: secondary.Kind, Role: secondary.Role, Lifecycle: secondary.Lifecycle,
			Binding: secondary.Binding, OwnershipEpoch: secondary.OwnershipEpoch,
		}})
		opened, err := blob.NewWithOptions(store.NewPackCatalog(d.Store),
			filepath.Join(d.VaultRoot, "blobs"), blob.Options{Registry: registry})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, opened.Close()) })
		blobs, d.Blobs = opened, opened
	}
	ts, s := newTestServerAt(t, dir, withSecondary)
	node := createFileWithContent(t, ts, s, "/remote.txt", "remote content")
	plan, err := s.PlanPlacement(t.Context(), store.PlacementRequest{
		TargetNodeID: node.ID, SourceStoreID: s.PrimaryBlobStoreID(),
		DestinationStoreID: secondary.ID, RetireSource: true,
	})
	require.NoError(t, err)
	planJSON, err := json.Marshal(plan)
	require.NoError(t, err)
	requestJSON, err := json.Marshal(plan.Request)
	require.NoError(t, err)
	operation, err := s.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: "place", RequestDigest: plan.Digest, RequestJSON: string(requestJSON),
		PlanJSON: string(planJSON), TotalObjects: int64(len(plan.Hashes)),
	})
	require.NoError(t, err)
	require.NoError(t, (blob.PlacementRunner{Metadata: s.Store, Blobs: blobs}).Run(t.Context(), operation.ID))
	require.NoError(t, os.Rename(filepath.Join(namespaces, "archive"), filepath.Join(namespaces, "away")))
	// A daemon that starts without the drive cannot open the store at all.
	ts, _ = newTestServerAt(t, dir, withSecondary)

	content := fmt.Sprintf("/api/v1/nodes/%d/content", node.ID)
	for name, read := range map[string]func() (*http.Response, string){
		"content": func() (*http.Response, string) { return get(t, ts, content, nil) },
		"byte range": func() (*http.Response, string) {
			return get(t, ts, content, map[string]string{"Range": "bytes=0-1"})
		},
		"verify": func() (*http.Response, string) {
			return do(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/nodes/%d/verify", node.ID),
				map[string]string{"If-Match": fmt.Sprintf("%q", strconv.FormatInt(node.Revision, 10))}, nil)
		},
	} {
		resp, body := read()
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "%s: %s", name, body)
		assert.Contains(t, body, `"code":"store_unavailable"`, name)
	}
}

// A file that is really gone or damaged names the check to run next.
func TestContentReadsSayToVerifyDamagedFiles(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	for _, tc := range []struct {
		code   string
		damage func(string) error
	}{
		{"content_missing", os.Remove},
		{"content_corrupt", func(path string) error { return os.Truncate(path, 1) }},
	} {
		node := createFileWithContent(t, ts, s, "/"+tc.code+".txt", "synthetic "+tc.code)
		path := filepath.Join(s.BlobsDir, node.BlobHash[:2], node.BlobHash)
		require.NoError(t, os.Chmod(path, 0o600))
		require.NoError(t, tc.damage(path))
		_, body := get(t, ts, fmt.Sprintf("/api/v1/nodes/%d/content", node.ID), nil)
		assert.Contains(t, body, `"code":"`+tc.code+`"`)
		assert.Contains(t, body, "docbank vault verify")
	}
}

func createFileWithChecksum(t *testing.T, s *testStore, name, content string) corestore.Node {
	t.Helper()
	receipt, err := s.Blobs.WriteDetailedContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)
	encoding, err := receipt.EncodingName()
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), name, receipt.Hash, receipt.Size,
		"text/plain", corestore.BlobPhysical{
			Encoding: encoding, StoredBytes: receipt.StoredSize,
			PackEligible: receipt.PackEligible, Created: receipt.Created, MD5: receipt.MD5,
		})
	require.NoError(t, err)
	return node
}

func TestContentReferenceLookupIsLogicalPaginatedAndRepresentationNeutral(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	wantedHash, wantedSize, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("shared content"))
	require.NoError(t, err)
	replacementHash, replacementSize, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("replacement"))
	require.NoError(t, err)

	historical, err := s.CreateFile(
		ctx, s.RootID(), "historical.txt", wantedHash, wantedSize, "text/plain",
	)
	require.NoError(t, err)
	historicalVersion := historical.CurrentVersionID
	historical, _, err = s.ReplaceContent(ctx, historical.ID, historical.Revision,
		replacementHash, replacementSize, "text/plain")
	require.NoError(t, err)
	current, err := s.CreateFile(ctx, s.RootID(), "current.txt", wantedHash, wantedSize, "text/plain")
	require.NoError(t, err)
	trashed, err := s.CreateFile(ctx, s.RootID(), "trashed.txt", wantedHash, wantedSize, "text/plain")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, trashed.ID, trashed.Revision)
	require.NoError(t, err)

	// The query flag must reach the store; an omitted size must stay unset.
	filteredURL := "/api/v1/content-references?sha256=" + wantedHash + "&live_current=true"
	filteredResp, filteredBody := get(t, ts, filteredURL, nil)
	require.Equal(t, http.StatusOK, filteredResp.StatusCode, filteredBody)
	var filtered api.ContentReferencePage
	require.NoError(t, json.Unmarshal([]byte(filteredBody), &filtered))
	require.Equal(t, 1, filtered.Total)
	require.Len(t, filtered.Items, 1)
	require.Equal(t, current.ID, filtered.Items[0].Node.ID)
	response, emptyBody := get(t, ts, filteredURL+"&size=0", nil)
	require.Equal(t, http.StatusOK, response.StatusCode, emptyBody)
	var empty api.ContentReferencePage
	require.NoError(t, json.Unmarshal([]byte(emptyBody), &empty))
	require.Zero(t, empty.Total)
	require.Empty(t, empty.Items)
	response, invalidBody := get(t, ts, filteredURL+"&size=-1", nil)
	require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, invalidBody)

	lookup := "/api/v1/content-references?sha256=" + wantedHash + "&limit=10&offset=0"
	resp, body := get(t, ts, lookup, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var loose api.ContentReferencePage
	require.NoError(t, json.Unmarshal([]byte(body), &loose))
	assert.Equal(t, 3, loose.Total)
	require.Len(t, loose.Items, 3)
	assert.Equal(t, current.ID, loose.Items[0].Node.ID)
	assert.True(t, loose.Items[0].IsCurrent)
	assert.Equal(t, "/current.txt", loose.Items[0].Path)
	assert.Equal(t, historical.ID, loose.Items[1].Node.ID)
	assert.Equal(t, historicalVersion, loose.Items[1].Version.ID)
	assert.False(t, loose.Items[1].IsCurrent)
	assert.Equal(t, replacementHash, loose.Items[1].Node.BlobHash)
	assert.Equal(t, trashed.ID, loose.Items[2].Node.ID)
	assert.NotEmpty(t, loose.Items[2].Node.TrashedAt)
	assert.Empty(t, loose.Items[2].Path)

	resp, body = get(t, ts,
		"/api/v1/content-references?sha256="+wantedHash+"&limit=1&offset=1", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var page api.ContentReferencePage
	require.NoError(t, json.Unmarshal([]byte(body), &page))
	assert.Equal(t, 3, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, historicalVersion, page.Items[0].Version.ID)

	packed, err := s.Blobs.Maintainer().Pack(ctx, packstore.PackOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, packed.BlobsPacked)
	resp, body = get(t, ts, lookup, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var afterPack api.ContentReferencePage
	require.NoError(t, json.Unmarshal([]byte(body), &afterPack))
	assert.Equal(t, loose, afterPack, "physical representation cannot change logical lookup")

	resp, body = get(t, ts, "/api/v1/content-references?sha256=ABC", nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"validation"`)
}

func TestVerifyNodeContentBindsRevisionAndReadsStoredBytes(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	n := createFileWithContent(t, ts, s, "/evidence.txt", "evidence")
	_, etag := etagOf(t, ts, n.ID)
	path := fmt.Sprintf("/api/v1/nodes/%d/verify", n.ID)

	resp, body := do(t, ts, http.MethodPost, path, map[string]string{"If-Match": etag}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.ContentVerification
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, n.ID, report.NodeID)
	assert.Equal(t, n.CurrentVersionID, report.VersionID)
	assert.Equal(t, n.Revision, report.Revision)
	assert.Equal(t, n.BlobHash, report.BlobHash)
	assert.Equal(t, n.BlobHash, report.ComputedHash)
	assert.Equal(t, n.Size, report.Size)
	assert.Equal(t, n.Size, report.ComputedSize)
	assert.True(t, report.Verified)
	assert.Empty(t, report.Problem)

	resp, body = do(t, ts, http.MethodPost, path, nil, nil)
	assert.Equal(t, http.StatusPreconditionRequired, resp.StatusCode)
	assert.Contains(t, body, `"code":"precondition_required"`)
	resp, body = do(t, ts, http.MethodPost, path,
		map[string]string{"If-Match": `"999"`}, nil)
	assert.Equal(t, http.StatusPreconditionFailed, resp.StatusCode)
	assert.Contains(t, body, `"code":"stale_revision"`)

	corrupt := []byte("damaged!")
	require.Len(t, corrupt, int(n.Size))
	require.NoError(t, os.WriteFile(filepath.Join(s.BlobsDir, n.BlobHash[:2], n.BlobHash), corrupt, 0o600))
	resp, body = do(t, ts, http.MethodPost, path, map[string]string{"If-Match": etag}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	report = api.ContentVerification{}
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.False(t, report.Verified)
	assert.Equal(t, "corrupt", report.Problem)
	assert.NotEqual(t, report.BlobHash, report.ComputedHash)
	assert.Equal(t, report.Size, report.ComputedSize)

	require.NoError(t, s.Blobs.Remove(n.BlobHash))
	resp, body = do(t, ts, http.MethodPost, path, map[string]string{"If-Match": etag}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	report = api.ContentVerification{}
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.False(t, report.Verified)
	assert.Equal(t, "missing", report.Problem)
}

func TestVerifyNodeContentRejectsDirectory(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	d, err := s.Mkdir(t.Context(), s.RootID(), "directory")
	require.NoError(t, err)
	_, etag := etagOf(t, ts, d.ID)
	resp, body := do(t, ts, http.MethodPost,
		fmt.Sprintf("/api/v1/nodes/%d/verify", d.ID), map[string]string{"If-Match": etag}, nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"not_file"`)
}

func TestContentOnDirIs422(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	d, err := s.Mkdir(t.Context(), s.RootID(), "d")
	require.NoError(t, err)
	resp, body := get(t, ts, fmt.Sprintf("/api/v1/nodes/%d/content", d.ID), nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"not_file"`)
}

func TestSearch(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	var insuranceNodes []corestore.Node
	for i, name := range []string{"insurance-a.pdf", "insurance-b.pdf"} {
		node, err := s.CreateFile(t.Context(), s.RootID(), name, testHash(string(rune('x'+i))), 3, "application/pdf")
		require.NoError(t, err)
		insuranceNodes = append(insuranceNodes, node)
	}
	resp, body := get(t, ts, "/api/v1/search?q=insurance&limit=1", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var rep api.SearchReport
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	assert.Len(t, rep.Hits, 1)
	assert.Equal(t, 1, rep.Limit)
	assert.True(t, rep.Truncated)
	assert.Equal(t, "name", rep.Hits[0].Match)

	resp, body = get(t, ts, "/api/v1/search?q=insurance&limit=10&"+
		"modified_since=2000-01-01T00:00:00-05:00&modified_before=2100-01-01T00:00:00Z", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	require.Len(t, rep.Hits, 2)
	assert.Equal(t, "2000-01-01T05:00:00.000000000Z", rep.ModifiedSince)
	assert.Equal(t, "2100-01-01T00:00:00.000000000Z", rep.ModifiedBefore)
	resp, body = get(t, ts, "/api/v1/search?q=insurance&limit=10&"+
		"modified_since=2100-01-01T00:00:00Z&modified_before=2000-01-01T00:00:00Z", nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"validation"`)
	resp, body = get(t, ts, "/api/v1/search?limit=10&modified_since=2000-01-01T00:00:00Z", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	require.Len(t, rep.Hits, 2)
	for _, hit := range rep.Hits {
		assert.Equal(t, "filter", hit.Match)
	}
	for _, query := range []string{"", "&q=%20", "&mime_type=application%2Fpdf"} {
		resp, body = get(t, ts, "/api/v1/search?limit=10"+query, nil)
		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
		assert.Contains(t, body, `"code":"search_query_required"`)
	}

	tag, err := s.CreateTag(t.Context(), "renewal")
	require.NoError(t, err)
	_, err = s.AssignTag(
		t.Context(), tag.ID, insuranceNodes[1].ID, insuranceNodes[1].Revision,
	)
	require.NoError(t, err)
	resp, body = get(t, ts, "/api/v1/search?q=insurance&limit=10&tag_id="+tag.ID, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	require.Len(t, rep.Hits, 1)
	assert.Equal(t, insuranceNodes[1].ID, rep.Hits[0].Node.ID)
	assert.Equal(t, tag.ID, rep.TagID)
	resp, body = get(t, ts, "/api/v1/search?limit=10&tag_id="+tag.ID, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	require.Len(t, rep.Hits, 1)
	assert.Equal(t, "filter", rep.Hits[0].Match)

	resp, body = get(t, ts,
		"/api/v1/search?q=insurance&limit=10&tag_id=11111111-1111-4111-8111-111111111111", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, body)

	archive, err := s.Mkdir(t.Context(), s.RootID(), "archive")
	require.NoError(t, err)
	inside, err := s.CreateFile(
		t.Context(), archive.ID, "insurance-archive.pdf", testHash("scope"), 3, "application/pdf",
	)
	require.NoError(t, err)
	resp, body = get(t, ts, fmt.Sprintf(
		"/api/v1/search?q=insurance&limit=10&under_node_id=%d", archive.ID,
	), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	require.Len(t, rep.Hits, 1)
	assert.Equal(t, inside.ID, rep.Hits[0].Node.ID)
	assert.Equal(t, archive.ID, rep.UnderNodeID)
	resp, body = get(t, ts, fmt.Sprintf(
		"/api/v1/search?q=insurance&limit=10&under_node_id=%d", inside.ID,
	), nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"not_dir"`)

	bodyNode := createFileWithContent(t, ts, s, "/notes.txt", "lighthouse archive")
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: bodyNode.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "lighthouse archive",
	}))
	resp, body = get(t, ts, "/api/v1/search?q=lighthouse&limit=10", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	require.Len(t, rep.Hits, 1)
	assert.Equal(t, bodyNode.ID, rep.Hits[0].Node.ID)
	assert.Equal(t, "content", rep.Hits[0].Match)

	resp, body = get(t, ts, "/api/v1/search?q=lighthouse&limit=10&mime_type=TEXT%2FPLAIN", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	require.Len(t, rep.Hits, 1)
	assert.Equal(t, bodyNode.ID, rep.Hits[0].Node.ID)
	assert.Equal(t, "text/plain", rep.MIMEType)

	resp, body = get(t, ts,
		"/api/v1/search?q=lighthouse&limit=10&mime_type=text%2Fplain%3B%20charset%3Dutf-8", nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"validation"`)
}

func TestSearchFuzzyReceipt(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	target, err := s.CreateFile(t.Context(), s.RootID(), "invoice.pdf", testHash("fuzzy"), 4, "application/pdf")
	require.NoError(t, err)
	for _, url := range []string{"/api/v1/search?q=invocie&fuzzy=true", "/api/v1/search?q=missing&fuzzy=true"} {
		resp, body := get(t, ts, url, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		var report struct {
			Hits  []api.SearchHit `json:"hits"`
			Fuzzy *struct {
				Status  string   `json:"status"`
				Reasons []string `json:"reasons"`
			} `json:"fuzzy"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &report))
		require.NotNil(t, report.Fuzzy)
		require.Equal(t, "complete", report.Fuzzy.Status)
		require.NotNil(t, report.Fuzzy.Reasons)
		require.Empty(t, report.Fuzzy.Reasons)
		require.NotNil(t, report.Hits)
		if strings.Contains(url, "invocie") {
			require.Len(t, report.Hits, 1)
			require.Equal(t, target.ID, report.Hits[0].Node.ID)
			require.Equal(t, "fuzzy_name", report.Hits[0].Match)
		} else {
			require.Empty(t, report.Hits)
		}
	}
	resp, body := get(t, ts, "/api/v1/search?q=invocie&fuzzy=true", map[string]string{"X-Api-Key": "wrong-key"})
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, body)
	_, body = get(t, ts, "/api/v1/search?q=invoice", nil)
	require.NotContains(t, body, `"fuzzy"`)
	resp, body = get(t, ts, "/api/v1/search?fuzzy=true", nil)
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	require.Contains(t, body, `"code":"validation"`)
	resp, body = get(t, ts, "/api/v1/search?q=cases%2F!!!&fuzzy=true", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var ineligible api.SearchReport
	require.NoError(t, json.Unmarshal([]byte(body), &ineligible))
	require.Equal(t, &api.FuzzyReceipt{Status: "not_run", Reasons: []string{"query_ineligible"}},
		ineligible.Fuzzy)
}
