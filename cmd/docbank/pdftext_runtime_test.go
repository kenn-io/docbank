package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	vaulthome "go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/redactiontest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/safefileio"
)

func pdfTextRuntimePages(pages, textPages int) []string {
	text := make([]string, pages)
	for index := range textPages {
		text[index] = "needle synthetic PDF text"
	}
	return text
}

func TestDaemonPDFTextProcessing(t *testing.T) {
	if !packagetest.RunIsolated(t) {
		return
	}
	cfg := modelruntimetest.PDFTextRuntimeConfig(t)
	cfg.Server.APIKey = "synthetic-pdftext-key"
	home := t.TempDir()
	passwordFile := filepath.Join(home, "pdf-passwords")
	require.NoError(t, os.Chmod(filepath.Dir(passwordFile), 0o700))
	file, err := safefileio.CreatePrivateFile(passwordFile)
	require.NoError(t, err)
	_, err = file.WriteString("configured\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	cfg.Media.PDFPasswordsFile = passwordFile
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(home, cfg))
	configFile, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = fmt.Fprintf(configFile, "\n[media]\npdf_passwords_file = %q\n", passwordFile)
	require.NoError(t, err)
	require.NoError(t, configFile.Close())
	t.Setenv("DOCBANK_HOME", home)
	daemonservertest.Start(t)
	runtime := daemonservertest.WaitFor(t, home)
	daemonservertest.Settle(t)
	daemon := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	for _, test := range []struct {
		name            string
		pages, text     int
		password        string
		encrypted       bool
		requestPassword string
	}{{"born", 3, 3, "", false, ""}, {"image-only", 3, 0, "", false, ""}, {"locked", 1, 1, "open", true, "open"}, {"configured", 1, 1, "configured", true, ""}, {"owner-only", 1, 1, "", true, ""}} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), test.name+".pdf")
			data := mediatest.PDFTextPages(pdfTextRuntimePages(test.pages, test.text), false)
			if test.encrypted {
				var err error
				data, err = mediatest.EncryptPDF(t.Context(), data, test.password, "owner", 128)
				require.NoError(t, err)
			}
			query := "needle"
			require.NoError(t, os.WriteFile(path, data, 0600))
			mustCLI(t, "add", path, "--dest", "/pdfs")
			node := daemonservertest.ResolveNode(t, daemon, "/pdfs/"+test.name+".pdf")
			selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "pdf"}
			plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
			require.NoError(t, err)
			require.Equal(t, "local_process", plan.Flow[0].TrustBoundary)
			if test.requestPassword != "" {
				require.Equal(t, "pdf_password_required", plan.RenditionIneligibleReason)
			}
			job, err := daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, PDFPassword: test.requestPassword}, plan.ProfileFingerprint)
			require.NoError(t, err)
			status, err := daemon.ProcessingStatus(t.Context(), job.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", status.State)
			coverage := cliJSON[processingCoverageOutput](t, "processing", "coverage", selector.ContentVersionID, "--profile", "pdf", "--json")
			require.Equal(t, "complete", coverage.Coverage.Renditions.State)
			stream, err := daemon.RenditionForSelector(t.Context(), selector, 1<<20)
			require.NoError(t, err)
			var retained bytes.Buffer
			_, err = stream.CopyVerified(&retained)
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			_, body, err := document.ParseRenditionFrontMatterV1(retained.Bytes())
			require.NoError(t, err)
			if test.text > 0 {
				require.Contains(t, string(body), query)
				search, err := daemon.SearchDocuments(t.Context(), api.DocumentSearchRequest{Query: query, Mode: "lexical", Profile: "pdf", Limit: 10, Fence: api.DocumentSourceFence{VaultUID: plan.VaultUID, ContentVersionIDs: []string{selector.ContentVersionID}}})
				require.NoError(t, err)
				require.Len(t, search.Results, 1)
				require.Equal(t, selector.ContentVersionID, search.Results[0].ContentVersionID)
				require.NotEmpty(t, search.Results[0].Evidence)
			}
		})
	}
}

