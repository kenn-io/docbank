package main

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
)

func TestRenditionWindowPreflight(t *testing.T) {
	home := filepath.Join(t.TempDir(), "absent")
	t.Setenv("DOCBANK_HOME", home)
	for _, flags := range [][]string{
		{"--version", "bad"}, {"--profile", ""}, {"--attachment", ""},
		{"--attachment", strings.Repeat("A", 64)}, {"--offset", "1"},
		{"--offset", "-1"}, {"--offset", "2147483648"},
		{"--max-chars", "0"}, {"--max-chars", "16001"},
	} {
		args := []string{"rendition", "window", "id:42", "--version", processingTestVersionID,
			"--profile", "archive"}
		_, err := runCLI(t, append(args, flags...)...)
		require.Error(t, err)
		require.Equal(t, exitUsage, commandExitCode(err, true), flags)
		require.NoDirExists(t, home)
	}
	_, err := runCLI(t, "rendition", "window", "relative", "--version", processingTestVersionID,
		"--profile", "archive")
	require.Equal(t, exitUsage, commandExitCode(err, true))
	require.NoDirExists(t, home)
}

func TestRenditionWindowCatalogBounds(t *testing.T) {
	for _, test := range []struct {
		name, path, filename string
		bad                  bool
	}{
		{"depth boundary", "/" + strings.Repeat("d/", 255) + "f", "f", false},
		{"depth exceeded", "/" + strings.Repeat("d/", 256) + "f", "f", true},
		{"path boundary", "/" + strings.Repeat("d", 16381) + "/f", "f", false},
		{"path exceeded", "/" + strings.Repeat("d", 16382) + "/f", "f", true},
		{"unicode name boundary", "/" + strings.Repeat("界", 255), strings.Repeat("界", 255), false},
		{"unicode name exceeded", "/" + strings.Repeat("界", 256), strings.Repeat("界", 256), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := checkWindowCatalogBounds(api.Node{Path: test.path, Name: test.filename})
			if !test.bad {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "catalog")
			require.NotContains(t, err.Error(), "refresh")
			require.NotContains(t, err.Error(), "stale")
			require.Equal(t, exitGeneral, commandExitCode(err, true))
		})
	}
}

