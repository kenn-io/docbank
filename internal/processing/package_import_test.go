package processing

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/objectstore/local"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
	"golang.org/x/image/tiff"
)

type packageImportTestEnv struct {
	Catalog     *store.Store
	Blobs       *blob.Store
	Root        string
	PackageID   string
	Owner       string
	OperationID string
	Contents    [][]byte
}

type openPackageImportCatalog func(t *testing.T, root string) *store.Store

func sqlitePackageImportCatalog(t *testing.T, root string) *store.Store {
	t.Helper()
	catalog, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
	require.NoError(t, err)
	return catalog
}

func packageImportStorage(t *testing.T, openCatalog openPackageImportCatalog) (*store.Store, *blob.Store) {
	t.Helper()
	root := t.TempDir()
	catalog := openCatalog(t, root)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	return catalog, blobs
}

func newPackageImportTestEnv(t *testing.T, count int, acceptPartial bool, withPages ...bool) *packageImportTestEnv {
	t.Helper()
	pages := len(withPages) > 0 && withPages[0]
	return newPackageImportTestEnvOptions(t, count, acceptPartial, pages, false)
}

func newPackageImportTestEnvOptions(t *testing.T, count int, acceptPartial, withPages, indexText bool, families ...loadfile.Family) *packageImportTestEnv {
	t.Helper()
	return buildPackageImportFixture(t, sqlitePackageImportCatalog, count, acceptPartial, withPages, indexText, "", nil, families...)
}

func buildPackageImportFixture(t *testing.T, openCatalog openPackageImportCatalog, count int, acceptPartial, withPages, indexText bool,
	nativeName string, nativeContent []byte, families ...loadfile.Family) *packageImportTestEnv {
	t.Helper()
	pages := 0
	if withPages {
		pages = 2
	}
	return buildPackageImportPages(t, openCatalog, count, acceptPartial, pages, indexText, nativeName, nativeContent, nil, families...)
}

func buildPackageImportPages(t *testing.T, openCatalog openPackageImportCatalog, count int, acceptPartial bool, firstPages int, indexText bool,
	nativeName string, nativeContent []byte, configure func([]loadfile.Record, *loadfile.Mapping), families ...loadfile.Family) *packageImportTestEnv {
	t.Helper()
	ctx := t.Context()
	catalog, blobs := packageImportStorage(t, openCatalog)

	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "VOL001"), 0o700))
	var records []loadfile.Record
	var files []loadfile.FileRef
	var images []loadfile.ImageRef
	contents := make([][]byte, count)
	for index := range count {
		letter := string(rune('A' + index))
		name := letter + ".txt"
		content := []byte("Synthetic native document " + letter + "\n")
		if index == 0 && nativeName != "" {
			name, content = nativeName, nativeContent
		} else if nativeName == "" && nativeContent != nil {
			content = nativeContent // every record shares these bytes
		}
		contents[index] = content
		require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", name), content, 0o600))
		ref := loadfile.FileRef{Role: "native", Volume: "VOL001", RelPath: name, Declared: name,
			SHA256: packageImportTestHash(content), Size: int64(len(content)), Status: "available"}
		files = append(files, ref)
		recordFiles := []loadfile.FileRef{ref}
		if indexText {
			textName := letter + "-supplied.txt"
			textBytes := []byte("Synthetic supplied text " + letter + "\n")
			require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", textName), textBytes, 0o600))
			textRef := loadfile.FileRef{Role: "supplied_text", Volume: "VOL001", RelPath: textName,
				Declared: textName, SHA256: packageImportTestHash(textBytes), Size: int64(len(textBytes)), Status: "available"}
			files = append(files, textRef)
			recordFiles = append(recordFiles, textRef)
		}
		labelNumber := index + 1
		if firstPages > 0 && index > 0 {
			labelNumber += firstPages - 1
		}
		label := fmt.Sprintf("EXT00000%d", labelNumber)
		records = append(records, loadfile.Record{RowID: "row-" + letter, DocID: "DOC-" + letter,
			LoadFile: "VOL001/DATA.DAT", RowOrdinal: index + 1,
			Fields: []loadfile.Field{{Column: "BEGBATES", Ordinal: 0, Canonical: "loadfile.label.begin",
				Raw: label, Value: loadfile.Value{Kind: "text", Text: label}}},
			Files: recordFiles})
		if index < len(families) {
			records[index].Family = families[index]
		}
		if firstPages > 0 {
			pageCount := 1
			if index == 0 {
				pageCount = firstPages
			} else {
				records[index].Family.ParentDocID = "DOC-A"
			}
			for page := 1; page <= pageCount; page++ {
				pageName := fmt.Sprintf("%s-%d.tif", letter, page)
				var encoded bytes.Buffer
				require.NoError(t, tiff.Encode(&encoded, image.NewGray(image.Rect(0, 0, index+1, page)), nil))
				pageBytes := encoded.Bytes()
				require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", pageName), pageBytes, 0o600))
				files = append(files, loadfile.FileRef{Role: "page_image", Volume: "VOL001", RelPath: pageName,
					Declared: pageName, SHA256: packageImportTestHash(pageBytes), Size: int64(len(pageBytes)), Status: "available"})
				labelNumber := index + page
				if index > 0 {
					labelNumber += firstPages - 1
				}
				imageKey := fmt.Sprintf("EXT00000%d", labelNumber)
				images = append(images, loadfile.ImageRef{ImageKey: imageKey,
					Volume: "VOL001", RelPath: pageName, DocumentBreak: page == 1,
					PageOrdinal: page})
			}
		}
	}
	resolver, err := loadfile.NewResolver(ctx, root, nil)
	require.NoError(t, err)
	rootDigest, err := resolver.RootDigest()
	require.NoError(t, err)
	require.NoError(t, resolver.Close())
	rootBinding, err := productionstore.PackageVolumeRootBinding(rootDigest, "VOL001")
	require.NoError(t, err)

	profile, err := loadfile.ReadProfile("dat-concordance-v1")
	require.NoError(t, err)
	profileJSON, err := canonical.Marshal(profile)
	require.NoError(t, err)
	profileSHA := packageImportTestHash(profileJSON)
	mapping := loadfile.Mapping{Contract: loadfile.MappingContractV1, Columns: []loadfile.MappingColumn{},
		DefaultCustodian: "Doe, Jane"}
	if configure != nil {
		configure(records, &mapping)
	}
	mappingJSON, err := canonical.Marshal(mapping)
	require.NoError(t, err)
	mappingSHA := packageImportTestHash(mappingJSON)
	manifest := loadfile.Manifest{ProfileSHA256: profileSHA, MappingSHA256: mappingSHA, Mapping: mapping,
		Volumes: []loadfile.Volume{{Name: "VOL001", DeclaredRoot: "VOL001", Ordinal: 1}},
		Records: records, Images: images, Files: files}
	var encoded bytes.Buffer
	require.NoError(t, manifest.WriteJSONL(&encoded))
	manifestSHA := packageImportTestHash(encoded.Bytes())
	write, err := blobs.WriteDetailedContext(ctx, bytes.NewReader(encoded.Bytes()))
	require.NoError(t, err)
	require.Equal(t, manifestSHA, write.Hash)
	require.NoError(t, catalog.RecordBlob(ctx, write.Hash, write.Size, packageImportTestPhysical(t, write)))
	owner, preflightID := "synthetic-operator", uuid.NewString()
	_, err = catalog.PutPackagePreflight(ctx, productionstore.PackagePreflightRecord{
		PreflightID: preflightID, Owner: owner, SourceKind: "root", SourceRef: rootDigest,
		SourceLocator: root, ProfileJSON: string(profileJSON), MappingJSON: string(mappingJSON),
		ProfileSHA256: profileSHA, MappingSHA256: mappingSHA, ManifestSHA256: manifestSHA,
		ManifestBlobSHA256: manifestSHA, CanonicalJSON: []byte(`{}`), DiagnosticsJSON: []byte(`[]`),
	})
	require.NoError(t, err)
	run, err := catalog.BeginIngest(ctx, "package:loadfile", "synthetic-package")
	require.NoError(t, err)
	packageID := uuid.NewString()
	request := productionstore.PackageRequest{PackageID: packageID, Direction: "received", PackageName: "synthetic-package",
		ProfileSHA256: profileSHA, ProfileJSON: string(profileJSON), MappingSHA256: mappingSHA,
		MappingJSON: string(mappingJSON), ManifestSHA256: manifestSHA, ManifestBlobSHA256: manifestSHA,
		IngestID: run.ID(), State: "importing", Volumes: []productionstore.PackageVolume{{Ordinal: 1, VolumeName: "VOL001",
			DeclaredRoot: "VOL001", MappedRoot: "VOL001", ResolvedRootSHA256: rootBinding}}}
	operationID := uuid.NewString()
	jobJSON, err := canonical.Marshal(packageImportWork{AcceptPartial: acceptPartial,
		IndexSuppliedText: indexText, Into: "/", SourceKind: "root", SourceLocator: root, Total: count})
	require.NoError(t, err)
	job := productionstore.PackageImportJobRequest{ID: uuid.NewString(), Owner: owner, OperationID: operationID,
		RequestSHA256: packageImportTestHash([]byte("synthetic request")), PreflightID: preflightID,
		PackageID: packageID, JobJSON: jobJSON}
	_, err = catalog.AdmitPackageImport(ctx, run, request, job)
	require.NoError(t, err)
	return &packageImportTestEnv{Catalog: catalog, Blobs: blobs, Root: root,
		PackageID: packageID, Owner: owner, OperationID: operationID, Contents: contents}
}

