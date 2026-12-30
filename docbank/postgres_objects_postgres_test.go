package docbank

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/objectstore"
	"go.kenn.io/kit/objectstore/local"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/pgtest"
)

type objectVault struct {
	catalog PostgresCatalog
	runtime *pgx.ConnConfig
	objects ObjectStore
	dir     string
}

// newObjectVault initializes a vault whose content is in a fresh object store.
func newObjectVault(t *testing.T, ownerDB *sql.DB, owner, schema string) objectVault {
	t.Helper()
	dir := t.TempDir()
	objects, err := local.New(dir)
	require.NoError(t, err)
	v := objectVault{catalog: PostgresCatalog{Schema: schema, SchemaOwner: owner}, objects: objects, dir: dir}
	release := pgtest.ReserveSchemaInstall(t)
	_, err = InitializePostgresObjects(t.Context(), ownerDB, v.catalog, objects)
	release()
	require.NoError(t, err)
	v.runtime = pgstoretest.RuntimeConfig(t, ownerDB, v.catalog.schemaConfig())
	return v
}

func (v objectVault) open(ctx context.Context, root string) (*Vault, error) {
	return OpenPostgresObjects(ctx, Config{Root: root}, v.catalog, v.runtime, v.objects)
}

// dropLock ends the session that holds the vault's lock, and waits until the
// vault knows. Background workers hold other advisory locks briefly.
func (v objectVault) dropLock(t *testing.T, vault *Vault) {
	t.Helper()
	admin, err := pgx.ConnectConfig(t.Context(), v.runtime.Copy())
	require.NoError(t, err)
	defer func() { require.NoError(t, admin.Close(context.WithoutCancel(t.Context()))) }()
	var ended bool
	require.NoError(t, admin.QueryRow(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype='advisory' AND granted AND objsubid=1
		  AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
		  AND (classid::bigint<<32 | objid::bigint)=hashtextextended('docbank:vault:' || $1, 0)`,
		v.catalog.Schema).Scan(&ended))
	require.True(t, ended)
	<-vault.owned.Held().Done()
}

func (v objectVault) contents(t *testing.T) []string {
	t.Helper()
	var names []string
	require.NoError(t, filepath.WalkDir(filepath.Join(v.dir, "objects"), func(_ string, entry os.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err == nil && !entry.IsDir() {
			names = append(names, entry.Name())
		}
		return err
	}))
	return names
}

func TestObjectVaultKeepsContentWithoutItsLocalDirectoryPostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	ctx := t.Context()

	first, err := v.open(ctx, filepath.Join(t.TempDir(), "first"))
	require.NoError(t, err)
	again, err := InitializePostgresObjects(ctx, ownerDB, v.catalog, v.objects)
	require.NoError(t, err)
	require.Equal(t, first.ID(), again.String(), "a repeated initialization finds the same vault")
	large := strings.Repeat("a document larger than one read buffer\n", 8<<10)
	for path, data := range map[string]string{"/notes.txt": "first document", "/large.txt": large, "/empty.txt": ""} {
		_, err := first.Create(ctx, path, strings.NewReader(data), CreateOptions{Expected: contentIdentity([]byte(data))})
		require.NoError(t, err, path)
	}
	// The same content again adds no object.
	_, err = first.Create(ctx, "/copy.txt", strings.NewReader("first document"), CreateOptions{Expected: contentIdentity([]byte("first document"))})
	require.NoError(t, err)
	require.Len(t, v.contents(t), 3)
	require.NoError(t, first.Close())

	// Another process on another machine has only the catalog and the objects.
	second, err := v.open(ctx, filepath.Join(t.TempDir(), "second"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	for path, data := range map[string]string{"/notes.txt": "first document", "/large.txt": large, "/empty.txt": "", "/copy.txt": "first document"} {
		node, err := second.Stat(ctx, path)
		require.NoError(t, err)
		checkEmbeddedContent(t, second, path, node.ID, data)
	}
	report, err := second.Verify(ctx, VerifyOptions{})
	require.NoError(t, err)
	require.Empty(t, report.Problems)

	service, err := second.NewHTTPService(HTTPServiceOptions{Capabilities: []HTTPCapability{HTTPRead}})
	require.NoError(t, err)
	node, err := second.Stat(ctx, "/large.txt")
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/versions/"+node.CurrentVersionID+"/content", nil)
	request.Header.Set("Range", "bytes=100-199")
	response := httptest.NewRecorder()
	service.ServeHTTP(response, request)
	require.Equal(t, http.StatusPartialContent, response.Code, response.Body.String())
	require.Equal(t, large[100:200], response.Body.String())

	for name, call := range map[string]func() error{
		"pack":            func() error { _, err := second.Pack(ctx, PackOptions{}); return err },
		"repack":          func() error { _, err := second.Repack(ctx, RepackOptions{}); return err },
		"garbage collect": func() error { _, err := second.GarbageCollect(ctx, GCOptions{}); return err },
		"repair": func() error {
			_, err := second.RepairContent(ctx, contentIdentity([]byte("first document")), strings.NewReader("first document"))
			return err
		},
	} {
		require.ErrorIs(t, call(), ErrObjectStorageUnsupported, name)
	}
}

func TestObjectVaultKeepsNothingFromARefusedWritePostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	root := filepath.Join(t.TempDir(), "root")
	vault, err := v.open(t.Context(), root)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	_, err = vault.Create(t.Context(), "/kept.txt", strings.NewReader("kept"), CreateOptions{Expected: contentIdentity([]byte("kept"))})
	require.NoError(t, err)
	kept := v.contents(t)

	_, err = vault.Create(t.Context(), "/new.txt", strings.NewReader("what arrived"),
		CreateOptions{Expected: contentIdentity([]byte("what was promised"))})
	require.Error(t, err)
	_, err = vault.Create(t.Context(), "/other.txt", strings.NewReader("kept"),
		CreateOptions{Expected: contentIdentity([]byte("what was promised"))})
	require.Error(t, err)
	_, err = vault.Create(t.Context(), "/kept.txt", strings.NewReader("different"),
		CreateOptions{Expected: contentIdentity([]byte("different"))})
	require.ErrorIs(t, err, ErrContentConflict)
	require.Equal(t, kept, v.contents(t), "a refused write leaves its own bytes nowhere and other documents alone")
	requireNoStagedFiles(t, root)
}

// requireNoStagedFiles checks that every staged copy left the local disk.
func requireNoStagedFiles(t *testing.T, root string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			require.NotContains(t, entry.Name(), "object-", path)
		}
		return err
	}))
}

func TestObjectVaultReportsDamagedContentPostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	vault, err := v.open(t.Context(), filepath.Join(t.TempDir(), "root"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	created, err := vault.Create(t.Context(), "/notes.txt", strings.NewReader("first document"), CreateOptions{Expected: contentIdentity([]byte("first document"))})
	require.NoError(t, err)
	hash := created.Computed.SHA256
	path := filepath.Join(v.dir, "objects", hash[:2], hash)
	node, err := vault.Stat(t.Context(), "/notes.txt")
	require.NoError(t, err)
	service, err := vault.NewHTTPService(HTTPServiceOptions{Capabilities: []HTTPCapability{HTTPRead}})
	require.NoError(t, err)
	verifyFile := func() string {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("/api/v1/nodes/%d/verify", node.ID), nil)
		request.Header.Set("If-Match", strconv.Quote(strconv.FormatInt(node.Revision, 10)))
		response := httptest.NewRecorder()
		service.ServeHTTP(deadlineRecorder{response}, request)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var report struct {
			Verified bool   `json:"verified"`
			Problem  string `json:"problem"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &report))
		require.Equal(t, report.Problem == "", report.Verified)
		return report.Problem
	}
	require.Empty(t, verifyFile())
	for name, damage := range map[string]func() error{
		"changed":  func() error { return os.WriteFile(path, []byte("other document"), 0o600) },
		"cut off":  func() error { return os.WriteFile(path, []byte("first"), 0o600) },
		"extended": func() error { return os.WriteFile(path, []byte("first document and more"), 0o600) },
		"missing":  func() error { return os.Remove(path) },
	} {
		require.NoError(t, damage(), name)
		problem := "corrupt"
		if name == "missing" {
			problem = name
		}
		require.Equal(t, problem, verifyFile(), name)
		report, err := vault.Verify(t.Context(), VerifyOptions{})
		require.NoError(t, err, name)
		require.Len(t, report.Problems, 1, name)
		require.Equal(t, hash, report.Problems[0].Hash, name)
	}
}

func TestObjectVaultHasOneOwnerPostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	first, err := v.open(t.Context(), filepath.Join(t.TempDir(), "first"))
	require.NoError(t, err)

	// PostgreSQL gives up on the wait at once, so the test needs no clock.
	impatient := v
	impatient.runtime = v.runtime.Copy()
	impatient.runtime.RuntimeParams["lock_timeout"] = "1ms"
	_, err = impatient.open(t.Context(), filepath.Join(t.TempDir(), "second"))
	var refused *pgconn.PgError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, "55P03", refused.Code, "a second owner waits for the first")

	require.NoError(t, first.Close())
	second, err := impatient.open(t.Context(), filepath.Join(t.TempDir(), "third"))
	require.NoError(t, err)
	require.NoError(t, second.Close())
}

func TestObjectVaultStopsWhenItsLockConnectionDropsPostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	vault, err := v.open(t.Context(), filepath.Join(t.TempDir(), "root"))
	require.NoError(t, err)
	service, err := vault.NewHTTPService(HTTPServiceOptions{Capabilities: []HTTPCapability{HTTPRead}})
	require.NoError(t, err)

	v.dropLock(t, vault)

	_, err = vault.Create(t.Context(), "/late.txt", strings.NewReader("late"), CreateOptions{Expected: contentIdentity([]byte("late"))})
	require.ErrorIs(t, err, ErrOwnershipLost)
	require.Empty(t, v.contents(t))
	_, err = vault.EnsureBatesNamespace(t.Context(), BatesNamespaceRequest{Prefix: "LATE", Padding: 6})
	require.ErrorIs(t, err, ErrOwnershipLost)
	_, err = vault.ImportPackage(t.Context(), PackageImportRequest{})
	require.ErrorIs(t, err, ErrOwnershipLost)
	_, err = vault.ExportPackage(t.Context(), PackageExportRequest{}, io.Discard)
	require.ErrorIs(t, err, ErrOwnershipLost)
	response := httptest.NewRecorder()
	service.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/path?path=/", nil))
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.NoError(t, vault.Close())

	reopened, err := v.open(t.Context(), filepath.Join(t.TempDir(), "reopened"))
	require.NoError(t, err)
	require.NoError(t, reopened.Close())
}

