package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/pdfproduction"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/productionstore"
)

func TestRecipientSelection(t *testing.T) {
	t.Parallel()
	const document = `{"allocation_id":"11111111-1111-4111-8111-111111111111","preparation":"prep.json","masks":"masks.json","review":"review.json"}`
	valid := `{"contract":"native-pdf-recipient-selection/v1","documents":[` + document + `]}`
	for name, data := range map[string]string{
		"valid":                valid,
		"unknown":              strings.Replace(valid, `"contract":`, `"extra":1,"contract":`, 1),
		"duplicate key":        strings.Replace(valid, `"contract":`, `"contract":"x","contract":`, 1),
		"null":                 strings.Replace(valid, `"prep.json"`, `null`, 1),
		"empty":                strings.Replace(valid, document, "", 1),
		"duplicate allocation": strings.Replace(valid, document, document+","+document, 1),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "selection.json")
			require.NoError(t, os.WriteFile(path, []byte(data), 0600))
			selection, err := daemonconn.ReadRecipientSelection(t.Context(), path)
			if name != "valid" {
				require.Error(t, err)
				if name == "empty" {
					require.ErrorIs(t, err, processing.ErrRecipientPackageInvalid)
				}
				require.Equal(t, 2, commandExitCode(recipientCLIError(err), false))
				return
			}
			require.NoError(t, err)
			require.Equal(t, filepath.Join(filepath.Dir(path), "prep.json"), selection.Documents[0].Preparation)
		})
	}
}

func TestRecipientPackageRequiresFullPDFVerification(t *testing.T) {
	if runRedactionVerificationInSubprocess(t) {
		return
	}
	f := newRedactionVerifyFixture(t)
	recipe, err := processing.BuildNumberedRecipe(uuid.New(), productionstore.BatesNamespace{NamespaceID: uuid.New().String(), Prefix: "Q", Padding: 6}, 1, f.review)
	require.NoError(t, err)
	presentation, err := recipe.Presentation()
	require.NoError(t, err)
	for _, scenario := range []string{"valid", "wrong visible number", "unsupported verifier"} {
		t.Run(scenario, func(t *testing.T) {
			pdf := redactionVerifyPDF(t, f.review, presentation, scenario)
			recorded := recipe
			if scenario == "unsupported verifier" {
				recorded.Renderer.WriterVersion = "future-writer"
			}
			receipt := numberedDownloadReceipt(t, recorded, pdf)
			var contentRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/content") {
					contentRequests.Add(1)
					_, _ = w.Write(pdf)
				} else {
					_ = json.MarshalWrite(w, receipt)
				}
			}))
			defer server.Close()
			client := daemonconn.New(server.URL, "synthetic-key")
			defer func() { _ = client.Close() }()
			selection := daemonconn.RecipientSelection{Contract: "native-pdf-recipient-selection/v1", Documents: []daemonconn.RecipientPackageInput{{AllocationID: receipt.AllocationID, Preparation: f.args[2], Masks: f.args[3], Review: f.args[4]}}}
			checked, err := daemonconn.PreflightRecipientPackage(t.Context(), client, selection)
			if scenario == "unsupported verifier" {
				require.Equal(t, exitGeneral, commandExitCode(recipientCLIError(err), true))
				require.ErrorIs(t, err, pdfproduction.ErrVerifierVersion)
				require.Zero(t, contentRequests.Load())
				return
			}
			require.NoError(t, err)
			require.Equal(t, processing.RecipientPackageFile{
				Path: "VOL001/TEXT/000001.txt", Size: 23, SHA256: redactionPDFHash([]byte("[REDACTED] KEEP SECRET\f")),
			}, checked.Documents[0].Text)
			destination := filepath.Join(t.TempDir(), "recipient.zip")
			cmd := newRedactionPackageCommand()
			cmd.SetOut(io.Discard)
			err = publishRecipientPackage(t.Context(), cmd, destination, "", true, client, checked)
			require.EqualValues(t, 1, contentRequests.Load())
			if scenario == "valid" {
				require.NoError(t, err)
				require.FileExists(t, destination)
			} else {
				require.Equal(t, exitIntegrity, commandExitCode(recipientCLIError(err), true))
				require.NoFileExists(t, destination)
				entries, err := os.ReadDir(filepath.Dir(destination))
				require.NoError(t, err)
				require.Empty(t, entries)
			}
		})
	}
}

