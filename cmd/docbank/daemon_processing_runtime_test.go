package main

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

func TestDaemonEPUBAndPlaintextProcessing(t *testing.T) {
	for _, test := range []struct {
		name, mode       string
		discloseFilename bool
	}{
		{"exact units/disclosed", "exact units", true},
		{"exact units/withheld", "exact units", false},
		{"over units/disclosed", "over units", true},
		{"over units/withheld", "over units", false},
		{"plaintext", "plaintext", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			mode := test.mode
			cfg := modelruntimetest.EPUBRuntimeConfig(t, 500<<20, 1)
			profile := cfg.RenditionProfiles["epub"]
			profile.DiscloseFilename = test.discloseFilename
			cfg.RenditionProfiles["epub"] = profile
			profileName, filename := "epub", "book.epub"
			text := "needle " + strings.Repeat("x", 80*48-len("needle "))
			if mode == "over units" {
				text += "x"
			}
			var source bytes.Buffer
			writer := zip.NewWriter(&source)
			for _, entry := range []struct{ name, body string }{
				{"mimetype", "application/epub+zip"},
				{"META-INF/container.xml", `<container xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="book.opf"/></rootfiles></container>`},
				{"book.opf", `<package xmlns="http://www.idpf.org/2007/opf"><manifest><item id="a" href="a.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="a"/></spine></package>`},
				{"a.xhtml", `<html xmlns="http://www.w3.org/1999/xhtml"><body><p>` + text + `</p></body></html>`},
			} {
				entryWriter, err := writer.Create(entry.name)
				require.NoError(t, err)
				_, err = entryWriter.Write([]byte(entry.body))
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			if mode == "plaintext" {
				fingerprint, err := modelruntimetest.PlaintextFingerprint()
				require.NoError(t, err)
				cfg = modelruntimetest.PlaintextProcessingConfig(fingerprint)
				profileName, filename = "private-text", "ordinary.txt"
				text = "needle plaintext stays local"
				source.Reset()
				source.WriteString(text)
			}
			require.NoError(t, cfg.Validate())
			cfg.Server.APIKey = "synthetic-epub-runtime-key"
			root := t.TempDir()
			require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
			t.Setenv("DOCBANK_HOME", root)
			daemonservertest.Start(t)
			runtime := daemonservertest.WaitFor(t, root)
			daemon := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
			t.Cleanup(func() { require.NoError(t, daemon.Close()) })
			path := filepath.Join(t.TempDir(), filename)
			require.NoError(t, os.WriteFile(path, source.Bytes(), 0o600))
			mustCLI(t, "add", path, "--dest", "/books")
			node := daemonservertest.ResolveNode(t, daemon, "/books/"+filename)
			selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: profileName}
			plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
			require.NoError(t, err)
			require.Len(t, plan.Flow, 1)
			require.Equal(t, "local_process", plan.Flow[0].TrustBoundary)
			require.Equal(t, "in-process", plan.Flow[0].RuntimeDisclosure.Endpoint)
			if mode != "plaintext" {
				require.Equal(t, "epub.in-process-v1", plan.Flow[0].RuntimeDisclosure.UltimateProcessor)
				require.Equal(t, test.discloseFilename, plan.Flow[0].DiscloseFilename)
				if test.discloseFilename {
					require.Equal(t, filename, plan.Flow[0].Filename)
				} else {
					require.Empty(t, plan.Flow[0].Filename)
				}
			}
			require.True(t, plan.ConsentRequired)
			_, err = daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}, plan.ProfileFingerprint)
			require.Error(t, err)
			job, err := daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
			if mode == "over units" {
				require.ErrorContains(t, err, "rendition job is terminal")
			} else {
				require.NoError(t, err)
				// StartProcessing returns after the run's terminal status.
				status, statusErr := daemon.ProcessingStatus(t.Context(), job.ID)
				require.NoError(t, statusErr)
				require.Equal(t, "completed", status.State, "%+v", status)
			}
			original, err := daemon.VersionContent(t.Context(), selector.ContentVersionID)
			require.NoError(t, err)
			var originalBytes bytes.Buffer
			_, err = original.CopyVerified(&originalBytes)
			require.NoError(t, err)
			require.NoError(t, original.Close())
			require.Equal(t, source.Bytes(), originalBytes.Bytes())
			stream, err := daemon.RenditionForSelector(t.Context(), selector, 1<<20)
			if mode == "over units" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				var body bytes.Buffer
				_, err = stream.CopyVerified(&body)
				require.NoError(t, err)
				require.NoError(t, stream.Close())
				require.Contains(t, body.String(), text)
			}
			search, err := daemon.SearchDocuments(t.Context(), api.DocumentSearchRequest{
				Query: "needle", Mode: "lexical", Profile: profileName, Limit: 10,
				Fence: api.DocumentSourceFence{VaultUID: plan.VaultUID, ContentVersionIDs: []string{selector.ContentVersionID}},
			})
			require.NoError(t, err)
			if mode == "over units" {
				require.Empty(t, search.Results)
			} else {
				require.Len(t, search.Results, 1)
				require.Equal(t, selector.ContentVersionID, search.Results[0].ContentVersionID)
			}
		})
	}
}

func TestDaemonStartsConfiguredRenditionWorker(t *testing.T) {
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	require.NoError(t, err)
	cfg := modelruntimetest.PlaintextProcessingConfig(provider.Descriptor().Fingerprint)
	cfg.Server.APIKey = "synthetic-processing-key"
	var encoded bytes.Buffer
	require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{
		"server":             map[string]string{"api_key": cfg.Server.APIKey},
		"rendition_profiles": cfg.RenditionProfiles, "processing_profiles": cfg.ProcessingProfiles,
		"retrieval_profiles": cfg.RetrievalProfiles,
	}))
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), encoded.Bytes(), 0o600))
	t.Setenv("DOCBANK_HOME", root)
	daemonservertest.Start(t)
	runtime := daemonservertest.WaitFor(t, root)
	c := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	coverage := cliJSON[api.FormatCoverageResponse](t, "formats", "--json")
	// The daemon also registers PDF text, saved web page text, and two supplied media providers.
	assert.Len(t, coverage.GeneratedBy.BoundProviders, 5)
	assert.Contains(t, coverage.GeneratedBy.BoundProviders, provider.Descriptor().Fingerprint)

	jobs, err := c.API().ListJobs(t.Context())

	require.NoError(t, err)
	for _, job := range jobs.Items {
		if job.Name == "process:renditions" {
			require.Equal(t, "running", job.Status)
			return
		}
	}
	t.Fatal("configured rendition worker did not start")
}