func TestDaemonStartsWithAnOutdatedPDFTextProfile(t *testing.T) {
	if !packagetest.RunIsolated(t) {
		return
	}
	cfg := modelruntimetest.PDFTextRuntimeConfig(t)
	cfg.Server.APIKey = "synthetic-pdftext-key"
	outdated := cfg.RenditionProfiles["pdf"]
	outdated.DescriptorFingerprint = strings.Repeat("0", 64)
	cfg.RenditionProfiles["pdf"] = outdated
	watch := func(name string) config.WatchConfig {
		return config.WatchConfig{Name: name, Source: t.TempDir(), Destination: "/" + name, CaptureOnChange: true, ScanInterval: config.Duration(time.Minute)}
	}
	all, routed := watch("all"), watch("routed")
	all.Profile, routed.Profiles = "pdf", config.WatchProfiles{"document": "pdf"}
	cfg.Watches = []config.WatchConfig{all, routed}
	home := t.TempDir()
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(home, cfg))
	t.Setenv("DOCBANK_HOME", home)
	daemonservertest.Start(t)
	daemonservertest.WaitFor(t, home)

	names := mustCLI(t, "processing", "profiles")
	require.NotRegexp(t, `(?m)^pdf\b`, names)
	require.Contains(t, names, "private-text")
	require.Contains(t, names, processing.PDFTextProfileName, "the built-in profile still reads PDFs")
}

