package main

import (
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/productionstore"
)

func TestPackageImportRejectsInvalidIDBeforeConnecting(t *testing.T) {
	setupFakeDaemonWithVaultHandler(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s", r.URL.Path)
		http.NotFound(w, r)
	})
	for _, action := range []string{"status", "cancel"} {
		_, err := runCLI(t, "package", "import", action, "bad-id")
		assert.ErrorContains(t, err, "operation ID must be a UUID")
	}
}

func TestLabelsLookupShowsStampedSourcePageAndVersion(t *testing.T) {
	version := uuid.NewString()
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/packages/label-candidates", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.PackageLabelCandidatePage{Items: []productionstore.PackageLabelRow{{
			Label: "ACME000002", Provenance: "assigned", LabelSet: "set", OccurrenceID: "occurrence", ContentVersionID: version, PageNumber: 2,
		}}}))
	})
	out, err := runCLI(t, "labels", "lookup", "ACME000002")
	require.NoError(t, err)
	require.Equal(t, "\"ACME000002\"\tassigned\t\"set\"\t\toccurrence\tpage 2\t"+version+"\n", out)
}

func TestPackageReceiptsCLITextContinuation(t *testing.T) {
	packageID := uuid.NewString()
	cursor := strings.Repeat("a", 64)
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/packages/by-id/"+packageID+"/receipts", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.PackageReceiptPage{Items: []productionstore.PackageCommittedReceipt{{RowID: cursor, RowOrdinal: 1, ContentVersionID: "version-1", LoadFile: "records.dat"}}, Limit: 1, NextAfterRowID: cursor}))
	})
	out, err := runCLI(t, "package", "receipts", packageID)
	require.NoError(t, err)
	require.Equal(t, "1\t"+cursor+"\tversion-1\t\"records.dat\"\nnext_after_row_id: "+cursor+"\n", out)
}