func (e *packageImportTestEnv) config() PackageImportConfig {
	return PackageImportConfig{Catalog: e.Catalog, Blobs: e.Blobs,
		Owner: "synthetic-worker", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Mutate: func(_ context.Context, fn func() error) error { return fn() }}
}

func TestPackageImportWorkerCommitsOneVerifiedRootRecord(t *testing.T) {
	t.Parallel()
	checkPackageImportWorkerCommitsOneVerifiedRootRecord(t, sqlitePackageImportCatalog)
}

func checkPackageImportWorkerCommitsOneVerifiedRootRecord(t *testing.T, openCatalog openPackageImportCatalog) {
	t.Helper()
	env := buildPackageImportFixture(t, openCatalog, 1, false, false, false, "", nil)
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	more, err := worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	require.True(t, more)
	got, err := env.Catalog.Package(t.Context(), env.PackageID)
	require.NoError(t, err)
	require.Equal(t, "complete", got.State)
	require.Equal(t, 1, got.MemberCount)
	members, err := env.Catalog.SnapshotMembers(t.Context(), got.SnapshotID, 0, 10)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.Equal(t, packageImportTestHash(env.Contents[0]), members[0].BlobSHA256)
	labels, err := env.Catalog.LookupPackageLabel(t.Context(), "EXT000001", env.PackageID, "", "received")
	require.NoError(t, err)
	require.Len(t, labels, 1)
	require.Equal(t, members[0].ContentVersionID, labels[0].ContentVersionID)
	recordKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
	require.NoError(t, err)
	custodians, _, err := env.Catalog.Custodians(t.Context(), peoplestore.CustodianScope{Kind: "package",
		PackageID: env.PackageID, PackageRecordID: recordKey, HasPackageRecordID: true}, false, 10, 0)
	require.NoError(t, err)
	require.Len(t, custodians, 1)
	require.Equal(t, "Doe, Jane", custodians[0].RawLabel)
}

// useObjectStore moves e's content into an object store kept in folder.
func (e *packageImportTestEnv) useObjectStore(t *testing.T) (stored *blob.Store, folder string) {
	t.Helper()
	ctx := t.Context()
	folder = t.TempDir()
	catalog := store.NewPackCatalog(e.Catalog)
	objects, err := local.New(folder)
	require.NoError(t, err)
	require.NoError(t, blob.ClaimObjects(ctx, objects, catalog.PrimaryOwnership()))
	scratch := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(scratch, "tmp"), 0o700))
	stored, err = blob.NewWithObjects(ctx, catalog, scratch, objects, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stored.Close()) })
	pkg, err := e.Catalog.Package(ctx, e.PackageID)
	require.NoError(t, err)
	manifest, err := e.Blobs.OpenContext(ctx, pkg.ManifestBlobSHA256)
	require.NoError(t, err)
	_, err = stored.WriteDetailedContext(ctx, manifest)
	require.NoError(t, errors.Join(err, manifest.Close()))
	e.Blobs = stored
	return stored, folder
}

func TestPackageImportWorkerSavesDocumentsInAnObjectStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := newPackageImportTestEnv(t, 2, false)
	stored, _ := env.useObjectStore(t)

	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(ctx)
	require.NoError(t, err)
	pkg, err := env.Catalog.Package(ctx, env.PackageID)
	require.NoError(t, err)
	require.Equal(t, "complete", pkg.State)
	require.Equal(t, 2, pkg.MemberCount)
	for _, want := range env.Contents {
		reader, err := stored.OpenContext(ctx, packageImportTestHash(want))
		require.NoError(t, err)
		got, err := io.ReadAll(reader)
		require.NoError(t, errors.Join(err, reader.Close()))
		require.Equal(t, want, got)
	}
}