func TestObjectVaultRefusesObjectsItDoesNotOwnPostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	other := newObjectVault(t, ownerDB, owner, "other")
	_, err := OpenPostgresObjects(t.Context(), Config{Root: filepath.Join(t.TempDir(), "root")}, v.catalog, v.runtime, other.objects)
	require.ErrorIs(t, err, packstore.ErrStoreFenced)

	// A prefix that already holds something is never claimed.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated"), []byte("data"), 0o600))
	used, err := local.New(dir)
	require.NoError(t, err)
	release := pgtest.ReserveSchemaInstall(t)
	_, err = InitializePostgresObjects(t.Context(), ownerDB, PostgresCatalog{Schema: "third", SchemaOwner: owner}, used)
	release()
	require.ErrorContains(t, err, "already holds")
	require.NoFileExists(t, filepath.Join(dir, "ownership.json"))
}

func TestObjectVaultBacksUpPostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	ctx := t.Context()
	vault, err := v.open(ctx, filepath.Join(t.TempDir(), "root"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	created, err := vault.Create(ctx, "/notes.txt", strings.NewReader("first document"), CreateOptions{Expected: contentIdentity([]byte("first document"))})
	require.NoError(t, err)
	repo, err := InitBackupRepository(filepath.Join(t.TempDir(), "backup"))
	require.NoError(t, err)
	snapshot, err := vault.CreateBackup(ctx, repo, BackupOptions{Jobs: 1})
	require.NoError(t, err)

	target := PostgresCatalog{Schema: "restored", SchemaOwner: owner}
	runtime := pgstoretest.RuntimeConfig(t, ownerDB, target.schemaConfig())
	root := filepath.Join(t.TempDir(), "restored")
	_, err = repo.RestorePostgres(ctx, ownerDB, target, runtime, BackupRestoreOptions{Target: root, SnapshotID: snapshot.ID, Jobs: 1})
	require.NoError(t, err)
	restored, err := OpenPostgres(ctx, Config{Root: root}, target, runtime)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	checkEmbeddedContent(t, restored, "/notes.txt", created.Node.ID, "first document")
}

// publishHook runs after once, after the next object is published. It also
// notes each request the vault makes.
type publishHook struct {
	ObjectStore

	after    func()
	refuse   error // answers the next read
	mu       sync.Mutex
	requests []string
}

func (h *publishHook) notef(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, fmt.Sprintf(format, args...))
}