func TestPackagePreflightCLIUsesDaemonAndReturnsTypedResult(t *testing.T) {
	dataRoot := setupVaultHome(t)
	root := t.TempDir()
	const documentID = "DOC-\x1b[31mFORGED\x1b[0m"
	const loadFile = "a\u202e.dat"
	const label = "EXT\x1b]0;FORGED\x07"
	const labelSet = "sender\tset\rFORGED\b\u009b"
	pdf, err := os.ReadFile(filepath.Join("..", "..", "document", "testdata", "scanassessment", "blank.pdf"))
	require.NoError(t, err)
	files := map[string][]byte{
		"VOL001/DATA/" + loadFile:  []byte("þDOCIDþ\x14þNATIVEþ\x14þBEGBATESþ\x14þLABELSETþ\r\nþ" + documentID + "þ\x14þNATIVES/DOC-A.pdfþ\x14þ" + label + "þ\x14þ" + labelSet + "þ\r\n"),
		"VOL001/DATA/a.opt":        []byte(documentID + ",VOL001,IMAGES/DOC-A.tif,Y,1,,\r\n"),
		"VOL001/IMAGES/DOC-A.tif":  []byte("synthetic-image"),
		"VOL001/NATIVES/DOC-A.pdf": pdf,
	}
	for name, contents := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, contents, 0o600))
	}
	mappingPath := filepath.Join(root, "mapping.json")
	require.NoError(t, os.WriteFile(mappingPath, []byte(`{"contract":"loadfile-mapping/v1","columns":[{"source":"DOCID","source_ordinal":0,"canonical":"loadfile.document.id"},{"source":"NATIVE","source_ordinal":1,"canonical":"loadfile.file.native"},{"source":"BEGBATES","source_ordinal":2,"canonical":"loadfile.label.begin"},{"source":"LABELSET","source_ordinal":3,"canonical":"loadfile.label.set"}]}`), 0o600))
	out, err := runCLI(t, "package", "preflight", root, "--profile", "dat-concordance-v1", "--page-map-profile", "opt-pagecount5-v1", "--encoding", "utf-8", "--map", mappingPath, "--json")
	require.NoError(t, err)
	var result api.PackagePreflight
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.Equal(t, 1, result.Records)
	assert.False(t, result.Blocking)
	resetFlags(rootCmd)
	var stdout, stderr strings.Builder
	code := runProcess([]string{"package", "import", result.PreflightID, "--name", "synthetic-package",
		"--into", "relative", "--json"}, &stdout, &stderr)
	require.Equal(t, exitUsage, code, stderr.String())
	require.Contains(t, stderr.String(), "package import --help")
	require.NotContains(t, stderr.String(), "daemon status")

	operation := uuid.NewString()
	out, err = runCLI(t, "package", "import", result.PreflightID, "--name", "synthetic-package",
		"--operation-id", operation, "--index-supplied-text", "--json")
	require.NoError(t, err)
	var job api.PackageImportJob
	require.NoError(t, json.Unmarshal([]byte(out), &job))
	assert.Equal(t, operation, job.OperationID)
	assert.Equal(t, 1, job.Total)
	out, err = runCLI(t, "package", "import", "status", operation, "--json")
	require.NoError(t, err)
	var status api.PackageImportJob
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	assert.Equal(t, job.JobID, status.JobID)
	daemonservertest.Settle(t)
	out, err = runCLI(t, "package", "import", "status", operation, "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	require.Equal(t, "complete", status.State)

	out, err = runCLI(t, "package", "list", "--limit", "50", "--json")
	require.NoError(t, err)
	var packages api.PackagePage
	require.NoError(t, json.Unmarshal([]byte(out), &packages))
	require.Len(t, packages.Items, 1)
	assert.Equal(t, status.PackageID, packages.Items[0].PackageID)

	out, err = runCLI(t, "package", "show", status.PackageID, "--json")
	require.NoError(t, err)
	var detail api.PackageDetail
	require.NoError(t, json.Unmarshal([]byte(out), &detail))
	assert.Equal(t, status.PackageID, detail.PackageID)
	t.Run("export destinations", func(t *testing.T) {
		destination := filepath.Join(t.TempDir(), "export.zip")
		require.NoError(t, os.WriteFile(destination, []byte("replace me"), 0o600))
		_, err := runCLI(t, "package", "export", detail.SnapshotID, destination, "--profile", "export-csv-natives-v1", "--overwrite")
		require.NoError(t, err)
		archive, err := os.ReadFile(destination)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(archive), "PK"))

		nested := filepath.Join(dataRoot, "blobs", "synthetic-authority")
		require.NoError(t, os.WriteFile(nested, []byte("synthetic authority"), 0o600))
		destinations := []string{filepath.Join(dataRoot, "docbank.db"), nested}
		link := filepath.Join(t.TempDir(), "vault-link")
		if err := os.Symlink(dataRoot, link); err == nil {
			destinations = append(destinations, filepath.Join(link, "docbank.db"))
		} else {
			t.Logf("symlink case unavailable: %v", err)
		}
		for _, destination := range destinations {
			before, err := os.ReadFile(destination)
			require.NoError(t, err)
			_, err = runCLI(t, "package", "export", detail.SnapshotID, destination, "--profile", "export-csv-natives-v1", "--overwrite")
			require.ErrorContains(t, err, "outside the Docbank data directory")
			after, err := os.ReadFile(destination)
			require.NoError(t, err)
			require.Equal(t, before, after)
		}
	})

	out, err = runCLI(t, "package", "members", status.PackageID, "--limit", "50", "--json")
	require.NoError(t, err)
	var members api.PackageMemberPage
	require.NoError(t, json.Unmarshal([]byte(out), &members))
	require.Len(t, members.Items, 1)
	require.NotEmpty(t, members.Items[0].RowID)
	assert.Equal(t, documentID, members.Items[0].DisplayName)

	out, err = runCLI(t, "package", "receipts", status.PackageID, "--limit", "50", "--json")
	require.NoError(t, err)
	var receipts api.PackageReceiptPage
	require.NoError(t, json.Unmarshal([]byte(out), &receipts))
	require.Equal(t, 50, receipts.Limit)
	require.Len(t, receipts.Items, 1)
	item := receipts.Items[0]
	require.Equal(t, members.Items[0].RowID, item.RowID)
	require.Equal(t, members.Items[0].ContentVersionID, item.ContentVersionID)

	out, err = runCLI(t, "package", "receipts", status.PackageID, "--after-row-id", item.RowID, "--json")
	require.NoError(t, err)
	var end api.PackageReceiptPage
	require.NoError(t, json.Unmarshal([]byte(out), &end))
	require.Equal(t, item.RowID, end.AfterRowID)
	require.Empty(t, end.Items)
	_, err = runCLI(t, "package", "receipts", status.PackageID, "--limit", "10")
	require.ErrorContains(t, err, "--limit must be 50, 100, or 250")

	out, err = runCLI(t, "package", "record", status.PackageID, item.RowID, "--json")
	require.NoError(t, err)
	var record api.PackageRecord
	require.NoError(t, json.Unmarshal([]byte(out), &record))
	assert.Equal(t, members.Items[0].RowID, record.RowID)
	assert.Equal(t, loadFile, record.LoadFile)
	var senderRow loadfile.Record
	require.NoError(t, json.Unmarshal(record.RawJSON, &senderRow))
	assert.Equal(t, documentID, senderRow.DocID)

	out, err = runCLI(t, "labels", "lookup", label, "--package", status.PackageID, "--json")
	require.NoError(t, err)
	var labels api.PackageLabelCandidatePage
	require.NoError(t, json.Unmarshal([]byte(out), &labels))
	require.Len(t, labels.Items, 1)
	assert.Equal(t, label, labels.Items[0].Label)
	assert.Equal(t, labelSet, labels.Items[0].LabelSet)

	for _, test := range []struct {
		name  string
		args  []string
		want  string
		lines int
	}{
		{"members", []string{"package", "members", status.PackageID}, `"DOC-\x1b[31mFORGED\x1b[0m"`, 1},
		{"receipts", []string{"package", "receipts", status.PackageID}, "2\t" + item.RowID + "\t" + item.ContentVersionID + "\t" + `"a\u202e.dat"`, 1},
		{"record", []string{"package", "record", status.PackageID, record.RowID}, `"a\u202e.dat"`, 2},
		{"labels", []string{"labels", "lookup", label, "--package", status.PackageID}, `"EXT\x1b]0;FORGED\a"` + "\treceived\t" + `"sender\tset\rFORGED\b\u009b"`, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			out, err := runCLI(t, test.args...)
			require.NoError(t, err)
			assert.Contains(t, out, test.want)
			assert.Equal(t, test.lines, strings.Count(out, "\n"))
			assert.False(t, strings.ContainsAny(out, "\x1b\a\r\b\u009b\u202e"), "unescaped terminal controls: %q", out)
		})
	}
}

