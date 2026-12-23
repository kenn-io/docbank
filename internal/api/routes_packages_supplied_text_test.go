package api_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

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
				dat = "þDOCIDþ\x14þTEXTþ\x14þNATIVEþ\r\nþDOC-Aþ\x14þA.txtþ\x14þA.native.txtþ\r\n"
				require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "A.native.txt"), []byte("synthetic native bytes"), 0o600))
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

func TestPackageImportTerminalFailureRemovesOnlyUnreceiptedDocuments(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	ctx := t.Context()
	root := t.TempDir()
	volume := filepath.Join(root, "VOL001")
	require.NoError(t, os.Mkdir(volume, 0o700))
	const nativeB = "\x00\x01\x02\x03"
	const suppliedB = "Synthetic supplied text B"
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

func TestPackageImportIndexesSuppliedTextAcrossNativeFormats(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	root := t.TempDir()
	volume := filepath.Join(root, "VOL001")
	require.NoError(t, os.Mkdir(volume, 0o700))
	records := []struct{ name, native, term string }{
		{"budget.xlsx", "PK\x03\x04\x00sheet", "oakwood"},
		{"letter.docx", "PK\x03\x04\x00letter", "birchwood"},
		{"message.eml", "Subject: Synthetic\r\n\r\nMessage", "pinewood"},
		{"unknown.bin", "\x00\x01\x02", "rosewood"},
		{"last.txt", "Last native", "cedarwood"},
	}
	var dat strings.Builder
	dat.WriteString("þDOCIDþ\x14þNATIVEþ\x14þTEXTþ\r\n")
	for i, record := range records {
		fmt.Fprintf(&dat, "þDOC-%dþ\x14þ%sþ\x14þ%d.txtþ\r\n", i, record.name, i)
		require.NoError(t, os.WriteFile(filepath.Join(volume, record.name), []byte(record.native), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(volume, fmt.Sprintf("%d.txt", i)), []byte(record.term), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(volume, "records.dat"), []byte(dat.String()), 0o600))
	job := runSuppliedTextImport(t, srv, catalog, root, true)
	require.Equal(t, "complete", job.State)
	require.Equal(t, len(records), job.Committed)
	require.Zero(t, job.GapCount)
	for i, record := range records {
		key, err := store.PackageRecordKey("records.dat", i+2, fmt.Sprintf("DOC-%d", i))
		require.NoError(t, err)
		head, err := catalog.PackageImportHead(t.Context(), job.PackageID, key)
		require.NoError(t, err)
		search := srv.get(t, "/api/v1/search?q="+record.term)
		require.Equal(t, http.StatusOK, search.Code, search.Body.String())
		var report api.SearchReport
		require.NoError(t, json.Unmarshal(search.Body.Bytes(), &report))
		require.Len(t, report.Hits, 1)
		require.Equal(t, head.ContentVersionID, report.Hits[0].Node.CurrentVersionID)
		require.Equal(t, testHash(record.native), report.Hits[0].Node.BlobHash)
	}
	require.NoError(t, catalog.ValidateMetadata(t.Context()))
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

func emptyNativePackage(t *testing.T, text string) string {
	t.Helper()
	root := t.TempDir()
	volume := filepath.Join(root, "VOL001")
	require.NoError(t, os.Mkdir(volume, 0o700))
	for name, content := range map[string]string{
		"records.dat": "þDOCIDþ\x14þNATIVEþ\x14þTEXTþ\r\nþAþ\x14þempty.binþ\x14þA.txtþ\r\nþBþ\x14þlast.binþ\x14þB.txtþ\r\n",
		"empty.bin":   "", "A.txt": text, "last.bin": "last", "B.txt": "pinewood",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(volume, name), []byte(content), 0o600))
	}
	return root
}

func TestPackageImportEmptyNativeRejectsInvalidText(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{"blank": " \f", "oversized": strings.Repeat("x", 4<<20+1)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, catalog := newPackageTestServer(t)
			job := admitSuppliedTextImport(t, srv, emptyNativePackage(t, text), true)
			worker, err := processing.NewPackageImportWorker(processing.PackageImportConfig{
				Catalog: catalog.Store, Blobs: catalog.Blobs, Owner: "synthetic-worker",
			})
			require.NoError(t, err)
			_, err = worker.ProcessOnce(t.Context())
			require.ErrorContains(t, err, "exceeds publication limit")
			require.Equal(t, "failed", suppliedTextImportStatus(t, srv, job).State)
		})
	}
}

func TestPackageImportEmptyNativeSkipsOnlyItsIndex(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	root := emptyNativePackage(t, "oakwood")
	job := runSuppliedTextImport(t, srv, catalog, root, true)
	require.Equal(t, "partial", job.State)
	require.Equal(t, 2, job.Committed)
	require.Equal(t, []string{"A: supplied text not indexed because the native file is empty"}, job.Gaps)
	pkg, err := catalog.Package(t.Context(), job.PackageID)
	require.NoError(t, err)
	members, err := catalog.SnapshotMembers(t.Context(), pkg.SnapshotID, 0, 10)
	require.NoError(t, err)
	require.Len(t, members, 2)
	require.Equal(t, testHash(""), members[0].BlobSHA256)
	var texts []store.CollectionSnapshotRepresentation
	for _, member := range members {
		for _, rep := range member.Representations {
			if rep.Role == "supplied_text" {
				texts = append(texts, rep)
			}
		}
	}
	require.Len(t, texts, 2)
	require.Equal(t, testHash("oakwood"), texts[0].BlobSHA256)
	require.Equal(t, "none", texts[0].TextAuthority)
	require.Equal(t, "supplied", texts[1].TextAuthority)
	require.NoError(t, catalog.ValidateMetadata(t.Context()))
}
