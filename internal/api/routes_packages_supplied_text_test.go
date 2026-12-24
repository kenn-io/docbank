package api_test

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func TestPackageImportKeepsPasswordLockedPDF(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	root := syntheticPackageRoot(t)
	locked, err := mediatest.EncryptedPDF(t.Context(), "open", "owner", 256)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "NATIVES", "DOC-A.pdf"), locked, 0o600))

	response := srv.post(t, mustPackageJSON(t, api.PackagePreflightRequest{
		Profile: "dat-concordance-v1", Encoding: "utf-8", SourceKind: "root", SourceRef: root,
	}))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var preview api.PackagePreflight
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &preview))
	require.False(t, preview.Blocking, "%+v", preview.Diagnostics)
	require.Len(t, preview.Diagnostics, 1)
	const gap = "VOL001/NATIVES/DOC-A.pdf: PDF is password-locked"
	require.Equal(t, "page_count_unavailable", preview.Diagnostics[0].Code)
	require.Equal(t, "warning", preview.Diagnostics[0].Severity)
	require.Equal(t, gap, preview.Diagnostics[0].Detail)

	request := api.PackageImportRequest{PreflightID: preview.PreflightID, Into: "/", Name: "synthetic-package", OperationID: uuid.NewString()}
	admitted := srv.call(t, http.MethodPost, "/api/v1/packages/imports", mustPackageJSON(t, request), nil)
	require.Equal(t, http.StatusAccepted, admitted.Code, admitted.Body.String())
	worker, err := processing.NewPackageImportWorker(processing.PackageImportConfig{
		Catalog: catalog.Store, Blobs: catalog.Blobs, Owner: "synthetic-worker",
	})
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	status := suppliedTextImportStatus(t, srv, api.PackageImportJob{OperationID: request.OperationID})
	require.Equal(t, "partial", status.State)
	require.Equal(t, 2, status.Total)
	require.Equal(t, 2, status.Committed)
	require.Equal(t, []string{gap}, status.Gaps)

	pkg, err := catalog.Package(t.Context(), status.PackageID)
	require.NoError(t, err)
	export := func(profile string) *httptest.ResponseRecorder {
		return srv.call(t, http.MethodPost, "/api/v1/packages/exports", mustPackageJSON(t, api.PackageExportRequest{
			SnapshotID: pkg.SnapshotID, ProfileID: profile,
		}), nil)
	}
	natives := export("export-csv-natives-v1")
	require.Equal(t, http.StatusCreated, natives.Code, natives.Body.String())
	pdf := export("export-dat-pdf-v1")
	require.Equal(t, http.StatusUnprocessableEntity, pdf.Code, pdf.Body.String())
	require.Contains(t, pdf.Body.String(), `"code":"package_incomplete"`)
	require.Contains(t, pdf.Body.String(), "DOC-A")
}