func TestPackageImportDetectsMIMEFromVerifiedBytes(t *testing.T) {
	t.Parallel()
	const extension = ".docbank561"
	require.NoError(t, mime.AddExtensionType(extension, "application/jpg"))
	require.Equal(t, "application/jpg", mime.TypeByExtension(extension))
	jpeg := []byte{0xff, 0xd8, 0xff}
	env := buildPackageImportFixture(t, sqlitePackageImportCatalog, 1, false, false, false, "A"+extension, jpeg)
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)

	key, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
	require.NoError(t, err)
	path := "/" + env.PackageID + "/" + productionstore.PackageOccurrenceID(env.PackageID, key) + "-00-native" + extension
	node, err := env.Catalog.NodeByPath(t.Context(), path)
	require.NoError(t, err)
	require.Equal(t, "image/jpeg", node.MimeType)
	require.Equal(t, packageImportTestHash(jpeg), node.BlobHash)
	require.Equal(t, int64(len(jpeg)), node.Size)
}

func TestPackageRecordLabelsKeepReceivedAndAssignedProvenanceSeparate(t *testing.T) {
	t.Parallel()
	record := loadfile.Record{Fields: []loadfile.Field{
		{Canonical: "loadfile.label.set", Raw: "EXT"},
		{Canonical: "loadfile.label.begin", Raw: "EXT000001"},
		{Canonical: "loadfile.label.assigned.set", Raw: "CASE"},
		{Canonical: "loadfile.label.assigned.begin", Raw: "CASE000001"},
		{Canonical: "loadfile.label.assigned.end", Raw: "CASE000002"},
	}}
	received, assigned := packageRecordLabels("11111111-1111-4111-8111-111111111111",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "22222222-2222-4222-8222-222222222222", record)
	require.Len(t, received, 1)
	require.Equal(t, "received", received[0].Provenance)
	require.Equal(t, "EXT", received[0].LabelSet)
	require.Equal(t, "EXT000001", received[0].Label)
	require.Len(t, assigned, 2)
	require.Equal(t, "assigned", assigned[0].Provenance)
	require.Equal(t, "CASE", assigned[0].LabelSet)
	require.Equal(t, "CASE000001", assigned[0].Label)
	require.Equal(t, "CASE000002", assigned[1].Label)
}

func TestPackageImportWorkerReclaimsInterruptedImportOnStartup(t *testing.T) {
	t.Parallel()
	checkPackageImportWorkerReclaimsInterruptedImportOnStartup(t, sqlitePackageImportCatalog)
}

func checkPackageImportWorkerReclaimsInterruptedImportOnStartup(t *testing.T, openCatalog openPackageImportCatalog) {
	t.Helper()
	env := buildPackageImportFixture(t, openCatalog, 1, false, false, false, "", nil)
	cfg := env.config()
	_, err := env.Catalog.ClaimPackageImportJob(t.Context(), cfg.Owner, 5*time.Minute)
	require.NoError(t, err)

	// Stop at the first empty poll, before the worker can sleep or the lease expires.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg.Mutate = func(_ context.Context, fn func() error) error {
		err := fn()
		if errors.Is(err, corestore.ErrNotFound) {
			cancel()
		}
		return err
	}
	worker, err := NewPackageImportWorker(cfg)
	require.NoError(t, err)
	require.ErrorIs(t, worker.Run(ctx), context.Canceled)
	pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
	require.NoError(t, err)
	require.Equal(t, "complete", pkg.State)
}

func TestPackageImportWorkerResumesAfterCommittedRecord(t *testing.T) {
	t.Parallel()
	checkPackageImportWorkerResumesAfterCommittedRecord(t, sqlitePackageImportCatalog)
}

func checkPackageImportWorkerResumesAfterCommittedRecord(t *testing.T, openCatalog openPackageImportCatalog) {
	t.Helper()
	env := buildPackageImportFixture(t, openCatalog, 2, false, false, false, "", nil)
	injected := errors.New("synthetic interruption before second record")
	firstKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
	require.NoError(t, err)
	var interrupted atomic.Bool
	config := env.config()
	config.Mutate = func(ctx context.Context, fn func() error) error {
		if _, headErr := env.Catalog.PackageImportHead(ctx, env.PackageID, firstKey); headErr == nil && interrupted.CompareAndSwap(false, true) {
			return injected
		}
		return fn()
	}
	worker, err := NewPackageImportWorker(config)
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.ErrorIs(t, err, injected)
	firstReceipt, err := env.Catalog.PackageImportHead(t.Context(), env.PackageID, firstKey)
	require.NoError(t, err)
	require.Equal(t, "committed", firstReceipt.State)
	secondKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 2, "DOC-B")
	require.NoError(t, err)
	_, err = env.Catalog.PackageImportHead(t.Context(), env.PackageID, secondKey)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	resumed, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = resumed.ProcessOnce(t.Context())
	require.NoError(t, err)
	unchanged, err := env.Catalog.PackageImportHead(t.Context(), env.PackageID, firstKey)
	require.NoError(t, err)
	require.Equal(t, firstReceipt.ReceiptID, unchanged.ReceiptID)
	pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
	require.NoError(t, err)
	require.Equal(t, "complete", pkg.State)
	require.Equal(t, 2, pkg.MemberCount)
}

func TestPackageImportResumeAfterMoveImportsOneCopy(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 2, false)
	ctx := t.Context()
	firstKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
	require.NoError(t, err)
	secondKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 2, "DOC-B")
	require.NoError(t, err)
	secondPath := "/" + env.PackageID + "/" + productionstore.PackageOccurrenceID(env.PackageID, secondKey) + "-00-native.txt"
	injected := errors.New("synthetic interruption after first receipt")
	var interrupted atomic.Bool
	config := env.config()
	config.Mutate = func(ctx context.Context, fn func() error) error {
		if _, headErr := env.Catalog.PackageImportHead(ctx, env.PackageID, firstKey); headErr == nil && interrupted.CompareAndSwap(false, true) {
			return injected
		}
		return fn()
	}
	worker, err := NewPackageImportWorker(config)
	require.NoError(t, err)
	_, err = worker.ProcessOnce(ctx)
	require.ErrorIs(t, err, injected)
	// The user can move only what the vault already shows.
	if _, _, err = env.Catalog.MovePath(ctx, secondPath, "/saved.txt"); err != nil {
		require.ErrorIs(t, err, corestore.ErrNotFound)
	}

	resumed, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = resumed.ProcessOnce(ctx)
	require.NoError(t, err)
	_, savedErr := env.Catalog.NodeByPath(ctx, "/saved.txt")
	_, importedErr := env.Catalog.NodeByPath(ctx, secondPath)
	require.NotEqual(t, savedErr == nil, importedErr == nil, "resume imported a second copy")
}