// made returns the requests since the last call.
func (h *publishHook) made() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	made := h.requests
	h.requests = nil
	return made
}

func (h *publishHook) Inspect(ctx context.Context, key string) (objectstore.Metadata, error) {
	h.notef("inspect")
	return h.ObjectStore.Inspect(ctx, key) //nolint:wrapcheck // The vault must see the store's own error.
}

func (h *publishHook) OpenRange(ctx context.Context, key, revision string, offset, length int64) (io.ReadCloser, error) {
	h.notef("read %d bytes at %d", length, offset)
	if refused := h.refuse; refused != nil {
		h.refuse = nil
		return nil, refused
	}
	return h.ObjectStore.OpenRange(ctx, key, revision, offset, length) //nolint:wrapcheck // The vault must see the store's own error.
}

func (h *publishHook) Publish(
	ctx context.Context, key string, src io.ReadSeeker, size int64, digest [32]byte,
) (objectstore.Receipt, error) {
	h.notef("store %d bytes", size)
	receipt, err := h.ObjectStore.Publish(ctx, key, src, size, digest)
	if after := h.after; after != nil {
		h.after = nil
		after()
	}
	return receipt, err
}

func TestObjectVaultFinishesAWriteThatLosesItsLockPostgres(t *testing.T) {
	t.Parallel()
	const data = "stored as the lock was lost"
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	hook := &publishHook{ObjectStore: v.objects}
	v.objects = hook
	vault, err := v.open(t.Context(), filepath.Join(t.TempDir(), "root"))
	require.NoError(t, err)

	hook.after = func() { v.dropLock(t, vault) }
	created, err := vault.Create(t.Context(), "/late.txt", strings.NewReader(data), CreateOptions{Expected: contentIdentity([]byte(data))})
	require.NoError(t, err)
	_, err = vault.Stat(t.Context(), "/late.txt")
	require.ErrorIs(t, err, ErrOwnershipLost, "the next operation learns the vault is gone")
	require.NoError(t, vault.Close())

	next, err := v.open(t.Context(), filepath.Join(t.TempDir(), "next"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, next.Close()) })
	checkEmbeddedContent(t, next, "/late.txt", created.Node.ID, data)
}

