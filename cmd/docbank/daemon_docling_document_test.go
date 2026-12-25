package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/ingest"
)

func doclingDocumentProcessingConfig(t *testing.T, endpoint string) (config.Config, document.RenditionDescriptor) {
	t.Helper()
	cfg, _ := doclingASRProcessingConfig(t, endpoint)
	descriptor, err := docling.DocumentDescriptor(document.RenditionTrustOperatorNetwork)
	require.NoError(t, err)
	profile := cfg.RenditionProfiles["asr"]
	profile.AdapterContract = config.DoclingDocumentAdapterContract
	profile.MaxTranscriptChars = 0
	profile.RequestedArtifacts = []string{string(document.EvidenceArtifactMarkdown), string(document.EvidenceArtifactStructured)}
	profile.DescriptorFingerprint = descriptor.Fingerprint
	profile.DisclosureFingerprint = docling.DocumentDisclosureFingerprint(descriptor, endpoint, profile.DeploymentFingerprint)
	delete(cfg.RenditionProfiles, "asr")
	cfg.RenditionProfiles["documents"] = profile
	processing := cfg.ProcessingProfiles["asr"]
	processing.Rendition = "documents"
	delete(cfg.ProcessingProfiles, "asr")
	cfg.ProcessingProfiles["documents"] = processing
	return cfg, descriptor
}

func doclingTestPDFPages(pageCount int) []byte {
	kids := make([]string, 0, pageCount)
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", ""}
	for index := range pageCount {
		kids = append(kids, fmt.Sprintf("%d 0 R", index+3))
		objects = append(objects, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 16 16] >>")
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pageCount)
	return mediatest.PDFObjects("synthetic page-bound test", objects)
}

// doclingTestScanPDF is a one-page PDF painted by a single image stream.
func doclingTestScanPDF(entries string, image []byte) []byte {
	const content = "q 612 0 0 792 0 0 cm /Im Do Q"
	return mediatest.PDFObjects("synthetic scan", []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /XObject << /Im 4 0 R >> >> /Contents 5 0 R >>",
		fmt.Sprintf("<< /Type /XObject /Subtype /Image %s /Length %d >>\nstream\n%s\nendstream", entries, len(image), image),
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
	})
}

// doclingTestJBIG2 is an embedded JBIG2 page of 8×2 pixels with one
// MMR-coded generic region: a black row over a white row.
var doclingTestJBIG2 = []byte{
	0, 0, 0, 0, 48, 0, 1, 0, 0, 0, 19, 0, 0, 0, 8, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
	0, 0, 0, 1, 39, 0, 1, 0, 0, 0, 23, 0, 0, 0, 8, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0x26, 0xA2, 0x99, 0x86, 0xE0,
}

// doclingTestJPX is a JPEG 2000 codestream header declaring a 64×48 RGB image.
var doclingTestJPX = []byte{
	0xFF, 0x4F, 0xFF, 0x51, 0, 47, 0, 0, 0, 0, 0, 64, 0, 0, 0, 48, 0, 0, 0, 0, 0, 0, 0, 0,
	0, 0, 0, 64, 0, 0, 0, 48, 0, 0, 0, 0, 0, 0, 0, 0, 0, 3, 7, 1, 1, 7, 1, 1, 7, 1, 1,
}

type doclingTestZIPEntry struct{ name, body string }

func doclingTestZIP(t *testing.T, entries []doclingTestZIPEntry) []byte {
	t.Helper()
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for _, entry := range entries {
		method := zip.Deflate
		if entry.name == "mimetype" {
			// ODF puts the uncompressed type first so ingest can sniff it on any host.
			method = zip.Store
		}
		file, err := archive.CreateHeader(&zip.FileHeader{Name: entry.name, Method: method})
		require.NoError(t, err)
		_, err = file.Write([]byte(entry.body))
		require.NoError(t, err)
	}
	require.NoError(t, archive.Close())
	return data.Bytes()
}

func doclingTestPPTX(t *testing.T, slideCount int) []byte {
	t.Helper()
	entries := []doclingTestZIPEntry{
		{name: "[Content_Types].xml", body: `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/></Types>`},
		{name: "ppt/presentation.xml", body: `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`},
	}
	for index := 1; index <= slideCount; index++ {
		entries = append(entries, doclingTestZIPEntry{
			name: fmt.Sprintf("ppt/slides/slide%d.xml", index),
			body: `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`,
		})
	}
	return doclingTestZIP(t, entries)
}

