package docbank

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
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

func TestObjectVaultKeepsNothingFromAFailedWritePostgres(t *testing.T) {
	t.Parallel()
	ownerDB, owner := pgtest.NewDatabase(t)
	v := newObjectVault(t, ownerDB, owner, "documents")
	vault, err := v.open(t.Context(), filepath.Join(t.TempDir(), "root"))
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
	require.Equal(t, kept, v.contents(t), "a refused write leaves its own bytes nowhere and other documents alone")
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
	require.NoError(t, os.WriteFile(path, []byte("other document"), 0o600))

	report, err := vault.Verify(t.Context(), VerifyOptions{})
	require.NoError(t, err)
	require.Len(t, report.Problems, 1)
	require.Equal(t, hash, report.Problems[0].Hash)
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

	admin, err := pgx.ConnectConfig(t.Context(), v.runtime.Copy())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close(context.WithoutCancel(t.Context()))) })
	var ended int
	require.NoError(t, admin.QueryRow(t.Context(), `SELECT count(pg_terminate_backend(pid)) FROM pg_locks
		WHERE locktype='advisory' AND granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&ended))
	require.Equal(t, 1, ended)
	<-vault.owned.Held().Done()

	_, err = vault.Create(t.Context(), "/late.txt", strings.NewReader("late"), CreateOptions{Expected: contentIdentity([]byte("late"))})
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