func TestPackageImportIndexesSuppliedTextWithOrWithoutNative(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name   string
		native bool
		index  bool
	}{
		{name: "text-only-unindexed"},
		{name: "text-only-indexed", index: true},
		{name: "native-with-supplied-text", native: true, index: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			srv, catalog := newPackageTestServer(t)
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "VOL001"), 0o700))
			dat := "þDOCIDþ\x14þTEXTþ\r\nþDOC-Aþ\x14þA.txtþ\r\n"
			if testCase.native {
				dat = "þDOCIDþ\x14þTEXTþ\x14þNATIVEþ\x14þNATIVELINKþ\x14þTEXTPRECEDENCEþ\r\nþDOC-Aþ\x14þA.txtþ\x14þA.xlsxþ\x14þB.native.txtþ\x14þOCRþ\r\n"
				require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "B.native.txt"), []byte("second native"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "A.xlsx"), []byte("PK\x03\x04\x00sheet"), 0o600))
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "records.dat"), []byte(dat), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "A.txt"), []byte("quenchwood sender text\n"), 0o600))
			job := runSuppliedTextImport(t, srv, catalog, root, testCase.index)
			pkg, err := catalog.Package(t.Context(), job.PackageID)
			require.NoError(t, err)
			require.Equal(t, "complete", pkg.State)
			members, err := catalog.SnapshotMembers(t.Context(), pkg.SnapshotID, 0, 10)
			require.NoError(t, err)
			require.Len(t, members, 1)
			var supplied *store.CollectionSnapshotRepresentation
			for index := range members[0].Representations {
				if members[0].Representations[index].Role == "supplied_text" {
					supplied = &members[0].Representations[index]
					break
				}
			}
			require.NotNil(t, supplied)
			if testCase.native {
				require.NotEqual(t, members[0].ContentVersionID, supplied.ContentVersionID)
				var originals []store.CollectionSnapshotRepresentation
				for _, rep := range members[0].Representations {
					if rep.Role == "native" && rep.Status == "available" {
						originals = append(originals, rep)
					}
				}
				require.Len(t, originals, 2)
				require.Equal(t, int64(len("PK\x03\x04\x00sheet")), members[0].Size)
				require.NotEqual(t, originals[0].ContentVersionID, originals[1].ContentVersionID)
			} else {
				require.Equal(t, members[0].ContentVersionID, supplied.ContentVersionID)
			}
			search := srv.get(t, "/api/v1/search?q=quenchwood&limit=10")
			require.Equal(t, http.StatusOK, search.Code, search.Body.String())
			var report api.SearchReport
			require.NoError(t, json.Unmarshal(search.Body.Bytes(), &report))
			if testCase.index {
				require.Equal(t, "supplied", supplied.TextAuthority)
				require.NotEmpty(t, supplied.LexicalGenerationID)
				require.Len(t, report.Hits, 1)
				require.Equal(t, members[0].ContentVersionID, report.Hits[0].Node.CurrentVersionID)
				require.Equal(t, store.SearchMatchContent, report.Hits[0].Match)
			} else {
				require.Equal(t, "none", supplied.TextAuthority)
				require.Empty(t, supplied.LexicalGenerationID)
				require.Empty(t, report.Hits)
			}
			require.NoError(t, catalog.ValidateMetadata(t.Context()))
		})
	}
}

// A Windows review tool writes ".\" paths, a BOM on the DAT only, and
// Windows-1252 text. One empty text file must not fail the import.
func TestPackageImportAcceptsWindowsReviewToolPackage(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	root := t.TempDir()
	files := map[string]string{
		"records.dat": "\ufeffþDOCIDþ\x14þNATIVEþ\x14þTEXTþ\r\n" +
			"þDOC-Aþ\x14þ.\\NATIVES\\A.txtþ\x14þ.\\TEXT\\A.txtþ\r\n" +
			"þDOC-Bþ\x14þ.\\NATIVES\\B.txtþ\x14þ.\\TEXT\\B.txtþ\r\n",
		"images.opt":    "DOC-A,VOL001,.\\IMAGES\\A.tif,Y,,,1\r\n",
		"IMAGES/A.tif":  "synthetic page",
		"NATIVES/A.txt": "synthetic native A",
		"NATIVES/B.txt": "synthetic native B",
		"TEXT/A.txt":    "the sender\x92s quenchwood",
		"TEXT/B.txt":    "",
	}
	for name, content := range files {
		path := filepath.Join(root, "VOL001", filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	response := srv.post(t, mustPackageJSON(t, api.PackagePreflightRequest{
		Profile: "dat-concordance-v1", Encoding: "utf-8-bom", SourceKind: "root", SourceRef: root,
	}))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var preview api.PackagePreflight
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &preview))
	require.False(t, preview.Blocking, "%+v", preview.Diagnostics)
	request := api.PackageImportRequest{PreflightID: preview.PreflightID, Into: "/",
		Name: "synthetic-package", OperationID: uuid.NewString(), IndexSuppliedText: true}
	admitted := srv.call(t, http.MethodPost, "/api/v1/packages/imports", mustPackageJSON(t, request), nil)
	require.Equal(t, http.StatusAccepted, admitted.Code, admitted.Body.String())
	worker, err := processing.NewPackageImportWorker(processing.PackageImportConfig{
		Catalog: catalog.Store, Blobs: catalog.Blobs, Owner: "synthetic-worker",
	})
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	statusResponse := srv.get(t, "/api/v1/packages/imports/"+request.OperationID)
	var status api.PackageImportJob
	require.NoError(t, json.Unmarshal(statusResponse.Body.Bytes(), &status))
	require.Equal(t, "partial", status.State)
	require.Equal(t, 2, status.Committed)
	require.Equal(t, []string{"VOL001/TEXT/B.txt: text not indexed: file is empty"}, status.Gaps)
	search := srv.get(t, "/api/v1/search?q=quenchwood&limit=10")
	var report api.SearchReport
	require.NoError(t, json.Unmarshal(search.Body.Bytes(), &report))
	require.Len(t, report.Hits, 1)
	require.NoError(t, catalog.ValidateMetadata(t.Context()))
}