func TestDaemonPDFTextSharesEngineWithRedaction(t *testing.T) {
	if !pagerender.SupportedPlatform() {
		t.Skip("page runtime requires Linux amd64")
	}
	if !packagetest.RunIsolated(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cfg := modelruntimetest.PDFTextRuntimeConfig(t)
	cfg.PageRuntime = new(redactiontest.PageProfile(t))
	cfg.Server.APIKey = "synthetic-pdftext-concurrency-key"
	home := t.TempDir()
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(home, cfg))
	var pageConfig bytes.Buffer
	require.NoError(t, toml.NewEncoder(&pageConfig).Encode(map[string]any{"page_runtime": cfg.PageRuntime}))
	file, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.Write(pageConfig.Bytes())
	require.NoError(t, err)
	require.NoError(t, file.Close())
	t.Setenv("DOCBANK_HOME", home)
	daemonservertest.Start(t)
	runtime := daemonservertest.WaitFor(t, home)
	daemonservertest.Settle(t)
	daemon := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	for _, input := range []struct {
		name string
		data []byte
	}{
		{"source.pdf", mediatest.PDFTextPages(pdfTextRuntimePages(2, 2), false)},
		{"redact.pdf", redactiontest.PDF(t, []string{"SECRET KEEP SECRET"}, "preparation")},
		{"ordinary.txt", []byte("needle plain text stays responsive")},
	} {
		path := filepath.Join(t.TempDir(), input.name)
		require.NoError(t, os.WriteFile(path, input.data, 0600))
		mustCLI(t, "add", path, "--dest", "/concurrent")
	}
	source, err := daemon.API().ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/concurrent/source.pdf"}})
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: source.ID, ContentVersionID: source.CurrentVersionID, Profile: "pdf"}
	plan, err := daemon.API().PlanDocumentProcessing(ctx, &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	stream, err := daemon.StartProcessingStream(ctx, api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()
	first, err := stream.Next()
	require.NoError(t, err)
	require.NotNil(t, first.Job)

	redactionNode, err := daemon.API().ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/concurrent/redact.pdf"}})
	require.NoError(t, err)
	prepared, err := daemon.PrepareNativePDF(ctx, processing.RedactionPreparationRequest{Selection: processingstore.PageBinding{NodeID: redactionNode.ID, Revision: redactionNode.Revision, Source: document.PageSource{VersionID: redactionNode.CurrentVersionID, SHA256: redactionNode.BlobHash, Size: redactionNode.Size}}})
	require.NoError(t, err)
	require.Equal(t, "SECRET KEEP SECRET", prepared.Map.Text)

	plain, err := daemon.API().ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/concurrent/ordinary.txt"}})
	require.NoError(t, err)
	plainSelector := api.ProcessingSelector{NodeID: plain.ID, ContentVersionID: plain.CurrentVersionID, Profile: "private-text"}
	plainPlan, err := daemon.API().PlanDocumentProcessing(ctx, &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: plainSelector}})
	require.NoError(t, err)
	plainJob, err := daemon.StartProcessing(ctx, api.StartProcessingRequest{Selector: plainSelector, PlanFingerprint: plainPlan.Fingerprint, Consent: true}, plainPlan.ProfileFingerprint)
	require.NoError(t, err)
	plainStatus, err := daemon.ProcessingStatus(ctx, plainJob.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", plainStatus.State)

	_, err = stream.Next()
	require.NoError(t, err)
	status, err := daemon.ProcessingStatus(ctx, first.Job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
}

func TestDaemonAutomaticPDFText(t *testing.T) {
	if !packagetest.RunIsolated(t) {
		return
	}
	for _, test := range []struct {
		name     string
		existing bool
	}{
		{name: "import"}, {name: "existing vault", existing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(t.TempDir(), "source.pdf")
			data := mediatest.PDFTextPages([]string{"first page", "distinctivequartz on page two"}, false)
			if test.existing {
				layout := vaulthome.Layout{Root: home}
				require.NoError(t, layout.Ensure())
				catalog, err := store.Open(t.Context(), layout.DBPath())
				require.NoError(t, err)
				blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
				require.NoError(t, err)
				written, err := blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
				require.NoError(t, err)
				encoding, err := written.EncodingName()
				require.NoError(t, err)
				directory, err := catalog.Mkdir(t.Context(), catalog.RootID(), "pdfs")
				require.NoError(t, err)
				_, err = catalog.CreateFile(t.Context(), directory.ID, "source.pdf", written.Hash, written.Size, "application/pdf", corestore.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
				require.NoError(t, err)
				require.NoError(t, blobs.Close())
				require.NoError(t, catalog.Close())
			}
			t.Setenv("DOCBANK_HOME", home)
			stop := daemonservertest.Start(t)
			defer stop()
			daemonservertest.WaitFor(t, home)
			require.NoError(t, os.WriteFile(path, data, 0600))
			if !test.existing {
				mustCLI(t, "document", "add", path, "--dest", "/pdfs")
			}
			// Drain real PDF work without making host CPU speed a correctness assertion.
			daemonservertest.Settle(t)
			out := mustCLI(t, "search", "distinctivequartz", "--mode", "lexical")
			require.Contains(t, out, "/pdfs/source.pdf")
			out = mustCLI(t, "rendition", "window", "/pdfs/source.pdf")
			require.Contains(t, out, "distinctivequartz on page two")
		})
	}
}

func TestDaemonWindowRetainedPDFProfiles(t *testing.T) {
	if !packagetest.RunIsolated(t) {
		return
	}
	fixture := newReportRenditionFixture(t)
	home := t.TempDir()
	layout := vaulthome.Layout{Root: home}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	data := mediatest.PDFTextPages([]string{""}, false)
	written, err := blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "text.pdf", written.Hash, written.Size, "application/pdf", corestore.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
	require.NoError(t, err)
	fixture.publish(t, catalog, blobs, node, document.SourceEvidenceV1{ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceComplete, Family: "pdf", UnitKind: document.EvidenceUnitPage, Units: []document.SourceEvidenceUnitV1{{Order: 0, Text: "retained distinctive text", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1}}}})
	require.NoError(t, blobs.Close())
	require.NoError(t, catalog.Close())
	var configData bytes.Buffer
	require.NoError(t, toml.NewEncoder(&configData).Encode(map[string]any{"rendition_profiles": fixture.config.RenditionProfiles, "retrieval_profiles": fixture.config.RetrievalProfiles, "processing_profiles": fixture.config.ProcessingProfiles}))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), configData.Bytes(), 0600))
	t.Setenv("DOCBANK_HOME", home)
	stop := daemonservertest.Start(t)
	defer stop()
	daemonservertest.WaitFor(t, home)
	daemonservertest.Settle(t)
	id := fmt.Sprintf("id:%d", node.ID)
	output := mustCLI(t, "rendition", "window", id, "--profile", "archive")
	require.Contains(t, output, "retained distinctive text")
}