func TestPackageImportSavesAgainBytesRemovedBeforePublication(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 2, false)
	second := packageImportTestHash(env.Contents[1])
	var removed atomic.Bool
	config := env.config()
	config.Mutate = func(ctx context.Context, fn func() error) error {
		err := fn()
		if found, _ := env.Blobs.HasLoose(second, int64(len(env.Contents[1]))); found && removed.CompareAndSwap(false, true) {
			return errors.Join(err, env.Blobs.Remove(second))
		}
		return err
	}
	worker, err := NewPackageImportWorker(config)
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	require.True(t, removed.Load())
	stored, err := env.Blobs.Exists(t.Context(), second)
	require.NoError(t, err)
	require.True(t, stored)
}

func TestPackageImportWorkerPersistsSuppliedTextGenerationInReceipt(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnvOptions(t, 1, false, false, true)
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	key, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
	require.NoError(t, err)
	receipt, err := env.Catalog.PackageImportHead(t.Context(), env.PackageID, key)
	require.NoError(t, err)
	var data packageImportReceiptData
	require.NoError(t, json.Unmarshal(receipt.ReceiptJSON, &data))
	require.NotNil(t, data.Member)
	var supplied *querystore.CollectionSnapshotRepresentation
	for index := range data.Member.Representations {
		if data.Member.Representations[index].Role == "supplied_text" {
			supplied = &data.Member.Representations[index]
			break
		}
	}
	require.NotNil(t, supplied)
	require.Equal(t, "supplied", supplied.TextAuthority)
	require.NotEmpty(t, supplied.LexicalGenerationID)
	members, err := env.Catalog.SnapshotMembers(t.Context(), (mustPackage(t, env)).SnapshotID, 0, 10)
	require.NoError(t, err)
	var frozen *querystore.CollectionSnapshotRepresentation
	for index := range members[0].Representations {
		if members[0].Representations[index].Role == "supplied_text" {
			frozen = &members[0].Representations[index]
			break
		}
	}
	require.NotNil(t, frozen)
	require.Equal(t, supplied.LexicalGenerationID, frozen.LexicalGenerationID)
}

func mustPackage(t *testing.T, env *packageImportTestEnv) productionstore.Package {
	t.Helper()
	pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
	require.NoError(t, err)
	return pkg
}

func TestPackageImportWorkerRecoversStagedNodeWithoutRecordReceipt(t *testing.T) {
	t.Parallel()
	checkPackageImportWorkerRecoversStagedNodeWithoutRecordReceipt(t, sqlitePackageImportCatalog)
}

func checkPackageImportWorkerRecoversStagedNodeWithoutRecordReceipt(t *testing.T, openCatalog openPackageImportCatalog) {
	t.Helper()
	env := buildPackageImportFixture(t, openCatalog, 1, false, false, false, "", nil)
	injected := errors.New("synthetic interruption after staging")
	key, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
	require.NoError(t, err)
	stagedPath := "/" + env.PackageID + "/" + productionstore.PackageOccurrenceID(env.PackageID, key) + "-00-native.txt"
	var interrupted atomic.Bool
	config := env.config()
	config.Mutate = func(ctx context.Context, fn func() error) error {
		if err := fn(); err != nil {
			return err
		}
		_, err := env.Catalog.NodeByPath(ctx, stagedPath)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if interrupted.CompareAndSwap(false, true) {
			return injected
		}
		return nil
	}
	worker, err := NewPackageImportWorker(config)
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.ErrorIs(t, err, injected)
	staged, err := env.Catalog.NodeByPath(t.Context(), stagedPath)
	require.NoError(t, err)
	_, err = env.Catalog.PackageImportHead(t.Context(), env.PackageID, key)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	resumed, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = resumed.ProcessOnce(t.Context())
	require.NoError(t, err)
	pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
	require.NoError(t, err)
	require.Equal(t, "complete", pkg.State)
	require.Equal(t, 1, pkg.MemberCount)
	recovered, err := env.Catalog.NodeByPath(t.Context(), stagedPath)
	require.NoError(t, err)
	require.Equal(t, staged.CurrentVersionID, recovered.CurrentVersionID)
}

func TestPackageImportWorkerAcceptsMissingPostPreflightFileAsPartial(t *testing.T) {
	t.Parallel()
	checkPackageImportWorkerAcceptsMissingPostPreflightFileAsPartial(t, sqlitePackageImportCatalog)
}

func checkPackageImportWorkerAcceptsMissingPostPreflightFileAsPartial(t *testing.T, openCatalog openPackageImportCatalog) {
	t.Helper()
	env := buildPackageImportFixture(t, openCatalog, 2, true, false, false, "", nil)
	require.NoError(t, os.Remove(filepath.Join(env.Root, "VOL001", "B.txt")))
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
	require.NoError(t, err)
	require.Equal(t, "partial", pkg.State)
	require.Equal(t, 1, pkg.MemberCount)
	missingKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 2, "DOC-B")
	require.NoError(t, err)
	receipt, err := env.Catalog.PackageImportHead(t.Context(), env.PackageID, missingKey)
	require.NoError(t, err)
	require.Equal(t, "rejected", receipt.State)
	require.Empty(t, receipt.ContentVersionID)
	labels, err := env.Catalog.LookupPackageLabel(t.Context(), "EXT000002", env.PackageID, "", "received")
	require.NoError(t, err)
	require.Empty(t, labels)
}

func TestPackageImportWorkerStrictModeRejectsDriftedRootBeforePublishing(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 2, false)
	require.NoError(t, os.Remove(filepath.Join(env.Root, "VOL001", "B.txt")))
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
	require.NoError(t, err)
	require.Equal(t, "failed", pkg.State)
	job, err := env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
	require.NoError(t, err)
	require.Equal(t, "source_changed", job.FailureCode)
	firstKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
	require.NoError(t, err)
	_, err = env.Catalog.PackageImportHead(t.Context(), env.PackageID, firstKey)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = env.Catalog.NodeByPath(t.Context(), "/"+env.PackageID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPackageImportWorkerReportsTerminalError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPackageImportTestEnv(t, 2, false)
		require.NoError(t, os.Rename(env.Root, env.Root+"-moved"))
		worker, err := NewPackageImportWorker(env.config())
		require.NoError(t, err)
		supervisor := jobs.New(t.Context(), nil)
		defer supervisor.Stop()
		require.NoError(t, supervisor.StartWorker("import", worker.Run))
		synctest.Wait()
		job, err := env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
		require.NoError(t, err)
		require.Equal(t, "failed", job.State)
		status := supervisor.Snapshot()[0]
		require.NotEmpty(t, status.Error)
		require.Equal(t, "Last package import attempt failed.", status.ErrorSummary)
	})
}

