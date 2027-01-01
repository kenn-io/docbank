package mcp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/pdfproduction"
)

func TestExportToolsRejectWrongFileTypes(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	var requests atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer daemon.Close()
	f := reviewedBatesInputs(t, pdfproduction.QualifiedRecipe().WriterVersion)
	cover := recipientPackageArguments(t, f)
	for name, args := range map[string]map[string]any{
		"prepare_native_pdf":             {"vault_id": renderTestVault, "node_id": 1, "content_version_id": testBatesSnapshotID, "blob_hash": strings.Repeat("a", 64), "size": 1},
		"resolve_native_pdf":             {"vault_id": renderTestVault, "preparation_path": f.paths["preparation_path"], "masks_path": f.paths["masks_path"]},
		"render_native_pdf":              unnumberedTestArguments(f, ""),
		"export_recipient_package":       recipientPackageArguments(t, f),
		"export_recipient_package/cover": cover,
		"download_export":                {"job_id": testBatesSnapshotID, "overwrite": true},
		"download_report":                {"report_id": strings.Repeat("a", 48), "overwrite": true},
		"export_load_file_package":       {"snapshot_id": testBatesSnapshotID, "profile_id": "export-csv-natives-v1", "overwrite": true},
	} {
		t.Run(name, func(t *testing.T) {
			tool, _, isCover := strings.Cut(name, "/")
			dst := filepath.Join(t.TempDir(), "output.txt")
			field := "destination_path"
			if isCover {
				field = "cover_sheet_path"
			}
			args[field] = dst
			if args["overwrite"] == true {
				require.NoError(t, os.WriteFile(dst, []byte("original"), 0600))
			}
			server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{
				AllowPackageWrites: true, AllowExportWrites: true, AllowReportWrites: true,
			}, exportTestLease(t, daemon.URL))
			raw := exchangeRaw(t, server, requestFor("tools/call", map[string]any{"name": tool, "arguments": args}))
			require.Zero(t, requests.Swap(0))
			rpcErr := decodeWireError(t, raw)
			require.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
			if tool == "export_recipient_package" {
				require.Contains(t, rpcErr.Message, field)
			}
			if args["overwrite"] == true {
				data, err := os.ReadFile(dst)
				require.NoError(t, err)
				require.Equal(t, "original", string(data))
			} else {
				require.NoFileExists(t, dst)
			}
		})
	}
}
