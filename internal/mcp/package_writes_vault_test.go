package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/productionstore"
)

func TestPackageWritesAndImportStatusAgainstARealVault(t *testing.T) {
	f := newNativeExportFixture(t)

	root := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.Mkdir(root, 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(root, "VOL001"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "package.dat"),
		[]byte("þDOCIDþ\x14þNATIVEþ\r\nþDOC-Aþ\x14þA.txtþ\r\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "A.txt"), []byte("synthetic native"), 0o600))
	preflight, err := f.connection.API().CreatePackagePreflight(t.Context(), &apiclient.CreatePackagePreflightRequestOptions{
		Body: &api.PackagePreflightRequest{SourceKind: "root", SourceRef: root, Profile: "dat-concordance-v1", Encoding: "utf-8"},
	})
	require.NoError(t, err)
	job, err := f.connection.API().CreatePackageImport(t.Context(), &apiclient.CreatePackageImportRequestOptions{
		Body: &api.PackageImportRequest{PreflightID: preflight.PreflightID, Into: "/", Name: "synthetic-package", OperationID: uuid.New().String()},
	})
	require.NoError(t, err)
	writer := newServerWithOptionsAndDaemon(testImplementation(),
		ServerOptions{AllowProcessing: true, AllowPackageWrites: true}, f.lease)
	response := exchangeRaw(t, writer, requestFor("tools/call", map[string]any{
		"name": "assign_package_custodian", "arguments": map[string]any{
			"package_id": job.PackageID, "raw_label": "Synthetic MCP custodian", "if_match_revision": 1,
		},
	}))
	require.NotEqual(t, true, decodeResult(t, response)["isError"])
	assignments, _, err := f.catalog.Custodians(t.Context(), peoplestore.CustodianScope{Kind: "package", PackageID: job.PackageID}, false, 10, 0)
	require.NoError(t, err)
	require.Len(t, assignments, 1)
	assert.Equal(t, "Synthetic MCP custodian", assignments[0].RawLabel)
	assert.Equal(t, "operator_assigned", assignments[0].Basis)

	bates := exchangeRaw(t, writer, requestFor("tools/call", map[string]any{
		"name": "ensure_bates_namespace", "arguments": map[string]any{"prefix": "CASE", "padding": 6},
	}))
	require.NotEqual(t, true, decodeResult(t, bates)["isError"])
	namespaces, _, _, err := f.catalog.BatesNamespaces(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, namespaces, 1)
	assert.Equal(t, "CASE", namespaces[0].Prefix)

	processing := exchangeRaw(t, writer, requestFor("tools/call", map[string]any{
		"name": "start_processing", "arguments": processingToolArguments(testProcessingPlanFingerprint),
	}))
	assert.Equal(t, "plan_changed", objectField(t, decodeResult(t, processing), "structuredContent")["code"])

	claimed, err := f.catalog.ClaimPackageImportJob(t.Context(), "synthetic-worker", time.Minute)
	require.NoError(t, err)
	_, err = f.catalog.ReleasePackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token, productionstore.PackageImportStorageFull)
	require.NoError(t, err)
	server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, f.lease)
	readStatus := func() map[string]any {
		result := callToolResult(t, server, "get_package_import", map[string]any{"operation_id": job.OperationID})
		return objectField(t, result, "structuredContent")
	}
	status := readStatus()
	require.Equal(t, "queued", status["state"])
	require.Equal(t, "storage_full", status["failure_code"])
	require.Equal(t, "The last attempt ran out of disk space. Free space on the vault and temporary-file drives. Docbank retries automatically.", status["failure_hint"])

	claimed, err = f.catalog.ClaimPackageImportJob(t.Context(), "synthetic-worker", time.Minute)
	require.NoError(t, err)
	f.catalog.RememberPackageImportFailure(claimed, productionstore.PackageImportAttemptFailed)
	status = readStatus()
	require.Equal(t, "running", status["state"])
	require.Equal(t, "attempt_failed", status["failure_code"])
	require.Contains(t, status["failure_hint"], "If a disk is full, free space.")

	previous := claimed
	claimed, err = f.catalog.ClaimPackageImportJob(t.Context(), "synthetic-worker", time.Minute)
	require.NoError(t, err)
	f.catalog.RememberPackageImportFailure(previous, productionstore.PackageImportStorageFull)
	require.Empty(t, readStatus()["failure_hint"], "a late failure from the previous claim must not describe the retry")

	_, err = f.catalog.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token, "failed", productionstore.PackageImportSourceChanged, "", nil)
	require.NoError(t, err)
	status = readStatus()
	require.Equal(t, "failed", status["state"])
	require.Equal(t, "source_changed", status["failure_code"])
	require.Equal(t, "The package source or its accessibility changed after preflight. Check the source, then run a fresh preflight.", status["failure_hint"])
}