func TestPackageImportTerminalFailureRemovesOnlyUnreceiptedDocuments(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	ctx := t.Context()
	root := t.TempDir()
	volume := filepath.Join(root, "VOL001")
	require.NoError(t, os.Mkdir(volume, 0o700))
	const nativeB = "\x00\x01\x02\x03"
	const suppliedB = "Synthetic supplied text B\n"
	files := map[string]string{
		"A.txt":          "Synthetic native document A\n",
		"A-supplied.txt": "Synthetic supplied text A\n",
		"B.bin":          nativeB,
		"B-supplied.txt": suppliedB,
		"records.dat": "þDOCIDþ\x14þNATIVEþ\x14þTEXTþ\r\n" +
			"þDOC-Aþ\x14þA.txtþ\x14þA-supplied.txtþ\r\n" +
			"þDOC-Bþ\x14þB.binþ\x14þB-supplied.txtþ\r\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(volume, name), []byte(content), 0o600))
	}
	shared := createFileWithContent(t, srv.ts, catalog, "/shared.txt", nativeB)
	job := admitSuppliedTextImport(t, srv, root, true)
	secondKey, err := store.PackageRecordKey("records.dat", 3, "DOC-B")
	require.NoError(t, err)
	occurrence := store.PackageOccurrenceID(job.PackageID, secondKey)
	// Fail once both B files have been staged, before B gets a receipt.
	injected := false
	worker, err := processing.NewPackageImportWorker(processing.PackageImportConfig{
		Catalog: catalog.Store, Blobs: catalog.Blobs, Owner: "synthetic-worker",
		Mutate: func(ctx context.Context, fn func() error) error {
			if !injected {
				if _, err := catalog.NodeByPath(ctx, "/"+job.PackageID+"/"+occurrence+"-01-supplied_text.txt"); err == nil {
					injected = true
					return store.ErrPackageConflict
				}
			}
			return fn()
		},
	})
	require.NoError(t, err)
	_, err = worker.ProcessOnce(ctx)
	require.ErrorIs(t, err, store.ErrPackageConflict)
	require.True(t, injected)
	status := suppliedTextImportStatus(t, srv, job)
	require.Equal(t, "failed", status.State)
	require.Equal(t, 1, status.Committed)
	pkg, err := catalog.Package(ctx, job.PackageID)
	require.NoError(t, err)
	require.Equal(t, "failed", pkg.State)
	require.Empty(t, pkg.SnapshotID)

	_, err = catalog.PackageImportHead(ctx, job.PackageID, secondKey)
	require.ErrorIs(t, err, store.ErrNotFound)
	for _, suffix := range []string{"-00-native.bin", "-01-supplied_text.txt"} {
		_, err = catalog.NodeByPath(ctx, "/"+job.PackageID+"/"+occurrence+suffix)
		require.ErrorIs(t, err, store.ErrNotFound, "unreceipted documents must be removed")
	}
	unreachable, err := catalog.UnreachableBlobs(ctx)
	require.NoError(t, err)
	require.Contains(t, unreachable, store.BlobInfo{Hash: testHash(suppliedB), Size: int64(len(suppliedB))},
		"unreceipted versions must no longer keep unique bytes live")

	firstKey, err := store.PackageRecordKey("records.dat", 2, "DOC-A")
	require.NoError(t, err)
	first, err := catalog.PackageImportHead(ctx, job.PackageID, firstKey)
	require.NoError(t, err)
	require.Equal(t, "committed", first.State)
	var receipt struct {
		Member *store.CollectionSnapshotMember `json:"member"`
	}
	require.NoError(t, json.Unmarshal(first.ReceiptJSON, &receipt))
	require.NotNil(t, receipt.Member)
	for _, rep := range receipt.Member.Representations {
		if rep.Status == "available" {
			version, err := catalog.ContentVersionByID(ctx, rep.ContentVersionID)
			require.NoError(t, err, "committed representations must survive")
			_, err = catalog.NodeByID(ctx, version.NodeID)
			require.NoError(t, err)
		}
	}
	gotShared, err := catalog.NodeByPath(ctx, "/shared.txt")
	require.NoError(t, err)
	require.Equal(t, shared.ID, gotShared.ID)
	require.Equal(t, shared.CurrentVersionID, gotShared.CurrentVersionID)
	require.Equal(t, shared.Revision, gotShared.Revision)
	stream, _, err := catalog.Blobs.OpenStreamContext(ctx, shared.BlobHash)
	require.NoError(t, err)
	content, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	require.Equal(t, nativeB, string(content))
	require.NoError(t, catalog.ValidateMetadata(ctx))

	invalid := srv.get(t, "/api/v1/packages/by-id/"+job.PackageID+"/receipts?after_row_id=invalid")
	require.Equal(t, http.StatusUnprocessableEntity, invalid.Code, invalid.Body.String())
	require.Contains(t, invalid.Body.String(), "invalid_package_query")
	valid := srv.get(t, "/api/v1/packages/by-id/"+job.PackageID+"/receipts?after_row_id="+strings.Repeat("0", 64))
	require.Equal(t, http.StatusOK, valid.Code, valid.Body.String())
	var validPage api.PackageReceiptPage
	require.NoError(t, json.Unmarshal(valid.Body.Bytes(), &validPage))
	require.Len(t, validPage.Items, 1)
	require.Equal(t, firstKey, validPage.Items[0].RowID)
	require.Equal(t, first.ContentVersionID, validPage.Items[0].ContentVersionID)
	page := checkPackageReceipts(t, srv, catalog, job.PackageID, 0, secondKey, true, "DOC-A")
	require.Equal(t, first.ContentVersionID, page.Items[0].ContentVersionID)
}