func TestPackageImportWorkerReportsUnavailableRoot(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 2, false)
	require.NoError(t, os.Rename(env.Root, env.Root+"-moved"))
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.ErrorIs(t, err, loadfile.ErrUnsafeReference)
	job, err := env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
	require.NoError(t, err)
	require.Equal(t, "failed", job.State)
	require.Equal(t, productionstore.PackageImportSourceChanged, job.FailureCode)
}

func TestPackageImportWorkerFileDisappearsDuringStaging(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 2, false)

	var removed atomic.Bool
	config := env.config()
	config.Mutate = func(ctx context.Context, fn func() error) error {
		if _, headErr := env.Catalog.NodeByPath(ctx, "/"+env.PackageID); headErr == nil && removed.CompareAndSwap(false, true) {
			if removeErr := os.Remove(filepath.Join(env.Root, "VOL001", "B.txt")); removeErr != nil {
				return removeErr
			}
		}
		return fn()
	}
	worker, err := NewPackageImportWorker(config)
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	require.True(t, removed.Load())
	job, err := env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
	require.NoError(t, err)
	require.Equal(t, "failed", job.State)
	require.Equal(t, productionstore.PackageImportSourceChanged, job.FailureCode)
}

func TestPackageImportWorkerResizedDuringStagingIsSourceChanged(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 2, false)

	var resized atomic.Bool
	config := env.config()
	config.Mutate = func(ctx context.Context, fn func() error) error {
		if _, headErr := env.Catalog.NodeByPath(ctx, "/"+env.PackageID); headErr == nil && resized.CompareAndSwap(false, true) {
			file := filepath.Join(env.Root, "VOL001", "B.txt")
			content, readErr := os.ReadFile(file)
			if readErr != nil {
				return readErr
			}
			if writeErr := os.WriteFile(file, append(content, "extra"...), 0o600); writeErr != nil {
				return writeErr
			}
		}
		return fn()
	}
	worker, err := NewPackageImportWorker(config)
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.ErrorIs(t, err, loadfile.ErrMalformedInput)
	require.True(t, resized.Load())
	job, err := env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
	require.NoError(t, err)
	require.Equal(t, "failed", job.State)
	require.Equal(t, productionstore.PackageImportSourceChanged, job.FailureCode)
}

func TestPackageImportWorkerFailsChangedAdmittedBytes(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"B.txt", "B-supplied.txt", "B-1.tif"} {
		t.Run(name, func(t *testing.T) {
			env := newPackageImportTestEnvOptions(t, 2, false, true, true)
			file := filepath.Join(env.Root, "VOL001", name)
			replacement, err := os.ReadFile(file)
			require.NoError(t, err)
			replacement[0] ^= 1
			require.NoError(t, os.WriteFile(file, replacement, 0o600))
			worker, err := NewPackageImportWorker(env.config())
			require.NoError(t, err)
			_, err = worker.ProcessOnce(t.Context())
			require.ErrorIs(t, err, querystore.ErrPackageConflict)
			pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
			require.NoError(t, err)
			require.Equal(t, "failed", pkg.State)
			require.Empty(t, pkg.SnapshotID)
			_, err = env.Catalog.NodeByPath(t.Context(), "/"+env.PackageID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			firstKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
			require.NoError(t, err)
			_, err = env.Catalog.PackageImportHead(t.Context(), env.PackageID, firstKey)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			job, err := env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
			require.NoError(t, err)
			require.Equal(t, "failed", job.State)
			require.Equal(t, "source_changed", job.FailureCode)
			more, err := worker.ProcessOnce(t.Context())
			require.NoError(t, err)
			require.False(t, more)
		})
	}
}

func TestPackageImportWorkerDetectsChangedBytesInPartialMode(t *testing.T) {
	t.Parallel()
	// Partial mode skips the up-front native file check.
	env := newPackageImportTestEnv(t, 1, true)
	require.NoError(t, os.WriteFile(filepath.Join(env.Root, "VOL001", "A.txt"), []byte("changed"), 0o600))
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	job, err := env.Catalog.PackageImportJob(t.Context(), env.Owner, env.OperationID)
	require.NoError(t, err)
	require.Equal(t, "failed", job.State)
	require.Equal(t, "source_changed", job.FailureCode)
}

func TestPackageImportWorkerPublishesNoChangedBytes(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 1, true)
	_, folder := env.useObjectStore(t)
	count := func() (files int) {
		require.NoError(t, filepath.WalkDir(folder, func(_ string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() {
				files++
			}
			return err
		}))
		return files
	}
	before := count()
	require.NoError(t, os.WriteFile(filepath.Join(env.Root, "VOL001", "A.txt"), []byte("changed"), 0o600))
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)

	_, err = worker.ProcessOnce(t.Context())

	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	assert.Equal(t, before, count(), "an object store cannot give the space back")
}

func TestPackageImportWorkerTreatsInvalidDestinationsAsTerminal(t *testing.T) {
	t.Parallel()
	require.True(t, terminalPackageImportError(corestore.ErrNotFound))
	require.True(t, terminalPackageImportError(corestore.ErrNotDir))
}

// These packages pass preflight, so their strict imports must finish.
func TestPackageImportWorkerFinishesPackagesPreflightAccepts(t *testing.T) {
	t.Parallel()
	checkPackageImportWorkerFinishesPackagesPreflightAccepts(t, sqlitePackageImportCatalog)
}