func doclingTestXLSX(t *testing.T, sheetCount int) []byte {
	t.Helper()
	entries := []doclingTestZIPEntry{
		{name: "[Content_Types].xml", body: `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`},
		{name: "xl/workbook.xml", body: `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`},
	}
	for index := 1; index <= sheetCount; index++ {
		entries = append(entries, doclingTestZIPEntry{
			name: fmt.Sprintf("xl/worksheets/sheet%d.xml", index),
			body: `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`,
		})
	}
	return doclingTestZIP(t, entries)
}

func TestExecutableProcessingProfilesRegistersDoclingDocument(t *testing.T) {
	cfg, descriptor := doclingDocumentProcessingConfig(t, "http://127.0.0.1:5001")
	require.NoError(t, cfg.Validate())
	profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.NoError(t, err)
	require.Equal(t, descriptor, profiles["documents"].RenditionProvider.Descriptor())
	disclosure := profiles["documents"].RenditionDisclosure
	require.Equal(t, config.DoclingDocumentAdapterContract, disclosure.ImmediateProcessor)
	require.Equal(t, descriptor.ID, disclosure.UltimateProcessor)
	require.Equal(t, cfg.RenditionProfiles["documents"].Runtime.Endpoint, disclosure.Endpoint)
}

func TestExternalRenditionRuntimeAuthority(t *testing.T) {
	for _, adapter := range []struct {
		name      string
		configure func(*testing.T) (config.Config, document.RenditionDescriptor)
	}{
		{"Docling", func(t *testing.T) (config.Config, document.RenditionDescriptor) {
			t.Helper()
			return doclingDocumentProcessingConfig(t, "http://127.0.0.1:5001")
		}},
		{"Mistral", mistralOCRProcessingConfig},
	} {
		t.Run(adapter.name, func(t *testing.T) {
			for _, test := range []struct {
				name   string
				mutate func(*config.Config)
				want   string
			}{
				{"descriptor drift", func(cfg *config.Config) {
					p := cfg.RenditionProfiles["documents"]
					p.DescriptorFingerprint = strings.Repeat("0", 64)
					cfg.RenditionProfiles["documents"] = p
				}, "expected descriptor_fingerprint"},
				{"descriptor ID drift", func(cfg *config.Config) {
					p := cfg.RenditionProfiles["documents"]
					p.DescriptorID = "other.provider"
					if adapter.name == "Mistral" {
						p.DescriptorFingerprint = strings.Repeat("0", 64)
					}
					cfg.RenditionProfiles["documents"] = p
				}, "expected descriptor_id"},
			} {
				t.Run(test.name, func(t *testing.T) {
					cfg, _ := adapter.configure(t)
					test.mutate(&cfg)
					_, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
					require.ErrorContains(t, err, test.want)
				})
			}
			if adapter.name == "Mistral" {
				t.Run("reuse", func(t *testing.T) {
					cfg, _ := mistralOCRProcessingConfig(t)
					other := cfg.RenditionProfiles["documents"]
					runtime := *other.Runtime
					other.Runtime = &runtime
					manifest, err := os.ReadFile(runtime.CapabilityManifest)
					require.NoError(t, err)
					runtime.CapabilityManifest = filepath.Join(t.TempDir(), "other.json")
					require.NoError(t, os.WriteFile(runtime.CapabilityManifest, manifest, 0600))
					cfg.RenditionProfiles["other"] = other
					processing := cfg.ProcessingProfiles["documents"]
					processing.Rendition = "other"
					cfg.ProcessingProfiles["other"] = processing
					profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
					require.NoError(t, err)
					require.Same(t, profiles["documents"].RenditionProvider, profiles["other"].RenditionProvider)
				})
				return
			}
			for _, test := range []struct {
				name   string
				mutate func(*config.Config)
				want   string
			}{
				{"deployment drift", func(cfg *config.Config) {
					p := cfg.RenditionProfiles["documents"]
					p.DeploymentFingerprint = strings.Repeat("0", 64)
					cfg.RenditionProfiles["documents"] = p
				}, "disclosure fingerprint"},
				{"missing binding", func(cfg *config.Config) { cfg.CredentialBindings = nil }, "credential binding"},
			} {
				t.Run(test.name, func(t *testing.T) {
					cfg, _ := adapter.configure(t)
					test.mutate(&cfg)
					_, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
					require.ErrorContains(t, err, test.want)
				})
			}
			t.Run("staged runtime", func(t *testing.T) {
				cfg, _ := adapter.configure(t)
				cfg.ProcessingProfiles = nil
				profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
				require.NoError(t, err)
				require.Empty(t, profiles)
			})
			t.Run("reuse and conflict", func(t *testing.T) {
				cfg, _ := adapter.configure(t)
				cfg.RenditionProfiles["copy"] = cfg.RenditionProfiles["documents"]
				second := cfg.ProcessingProfiles["documents"]
				second.Rendition = "copy"
				second.MaxDocumentChars--
				cfg.ProcessingProfiles["copy"] = second
				profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
				require.NoError(t, err)
				require.Same(t, profiles["documents"].RenditionProvider, profiles["copy"].RenditionProvider)
				p := cfg.RenditionProfiles["copy"]
				p.Runtime = new(*p.Runtime)
				p.Runtime.RequestTimeout = config.Duration(2 * time.Second)
				cfg.RenditionProfiles["copy"] = p
				_, err = executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
				require.ErrorContains(t, err, "conflicts with another profile")
			})
		})
	}
}