func windowTestServer(t *testing.T, handle func(http.ResponseWriter, *http.Request) bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/processing/profiles" {
			assert.Equal(t, "true", r.URL.Query().Get("include_configured"))
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/nodes/42":
			assert.NoError(t, json.MarshalWrite(w, api.Node{ID: 42, Kind: "file", MimeType: "application/pdf", Name: "notes.pdf", Path: "/notes.pdf", CurrentVersionID: processingTestVersionID, Revision: 1, BlobHash: modelruntimetest.SHA256Hex("source"), Size: 100}))
		case "GET /api/v1/vault":
			assert.NoError(t, json.MarshalWrite(w, api.VaultIdentity{VaultID: inspectionTestVaultID}))
		default:
			if !handle(w, r) {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestRenditionWindowCLI(t *testing.T) {
	for _, scenario := range []string{"discovery", "pinned zero", "pinned continuation",
		"wrong build", "wrong profile", "pinned wrong profile", "missing profile", "stale"} {
		t.Run(scenario, func(t *testing.T) {
			profile, attachment, build := modelruntimetest.SHA256Hex("profile"), modelruntimetest.SHA256Hex("attachment"), modelruntimetest.SHA256Hex("build")
			options := renditionWindowOptions{selector: nodeSelector{id: 42},
				version: uuid.MustParse(processingTestVersionID), profile: "archive", maxChars: 3, asJSON: true}
			if strings.HasPrefix(scenario, "pinned") {
				options.attachment = attachment
			}
			if scenario == "pinned continuation" {
				options.offset = 1
			}
			var summaryCalls, windowCalls int
			server := windowTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/processing/profiles":
					profiles := []api.ProcessingProfileSummary{}
					if scenario != "missing profile" {
						profiles = append(profiles, api.ProcessingProfileSummary{Name: "archive", Fingerprint: profile})
					}
					assert.NoError(t, json.MarshalWrite(w, profiles))
				case "POST /api/v1/documents/resolve":
					summaryCalls++
					var request api.DocumentSummaryResolveRequest
					assert.NoError(t, json.UnmarshalRead(r.Body, &request))
					assert.Equal(t, []api.DocumentIdentity{{NodeID: 42,
						ContentVersionID: processingTestVersionID, Path: "/notes.pdf"}}, request.Identities)
					if scenario == "stale" {
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"status":409,"code":"stale_version"}`))
						return true
					}
					assert.NoError(t, json.MarshalWrite(w, api.DocumentSummaryResolveResponse{
						Items: []api.DocumentSummary{{NodeID: 42, ContentVersionID: processingTestVersionID,
							Name: "notes.pdf", Path: "/notes.pdf", ModifiedAt: "2026-10-04T12:00:00Z",
							ActiveRenditions: []api.DocumentRenditionIdentity{
								{ProfileFingerprint: modelruntimetest.SHA256Hex("other"), AttachmentID: modelruntimetest.SHA256Hex("other"), BuildID: build},
								{ProfileFingerprint: profile, AttachmentID: attachment, BuildID: build},
							}}}}))
				case "POST /api/v1/renditions/windows":
					windowCalls++
					var request api.RenditionWindowRequest
					assert.NoError(t, json.UnmarshalRead(r.Body, &request))
					assert.Equal(t, api.RenditionWindowRequest{VaultID: inspectionTestVaultID,
						NodeID: 42, ContentVersionID: processingTestVersionID, AttachmentID: attachment,
						Offset: options.offset, MaxChars: 3}, request)
					result := api.RenditionTextWindow{VaultID: inspectionTestVaultID, NodeID: 42,
						ContentVersionID: processingTestVersionID, AttachmentID: attachment,
						BuildID: build, ProfileFingerprint: profile, Checksum: modelruntimetest.SHA256Hex("artifact"),
						MediaType: "text/markdown", Text: "é界🙂", RequestedOffset: options.offset,
						ActualStart: options.offset, ActualEnd: options.offset + 3,
						NextOffset: options.offset + 3, ResponseBytes: 9}
					if scenario == "wrong build" {
						result.BuildID = modelruntimetest.SHA256Hex("wrong")
					}
					if strings.Contains(scenario, "wrong profile") {
						result.ProfileFingerprint = modelruntimetest.SHA256Hex("wrong")
					}
					assert.NoError(t, json.MarshalWrite(w, result))
				default:
					return false
				}
				return true
			})
			c := daemonconn.New(server.URL, "test-key")
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			cmd, output := processingTestCommand()
			err := runRenditionWindow(cmd, c, options)
			if strings.Contains(scenario, "wrong") || scenario == "stale" || scenario == "missing profile" {
				require.Error(t, err)
				require.Empty(t, output.String())
				if scenario == "pinned wrong profile" {
					require.Equal(t, exitNotFound, commandExitCode(err, true))
				}
				if scenario == "stale" {
					require.ErrorContains(t, err, "refresh")
					require.Zero(t, windowCalls)
				}
				if scenario == "missing profile" {
					require.ErrorContains(t, err, "configured or executable")
					require.Zero(t, summaryCalls)
				}
				return
			}
			require.NoError(t, err)
			var result api.RenditionTextWindow
			require.NoError(t, json.Unmarshal(output.Bytes(), &result))
			require.Equal(t, "é界🙂", result.Text)
			require.Equal(t, options.offset+3, result.NextOffset)
			if options.attachment != "" {
				require.Zero(t, summaryCalls)
			} else {
				require.Equal(t, 1, summaryCalls)
			}
		})
	}
}

func TestRenditionWindowOutput(t *testing.T) {
	options := renditionWindowOptions{profile: "archive", maxChars: 3}
	window := api.RenditionTextWindow{NodeID: 42, ContentVersionID: processingTestVersionID,
		AttachmentID: modelruntimetest.SHA256Hex("attachment"), Text: "é界🙂", ActualStart: 1, ActualEnd: 4, NextOffset: 4}
	cmd, output := processingTestCommand()
	require.NoError(t, writeRenditionWindow(cmd.OutOrStdout(), options, window))
	require.Contains(t, output.String(), "[1, 4)")
	require.Contains(t, output.String(), "é界🙂")
	require.Contains(t, output.String(), "docbank rendition window id:42 --version "+
		processingTestVersionID+" --attachment "+window.AttachmentID+
		" --offset 4 --max-chars 3")
	output.Reset()
	window.EOF = true
	require.NoError(t, writeRenditionWindow(cmd.OutOrStdout(), options, window))
	require.NotContains(t, output.String(), "Next window:")
	failure := errors.New("closed output")
	w := reportTestWriter(func([]byte) (int, error) { return 0, failure })
	require.ErrorIs(t, writeRenditionWindow(w, options, window), failure)
	require.ErrorIs(t, writeProcessingCoverage(w, processingTestVersionID, "archive", api.CoverageReport{}),
		failure)
}

func TestRenditionWindowProfileSelection(t *testing.T) {
	const imported = processing.SuppliedDocumentProfileName
	supplied, err := processing.SuppliedDocumentFingerprint("application/pdf")
	require.NoError(t, err)
	fingerprint := func(name string) string {
		if name == imported {
			return supplied
		}
		return modelruntimetest.SHA256Hex(name)
	}
	for _, tc := range []struct {
		name    string
		states  map[string]string
		unnamed string
		want    string
		code    int
		wantErr []string
	}{
		{name: "prefer imported text", states: map[string]string{imported: "ready", "zeta": "ready"}, want: imported},
		{name: "empty skipped", states: map[string]string{"alpha": "verified_empty", "zeta": "ready"}, want: "zeta"},
		{name: "built-in page text yields", states: map[string]string{processing.WebPageTextProfileName: "ready", "zeta": "ready"}, want: "zeta"},
		{name: "built-in page text alone", states: map[string]string{processing.WebPageTextProfileName: "ready", "alpha": "verified_empty"}, want: processing.WebPageTextProfileName},
		{name: "none", states: map[string]string{"alpha": "verified_empty"}, code: exitNotFound, wantErr: []string{"no readable rendition is currently available"}},
		{name: "too large", states: map[string]string{"zeta": "rendition_text_too_large"}, want: "zeta"},
		{name: "ambiguous", states: map[string]string{"zeta": "ready", "alpha": "ready"}, code: exitUsage, wantErr: []string{"multiple readable profiles; choose", "--profile alpha", "--profile zeta"}},
		{name: "ambiguous unnamed profile", states: map[string]string{"zeta": "ready", "alpha": "ready"}, unnamed: "alpha", code: exitUsage, wantErr: []string{"multiple readable profiles; choose", "--profile zeta", "8ed3f6ad685b959ead7022518e1af76cd816f8e8ec7ccdda1ed4018e8f2223f8: --attachment 9332f63c73e34a574a9a905a7f5ae18b17b5d7d3ba1589df7d9ba5ae1be0804b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var profiles []api.ProcessingProfileSummary
			var renditions []api.DocumentRenditionIdentity
			var windowCalls int
			for _, name := range []string{"zeta", "alpha", processing.WebPageTextProfileName, imported} {
				if _, ok := tc.states[name]; ok {
					if name != tc.unnamed && name != imported {
						profiles = append(profiles, api.ProcessingProfileSummary{Name: name, Fingerprint: modelruntimetest.SHA256Hex(name)})
					}
					renditions = append(renditions, api.DocumentRenditionIdentity{ProfileFingerprint: fingerprint(name), AttachmentID: modelruntimetest.SHA256Hex(name + "attachment"), BuildID: modelruntimetest.SHA256Hex(name + "build")})
				}
			}
			server := windowTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/processing/profiles":
					assert.NoError(t, json.MarshalWrite(w, profiles))
				case "POST /api/v1/documents/resolve":
					assert.NoError(t, json.MarshalWrite(w, api.DocumentSummaryResolveResponse{Items: []api.DocumentSummary{{NodeID: 42, ContentVersionID: processingTestVersionID, Name: "notes.pdf", Path: "/notes.pdf", ModifiedAt: "2026-10-04T12:00:00Z", ActiveRenditions: renditions}}}))
				case "POST /api/v1/renditions/text":
					var request struct {
						Profile        string `json:"profile"`
						ExactRendition bool   `json:"exact_rendition"`
						Observed       struct {
							AttachmentID       string `json:"attachment_id"`
							BuildID            string `json:"build_id"`
							ProfileFingerprint string `json:"profile_fingerprint"`
						} `json:"observed"`
					}
					assert.NoError(t, json.UnmarshalRead(r.Body, &request))
					name := ""
					for candidate := range tc.states {
						if fingerprint(candidate) == request.Observed.ProfileFingerprint {
							name = candidate
						}
					}
					state, ok := tc.states[name]
					assert.True(t, ok)
					assert.Empty(t, request.Profile)
					assert.True(t, request.ExactRendition)
					assert.Equal(t, modelruntimetest.SHA256Hex(name+"attachment"), request.Observed.AttachmentID)
					assert.Equal(t, modelruntimetest.SHA256Hex(name+"build"), request.Observed.BuildID)
					if state == "rendition_text_too_large" {
						w.WriteHeader(http.StatusRequestEntityTooLarge)
						_, _ = w.Write([]byte(`{"status":413,"code":"rendition_text_too_large"}`))
					} else {
						receipt := apiclient.RenditionTextReceipt{
							State:        apiclient.RenditionTextReceiptState(state),
							Source:       apiclient.RenditionTextSource{NodeID: 42, Revision: 1, VersionID: processingTestVersionID, BlobHash: modelruntimetest.SHA256Hex("source"), Size: 100, MediaType: "application/pdf"},
							Profile:      apiclient.RenditionTextProfile{Name: name, Configuration: apiclient.RenditionTextProfileConfigurationConfigured, Fingerprint: request.Observed.ProfileFingerprint},
							AttachmentID: request.Observed.AttachmentID, BuildID: request.Observed.BuildID,
						}
						if name == imported {
							receipt.SuppliedBy = new("scanner")
						}
						if state == "ready" {
							receipt.Artifact = &apiclient.RenditionTextArtifact{ID: "artifact_" + modelruntimetest.SHA256Hex("artifact"), Sha256: modelruntimetest.SHA256Hex("artifact"), Size: 9, MediaType: "text/markdown; charset=utf-8"}
						}
						assert.NoError(t, json.MarshalWrite(w, receipt))
					}
				case "POST /api/v1/renditions/windows":
					windowCalls++
					var request api.RenditionWindowRequest
					assert.NoError(t, json.UnmarshalRead(r.Body, &request))
					assert.Equal(t, modelruntimetest.SHA256Hex(tc.want+"attachment"), request.AttachmentID)
					assert.NoError(t, json.MarshalWrite(w, api.RenditionTextWindow{VaultID: inspectionTestVaultID, NodeID: 42, ContentVersionID: processingTestVersionID, AttachmentID: request.AttachmentID, BuildID: modelruntimetest.SHA256Hex(tc.want + "build"), ProfileFingerprint: fingerprint(tc.want), Checksum: modelruntimetest.SHA256Hex("artifact"), MediaType: "text/markdown", Text: "page text", ActualEnd: 9, NextOffset: 9, ResponseBytes: 9, EOF: true}))
				default:
					return false
				}
				return true
			})
			c := daemonconn.New(server.URL, "test-key")
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			cmd, output := processingTestCommand()
			options := renditionWindowOptions{selector: nodeSelector{id: 42}, maxChars: 8000}
			err := runRenditionWindow(cmd, c, options)
			if tc.code != 0 {
				require.Error(t, err)
				require.Zero(t, windowCalls)
				require.Equal(t, tc.code, commandExitCode(err, true))
				for _, want := range tc.wantErr {
					require.Contains(t, err.Error(), want)
				}
				return
			}
			require.NoError(t, err)
			require.Contains(t, output.String(), "profile: \""+tc.want+"\"")
			require.Contains(t, output.String(), "page text")
		})
	}
}