func checkPackageImportWorkerFinishesPackagesPreflightAccepts(t *testing.T, openCatalog openPackageImportCatalog) {
	t.Helper()
	withheldKey, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 2, "DOC-B")
	require.NoError(t, err)
	for _, tc := range []struct {
		name           string
		records, pages int
		indexText      bool
		native         []byte // content of the first record's A.txt when set
		configure      func([]loadfile.Record, *loadfile.Mapping)
		state          string
		members        int
		memberPages    int
		gaps           []string
		keptRecord     string
	}{
		{name: "unmapped BEGBATES names the pages beside document IDs", records: 2, pages: 2,
			configure: func(records []loadfile.Record, _ *loadfile.Mapping) {
				for index := range records {
					records[index].Fields[0].Canonical = ""
				}
			}, state: "complete", members: 2, memberPages: 3, gaps: []string{}},
		{name: "two rows share a first number that no page uses", records: 2,
			configure: func(records []loadfile.Record, _ *loadfile.Mapping) {
				for index := range records {
					records[index].Fields[0].Raw = "WITHHELD"
				}
			}, state: "complete", members: 2, gaps: []string{}},
		{name: "a withheld parent keeps its metadata and its child", records: 2,
			configure: func(records []loadfile.Record, _ *loadfile.Mapping) {
				records[1].Files = nil
				records[0].Family.ParentDocID = "DOC-B"
			}, state: "partial", members: 1, keptRecord: withheldKey,
			gaps: []string{"VOL001/DATA.DAT row 2: no file; metadata kept as record " + withheldKey}},
		{name: "an empty original with supplied text", records: 3, indexText: true, native: []byte{},
			state: "partial", members: 3,
			gaps: []string{"VOL001/A-supplied.txt: text not indexed: the original file is empty"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nativeName := ""
			if tc.native != nil {
				nativeName = "A.txt"
			}
			env := buildPackageImportPages(t, openCatalog, tc.records, false, tc.pages, tc.indexText,
				nativeName, tc.native, tc.configure)
			worker, err := NewPackageImportWorker(env.config())
			require.NoError(t, err)
			_, err = worker.ProcessOnce(t.Context())
			require.NoError(t, err)
			pkg := mustPackage(t, env)
			assert.Equal(t, tc.state, pkg.State)
			assert.Equal(t, tc.members, pkg.MemberCount)
			assert.Equal(t, tc.memberPages, pkg.PageCount)
			progress, err := env.Catalog.PackageImportProgress(t.Context(), env.PackageID)
			require.NoError(t, err)
			assert.Equal(t, tc.gaps, progress.Gaps)
			if tc.keptRecord != "" {
				row, err := env.Catalog.PackageRecord(t.Context(), env.PackageID, tc.keptRecord)
				require.NoError(t, err)
				assert.Contains(t, string(row.RawJSON), `"doc_id":"DOC-B"`)
			}
		})
	}
}

func TestPackageImportWorkerRetainsFamilyAndMissingDeclaredPage(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 2, true, true)
	require.NoError(t, os.Remove(filepath.Join(env.Root, "VOL001", "B-1.tif")))
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
	require.NoError(t, err)
	require.Equal(t, "partial", pkg.State)
	require.Equal(t, 2, pkg.MemberCount)
	require.Equal(t, 2, pkg.PageCount)
	members, err := env.Catalog.SnapshotMembers(t.Context(), pkg.SnapshotID, 0, 10)
	require.NoError(t, err)
	require.Len(t, members, 2)
	require.Equal(t, members[0].OccurrenceID, members[1].ParentOccurrenceID)
	require.Equal(t, members[0].FamilyID, members[1].FamilyID)
	require.Equal(t, 1, members[0].FamilyOrder)
	require.Equal(t, 2, members[1].FamilyOrder)
	var missingPage *querystore.CollectionSnapshotRepresentation
	for index := range members[1].Representations {
		rep := &members[1].Representations[index]
		if rep.Role == "page_image" {
			missingPage = rep
			break
		}
	}
	require.NotNil(t, missingPage)
	require.Equal(t, "missing", missingPage.Status)
	require.Empty(t, missingPage.BlobSHA256)
}

func TestPackageImportWorkerRerootsChildWhenParentIsRejected(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 2, true, true)
	for _, name := range []string{"A.txt", "A-1.tif", "A-2.tif"} {
		require.NoError(t, os.Remove(filepath.Join(env.Root, "VOL001", name)))
	}
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
	require.NoError(t, err)
	require.Equal(t, "partial", pkg.State)
	require.Equal(t, 1, pkg.MemberCount)
	members, err := env.Catalog.SnapshotMembers(t.Context(), pkg.SnapshotID, 0, 10)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.Empty(t, members[0].ParentOccurrenceID)
	require.Equal(t, members[0].OccurrenceID, members[0].FamilyID)
}

func TestPackageImportWorkerPreservesExplicitFamilyGroups(t *testing.T) {
	t.Parallel()
	for _, rejectFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("reject_first=%t", rejectFirst), func(t *testing.T) {
			env := newPackageImportTestEnvOptions(t, 5, rejectFirst, false, false,
				loadfile.Family{GroupID: "family-one"}, loadfile.Family{GroupID: "family-one"},
				loadfile.Family{ParentDocID: "DOC-B"}, loadfile.Family{GroupID: "family-one"},
				loadfile.Family{GroupID: "family-two"})
			if rejectFirst {
				require.NoError(t, os.Remove(filepath.Join(env.Root, "VOL001", "A.txt")))
			}
			worker, err := NewPackageImportWorker(env.config())
			require.NoError(t, err)
			_, err = worker.ProcessOnce(t.Context())
			require.NoError(t, err)
			pkg, err := env.Catalog.Package(t.Context(), env.PackageID)
			require.NoError(t, err)
			members, err := env.Catalog.SnapshotMembers(t.Context(), pkg.SnapshotID, 0, 10)
			require.NoError(t, err)
			if rejectFirst {
				require.Len(t, members, 4)
			} else {
				require.Len(t, members, 5)
			}
			root := members[0].OccurrenceID
			for index, member := range members[:len(members)-1] {
				require.Equal(t, root, member.FamilyID)
				require.Equal(t, index+1, member.FamilyOrder)
				if member.DisplayName != "DOC-C" {
					require.Empty(t, member.ParentOccurrenceID)
				} else {
					require.Equal(t, members[index-1].OccurrenceID, member.ParentOccurrenceID)
				}
			}
			separate := members[len(members)-1]
			require.Equal(t, "DOC-E", separate.DisplayName)
			require.Equal(t, separate.OccurrenceID, separate.FamilyID)
			require.NoError(t, env.Catalog.ValidateMetadata(t.Context()))
		})
	}
}