func TestDoclingDocumentRuntimeBounds(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*config.Config)
		want   string
	}{
		{"endpoint drift", func(cfg *config.Config) {
			cfg.RenditionProfiles["documents"].Runtime.Endpoint = "http://127.0.0.2:5001"
		}, "disclosure fingerprint"},
		{"upload limit", func(cfg *config.Config) {
			p := cfg.RenditionProfiles["documents"]
			p.MaxDocumentBytes = docling.MaxDocumentBytes + 1
			cfg.RenditionProfiles["documents"] = p
		}, "execution bounds"},
		{"response limit", func(cfg *config.Config) {
			p := cfg.RenditionProfiles["documents"]
			p.MaxResponseBytes = docling.MaxResponseBytes + 1
			cfg.RenditionProfiles["documents"] = p
		}, "execution bounds"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, _ := doclingDocumentProcessingConfig(t, "http://127.0.0.1:5001")
			test.mutate(&cfg)
			_, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestDaemonDoclingDocumentProcessing(t *testing.T) {
	word := func(target string) []byte {
		return doclingTestZIP(t, []doclingTestZIPEntry{
			{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`},
			{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><w:body><w:p><w:hyperlink r:id="rId1"><w:r><w:t>Report</w:t></w:r></w:hyperlink></w:p></w:body></w:document>`},
			{"word/_rels/document.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/hyperlink" TargetMode="External" Target="` + target + `"/></Relationships>`},
		})
	}
	odf := func(kind, body string) []byte {
		data := doclingTestZIP(t, []doclingTestZIPEntry{
			{"mimetype", "application/vnd.oasis.opendocument." + kind},
			{"META-INF/manifest.xml", `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"/>`},
			{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0" xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0" xmlns:xlink="http://www.w3.org/1999/xlink" xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0"><office:body>` + body + `</office:body></office:document-content>`},
		})
		// Sniff without an extension so the host MIME registry cannot mask a bad fixture.
		require.Equal(t, "application/vnd.oasis.opendocument."+kind, ingest.DetectMIME("", data[:min(len(data), ingest.MIMESniffBytes(""))]))
		return data
	}
	for _, test := range []struct {
		name             string
		descriptor       func(document.RenditionTrustBoundary) (document.RenditionDescriptor, error)
		review           bool
		filename         string
		source           []byte
		disclose         bool
		failure          string
		maxResponseBytes int64
		maxUnits         int
	}{
		{name: "filename withheld"},
		{name: "plain text", filename: "report.txt", source: []byte("Synthetic source text\n")},
		{name: "PNG image", filename: "report.png", source: mediatest.PNG(2, 2, color.White)},
		{name: "scanned JPEG PDF", filename: "scan.pdf", source: mediatest.PDFTextPages([]string{""}, false)},
		{name: "scanned JBIG2 PDF", filename: "scan.pdf", source: doclingTestScanPDF("/Width 8 /Height 2 /ColorSpace /DeviceGray /BitsPerComponent 1 /Filter /JBIG2Decode", doclingTestJBIG2)},
		{name: "scanned JPEG 2000 PDF", filename: "scan.pdf", source: doclingTestScanPDF("/Width 64 /Height 48 /Filter /JPXDecode", doclingTestJPX)},
		{name: "filename disclosed", disclose: true},
		{name: "large response limit", maxResponseBytes: docling.MaxResponseBytes},
		{name: "PDF pages exceed max units", filename: "report.pdf", source: doclingTestPDFPages(2), disclose: true, maxUnits: 1, failure: "max-units"},
		{name: "PPTX slides exceed max units", filename: "deck.pptx", source: doclingTestPPTX(t, 2), disclose: true, maxUnits: 1, failure: "max-units"},
		{name: "XLSX sheets exceed max units", filename: "book.xlsx", source: doclingTestXLSX(t, 2), disclose: true, maxUnits: 1, failure: "max-units"},
		{name: "DOCX web link", filename: "report.docx", source: word("https://example.invalid/report")},
		{name: "DOCX file link", filename: "report.docx", source: word("file:///example.docx"), review: true},
		{name: "ODT needs capable deployment", filename: "report.odt", source: odf("text", `<office:text/>`), failure: "unsupported"},
		{name: "ODT email", filename: "report.odt", descriptor: docling.OpenDocumentDescriptor, source: odf("text", `<office:text><text:p><text:a xlink:href="mailto:test@example.invalid">Report</text:a></text:p></office:text>`)},
		{name: "ODS linked image", filename: "report.ods", descriptor: docling.OpenDocumentDescriptor, review: true, source: odf("spreadsheet", `<office:spreadsheet><table:table><table:table-row><table:table-cell><draw:frame><draw:image xlink:href="https://example.invalid/picture.png"/></draw:frame></table:table-cell></table:table-row></table:table></office:spreadsheet>`)},
		{name: "ODP needs Impress support", filename: "deck.odp", descriptor: docling.OpenDocumentDescriptor, source: odf("presentation", `<office:presentation><draw:page/></office:presentation>`), failure: "unsupported"},
		{name: "ODP web link", filename: "deck.odp", descriptor: docling.ImpressDescriptor, source: odf("presentation", `<office:presentation><draw:page><draw:a xlink:href="https://example.invalid/report"><draw:frame/></draw:a></draw:page></office:presentation>`)},
		{name: "ODP linked image", filename: "deck.odp", descriptor: docling.ImpressDescriptor, review: true, source: odf("presentation", `<office:presentation><draw:page><draw:frame><draw:image xlink:href="https://example.invalid/picture.png"/></draw:frame></draw:page></office:presentation>`)},
		{name: "ODP slides exceed max units", filename: "deck.odp", descriptor: docling.ImpressDescriptor, maxUnits: 1, failure: "max-units", source: odf("presentation", `<office:presentation><draw:page/><draw:page/></office:presentation>`)},
		{name: "redirect refused", failure: "redirect"},
		{name: "missing secret", failure: "secret"},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := test.source
			if source == nil {
				source = mediatest.PDF()
			}
			filename := test.filename
			if filename == "" {
				filename = "report.pdf"
			}
			var requests, submissions, redirects atomic.Int32
			destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				redirects.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(destination.Close)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, "synthetic-document-key", r.Header.Get("X-Api-Key"))
				if test.failure == "redirect" {
					http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/v1/convert/file/async":
					assert.Equal(t, http.MethodPost, r.Method)
					r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
					reader, err := r.MultipartReader()
					if !assert.NoError(t, err) {
						return
					}
					form, err := reader.ReadForm(1 << 20)
					if !assert.NoError(t, err) {
						return
					}
					defer func() { assert.NoError(t, form.RemoveAll()) }()
					if !assert.Len(t, form.File["files"], 1) {
						return
					}
					header := form.File["files"][0]
					file, err := header.Open()
					if !assert.NoError(t, err) {
						return
					}
					defer func() { assert.NoError(t, file.Close()) }()
					uploaded, err := io.ReadAll(file)
					if !assert.NoError(t, err) {
						return
					}
					assert.Equal(t, source, uploaded)
					if test.disclose {
						assert.Equal(t, filename, header.Filename)
					} else if filename == "deck.odp" {
						assert.Equal(t, "document.odp", header.Filename)
						assert.Equal(t, "application/vnd.oasis.opendocument.presentation", header.Header.Get("Content-Type"))
					} else if ext := filepath.Ext(filename); ext == ".odt" || ext == ".ods" {
						assert.Equal(t, "document"+ext, header.Filename)
					} else {
						assert.NotEqual(t, filename, header.Filename)
					}
					assert.ElementsMatch(t, []string{"md", "json"}, form.Value["to_formats"])
					submissions.Add(1)
					_, err = io.WriteString(w, `{"task_id":"synthetic-task","task_type":"convert","task_status":"pending"}`)
					assert.NoError(t, err)
				case "/v1/status/poll/synthetic-task":
					_, err := io.WriteString(w, `{"task_id":"synthetic-task","task_type":"convert","task_status":"success"}`)
					assert.NoError(t, err)
				case "/v1/result/synthetic-task":
					err := json.MarshalWrite(w, map[string]any{"document": map[string]any{
						"filename": filename, "md_content": "# Synthetic needle report\n", "json_content": map[string]any{
							"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}},
							"texts": []any{map[string]any{"text": "Synthetic needle report", "prov": []any{map[string]any{"page_no": 1}}}},
						}}, "status": "success", "errors": []any{}})
					assert.NoError(t, err)
				default:
					t.Errorf("unexpected provider route %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(provider.Close)
			cfg, _ := doclingDocumentProcessingConfig(t, provider.URL)
			p := cfg.RenditionProfiles["documents"]
			if test.descriptor != nil {
				descriptor, err := test.descriptor(document.RenditionTrustOperatorNetwork)
				require.NoError(t, err)
				p.DescriptorFingerprint = descriptor.Fingerprint
				p.DisclosureFingerprint = docling.DocumentDisclosureFingerprint(descriptor, provider.URL, p.DeploymentFingerprint)
			}
			p.DiscloseFilename = test.disclose
			if test.maxResponseBytes > 0 {
				p.MaxResponseBytes = test.maxResponseBytes
			}
			if test.maxUnits > 0 {
				p.MaxUnits = test.maxUnits
			}
			cfg.RenditionProfiles["documents"] = p
			require.NoError(t, cfg.Validate())
			cfg.Server.APIKey = "synthetic-document-daemon-key"
			secret := "synthetic-document-key"
			if test.failure == "secret" {
				secret = ""
			}
			t.Setenv("DOCBANK_TEST_DOCLING_KEY", secret)
			root := t.TempDir()
			require.NoError(t, writeDaemonASRConfig(root, cfg))
			t.Setenv("DOCBANK_HOME", root)
			startServe(t)
			runtime := waitForDaemon(t, root)
			daemon := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
			t.Cleanup(func() { require.NoError(t, daemon.Close()) })
			path := filepath.Join(t.TempDir(), filename)
			require.NoError(t, os.WriteFile(path, source, 0o600))
			mustCLI(t, "add", path, "--dest", "/documents")
			node := resolveNode(t, daemon, "/documents/"+filename)
			selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "documents"}
			plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
			require.NoError(t, err)
			require.Len(t, plan.Flow, 1)
			require.Equal(t, "operator_network", plan.Flow[0].TrustBoundary)
			require.Equal(t, config.DoclingDocumentAdapterContract, plan.Flow[0].RuntimeDisclosure.ImmediateProcessor)
			require.Equal(t, provider.URL, plan.Flow[0].RuntimeDisclosure.Endpoint)
			require.Equal(t, test.disclose, plan.Flow[0].DiscloseFilename)
			require.Equal(t, p.DeploymentFingerprint, plan.Flow[0].RuntimeDisclosure.Deployment)
			require.True(t, plan.ConsentRequired)
			wantIneligible := map[string]string{"max-units": "semantic_units_exceeded", "unsupported": "unsupported_media_type"}[test.failure]
			if test.review {
				wantIneligible = "office_external_reference"
			}
			require.Equal(t, wantIneligible, plan.RenditionIneligibleReason)
			require.Zero(t, requests.Load(), "ingest and planning must not call Docling")
			_, err = daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, AllowOfficeExternalReferences: test.review}, plan.ProfileFingerprint)
			require.Error(t, err)
			require.Zero(t, requests.Load(), "no consent must prevent egress")
			// StartProcessing returns after the run's terminal status.
			job, err := daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
			if wantIneligible != "" {
				require.ErrorContains(t, err, "422 rendition_source_ineligible")
				require.Zero(t, requests.Load(), "local inspection must reject the document before provider egress")
				require.Zero(t, redirects.Load(), "a rejected source must not follow provider redirects")
				if !test.review {
					return
				}
				job, err = daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, AllowOfficeExternalReferences: true}, plan.ProfileFingerprint)
			}
			wantState := "completed"
			if test.failure != "" {
				wantState = "failed"
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NotEmpty(t, job.ID)
			status, err := daemon.ProcessingStatus(t.Context(), job.ID)
			require.NoError(t, err)
			require.Equal(t, wantState, status.State, "%+v", status)
			require.Zero(t, redirects.Load(), "redirect destination must never receive the upload or key")
			original, err := daemon.VersionContent(t.Context(), selector.ContentVersionID)
			require.NoError(t, err)
			var originalBytes bytes.Buffer
			_, err = original.CopyVerified(&originalBytes)
			require.NoError(t, err)
			require.NoError(t, original.Close())
			require.Equal(t, source, originalBytes.Bytes())
			rendition, err := daemon.RenditionForSelector(t.Context(), selector, 1<<20)
			if test.failure != "" {
				require.Error(t, err)
				if test.failure == "secret" || test.failure == "max-units" {
					require.Zero(t, requests.Load(), "a local preflight check must reject the document before provider egress")
				}
				return
			}
			require.NoError(t, err)
			var body bytes.Buffer
			_, err = rendition.CopyVerified(&body)
			require.NoError(t, err)
			require.NoError(t, rendition.Close())
			require.Contains(t, body.String(), "Synthetic needle report")
			require.EqualValues(t, 1, submissions.Load())
			search, err := daemon.SearchDocuments(t.Context(), api.DocumentSearchRequest{Query: "needle", Mode: "lexical", Profile: "documents", Limit: 10,
				Fence: api.DocumentSourceFence{VaultUID: plan.VaultUID, ContentVersionIDs: []string{selector.ContentVersionID}}})
			require.NoError(t, err)
			require.Len(t, search.Results, 1)
			require.Equal(t, selector.ContentVersionID, search.Results[0].ContentVersionID)
		})
	}
}

