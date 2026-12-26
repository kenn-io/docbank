package main

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/report"
)

func TestReportCoverageOutputShowsAvailableOnlyLimits(t *testing.T) {
	var output bytes.Buffer
	summary := report.Summary{
		Terms: []report.Term{{Number: 7, Expression: "synthetic alpha"}},
		Coverage: report.Coverage{Scoped: 10, Searchable: 8, MissingText: 2,
			IncompleteFamilies: 1, FallbackDates: 3, Warnings: []string{"synthetic coverage warning"}},
		RowCoverage: []report.Coverage{{Scoped: 10, Searchable: 7, MissingText: 2}},
	}
	require.NoError(t, writeReportCoverage(&output, summary))
	require.Contains(t, output.String(), "documents in date ranges: 10; searchable: 8; missing text: 2; incomplete related-file information: 1; dates from import or recorded time: 3")
	require.Contains(t, output.String(), "counts exclude unavailable text and related-file information")
	require.Contains(t, output.String(), "term 7: 7 searchable")
	require.Contains(t, output.String(), "warning: synthetic coverage warning")
	output.Reset()
	require.NoError(t, writeReportCoverage(&output, report.Summary{State: "needs_review", UnresolvedDates: 2, ImportsOnly: true}))
	require.Contains(t, output.String(), "email attachments aren't included")
	require.Contains(t, output.String(), "Review the document dates before the report can show counts")
	require.NotContains(t, output.String(), "documents in date ranges: 0")
}

func TestReportCLIUsesDaemonThenVerifiesPacketOffline(t *testing.T) {
	for _, scope := range []string{"all", "null", "selected", "imports"} {
		t.Run(scope, func(t *testing.T) {
			_ = setupVaultHome(t)
			source := writeSourceFile(t, "synthetic-alpha.txt", "synthetic alpha")
			_, err := runCLI(t, "add", source, "--dest", "/")
			require.NoError(t, err)
			request := report.Request{Version: 1, AllDocuments: true, Timezone: "UTC",
				CoverageMode: "available_only", Terms: []report.Term{{Number: 1, Expression: "alpha",
					Syntax: "simple", Dates: report.DateRange{Start: "2026-01-01", End: "2026-12-31"}}}}
			if scope == "selected" {
				other := writeSourceFile(t, "unselected-alpha.txt", "another alpha")
				_, err = runCLI(t, "add", other, "--dest", "/")
				require.NoError(t, err)
				client, err := daemonconn.Ensure(t.Context())
				require.NoError(t, err)
				node, err := client.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/synthetic-alpha.txt"}})
				require.NoError(t, err)
				request.AllDocuments = false
				request.SelectedDocuments = &report.SelectedDocuments{Documents: []report.Identity{{NodeID: node.ID, VersionID: node.CurrentVersionID, SHA256: node.BlobHash}}}
			}
			if scope == "imports" {
				client, err := daemonconn.Ensure(t.Context())
				require.NoError(t, err)
				collections, err := client.API().ListCollections(t.Context(), &apiclient.ListCollectionsRequestOptions{})
				require.NoError(t, err)
				require.Len(t, collections.Items, 1)
				request.AllDocuments = false
				request.CollectionIDs = []string{collections.Items[0].ID}
			}
			encoded, err := json.Marshal(request)
			require.NoError(t, err)
			if scope == "null" {
				encoded = append(encoded[:len(encoded)-1], []byte(`,"selected_documents":null}`)...)
			}
			input := filepath.Join(t.TempDir(), "request.json")
			require.NoError(t, os.WriteFile(input, encoded, 0o600))
			packet := filepath.Join(t.TempDir(), "report.zip")
			output, err := runCLI(t, "search-export", "create", "--input", input, "--output", packet)
			require.NoError(t, err)
			require.Contains(t, output, "internally verified")
			if scope == "imports" {
				require.Contains(t, output, "email attachments aren't included")
			} else {
				require.NotContains(t, output, "email attachments aren't included")
			}
			_, err = runCLI(t, "search-export", "create", "--input", input, "--output", packet)
			require.ErrorContains(t, err, "--overwrite")

			if scope == "selected" {
				archive, err := zip.OpenReader(packet)
				require.NoError(t, err)
				for _, file := range archive.File {
					if file.Name == "manifest.json" {
						reader, err := file.Open()
						require.NoError(t, err)
						data, err := io.ReadAll(reader)
						require.NoError(t, err)
						require.NoError(t, reader.Close())
						var manifest struct {
							Request report.Request `json:"request"`
						}
						require.NoError(t, json.Unmarshal(data, &manifest))
						require.Equal(t, request.SelectedDocuments, manifest.Request.SelectedDocuments)
					}
				}
				require.NoError(t, archive.Close())
			}
			// The next commands must work with no path to a running vault.
			t.Setenv("DOCBANK_HOME", filepath.Join(t.TempDir(), "not-a-vault"))
			output, err = runCLI(t, "search-export", "verify", packet)
			require.NoError(t, err)
			require.Contains(t, output, "internally consistent: true; source verified: false")
			csvPath := filepath.Join(t.TempDir(), "hits.csv")
			_, err = runCLI(t, "search-export", "csv", packet, "--output", csvPath)
			require.NoError(t, err)
			content, err := os.ReadFile(csvPath)
			require.NoError(t, err)
			require.Contains(t, string(content), "Unique Families")
			require.Contains(t, string(content), "alpha")
			rows, err := csv.NewReader(bytes.NewReader(content)).ReadAll()
			require.NoError(t, err)
			require.Len(t, rows, 2)
			require.Equal(t, "1", rows[1][3])

			// Changed report bytes are an integrity finding, not a general failure.
			original, err := os.ReadFile(packet)
			require.NoError(t, err)
			archive, err := zip.NewReader(bytes.NewReader(original), int64(len(original)))
			require.NoError(t, err)
			var edited bytes.Buffer
			writer := zip.NewWriter(&edited)
			for _, file := range archive.File {
				reader, err := file.Open()
				require.NoError(t, err)
				data, err := io.ReadAll(reader)
				require.NoError(t, err)
				if file.Name == "hits.csv" {
					data = append(data, '9')
				}
				entry, err := writer.Create(file.Name)
				require.NoError(t, err)
				_, err = entry.Write(data)
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			offset, err := archive.File[0].DataOffset()
			require.NoError(t, err)
			flipped := bytes.Clone(original)
			flipped[offset+4] ^= 0xff
			for name, data := range map[string][]byte{"edited": edited.Bytes(), "flipped": flipped} {
				require.NoError(t, os.WriteFile(packet, data, 0o600))
				for _, args := range [][]string{{"verify", packet}, {"csv", packet, "--output", csvPath, "--overwrite"}} {
					_, err = runCLI(t, append([]string{"search-export"}, args...)...)
					require.Equal(t, exitIntegrity, commandExitCode(err, true), "%s %s: %v", name, args[0], err)
				}
			}
		})
	}
}