func TestPackageImportWorkerOpensOwnerSealedZIPSource(t *testing.T) {
	t.Parallel()
	env := newPackageImportTestEnv(t, 1, false)
	var archive bytes.Buffer
	zipWriter := zip.NewWriter(&archive)
	member, err := zipWriter.Create("VOL001/A.txt")
	require.NoError(t, err)
	_, err = member.Write(env.Contents[0])
	require.NoError(t, err)
	require.NoError(t, zipWriter.Close())
	owner, containerID := "synthetic-operator", "synthetic-package-container"
	config := env.config()
	config.OpenContainer = func(_ context.Context, gotOwner, gotID string) (io.ReaderAt, int64, error) {
		if gotOwner != owner || gotID != containerID {
			return nil, 0, corestore.ErrNotFound
		}
		return bytes.NewReader(archive.Bytes()), int64(archive.Len()), nil
	}
	worker, err := NewPackageImportWorker(config)
	require.NoError(t, err)
	_, _, err = worker.sourceRoot(t.Context(), "another-owner", packageImportWork{
		SourceKind: "container", SourceLocator: containerID})
	require.ErrorIs(t, err, corestore.ErrNotFound)
	root, cleanup, err := worker.sourceRoot(t.Context(), owner, packageImportWork{
		SourceKind: "container", SourceLocator: containerID})
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(root, "VOL001", "A.txt"))
	require.NoError(t, err)
	require.Equal(t, env.Contents[0], data)
	require.NoError(t, cleanup())
	_, err = os.Stat(root)
	require.True(t, os.IsNotExist(err))
}

func packageImportTestHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func packageImportTestPhysical(t *testing.T, receipt blob.WriteReceipt) corestore.BlobPhysical {
	t.Helper()
	encoding, err := receipt.EncodingName()
	require.NoError(t, err)
	return corestore.BlobPhysical{Encoding: encoding, StoredBytes: receipt.StoredSize,
		PackEligible: receipt.PackEligible, MD5: receipt.MD5, Created: receipt.Created}
}

func TestPackageImageFilesFollowDocumentBreaksAndVerifiedFileStatus(t *testing.T) {
	t.Parallel()
	manifest := loadfile.Manifest{
		Records: []loadfile.Record{
			{DocID: "DOC-A", Fields: []loadfile.Field{{Canonical: "loadfile.label.begin", Raw: "EXT000001"}}},
			{DocID: "DOC-B", Fields: []loadfile.Field{{Canonical: "loadfile.label.begin", Raw: "EXT000003"}}},
		},
		Images: []loadfile.ImageRef{
			{ImageKey: "EXT000001", DocumentBreak: true, Volume: "VOL001", RelPath: "A-1.tif", PageOrdinal: 1},
			{ImageKey: "EXT000002", Volume: "VOL001", RelPath: "A-2.tif", PageOrdinal: 2},
			{ImageKey: "EXT000003", DocumentBreak: true, Volume: "VOL001", RelPath: "B-1.tif", PageOrdinal: 1},
		},
		Files: []loadfile.FileRef{
			{Role: "page_image", Volume: "VOL001", RelPath: "A-1.tif", Status: "available"},
			{Role: "page_image", Volume: "VOL001", RelPath: "A-2.tif", Status: "available"},
			{Role: "page_image", Volume: "VOL001", RelPath: "B-1.tif", Status: "missing"},
		},
	}
	pages, err := packageImageFiles(manifest)
	require.NoError(t, err)
	require.Len(t, pages["DOC-A"], 2)
	require.Equal(t, "EXT000002", pages["DOC-A"][1].Image.ImageKey)
	require.Equal(t, "missing", pages["DOC-B"][0].File.Status)
	manifest.Files = append(manifest.Files, loadfile.FileRef{Role: "page_image", Volume: "VOL001",
		RelPath: "A-2.tif", Status: "missing"})
	_, err = packageImageFiles(manifest)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func TestFrozenPackageFieldsPreservePerFieldDisclosure(t *testing.T) {
	t.Parallel()
	zero, one := 0, 1
	record := loadfile.Record{Fields: []loadfile.Field{
		{Column: "BEGBATES", Ordinal: 0, Canonical: "loadfile.label.begin", Raw: "EXT000001"},
		{Column: "Subject", Ordinal: 1, Canonical: "loadfile.document.description", Raw: "Synthetic private context"},
	}}
	mapping := loadfile.Mapping{Columns: []loadfile.MappingColumn{
		{Source: "BEGBATES", SourceOrdinal: &zero, Sensitive: false},
		{Source: "Subject", SourceOrdinal: &one, Sensitive: true},
	}}
	frozen := frozenPackageFields(record, mapping)
	require.Len(t, frozen, 2)
	require.False(t, frozen[0].Sensitive)
	require.True(t, frozen[1].Sensitive, "the confirmed mapping overrides a normally public field")
}

func TestPackageInputVerificationRejectsChangedOrRemovedLoadFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "VOL001"), 0o700))
	file := filepath.Join(root, "VOL001", "DATA.DAT")
	require.NoError(t, os.WriteFile(file, []byte("original"), 0o600))
	resolver, err := loadfile.NewResolver(t.Context(), root, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	require.NoError(t, os.WriteFile(file, []byte("tampered"), 0o600))
	ref := loadfile.FileRef{Role: "raw_load_file", Volume: "VOL001", RelPath: "DATA.DAT",
		SHA256: packageImportTestHash([]byte("original")), Size: 8, Status: "available"}
	volume := loadfile.Volume{Name: "VOL001", DeclaredRoot: "VOL001"}
	err = verifyPackageInputFile(t.Context(), resolver, volume, ref)
	require.ErrorIs(t, err, errPackageSourceChanged)
	require.NoError(t, os.Remove(file))
	err = verifyPackageInputFile(t.Context(), resolver, volume, ref)
	require.ErrorIs(t, err, errPackageSourceChanged)
}

func TestPackageImportOverlapsWritesBeforeCatalog(t *testing.T) { //nolint:paralleltest // Replaces the process-wide pack.SyncDir.
	synctest.Test(t, func(t *testing.T) {
		env := newPackageImportTestEnv(t, 3, false)
		worker, err := NewPackageImportWorker(env.config())
		require.NoError(t, err)
		syncDir := pack.SyncDir
		defer func() { pack.SyncDir = syncDir }()
		release := make(chan struct{}, 2)
		var active atomic.Int32
		pack.SyncDir = func(dir string) error {
			if filepath.Base(dir) == "blobs" {
				active.Add(1)
				<-release
				active.Add(-1)
			}
			return syncDir(dir)
		}
		done := make(chan error, 1)
		go func() { _, err := worker.ProcessOnce(t.Context()); done <- err }()
		synctest.Wait()
		assert.EqualValues(t, 3, active.Load())
		release <- struct{}{}
		release <- struct{}{}
		synctest.Wait()
		assert.EqualValues(t, 1, active.Load())
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		for i := range 3 {
			key, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", i+1, fmt.Sprintf("DOC-%c", 'A'+i))
			require.NoError(t, err)
			_, err = env.Catalog.NodeByPath(t.Context(), "/"+env.PackageID+"/"+productionstore.PackageOccurrenceID(env.PackageID, key)+"-00-native.txt")
			require.ErrorIs(t, err, corestore.ErrNotFound)
		}
		unblock()
		require.NoError(t, <-done)
		pkg := mustPackage(t, env)
		members, err := env.Catalog.SnapshotMembers(t.Context(), pkg.SnapshotID, 0, 10)
		require.NoError(t, err)
		require.Len(t, members, 3)
		for i, m := range members {
			require.Equal(t, packageImportTestHash(env.Contents[i]), m.BlobSHA256)
			key, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", i+1, fmt.Sprintf("DOC-%c", 'A'+i))
			require.NoError(t, err)
			head, err := env.Catalog.PackageImportHead(t.Context(), env.PackageID, key)
			require.NoError(t, err)
			require.Equal(t, m.ContentVersionID, head.ContentVersionID)
		}
	})
}