func TestDaemonResumesDoclingTask(t *testing.T) {
	const child = "DOCBANK_TEST_DOCLING_CHILD"
	if os.Getenv(child) == "1" {
		startServe(t)
		settleDaemon(t)
		t.Fatal("expected interruption during polling")
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonStartTimeout)
	defer cancel()
	var uploads, polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/convert/file/async":
			uploads.Add(1)
			_, _ = io.WriteString(w, `{"task_id":"saved-task","task_type":"convert","task_status":"pending"}`)
		case "/v1/status/poll/saved-task":
			if polls.Add(1) == 1 {
				cancel()
				<-r.Context().Done()
				return
			}
			_, _ = io.WriteString(w, `{"task_id":"saved-task","task_type":"convert","task_status":"success"}`)
		case "/v1/result/saved-task":
			_, _ = io.WriteString(w, `{"document":{"filename":"scan.pdf","md_content":"needle","json_content":{"schema_name":"DoclingDocument","version":"1.7.0","pages":{"1":{}},"texts":[{"text":"needle","prov":[{"page_no":1}]}]}},"status":"success","errors":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg, _ := doclingDocumentProcessingConfig(t, server.URL)
	cfg.Server.APIKey = "synthetic-document-daemon-key"
	inbox, root := t.TempDir(), t.TempDir()
	cfg.Watches = []config.WatchConfig{{Name: "inbox", Source: inbox, Destination: "/inbox", Profile: "documents", CaptureOnChange: true, ScanInterval: config.Duration(time.Hour)}}
	t.Setenv("DOCBANK_TEST_DOCLING_KEY", "synthetic-document-key")
	t.Setenv("DOCBANK_HOME", root)
	require.NoError(t, writeDaemonASRConfig(root, cfg))
	stop := startServe(t)
	daemon := daemonClient(t)
	path := filepath.Join(t.TempDir(), "consent.pdf")
	require.NoError(t, os.WriteFile(path, mediatest.PDF(), 0600))
	mustCLI(t, "add", path, "--dest", "/documents")
	node := resolveNode(t, daemon, "/documents/consent.pdf")
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "documents"}
	plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}})
	require.NoError(t, err)
	stop()
	require.NoError(t, os.WriteFile(filepath.Join(inbox, "scan.pdf"), doclingTestPDFPages(1), 0600))
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestDaemonResumesDoclingTask$")
	cmd.Env = append(os.Environ(), child+"=1")
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.EqualValues(t, 1, polls.Load(), "%s", output)
	startServe(t)
	settleDaemon(t)
	daemon = daemonClient(t)
	watched := resolveNode(t, daemon, "/inbox/scan.pdf")
	search, err := daemon.SearchDocuments(t.Context(), api.DocumentSearchRequest{Query: "needle", Mode: "lexical", Profile: "documents", Limit: 10, Fence: api.DocumentSourceFence{VaultUID: plan.VaultUID, ContentVersionIDs: []string{watched.CurrentVersionID}}})
	require.NoError(t, err)
	require.Len(t, search.Results, 1)
	require.EqualValues(t, 1, uploads.Load())
}