func TestRecipientPackageCoverSheet(t *testing.T) {
	if runRedactionVerificationInSubprocess(t) {
		return
	}
	f := newRedactionVerifyFixture(t)
	recipe, err := processing.BuildNumberedRecipe(uuid.New(), productionstore.BatesNamespace{NamespaceID: uuid.New().String(), Prefix: "Q", Padding: 6}, 1, f.review)
	require.NoError(t, err)
	presentation, err := recipe.Presentation()
	require.NoError(t, err)

	for _, scenario := range []string{"json", "text", "integrity_failure"} {
		t.Run(scenario, func(t *testing.T) {
			verifyScenario := "valid"
			if scenario == "integrity_failure" {
				verifyScenario = "wrong visible number"
			}
			pdf := redactionVerifyPDF(t, f.review, presentation, verifyScenario)
			receipt := numberedDownloadReceipt(t, recipe, pdf)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/content") {
					_, _ = w.Write(pdf)
				} else {
					_ = json.MarshalWrite(w, receipt)
				}
			}))
			defer server.Close()
			client := daemonconn.New(server.URL, "synthetic-key")
			defer func() { _ = client.Close() }()
			selection := daemonconn.RecipientSelection{Contract: "native-pdf-recipient-selection/v1", Documents: []daemonconn.RecipientPackageInput{{AllocationID: receipt.AllocationID, Preparation: f.args[2], Masks: f.args[3], Review: f.args[4]}}}
			checked, err := daemonconn.PreflightRecipientPackage(t.Context(), client, selection)
			require.NoError(t, err)

			outDir := t.TempDir()
			destination := filepath.Join(outDir, "recipient.zip")
			coverPath := filepath.Join(outDir, "delivery-cover.md")
			var stdout bytes.Buffer
			cmd := newRedactionPackageCommand()
			cmd.SetOut(&stdout)
			err = publishRecipientPackage(t.Context(), cmd, destination, coverPath, scenario == "json", client, checked)
			if scenario == "integrity_failure" {
				require.Equal(t, exitIntegrity, commandExitCode(recipientCLIError(err), true))
				require.NoFileExists(t, destination)
				require.NoFileExists(t, coverPath)
				entries, err := os.ReadDir(outDir)
				require.NoError(t, err)
				require.Empty(t, entries)
				return
			}
			require.NoError(t, err)
			zipBytes, err := os.ReadFile(destination)
			require.NoError(t, err)
			coverBytes, err := os.ReadFile(coverPath)
			require.NoError(t, err)
			zipSum := sha256.Sum256(zipBytes)
			coverSum := sha256.Sum256(coverBytes)
			coverText := string(coverBytes)
			require.Contains(t, coverText, "- **Archive:** `recipient.zip`\n")
			require.Contains(t, coverText, "- **Archive SHA-256:** `"+hex.EncodeToString(zipSum[:])+"`\n")
			require.Contains(t, coverText, "`Q000001`")
			require.NotContains(t, coverText, f.args[2])
			require.NotContains(t, coverText, f.args[3])
			require.NotContains(t, coverText, f.args[4])

			if scenario == "json" {
				var res recipientPackageResult
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &res))
				require.NotNil(t, res.CoverSheet)
				require.Equal(t, coverPath, res.CoverSheet.Destination)
				require.Equal(t, int64(len(coverBytes)), res.CoverSheet.Size)
				require.Equal(t, hex.EncodeToString(coverSum[:]), res.CoverSheet.SHA256)
			} else {
				require.Contains(t, stdout.String(), "Cover sheet saved to "+coverPath)
				require.Contains(t, stdout.String(), hex.EncodeToString(coverSum[:]))
			}
		})
	}
}

func TestRecipientPackageCoverSheetFlagValidation(t *testing.T) {
	homeDir := filepath.Join(t.TempDir(), "home")
	t.Setenv("DOCBANK_HOME", homeDir)
	require.NoError(t, os.MkdirAll(homeDir, 0700))

	selectionPath := filepath.Join(t.TempDir(), "selection.json")
	require.NoError(t, os.WriteFile(selectionPath, []byte(`{"contract":"native-pdf-recipient-selection/v1","documents":[{"allocation_id":"11111111-1111-4111-8111-111111111111","preparation":"prep.json","masks":"masks.json","review":"review.json"}]}`), 0600))

	outDir := t.TempDir()
	existingCover := filepath.Join(outDir, "existing.md")
	require.NoError(t, os.WriteFile(existingCover, []byte("keep me"), 0600))
	existingZIP := filepath.Join(outDir, "existing.zip")
	require.NoError(t, os.WriteFile(existingZIP, []byte("keep me"), 0600))

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"empty cover sheet flag", []string{selectionPath, filepath.Join(outDir, "a.zip"), "--cover-sheet="}, "--cover-sheet must not be empty"},
		{"same as zip destination", []string{selectionPath, filepath.Join(outDir, "same.zip"), "--cover-sheet", filepath.Join(outDir, "same.zip")}, "must differ from the recipient ZIP path"},
		{"existing cover sheet", []string{selectionPath, filepath.Join(outDir, "b.zip"), "--cover-sheet", existingCover}, "cover sheet destination " + strconv.Quote(existingCover) + " already exists; choose a path that does not exist"},
		{"existing zip", []string{selectionPath, existingZIP}, "recipient destination " + strconv.Quote(existingZIP) + " already exists; choose a path that does not exist"},
		{"inside docbank home", []string{selectionPath, filepath.Join(outDir, "c.zip"), "--cover-sheet", filepath.Join(homeDir, "cover.md")}, "cover sheet destination must be outside the Docbank data directory"},
		{"invalid archive name", []string{selectionPath, filepath.Join(outDir, " leading.zip"), "--cover-sheet", filepath.Join(outDir, "d.md")}, "invalid archive name for cover sheet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newRedactionPackageCommand()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tc.args)
			err := cmd.ExecuteContext(t.Context())
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, exitUsage, commandExitCode(err, false))
		})
	}
	for _, path := range []string{existingCover, existingZIP} {
		kept, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "keep me", string(kept))
	}
}