func TestPackageImportPagesAcrossGroups(t *testing.T) {
	t.Parallel()
	env := buildPackageImportPages(t, sqlitePackageImportCatalog, 2, false, 33, false, "", nil, nil)
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	pkg := mustPackage(t, env)
	members, err := env.Catalog.SnapshotMembers(t.Context(), pkg.SnapshotID, 0, 10)
	require.NoError(t, err)
	require.Len(t, members, 2)
	for i, m := range members {
		require.Equal(t, packageImportTestHash(env.Contents[i]), m.BlobSHA256)
		pages := 0
		for _, rep := range m.Representations {
			if rep.Role != "page_image" {
				continue
			}
			pages++
			require.Equal(t, pages, rep.PageNumber)
			data, err := os.ReadFile(filepath.Join(env.Root, "VOL001", fmt.Sprintf("%c-%d.tif", 'A'+i, pages)))
			require.NoError(t, err)
			require.Equal(t, packageImportTestHash(data), rep.BlobSHA256)
		}
		require.Equal(t, []int{33, 1}[i], pages)
	}
}

func TestPackageImportSharesCreatedWriteAcrossDuplicates(t *testing.T) {
	t.Parallel()
	for _, rejected := range []bool{false, true} {
		t.Run(fmt.Sprintf("publisher_rejected=%t", rejected), func(t *testing.T) {
			t.Parallel()
			content := []byte("Synthetic native document A\n")
			var env *packageImportTestEnv
			if rejected {
				// B holds A's bytes, so its write succeeds before its hash check fails.
				env = newPackageImportTestEnv(t, 2, true)
				require.NoError(t, os.WriteFile(filepath.Join(env.Root, "VOL001", "B.txt"), content, 0o600))
			} else {
				env = buildPackageImportFixture(t, sqlitePackageImportCatalog, 2, false, false, false, "", content)
			}
			ctx := t.Context()
			// Pack an existing copy, then lose its pack location.
			written, err := env.Blobs.WriteDetailedContext(ctx, bytes.NewReader(content))
			require.NoError(t, err)
			require.True(t, written.Created)
			files := []stagedPackageFile{{written: written}, {written: written}}
			files[0].written.Created = false
			if rejected {
				files[1].err = errPackageSourceChanged
			}
			shareCreatedWrites(files)
			require.Equal(t, written, files[0].written)
			if rejected {
				require.ErrorIs(t, files[1].err, errPackageSourceChanged)
			}

			run, err := env.Catalog.BeginIngest(ctx, "manual", "synthetic packed document")
			require.NoError(t, err)
			root, err := env.Catalog.NodeByPath(ctx, "/")
			require.NoError(t, err)
			_, err = env.Catalog.IngestFileExact(ctx, run, root.ID, "packed.txt", written.Hash, written.Size,
				"text/plain", "packed.txt", "", packageImportTestPhysical(t, written))
			require.NoError(t, err)
			_, err = env.Blobs.Maintainer().Pack(ctx, packstore.PackOptions{})
			require.NoError(t, err)
			require.NoError(t, store.NewPackCatalog(env.Catalog).DeleteIndexEntry(ctx, packstore.Hash(written.Hash)))
			_, err = env.Catalog.PhysicalContent(ctx, written.Hash)
			require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
			worker, err := NewPackageImportWorker(env.config())
			require.NoError(t, err)

			_, err = worker.ProcessOnce(ctx)
			if rejected {
				require.ErrorIs(t, err, errPackageSourceChanged)
			} else {
				require.NoError(t, err)
			}
			key, err := productionstore.PackageRecordKey("VOL001/DATA.DAT", 1, "DOC-A")
			require.NoError(t, err)
			_, err = env.Catalog.PackageImportHead(ctx, env.PackageID, key)
			require.NoError(t, err)
		})
	}
}

func TestPackageImportWorkerCannotWriteClaim(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"queued", "running"} {
		t.Run(state, func(t *testing.T) {
			env := newPackageImportTestEnv(t, 2, false)
			ctx := t.Context()
			cfg := env.config()
			if state == "running" {
				_, err := env.Catalog.ClaimPackageImportJob(ctx, cfg.Owner, cfg.LeaseDuration)
				require.NoError(t, err)
			}

			// Force the claim UPDATE to allocate pages after selecting the job.
			db := env.Catalog.WriteDB
			_, err := db.ExecContext(ctx, "CREATE TABLE claim_space (data BLOB)")
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `CREATE TRIGGER fill_claim BEFORE UPDATE OF state ON package_import_jobs
				WHEN NEW.state = 'running' BEGIN INSERT INTO claim_space VALUES (zeroblob(1048576)); END`)
			require.NoError(t, err)
			var pages int
			require.NoError(t, db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages))
			_, err = db.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count = %d", pages))
			require.NoError(t, err)

			worker, err := NewPackageImportWorker(cfg)
			require.NoError(t, err)
			_, err = worker.ProcessOnce(ctx)
			require.ErrorContains(t, err, "database or disk is full")
			job, err := env.Catalog.PackageImportJob(ctx, env.Owner, env.OperationID)
			require.NoError(t, err)
			require.Equal(t, state, job.State)
			require.Equal(t, productionstore.PackageImportAttemptFailed, job.FailureCode)

			_, err = db.ExecContext(ctx, "DROP TRIGGER fill_claim")
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count = %d", pages+1024))
			require.NoError(t, err)
			_, err = worker.ProcessOnce(ctx)
			require.NoError(t, err)
			job, err = env.Catalog.PackageImportJob(ctx, env.Owner, env.OperationID)
			require.NoError(t, err)
			require.Equal(t, "complete", job.State)
			require.Empty(t, job.FailureCode)
		})
	}
}