func TestObjectVaultFailedWriteLeavesTheNextOwnersContentPostgres(t *testing.T) {
	t.Parallel()
	const data = "stored by two owners"
	create := CreateOptions{Expected: contentIdentity([]byte(data))}
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	hook := &publishHook{ObjectStore: v.objects}
	v.objects = hook
	vault, err := v.open(t.Context(), filepath.Join(t.TempDir(), "root"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })

	// The first owner has published the content and not yet recorded it. It loses
	// the vault, the next owner records the same content, and then its own write
	// fails.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var next *Vault
	var recorded PutReceipt
	hook.after = func() {
		v.dropLock(t, vault)
		next, err = v.open(t.Context(), filepath.Join(t.TempDir(), "next"))
		require.NoError(t, err)
		recorded, err = next.Create(t.Context(), "/next.txt", strings.NewReader(data), create)
		require.NoError(t, err)
		cancel()
	}
	_, err = vault.Create(ctx, "/first.txt", strings.NewReader(data), create)
	require.ErrorIs(t, err, context.Canceled)
	t.Cleanup(func() { require.NoError(t, next.Close()) })
	checkEmbeddedContent(t, next, "/next.txt", recorded.Node.ID, data)
}

// uploadFile sends content parts times in one request and returns the status.
func uploadFile(
	ctx context.Context, t *testing.T, service http.Handler, name, content string, declared ContentIdentity, parts int,
) int {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for range parts {
		part, err := writer.CreateFormFile("file", name)
		require.NoError(t, err)
		_, err = part.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/uploads?parent_path=/inbox&name="+name, &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("X-Docbank-Blob-Hash", declared.SHA256)
	request.Header.Set("X-Docbank-Blob-Size", strconv.FormatInt(declared.Size, 10))
	response := httptest.NewRecorder()
	service.ServeHTTP(deadlineRecorder{response}, request)
	return response.Code
}

func TestObjectVaultAcceptsAnUploadWhileAnotherIsStoredPostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	hook := &publishHook{ObjectStore: v.objects}
	v.objects = hook
	vault, err := v.open(t.Context(), filepath.Join(t.TempDir(), "root"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	service, err := vault.NewHTTPService(HTTPServiceOptions{Capabilities: []HTTPCapability{HTTPUpload}})
	require.NoError(t, err)
	upload := func(name, content string) int {
		return uploadFile(t.Context(), t, service, name, content, contentIdentity([]byte(content)), 1)
	}

	// The second upload starts and finishes while the first is still storing the
	// same content. Both name a folder that does not exist yet.
	hook.after = func() { require.Equal(t, http.StatusCreated, upload("second.txt", "shared content")) }
	require.Equal(t, http.StatusCreated, upload("first.txt", "shared content"))
	for _, path := range []string{"/inbox/first.txt", "/inbox/second.txt"} {
		node, err := vault.Stat(t.Context(), path)
		require.NoError(t, err)
		checkEmbeddedContent(t, vault, path, node.ID, "shared content")
	}
	require.Len(t, v.contents(t), 1)
}

func TestObjectVaultMakesFewRequestsPostgres(t *testing.T) {
	t.Parallel()
	const data = "0123456789"
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	hook := &publishHook{ObjectStore: v.objects}
	v.objects = hook
	vault, err := v.open(t.Context(), filepath.Join(t.TempDir(), "root"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	service, err := vault.NewHTTPService(HTTPServiceOptions{Capabilities: []HTTPCapability{HTTPRead}})
	require.NoError(t, err)
	// This media type has no text to extract, so nothing reads in the background.
	create := func(path string) PutReceipt {
		receipt, err := vault.Create(t.Context(), path, strings.NewReader(data),
			CreateOptions{Expected: contentIdentity([]byte(data)), MediaType: "application/octet-stream"})
		require.NoError(t, err)
		return receipt
	}
	read := func(version, bytes string) string {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/versions/"+version+"/content", nil)
		if bytes != "" {
			request.Header.Set("Range", "bytes="+bytes)
		}
		response := httptest.NewRecorder()
		service.ServeHTTP(response, request)
		return response.Body.String()
	}
	hook.made()

	created := create("/first.bin")
	require.Equal(t, []string{"store 10 bytes"}, hook.made())
	create("/copy.bin")
	require.Equal(t, []string{"inspect"}, hook.made(), "stored content is not sent again")
	require.Equal(t, data, read(created.Version.ID, ""))
	require.Equal(t, []string{"read 10 bytes at 0"}, hook.made())
	require.Equal(t, "78", read(created.Version.ID, "7-8"))
	require.Equal(t, []string{"read 2 bytes at 7"}, hook.made())
	for _, requests := range [][]string{
		{"read 2 bytes at 7"},
		// A store that does not answer the range leaves the whole content, from
		// any copy.
		{"read 2 bytes at 7", "read 10 bytes at 0"},
	} {
		part, err := vault.OpenVersionContentRange(t.Context(), created.Version.ID, ContentRangeOptions{Offset: 7, Length: 2})
		require.NoError(t, err)
		body, err := io.ReadAll(part.Reader)
		require.NoError(t, err)
		require.NoError(t, part.Reader.Close())
		require.Equal(t, "78", string(body))
		require.Equal(t, requests, hook.made())
		hook.refuse = errors.New("the store did not answer")
	}
	hook.refuse = nil
	_, err = vault.Stat(t.Context(), "/first.bin")
	require.NoError(t, err)
	require.Empty(t, hook.made(), "the catalog answers everything but content")

	// Adding a document again restores content that something else removed.
	hash := created.Computed.SHA256
	require.NoError(t, os.Remove(filepath.Join(v.dir, "objects", hash[:2], hash)))
	create("/again.bin")
	require.Equal(t, []string{"inspect", "store 10 bytes"}, hook.made())
	require.Equal(t, data, read(created.Version.ID, ""))
}

func TestObjectVaultKeepsNothingFromARefusedUploadPostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	root := filepath.Join(t.TempDir(), "root")
	vault, err := v.open(t.Context(), root)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vault.Close()) })
	_, err = vault.Create(t.Context(), "/kept.txt", strings.NewReader("kept"), CreateOptions{Expected: contentIdentity([]byte("kept"))})
	require.NoError(t, err)
	kept := v.contents(t)

	allow := func(_ context.Context, commit func() error) error { return commit() }
	decide := allow
	service, err := vault.NewHTTPService(HTTPServiceOptions{
		Capabilities: []HTTPCapability{HTTPUpload},
		CommitUpload: func(ctx context.Context, commit func() error) error { return decide(ctx, commit) },
	})
	require.NoError(t, err)
	upload := func(ctx context.Context, content string, declared ContentIdentity, parts int) int {
		return uploadFile(ctx, t, service, "new.txt", content, declared, parts)
	}
	identity := func(content string) ContentIdentity { return contentIdentity([]byte(content)) }

	longer := identity("shorter than declared")
	longer.Size++
	for name, failed := range map[string]func() int{
		"wrong checksum": func() int { return upload(t.Context(), "arrived", identity("promise"), 1) },
		"wrong size":     func() int { return upload(t.Context(), "shorter than declared", longer, 1) },
		"extra part":     func() int { return upload(t.Context(), "twice", identity("twice"), 2) },
		"refused by the host": func() int {
			decide = func(context.Context, func() error) error { return nil }
			defer func() { decide = allow }()
			return upload(t.Context(), "not allowed", identity("not allowed"), 1)
		},
		"undecided by the host": func() int {
			decide = func(context.Context, func() error) error { return errors.New("no answer") }
			defer func() { decide = allow }()
			return upload(t.Context(), "not decided", identity("not decided"), 1)
		},
		// These bytes belong to another document, so they must stay.
		"extra part with stored content": func() int { return upload(t.Context(), "kept", identity("kept"), 2) },
	} {
		require.GreaterOrEqual(t, failed(), 400, name)
		require.Equal(t, kept, v.contents(t), name)
	}
	require.Equal(t, http.StatusCreated, upload(t.Context(), "arrived", identity("arrived"), 1))
	require.Len(t, v.contents(t), 2)
	requireNoStagedFiles(t, root)
}