func admitSuppliedTextImport(t *testing.T, srv *testServer, root string, index bool) api.PackageImportJob {
	t.Helper()
	response := srv.post(t, mustPackageJSON(t, api.PackagePreflightRequest{
		Profile: "dat-concordance-v1", Encoding: "utf-8", SourceKind: "root", SourceRef: root,
	}))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var preview api.PackagePreflight
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &preview))
	require.False(t, preview.Blocking, "%+v", preview.Diagnostics)
	request := api.PackageImportRequest{
		PreflightID: preview.PreflightID, Into: "/", Name: "synthetic-package",
		OperationID: uuid.NewString(), IndexSuppliedText: index,
	}
	admitted := srv.call(t, http.MethodPost, "/api/v1/packages/imports", mustPackageJSON(t, request), nil)
	require.Equal(t, http.StatusAccepted, admitted.Code, admitted.Body.String())
	var job api.PackageImportJob
	require.NoError(t, json.Unmarshal(admitted.Body.Bytes(), &job))
	return job
}

func runSuppliedTextImport(t *testing.T, srv *testServer, catalog *testStore, root string, index bool) api.PackageImportJob {
	t.Helper()
	job := admitSuppliedTextImport(t, srv, root, index)
	worker, err := processing.NewPackageImportWorker(processing.PackageImportConfig{
		Catalog: catalog.Store, Blobs: catalog.Blobs, Owner: "synthetic-worker",
	})
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	return suppliedTextImportStatus(t, srv, job)
}

func suppliedTextImportStatus(t *testing.T, srv *testServer, job api.PackageImportJob) api.PackageImportJob {
	t.Helper()
	statusResponse := srv.get(t, "/api/v1/packages/imports/"+job.OperationID)
	require.Equal(t, http.StatusOK, statusResponse.Code, statusResponse.Body.String())
	var status api.PackageImportJob
	require.NoError(t, json.Unmarshal(statusResponse.Body.Bytes(), &status))
	return status
}