func TestWritePackageImportFailure(t *testing.T) {
	previous := packageImportJSON
	t.Cleanup(func() { packageImportJSON = previous })
	packageImportJSON = false
	var out strings.Builder
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	job := &api.PackageImportJob{OperationID: "operation", State: "failed", Total: 2}
	const summary = "import operation: failed (0/2, gaps=0)\n"
	require.NoError(t, writePackageImport(cmd, job))
	require.Equal(t, summary, out.String())

	out.Reset()
	job.FailureCode = "source_changed"
	job.FailureHint = "The package source or its accessibility changed after preflight. Check the source, then run a fresh preflight."
	require.NoError(t, writePackageImport(cmd, job))
	require.Equal(t, summary+"reason: source_changed\nhint: "+job.FailureHint+"\n", out.String())

	out.Reset()
	packageImportJSON = true
	require.NoError(t, writePackageImport(cmd, job))
	var status api.PackageImportJob
	require.NoError(t, json.Unmarshal([]byte(out.String()), &status))
	require.Equal(t, *job, status)
}

func TestPackagePreflightCLIRequiresDeclaredCodec(t *testing.T) {
	_, err := runCLI(t, "package", "preflight", "container-id")
	require.ErrorContains(t, err, "--profile is required")
}

func TestPackagePreflightSourceMakesDirectoryAbsolute(t *testing.T) {
	workingDirectory, err := os.Getwd()
	require.NoError(t, err)
	reference, err := packagePreflightSource(".")
	require.NoError(t, err)
	assert.Equal(t, workingDirectory, reference)
}

func TestPackagePreflightSourceRejectsMissingPathAndFile(t *testing.T) {
	root := t.TempDir()
	_, err := packagePreflightSource(filepath.Join(root, "missing"))
	require.ErrorIs(t, err, os.ErrNotExist)
	path := filepath.Join(root, "source.txt")
	require.NoError(t, os.WriteFile(path, []byte("synthetic"), 0o600))
	_, err = packagePreflightSource(path)
	require.ErrorContains(t, err, "must be a directory")
}

func TestPackagePreflightCLIShowsWarnings(t *testing.T) {
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.PackagePreflight{
			PreflightID: uuid.NewString(), DiagnosticCount: 5,
			Diagnostics: []api.PackageDiagnostic{
				{Severity: "warning", Detail: "Map the original files."},
				{Severity: "warning", Detail: "Map the \x1b[2Jtext files."},
			},
		}))
	})
	out, err := runCLI(t, "package", "preflight", t.TempDir(), "--profile", "dat-concordance-v1", "--encoding", "utf-8")
	require.NoError(t, err)
	require.Contains(t, out, "blocking=false\nwarning: Map the original files.\nwarning: Map the \\x1b[2Jtext files.\n3 more diagnostics not shown")
}
